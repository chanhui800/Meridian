package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const playbackReloadHost = "media.example.test"

func applyPlaybackRoutes(t *testing.T, rt *edgeAgentRuntime, config AgentRuntimeConfig) {
	t.Helper()
	var err error
	config.ConfigHash, err = agentConfigHash(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = rt.apply(config); err != nil {
		t.Fatal(err)
	}
}

func newPlaybackReloadFixture(t *testing.T, handler http.HandlerFunc) (*edgeAgentRuntime, AgentRuntimeConfig, func(string) *httptest.ResponseRecorder) {
	t.Helper()
	origin := httptest.NewServer(handler)
	t.Cleanup(origin.Close)
	rt := &edgeAgentRuntime{stateDir: t.TempDir()}
	t.Cleanup(func() { _ = rt.close() })
	cert, key := reviewCertificatePEM(t)
	route := reviewRoute(101, playbackReloadHost, origin.URL)
	route.Site.ListenPort = -101
	route.Site.AssetCacheEnabled = true
	route.Site.AssetCacheRules = "*/web/*"
	route.Site.AssetCacheTTLSec = 3600
	route.Site.AssetCacheMaxBytes = 16 << 20
	config := AgentRuntimeConfig{
		SchemaVersion: agentConfigSchemaVersion, NodeGUID: "fixture", ListenFamily: "none", HTTPSPort: 9090,
		DynamicKey: testEdgeRuntimeKey(t), CertificatePEM: cert, PrivateKeyPEM: key, Routes: []AgentSiteRoute{route},
	}
	applyPlaybackRoutes(t, rt, config)
	fetch := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://"+playbackReloadHost+path, nil))
		return w
	}
	return rt, config, fetch
}

func vodOrigin(segments int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-PLAYLIST-TYPE:VOD\n")
			for n := 0; n < segments; n++ {
				_, _ = fmt.Fprintf(w, "#EXTINF:10,\nclip-%d.ts\n", n)
			}
			_, _ = io.WriteString(w, "#EXT-X-ENDLIST\n")
		case strings.HasSuffix(r.URL.Path, ".ts"):
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "clip")
		default:
			http.NotFound(w, r)
		}
	}
}

func vodSegmentRoutes(t *testing.T, playlist *httptest.ResponseRecorder, want int) []string {
	t.Helper()
	var paths []string
	for _, line := range strings.Split(playlist.Body.String(), "\n") {
		if strings.HasPrefix(line, dynamicRoutePrefix) {
			paths = append(paths, line)
		}
	}
	if playlist.Code != http.StatusOK || len(paths) != want {
		t.Fatalf("playlist status=%d, got %d rewritten segments, want %d", playlist.Code, len(paths), want)
	}
	return paths
}

func TestAgentUnchangedPlaybackSurvivesLocalSiteRenumbering(t *testing.T) {
	rt, config, fetch := newPlaybackReloadFixture(t, vodOrigin(4))
	paths := vodSegmentRoutes(t, fetch("/Videos/1/stream.m3u8"), 4)
	if first := fetch(paths[0]); first.Code != http.StatusOK || first.Body.String() != "clip" {
		t.Fatalf("first segment status = %d", first.Code)
	}
	// Adding a lower-numbered site moves the original route from local ID 1
	// to 2. Neither the local ID nor mutable usage belongs to route identity.
	sibling := reviewRoute(50, "sibling.example.test", config.Routes[0].TargetURL)
	sibling.Site.ListenPort = -50
	config.Routes = append([]AgentSiteRoute{sibling}, config.Routes...)
	config.Routes[1].Site.TrafficUsed = 4096
	config.Routes[1].TrafficCycleUsage = 4096
	applyPlaybackRoutes(t, rt, config)
	rt.drainWG.Wait()
	if next := fetch(paths[1]); next.Code != http.StatusOK || next.Body.String() != "clip" {
		t.Fatalf("old playlist after sibling addition: status = %d", next.Code)
	}
	other := httptest.NewRecorder()
	rt.ServeHTTP(other, httptest.NewRequest(http.MethodGet, "https://"+sibling.Host+paths[1], nil))
	if other.Code != http.StatusNotFound {
		t.Fatalf("unrelated site accepted old route: status = %d", other.Code)
	}

	// A candidate which fails to bind must not close the current registry.
	rt.listen = func(string, string) (net.Listener, error) { return nil, errors.New("fixture bind failure") }
	failed := config
	failed.ListenFamily = "v4"
	var err error
	failed.ConfigHash, err = agentConfigHash(failed)
	if err != nil {
		t.Fatal(err)
	}
	if err = rt.apply(failed); err == nil {
		t.Fatal("expected candidate bind failure")
	}
	if got := fetch(paths[2]); got.Code != http.StatusOK {
		t.Fatalf("rollback lost original route: status = %d", got.Code)
	}

	// An actual change and a remove/re-add must each start a fresh registry.
	config.Routes[1].TargetURL += "/updated"
	config.Routes[1].Site.TargetURL = config.Routes[1].TargetURL
	applyPlaybackRoutes(t, rt, config)
	if got := fetch(paths[3]); got.Code != http.StatusNotFound {
		t.Fatalf("changed upstream accepted prior playlist: status = %d", got.Code)
	}
	updated := vodSegmentRoutes(t, fetch("/Videos/1/stream.m3u8"), 4)
	removed := config
	removed.Routes = config.Routes[:1]
	removed.ForceStopSiteIDs = []int64{101}
	applyPlaybackRoutes(t, rt, removed)
	applyPlaybackRoutes(t, rt, config)
	if got := fetch(updated[0]); got.Code != http.StatusNotFound {
		t.Fatalf("re-added site revived a revoked route: status = %d", got.Code)
	}
}

func TestAgentDelayedOriginAcrossCacheClear(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var firstImage atomic.Bool
	var startedCount atomic.Int32
	serveVOD := vodOrigin(2)
	rt, config, fetch := newPlaybackReloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		image := r.URL.Path == "/web/poster.jpg"
		if image || strings.HasSuffix(r.URL.Path, ".m3u8") {
			if image && firstImage.Swap(true) {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = io.WriteString(w, "fresh image")
				return
			}
			if startedCount.Add(1) == 2 {
				close(started)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			if image {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = io.WriteString(w, "stale")
				return
			}
		}
		serveVOD(w, r)
	})
	var unblock sync.Once
	resume := func() { unblock.Do(func() { close(release) }) }
	defer resume()
	imageResponse := make(chan *httptest.ResponseRecorder, 1)
	manifestResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() { imageResponse <- fetch("/web/poster.jpg") }()
	go func() { manifestResponse <- fetch("/Videos/1/stream.m3u8") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("old generation did not reach the origin")
	}
	config.CacheClearGeneration++
	applyPlaybackRoutes(t, rt, config)
	if got := fetch("/web/poster.jpg"); got.Code != 200 || got.Body.String() != "fresh image" {
		t.Fatalf("new generation did not refill: status = %d", got.Code)
	}
	resume()
	if got := <-imageResponse; got.Code != 200 || got.Body.String() != "stale" {
		t.Fatalf("original client lost its response: status = %d", got.Code)
	}
	paths := vodSegmentRoutes(t, <-manifestResponse, 2)
	rt.drainWG.Wait()
	if got := fetch(paths[0]); got.Code != http.StatusOK || got.Body.String() != "clip" {
		t.Fatalf("manifest published after cutover was lost: status = %d", got.Code)
	}
	got := fetch("/web/poster.jpg")
	if got.Header().Get("X-Meridian-Cache") != "HIT" || got.Body.String() != "fresh image" {
		t.Fatalf("old request replaced fresh entry: status=%d cache=%s", got.Code, got.Header().Get("X-Meridian-Cache"))
	}
	sizes, total, err := rt.bundle.manager.AssetCacheSizes()
	if err != nil || total != int64(len("fresh image")) || sizes[101] != total {
		t.Fatalf("unexpected post-clear accounting: total=%d sizes=%v error=%v", total, sizes, err)
	}
}

func TestStaticHLSPlaybackActivityAndExpiry(t *testing.T) {
	const segments = 800
	rt, _, fetch := newPlaybackReloadFixture(t, vodOrigin(segments))
	active := vodSegmentRoutes(t, fetch("/Videos/1/stream.m3u8?PlaySessionId=playing"), segments)
	idle := vodSegmentRoutes(t, fetch("/Videos/1/stream.m3u8?PlaySessionId=paused"), segments)
	local, ok := rt.bundle.localSiteIDForCentral(101)
	if !ok {
		t.Fatal("missing playback route")
	}
	state := rt.bundle.manager.proxies[local].dynamicState
	registration := func(path string) string {
		t.Helper()
		token := strings.TrimPrefix(path, dynamicRoutePrefix)
		claims, err := openDynamicCapability(rt.bundle.manager.dynamicRouteKey, token)
		if err != nil {
			t.Fatal(err)
		}
		return claims.registrationToken(token)
	}
	start := time.Now()
	for n, path := range active {
		now := start.Add(time.Duration(n) * 10 * time.Second)
		token := registration(path)
		if !state.hasCapability(token, now) || !state.useCapability(token, now) {
			t.Fatalf("segment %d failed at %v during continuous playback", n, now.Sub(start))
		}
	}
	if state.hasCapability(registration(idle[segments-1]), start.Add(8000*time.Second)) {
		t.Fatal("playing a different session refreshed the idle playlist")
	}
	if got := fetch(idle[0]); got.Code != http.StatusNotFound {
		t.Fatalf("idle playlist still served after pruning: %d", got.Code)
	}
	first := registration(active[0])
	for hour := 3; hour < 24; hour++ {
		if !state.useCapability(first, start.Add(time.Duration(hour)*time.Hour)) {
			t.Fatalf("active playlist expired after %d hours", hour)
		}
	}
	if state.hasCapability(first, start.Add(24*time.Hour)) {
		t.Fatal("playback activity extended the absolute expiry")
	}
	if state.runtime.activeCapabilities != 0 || state.runtime.capabilityMemory != 0 || len(state.vodReferences) != 0 {
		t.Fatal("expired VOD playlists retained resources")
	}
}

func TestStaticHLSRepeatedStartsShareResourceBudget(t *testing.T) {
	const segments, sessions = 800, 21
	rt, _, fetch := newPlaybackReloadFixture(t, vodOrigin(segments))
	var first []string
	for i := range sessions {
		paths := vodSegmentRoutes(t, fetch(fmt.Sprintf("/Videos/1/stream.m3u8?PlaySessionId=run-%d", i)), segments)
		if i == 0 {
			first = paths
		}
		if got := fetch(paths[i]); got.Code != http.StatusOK || got.Body.String() != "clip" {
			t.Fatalf("start %d: segment status=%d", i+1, got.Code)
		}
	}
	if got := fetch(first[segments-1]); got.Code != http.StatusOK {
		t.Fatalf("later starts evicted the first playlist: status=%d", got.Code)
	}
	budget := rt.bundle.manager.dynamicRuntime
	if budget.activeCapabilities != segments+sessions {
		t.Fatalf("got %d slots for %d distinct segments and %d sessions", budget.activeCapabilities, segments, sessions)
	}
}

func TestStaticHLSResourceLimitRollsBackWholePlaylist(t *testing.T) {
	rt, _, fetch := newPlaybackReloadFixture(t, vodOrigin(4))
	local, _ := rt.bundle.localSiteIDForCentral(101)
	state := rt.bundle.manager.proxies[local].dynamicState
	state.limits.MaxActiveCapabilities = 5
	old := vodSegmentRoutes(t, fetch("/Videos/1/stream.m3u8"), 4)
	memory := state.runtime.capabilityMemory
	// Expanding the budget by one allows a new provisional registration,
	// but not four more distinct resources.
	state.limits.MaxActiveCapabilities++
	if got := fetch("/Videos/2/stream.m3u8"); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("distinct resources passed the site limit: %d", got.Code)
	}
	if state.runtime.activeCapabilities != 5 || state.runtime.capabilityMemory != memory {
		t.Fatal("capacity failure left a partial playlist")
	}
	if got := fetch(old[3]); got.Code != http.StatusOK {
		t.Fatalf("admission failure damaged existing playback: %d", got.Code)
	}
}

func TestAgentFailoverAndCacheAcrossRouteChanges(t *testing.T) {
	var primaryWrites, backupWrites atomic.Int32
	rt, config, get := newPlaybackReloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			primaryWrites.Add(1)
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	backup := func(label string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				backupWrites.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = io.WriteString(w, label)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	configure := func(url string) {
		t.Helper()
		encoded, err := json.Marshal([]string{url})
		if err != nil {
			t.Fatal(err)
		}
		config.Routes[0].FailoverTargets = string(encoded)
		config.Routes[0].Site.FailoverTargetList = []string{url}
		applyPlaybackRoutes(t, rt, config)
		rt.drainWG.Wait()
	}
	progress := func() int {
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "https://"+playbackReloadHost+"/Sessions/Playing/Progress", strings.NewReader(`{"PositionTicks":12345}`)))
		return w.Code
	}
	configure(backup("original"))
	if get("/System/Info").Code != http.StatusOK || progress() != http.StatusNoContent {
		t.Fatal("failed to establish the initial backup route")
	}
	const poster = "/web/poster.jpg"
	if got := get(poster); got.Body.String() != "original" || got.Header().Get("X-Meridian-Cache") != "MISS" {
		t.Fatal("initial poster was not filled through the backup")
	}
	sibling := reviewRoute(202, "sibling.example.test", config.Routes[0].TargetURL)
	sibling.Site.ListenPort = -202
	config.Routes = append(config.Routes, sibling)
	applyPlaybackRoutes(t, rt, config)
	rt.drainWG.Wait()
	if code := progress(); code != http.StatusNoContent || primaryWrites.Load() != 0 || backupWrites.Load() != 2 {
		t.Fatalf("progress after sibling update: status=%d primary=%d backup=%d", code, primaryWrites.Load(), backupWrites.Load())
	}
	if got := get(poster); got.Header().Get("X-Meridian-Cache") != "HIT" {
		t.Fatal("unrelated update dropped a valid cached poster")
	}
	config.Routes[0].Site.AssetCacheTTLSec++
	applyPlaybackRoutes(t, rt, config)
	rt.drainWG.Wait()
	if code := progress(); code != http.StatusNoContent || primaryWrites.Load() != 0 || backupWrites.Load() != 3 {
		t.Fatalf("cache settings reset the active line: status=%d primary=%d backup=%d", code, primaryWrites.Load(), backupWrites.Load())
	}
	if got := get(poster); got.Body.String() != "original" || got.Header().Get("X-Meridian-Cache") != "MISS" {
		t.Fatal("TTL update did not refill the cache")
	}
	configure(backup("replacement"))
	if got := get(poster); got.Body.String() != "replacement" || got.Header().Get("X-Meridian-Cache") != "MISS" {
		t.Fatal("backup change did not replace the cached poster")
	}
}
