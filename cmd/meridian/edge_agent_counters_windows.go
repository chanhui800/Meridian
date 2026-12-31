//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// windowsIfTypeLoopback and windowsIfTypeTunnel are IANA ifType values.
	windowsIfTypeLoopback = 24
	windowsIfTypeTunnel   = 131
	// InterfaceAndOperStatusFlags bit positions from MIB_IF_ROW2.
	windowsIfFlagHardware = 1 << 0
	windowsIfFlagFilter   = 1 << 2
	// SystemTimeOfDayInformation class for NtQuerySystemInformation.
	windowsSystemTimeOfDayInfoClass = 3
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procGetTickCount64     = kernel32.NewProc("GetTickCount64")
	ntdll                  = syscall.NewLazyDLL("ntdll.dll")
	procNtQuerySystemInfo  = ntdll.NewProc("NtQuerySystemInformation")
	windowsBootEpochOnce   sync.Once
	windowsBootEpochCached string
)

// bootTickMilliseconds returns milliseconds since boot via GetTickCount64.
func bootTickMilliseconds() uint64 {
	tick, _, _ := procGetTickCount64.Call()
	return uint64(tick)
}

// windowsBootTimestampID returns a boot-session-stable identifier. It prefers
// the kernel's constant BootTime from SystemTimeOfDayInformation (which stays
// identical across polls and Agent restarts within the same OS boot and changes
// after a reboot), falling back to a process-cached quantized boot timestamp.
func windowsBootTimestampID() string {
	var buf [48]byte
	var retLen uint32
	if procNtQuerySystemInfo.Find() == nil {
		status, _, _ := procNtQuerySystemInfo.Call(
			uintptr(windowsSystemTimeOfDayInfoClass),
			uintptr(unsafe.Pointer(&buf[0])), // #nosec G103 -- fixed-size stack buffer for SYSTEM_TIMEOFDAY_INFORMATION.
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&retLen)), // #nosec G103 -- output length pointer for NtQuerySystemInformation.
		)
		if status == 0 {
			bootTime := binary.LittleEndian.Uint64(buf[0:8])
			if bootTime > 0 {
				return strconv.FormatUint(bootTime, 10)
			}
		}
	}
	windowsBootEpochOnce.Do(func() {
		uptimeSec := bootTickMilliseconds() / 1000
		nowSec := time.Now().UTC().Unix()
		var bootSec uint64
		if nowSec > 0 && uptimeSec < uint64(nowSec) {
			bootSec = (uint64(nowSec) - uptimeSec) / 60 * 60
		}
		windowsBootEpochCached = strconv.FormatUint(bootSec, 10)
	})
	return windowsBootEpochCached
}

// edgeWindowsInterfaceName identifies the aggregate of non-loopback, non-tunnel
// network interfaces. Windows exposes per-adapter byte counters only through
// the IP Helper API and adapters are renamed freely, so the Agent reports one
// summed counter across stable hardware interfaces instead of chasing adapter
// names or letting transient down/up flaps shift the aggregate.
const edgeWindowsInterfaceName = "windows-aggregate"

// edgeDefaultInterface returns the synthetic aggregate identity; see
// edgeWindowsInterfaceName.
func edgeDefaultInterface() string {
	return edgeWindowsInterfaceName
}

// edgeCounter returns the summed rx/tx octets of non-loopback, non-tunnel,
// non-filter interfaces via the IP Helper API, replacing the Linux-only sysfs
// source. Hardware interfaces are preferred when present so virtual/layered
// switches do not double-count physical NIC traffic.
func edgeCounter(interfaceName, name string) (int64, error) {
	if interfaceName != edgeWindowsInterfaceName {
		return 0, errors.New("unknown interface")
	}
	switch name {
	case "rx_bytes", "tx_bytes":
	default:
		return 0, errors.New("invalid counter")
	}
	var table *windows.MibIfTable2
	if err := windows.GetIfTable2Ex(windows.MibIfTableNormal, &table); err != nil {
		return 0, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(table)) // #nosec G103 -- table is allocated by GetIfTable2Ex with this exact element type.
	rows := unsafe.Slice(&table.Table[0], table.NumEntries)
	var hwRX, hwTX int64
	var anyRX, anyTX int64
	hasHardware := false
	for i := range rows {
		row := &rows[i]
		if row.Type == windowsIfTypeLoopback || row.Type == windowsIfTypeTunnel {
			continue
		}
		if row.InterfaceAndOperStatusFlags&windowsIfFlagFilter != 0 {
			continue
		}
		inBytes := trafficOctetsToBytes(row.InOctets)
		outBytes := trafficOctetsToBytes(row.OutOctets)
		if row.InterfaceAndOperStatusFlags&windowsIfFlagHardware != 0 {
			hasHardware = true
			hwRX = saturatingAddInt64(hwRX, inBytes)
			hwTX = saturatingAddInt64(hwTX, outBytes)
		}
		anyRX = saturatingAddInt64(anyRX, inBytes)
		anyTX = saturatingAddInt64(anyTX, outBytes)
	}
	if hasHardware {
		if name == "rx_bytes" {
			return hwRX, nil
		}
		return hwTX, nil
	}
	if name == "rx_bytes" {
		return anyRX, nil
	}
	return anyTX, nil
}

// edgeCounterEpoch binds the cumulative counters to the Windows boot session,
// giving the Controller the same stable counter reset signal that Linux boot_id
// provides.
func edgeCounterEpoch(interfaceName string) string {
	return windowsBootTimestampID() + ":" + interfaceName
}

func edgeCollectBillingCounters(selected []string, _ *[]nicDeviceCounter) (label string, active []string, epoch string, rxBytes, txBytes int64, err error) {
	// The Windows source exposes an aggregate only. Never treat it as a
	// reading of an explicitly selected subset of adapters.
	if len(selected) != 0 {
		return nicUnavailable, nil, edgeCounterEpoch(nicUnavailable), 0, 0, nil
	}
	iface := edgeDefaultInterface()
	rx, rxErr := edgeCounter(iface, "rx_bytes")
	if rxErr != nil {
		return "", nil, "", 0, 0, rxErr
	}
	tx, txErr := edgeCounter(iface, "tx_bytes")
	if txErr != nil {
		return "", nil, "", 0, 0, txErr
	}
	return iface, []string{iface}, edgeCounterEpoch(iface), rx, tx, nil
}

func edgeDetectNetworkScope(_ []string) string {
	return "host"
}
