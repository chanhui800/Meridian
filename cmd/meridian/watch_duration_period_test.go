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
