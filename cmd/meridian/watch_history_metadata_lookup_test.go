package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestClassifyRequestLogResourceTreatsBifAndTrickplayAsImage(t *testing.T) {
	for _, path := range []string{
		"/emby/Videos/vl-64843/index.bif",
		"/Videos/12345/index.bif",
		"/emby/Videos/12345/Trickplay/320/0.jpg",
		"/Videos/12345/Trickplay/320/tiles.bif",
	} {
		req := httptest.NewRequest(http.MethodGet, "https://media.example.test"+path, nil)
		if got := classifyRequestLogResource(req); got != requestLogCategoryImage {
			t.Fatalf("classifyRequestLogResource(%q) = %q, want %q", path, got, requestLogCategoryImage)
		}
	}
	streamReq := httptest.NewRequest(http.MethodGet, "https://media.example.test/emby/Videos/vl-64843/stream.mkv", nil)
	if got := classifyRequestLogResource(streamReq); got != requestLogCategoryStream {
		t.Fatalf("stream.mkv classified as %q, want %q", got, requestLogCategoryStream)
	}
}

func TestWatchHistoryAsyncItemMetadataLookupRecoversUnknownMediaWithoutAlteringSession(t *testing.T) {
	if watchHistoryMetadataTTL < 6*time.Hour {
		t.Fatalf("watchHistoryMetadataTTL = %v, want >= 6h", watchHistoryMetadataTTL)
	}
	app := newTestApp(t)
	site, err := app.db.CreateSite("Lookup Site", 19231, "https://lookup.example.test", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "tok-auto-next" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/user123/Items/818770":
			_, _ = w.Write([]byte(`{
				"Id":"818770",
				"Type":"Episode",
				"Name":"小埋与海老名",
				"SeriesId":"818763",
				"SeriesName":"干物妹！小埋",
				"ParentIndexNumber":1,
				"IndexNumber":2,
				"RunTimeTicks":14400000000
			}`))
		case "/emby/Users/user123/Items/818763":
			_, _ = w.Write([]byte(`{
				"Id":"818763",
				"Type":"Series",
				"Name":"干物妹！小埋",
				"ProductionYear":2015,
				"ProviderIds":{"Tmdb":"62710"}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	targetURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	startMS := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC).UnixMilli()
	stopMS := startMS + 5_000
	sourceKey := strings.Repeat("a", 64)
	sessionHash := strings.Repeat("b", 64)

	// Simulate auto-next episode arriving with empty metadata and stopping 5s later.
	initial := watchHistoryEvent{
		SiteID:         site.ID,
		SourceKey:      sourceKey,
		UpstreamItemID: "818770",
		SessionHash:    sessionHash,
		EventType:      "started",
		ObservedAtMS:   startMS,
		PositionTicks:  0,
		RunTimeTicks:   0,
		PlayMethod:     "DirectStream",
		UserID:         "user123",
		UserName:       "alice",
		ClientName:     "Hills Windows",
		SeasonNumber:   -1,
		EpisodeNumber:  -1,
	}
	stopped := initial
	stopped.EventType = "stopped"
	stopped.ObservedAtMS = stopMS
	stopped.PositionTicks = 50_000_000
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{initial, stopped}); err != nil {
		t.Fatalf("write initial batch: %v", err)
	}

	// Simulate TMDB worker failing on empty media_type -> unsupported_media_type.
	var mediaItemID int64
	if err := app.db.db.QueryRow(`SELECT id FROM media_items WHERE site_id=?`, site.ID).Scan(&mediaItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE tmdb_jobs SET state='done', last_error_code='unsupported_media_type' WHERE media_item_id=?`, mediaItemID); err != nil {
		t.Fatal(err)
	}

	// Run background item metadata lookup.
	executeWatchHistoryItemMetadataLookup(watchHistoryMetadataLookupRequest{
		ctx:       context.Background(),
		database:  app.db,
		transport: upstream.Client().Transport,
		siteID:    site.ID,
		sourceKey: sourceKey,
		upstream:  targetURL,
		mount:     "",
		userID:    "user123",
		token:     "tok-auto-next",
		headers:   http.Header{"X-Emby-Token": []string{"tok-auto-next"}, "User-Agent": []string{"Hills Windows/1.7.2"}},
		event:     initial,
	})
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatalf("flushDynamicObservations: %v", err)
	}

	var mediaType, title, seriesName, tmdbType string
	var seasonNum, epNum int
	var tmdbID int64
	if err := app.db.db.QueryRow(`SELECT media_type, title, series_name, season_number, episode_number, tmdb_type, tmdb_id FROM media_items WHERE id=?`, mediaItemID).
		Scan(&mediaType, &title, &seriesName, &seasonNum, &epNum, &tmdbType, &tmdbID); err != nil {
		t.Fatal(err)
	}
	if mediaType != "episode" || title != "小埋与海老名" || seriesName != "干物妹！小埋" || seasonNum != 1 || epNum != 2 || tmdbType != "tv" || tmdbID != 62710 {
		t.Fatalf("unexpected enriched media_item: type=%q title=%q series=%q S%dE%d tmdb=%s:%d", mediaType, title, seriesName, seasonNum, epNum, tmdbType, tmdbID)
	}

	var jobState, jobErr string
	if err := app.db.db.QueryRow(`SELECT state, last_error_code FROM tmdb_jobs WHERE media_item_id=?`, mediaItemID).Scan(&jobState, &jobErr); err != nil {
		t.Fatal(err)
	}
	if jobState != "pending" || jobErr != "" {
		t.Fatalf("expected tmdb_jobs reset to pending, got state=%q err=%q", jobState, jobErr)
	}

	var gotStart, gotLast, gotStop, gotRuntime, gotWatched int64
	if err := app.db.db.QueryRow(`SELECT started_at_ms, last_seen_at_ms, stopped_at_ms, runtime_ticks, watched_ms FROM watch_sessions WHERE site_id=? AND session_hash=?`, site.ID, sessionHash).
		Scan(&gotStart, &gotLast, &gotStop, &gotRuntime, &gotWatched); err != nil {
		t.Fatal(err)
	}
	if gotStart != startMS || gotLast != stopMS || gotStop != stopMS || gotRuntime != 14400000000 || gotWatched != 5000 {
		t.Fatalf("session state corrupted: start=%d last=%d stop=%d runtime=%d watched=%d", gotStart, gotLast, gotStop, gotRuntime, gotWatched)
	}
}
