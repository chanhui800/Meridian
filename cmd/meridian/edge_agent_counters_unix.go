//go:build !windows

package main

import (
	"bufio"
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
		return edgeNetworkInterfaceNameEligible(name)
	}

	if ipv4Route != "" {
		bestIface := ""
		bestMetric := uint64(0)
		bestGateway := false
		bestEligible := false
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
			if iface == "" || iface == "lo" {
				continue
			}
			hasGateway := flags&2 != 0
			eligible := eligibleByName(iface)
			if bestIface == "" ||
				metric < bestMetric ||
				(metric == bestMetric && hasGateway && !bestGateway) ||
				(metric == bestMetric && hasGateway == bestGateway && eligible && !bestEligible) {
				bestIface = iface
				bestMetric = metric
				bestGateway = hasGateway
				bestEligible = eligible
			}
		}
		if bestIface != "" {
			return bestIface
		}
	}

	if ipv6Route != "" {
		bestIface := ""
		bestMetric := uint64(0)
		bestEligible := false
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
			if iface == "" || iface == "lo" {
				continue
			}
			metric, err := strconv.ParseUint(fields[5], 16, 64)
			if err != nil {
				metric = ^uint64(0)
			}
			eligible := eligibleByName(iface)
			if bestIface == "" ||
				metric < bestMetric ||
				(metric == bestMetric && eligible && !bestEligible) {
				bestIface = iface
				bestMetric = metric
				bestEligible = eligible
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
	for _, candidate := range interfaces {
		if candidate.Flags&net.FlagUp != 0 && candidate.Flags&net.FlagLoopback == 0 {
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
