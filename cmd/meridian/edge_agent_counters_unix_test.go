//go:build !windows

package main

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestEdgeDefaultInterfaceFromRoutesSelection(t *testing.T) {
	t.Run("IPv4 tunnel does not hide the physical IPv6 route", func(t *testing.T) {
		v4 := "Iface Destination Gateway Flags RefCnt Use Metric Mask\nwg0 00000000 00000000 0001 0 0 0 00000000\n"
		zeros := strings.Repeat("0", 32)
		v6 := zeros + " 00 " + zeros + " 00 " + zeros + " 00000001 00000001 00000000 00000003 eth0\n"
		nics := []net.Interface{{Name: "wg0", Flags: net.FlagUp}, {Name: "eth0", Flags: net.FlagUp}}
		if got := edgeDefaultInterfaceFromRoutes(v4, v6, nics); got != "eth0" {
			t.Fatalf("selected %q, want physical IPv6 route", got)
		}
		if got := edgeDefaultInterfaceFromRoutes(v4, "", nics[:1]); got != "" {
			t.Fatalf("no physical interface; selected %q", got)
		}
	})
	t.Run("prefers lowest metric IPv4 default and ignores split-default", func(t *testing.T) {
		ipv4 := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
			"tun0\t00000000\t0100000A\t0003\t0\t0\t0\t00000080\t0\t0\t0\n" +
			"eth1\t00000000\t0102000A\t0003\t0\t0\t200\t00000000\t0\t0\t0\n" +
			"eth0\t00000000\t0101000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"
		ifaces := []net.Interface{
			{Name: "tun0", Flags: net.FlagUp},
			{Name: "eth1", Flags: net.FlagUp},
			{Name: "eth0", Flags: net.FlagUp},
		}
		if got := edgeDefaultInterfaceFromRoutes(ipv4, "", ifaces); got != "eth0" {
			t.Fatalf("got %q, want eth0", got)
		}
	})

	t.Run("accepts gatewayless point-to-point IPv4 default route", func(t *testing.T) {
		ipv4 := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
			"venet0\t00000000\t00000000\t0001\t0\t0\t0\t00000000\t0\t0\t0\n"
		if got := edgeDefaultInterfaceFromRoutes(ipv4, "", nil); got != "venet0" {
			t.Fatalf("got %q, want venet0", got)
		}
	})

	t.Run("selects lowest metric IPv6 default route on IPv6-only host", func(t *testing.T) {
		ipv6 := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003 ens19\n" +
			"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000064 00000001 00000000 00000003 ens18\n"
		ifaces := []net.Interface{
			{Name: "docker0", Flags: net.FlagUp},
			{Name: "ens19", Flags: net.FlagUp},
			{Name: "ens18", Flags: net.FlagUp},
		}
		if got := edgeDefaultInterfaceFromRoutes("", ipv6, ifaces); got != "ens18" {
			t.Fatalf("got %q, want ens18", got)
		}
	})

	t.Run("fallback skips virtual interfaces and picks eligible NIC", func(t *testing.T) {
		ifaces := []net.Interface{
			{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
			{Name: "docker0", Flags: net.FlagUp},
			{Name: "veth1234", Flags: net.FlagUp},
			{Name: "wg0", Flags: net.FlagUp},
			{Name: "tailscale0", Flags: net.FlagUp},
			{Name: "enp1s0", Flags: net.FlagUp},
		}
		if got := edgeDefaultInterfaceFromRoutes("", "", ifaces); got != "enp1s0" {
			t.Fatalf("got %q, want enp1s0", got)
		}
	})

	t.Run("prefers physical NIC even when tunnel wg0 has lower metric full default route", func(t *testing.T) {
		ipv4 := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
			"wg0\t00000000\t00000000\t0001\t0\t0\t0\t00000000\t0\t0\t0\n" +
			"eth0\t00000000\t0101000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"
		ifaces := []net.Interface{
			{Name: "wg0", Flags: net.FlagUp},
			{Name: "eth0", Flags: net.FlagUp},
		}
		if got := edgeDefaultInterfaceFromRoutes(ipv4, "", ifaces); got != "eth0" {
			t.Fatalf("got %q, want eth0 (must not pick wg0 over physical eth0)", got)
		}
	})
}

func TestManualBillingMissingAndPartiallyAvailableInterfaces(t *testing.T) {
	read := func(name, metric string) (int64, error) {
		switch name {
		case "eth1":
			return 30, nil
		case "eth2":
			if metric == "rx_bytes" {
				return 900, nil
			}
		case "renamed":
		default:
			t.Fatalf("unexpected billing fallback to %s", name)
		}
		return 0, errors.New("missing counter")
	}
	var counters []nicDeviceCounter
	label, active, missingEpoch, rx, tx, err := edgeReadBillingCounters([]string{"renamed", "eth2"}, read, &counters)
	if err != nil || label != nicUnavailable || len(active) != 0 || rx != 0 || tx != 0 {
		t.Fatalf("missing selection: label=%q active=%v rx=%d tx=%d err=%v", label, active, rx, tx, err)
	}
	label, active, epoch, rx, tx, err := edgeReadBillingCounters([]string{"eth1", "eth2", "renamed"}, read, &counters)
	if err != nil || label != "eth1" || len(active) != 1 || active[0] != "eth1" || rx != 30 || tx != 30 || epoch == missingEpoch {
		t.Fatalf("partial selection: label=%q active=%v rx=%d tx=%d err=%v", label, active, rx, tx, err)
	}
}
