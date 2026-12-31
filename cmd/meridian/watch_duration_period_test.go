package main

import (
	"strings"
	"testing"
	"time"
)

func TestWatchedDurationResumeAndPeriodCutoff(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	loc := timezoneLocation(db.currentSystemSettings().ScheduleTimezone)
	site, err := db.CreateSiteRecord(Site{Name: "watch", IngressMode: ingressModeHost, PublicHost: "watch.example.test", TargetURL: "https://origin.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	// Feb 1 2027 is a Monday: this midnight is simultaneously a new day, week and month.
	base := time.Date(2027, 1, 31, 23, 59, 0, 0, loc)
	event := func(s int64, paused bool) watchHistoryEvent {
		return watchHistoryEvent{SiteID: site.ID, SessionHash: strings.Repeat("a", 64), UpstreamItemID: "fixture", UserName: "viewer", EventType: "progress", ObservedAtMS: base.Add(time.Duration(s) * time.Second).UnixMilli(), PositionTicks: (5400 + s) * 10000000, RunTimeTicks: 7200 * 10000000, IsPaused: paused}
	}
	write := func(events ...watchHistoryEvent) {
		if n, err := db.writeWatchHistoryBatch(events); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	check := func(at int64, period string, want int64) {
		t.Helper()
		stats, err := db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: period}, base.Add(time.Duration(at)*time.Second))
		if err != nil || len(stats.Users) != 1 || stats.Summary.TotalWatchedSeconds != want {
			t.Fatalf("%s at %ds: got=%d want=%d error=%v", period, at, stats.Summary.TotalWatchedSeconds, want, err)
		}
	}
	write(event(0, false))
	check(0, "all", 0)
	write(event(10, false))
	check(10, "all", 10)
	write(event(50, false), event(70, false), event(85, true), event(90, false))
	check(90, "all", 75)
	for _, period := range []string{"day", "week", "month"} {
		check(90, period, 15)
	}
	write(event(800, false))
	check(800, "day", 15)
	if err := db.ClearWatchHistory(site.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.db.QueryRow(`SELECT count(*) FROM watch_session_cutoffs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphaned watch cutoffs=%d err=%v", n, err)
	}
}

func TestWatchSessionRekeyPreservesPausedMidnightCutoff(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	loc := timezoneLocation(db.currentSystemSettings().ScheduleTimezone)
	site, err := db.CreateSiteRecord(Site{Name: "Watch", PublicHost: "demo.example.test", TargetURL: "https://origin.example.test", IngressMode: ingressModeHost, ListenPort: -32})
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Date(2026, 12, 20, 0, 0, 0, 0, loc)
	write := func(hash string, s int64, paused bool) {
		event := watchHistoryEvent{SiteID: site.ID, SessionHash: strings.Repeat(hash, 64), UpstreamItemID: "sample", UserName: "demo", PlaySessionID: "same-playback", EventType: "progress", ObservedAtMS: midnight.Add(time.Duration(s) * time.Second).UnixMilli(), PositionTicks: (500 + s) * 10000000, RunTimeTicks: 7200 * 10000000, IsPaused: paused}
		if skips, err := db.writeWatchHistoryBatch([]watchHistoryEvent{event}); err != nil || skips != 0 {
			t.Fatal("fixture event", err)
		}
	}
	read := func() int64 {
		res, err := db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "day"}, midnight.Add(45*time.Second))
		if err != nil || len(res.Users) != 1 {
			t.Fatal("fixture stats", err)
		}
		return res.Summary.TotalWatchedSeconds
	}
	write("a", -60, false)
	write("a", 0, false)
	write("a", 10, false)
	write("a", 40, true)
	if before := read(); before != 10 {
		t.Fatal("prior stats", before)
	}
	write("b", 41, true)
	if after := read(); after != 10 {
		t.Errorf("paused session ID migration: today before=10s after=%ds", after)
	}
	if err:=db.ClearWatchHistory(site.ID);err!=nil{t.Fatal(err)}
	write("c",-60,false);write("c",-10,false);write("d",10,false)
	if after:=read();after!=10{t.Fatalf("continuous rekey after midnight: %d",after)}
	stats,err:=db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period:"all"},midnight.Add(45*time.Second))
	if err!=nil || stats.Summary.TotalWatchedSeconds!=70 {t.Fatalf("continuous rekey total: %d, err=%v",stats.Summary.TotalWatchedSeconds,err)}

	// Existing destination row on Day 1 merging an alias already on Day 2 must
	// checkpoint the destination's pre-midnight duration instead of leaking it into Day 2.
	if err := db.ClearWatchHistory(site.ID); err != nil {
		t.Fatal(err)
	}
	write("f", -10, false)
	write("f", 0, false)  // alias A crosses midnight: 10s before midnight
	write("f", 10, false) // alias A on Day 2: +10s today (total 20s)
	// Seed pre-existing destination session B on Day 1 (e.g. out-of-order flush before alias A)
	var mediaID int64
	if err := db.db.QueryRow(`SELECT media_item_id FROM watch_sessions LIMIT 1`).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`INSERT INTO watch_sessions(site_id, media_item_id, session_hash, started_at_ms, last_seen_at_ms, stopped_at_ms, position_ticks, runtime_ticks, watched_ms, play_method, completed, user_name, user_id, client_name, device_id, device_name, play_session_id, token_ciphertext)
		VALUES(?,?,?,?,?,0,0,72000000000,40000,'',0,'demo','','','','','same-playback','')`,
		site.ID, mediaID, strings.Repeat("e", 64), midnight.Add(-80*time.Second).UnixMilli(), midnight.Add(-40*time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	write("e", 20, false) // dst B receives Day 2 event: merges alias A, +10s today
	if today := read(); today != 20 {
		t.Fatalf("Day-1 dst merging Day-2 alias: today=%ds, want 20s", today)
	}
	allStats, err := db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "all"}, midnight.Add(45*time.Second))
	if err != nil || allStats.Summary.TotalWatchedSeconds != 70 {
		t.Fatalf("Day-1 dst merging Day-2 alias total=%d err=%v, want 70", allStats.Summary.TotalWatchedSeconds, err)
	}
}
