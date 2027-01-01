package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsSuspiciousMediaLibraryCounts(t *testing.T) {
	cases := []struct {
		name              string
		movies, s, ep     int64
		wantSuspicious    bool
	}{
		{"unsynced sentinel", -1, -1, -1, false},
		{"all zeros stub", 0, 0, 0, true},
		{"identical tiny dummy 7/7/7", 7, 7, 7, true},
		{"identical 1/1/1", 1, 1, 1, true},
		{"episodes <= series", 500, 120, 100, true},
		{"normal small library", 12, 34, 56, false},
		{"normal large library", 20249, 11076, 340927, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSuspiciousMediaLibraryCounts(tc.movies, tc.s, tc.ep); got != tc.wantSuspicious {
				t.Fatalf("isSuspiciousMediaLibraryCounts(%d,%d,%d) = %t, want %t",
					tc.movies, tc.s, tc.ep, got, tc.wantSuspicious)
			}
		})
	}
}

func TestCaptureMediaLibraryCountsFlagsSuspiciousWithoutOverwritingRealTotals(t *testing.T) {
	database := openAccountRetentionTestDB(t)
	site := createAccountRetentionTestSite(t, database, "fake-guard", 0)

	send := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://media.example/emby/Items/Counts", nil)
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       req,
		}
		if err := captureMediaLibraryCounts(resp, database, site.ID); err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		if err := database.flushDynamicObservations(); err != nil {
			t.Fatal(err)
		}
	}

	// First record real counts.
	send(`{"MovieCount":11696,"SeriesCount":8328,"EpisodeCount":247918}`)
	if database.needsMediaCountsFallback(site.ID) {
		t.Fatal("real counts must not flag fallback")
	}

	// Subsequent suspicious dummy counts (0/0/0 or 7/7/7) must flag fallback and NOT overwrite DB.
	for _, dummy := range []string{
		`{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}`,
		`{"MovieCount":7,"SeriesCount":7,"EpisodeCount":7}`,
	} {
		send(dummy)
		if !database.needsMediaCountsFallback(site.ID) {
			t.Fatalf("dummy payload %s should flag fallback", dummy)
		}
		stored, err := database.GetSite(site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.MediaMovieCount != 11696 || stored.MediaSeriesCount != 8328 || stored.MediaEpisodeCount != 247918 {
			t.Fatalf("dummy payload %s overwrote real counts: %+v", dummy, stored)
		}
	}
}

func TestMediaCountsFallbackProbesGlobalLimit0AndLimit1RetryAndViewsFallback(t *testing.T) {
	prev := mediaCountsFallbackLookupEnabled.Swap(true)
	t.Cleanup(func() { mediaCountsFallbackLookupEnabled.Store(prev) })

	t.Run("global Limit=0 with case-sensitive userId and cooldown", func(t *testing.T) {
		var itemCalls atomic.Int32
		var seenUserPath atomic.Value
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Emby-Token") != "secret-tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			itemCalls.Add(1)
			seenUserPath.Store(r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("IncludeItemTypes") {
			case "Movie":
				_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":14200}`)
			case "Series":
				_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":6800}`)
			case "Episode":
				_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":195400}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		database := openAccountRetentionTestDB(t)
		site := createAccountRetentionTestSite(t, database, "dummy-fallback", 0)
		database.markMediaCountsFallbackNeeded(site.ID)
		targetURL, _ := url.Parse(upstream.URL)
		inbound := httptest.NewRequest(http.MethodGet, "https://site.example/emby/Users/MixedCaseUser99/Views", nil)
		inbound.Header.Set("X-Emby-Token", "secret-tok")

		var wg sync.WaitGroup
		scheduleMediaCountsFallbackLookup(
			context.Background(), database, upstream.Client().Transport, *site, targetURL,
			inbound, "MixedCaseUser99", UAHeaderPolicy{}, nil, upstreamHeaderPolicy{}, &wg,
		)
		wg.Wait()
		if err := database.flushDynamicObservations(); err != nil {
			t.Fatal(err)
		}

		stored, err := database.GetSite(site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.MediaMovieCount != 14200 || stored.MediaSeriesCount != 6800 || stored.MediaEpisodeCount != 195400 {
			t.Fatalf("fallback counts = %d/%d/%d, want 14200/6800/195400",
				stored.MediaMovieCount, stored.MediaSeriesCount, stored.MediaEpisodeCount)
		}
		if gotPath, _ := seenUserPath.Load().(string); gotPath != "/emby/Users/MixedCaseUser99/Items" {
			t.Fatalf("expected case-preserved user path, got %q", gotPath)
		}
		if itemCalls.Load() != 3 {
			t.Fatalf("expected 3 lightweight probes, got %d", itemCalls.Load())
		}
		// Cooldown must suppress immediate re-probe.
		if database.needsMediaCountsFallback(site.ID) {
			t.Fatal("expected cooldown to suppress immediate repeat fallback")
		}
	})

	t.Run("custom backend rejecting Limit=0 falls back to Limit=1 and Views sum", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/emby/Users/uid99/Views" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]string{
						{"Id": "lib-movies", "CollectionType": "movies"},
						{"Id": "lib-tv", "CollectionType": "tvshows"},
						{"Id": "lib-boxsets", "CollectionType": "boxsets"},
					},
				})
				return
			}
			if r.URL.Path == "/emby/Users/uid99/Items" {
				if r.URL.Query().Get("Limit") == "0" {
					http.Error(w, "limit must be positive", http.StatusBadRequest)
					return
				}
				parentID := r.URL.Query().Get("ParentId")
				if parentID == "" {
					// Simulates custom gateway returning 0 when ParentId is omitted.
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
					return
				}
				switch parentID + ":" + r.URL.Query().Get("IncludeItemTypes") {
				case "lib-movies:Movie":
					_, _ = io.WriteString(w, `{"Items":[{}],"TotalRecordCount":8800}`)
				case "lib-tv:Series":
					_, _ = io.WriteString(w, `{"Items":[{}],"TotalRecordCount":3200}`)
				case "lib-tv:Episode":
					_, _ = io.WriteString(w, `{"Items":[{}],"TotalRecordCount":91000}`)
				default:
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
				}
				return
			}
			http.NotFound(w, r)
		}))
		defer upstream.Close()

		database := openAccountRetentionTestDB(t)
		site := createAccountRetentionTestSite(t, database, "custom-views-fallback", 0)
		database.markMediaCountsFallbackNeeded(site.ID)
		targetURL, _ := url.Parse(upstream.URL)
		inbound := httptest.NewRequest(http.MethodGet, "https://site.example/emby/Users/uid99/Items?api_key=qtok", nil)

		var wg sync.WaitGroup
		scheduleMediaCountsFallbackLookup(
			context.Background(), database, upstream.Client().Transport, *site, targetURL,
			inbound, "uid99", UAHeaderPolicy{}, nil, upstreamHeaderPolicy{}, &wg,
		)
		wg.Wait()
		if err := database.flushDynamicObservations(); err != nil {
			t.Fatal(err)
		}

		stored, err := database.GetSite(site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.MediaMovieCount != 8800 || stored.MediaSeriesCount != 3200 || stored.MediaEpisodeCount != 91000 {
			t.Fatalf("views fallback counts = %d/%d/%d, want 8800/3200/91000",
				stored.MediaMovieCount, stored.MediaSeriesCount, stored.MediaEpisodeCount)
		}
		// Ensure cooldown timestamp was recorded.
		database.mediaCountsFallback.mu.Lock()
		next := database.mediaCountsFallback.nextAllowed[site.ID]
		database.mediaCountsFallback.mu.Unlock()
		if time.Until(next) < 5*time.Hour {
			t.Fatalf("expected ~6h success cooldown, got %v", time.Until(next))
		}
	})

	t.Run("custom gateway ignoring IncludeItemTypes globally falls back to Views", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/emby/Users/uidE/Views" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]string{
						{"Id": "m1", "Name": "电影", "CollectionType": "movies"},
						{"Id": "t1", "Name": "剧集", "CollectionType": "tvshows"},
					},
				})
				return
			}
			if r.URL.Path == "/emby/Users/uidE/Items" {
				switch r.URL.Query().Get("ParentId") {
				case "":
					// Ignores IncludeItemTypes globally and echoes combined total 21988.
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":21988}`)
				case "m1":
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":13500}`)
				case "t1":
					// Also echoes 8488 for both Series and Episode inside tvshows.
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":8488}`)
				default:
					_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
				}
				return
			}
			http.NotFound(w, r)
		}))
		defer upstream.Close()

		database := openAccountRetentionTestDB(t)
		site := createAccountRetentionTestSite(t, database, "gateway-echo-fallback", 0)
		database.markMediaCountsFallbackNeeded(site.ID)
		targetURL, _ := url.Parse(upstream.URL)
		inbound := httptest.NewRequest(http.MethodGet, "https://site.example/emby/Users/uidE/Views", nil)
		inbound.Header.Set("X-Emby-Token", "tokE")

		var wg sync.WaitGroup
		scheduleMediaCountsFallbackLookup(
			context.Background(), database, upstream.Client().Transport, *site, targetURL,
			inbound, "uidE", UAHeaderPolicy{}, nil, upstreamHeaderPolicy{}, &wg,
		)
		wg.Wait()
		if err := database.flushDynamicObservations(); err != nil {
			t.Fatal(err)
		}
		stored, err := database.GetSite(site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.MediaMovieCount != 13500 || stored.MediaSeriesCount != 8488 || stored.MediaEpisodeCount != 0 {
			t.Fatalf("views fallback = %d/%d/%d, want 13500/8488/0",
				stored.MediaMovieCount, stored.MediaSeriesCount, stored.MediaEpisodeCount)
		}
	})
}

func TestCaptureMediaLibraryCountsPatchesFakeClientResponsesWhenResolved(t *testing.T) {
	database := openAccountRetentionTestDB(t)
	site := createAccountRetentionTestSite(t, database, "fake-client-patch", 0)
	database.setMediaCountsFallbackResolved(site.ID, mediaLibraryCountEvent{
		SiteID:       site.ID,
		MovieCount:   11989,
		SeriesCount:  9897,
		EpisodeCount: 0,
		ObservedAtMS: time.Now().UnixMilli(),
	})

	run := func(rawURL, upstreamBody string) (string, int64, http.Header) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/json; charset=utf-8"}, "ETag": []string{`"old"`}},
			Body:          io.NopCloser(strings.NewReader(upstreamBody)),
			ContentLength: int64(len(upstreamBody)),
			Request:       req,
		}
		if err := captureMediaLibraryCounts(resp, database, site.ID); err != nil {
			t.Fatalf("capture %s: %v", rawURL, err)
		}
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", rawURL, err)
		}
		return string(out), resp.ContentLength, resp.Header
	}

	// 1. Global /Items/Counts returning 0/0/0 is patched while preserving extra Emby fields.
	patched, cl, hdr := run("http://media.example/emby/Items/Counts", `{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0,"SongCount":42}`)
	var m map[string]any
	if err := json.Unmarshal([]byte(patched), &m); err != nil {
		t.Fatalf("invalid patched JSON: %v (%s)", err, patched)
	}
	if m["MovieCount"] != float64(11989) || m["SeriesCount"] != float64(9897) || m["EpisodeCount"] != float64(0) || m["SongCount"] != float64(42) {
		t.Fatalf("unexpected patched global JSON: %v", m)
	}
	if cl != int64(len(patched)) || hdr.Get("ETag") != "" {
		t.Fatalf("unexpected framing: ContentLength=%d len=%d ETag=%q", cl, len(patched), hdr.Get("ETag"))
	}

	// 2. User-scoped /Items/Counts?UserId=... returning 0/0/0 is ALSO patched for Emby clients.
	patchedUser, _, _ := run("http://media.example/emby/Items/Counts?UserId=MixedCaseUser99", `{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}`)
	var mu map[string]any
	if err := json.Unmarshal([]byte(patchedUser), &mu); err != nil {
		t.Fatal(err)
	}
	if mu["MovieCount"] != float64(11989) || mu["SeriesCount"] != float64(9897) {
		t.Fatalf("user-scoped fake response was not patched: %v", mu)
	}

	// 3. Favorites query (IsFavorite=true) MUST NEVER be patched.
	favOut, _, _ := run("http://media.example/emby/Items/Counts?UserId=MixedCaseUser99&IsFavorite=true", `{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}`)
	if favOut != `{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}` {
		t.Fatalf("IsFavorite=true response must remain untouched, got %s", favOut)
	}

	// 4. Legitimate non-suspicious counts MUST NEVER be patched.
	realBody := `{"MovieCount":500,"SeriesCount":200,"EpisodeCount":4000}`
	realOut, _, _ := run("http://media.example/emby/Items/Counts?UserId=u1", realBody)
	if realOut != realBody {
		t.Fatalf("real counts response must remain untouched, got %s", realOut)
	}
}
