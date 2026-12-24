package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNICRealtimeSampleReuseBackfillAndMax(t *testing.T) {
	pm := &ProxyManager{}
	start := time.Now().UnixMilli()
	m := ClusterNICMachineSummary{Target: "host", BillingMode: nicBillingModeMax, CurrentDownloadBPS: 10 << 20, RateValid: true}
	push := func(tick, seq, rx, tx int64, epoch string) []dashboardTrendPoint {
		m.nicSample = nodeLiveNICState{SampledAtMS: start + seq*2000, TelemetrySequence: seq, InterfaceName: "sample", CounterEpoch: epoch, RXBytes: rx, TXBytes: tx}
		p := dashboardTrendPoint{TimestampMS: start + tick*2000}
		changes := pm.applyRealtimeNICOverlay(&p, &TrafficSnapshot{ClusterNIC: &ClusterNICSummary{Machines: []ClusterNICMachineSummary{m}}}, nil)
		pm.dashboardRealtimePoints = appendDashboardRealtimePoint(pm.dashboardRealtimePoints, p)
		return changes
	}
	push(0, 1, 100, 200, "a")
	push(1, 2, 120, 200, "a")
	for tick := int64(2); tick <= 5; tick++ {
		push(tick, 2, 120, 200, "a")
	}
	if got := realtimeNICWindowBillable(pm.dashboardRealtimePoints, "all"); got != 20 {
		t.Fatalf("held sample added bytes: %d", got)
	}
	changes := push(6, 3, 120, 223, "a")
	if len(changes) != 4 {
		t.Fatalf("corrected points=%d", len(changes))
	}
	if got := realtimeNICWindowBillable(pm.dashboardRealtimePoints, "host"); got != 23 {
		t.Fatalf("wrong max after backfill: %d", got)
	}
	push(7, 4, 10000, 20000, "b")
	if got := realtimeNICWindowBillable(pm.dashboardRealtimePoints, "all"); got != 23 {
		t.Fatalf("new epoch introduced phantom bytes: %d", got)
	}
}

func TestNICRealtimeAttributionUsesMachinePolicyAndCorrectedSites(t *testing.T) {
	pm := &ProxyManager{}
	snap := &TrafficSnapshot{BillingMode: "bidirectional", LiveSites: []SiteTraffic{{ID: 2, AgentRuntime: true, AgentNodeID: 1}}, ClusterNIC: &ClusterNICSummary{Machines: []ClusterNICMachineSummary{{Target: "node:1", NodeID: 1, BillingMode: "outbound"}}}}
	p := dashboardTrendPoint{TimestampMS: 2000, SiteContributions: map[int64]dashboardTrendPoint{2: {BytesIn: 5, BytesOut: 250, Traffic: 510}}}
	pm.applyRealtimeNICOverlay(&p, snap, nil)
	if *p.NICMeridianTrafficBytes != 255 {
		t.Fatalf("live attribution=%d, want 255", *p.NICMeridianTrafficBytes)
	}
	pm.dashboardRealtimePoints = []dashboardTrendPoint{p}
	setDashboardRealtimeSiteTraffic(&pm.dashboardRealtimePoints[0], 2, "bidirectional", 2, 125, 0)
	changes := pm.applyRealtimeNICOverlay(&dashboardTrendPoint{TimestampMS: 4000}, snap, []dashboardTrendPoint{p})
	if len(changes) != 1 || *changes[0].NICMeridianTrafficBytes != 127 || changes[0].NICMachineRates["node:1"].MeridianTrafficBytes != 127 {
		t.Fatal("retroactive per-machine correction missing")
	}
}

func TestNICHistoryOptIn(t *testing.T) {
	app := newTestApp(t)
	selected, err := app.db.CreateSiteRecord(Site{Name: "sample", IngressMode: ingressModeHost, PublicHost: "selected.example.test", TargetURL: "https://origin.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-5 * time.Minute).Truncate(time.Minute)
	if _, err := app.db.db.Exec(`INSERT INTO node_nic_traffic_logs(node_id,rx_bytes,tx_bytes,recorded_at_ms) VALUES(0,0,100,?)`, when.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "&nic_target=all", "&nic_target=host", ""} {
		w := httptest.NewRecorder()
		app.handleDashboardTrends(w, httptest.NewRequest("GET", fmt.Sprintf("/api/dashboard-trends?site_id=%d&range=hour%s", selected.ID, query), nil))
		var result dashboardTrendsResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("invalid response: %d", w.Code)
		}
		if query == "" && (result.ClusterNIC != nil || result.Summary.NICTotalTraffic != 0) {
			t.Fatal("ordinary history response contains machine overlay")
		}
		if query != "" && (result.ClusterNIC == nil || result.Summary.NICTotalTraffic != 100) {
			t.Fatal("explicit machine overlay missing")
		}
	}
}
