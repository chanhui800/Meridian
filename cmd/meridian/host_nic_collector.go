package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

const (
	nicBillingModeOutbound      = "outbound"
	nicBillingModeInbound       = "inbound"
	nicBillingModeBidirectional = "bidirectional"
	nicBillingModeMax           = "max"

	maxBillingInterfaces = 8
	nicUnavailable       = "unavailable"
)

// normalizeNICBillingMode validates a host/node NIC billing mode.
// Supported modes:
//   - "outbound":      bill TX bytes only
//   - "inbound":       bill RX bytes only
//   - "bidirectional": bill RX + TX bytes
//   - "max":           bill max(RX, TX) bytes
func normalizeNICBillingMode(mode, fallback string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(fallback))
	}
	if mode == "" {
		mode = nicBillingModeOutbound
	}
	switch mode {
	case nicBillingModeOutbound, nicBillingModeInbound, nicBillingModeBidirectional, nicBillingModeMax:
		return mode, nil
	default:
		return "", errors.New("billing_mode must be outbound, inbound, bidirectional, or max")
	}
}

// nicBillableBytes translates host/node NIC RX and TX counters into the
// VPS-billed total for the configured billing mode.
func nicBillableBytes(mode string, rxBytes, txBytes int64) int64 {
	if rxBytes < 0 {
		rxBytes = 0
	}
	if txBytes < 0 {
		txBytes = 0
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case nicBillingModeBidirectional:
		return saturatingAddInt64(rxBytes, txBytes)
	case nicBillingModeInbound:
		return rxBytes
	case nicBillingModeMax:
		if rxBytes > txBytes {
			return rxBytes
		}
		return txBytes
	default: // outbound
		return txBytes
	}
}

// proxyToNICBillingEquivalent maps Meridian proxy payload counters (bytesIn =
// client->proxy, bytesOut = proxy->client, cacheBytesOut = local cache hits)
// onto the same directional semantics as the host/node NIC billing mode so the
// "Meridian vs Other (proxy/system)" attribution stays apples-to-apples.
//
// For a reverse proxy relaying 1 byte from upstream to client:
//   - NIC TX leg = client bytesOut + upstream request bytesIn
//   - NIC RX leg = upstream response (bytesOut - cacheBytesOut) + client bytesIn
func proxyToNICBillingEquivalent(mode string, bytesIn, bytesOut, cacheBytesOut int64) int64 {
	rx, tx := proxyNICCounters(bytesIn, bytesOut, cacheBytesOut)
	return nicBillableBytes(mode, rx, tx)
}

func proxyNICCounters(bytesIn, bytesOut, cacheBytesOut int64) (int64, int64) {
	if bytesIn < 0 {
		bytesIn = 0
	}
	if bytesOut < 0 {
		bytesOut = 0
	}
	if cacheBytesOut < 0 {
		cacheBytesOut = 0
	}
	if cacheBytesOut > bytesOut {
		cacheBytesOut = bytesOut
	}
	proxiedOut := bytesOut - cacheBytesOut
	nicRX := saturatingAddInt64(bytesIn, proxiedOut)
	nicTX := saturatingAddInt64(bytesOut, bytesIn)
	return nicRX, nicTX
}

func normalizeBillingInterfacesList(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			name, err := normalizeNetworkInterfaceName(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid billing interface %q: %w", trimmed, err)
			}
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
			if len(out) > maxBillingInterfaces {
				return nil, fmt.Errorf("at most %d billing interfaces may be selected", maxBillingInterfaces)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func parseBillingInterfacesCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	list, err := normalizeBillingInterfacesList([]string{raw})
	if err != nil {
		return []string{}
	}
	return list
}

func encodeBillingInterfacesCSV(ifaces []string) string {
	if len(ifaces) == 0 {
		return ""
	}
	list, err := normalizeBillingInterfacesList(ifaces)
	if err != nil || len(list) == 0 {
		return ""
	}
	return strings.Join(list, ",")
}

// A report in flight when the billing selection changes (or from an older
// Agent) must not charge the wrong interface. A readable subset is valid; its
// own epoch starts a new baseline when another selected interface reappears.
func billingInterfaceMatches(selected []string, label string) bool {
	if label == "" || label == nicUnavailable {
		return false
	}
	if len(selected) == 0 {
		return true
	}
	for _, name := range strings.Split(label, "+") {
		i := sort.SearchStrings(selected, name)
		if i == len(selected) || selected[i] != name {
			return false
		}
	}
	return true
}

// hostNICSample captures one monotonic snapshot from either the auto-discovered
// physical NIC or an explicit administrator-selected set of NICs.
type hostNICSample struct {
	Counters            []nicDeviceCounter
	InterfaceName       string
	Interfaces          []string
	CounterEpoch        string
	RXBytes             int64
	TXBytes             int64
	NetworkScope        string
	AvailableInterfaces []NodeNetworkInterface
}

func collectHostNICSample(selected []string) (hostNICSample, error) {
	normalized, err := normalizeBillingInterfacesList(selected)
	if err != nil {
		return hostNICSample{}, err
	}
	var counters []nicDeviceCounter
	label, activeIfaces, epoch, rx, tx, err := edgeCollectBillingCounters(normalized, &counters)
	if err != nil {
		return hostNICSample{}, err
	}
	return hostNICSample{
		Counters:      counters,
		InterfaceName: label,
		Interfaces:    activeIfaces,
		CounterEpoch:  epoch,
		RXBytes:       rx,
		TXBytes:       tx,
		NetworkScope:  edgeDetectNetworkScope(activeIfaces),
		// Keep the address-family inventory factual. Billing preferences (even
		// missing interfaces) are available separately via billing_interfaces.
		AvailableInterfaces: edgeCollectNetworkInterfaces(),
	}, nil
}

// nicInterfaceNameIsVirtual excludes tunnel and virtual adapters from automatic
// discovery. Manual billing selections are allowed to name a virtual device.
func nicInterfaceNameIsVirtual(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "lo" {
		return true
	}
	prefixes := []string{
		"docker", "br-", "veth", "virbr", "cni", "flannel", "cali",
		"tun", "tap", "utun", "wg", "warp", "cloudflarewarp", "cloudflare-warp",
		"tailscale", "zt", "dummy", "sit", "gre", "ip6tnl",
		"mihomo", "sing", "clash", "meta", "nekobox",
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}
