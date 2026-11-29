package main

import (
	"fmt"
	"testing"
	"time"
)

func TestIPv4OnlyReportRemovesAutomaticIPv6AndInvalidatesConfig(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "ipv4-only", AddressV4: "198.51.100.24", DNSPublish: "auto", Port: 9090,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE control_nodes SET address_v6='2001:db8::24',address_v6_source='report',desired_config_hash='dual',applied_config_hash='dual',config_dirty=0 WHERE id=?`, node.ID); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "ipv4-site", PublicHost: "ipv4.example.test", IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE site_node_schedules SET desired_node_id=?,config_hash='dual',config_pending_since_ms=0 WHERE site_id=?`, node.ID, site.ID); err != nil {
		t.Fatal(err)
	}
	before, err := app.db.controlNodeByID(node.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	report := NodeReport{
		BootID: "ipv4-only", Sequence: 1, AgentVersion: "v1.11.15-pre.20261129.1", InterfaceName: "eth0",
		NetAddresses:      []NodeNetAddress{{Family: "v4", Address: "198.51.100.24", Interface: "eth0"}},
		NetworkInterfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}},
	}
	result, err := app.db.RecordNodeReportResultFromSource(token, report, now.Add(time.Second), "198.51.100.24")
	if err != nil {
		t.Fatal(err)
	}
	updated := result.Node
	if updated.AddressV6 != "" || updated.AddressV6Source != "" || updated.AddressV4 != node.AddressV4 {
		t.Fatalf("unsupported automatic IPv6 retained: v4=%q v6=%q source=%q", updated.AddressV4, updated.AddressV6, updated.AddressV6Source)
	}
	addresses, err := desiredNodeDNSAddresses(updated)
	if err != nil || len(addresses) != 1 || addresses[0].recordType != "A" {
		t.Fatalf("IPv4-only DNS candidates=%v err=%v", addresses, err)
	}
	if !updated.ConfigDirty || updated.ConfigRevision <= before.ConfigRevision || updated.DesiredConfigHash != "" {
		t.Fatal("removing IPv6 did not invalidate Agent configuration")
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.ConfigHash != "" || schedule.ConfigPendingSinceMS == 0 {
		t.Fatalf("removing IPv6 did not invalidate the site configuration: %+v err=%v", schedule, err)
	}
	observed, err := app.db.RecordNodeObservedAddress(token, "v6", "2001:db8::bad", now.Add(2*time.Second))
	if err != nil || observed != "" {
		t.Fatalf("separate observation reintroduced unsupported IPv6: %q err=%v", observed, err)
	}
	report.Sequence++
	result, err = app.db.RecordNodeReportResultFromSource(token, report, now.Add(3*time.Second), "2001:db8::bad")
	if err != nil || result.Node.AddressV6 != "" {
		t.Fatalf("report source reintroduced unsupported IPv6: %q err=%v", result.Node.AddressV6, err)
	}
	if result.Node.ConfigRevision != updated.ConfigRevision {
		t.Fatal("unchanged IPv4-only reports repeatedly invalidate configuration")
	}
}

func TestIPv6CapabilityInventoryAtLimitIsUnknown(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	_, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "bounded-inventory"}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	interfaces := make([]NodeNetworkInterface, 64)
	for index := range interfaces {
		interfaces[index] = NodeNetworkInterface{Name: fmt.Sprintf("eth%d", index), IPv4: true}
	}
	result, err := app.db.RecordNodeReportResultFromSource(token, NodeReport{
		BootID: "bounded", Sequence: 1, AgentVersion: "v1.11.15", InterfaceName: "eth0", NetworkInterfaces: interfaces,
	}, now.Add(time.Second), "2001:db8::64")
	if err != nil || result.Node.AddressV6 != "2001:db8::64" {
		t.Fatalf("possibly truncated inventory rejected IPv6: %q err=%v", result.Node.AddressV6, err)
	}
}

func TestDelayedReportCannotChangeIPv6CapabilityOrReintroduceAddress(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "delayed-capability", AddressV4: "198.51.100.24"}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE control_nodes SET address_v6='2001:db8::24',address_v6_source='report' WHERE id=?`, node.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(token, NodeReport{
		BootID: "same-session", Sequence: 2, AgentVersion: "v1.11.15", InterfaceName: "eth0",
		NetworkInterfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}},
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	older, err := app.db.RecordNodeReportResultFromSource(token, NodeReport{
		BootID: "same-session", Sequence: 1, AgentVersion: "v1.11.15", InterfaceName: "eth0",
		NetAddresses:      []NodeNetAddress{{Family: "v6", Address: "2001:db8::bad", Interface: "eth0"}},
		NetworkInterfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true, IPv6: true}},
	}, now.Add(2*time.Second), "2001:db8::bad")
	if err != nil {
		t.Fatal(err)
	}
	if older.Node.AddressV6 != "" || len(older.Node.NetworkInterfaces) != 1 || older.Node.NetworkInterfaces[0].IPv6 {
		t.Fatalf("delayed IPv6 report changed the current capability or address: v6=%q interfaces=%+v", older.Node.AddressV6, older.Node.NetworkInterfaces)
	}
}

func TestIPv4EnrollmentPreservesCreatedManualIPv6(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	_, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "manual-v6-before-enrollment", AddressV6: "2001:db8::40"}, now)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, token, err := app.db.EnrollControlNodeFromSource(enrollment, now, "198.51.100.40")
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.AddressV6Source != nodeAddressSourceManual {
		t.Fatalf("creation-time IPv6 source=%q, want manual", enrolled.AddressV6Source)
	}
	result, err := app.db.RecordNodeReport(token, NodeReport{
		BootID: "manual-v6", Sequence: 1, AgentVersion: "v1.11.15", InterfaceName: "eth0",
		NetworkInterfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}},
	}, now.Add(time.Second))
	if err != nil || result.AddressV6 != "2001:db8::40" {
		t.Fatalf("manual IPv6 was removed after IPv4 enrollment: v6=%q err=%v", result.AddressV6, err)
	}
}

func TestIPv6CapabilityCleanupPreservesLegacyManualIPv6(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "legacy-manual-v6", Address: "2001:db8::41", DNSPublish: "auto",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	// Older databases stored a manually entered IPv6 only in the legacy
	// address column and did not have family-specific provenance populated.
	if _, err := app.db.db.Exec(`UPDATE control_nodes SET address_v4='',address_v6='',address_v6_source='' WHERE id=?`, node.ID); err != nil {
		t.Fatal(err)
	}
	result, err := app.db.RecordNodeReport(token, NodeReport{
		BootID: "legacy-manual-v6", Sequence: 1, AgentVersion: "v1.11.15", InterfaceName: "eth0",
		NetAddresses:      []NodeNetAddress{{Family: "v4", Address: "198.51.100.41", Interface: "eth0"}},
		NetworkInterfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}},
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.Address != "2001:db8::41" || result.AddressV6 != "" || result.AddressV6Source != nodeAddressSourceManual {
		t.Fatalf("legacy manual IPv6 was not preserved and migrated: address=%q v6=%q source=%q", result.Address, result.AddressV6, result.AddressV6Source)
	}
}

func TestIPv6CapabilityCleanupPreservesOldAgentsAndNAT66(t *testing.T) {
	for _, testCase := range []struct {
		name, version, wantV6 string
		interfaces            []NodeNetworkInterface
	}{
		{name: "old_agent", version: "v1.11.14", wantV6: "2001:db8::24", interfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}}},
		{name: "missing_inventory", version: "v1.11.15", wantV6: "2001:db8::24"},
		{name: "ipv6_capable_nat", version: "v1.11.15", wantV6: "2001:db8::24", interfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true, IPv6: true}}},
		{name: "public_ipv6_hint", version: "v1.11.15", wantV6: "2001:db8::24", interfaces: []NodeNetworkInterface{{Name: "eth0", IPv4: true}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			app := newTestApp(t)
			now := time.Now()
			_, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: testCase.name, AddressV4: "198.51.100.24"}, now)
			if err != nil {
				t.Fatal(err)
			}
			_, token, err := app.db.EnrollControlNode(enrollment, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := app.db.db.Exec(`UPDATE control_nodes SET address_v6='2001:db8::24',address_v6_source='report' WHERE name=?`, testCase.name); err != nil {
				t.Fatal(err)
			}
			report := NodeReport{
				BootID: "capability", Sequence: 1, AgentVersion: testCase.version, InterfaceName: "eth0",
				NetworkInterfaces: testCase.interfaces,
			}
			if testCase.name == "public_ipv6_hint" {
				report.NetAddresses = []NodeNetAddress{{Family: "v6", Address: "2001:db8::24", Interface: "eth0"}}
			}
			result, err := app.db.RecordNodeReport(token, report, now.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if result.AddressV6 != testCase.wantV6 {
				t.Fatalf("IPv6=%q, want %q", result.AddressV6, testCase.wantV6)
			}
		})
	}
}
