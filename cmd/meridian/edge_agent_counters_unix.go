//go:build !windows

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// edgeDefaultInterface discovers the interface carrying the active default
// route via the Linux IPv4 and IPv6 kernel route tables, falling back to the
// first eligible up non-loopback adapter.
func edgeDefaultInterface() string {
	var ipv4Data, ipv6Data string
	if data, err := os.ReadFile("/proc/net/route"); err == nil {
		ipv4Data = string(data)
	}
	if data, err := os.ReadFile("/proc/net/ipv6_route"); err == nil {
		ipv6Data = string(data)
	}
	interfaces, _ := net.Interfaces()
	return edgeDefaultInterfaceFromRoutes(ipv4Data, ipv6Data, interfaces)
}

func edgeInterfaceByName(interfaces []net.Interface, name string) (net.Interface, bool) {
	for _, candidate := range interfaces {
		if candidate.Name == name {
			return candidate, true
		}
	}
	return net.Interface{}, false
}

func edgeDefaultInterfaceFromRoutes(ipv4Route, ipv6Route string, interfaces []net.Interface) string {
	eligibleByName := func(name string) bool {
		if iface, ok := edgeInterfaceByName(interfaces, name); ok {
			return edgeNetworkInterfaceEligible(iface)
		}
		// Only trust route names alone if the interface inventory was unavailable.
		return len(interfaces) == 0 && edgeNetworkInterfaceNameEligible(name)
	}

	if ipv4Route != "" {
		bestIface := ""
		bestMetric := uint64(0)
		bestGateway := false
		scanner := bufio.NewScanner(strings.NewReader(ipv4Route))
		_ = scanner.Scan() // header
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" {
				continue
			}
			flags, err := strconv.ParseUint(fields[3], 16, 32)
			if err != nil || flags&1 == 0 { // require RTF_UP
				continue
			}
			metric, err := strconv.ParseUint(fields[6], 10, 64)
			if err != nil {
				metric = ^uint64(0)
			}
			iface := fields[0]
			if !eligibleByName(iface) {
				continue
			}
			hasGateway := flags&2 != 0
			if bestIface == "" || metric < bestMetric || (metric == bestMetric && hasGateway && !bestGateway) {
				bestIface = iface
				bestMetric = metric
				bestGateway = hasGateway
			}
		}
		if bestIface != "" {
			return bestIface
		}
	}

	if ipv6Route != "" {
		bestIface := ""
		bestMetric := uint64(0)
		scanner := bufio.NewScanner(strings.NewReader(ipv6Route))
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			// /proc/net/ipv6_route columns:
			// 0:dest 1:dest_prefix 2:src 3:src_prefix 4:next_hop 5:metric 6:refcnt 7:use 8:flags 9:iface
			if len(fields) < 10 || fields[0] != "00000000000000000000000000000000" || fields[1] != "00" {
				continue
			}
			flags, err := strconv.ParseUint(fields[8], 16, 32)
			if err != nil || flags&1 == 0 { // require RTF_UP
				continue
			}
			iface := fields[9]
			if !eligibleByName(iface) {
				continue
			}
			metric, err := strconv.ParseUint(fields[5], 16, 64)
			if err != nil {
				metric = ^uint64(0)
			}
			if bestIface == "" || metric < bestMetric {
				bestIface = iface
				bestMetric = metric
			}
		}
		if bestIface != "" {
			return bestIface
		}
	}

	for _, candidate := range interfaces {
		if edgeNetworkInterfaceEligible(candidate) {
			return candidate.Name
		}
	}
	return ""
}

// edgeCounter reads a sysfs statistics counter for the discovered interface.
func edgeCounter(interfaceName, name string) (int64, error) {
	if name != "rx_bytes" && name != "tx_bytes" {
		return 0, errors.New("invalid counter")
	}
	data, err := os.ReadFile(filepath.Join("/sys/class/net", interfaceName, "statistics", name)) // #nosec G304 -- interface is discovered from the kernel route table.
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, err
	}
	return trafficOctetsToBytes(value), nil
}

// edgeCounterEpoch binds the cumulative counters to the kernel boot so the
// Controller can detect a counter reset after a reboot.
func edgeCounterEpoch(interfaceName string) string {
	kernelBootID := "unknown"
	if data, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		kernelBootID = strings.TrimSpace(string(data))
	}
	return kernelBootID + ":" + interfaceName
}

// edgeCollectBillingCounters reads rx_bytes and tx_bytes for either the
// auto-discovered default physical interface or an explicit list of interfaces.
func edgeCollectBillingCounters(selected []string, counters *[]nicDeviceCounter) (label string, active []string, epoch string, rxBytes, txBytes int64, err error) {
	if len(selected) == 0 {
		selected = []string{edgeDefaultInterface()}
	}
	label, active, epoch, rxBytes, txBytes, err = edgeReadBillingCounters(selected, edgeCounter, counters)
	// A device can be replaced under the same name within one OS boot. Use
	// the kernel index in per-device epochs while keeping the legacy aggregate
	// epoch unchanged for rolling upgrades and older Controllers.
	for i, counter := range *counters {
		index, readErr := os.ReadFile(filepath.Join("/sys/class/net", counter.Name, "ifindex")) // #nosec G304 -- only validated netdev names from edgeReadBillingCounters.
		if readErr == nil {
			(*counters)[i].Epoch += ":" + strings.TrimSpace(string(index))
		}
	}
	return label, active, epoch, rxBytes, txBytes, err
}

func edgeReadBillingCounters(selected []string, read func(string, string) (int64, error), counters *[]nicDeviceCounter) (label string, active []string, epoch string, rxBytes, txBytes int64, err error) {
	var totalRX, totalTX int64
	boot := edgeCounterEpoch("")
	*counters = make([]nicDeviceCounter, 0, len(selected))
	active = make([]string, 0, len(selected))
	for _, raw := range selected {
		iface, nameErr := normalizeNetworkInterfaceName(raw)
		if nameErr != nil || iface == "" || iface == nicUnavailable {
			continue
		}
		rx, rxErr := read(iface, "rx_bytes")
		if rxErr != nil {
			continue
		}
		tx, txErr := read(iface, "tx_bytes")
		if txErr != nil {
			continue
		}
		totalRX = saturatingAddInt64(totalRX, rx)
		totalTX = saturatingAddInt64(totalTX, tx)
		*counters = append(*counters, nicDeviceCounter{Name: iface, Epoch: boot + iface, RX: rx, TX: tx})
		active = append(active, iface)
	}
	if len(active) == 0 {
		// Keep reporting site counters and heartbeat metadata, but never
		// substitute another device for the operator's billing selection.
		return nicUnavailable, nil, boot + nicUnavailable, 0, 0, nil
	}
	label = strings.Join(active, "+")
	if len(active) == 1 {
		return label, active, boot + active[0], totalRX, totalTX, nil
	}
	sum := sha256.Sum256([]byte(strings.Join(active, ",")))
	return label, active, boot + "multi:" + hex.EncodeToString(sum[:8]), totalRX, totalTX, nil
}

// edgeDetectNetworkScope reports whether the monitored interfaces appear to be
// real host physical/hypervisor NICs ("host") or container veth pairs
// ("container", e.g. Docker bridge networking where only container traffic is
// visible).
func edgeDetectNetworkScope(active []string) string {
	if len(active) == 0 {
		return "unknown"
	}
	inContainer := false
	if _, err := os.Stat("/.dockerenv"); err == nil {
		inContainer = true
	} else if _, err := os.Stat("/run/.containerenv"); err == nil {
		inContainer = true
	}
	hasHardwareDevice := false
	for _, raw := range active {
		iface, err := normalizeNetworkInterfaceName(raw)
		if err != nil || iface == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join("/sys/class/net", iface, "device")); err == nil { // #nosec G304 -- interface name is validated to a single non-traversal netdev identifier.
			hasHardwareDevice = true
			break
		}
	}
	if hasHardwareDevice {
		return "host"
	}
	if inContainer {
		return "container"
	}
	return "host"
}
