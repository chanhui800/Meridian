package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuditP0_1_EdgeAgentCloseWithRetiredCounterDoesNotDeadlock(t *testing.T) {
	counter := &edgeSiteTrafficCounter{epoch: 1}
	counter.cumulativeIn.Store(100)
	counter.cumulativeOut.Store(200)
	counter.cumulativeCacheOut.Store(50)
	counter.requests.Store(3)

	rt := &edgeAgentRuntime{
		trafficCounters: map[int64]*edgeSiteTrafficCounter{10: counter},
		trafficHosts:    map[int64]string{10: "media.example.test"},
		siteReported:    map[int64]ProxyRuntimeStat{},
	}
	flushed := false
	rt.onQuiescedFlush = func() {
		pending := rt.prepareSiteStatsWithCacheSizes(nil, errors.New("shutting down"))
		pending.final[10] = true
		rt.commitSiteStatsWithACK(pending, map[int64]bool{10: true})
		flushed = true
	}

	done := make(chan struct{})
	go func() {
		rt.close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("edgeAgentRuntime.close deadlocked on lifecycleMu while flushing final stats")
	}
	if !flushed {
		t.Fatal("expected final flush callback to run during close")
	}
}

func TestAuditP0_2_WatchBanDoesNotLinkUntrustedPreAuthIdentity(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	ban, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
		Reason:      "test",
	})
	if err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream", nil)
	req.Header.Set("X-Emby-Authorization", `MediaBrowser UserName="alice", UserId="victim-uid-999", DeviceId="victim-dev-999", Token="victim-token-999"`)

	if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, req) {
		t.Fatal("expected banned username to be blocked")
	}
	time.Sleep(50 * time.Millisecond)

	bans, err := db.ListWatchBans()
	if err != nil {
		t.Fatalf("ListWatchBans: %v", err)
	}
	if len(bans) != 1 || bans[0].ID != ban.ID {
		t.Fatalf("unexpected bans: %+v", bans)
	}
	if bans[0].LinkedUserIDCount != 0 || bans[0].LinkedDeviceCount != 0 || bans[0].LinkedTokenCount != 0 {
		t.Fatalf("untrusted pre-auth request poisoned ban identities: %+v", bans[0])
	}
}

func TestAuditP1_1_NestedPathTargetUnwrappingEnforcesCredentialless(t *testing.T) {
	nestedURL, err := url.Parse("/_proxy/v1/https/origin.example.test/_proxy/v1/https/mid.example.test/_proxy/v1/https/evil.example.test/secret?k=1")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	target, path, _, err := parsePathTargetRequest(nestedURL)
	if err != nil {
		t.Fatalf("parsePathTargetRequest: %v", err)
	}
	if target.Host != "evil.example.test" || path != "/secret" {
		t.Fatalf("expected unwrapped final target evil.example.test/secret, got %s%s", target.Host, path)
	}

	// Exceeding max nesting depth must fail closed.
	deep := ""
	for i := 0; i < maxNestedPathTargetUnwrapDepth+2; i++ {
		deep += "/_proxy/v1/https/hop.example.test"
	}
	deep += "/end"
	deepURL, _ := url.Parse(deep)
	if _, _, _, err := parsePathTargetRequest(deepURL); err == nil {
		t.Fatal("expected deeply nested /_proxy/v1/ path target to fail closed")
	}

	// Structured path-target rewrite must unwrap nested /_proxy/v1/ and mark cross-authority as /_redirect/.
	base, _ := url.Parse("https://origin.example.test/emby/videos/1/master.m3u8")
	session := &dynamicRewriteSession{
		ctx:            context.Background(),
		base:           base,
		pathTargetMode: true,
		seen:           map[string]string{},
	}
	rewritten, err := session.rewriteAgainstSourceKind(
		"https://origin.example.test/_proxy/v1/https/origin.example.test/_proxy/v1/https/evil.example.test/seg.ts",
		base,
		dynamicDiscoverySourceHLS,
		dynamicCapabilityKindResource,
	)
	if err != nil {
		t.Fatalf("rewriteAgainstSourceKind: %v", err)
	}
	if !strings.HasPrefix(rewritten, pathTargetRedirectRoutePrefix+"https/evil.example.test/seg.ts") {
		t.Fatalf("expected credentialless unwrapped route, got %q", rewritten)
	}
}

func TestAuditP1_2_FailoverPlaybackInfoBodyIncrementalRead(t *testing.T) {
	// Declared 10 MiB but EOF immediately: must fail without allocating 10 MiB.
	req := httptest.NewRequest(http.MethodPost, "https://origin.example.test/Items/123/PlaybackInfo", bytes.NewReader(nil))
	req.ContentLength = 10 << 20
	if err := prepareFailoverPlaybackInfoBody(req, 16<<20); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF for short body, got %v", err)
	}

	// Oversized body beyond declared Content-Length must fail.
	reqOver := httptest.NewRequest(http.MethodPost, "https://origin.example.test/Items/123/PlaybackInfo", bytes.NewReader([]byte("abcdef")))
	reqOver.ContentLength = 3
	if err := prepareFailoverPlaybackInfoBody(reqOver, 16<<20); err == nil {
		t.Fatal("expected error when body exceeds declared Content-Length")
	}

	// Exact body succeeds and becomes replayable.
	payload := []byte(`{"UserId":"u1"}`)
	reqOK := httptest.NewRequest(http.MethodPost, "https://origin.example.test/Items/123/PlaybackInfo", bytes.NewReader(payload))
	reqOK.ContentLength = int64(len(payload))
	if err := prepareFailoverPlaybackInfoBody(reqOK, 16<<20); err != nil {
		t.Fatalf("expected exact body to succeed, got %v", err)
	}
	replay, err := reqOK.GetBody()
	if err != nil {
		t.Fatalf("GetBody: %v", err)
	}
	got, _ := io.ReadAll(replay)
	if string(got) != string(payload) {
		t.Fatalf("replayed body mismatch: %q", string(got))
	}
}

func TestAuditP1_3_P1_4_DynamicRedirectAndDirectMainVideoLocation(t *testing.T) {
	// Path-prefixed dynamic capability redirect survives rebuildDynamicResponseHeadersWithPrefix.
	capResp := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": []string{"/emby/_meridian/d/tok123"}},
	}
	rebuildDynamicResponseHeadersWithPrefix(capResp, "/emby")
	if got := capResp.Header.Get("Location"); got != "/emby/_meridian/d/tok123" {
		t.Fatalf("expected path-prefixed capability location to be preserved, got %q", got)
	}

	// Wrong prefix is stripped.
	wrongResp := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": []string{"/other/_meridian/d/tok123"}},
	}
	rebuildDynamicResponseHeadersWithPrefix(wrongResp, "/emby")
	if got := wrongResp.Header.Get("Location"); got != "" {
		t.Fatalf("expected mismatched prefix location to be stripped, got %q", got)
	}

	// replaceResponseWithMainVideoDirectTarget marks resolved and preserves absolute 307 Location.
	req := httptest.NewRequest(http.MethodGet, "https://origin.example.test/Videos/1/stream", nil)
	directTarget, _ := url.Parse("https://cdn.example.test/media/movie.mkv?sig=1")
	directResp := replaceResponseWithMainVideoDirectTarget(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, directTarget)
	if !mainVideoDirectResponseResolved(directResp) {
		t.Fatal("expected replaceResponseWithMainVideoDirectTarget to mark response resolved")
	}
	rebuildDynamicResponseHeadersWithPrefix(directResp, "/emby")
	if got := directResp.Header.Get("Location"); got != directTarget.String() {
		t.Fatalf("expected direct main-video Location to survive header rebuild, got %q", got)
	}
}

func TestAuditP1_5_P2_3_DisjointCacheAndProxiedOutboundCounters(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	site, err := db.CreateSite("cache-site", 18080, "https://origin.example.test", "", "", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	pm := NewProxyManager(db, nil)
	inst := &ProxyInstance{Site: *site}

	rec := httptest.NewRecorder()
	_, _ = pm.meteredOrQuotaCacheWriter(rec, inst, 0).Write(make([]byte, 400))
	_, _ = pm.meteredOrQuotaWriter(rec, inst, 0).Write(make([]byte, 600))

	if got := inst.trafficBytesOut().Load(); got != 600 {
		t.Fatalf("expected proxied bytesOut=600, got %d", got)
	}
	if got := inst.trafficCacheBytesOut().Load(); got != 400 {
		t.Fatalf("expected cacheBytesOut=400, got %d", got)
	}
	totalOut, cacheOut := inst.totalPendingBytesOut()
	if totalOut != 1000 || cacheOut != 400 {
		t.Fatalf("expected totalPendingBytesOut=(1000,400), got (%d,%d)", totalOut, cacheOut)
	}

	now := time.Now()
	merged := mergePendingIntoLogsWithCacheAt(nil, site.ID, 50, totalOut, cacheOut, 2, now)
	if len(merged) != 1 || merged[0].BytesOut != 1000 || merged[0].CacheBytesOut != 400 {
		t.Fatalf("mergePendingIntoLogsWithCacheAt lost CacheBytesOut: %+v", merged)
	}

	if err := pm.flushProxyTraffic(inst); err != nil {
		t.Fatalf("flushProxyTraffic: %v", err)
	}
	updated, err := db.GetSite(site.ID)
	if err != nil {
		t.Fatalf("GetSite: %v", err)
	}
	if updated.TrafficUsedOut != 1000 || updated.TrafficUsedCacheOut != 400 {
		t.Fatalf("expected DB TrafficUsedOut=1000, TrafficUsedCacheOut=400, got out=%d cache=%d", updated.TrafficUsedOut, updated.TrafficUsedCacheOut)
	}
}

func TestAuditP1_6_ProxyInstanceShutdownTimeoutDoesNotHang(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inst := &ProxyInstance{
		ctx:          ctx,
		cancel:       cancel,
		dynamicState: newDynamicSiteState(nil, DynamicProfileLimits{}),
	}
	inst.activeRequests.Add(1) // simulate stuck request handler

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shutdownCancel()

	done := make(chan error, 1)
	go func() {
		done <- inst.shutdown(shutdownCtx)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
	case <-time.After(2 * time.Second):
		inst.activeRequests.Done()
		t.Fatal("ProxyInstance.shutdown blocked past ctx.Done()")
	}
	inst.activeRequests.Done()
}

func TestAuditP1_8_LiveSiteTrafficAndBundleNilCacheSize(t *testing.T) {
	counter := &edgeSiteTrafficCounter{epoch: 2}
	counter.cumulativeIn.Store(500)
	counter.cumulativeOut.Store(600)
	counter.cumulativeCacheOut.Store(400)
	counter.requests.Store(4)

	rt := &edgeAgentRuntime{
		trafficCounters: map[int64]*edgeSiteTrafficCounter{7: counter},
		trafficHosts:    map[int64]string{7: "live.example.test"},
	}

	// P2-8: bundle == nil must return error so Controller preserves last valid cache size.
	if _, err := rt.collectAssetCacheSizes(); err == nil {
		t.Fatal("expected collectAssetCacheSizes to return error when bundle is nil")
	}

	// P1-8: live snapshot carries CumulativeCacheBytesOut and total CumulativeBytesOut = proxied + cache.
	stats := rt.liveSiteTrafficSnapshot()
	if len(stats) != 1 {
		t.Fatalf("expected 1 live site stat, got %d", len(stats))
	}
	if stats[0].CumulativeBytesOut != 1000 || stats[0].CumulativeCacheBytesOut != 400 {
		t.Fatalf("unexpected live snapshot totals: %+v", stats[0])
	}
}

func TestAuditP1_9_AgentReportSourceIPRequiresExternalProxy(t *testing.T) {
	trusted, err := parseTrustedProxyCIDRs("127.0.0.1/32")
	if err != nil {
		t.Fatalf("parseTrustedProxyCIDRs: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://panel.example.test/api/agent/report", nil)
	req.RemoteAddr = "127.0.0.1:44321"
	req.Header.Set("X-Real-IP", "203.0.113.9")

	if got := agentReportSourceIP(req, trusted, false); got != "" {
		t.Fatalf("expected spoofed X-Real-IP to be rejected when external proxy is disabled, got %q", got)
	}
	if got := agentReportSourceIP(req, trusted, true); got != "203.0.113.9" {
		t.Fatalf("expected forwarded IP 203.0.113.9 when external proxy is enabled, got %q", got)
	}
	reqDirect := httptest.NewRequest(http.MethodPost, "https://panel.example.test/api/agent/report", nil)
	reqDirect.RemoteAddr = "198.51.100.7:44321"
	if got := agentReportSourceIP(reqDirect, trusted, false); got != "198.51.100.7" {
		t.Fatalf("expected direct peer IP 198.51.100.7 without forwarding headers, got %q", got)
	}
}

func TestAuditP1_10_BackupRestoreReencryptsWatchBanTokenHashes(t *testing.T) {
	oldJWT := []byte("old-jwt-secret-0123456789abcdef0123456789abcdef")
	newJWT := []byte("new-jwt-secret-fedcba9876543210fedcba9876543210")

	for _, legacyBackup := range []bool{false, true} {
		name := "persisted_key"
		if legacyBackup {
			name = "legacy_without_secrets_table"
		}
		t.Run(name, func(t *testing.T) {
			prevSecret := jwtSecret
			jwtSecret = oldJWT
			defer func() { jwtSecret = prevSecret }()

			dbPath := filepath.Join(t.TempDir(), "restore.db")
			db, err := openDB(dbPath)
			if err != nil {
				t.Fatalf("openDB: %v", err)
			}
			closed := false
			defer func() {
				if !closed {
					db.Close()
				}
			}()
			site, err := db.CreateSite("backup-site", 18082, "https://origin.example.test", "", "", "", "passthrough", 0, 0)
			if err != nil {
				t.Fatalf("CreateSite: %v", err)
			}
			oldHash := watchBanTokenHashWithKey(watchBanTokenKeyForSecret(oldJWT), "secret-emby-token-42")
			nowMS := time.Now().UnixMilli()
			// Insert a watch ban with NO watch_sessions rows (simulating pruned history)
			// to verify lossless token_key_ciphertext migration preserves 100% of bans.
			if _, err := db.db.Exec(`
				INSERT INTO watch_bans (user_name, user_name_norm, backend_host, reason, user_ids_json, device_ids_json, token_hashes_json, created_at_ms, updated_at_ms)
				VALUES ('alice', 'alice', 'origin.example.test', 'abuse', '[]', '[]', ?, ?, ?)`,
				`["`+oldHash+`"]`, nowMS, nowMS); err != nil {
				t.Fatalf("insert watch_ban: %v", err)
			}
			if legacyBackup {
				if _, err := db.db.Exec(`DROP TABLE IF EXISTS watch_ban_secrets`); err != nil {
					t.Fatalf("drop watch_ban_secrets: %v", err)
				}
			}
			db.Close()
			closed = true

			hasTokens, err := backupHasJWTProtectedTokenFile(dbPath)
			if err != nil || !hasTokens {
				t.Fatalf("expected backupHasJWTProtectedTokenFile=true, got (%v, %v)", hasTokens, err)
			}
			if err := reencryptRestoredSecrets(dbPath, oldJWT, nil, newJWT, nil); err != nil {
				t.Fatalf("reencryptRestoredSecrets: %v", err)
			}

			jwtSecret = newJWT
			reopened, err := openDB(dbPath)
			if err != nil {
				t.Fatalf("reopen DB: %v", err)
			}
			defer reopened.Close()
			var keyCipher string
			if err := reopened.db.QueryRow(`SELECT token_key_ciphertext FROM watch_ban_secrets WHERE id=1`).Scan(&keyCipher); err != nil {
				t.Fatalf("query watch_ban_secrets: %v", err)
			}
			plainKeyHex, err := decryptWatchHistoryTokenWithSecret(keyCipher, newJWT)
			if err != nil {
				t.Fatalf("expected watch_ban_secrets to decrypt under newJWT: %v", err)
			}
			if decoded, _ := decodeWatchBanTokenKey(plainKeyHex); len(decoded) != 32 {
				t.Fatalf("expected valid 32-byte key hex, got %q", plainKeyHex)
			}
			if _, err := decryptWatchHistoryTokenWithSecret(keyCipher, oldJWT); err == nil {
				t.Fatal("expected watch_ban_secrets not to decrypt under oldJWT")
			}
			req := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream?api_key=secret-emby-token-42", nil)
			if !reopened.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, req) {
				t.Fatal("expected restored watch ban to still block token after JWT_SECRET rotation with empty watch_sessions")
			}
		})
	}
}

func TestAuditP1_12_SpoofedHeaderCannotShadowResolvedBannedUser(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if _, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
	}); err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}
	// Seed trusted identity mappings for both alice (banned) and bob (unbanned).
	db.rememberUserIdentityWithVerification(1, "site:1", "uid-alice", "alice", "tok-alice", "dev-alice", time.Now().UnixMilli(), false, true)
	db.rememberUserIdentityWithVerification(1, "site:1", "uid-bob", "bob", "tok-bob", "dev-bob", time.Now().UnixMilli(), false, true)

	// Attacker presents alice's real token while spoofing real unbanned UserName="bob" and UserId="uid-bob".
	req := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream?api_key=tok-alice", nil)
	req.Header.Set("X-Emby-Authorization", `MediaBrowser UserName="bob", UserId="uid-bob", DeviceId="dev-alice", Token="tok-alice"`)

	if !db.matchWatchBanRequest(1, "site:1", []string{"origin.example.test"}, req) {
		t.Fatal("spoofed UserName/UserId in header bypassed ban on resolved token identity")
	}
}

func TestAuditP1_13_AuthenticateByNameChecksGzipFormAndOversized(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()
	if _, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
	}); err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	// 1. gzip-compressed JSON body
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write([]byte(`{"Username":"alice","Pw":"pw"}`))
	_ = gz.Close()
	reqGZ := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", bytes.NewReader(gzBuf.Bytes()))
	reqGZ.Header.Set("Content-Encoding", "gzip")
	reqGZ.Header.Set("Content-Type", "application/json")
	if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, reqGZ) {
		t.Fatal("gzip-compressed AuthenticateByName bypassed ban")
	}

	// 2. application/x-www-form-urlencoded body
	reqForm := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader("Username=alice&Pw=pw"))
	reqForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, reqForm) {
		t.Fatal("form-urlencoded AuthenticateByName bypassed ban")
	}

	// 3. Oversized (>64 KiB) body must fail closed when host has active bans
	huge := strings.Repeat(" ", 70*1024) + `{"Username":"alice"}`
	reqHuge := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader(huge))
	reqHuge.Header.Set("Content-Type", "application/json")
	if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, reqHuge) {
		t.Fatal("oversized AuthenticateByName body bypassed ban instead of failing closed")
	}
}

func TestAuditP1_14_P2_16_MetadataOnlyNoDoubleCountAndPausedZero(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	site, err := db.CreateSite("hist-site", 18081, "https://origin.example.test", "", "", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	base := time.Now().Add(-2 * time.Minute).UnixMilli()
	sessHash := strings.Repeat("b", 64)
	ev1 := watchHistoryEvent{
		SiteID:         site.ID,
		SessionHash:    sessHash,
		UpstreamItemID: "item-1",
		MediaType:      "Movie",
		Title:          "Film",
		UserName:       "alice",
		EventType:      "start",
		ObservedAtMS:   base,
	}
	ev2 := ev1
	ev2.EventType = "progress"
	ev2.ObservedAtMS = base + 30000
	if _, err := db.writeWatchHistoryBatch([]watchHistoryEvent{ev1, ev2}); err != nil {
		t.Fatalf("batch 1: %v", err)
	}

	// Batch 2 contains an async MetadataOnly backfill (round-tripped through JSON
	// as Edge Agent / inbox transport does) with an older timestamp AND a new progress at base+60s.
	evMeta := ev1
	evMeta.Title = "Film (Enriched)"
	evMeta.ObservedAtMS = base + 5000
	evMeta.IsPaused = true
	evMeta.MetadataOnly = true
	metaJSON, err := json.Marshal(evMeta)
	if err != nil {
		t.Fatalf("marshal evMeta: %v", err)
	}
	var evMetaDecoded watchHistoryEvent
	if err := json.Unmarshal(metaJSON, &evMetaDecoded); err != nil {
		t.Fatalf("unmarshal evMeta: %v", err)
	}
	if !evMetaDecoded.MetadataOnly {
		t.Fatal("expected MetadataOnly to survive JSON round-trip for Edge Agent transport")
	}
	ev3 := ev1
	ev3.EventType = "progress"
	ev3.ObservedAtMS = base + 60000
	if _, err := db.writeWatchHistoryBatch([]watchHistoryEvent{evMetaDecoded, ev3}); err != nil {
		t.Fatalf("batch 2: %v", err)
	}

	var watchedMS int64
	if err := db.db.QueryRow(`SELECT watched_ms FROM watch_sessions WHERE session_hash = ?`, sessHash).Scan(&watchedMS); err != nil {
		t.Fatalf("query watched_ms: %v", err)
	}
	if watchedMS != 60000 {
		t.Fatalf("expected watched_ms=60000 without metadataOnly double-count, got %d", watchedMS)
	}

	// P2-16: paused-only session records watched_ms=-1 and reports 0 watched seconds.
	if got := watchSessionWatchedSeconds(-1, 1000, 61000, 61000, 100000000, false); got != 0 {
		t.Fatalf("expected paused-only watched_ms=-1 to report 0s, got %d", got)
	}
}

func TestAuditP2_Misc_AssetCachePlaybackInfoNodeOffsetAndIPv6Zone(t *testing.T) {
	// P2-4: duplicate Accept-Encoding headers must produce distinct cache keys.
	cache := &assetCache{dir: t.TempDir()}
	site := Site{ID: 1, Name: "s", AssetCacheEnabled: true, AssetCacheRules: "*/Items/*/Images/*"}
	target, _ := url.Parse("https://origin.example.test/Items/1/Images/Primary")
	r1 := httptest.NewRequest(http.MethodGet, target.String(), nil)
	r1.Header.Add("Accept-Encoding", "gzip")
	r2 := httptest.NewRequest(http.MethodGet, target.String(), nil)
	r2.Header.Add("Accept-Encoding", "gzip")
	r2.Header.Add("Accept-Encoding", "br")
	k1 := cache.request(site, r1, target)
	k2 := cache.request(site, r2, target)
	if k1 == nil || k2 == nil || k1.key == k2.key {
		t.Fatalf("expected duplicate Accept-Encoding headers to produce distinct cache keys")
	}

	// P2-5: camelCase directStreamUrl writeback.
	base, _ := url.Parse("https://origin.example.test/Items/1/PlaybackInfo")
	session := &dynamicRewriteSession{
		ctx:             context.Background(),
		base:            base,
		rewriteRelative: true,
		issuer: &dynamicCapabilityIssuer{
			pathPrefix: "/emby",
			policy:     dynamicRedirectPolicy{limits: DynamicProfileLimits{MaxBodyBytes: 64 << 10, MaxURLsPerResponse: 64}},
		},
		seen: map[string]string{},
	}
	payload := map[string]any{
		"MediaSources": []any{
			map[string]any{
				"directStreamUrl": "/Videos/1/stream.mp4",
			},
		},
	}
	raw, _ := json.Marshal(payload)
	rewritten, err := rewritePlaybackInfoResponse(raw, session)
	if err != nil {
		t.Fatalf("rewritePlaybackInfoJSON: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rewritten, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	src := parsed["MediaSources"].([]any)[0].(map[string]any)
	if got, _ := src["directStreamUrl"].(string); got != "/emby/Videos/1/stream.mp4" {
		t.Fatalf("expected camelCase directStreamUrl to be updated in place, got %+v", src)
	}
	if _, wrongKey := src["DirectStreamUrl"]; wrongKey {
		t.Fatalf("unexpected PascalCase DirectStreamUrl key created alongside camelCase: %+v", src)
	}

	// P2-9: CreateControlNode persists TrafficManualOffsetBytes.
	db, err := openDB(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()
	created, _, err := db.CreateControlNode(NodeCreateInput{
		Name:                     "edge-offset-test",
		AddressV4:                "198.51.100.20",
		Port:                     9090,
		TrafficManualOffsetBytes: 123456789,
	}, time.Now())
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	var persistedOffset int64
	if err := db.db.QueryRow(`SELECT traffic_manual_offset_bytes FROM control_nodes WHERE id = ?`, created.ID).Scan(&persistedOffset); err != nil {
		t.Fatalf("query traffic_manual_offset_bytes: %v", err)
	}
	if persistedOffset != 123456789 {
		t.Fatalf("expected traffic_manual_offset_bytes=123456789, got %d", persistedOffset)
	}

	// P2-19: zoned IPv6 rejected by both region & country resolvers.
	if _, static := clientIPRegionStatic("fe80::1%eth0"); static != clientIPRegionUnknown {
		t.Fatalf("expected zoned IPv6 to return unknown region, got %q", static)
	}
	if _, static := clientIPRegionStatic("2001:db8::1%eth0"); static != clientIPRegionUnknown {
		t.Fatalf("expected zoned IPv6 2001:db8::1%%eth0 to return unknown region, got %q", static)
	}
	countryResolver, err := newClientCountryResolver("https://country.example.test/{ip}", &http.Client{})
	if err != nil {
		t.Fatalf("newClientCountryResolver: %v", err)
	}
	defer countryResolver.close()
	if got := countryResolver.lookup(context.Background(), "2606:4700:4700::1111%eth0"); got != "" {
		t.Fatalf("expected zoned IPv6 country lookup to be empty, got %q", got)
	}
}

func TestAuditPass2_P1_1_DynamicStateClosedDoesNotPanic(t *testing.T) {
	rt := newDynamicRuntime()
	st := newDynamicSiteState(rt, DynamicProfileLimits{MaxActiveCapabilities: 16, IdleExpirySeconds: 60})
	st.close()

	now := time.Now()
	if _, ok := st.registerCapability("tok-1", "k-1", now.Add(time.Minute), now, nil); ok {
		t.Fatal("expected registerCapability on closed dynamicSiteState to return false")
	}
	if _, ok := st.reuseCapability("k-1", now); ok {
		t.Fatal("expected reuseCapability on closed dynamicSiteState to return false")
	}
	if st.hasCapability("tok-1", now) {
		t.Fatal("expected hasCapability on closed dynamicSiteState to return false")
	}
	if st.useCapability("tok-1", now) {
		t.Fatal("expected useCapability on closed dynamicSiteState to return false")
	}
	if st.settleCapabilities([]string{"tok-1"}, true, now) {
		t.Fatal("expected settleCapabilities on closed dynamicSiteState to return false")
	}
	st.learnPlaybackPath("/Videos/1/stream", now)
	if st.hasLearnedPlaybackPath("/Videos/1/stream", now) {
		t.Fatal("expected learnPlaybackPath on closed dynamicSiteState to be ignored")
	}
}

func TestAuditPass2_P1_2_P1_3_P2_1_PathTargetAndHLSScan(t *testing.T) {
	// Inbound cross-authority nested /_proxy/v1/ must force credentialless=true.
	crossURL, _ := url.Parse("/_proxy/v1/https/origin.example.test/foo/_proxy/v1/https/evil.example.test/steal")
	target, _, _, err := parsePathTargetRequest(crossURL)
	if err != nil || target.Host != "evil.example.test" {
		t.Fatalf("expected cross-authority target evil.example.test, got %v err=%v", target, err)
	}
	reqCross := httptest.NewRequest(http.MethodGet, "https://gw.example.test"+crossURL.String(), nil)
	reqCross = reqCross.WithContext(pathTargetRequestContext(reqCross.Context(), crossURL, target))
	if !pathTargetCredentiallessRequest(reqCross) {
		t.Fatal("expected cross-authority nested /_proxy/v1/ inbound request to force credentialless=true")
	}

	// Same-authority nested compatibility URL keeps credentialless=false.
	sameURL, _ := url.Parse("/https://origin.example.test/emby/_proxy/v1/https/origin.example.test/Videos/1/stream")
	sameTarget, _, _, err := parsePathTargetRequest(sameURL)
	if err != nil || sameTarget.Host != "origin.example.test" {
		t.Fatalf("expected same-authority target origin.example.test, got %v err=%v", sameTarget, err)
	}
	reqSame := httptest.NewRequest(http.MethodGet, "https://gw.example.test"+sameURL.String(), nil)
	reqSame = reqSame.WithContext(pathTargetRequestContext(reqSame.Context(), sameURL, sameTarget))
	if pathTargetCredentiallessRequest(reqSame) {
		t.Fatal("expected same-authority nested compatibility URL to preserve credentials")
	}

	// Percent-encoded %5fproxy/v1/ must not evade nested unwrapping in structured rewrite.
	base, _ := url.Parse("https://origin.example.test/emby/master.m3u8")
	session := &dynamicRewriteSession{
		ctx:            context.Background(),
		base:           base,
		pathTargetMode: true,
		seen:           map[string]string{},
	}
	encodedRoute, err := session.rewriteAgainstSourceKind(
		"https://origin.example.test/x/%5fproxy/v1/https/evil.example.test/steal",
		base,
		dynamicDiscoverySourceHLS,
		dynamicCapabilityKindResource,
	)
	if err != nil {
		t.Fatalf("rewriteAgainstSourceKind encoded: %v", err)
	}
	if !strings.HasPrefix(encodedRoute, pathTargetRedirectRoutePrefix+"https/evil.example.test/steal") {
		t.Fatalf("expected percent-encoded nested path to unwrap to credentialless route, got %q", encodedRoute)
	}

	// Path-target DASH cross-origin <BaseURL>: child URL resolved against CDN base must still be credentialless.
	cdnBase, _ := url.Parse("https://cdn.other.example.test/segments/")
	childRoute, err := session.rewriteAgainstSourceKind("seg1.m4s", cdnBase, dynamicDiscoverySourceDASH, dynamicCapabilityKindResource)
	if err != nil {
		t.Fatalf("rewriteAgainstSourceKind dash child: %v", err)
	}
	if !strings.HasPrefix(childRoute, pathTargetRedirectRoutePrefix+"https/cdn.other.example.test/segments/seg1.m4s") {
		t.Fatalf("expected cross-origin DASH BaseURL child to be credentialless, got %q", childRoute)
	}

	// P2-1: bare \r line endings and delimiterless extension tag URLs must be detected as unsafe.
	if _, unsafe := scanHLSManifestURLs([]byte("#EXTM3U\r#EXTINF:10,\rhttp://127.0.0.1/secret.ts")); !unsafe {
		t.Fatal("expected bare CR HLS manifest with internal URL to be marked unsafe")
	}
	if _, unsafe := scanHLSManifestURLs([]byte("#EXTM3U\n#EXT-X-CUSTOM:http://127.0.0.1/secret.ts\n")); !unsafe {
		t.Fatal("expected delimiterless extension tag URL to be marked unsafe")
	}
}

func TestAuditPass2_P1_4_EdgeAgentClosingRejectsApply(t *testing.T) {
	rt := &edgeAgentRuntime{}
	var applyErr error
	rt.onQuiescedFlush = func() {
		// Simulate concurrent apply() arriving while quiesce(true) released lifecycleMu for final flush.
		applyErr = rt.apply(AgentRuntimeConfig{})
	}
	if err := rt.close(); err != nil {
		t.Fatalf("rt.close: %v", err)
	}
	if !errors.Is(applyErr, errEdgeEventStoreClosed) {
		t.Fatalf("expected apply() during quiesce(true) to return errEdgeEventStoreClosed, got %v", applyErr)
	}
}

func TestAuditPass2_P1_7_P1_8_P1_9_WatchBanBypassHardening(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	ban, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
	})
	if err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	// P1-7: decoy X-Emby-Authorization token + real banned token in X-Emby-Token fails closed (conflicting tokens).
	reqShadow := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream", nil)
	reqShadow.Header.Set("X-Emby-Authorization", `MediaBrowser Token="decoy-token", DeviceId="decoy-dev"`)
	reqShadow.Header.Set("X-Emby-Token", "real-banned-token")
	if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, reqShadow) {
		t.Fatal("expected conflicting multi-source tokens on banned host to fail closed")
	}

	// P1-8: BOM-prefixed JSON, conflicting JSON key casing, duplicate Content-Encoding, uppercase form key, and query login.
	cases := []struct {
		name string
		req  func() *http.Request
	}{
		{
			name: "utf8-bom-json",
			req: func() *http.Request {
				body := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"Username":"alice","Pw":"x"}`)...)
				r := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", bytes.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				return r
			},
		},
		{
			name: "conflicting-json-casing",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader(`{"Username":"innocent","username":"alice","Pw":"x"}`))
				r.Header.Set("Content-Type", "application/json")
				return r
			},
		},
		{
			name: "duplicate-content-encoding",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader(`{"Username":"innocent"}`))
				r.Header.Add("Content-Encoding", "identity")
				r.Header.Add("Content-Encoding", "gzip")
				return r
			},
		},
		{
			name: "uppercase-form-username",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader("USERNAME=alice&Pw=x"))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				return r
			},
		},
		{
			name: "query-string-empty-body",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName?Username=alice", nil)
			},
		},
	}
	for _, tc := range cases {
		if !db.matchWatchBanRequest(1, "", []string{"origin.example.test"}, tc.req()) {
			t.Fatalf("AuthenticateByName bypass in case %s", tc.name)
		}
	}

	// P1-9: unverified byToken binding (e.g. GET /Users/{id} by admin) must NOT auto-link admin token into watch_bans.
	db.rememberUserIdentity(1, "site:1", "uid-alice", "alice", "admin-token-001", "dev-admin", time.Now().UnixMilli(), false)
	if _, _, ok := db.resolveTrustedTokenUserIdentity(1, "site:1", "admin-token-001"); ok {
		t.Fatal("expected unverified rememberUserIdentity not to satisfy resolveTrustedTokenUserIdentity")
	}
	reqAdmin := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Items?api_key=admin-token-001", nil)
	_ = db.matchWatchBanRequest(1, "site:1", []string{"origin.example.test"}, reqAdmin)
	time.Sleep(50 * time.Millisecond)
	bans, err := db.ListWatchBans()
	if err != nil || len(bans) != 1 || bans[0].ID != ban.ID {
		t.Fatalf("ListWatchBans: %v %+v", err, bans)
	}
	if bans[0].LinkedTokenCount != 0 {
		t.Fatalf("unverified byToken entry poisoned watch_bans.token_hashes_json: %+v", bans[0])
	}
}

func TestPass3_M1_ProxyAndRewriteHardening(t *testing.T) {
	// P1-1: applyUpstreamURL must clean dot segments BEFORE joining upstream.Path.
	upstream, err := url.Parse("https://origin.example.test/tenant/emby")
	if err != nil {
		t.Fatalf("url.Parse upstream: %v", err)
	}
	for _, rawPath := range []string{"/../admin", "/items/../../admin", "/./../secret"} {
		reqURL := &url.URL{Path: rawPath}
		applyUpstreamURL(reqURL, upstream)
		if !strings.HasPrefix(reqURL.Path, "/tenant/emby/") {
			t.Fatalf("applyUpstreamURL(%q) escaped upstream base path: got %q", rawPath, reqURL.Path)
		}
	}

	// P1-2: DASH preserved-body URL scanner must reject URLs split by comments or CDATA.
	dashComment := []byte(`<?xml version="1.0"?><MPD><Period><BaseURL>http<!---->://127.0.0.1:8080/internal/</BaseURL></Period></MPD>`)
	if _, unsafe := scanDASHManifestURLs(dashComment); !unsafe {
		t.Fatal("expected DASH scanner to reject loopback URL split across XML comment")
	}
	dashCDATA := []byte(`<?xml version="1.0"?><MPD><Period><BaseURL>http<![CDATA[://127.0.0.1:8080/internal/]]></BaseURL></Period></MPD>`)
	if _, unsafe := scanDASHManifestURLs(dashCDATA); !unsafe {
		t.Fatal("expected DASH scanner to reject loopback URL split across CDATA")
	}

	// P1-3: HLS raw attribute scanner must not skip delimiterless URLs after unclosed quote and must catch backslash prefixes.
	hlsUnclosed := "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-CUSTOM:http://127.0.0.1/secret,\"x\n#EXTINF:10,\nseg.ts\n"
	if _, unsafe := scanHLSManifestURLs([]byte(hlsUnclosed)); !unsafe {
		t.Fatal("expected HLS scanner to catch loopback URL before unclosed quote")
	}
	for _, prefix := range []string{`/\127.0.0.1/secret`, `\/127.0.0.1/secret`, `\\127.0.0.1/secret`} {
		hlsBackslash := "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-CUSTOM:" + prefix + "\n#EXTINF:10,\nseg.ts\n"
		if _, unsafe := scanHLSManifestURLs([]byte(hlsBackslash)); !unsafe {
			t.Fatalf("expected HLS scanner to reject backslash network-path reference %q", prefix)
		}
	}

	// P2-1: restoreDASHLocalTemplateMarkers must re-escape literal '$' back to '$$'.
	markers := []dashTemplateMarker{
		{literal: true, sentinel: "lit1"},
		{expression: "Number", sentinel: "expr1"},
	}
	got, err := restoreDASHLocalTemplateMarkers("/path/seg-$-expr1.m4s", markers)
	if err != nil {
		t.Fatalf("restoreDASHLocalTemplateMarkers: %v", err)
	}
	if got != "/path/seg-$$-$Number$.m4s" {
		t.Fatalf("restoreDASHLocalTemplateMarkers = %q, want %q", got, "/path/seg-$$-$Number$.m4s")
	}
}

func TestPass3_M2_TrafficOverflowSaturationAndAgentLease(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "meridian.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	now := time.Now().UTC()
	site, err := db.CreateSite("overflow-site", 18096, "https://origin.example.test", "", "fixed", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	// Trigger massive counter updates that would overflow SQLite INTEGER to REAL without saturation.
	const halfMax = int64(5_000_000_000_000_000_000)
	if err := db.addTrafficWithRequestsAndCacheAt(site.ID, halfMax, halfMax, 0, 10, now); err != nil {
		t.Fatalf("first addTrafficWithRequestsAndCacheAt: %v", err)
	}
	if err := db.addTrafficWithRequestsAndCacheAt(site.ID, halfMax, halfMax, 0, 10, now); err != nil {
		t.Fatalf("second addTrafficWithRequestsAndCacheAt: %v", err)
	}
	loadedSite, err := db.GetSite(site.ID)
	if err != nil {
		t.Fatalf("GetSite after saturated overflow failed (REAL promotion?): %v", err)
	}
	if loadedSite.TrafficUsed != 9223372036854775807 {
		t.Fatalf("TrafficUsed = %d, want MaxInt64", loadedSite.TrafficUsed)
	}
	if _, err := db.SumTrafficSince(now.Add(-time.Hour), "bidirectional"); err != nil {
		t.Fatalf("SumTrafficSince after overflow: %v", err)
	}
	if _, err := db.SumRequestsSince(now.Add(-time.Hour)); err != nil {
		t.Fatalf("SumRequestsSince after overflow: %v", err)
	}

	// P2-4: claimAgentLeaseTx rejects session-less requests once an active session exists.
	node, _, err := db.CreateControlNode(NodeCreateInput{
		Name: "lease-node", Address: "198.51.100.20", Priority: 100, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	lease1, err := claimAgentLeaseTx(tx, node.ID, "sess-active", 1, now)
	if err != nil || lease1 == "" {
		tx.Rollback()
		t.Fatalf("initial claimAgentLeaseTx: lease=%q err=%v", lease1, err)
	}
	if _, err := claimAgentLeaseTx(tx, node.ID, "", 0, now); !errors.Is(err, errStaleAgentSession) {
		tx.Rollback()
		t.Fatalf("expected errStaleAgentSession for session-less claim with active session, got %v", err)
	}
	tx.Rollback()
}

func TestPass3_M3_WatchBanSecretsLazyAndTxSafe(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "meridian.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	// P0-1: fresh DB with zero watch bans must NOT eagerly populate watch_ban_secrets.
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM watch_ban_secrets WHERE TRIM(token_key_ciphertext)<>''`).Scan(&count); err != nil {
		t.Fatalf("query watch_ban_secrets: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 eager watch_ban_secrets rows on empty DB, got %d", count)
	}

	// P1-7: currentAgentWatchBanPolicy with nil snapshot inside an open SQLite transaction must NEVER deadlock.
	db.watchBans.Store(nil)
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback()
	done := make(chan *AgentWatchBanPolicy, 1)
	go func() {
		done <- db.currentAgentWatchBanPolicy()
	}()
	select {
	case policy := <-done:
		if policy == nil || policy.TokenKey == "" {
			t.Fatalf("unexpected policy: %+v", policy)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("currentAgentWatchBanPolicy deadlocked on SetMaxOpenConns(1) inside open transaction")
	}
}

func TestPass3_M4_WatchBanBypassAndMetadataBackfillFixes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "meridian.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	site, err := db.CreateSite("ban-site", 18097, "https://origin.example.test", "", "fixed", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	ban, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
		DeviceID:    "iPad, Pro",
	})
	if err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}
	// Link a user_id to the ban so UID path tests exercise it.
	if _, err := db.db.Exec(`UPDATE watch_bans SET user_ids_json=? WHERE id=?`, `["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]`, ban.ID); err != nil {
		t.Fatalf("update user_ids_json: %v", err)
	}
	if err := db.loadWatchBanCache(); err != nil {
		t.Fatalf("loadWatchBanCache: %v", err)
	}

	// P0-3: Dot-segment and double-slash paths must still hit AuthenticateByName and UID bans.
	for _, p := range []string{"/Users/./AuthenticateByName", "/Users/x/../AuthenticateByName", "/Users//AuthenticateByName"} {
		r := httptest.NewRequest(http.MethodPost, "https://edge.example.test"+p, strings.NewReader(`{"Username":"alice","Pw":"x"}`))
		r.Header.Set("Content-Type", "application/json")
		if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, r) {
			t.Fatalf("P0-3 login ban bypassed via path %q", p)
		}
	}
	for _, p := range []string{"/Users/./aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/Items", "/Users/decoy/../aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/Items"} {
		r := httptest.NewRequest(http.MethodGet, "https://edge.example.test"+p, nil)
		if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, r) {
			t.Fatalf("P0-3 UID path ban bypassed via path %q", p)
		}
	}

	// P0-4: Semicolon in query string must fail closed instead of dropping query credentials.
	reqSemiStream := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream?x=;&api_key=anytoken", nil)
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqSemiStream) {
		t.Fatal("P0-4 semicolon query must fail closed on banned host")
	}
	reqSemiLogin := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName?x=;&Username=alice&Pw=x", nil)
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqSemiLogin) {
		t.Fatal("P0-4 semicolon query login must fail closed on banned host")
	}

	// P0-5: XML and multipart/form-data on AuthenticateByName must fail closed on banned host.
	reqXML := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader(`<?xml version="1.0"?><AuthenticateUserByName><Username>alice</Username></AuthenticateUserByName>`))
	reqXML.Header.Set("Content-Type", "application/xml")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqXML) {
		t.Fatal("P0-5 XML login must fail closed on banned host")
	}
	reqMultipart := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"Username\"\r\n\r\nalice\r\n--b--\r\n"))
	reqMultipart.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqMultipart) {
		t.Fatal("P0-5 multipart login must fail closed on banned host")
	}

	// P1-8: 16 decoy headers + banned path UID must fail closed on truncation.
	reqOverflow := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Users/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/Items", nil)
	for i := 0; i < 16; i++ {
		reqOverflow.Header.Add("X-Emby-User-Id", fmt.Sprintf("decoy-%02d", i))
	}
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqOverflow) {
		t.Fatal("P1-8 credential limit overflow must fail closed on banned host")
	}

	// P1-9: IPv6 and IPv4-mapped IPv6 canonicalization.
	if got := normalizeWatchBanBackendHost("[2001:db8:0::1]:8096"); got != "2001:db8::1" {
		t.Fatalf("normalizeWatchBanBackendHost IPv6 = %q, want 2001:db8::1", got)
	}
	if got := normalizeWatchBanBackendHost("[::ffff:192.0.2.1]:8096"); got != "192.0.2.1" {
		t.Fatalf("normalizeWatchBanBackendHost mapped IPv4 = %q, want 192.0.2.1", got)
	}

	// P2-7: Quoted comma DeviceId matches ban.
	reqCommaDev := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Items", nil)
	reqCommaDev.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Test", DeviceId="iPad, Pro", Token="tok1"`)
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqCommaDev) {
		t.Fatal("P2-7 quoted comma DeviceId failed to match watch ban")
	}

	// P1-10: MetadataOnly backfill must NOT resurrect a deleted watch session.
	nowMS := time.Now().UnixMilli()
	ev := watchHistoryEvent{
		SiteID:         site.ID,
		UpstreamItemID: "item-meta-1",
		SessionHash:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		ObservedAtMS:   nowMS,
		EventType:      "progress",
		Title:          "Backfilled Title",
		MetadataOnly:   true,
	}
	if skipped, err := db.writeWatchHistoryBatch([]watchHistoryEvent{ev}); err != nil {
		t.Fatalf("writeWatchHistoryBatch MetadataOnly: %v", err)
	} else if skipped != 1 {
		t.Fatalf("expected MetadataOnly event for deleted/missing session to be skipped, got skipped=%d", skipped)
	}
	var sessionCount int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM watch_sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count watch_sessions: %v", err)
	}
	if sessionCount != 0 {
		t.Fatalf("MetadataOnly event resurrected deleted watch_sessions row: count=%d", sessionCount)
	}

	// P2-8: userIdentityCache.copySiteEntries preserves verified token across edge bundle reload.
	oldDB := &DB{edgeEphemeral: true, userIdentities: newUserIdentityCache(), edgeCentralSiteIDs: map[int64]int64{1: 42}}
	newDB := &DB{edgeEphemeral: true, userIdentities: newUserIdentityCache(), edgeCentralSiteIDs: map[int64]int64{7: 42}}
	oldDB.rememberUserIdentityWithVerification(1, "src1", "uid-1", "alice", "edge-tok-1", "dev-1", nowMS, false, true)
	oldDB.userIdentities.copySiteEntries(1, 7, newDB.userIdentities, time.Now())
	if gotUID, gotName, ok := newDB.resolveTrustedTokenUserIdentity(7, "src1", "edge-tok-1"); !ok || gotUID != "uid-1" || gotName != "alice" {
		t.Fatalf("P2-8 copySiteEntries lost verified token across local ID remap: ok=%v uid=%q name=%q", ok, gotUID, gotName)
	}
}

func TestPass4_M1_DotSegmentScannerAndGzipFixes(t *testing.T) {
	// P1-1: cleanInboundRequestDotSegments collapses dot segments before pre-upstream classification.
	for _, tc := range []struct {
		raw, want string
	}{
		{"/./Videos/123/stream", "/Videos/123/stream"},
		{"/x/../_meridian/d/tok1", "/_meridian/d/tok1"},
		{"/./Items/123/PlaybackInfo", "/Items/123/PlaybackInfo"},
	} {
		u := &url.URL{Path: tc.raw}
		cleanInboundRequestDotSegments(u)
		if u.Path != tc.want {
			t.Fatalf("cleanInboundRequestDotSegments(%q) = %q, want %q", tc.raw, u.Path, tc.want)
		}
	}

	// P1-2: hlsScanRawAttributeValues catches KEY=//... and KEY=\\... after an unclosed quote.
	for _, line := range []string{
		`#EXT-X-KEY:METHOD=AES-128,BAD="unclosed,URI="//127.0.0.1/key"`,
		`#EXT-X-KEY:METHOD=AES-128,BAD="unclosed,URI=//127.0.0.1/key`,
		`#EXT-X-KEY:METHOD=AES-128,BAD="unclosed,URI=\\127.0.0.1\key`,
	} {
		playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:10\n" + line + "\n#EXTINF:10,\nseg.ts\n"
		if _, unsafe := scanHLSManifestURLs([]byte(playlist)); !unsafe {
			t.Fatalf("P1-2 HLS scanner missed unsafe raw attribute in line: %s", line)
		}
	}

	// P1-3: scanDASHManifestURLs rejects mixed-content URL splitting, excessive depth, and nested ProcInst.
	dashMixed := []byte(`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period><BaseURL>http:/<x xmlns="urn:x">/</x>127.0.0.1/secret/</BaseURL></Period></MPD>`)
	if _, unsafe := scanDASHManifestURLs(dashMixed); !unsafe {
		t.Fatal("P1-3 DASH scanner failed to reject mixed-content split URL")
	}
	var deep strings.Builder
	for i := 0; i < globalDynamicMaxParseDepth+5; i++ {
		deep.WriteString("<a>")
	}
	for i := 0; i < globalDynamicMaxParseDepth+5; i++ {
		deep.WriteString("</a>")
	}
	if _, unsafe := scanDASHManifestURLs([]byte(deep.String())); !unsafe {
		t.Fatal("P1-3 DASH scanner failed to reject excessive XML nesting depth")
	}
	dashInnerPI := []byte(`<MPD><?xml version="1.0"?></MPD>`)
	if _, unsafe := scanDASHManifestURLs(dashInnerPI); !unsafe {
		t.Fatal("P1-3 DASH scanner failed to reject nested xml ProcInst")
	}

	// P2-1: oversized chunked gzip exceeding compressed limit replays cleanly (non-fatal) instead of pathTargetFatalReadError.
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(bytes.Repeat([]byte("A1B2C3D4E5F6G7H8"), 400))
	_ = gzw.Close()
	req := httptest.NewRequest(http.MethodGet, "https://origin.example.test/manifest.m3u8", nil)
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Encoding": []string{"gzip"}},
		ContentLength: -1,
		Body:          io.NopCloser(bytes.NewReader(gzBuf.Bytes())),
		Request:       req,
	}
	_, _, _, readErr := readPathTargetStructuredBody(resp, 32)
	if readErr == nil {
		t.Fatal("expected limit error for oversized chunked gzip")
	}
	var fatalErr *pathTargetFatalReadError
	if errors.As(readErr, &fatalErr) {
		t.Fatalf("P2-1 oversized chunked gzip returned fatal error instead of replayable limit error: %v", readErr)
	}
	replayed, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(replayed, gzBuf.Bytes()) {
		t.Fatalf("P2-1 replayed gzip body mismatch: len=%d want=%d err=%v", len(replayed), gzBuf.Len(), err)
	}
}

func TestPass4_M2_MultiRowSQLiteSumSaturationAndIPv6OnlyEnroll(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "meridian.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	now := time.Now().UTC().Truncate(time.Minute)
	site, err := db.CreateSite("multi-row-overflow", 18098, "https://origin.example.test", "", "fixed", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	const halfMax = int64(5_000_000_000_000_000_000)
	// Insert TWO distinct minute buckets so SQLite SUM() must aggregate > MaxInt64 across rows.
	if err := db.addTrafficWithRequestsAndCacheAt(site.ID, halfMax, halfMax, 0, halfMax, now.Add(-time.Minute)); err != nil {
		t.Fatalf("bucket 1: %v", err)
	}
	if err := db.addTrafficWithRequestsAndCacheAt(site.ID, halfMax, halfMax, 0, halfMax, now); err != nil {
		t.Fatalf("bucket 2: %v", err)
	}
	total, err := db.SumTrafficSince(now.Add(-time.Hour), "outbound")
	if err != nil || total != 9223372036854775807 {
		t.Fatalf("SumTrafficSince multi-row overflow: total=%d err=%v", total, err)
	}
	bySite, err := db.SumTrafficSinceBySite(now.Add(-time.Hour), "outbound")
	if err != nil || bySite[site.ID] != 9223372036854775807 {
		t.Fatalf("SumTrafficSinceBySite multi-row overflow: got=%d err=%v", bySite[site.ID], err)
	}
	forSite, err := db.SumTrafficSinceForSite(site.ID, now.Add(-time.Hour), "outbound")
	if err != nil || forSite != 9223372036854775807 {
		t.Fatalf("SumTrafficSinceForSite multi-row overflow: got=%d err=%v", forSite, err)
	}
	reqTotal, err := db.SumRequestsSince(now.Add(-time.Hour))
	if err != nil || reqTotal != 9223372036854775807 {
		t.Fatalf("SumRequestsSince multi-row overflow: got=%d err=%v", reqTotal, err)
	}
	trends, err := db.GetTrafficTrendLogsGrouped(&site.ID, now.Add(-30*time.Minute), now.Add(30*time.Minute), time.Hour)
	if err != nil || len(trends) != 1 || trends[0].BytesOut != 9223372036854775807 {
		t.Fatalf("GetTrafficTrendLogsGrouped multi-row overflow: len=%d trends=%+v err=%v", len(trends), trends, err)
	}

	// P2-3: manual IPv6-only node auto-filling IPv4 on enrollment marks address_source=enrollment.
	_, enrollToken, err := db.CreateControlNode(NodeCreateInput{
		Name: "ipv6-only-node", AddressV6: "2001:db8::9", Priority: 100, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	enrolled, _, err := db.EnrollControlNodeFromSource(enrollToken, now, "198.51.100.7")
	if err != nil {
		t.Fatalf("EnrollControlNodeFromSource: %v", err)
	}
	if enrolled.AddressV4 != "198.51.100.7" || enrolled.AddressSource != nodeAddressSourceEnrollment {
		t.Fatalf("P2-3 IPv4 auto-fill on manual-IPv6 node: v4=%q source=%q, want enrollment", enrolled.AddressV4, enrolled.AddressSource)
	}
}

func TestPass4_M4_WatchBanHeaderAndAuthByNameBypasses(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "meridian.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	site, err := db.CreateSite("pass4-ban", 18099, "https://origin.example.test", "", "fixed", "", "passthrough", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	ban, err := db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "alice",
		BackendHost: "origin.example.test",
		DeviceID:    "dev-alice",
	})
	if err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}
	tokHash := watchBanTokenHashWithKey(db.watchBanTokenKey(), "tok-alice")
	if _, err := db.db.Exec(`UPDATE watch_bans SET token_hashes_json=? WHERE id=?`, `["`+tokHash+`"]`, ban.ID); err != nil {
		t.Fatalf("update token_hashes_json: %v", err)
	}
	if err := db.loadWatchBanCache(); err != nil {
		t.Fatalf("loadWatchBanCache: %v", err)
	}

	// P1-5: Authorization parser differentials must all match ban or fail closed.
	authHeaders := []string{
		`MediaBrowser Client="x\", Token="tok-alice", DeviceId="other"`,
		`MediaBrowser Client=a', Token="tok-alice", DeviceId="other"`,
		`MediaBrowser Client="unclosed, Token="tok-alice"`,
		`MediaBrowser Client="App" Token="tok-alice" DeviceId="other"`,
		`MediaBrowser Token="%74ok-alice"`,
		`MediaBrowser DeviceId="%64ev-alice"`,
	}
	for _, hdr := range authHeaders {
		r := httptest.NewRequest(http.MethodGet, "https://edge.example.test/Videos/1/stream", nil)
		r.Header.Set("X-Emby-Authorization", hdr)
		if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, r) {
			t.Fatalf("P1-5 watch ban bypassed with Authorization header: %s", hdr)
		}
	}

	// P1-6: Format suffixes, predefined DTO route, duplicate Content-Type, and non-POST verb override.
	reqJSONSuffix := httptest.NewRequest(http.MethodPost, "https://edge.example.test/emby/Users/AuthenticateByName.json", strings.NewReader(`{"Username":"alice","Pw":"x"}`))
	reqJSONSuffix.Header.Set("Content-Type", "application/json")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqJSONSuffix) {
		t.Fatal("P1-6 AuthenticateByName.json bypassed login ban")
	}
	if embyUserIdentityRouteKind(http.MethodPost, "/emby/Users/./AuthenticateByName.json") != "auth" {
		t.Fatal("P1-6 embyUserIdentityRouteKind missed /emby/Users/./AuthenticateByName.json")
	}
	reqDTO := httptest.NewRequest(http.MethodPost, "https://edge.example.test/emby/json/reply/AuthenticateUserByName", strings.NewReader(`{"Username":"alice","Pw":"x"}`))
	reqDTO.Header.Set("Content-Type", "application/json")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqDTO) {
		t.Fatal("P1-6 AuthenticateUserByName DTO route bypassed login ban")
	}
	reqDupCT := httptest.NewRequest(http.MethodPost, "https://edge.example.test/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","x":"&Username=innocent&"}`))
	reqDupCT.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	reqDupCT.Header.Add("Content-Type", "application/json")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqDupCT) {
		t.Fatal("P1-6 duplicate Content-Type bypassed login ban")
	}
	reqOverride := httptest.NewRequest(http.MethodPut, "https://edge.example.test/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"x"}`))
	reqOverride.Header.Set("X-Http-Method-Override", "POST")
	if !db.matchWatchBanRequest(site.ID, "", []string{"origin.example.test"}, reqOverride) {
		t.Fatal("P1-6 PUT + X-Http-Method-Override bypassed login ban")
	}

	// P2-4: userIdentitySourceMount cleans dot segments before extracting mount.
	if got := userIdentitySourceMount("/emby/./Videos/1/stream"); got != "/emby" {
		t.Fatalf("P2-4 userIdentitySourceMount = %q, want /emby", got)
	}
}
