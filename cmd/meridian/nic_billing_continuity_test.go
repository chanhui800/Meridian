package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOfflineNodeCalibrationRequiresResumedReport(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	input := NodeCreateInput{Name: "calibration", BillingMode: "outbound", ResetDay: 1, TrafficQuota: 100 << 30}
	n, invite, err := db.CreateControlNode(input, at)
	if err != nil {
		t.Fatal(err)
	}
	_, agent, err := db.EnrollControlNode(invite, at)
	if err != nil {
		t.Fatal(err)
	}
	cal := int64(0)
	input.CalibratedUsedBytes = &cal
	if _, err := db.UpdateControlNode(n.ID, input, true, at); err != nil {
		t.Fatalf("initial calibration without a baseline: %v", err)
	}
	report := func(seq, tx int64, when time.Time) ControlNode {
		t.Helper()
		node, err := db.RecordNodeReport(agent, NodeReport{BootID: "same-process", InterfaceName: "eth0", CounterEpoch: "boot:eth0", TXBytes: tx << 30, Sequence: seq}, when)
		if err != nil {
			t.Fatal(err)
		}
		return node
	}
	report(1, 100, at)
	if report(2, 140, at.Add(5*time.Second)).TrafficUsed != 40<<30 {
		t.Fatal("incorrect initial usage")
	}
	later := at.Add(time.Hour)
	cal = 70 << 30
	if _, err := db.UpdateControlNode(n.ID, input, true, later); !errors.Is(err, errOfflineCalibration) {
		t.Fatalf("offline calibration: %v", err)
	}
	// Retry of an acknowledged snapshot does not establish a new NIC sample.
	if duplicate := report(2, 140, later); duplicate.Status != "offline" {
		t.Fatalf("duplicate changed sample freshness: %s", duplicate.Status)
	}
	if _, err := db.UpdateControlNode(n.ID, input, true, later.Add(time.Second)); !errors.Is(err, errOfflineCalibration) {
		t.Fatalf("calibration after delayed retry: %v", err)
	}
	if recovered := report(3, 171, later.Add(time.Minute)); recovered.Depleted || recovered.TrafficUsed != 71<<30 || recovered.LifetimeTXBytes != 71<<30 {
		t.Fatalf("recovery double counted: used=%d life=%d", recovered.TrafficUsed, recovered.LifetimeTXBytes)
	}
	if updated, err := db.UpdateControlNode(n.ID, input, true, later.Add(time.Minute+time.Second)); err != nil || updated.TrafficUsed != cal {
		t.Fatalf("fresh calibration: used=%d err=%v", updated.TrafficUsed, err)
	}
}

func TestNICPartialLossAndDirectionalResetAcrossPlanes(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, err := db.db.Exec(`UPDATE host_traffic_state SET billing_interfaces='a,b',billing_mode='outbound' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	n, invite, err := db.CreateControlNode(NodeCreateInput{Name: "multi", BillingMode: "outbound", BillingInterfaces: []string{"a", "b"}}, at)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := db.EnrollControlNode(invite, at)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &edgeAgentRuntime{}
	runtime.supportsNICCounters.Store(true)
	pm := &ProxyManager{}
	var liveRX, liveTX int64
	for index, step := range []struct {
		devices []nicDeviceCounter
		rx, tx  int64
	}{
		{[]nicDeviceCounter{{"a", "boot:a", 30, 100}, {"b", "boot:b", 10, 20}}, 0, 0},
		{[]nicDeviceCounter{{"a", "boot:a", 40, 200}}, 10, 100},
		{[]nicDeviceCounter{{"a", "boot:a", 50, 300}, {"b", "boot:b", 10, 20}}, 20, 200},
		// A resets RX and B resets TX: neither may obscure the healthy leg.
		{[]nicDeviceCounter{{"a", "boot:a", 1, 310}, {"b", "boot:b", 19, 1}}, 29, 210},
		{[]nicDeviceCounter{{"a", "boot:a", 3, 315}, {"b", "boot:b", 20, 4}}, 32, 218},
		{[]nicDeviceCounter{{"a", "next:a", 1000, 2000}, {"b", "next:b", 1000, 2000}}, 32, 218},
	} {
		now := at.Add(time.Duration(index) * 5 * time.Second)
		s := hostNICSample{Counters: step.devices}
		for _, dev := range step.devices {
			s.Interfaces = append(s.Interfaces, dev.Name)
			s.RXBytes += dev.RX
			s.TXBytes += dev.TX
		}
		s.InterfaceName = strings.Join(s.Interfaces, "+")
		s.CounterEpoch = step.devices[0].Epoch + ":" + s.InterfaceName
		if err := db.RecordHostNICSample(s, now); err != nil {
			t.Fatal(err)
		}
		seq := int64(index + 1)
		full := NodeReport{BootID: "process", ReportSessionID: "process", Sequence: seq, CounterEpoch: s.CounterEpoch, InterfaceName: s.InterfaceName, RXBytes: s.RXBytes, TXBytes: s.TXBytes, NICCounters: s.Counters}
		node, err := db.RecordNodeReport(token, full, now)
		if err != nil {
			t.Fatal(err)
		}
		host, err := db.GetHostTrafficState(now)
		if err != nil || host.PeriodRXBytes != step.rx || host.TrafficUsed != step.tx || node.PeriodRXBytes != step.rx || node.TrafficUsed != step.tx {
			t.Fatalf("step %d host=%d/%d node=%d/%d err=%v", seq, host.PeriodRXBytes, host.TrafficUsed, node.PeriodRXBytes, node.TrafficUsed, err)
		}
		live := NodeLiveReport{ReportSessionID: "process", Sequence: seq, TelemetrySequence: seq, SampledAtMS: now.UnixMilli()}
		runtime.fillLiveNICReport(&live, s)
		if err := validateNodeLiveReport(live, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := db.recordNodeLiveReport(n.ID, live, now); err != nil {
			t.Fatal(err)
		}
		cluster, err := db.ClusterNICSummary(now)
		if err != nil {
			t.Fatal(err)
		}
		p := dashboardTrendPoint{TimestampMS: now.UnixMilli()}
		pm.applyRealtimeNICOverlay(&p, &TrafficSnapshot{ClusterNIC: &cluster}, nil)
		if live.NICDownloadBPS != float64(step.rx-liveRX)/5 || live.NICUploadBPS != float64(step.tx-liveTX)/5 {
			t.Fatalf("step %d rate=%f/%f", seq, live.NICDownloadBPS, live.NICUploadBPS)
		}
		liveRX += p.NICRXBytes
		liveTX += p.NICTXBytes
		if liveRX != step.rx || liveTX != step.tx {
			t.Fatalf("step %d live=%d/%d", seq, liveRX, liveTX)
		}
	}
	_, totals, err := db.QueryNICTrafficBucketsByMode("all", at.UnixMilli(), at.Add(time.Minute).UnixMilli(), 60, nil)
	if err != nil || totals[n.ID].TXBytes != 218 || totals[0].TXBytes != 218 {
		t.Fatalf("history=%+v err=%v", totals, err)
	}
}

func TestNICHistoryUsesRetiringNodeMode(t *testing.T) {
	a := newTestApp(t)
	at := time.Now().Truncate(time.Minute)
	n, _, err := a.db.CreateControlNode(NodeCreateInput{Name: "retiring", BillingMode: "outbound"}, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.db.Exec(`INSERT INTO node_nic_traffic_logs(node_id,rx_bytes,tx_bytes,recorded_at_ms) VALUES(?,900,100,?)`, n.ID, at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	query := func(want int64) {
		t.Helper()
		base := &dashboardTrendsResponse{Mode: "history", StartMS: at.UnixMilli(), EndMS: at.Add(time.Minute).UnixMilli(), BucketSeconds: 60, Points: []dashboardTrendPoint{{TimestampMS: at.UnixMilli()}}}
		result, err := a.pm.overlayDashboardTrendsNIC(base, "all", at)
		if err != nil {
			t.Fatal(err)
		}
		if result.Summary.NICTotalTraffic != want || result.Points[0].NICTrafficBytes != want {
			t.Fatalf("history total=%d bucket=%d want=%d", result.Summary.NICTotalTraffic, result.Points[0].NICTrafficBytes, want)
		}
	}
	query(100)
	if _, err := a.db.MarkNodeDeletionPending(n.ID, at); err != nil {
		t.Fatal(err)
	}
	query(100)
	if err := a.db.ForceDeletePendingNode(n.ID); err != nil {
		t.Fatal(err)
	}
	query(0)
}

func TestNICCounterNegotiationAndStrictControllerRollback(t *testing.T) {
	rt := &edgeAgentRuntime{}
	sample := hostNICSample{InterfaceName: "eth0", CounterEpoch: "boot:eth0", TXBytes: 11, Counters: []nicDeviceCounter{{"eth0", "boot:eth0", 0, 11}}}
	var live NodeLiveReport
	rt.fillLiveNICReport(&live, sample)
	if len(live.NICCounters) != 0 || live.TXBytes != 11 {
		t.Fatal("old controller must receive only aggregate counters")
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["sequence"] != float64(23) || body["tx_bytes"] != float64(11) {
			t.Error("retry changed the report")
		}
		if _, ok := body["nic_counters"]; ok {
			w.Header().Set(agentRequestProtocolHeader, "1")
			(&App{}).jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		(&App{}).jsonOK(w, edgeReportAck{Accepted: true})
	}))
	defer srv.Close()
	ack, downgraded, err := edgeReportHTTP(t.Context(), srv.Client(), srv.URL, "synthetic", NodeReport{Sequence: 23, TXBytes: 11, NICCounters: sample.Counters})
	if err != nil || !ack.Accepted || !ack.omitNICCounters || downgraded || calls.Load() != 2 {
		t.Fatalf("retry failed: calls=%d err=%v", calls.Load(), err)
	}
}

func TestTimezoneRebasePreservesMachineAlertHistoryAndLeases(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	now := time.Now()
	settings := db.currentSystemSettings()
	// Pick a reset day far from the clock change to isolate a pure rebase.
	day := 1
	if now.UTC().Day() < 4 || now.UTC().Day() > 26 {
		day = 15
	}
	if _, _, err := db.CreateControlNode(NodeCreateInput{Name: "metered", TrafficQuota: 100, TrafficManualOffsetBytes: 85, ResetDay: day}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE host_traffic_state SET reset_day=?,cycle_started_at_ms=?,traffic_quota=100,traffic_manual_offset_bytes=85 WHERE id=1`, day, nodeCycleStart(now, day, settings.ScheduleTimezone)); err != nil {
		t.Fatal(err)
	}
	scan := func(at time.Time) []telegramTrafficAlert {
		t.Helper()
		candidates, _, err := db.scanTelegramTrafficAlerts(at)
		if err != nil {
			t.Fatal(err)
		}
		pending, err := db.pendingTelegramTrafficAlerts(candidates)
		if err != nil {
			t.Fatal(err)
		}
		return pending
	}
	setUsage := func(amount int) {
		t.Helper()
		if _, err := db.db.Exec(`UPDATE host_traffic_state SET traffic_manual_offset_bytes=?`, amount); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec(`UPDATE control_nodes SET traffic_manual_offset_bytes=?`, amount); err != nil {
			t.Fatal(err)
		}
	}
	shift := func() {
		t.Helper()
		settings.ScheduleTimezone -= 60
		if err := db.saveSystemSettings(settings); err != nil {
			t.Fatal(err)
		}
	}
	initial := scan(now)
	if len(initial) != 2 {
		t.Fatalf("initial machine alerts: %d", len(initial))
	}
	for _, a := range initial {
		if err := db.recordTelegramTrafficAlert(a, now); err != nil {
			t.Fatal(err)
		}
	}
	shift()
	if got := scan(now); len(got) != 0 {
		t.Fatalf("timezone change repeated delivered alerts: %+v", got)
	}
	setUsage(90)
	next := scan(now)
	if len(next) != 2 || initial[0].cycleStartMS == next[0].cycleStartMS || initial[1].cycleStartMS == next[1].cycleStartMS {
		t.Fatalf("expected new step and rebased boundaries: %+v", next)
	}
	claim := func(a telegramTrafficAlert, when time.Time, expected bool) telegramTrafficAlertClaim {
		t.Helper()
		lease, ok, err := db.claimTelegramTrafficAlert(a, when)
		if err != nil || ok != expected {
			t.Fatalf("%s claim=%v want=%v err=%v", a.kind, ok, expected, err)
		}
		return lease
	}
	first, second := claim(next[0], now, true), claim(next[1], now, true)
	shift()
	for _, a := range scan(now) {
		claim(a, now, false)
	}
	if err := db.recordTelegramTrafficAlertClaim(next[0], first, now); err != nil {
		t.Fatal(err)
	}
	if err := db.retryTelegramTrafficAlert(next[1], second, now); err != nil {
		t.Fatal(err)
	}
	shift()
	pending := scan(now)
	if len(pending) != 1 || pending[0].kind != next[1].kind {
		t.Fatalf("old delivery and retry did not survive the rebase: %+v", pending)
	}
	claim(pending[0], now.Add(time.Second), false)
	claim(pending[0], now.Add(2*time.Minute), true)
	// A real rollover must rearm both resources at the lower threshold.
	later := now.AddDate(0, 2, 0)
	if got := scan(later); len(got) != 0 {
		t.Fatalf("unexpected reset usage: %+v", got)
	}
	setUsage(85)
	if got := scan(later); len(got) != 2 {
		t.Fatalf("new period was not rearmed: %+v", got)
	}
}

func TestTimezoneRebasePreservesSiteAlertHistoryAndLeases(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	now := time.Now()
	day := 1
	if now.UTC().Day() < 4 || now.UTC().Day() > 26 {
		day = 15
	}
	settings := db.currentSystemSettings()
	settings.TrafficResetDay = day
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	site, err := db.CreateSiteRecord(Site{Name: "metered-site", IngressMode: ingressModeHost, PublicHost: "site-alert.example.test", TargetURL: "https://origin.example.test", TrafficQuota: 200, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.addTrafficWithRequestsAt(site.ID, 85, 0, 1, now); err != nil {
		t.Fatal(err)
	}
	scanSite := func(at time.Time) []telegramTrafficAlert {
		t.Helper()
		candidates, _, err := db.scanTelegramTrafficAlerts(at)
		if err != nil {
			t.Fatal(err)
		}
		pending, err := db.pendingTelegramTrafficAlerts(candidates)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]telegramTrafficAlert, 0, len(pending))
		for _, a := range pending {
			if a.kind == "site" {
				out = append(out, a)
			}
		}
		return out
	}
	initial := scanSite(now)
	if len(initial) != 1 || initial[0].bucket != 85 {
		t.Fatalf("initial site alerts: %+v", initial)
	}
	if err := db.recordTelegramTrafficAlert(initial[0], now); err != nil {
		t.Fatal(err)
	}
	settings.ScheduleTimezone -= 60
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if got := scanSite(now); len(got) != 0 {
		t.Fatalf("timezone shift repeated delivered site alert: %+v", got)
	}
	if err := db.addTrafficWithRequestsAt(site.ID, 5, 0, 1, now); err != nil {
		t.Fatal(err)
	}
	escalated := scanSite(now)
	if len(escalated) != 1 || escalated[0].bucket != 90 || escalated[0].alertCycleID != initial[0].cycleStartMS {
		t.Fatalf("expected escalated site alert pinned to original cycle: %+v", escalated)
	}
	if _, ok, err := db.claimTelegramTrafficAlert(escalated[0], now); err != nil || !ok {
		t.Fatalf("claim escalated site alert: ok=%v err=%v", ok, err)
	}
	settings.ScheduleTimezone -= 60
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.claimTelegramTrafficAlert(scanSite(now)[0], now); err != nil || ok {
		t.Fatalf("active site alert lease should survive second timezone shift: ok=%v err=%v", ok, err)
	}
}

func TestNICSchema70UpgradeRetainsBaselinesAndDeliveryState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billing.db")
	open := func() *DB {
		t.Helper()
		db, err := openDB(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	defer func() { db.Close() }()
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	n, invite, err := db.CreateControlNode(NodeCreateInput{Name: "upgrade", BillingMode: "outbound", TrafficQuota: 100, ResetDay: 1}, at)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := db.EnrollControlNode(invite, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE host_traffic_state SET traffic_quota=100,billing_mode='outbound' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	record := func(seq, raw, want int64, devices []nicDeviceCounter) {
		t.Helper()
		now := at.Add(time.Duration(seq) * time.Second)
		sample := hostNICSample{InterfaceName: "eth0", CounterEpoch: "boot:eth0", TXBytes: raw, Counters: devices}
		if err := db.RecordHostNICSample(sample, now); err != nil {
			t.Fatal(err)
		}
		node, err := db.RecordNodeReport(token, NodeReport{BootID: "process", Sequence: seq, CounterEpoch: sample.CounterEpoch, InterfaceName: sample.InterfaceName, TXBytes: raw, NICCounters: devices}, now)
		if err != nil {
			t.Fatal(err)
		}
		host, err := db.GetHostTrafficState(now)
		if err != nil || host.TrafficUsed != want || node.TrafficUsed != want || node.ID != n.ID {
			t.Fatalf("sample %d host=%d node=%d want=%d err=%v", seq, host.TrafficUsed, node.TrafficUsed, want, err)
		}
	}
	record(1, 100, 0, nil)
	record(2, 185, 85, nil)
	alerts, _, err := db.scanTelegramTrafficAlerts(at.Add(2 * time.Second))
	if err != nil || len(alerts) != 2 {
		t.Fatalf("seed alerts=%d err=%v", len(alerts), err)
	}
	for _, a := range alerts {
		if err := db.recordTelegramTrafficAlert(a, at.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.Exec(`ALTER TABLE host_traffic_state DROP COLUMN last_nic_counters;
		ALTER TABLE host_traffic_state DROP COLUMN alert_cycle_id;
		ALTER TABLE control_nodes DROP COLUMN last_nic_counters;
		ALTER TABLE control_nodes DROP COLUMN alert_cycle_id;
		PRAGMA user_version=70;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	var version int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != databaseSchemaVersion || version < 71 {
		t.Fatalf("upgrade version=%d err=%v", version, err)
	}
	record(3, 186, 86, []nicDeviceCounter{{"eth0", "boot:eth0:2", 0, 186}})
	db.Close()
	db = open()
	record(4, 187, 87, []nicDeviceCounter{{"eth0", "boot:eth0:2", 0, 187}})
	alerts, _, err = db.scanTelegramTrafficAlerts(at.Add(4 * time.Second))
	if err != nil || len(alerts) != 2 {
		t.Fatalf("after upgrade alerts=%d err=%v", len(alerts), err)
	}
	if pending, err := db.pendingTelegramTrafficAlerts(alerts); err != nil || len(pending) != 0 {
		t.Fatalf("delivery state lost: %+v err=%v", pending, err)
	}
}
