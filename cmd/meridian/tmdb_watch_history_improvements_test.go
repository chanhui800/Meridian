package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchHistoryEpisodeResolvesParentSeriesIDMetadata(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	database.rememberWatchHistoryMetadata(site.ID, watchHistoryPlaybackItem{
		ID:             "series-100",
		Type:           "Series",
		Name:           "Severance",
		OriginalTitle:  "Severance",
		ProductionYear: 2022,
		ProviderIDs:    map[string]string{"Tmdb": "95396", "Imdb": "tt11280740"},
	})
	event := watchHistoryEvent{
		SiteID:         site.ID,
		UpstreamItemID: "ep-101",
		MediaType:      "episode",
		Title:          "Good News About Hell",
		SeriesName:     "Severance",
		SeasonNumber:   1,
		EpisodeNumber:  1,
		seriesID:       "series-100",
	}
	event = enrichWatchHistoryEvent(database, event)
	if event.TMDBType != "tv" || event.TMDBID != 95396 {
		t.Fatalf("parent series TMDB not inherited: type=%q id=%d", event.TMDBType, event.TMDBID)
	}
	if event.IMDBID != "tt11280740" {
		t.Fatalf("parent series IMDB not inherited: %q", event.IMDBID)
	}
}

func TestTMDBMatchFallbacksOn404AndLooseTitleDisambiguation(t *testing.T) {
	var searchCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tv/999999":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code":34,"status_message":"The resource you requested could not be found."}`))
		case r.URL.Path == "/search/tv":
			searchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 1001, "name": "Dark Matter", "original_name": "Dark Matter", "first_air_date": "2024-05-08", "vote_count": 650, "popularity": 120.5},
					{"id": 1002, "name": "Dark Matter", "original_name": "Dark Matter", "first_air_date": "2015-06-12", "vote_count": 30, "popularity": 10.0},
				},
			})
		case r.URL.Path == "/tv/1001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          1001,
				"name":        "Dark Matter",
				"overview":    "Sci-fi thriller",
				"poster_path": "/dm.jpg",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := newTMDBClientForTest(server.Client(), server.URL, server.URL)
	result, err := client.lookupMedia(context.Background(), "synthetic-token", "zh-CN", tmdbLookupMedia{
		MediaType:      "episode",
		Title:          "Episode 1",
		SeriesName:     "Dark Matter：Season 1 (2024)",
		ProductionYear: 2024,
		TMDBType:       "tv",
		TMDBID:         999999, // Stale episode ID that 404s on /tv/999999
	})
	if err != nil {
		t.Fatalf("expected 404 fallback to succeed via search, got err: %v", err)
	}
	if result.TMDBType != "tv" || result.TMDBID != 1001 || result.MatchMethod != "title" {
		t.Fatalf("unexpected match result: %#v", result)
	}
	if searchCalls.Load() == 0 {
		t.Fatal("expected fallback search to be called after 404")
	}
}

func TestTMDBSiblingEpisodeReusesSeriesCache(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now().UnixMilli()

	// Insert sibling episode 1 already matched to TMDB tv 4242.
	ep1 := watchHistoryTestEvent(site.ID, "sess-ep1", now, 100)
	ep1.UpstreamItemID = "ep-1"
	ep1.MediaType = "episode"
	ep1.Title = "Pilot"
	ep1.SeriesName = "Silo"
	ep1.SeasonNumber = 1
	ep1.EpisodeNumber = 1
	ep1.TMDBType = "tv"
	ep1.TMDBID = 4242

	// Insert sibling episode 2 with no TMDB ID.
	ep2 := watchHistoryTestEvent(site.ID, "sess-ep2", now+1000, 100)
	ep2.UpstreamItemID = "ep-2"
	ep2.MediaType = "episode"
	ep2.Title = "Holston's Pick"
	ep2.SeriesName = "Silo"
	ep2.SeasonNumber = 1
	ep2.EpisodeNumber = 2

	if skipped, err := database.writeWatchHistoryBatch([]watchHistoryEvent{ep1, ep2}); err != nil || skipped != 0 {
		t.Fatalf("writeWatchHistoryBatch skipped=%d err=%v", skipped, err)
	}
	if _, err := database.db.Exec(`INSERT INTO tmdb_cache (
		tmdb_type, tmdb_id, language, title, original_title, overview, release_year, poster_path, backdrop_path,
		release_date, vote_average, genres_json, status, last_air_date, next_air_date,
		next_season_number, next_episode_number, next_episode_name, season_count, episode_count,
		stills_json, cast_json, details_version, updated_at_ms, expires_at_ms
	) VALUES ('tv', 4242, 'zh-CN', 'Silo', 'Silo', 'Cached overview', 2023, '/silo.jpg', '/silo-bg.jpg', '2023-05-05', 8.2, '[]', 'Returning Series', '', '', -1, -1, '', 2, 20, '[]', '[]', ?, ?, ?)`,
		tmdbDetailsVersion, now, now+int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`UPDATE media_items SET match_status='matched_search', details_version=?, metadata_updated_at_ms=? WHERE site_id=? AND upstream_item_id='ep-1'`, tmdbDetailsVersion, now, site.ID); err != nil {
		t.Fatal(err)
	}

	var ep2ID int64
	if err := database.db.QueryRow(`SELECT id FROM media_items WHERE site_id=? AND upstream_item_id='ep-2'`, site.ID).Scan(&ep2ID); err != nil {
		t.Fatal(err)
	}
	cached, ok, err := database.cachedTMDBMetadata(tmdbLookupMedia{
		ID:             ep2ID,
		SiteID:         site.ID,
		UpstreamItemID: "ep-2",
		MediaType:      "episode",
		SeriesName:     "Silo",
	}, "zh-CN", now)
	if err != nil || !ok {
		t.Fatalf("expected sibling cache hit, ok=%v err=%v", ok, err)
	}
	if cached.TMDBType != "tv" || cached.TMDBID != 4242 || cached.Overview != "Cached overview" {
		t.Fatalf("unexpected sibling cached result: %#v", cached)
	}
}

func TestTMDBSettingsSavePreservesJobsWhenOnlyRetentionChanges(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now().UnixMilli()
	ev := watchHistoryTestEvent(site.ID, "sess-1", now, 100)
	if _, err := database.writeWatchHistoryBatch([]watchHistoryEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`UPDATE tmdb_jobs SET state='done', attempts=2, revision=1`); err != nil {
		t.Fatal(err)
	}

	if _, err := database.db.Exec(`UPDATE tmdb_settings SET enabled=1, token_ciphertext='wh1:test-token', language='zh-CN' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	app := &App{db: database, tmdb: newTMDBService(database, newTMDBClient(nil))}
	// Save only retention change (same language, no token replacement) -> should NOT reset jobs.
	body1, _ := json.Marshal(map[string]any{"enabled": true, "language": "zh-CN", "history_retention_days": 60})
	rec1 := httptest.NewRecorder()
	app.handleTMDBSettings(rec1, httptest.NewRequest(http.MethodPost, "/api/tmdb-settings", bytes.NewReader(body1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("save retention status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var state string
	var attempts, revision int
	if err := database.db.QueryRow(`SELECT state, attempts, revision FROM tmdb_jobs LIMIT 1`).Scan(&state, &attempts, &revision); err != nil {
		t.Fatal(err)
	}
	if state != "done" || revision != 1 {
		t.Fatalf("retention-only save unexpectedly reset job: state=%q attempts=%d revision=%d", state, attempts, revision)
	}

	// Change language -> SHOULD reset to pending, attempts=0, revision=2.
	body2, _ := json.Marshal(map[string]any{"enabled": true, "language": "en-US", "history_retention_days": 60})
	rec2 := httptest.NewRecorder()
	app.handleTMDBSettings(rec2, httptest.NewRequest(http.MethodPost, "/api/tmdb-settings", bytes.NewReader(body2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("save language status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if err := database.db.QueryRow(`SELECT state, attempts, revision FROM tmdb_jobs LIMIT 1`).Scan(&state, &attempts, &revision); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || attempts != 0 || revision != 2 {
		t.Fatalf("language change did not reset job cleanly: state=%q attempts=%d revision=%d", state, attempts, revision)
	}
}

func TestTMDBImageAcceptHeaderExcludesAVIFAndCaches(t *testing.T) {
	var hits atomic.Int32
	var seenAccept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seenAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("fake-jpeg-bytes"))
	}))
	defer server.Close()

	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	ev := watchHistoryTestEvent(site.ID, "sess-img", time.Now().UnixMilli(), 100)
	if _, err := database.writeWatchHistoryBatch([]watchHistoryEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`UPDATE media_items SET poster_path='/poster.jpg' WHERE site_id=?`, site.ID); err != nil {
		t.Fatal(err)
	}
	var mediaItemID int64
	if err := database.db.QueryRow(`SELECT id FROM media_items WHERE site_id=? LIMIT 1`, site.ID).Scan(&mediaItemID); err != nil {
		t.Fatal(err)
	}
	service := newTMDBService(database, newTMDBClientForTest(server.Client(), server.URL, server.URL))

	for i := 0; i < 2; i++ {
		data, contentType, err := service.fetchPoster(context.Background(), mediaItemID)
		if err != nil {
			t.Fatalf("fetchImage #%d: %v", i, err)
		}
		if contentType != "image/jpeg" || string(data) != "fake-jpeg-bytes" {
			t.Fatalf("unexpected image response: ct=%q data=%q", contentType, data)
		}
	}
	if strings.Contains(strings.ToLower(seenAccept), "avif") {
		t.Fatalf("Accept header must not advertise image/avif: %q", seenAccept)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected second fetchImage to hit in-memory cache, got %d upstream hits", hits.Load())
	}
}
