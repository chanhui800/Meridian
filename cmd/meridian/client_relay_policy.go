package main

import (
	"net/http"
	"net/netip"
	"strings"
)

func clientRelayPeerAllowed(request *http.Request, settings SystemSettings) bool {
	if request == nil || settings.ClientAccessRelayCIDRs == "" {
		return false
	}
	peer := remoteAddressIP(request.RemoteAddr)
	if peer == nil {
		return false
	}
	address, ok := netip.AddrFromSlice(peer)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, value := range strings.Split(settings.ClientAccessRelayCIDRs, ",") {
		prefix, err := netip.ParsePrefix(value)
		if err == nil && prefix.Contains(address) {
			return true
		}
	}
	return false
}
