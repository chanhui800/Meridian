package main

import (
	"fmt"
	"testing"
	"time"
)

func sumDashboardTrend(points []dashboardTrendPoint) (traffic, requests int64) {
	for _, point := range points {
		traffic += point.Traffic
		requests += point.Requests
	}
	return traffic, requests
}

func TestDashboardTrendsAggregateAllAndSingleSite(t *testing.T) {
	app := newTestApp(t)
	first, err := app.db.CreateSite("first", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite first: %v", err)
	}
	second, err := app.db.CreateSite("second", freePort(t), "http://127.0.0.1:8097", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite second: %v", err)
	}
	now := time.Now().In(time.Local)
	if err := app.db.addTrafficWithRequestsAt(first.ID, 100, 200, 3, now.Add(-10*time.Minute)); err != nil {
		t.Fatalf("add first traffic: %v", err)
	}
	if err := app.db.addTrafficWithRequestsAt(second.ID, 50, 50, 2, now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("add second traffic: %v", err)
	}
	inst := &ProxyInstance{Site: *first}
	inst.bytesIn.Store(10)
	inst.bytesOut.Store(20)
	inst.pendingRequests.Store(1)
	app.pm.proxies[first.ID] = inst

	all, err := app.pm.dashboardTrends(nil, "hour")
	if err != nil {
		t.Fatalf("dashboardTrends all: %v", err)
	}
	if all.SiteID != "all" || all.Range != "hour" || all.BucketSeconds != 60 || len(all.Points) != 60 {
		t.Fatalf("all metadata = %+v", all)
	}
	if all.AsOfMS <= 0 {
		t.Fatalf("dashboard trend is missing its history snapshot cutoff: %+v", all)
	}
	traffic, requests := sumDashboardTrend(all.Points)
	if traffic != 860 || requests != 6 {
		t.Fatalf("all totals = traffic %d requests %d, want 860/6", traffic, requests)
	}
	if len(all.SiteSeries) != 2 || all.SiteSeries[0].SiteName != "first" || all.SiteSeries[1].SiteName != "second" {
		t.Fatalf("all site series = %+v, want both named sites", all.SiteSeries)
	}
	firstTraffic, firstRequests := sumDashboardTrend(all.SiteSeries[0].Points)
	secondTraffic, secondRequests := sumDashboardTrend(all.SiteSeries[1].Points)
	if firstTraffic != 660 || firstRequests != 4 || secondTraffic != 200 || secondRequests != 2 {
		t.Fatalf("all site series totals = first %d/%d second %d/%d, want 660/4 and 200/2", firstTraffic, firstRequests, secondTraffic, secondRequests)
	}

	single, err := app.pm.dashboardTrends(&first.ID, "hour")
	if err != nil {
		t.Fatalf("dashboardTrends single: %v", err)
	}
	traffic, requests = sumDashboardTrend(single.Points)
	if traffic != 660 || requests != 4 {
		t.Fatalf("single totals = traffic %d requests %d, want 660/4", traffic, requests)
	}
	last := single.Points[len(single.Points)-1]
	if last.Traffic < 60 || last.Requests < 1 {
		t.Fatalf("current bucket = %+v, want pending traffic and request", last)
	}
	if len(single.SiteSeries) != 1 || single.SiteSeries[0].SiteID != first.ID || single.SiteSeries[0].SiteName != "first" {
		t.Fatalf("single site series = %+v, want first only", single.SiteSeries)
	}
}

func TestDashboardTrendCacheHasHardEntryLimit(t *testing.T) {
	pm := &ProxyManager{trendCache: make(map[string]dashboardTrendCacheEntry)}
	expires := time.Now().Add(time.Hour)
	for i := 0; i < maxDashboardTrendCacheEntries; i++ {
		pm.cacheDashboardTrend(fmt.Sprintf("trend-%d", i), &dashboardTrendsResponse{}, expires.Add(time.Duration(i)*time.Second))
	}
	pm.cacheDashboardTrend("trend-new", &dashboardTrendsResponse{}, expires.Add(2*time.Hour))
	if len(pm.trendCache) != maxDashboardTrendCacheEntries {
		t.Fatalf("trend cache size=%d, want=%d", len(pm.trendCache), maxDashboardTrendCacheEntries)
	}
	if pm.dashboardTrendCached("trend-0", time.Now()) != nil {
		t.Fatal("oldest trend cache entry was not evicted at the hard limit")
	}
	if pm.dashboardTrendCached("trend-new", time.Now()) == nil {
		t.Fatal("newest trend cache entry was evicted")
	}
}

func TestDashboardTrendRangesAndMonthlyTraffic(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("monthly", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	now := time.Now().In(time.Local)
	if err := app.db.addTrafficWithRequestsAt(site.ID, 70, 30, 2, now.Add(-time.Minute)); err != nil {
		t.Fatalf("add traffic: %v", err)
	}
	inst := &ProxyInstance{Site: *site}
	inst.Site.TrafficUsed = 100
	inst.persistedTraffic.Store(100)
	inst.bytesIn.Store(5)
	inst.bytesOut.Store(15)
	app.pm.proxies[site.ID] = inst

	for rangeName, expectedPoints := range map[string]int{"realtime": 30, "hour": 60, "6h": 72, "day": 24, "7d": 168} {
		trend, err := app.pm.dashboardTrends(nil, rangeName)
		if err != nil {
			t.Fatalf("range %s: %v", rangeName, err)
		}
		if len(trend.Points) != expectedPoints {
			t.Fatalf("range %s points = %d, want %d", rangeName, len(trend.Points), expectedPoints)
		}
	}
	monthName, monthStart, monthEnd, monthBucket, err := dashboardTrendWindowWithLocation("month", now, time.Time{}, time.Time{}, time.Local)
	if err != nil {
		t.Fatalf("month range: %v", err)
	}
	if monthName != "month" || monthStart.Day() != 1 || monthStart.Hour() != 0 || !monthEnd.After(now) || monthBucket <= 0 {
		t.Fatalf("month window = name %q start %s end %s bucket %s", monthName, monthStart, monthEnd, monthBucket)
	}
	monthTrend, err := app.pm.dashboardTrends(nil, "month")
	if err != nil {
		t.Fatalf("month dashboardTrends: %v", err)
	}
	if monthTrend.Range != "month" || len(monthTrend.Points) == 0 {
		t.Fatalf("month metadata = %+v", monthTrend)
	}
	if _, err := app.pm.dashboardTrends(nil, "invalid"); err == nil {
		t.Fatal("invalid range accepted")
	}

	snapshot, err := app.pm.TrafficSnapshot()
	if err != nil {
		t.Fatalf("TrafficSnapshot: %v", err)
	}
	if snapshot.MonthlyTraffic != 240 || snapshot.TotalTraffic != 240 {
		t.Fatalf("snapshot traffic = monthly %d total %d, want 240/240", snapshot.MonthlyTraffic, snapshot.TotalTraffic)
	}
	if len(snapshot.LiveSites) != 1 || snapshot.LiveSites[0].MonthlyTraffic != 240 {
		t.Fatalf("site monthly traffic = %+v, want 240", snapshot.LiveSites)
	}
}

func TestDashboardTrendCustomWindowUsesMinutePrecisionAndAggregates(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("custom", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	now := time.Now().In(time.Local).Truncate(time.Minute)
	start := now.Add(-10 * time.Minute)
	end := now
	if err := app.db.addTrafficWithRequestsAt(site.ID, 100, 40, 3, start.Add(4*time.Minute+10*time.Second)); err != nil {
		t.Fatalf("add custom traffic: %v", err)
	}

	trend, err := app.pm.dashboardTrends(&site.ID, "custom", start.Add(17*time.Second), end.Add(42*time.Second))
	if err != nil {
		t.Fatalf("custom dashboardTrends: %v", err)
	}
	if trend.Range != "custom" || trend.BucketSeconds != 60 || len(trend.Points) != 10 {
		t.Fatalf("custom metadata = %+v", trend)
	}
	if trend.StartMS != start.UnixMilli() || trend.EndMS != end.UnixMilli() {
		t.Fatalf("custom bounds = %d/%d, want %d/%d", trend.StartMS, trend.EndMS, start.UnixMilli(), end.UnixMilli())
	}
	traffic, requests := sumDashboardTrend(trend.Points)
	if traffic != 280 || requests != 3 {
		t.Fatalf("custom totals = traffic %d requests %d, want 280/3", traffic, requests)
	}
}

func TestDashboardTrendCustomWindowValidation(t *testing.T) {
	now := time.Now().In(time.Local)
	if _, _, _, _, err := dashboardTrendWindowWithCustom("custom", now, now, now); err == nil {
		t.Fatal("equal custom bounds accepted")
	}
	if _, _, _, _, err := dashboardTrendWindowWithCustom("custom", now, now.Add(-367*24*time.Hour), now); err == nil {
		t.Fatal("custom range over 366 days accepted")
	}
	parsed, err := parseDashboardTrendCustomTime("2026-08-18T12:34", time.FixedZone("UTC+08:00", 8*60*60))
	if err != nil || parsed.Minute() != 34 || parsed.Hour() != 12 {
		t.Fatalf("parse custom time = %v, %v", parsed, err)
	}
	if _, err := parseDashboardTrendCustomTime("2026-08-18 12:34", time.FixedZone("UTC+08:00", 8*60*60)); err == nil {
		t.Fatal("invalid custom time format accepted")
	}
}

func TestDashboardTrendMonthMatchesTrafficSnapshotWithAgentLiveAndLegacyRows(t *testing.T) {
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = []byte("dashboard-trend-test-jwt-secret-0123456789")
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	app := newTestApp(t)
	now := time.Now().In(time.Local)
	// Ensure month start is at least 2 minutes in the past for test stability
	localSite, err := app.db.CreateSite("local-sync", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite local: %v", err)
	}
	// Insert a legacy row with recorded_at_ms = 0 inside the current month
	legacyMinute := trafficMinuteBucket(now)
	if _, err := app.db.db.Exec(
		`INSERT INTO traffic_logs (site_id, bytes_in, bytes_out, requests, recorded_at, recorded_at_ms) VALUES (?,?,?,?,?,0)`,
		localSite.ID, 120, 280, 4, legacyMinute,
	); err != nil {
		t.Fatalf("insert legacy traffic_logs row: %v", err)
	}
	if _, err := app.db.db.Exec(
		`UPDATE sites SET traffic_used=traffic_used+400, traffic_used_in=traffic_used_in+120, traffic_used_out=traffic_used_out+280 WHERE id=?`,
		localSite.ID,
	); err != nil {
		t.Fatalf("update site lifetime totals: %v", err)
	}

	// Local pending counters
	inst := &ProxyInstance{Site: *localSite}
	inst.bytesIn.Store(25)
	inst.bytesOut.Store(75)
	inst.pendingRequests.Store(2)
	app.pm.proxies[localSite.ID] = inst

	// Agent site with persisted full report + newer unpersisted live report requests
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "trend-sync-agent", Address: "203.0.113.91", Port: 9091}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatalf("EnrollControlNode: %v", err)
	}
	agentSite, err := app.db.CreateSiteRecord(Site{Name: "agent-sync", PublicHost: "agent-sync.example.test", IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:18081"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(agentSite.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatalf("SaveSiteNodeSchedule: %v", err)
	}
	if _, err := app.db.db.Exec(`UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=?,dns_status='active' WHERE site_id=?`, node.ID, node.ID, agentSite.ID); err != nil {
		t.Fatalf("apply schedule: %v", err)
	}
	if _, err := app.db.RecordNodeReport(token, NodeReport{
		BootID:          "sync-boot",
		ReportSessionID: "sync-session",
		CounterEpoch:    "sync-counter",
		Sequence:        1,
		InterfaceName:   "eth0",
		SiteStats:       []NodeSiteStat{{Host: agentSite.PublicHost, RequestCount: 10, LastRequestAtMS: now.UnixMilli(), LastStatus: 200, BytesIn: 100, BytesOut: 300, CumulativeBytesIn: 100, CumulativeBytesOut: 300, CounterEpoch: 1}},
	}, now); err != nil {
		t.Fatalf("RecordNodeReport: %v", err)
	}
	if _, _, err := app.db.recordNodeLiveReport(node.ID, NodeLiveReport{
		ReportSessionID: "sync-session", CounterEpoch: "sync-counter", Sequence: 2,
		SampledAtMS: now.UnixMilli(),
		SiteStats:   []NodeLiveSiteTraffic{{SiteID: agentSite.ID, Host: agentSite.PublicHost, CumulativeBytesIn: 100, CumulativeBytesOut: 300, Requests: 15, CounterEpoch: 1}},
	}, now); err != nil {
		t.Fatalf("recordNodeLiveReport: %v", err)
	}

	// Prime cache first, then add more persisted traffic to verify version-based invalidation
	if _, err := app.pm.dashboardTrends(nil, "month"); err != nil {
		t.Fatalf("initial month trends: %v", err)
	}
	if err := app.db.addTrafficWithRequestsAt(localSite.ID, 50, 50, 3, now); err != nil {
		t.Fatalf("add extra persisted traffic: %v", err)
	}

	trend, err := app.pm.dashboardTrends(nil, "month")
	if err != nil {
		t.Fatalf("month trends: %v", err)
	}
	snapshot, err := app.pm.TrafficSnapshot()
	if err != nil {
		t.Fatalf("TrafficSnapshot: %v", err)
	}
	pointTraffic, pointRequests := sumDashboardTrend(trend.Points)
	if pointTraffic != snapshot.MonthlyTraffic || trend.Summary.TotalTraffic != snapshot.MonthlyTraffic {
		t.Fatalf("month trend traffic=%d summary=%d, want snapshot.MonthlyTraffic=%d", pointTraffic, trend.Summary.TotalTraffic, snapshot.MonthlyTraffic)
	}
	if pointRequests != snapshot.MonthlyRequests || trend.Summary.TotalRequests != snapshot.MonthlyRequests {
		t.Fatalf("month trend requests=%d summary=%d, want snapshot.MonthlyRequests=%d", pointRequests, trend.Summary.TotalRequests, snapshot.MonthlyRequests)
	}
	if trend.Mode != "history" {
		t.Fatalf("month trend mode=%q, want history", trend.Mode)
	}
}

func TestDashboardTrendPartialBucketSpeedFloorPreventsBoundarySpike(t *testing.T) {
	loc := time.FixedZone("UTC+08:00", 8*3600)
	start := time.Date(2026, 9, 12, 13, 0, 0, 0, loc)
	end := time.Date(2026, 9, 12, 15, 0, 0, 0, loc)
	// 1 second into the 14:00-15:00 bucket
	now := time.Date(2026, 9, 12, 14, 0, 1, 0, loc)
	logs := []TrafficLog{{
		SiteID:       1,
		BytesIn:      60 * 1024,
		BytesOut:     60 * 1024 * 1024, // 60 MiB
		Requests:     5,
		RecordedAtMS: time.Date(2026, 9, 12, 14, 0, 0, 0, loc).UnixMilli(),
	}}
	points := dashboardTrendPoints(start, end, time.Hour, "day", "outbound", logs, dashboardPendingTraffic{}, now)
	if len(points) != 2 {
		t.Fatalf("points=%d, want 2", len(points))
	}
	if points[1].BucketEndMS != end.UnixMilli() {
		t.Fatalf("BucketEndMS=%d, want %d", points[1].BucketEndMS, end.UnixMilli())
	}
	// With 60s floor, 60 MiB / 60s = 1 MiB/s (not 60 MiB/s spike!)
	wantDown := float64(60*1024*1024) / 60.0
	if points[1].DownloadBPS != wantDown {
		t.Fatalf("partial bucket DownloadBPS=%v, want %v (60s floor)", points[1].DownloadBPS, wantDown)
	}
}

func TestDashboardTrendLocalTimezoneAlignmentNonWholeHourOffset(t *testing.T) {
	ist := time.FixedZone("UTC+05:30", 5*3600+30*60)
	now := time.Date(2026, 9, 12, 14, 23, 45, 0, ist)
	_, start, end, bucket, err := dashboardTrendWindowWithLocation("day", now, time.Time{}, time.Time{}, ist)
	if err != nil {
		t.Fatalf("dashboardTrendWindowWithLocation: %v", err)
	}
	if bucket != time.Hour {
		t.Fatalf("bucket=%v, want 1h", bucket)
	}
	if start.In(ist).Minute() != 0 || end.In(ist).Minute() != 0 {
		t.Fatalf("UTC+05:30 day window must align to local :00 hours, got start=%s end=%s", start.In(ist), end.In(ist))
	}
	if end.In(ist).Hour() != 15 || start.In(ist).Hour() != 15 {
		t.Fatalf("UTC+05:30 day window hours = %s .. %s, want 15:00 .. 15:00", start.In(ist), end.In(ist))
	}
}
