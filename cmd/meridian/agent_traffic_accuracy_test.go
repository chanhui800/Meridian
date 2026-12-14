package main

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestIndependentRXTXDeltasOnSingleDirectionReset(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	_, enrollToken, err := database.CreateControlNode(NodeCreateInput{
		Name: "rx-wrap-node", Address: "203.0.113.41", Port: 19091,
		TrafficQuota: 10 << 30, BillingMode: trafficBillingModeBidirectional, ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := database.EnrollControlNode(enrollToken, now)
	if err != nil {
		t.Fatal(err)
	}
	r1 := NodeReport{
		BootID: "sess-1", ReportSessionID: "sess-1", CounterEpoch: "boot-1:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 4_000_000_000, TXBytes: 1_000_000_000, AgentVersion: appVersion,
	}
	if _, err := database.RecordNodeReport(agentToken, r1, now); err != nil {
		t.Fatal(err)
	}
	// RX resets/wraps below previous value while TX advances cleanly by +500 MB.
	r2 := r1
	r2.Sequence = 2
	r2.RXBytes = 50_000_000
	r2.TXBytes = 1_500_000_000
	updated, err := database.RecordNodeReport(agentToken, r2, now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.PeriodTXBytes != 500_000_000 {
		t.Fatalf("PeriodTXBytes = %d, want 500000000 (healthy TX must not be dropped when RX resets)", updated.PeriodTXBytes)
	}
	if updated.PeriodRXBytes != 0 {
		t.Fatalf("PeriodRXBytes = %d, want 0", updated.PeriodRXBytes)
	}
}

func TestOfflineCrossCycleReportProratesPeriodAndKeepsLifetime(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	settings := database.currentSystemSettings()
	settings.ScheduleTimezone = 0 // UTC
	if err := database.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	beforeMidnight := time.Date(2026, time.October, 31, 20, 0, 0, 0, time.UTC)
	_, enrollToken, err := database.CreateControlNode(NodeCreateInput{
		Name: "midnight-node", Address: "203.0.113.42", Port: 19091,
		TrafficQuota: 1000, BillingMode: trafficBillingModeOutbound, ResetDay: 1,
	}, beforeMidnight)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := database.EnrollControlNode(enrollToken, beforeMidnight)
	if err != nil {
		t.Fatal(err)
	}
	r1 := NodeReport{
		BootID: "sess-m", ReportSessionID: "sess-m", CounterEpoch: "boot-m:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 0, TXBytes: 800_000, AgentVersion: appVersion,
	}
	if _, err := database.RecordNodeReport(agentToken, r1, beforeMidnight); err != nil {
		t.Fatal(err)
	}
	// Agent reconnects at Nov 1 00:01 after 4h01m offline (241m total, only 1m in Nov).
	afterMidnight := time.Date(2026, time.November, 1, 0, 1, 0, 0, time.UTC)
	r2 := r1
	r2.Sequence = 2
	r2.TXBytes = 800_000 + 241_000
	updated, err := database.RecordNodeReport(agentToken, r2, afterMidnight)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LifetimeTXBytes != 241_000 {
		t.Fatalf("LifetimeTXBytes = %d, want full 241000", updated.LifetimeTXBytes)
	}
	if updated.PeriodTXBytes != 1_000 {
		t.Fatalf("PeriodTXBytes = %d, want prorated 1000 (1/241 of cross-cycle delta)", updated.PeriodTXBytes)
	}
}

func TestWestwardTimezoneChangeDoesNotWipeMidCycleNodeUsage(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	settings := database.currentSystemSettings()
	settings.ScheduleTimezone = 480 // UTC+8
	if err := database.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Pick a reset day that is guaranteed active in both UTC+8 and UTC.
	resetDay := now.Day()
	if resetDay > 28 {
		resetDay = 1
	}
	node, enrollToken, err := database.CreateControlNode(NodeCreateInput{
		Name: "tz-node", Address: "203.0.113.43", Port: 19091,
		TrafficQuota: 1000, BillingMode: trafficBillingModeOutbound, ResetDay: resetDay,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := database.EnrollControlNode(enrollToken, now)
	if err != nil {
		t.Fatal(err)
	}
	base := NodeReport{
		BootID: "sess-tz", ReportSessionID: "sess-tz", CounterEpoch: "boot-tz:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 100, TXBytes: 100, AgentVersion: appVersion,
	}
	if _, err := database.RecordNodeReport(agentToken, base, now); err != nil {
		t.Fatal(err)
	}
	next := base
	next.Sequence = 2
	next.TXBytes = 700
	if _, err := database.RecordNodeReport(agentToken, next, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpdateControlNode(node.ID, NodeCreateInput{
		Name: "tz-node", Address: "203.0.113.43", Port: 19091,
		TrafficQuota: 1000, TrafficManualOffsetBytes: 50, BillingMode: trafficBillingModeOutbound, ResetDay: resetDay,
	}, true, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Shift ScheduleTimezone westward from UTC+8 to UTC.
	settings.ScheduleTimezone = 0
	if err := database.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if err := database.resetDueNodeCycles(now.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	after, err := database.controlNodeByID(node.ID, now.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if after.PeriodTXBytes != 600 || after.TrafficManualOffset != 50 || after.TrafficUsed != 650 {
		t.Fatalf("westward timezone shift wiped usage: periodTX=%d offset=%d used=%d, want 600/50/650",
			after.PeriodTXBytes, after.TrafficManualOffset, after.TrafficUsed)
	}
}

func TestReenrollmentResetsNICBaselinePreventsSharedKernelSpike(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	now := time.Date(2026, time.October, 15, 12, 0, 0, 0, time.UTC)
	node, enrollToken, err := database.CreateControlNode(NodeCreateInput{
		Name: "container-node", Address: "203.0.113.44", Port: 19091,
		TrafficQuota: 100 << 30, BillingMode: trafficBillingModeOutbound, ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token1, err := database.EnrollControlNode(enrollToken, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.RecordNodeReport(token1, NodeReport{
		BootID: "sess-old", ReportSessionID: "sess-old", CounterEpoch: "shared-host-boot:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 10, TXBytes: 10_000, AgentVersion: appVersion,
	}, now); err != nil {
		t.Fatal(err)
	}
	// Re-issue enrollment token and enroll a replacement container sharing the host kernel boot_id.
	_, reenrollToken, err := database.RefreshNodeEnrollment(node.ID, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, token2, err := database.EnrollControlNode(reenrollToken, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := database.RecordNodeReport(token2, NodeReport{
		BootID: "sess-new", ReportSessionID: "sess-new", CounterEpoch: "shared-host-boot:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 500_000_000, TXBytes: 500_000_000, AgentVersion: appVersion,
	}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if updated.PeriodTXBytes != 0 || updated.LifetimeTXBytes != 0 {
		t.Fatalf("re-enrollment produced phantom spike: periodTX=%d lifetimeTX=%d, want 0/0",
			updated.PeriodTXBytes, updated.LifetimeTXBytes)
	}
}

func TestDashboardSnapshotAndLocalQuotaReflectAgentTraffic(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	site, err := app.db.CreateSiteRecord(Site{
		Name:         "edge-site",
		PublicHost:   "edge-site.example",
		IngressMode:  ingressModeHost,
		TargetURL:    "http://127.0.0.1:8096",
		PlaybackMode: "direct",
		StreamHosts:  "[]",
		UAMode:       "infuse",
		TrafficQuota: 500,
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })

	// Prime Controller-local cycle usage cache before Agent traffic commits.
	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()
	initialQuotaUsage, err := app.pm.currentTrafficCycleUsage(inst, now)
	if err != nil || initialQuotaUsage != 0 {
		t.Fatalf("initial quota usage = %d err=%v, want 0", initialQuotaUsage, err)
	}

	// Assign site to an Agent node and commit +300 bytesOut (bidirectional => 600 billable bytes).
	node, enrollToken, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "edge-1", Address: "203.0.113.45", Port: 19091, BillingMode: trafficBillingModeOutbound, ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := app.db.EnrollControlNode(enrollToken, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO site_node_schedules(site_id,enabled,mode,fixed_node_id,desired_node_id,applied_node_id,dns_status,updated_at_ms)
		VALUES(?,1,'fixed',?,?,?,'active',?)
		ON CONFLICT(site_id) DO UPDATE SET enabled=1,desired_node_id=excluded.desired_node_id,applied_node_id=excluded.applied_node_id,dns_status='active'`,
		site.ID, node.ID, node.ID, node.ID, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(agentToken, NodeReport{
		BootID: "edge-sess", ReportSessionID: "edge-sess", CounterEpoch: "edge-boot:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 10, TXBytes: 10, AgentVersion: appVersion,
		SiteStats: []NodeSiteStat{{
			SiteID: site.ID, Host: site.PublicHost, RequestCount: 2,
			BytesIn: 0, BytesOut: 300, CumulativeBytesIn: 0, CumulativeBytesOut: 300, CounterEpoch: 1,
		}},
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	// While running on Agent, TrafficSnapshot must preserve DB-persisted Agent traffic (600), not stale local 0.
	snap, err := app.pm.TrafficSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	live := findLiveSite(t, snap, site.ID)
	if live.TrafficUsed != 600 || live.PersistedTraffic != 600 || snap.TotalTraffic != 600 {
		t.Fatalf("while on Agent: used=%d persisted=%d total=%d, want 600/600/600",
			live.TrafficUsed, live.PersistedTraffic, snap.TotalTraffic)
	}

	// Local quota check on the Controller must immediately see the 600 bytes committed by the Edge Agent.
	afterQuotaUsage, err := app.pm.currentTrafficCycleUsage(inst, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if afterQuotaUsage != 600 {
		t.Fatalf("Controller local currentTrafficCycleUsage = %d, want 600 after Agent commit", afterQuotaUsage)
	}

	// Even after switching back to Controller-local (schedule disabled), lifetime TrafficUsed must retain 600.
	if _, err := app.db.db.Exec(`UPDATE site_node_schedules SET enabled=0,applied_node_id=NULL,desired_node_id=NULL WHERE site_id=?`, site.ID); err != nil {
		t.Fatal(err)
	}
	snapLocal, err := app.pm.TrafficSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	liveLocal := findLiveSite(t, snapLocal, site.ID)
	if liveLocal.TrafficUsed != 600 || liveLocal.PersistedTraffic != 600 {
		t.Fatalf("after switching back to local: used=%d persisted=%d, want 600/600",
			liveLocal.TrafficUsed, liveLocal.PersistedTraffic)
	}
}

func TestAssetCacheHitBilledOnceInBidirectionalMode(t *testing.T) {
	if got := trafficBillableBytesWithCache(trafficBillingModeBidirectional, 0, 1000, 1000); got != 1000 {
		t.Fatalf("bidirectional pure cache HIT = %d, want 1000", got)
	}
	if got := trafficBillableBytesWithCache(trafficBillingModeBidirectional, 100, 1000, 400); got != 1800 {
		t.Fatalf("bidirectional mixed (100 in, 600 proxied out, 400 cache out) = %d, want 1800", got)
	}
	if got := trafficBillableBytesWithCache(trafficBillingModeOutbound, 100, 1000, 400); got != 1000 {
		t.Fatalf("outbound mixed = %d, want 1000", got)
	}

	app := newTestApp(t)
	site, err := app.db.CreateSite("cache-bill", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// 1000 bytes out, of which 600 bytes were served from local asset cache.
	if err := app.db.addTrafficWithRequestsAndCacheAt(site.ID, 0, 1000, 600, 1, now); err != nil {
		t.Fatal(err)
	}
	bi, err := app.db.SumTrafficSinceForSite(site.ID, now.Add(-time.Hour), trafficBillingModeBidirectional)
	if err != nil || bi != 1400 {
		t.Fatalf("bidirectional cycle sum = %d err=%v, want 1400 (400*2 + 600*1)", bi, err)
	}
	out, err := app.db.SumTrafficSinceForSite(site.ID, now.Add(-time.Hour), trafficBillingModeOutbound)
	if err != nil || out != 1000 {
		t.Fatalf("outbound cycle sum = %d err=%v, want 1000", out, err)
	}
}

func TestAgentQuotaReconcilesUnackedControllerCommitWithoutDoubleCount(t *testing.T) {
	runtime := &edgeAgentRuntime{
		sessionID:       "sess-ack",
		trafficCounters: map[int64]*edgeSiteTrafficCounter{},
		trafficHosts:    map[int64]string{},
		siteReported:    map[int64]ProxyRuntimeStat{},
	}
	counter := &edgeSiteTrafficCounter{epoch: 1}
	counter.cumulativeOut.Store(50)
	runtime.trafficCounters[7] = counter
	runtime.trafficHosts[7] = "media.example"

	// Simulate Controller having already committed 50 bytes (total DB cycle = 150) while Agent ACK was lost.
	route := AgentSiteRoute{
		SiteID:                   7,
		TrafficCycleUsage:        150,
		TrafficBillingMode:       trafficBillingModeOutbound,
		TrafficAckedSessionID:    "sess-ack",
		TrafficAckedCounterEpoch: 1,
		TrafficAckedBytesOut:     50,
	}
	acked := runtime.reconcileControllerAckedSiteTraffic(route, 1, ProxyRuntimeStat{})
	if acked.CumulativeBytesOut != 50 {
		t.Fatalf("reconciled acked out = %d, want 50", acked.CumulativeBytesOut)
	}
	inst := &ProxyInstance{
		trafficCounter:            counter,
		trafficCycleAuthoritative: true,
		trafficCycleMode:          trafficBillingModeOutbound,
		trafficCycleUsage:         150,
		trafficAckedCumulativeOut: acked.CumulativeBytesOut,
	}
	pm := &ProxyManager{}
	got, err := pm.currentTrafficCycleUsage(inst, time.Now())
	if err != nil || got != 150 {
		t.Fatalf("quota usage right after config refresh = %d err=%v, want 150 (no double count)", got, err)
	}
	// Next report retry gets ACKed for cumOut=50; delta against reconciled siteReported(50) must be 0.
	pending := edgeSiteStatsPending{
		current: map[int64]ProxyRuntimeStat{7: {SiteID: 7, CumulativeBytesOut: 50}},
		order:   []int64{7},
	}
	runtime.commitSiteStatsWithACK(pending, map[int64]bool{7: true})
	if runtime.siteReported[7].CumulativeBytesOut != 50 {
		t.Fatalf("siteReported = %d, want 50", runtime.siteReported[7].CumulativeBytesOut)
	}
}

func TestDashboardSnapshotAdvancesGeneratedAtMSForConcurrentLiveSample(t *testing.T) {
	app := newTestApp(t)
	base := time.Date(2026, time.October, 15, 12, 0, 0, 0, time.UTC)
	site, err := app.db.CreateSite("live-race", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	remote := map[int64]NodeSiteLiveTraffic{
		site.ID: {
			SiteID: site.ID, NodeID: 9, Running: true,
			CumulativeBytesOut: 2048,
			ReceivedAtMS:       base.Add(25 * time.Millisecond).UnixMilli(),
			RateReceivedAtMS:   base.Add(25 * time.Millisecond).UnixMilli(),
			DownloadBPS:        1024, RateValid: true, CounterDomain: 1,
		},
	}
	snap := app.pm.dashboardSnapshotFromSites([]Site{*site}, map[int64]int64{}, remote, app.db.currentSystemSettings(), base)
	if snap.GeneratedAtMS < remote[site.ID].RateReceivedAtMS {
		t.Fatalf("GeneratedAtMS=%d < RateReceivedAtMS=%d (causes false SpeedUnavailable)", snap.GeneratedAtMS, remote[site.ID].RateReceivedAtMS)
	}
	point, _ := dashboardRealtimePointFromSnapshot(snap, nil, snap.GeneratedAtMS)
	if point.SpeedUnavailable || point.DownloadBPS != 1024 {
		t.Fatalf("point SpeedUnavailable=%v DownloadBPS=%v, want false / 1024", point.SpeedUnavailable, point.DownloadBPS)
	}
}

func TestRealtimeTrendCountsFirstSampleAfterAgentRestartFromPersistedFallback(t *testing.T) {
	nowMS := time.Date(2026, time.October, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	// Prior tick came from persisted node_site_counters fallback (CounterDomain == 0, old session).
	prevSnap := &TrafficSnapshot{
		BillingMode: trafficBillingModeOutbound,
		LiveSites: []SiteTraffic{{
			ID: 1, Running: true, AgentRuntime: true, AgentNodeID: 5,
			AgentCounterDomain: 0, AgentReportSessionID: "old-sess", AgentCounterEpoch: 1,
			CumulativeBytesOut: 4_000,
		}},
	}
	_, prev := dashboardRealtimePointFromSnapshot(prevSnap, nil, nowMS)
	// Agent restarted into new-sess with CounterDomain=1 and first report 10_000 bytes.
	nextSnap := &TrafficSnapshot{
		BillingMode: trafficBillingModeOutbound,
		LiveSites: []SiteTraffic{{
			ID: 1, Running: true, AgentRuntime: true, AgentNodeID: 5,
			AgentCounterDomain: 1, AgentReportSessionID: "new-sess", AgentCounterEpoch: 1,
			CumulativeBytesOut: 10_000, AgentSampledAtMS: nowMS + 2000,
			AgentReceivedAtMS: nowMS + 2000, AgentRateReceivedAtMS: nowMS + 2000, AgentRateValid: true,
		}},
	}
	point, _ := dashboardRealtimePointFromSnapshot(nextSnap, prev, nowMS+2000)
	if point.BytesOut != 10_000 {
		t.Fatalf("first sample after restart BytesOut = %d, want full 10000 (not 6000)", point.BytesOut)
	}
}

func TestTelegramNodeStatsResetsDueCycleAndUsesNodeBillingMode(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	settings := database.currentSystemSettings()
	settings.ScheduleTimezone = 0
	settings.TrafficBillingMode = trafficBillingModeBidirectional // site global = bidirectional
	if err := database.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	oct := time.Date(2026, time.October, 15, 12, 0, 0, 0, time.UTC)
	site, err := database.CreateSite("tg-site", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	node, enrollToken, err := database.CreateControlNode(NodeCreateInput{
		Name: "tg-node", Address: "203.0.113.46", Port: 19091,
		TrafficQuota: 10000, BillingMode: trafficBillingModeOutbound, ResetDay: 1,
	}, oct)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := database.EnrollControlNode(enrollToken, oct)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.RecordNodeReport(agentToken, NodeReport{
		BootID: "tg-s", ReportSessionID: "tg-s", CounterEpoch: "tg-b:eth0",
		Sequence: 1, InterfaceName: "eth0", RXBytes: 100, TXBytes: 100, AgentVersion: appVersion,
	}, oct); err != nil {
		t.Fatal(err)
	}
	if _, err := database.RecordNodeReport(agentToken, NodeReport{
		BootID: "tg-s", ReportSessionID: "tg-s", CounterEpoch: "tg-b:eth0",
		Sequence: 2, InterfaceName: "eth0", RXBytes: 600, TXBytes: 600, AgentVersion: appVersion,
	}, oct.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Insert today's node_site_traffic_logs on Nov 2 (node is offline since Oct 15).
	nov2 := time.Date(2026, time.November, 2, 12, 0, 0, 0, time.UTC)
	todayStart := time.Date(2026, time.November, 2, 0, 0, 0, 0, time.UTC)
	tomorrow := todayStart.AddDate(0, 0, 1)
	if _, err := database.db.Exec(`INSERT INTO node_site_traffic_logs(node_id,site_id,bytes_in,bytes_out,cache_bytes_out,requests,recorded_at_ms)
		VALUES(?,?,100,400,0,1,?)`, node.ID, site.ID, nov2.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	stats, err := database.telegramReportNodeStats(nov2, todayStart, tomorrow, trafficBillingModeBidirectional, false)
	if err != nil || len(stats) != 1 {
		t.Fatalf("telegramReportNodeStats len=%d err=%v", len(stats), err)
	}
	if stats[0].CycleTraffic != 0 {
		t.Fatalf("offline node CycleTraffic after Nov 1 reset = %d, want 0", stats[0].CycleTraffic)
	}
	if stats[0].TodayTraffic != 400 {
		t.Fatalf("outbound node TodayTraffic = %d, want 400 (node billing mode, not global bidirectional 1000)", stats[0].TodayTraffic)
	}
}

func TestEdgeQuiesceCloseInvokesFinalFlushOnceUnlessRevoked(t *testing.T) {
	var flushed atomic.Int32
	rt := &edgeAgentRuntime{
		onQuiescedFlush: func() { flushed.Add(1) },
	}
	if err := rt.close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.close(); err != nil {
		t.Fatal(err)
	}
	if flushed.Load() != 1 {
		t.Fatalf("flushed = %d, want 1", flushed.Load())
	}

	var revokedFlushed atomic.Int32
	revokedRT := &edgeAgentRuntime{
		onQuiescedFlush: func() { revokedFlushed.Add(1) },
	}
	revokedRT.revoked.Store(true)
	if err := revokedRT.close(); err != nil {
		t.Fatal(err)
	}
	if revokedFlushed.Load() != 0 {
		t.Fatalf("revoked runtime must skip final flush, got %d", revokedFlushed.Load())
	}
}
