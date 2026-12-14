//go:build !windows

package main

import (
	"net"
	"testing"
)

func TestEdgeDefaultInterfaceFromRoutesSelection(t *testing.T) {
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
}
