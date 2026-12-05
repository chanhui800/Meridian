package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSecondPassFixesRequestLogNodePolicyAndTimeRangeValidation(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:         "Generic Policy Site",
		UpstreamMode: upstreamModePathTarget,
		IngressMode:  ingressModeHost,
		PublicHost:   "generic-policy.example.test",
		UAMode:       passthroughUAMode,
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	sourceKey := watchHistorySourceDigest("https://origin-policy.example", "/emby")
	app.db.recordPathTargetSourceName(site.ID, sourceKey, "https://origin-policy.example/emby", "https://origin-policy.example", "Secret Upstream Name")
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// 1. LogWriteNode=false must not backfill or persist source_name, nor expose it via join/cache.
	settings := app.db.currentSystemSettings()
	settings.LogWriteNode = false
	settings.LogWriteUser = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	app.db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		SourceKey:        sourceKey,
		SourceName:       "Secret Upstream Name",
		FinalNode:        "controller",
		UserID:           "user-1",
		UserName:         "alice",
		ResourceCategory: requestLogCategoryAPI,
		StatusCode:       http.StatusOK,
		BackendAddress:   "https://origin-policy.example:443",
		Method:           http.MethodGet,
		Path:             "/emby/Items",
	})
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	var storedSourceName string
	if err := app.db.db.QueryRow("SELECT source_name FROM request_logs LIMIT 1").Scan(&storedSourceName); err != nil {
		t.Fatal(err)
	}
	if storedSourceName != "" {
		t.Fatalf("stored source_name = %q when LogWriteNode=false, want empty", storedSourceName)
	}
	logs, err := app.db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs=%#v err=%v", logs, err)
	}
	if logs[0].SourceName != "" {
		t.Fatalf("listed source_name = %q when LogWriteNode=false, want empty", logs[0].SourceName)
	}

	// 2. LogDisplayNode=false must mask source_name and exclude it from search.
	settings.LogWriteNode = true
	settings.LogDisplayNode = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	app.db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		SourceKey:        "",
		FinalNode:        "controller",
		ResourceCategory: requestLogCategoryAPI,
		StatusCode:       http.StatusOK,
		BackendAddress:   "https://origin-policy.example:443",
		Method:           http.MethodGet,
		Path:             "/emby/System/Ping",
	})
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	matched, err := app.db.ListRequestLogs(RequestLogFilter{Query: "Secret Upstream Name", Limit: 10})
	if err != nil || len(matched) != 1 || matched[0].SourceName != "Secret Upstream Name" {
		t.Fatalf("expected BackendAddress backfill to persist source_name for search, got=%#v err=%v", matched, err)
	}
	settings.LogDisplayNode = false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	hidden, err := app.db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(hidden) < 2 {
		t.Fatalf("hidden=%#v err=%v", hidden, err)
	}
	for _, entry := range hidden {
		if entry.FinalNode != "hidden" || entry.SourceName != "" {
			t.Fatalf("LogDisplayNode=false leaked node/source: %#v", entry)
		}
	}
	hiddenSearch, err := app.db.ListRequestLogs(RequestLogFilter{Query: "Secret Upstream Name", Limit: 10})
	if err != nil || len(hiddenSearch) != 0 {
		t.Fatalf("LogDisplayNode=false allowed searching source_name: %#v err=%v", hiddenSearch, err)
	}

	// 3. Invalid from_ms > to_ms must return HTTP 400 rather than 500.
	req := httptest.NewRequest(http.MethodGet, "/api/request-logs?from_ms=2000&to_ms=1000", nil)
	rec := httptest.NewRecorder()
	app.handleRequestLogs(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("from_ms > to_ms status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. Clearing request logs must prune orphaned source names and clear in-memory cache.
	if err := app.db.ClearRequestLogs(); err != nil {
		t.Fatal(err)
	}
	if resolved := app.db.resolvePathTargetSourceName(site.ID, sourceKey, "https://origin-policy.example"); resolved != "" {
		t.Fatalf("expected cleared source name cache to be empty, got %q", resolved)
	}
}

func TestSecondPassFixesDynamicRegisterCapabilityRejectsExpiredReuse(t *testing.T) {
	rt := newDynamicRuntime()
	limits := DynamicProfileLimits{
		MaxActiveCapabilities: 16,
		IdleExpirySeconds:     60,
	}
	state := newDynamicSiteState(rt, limits)

	now := time.Now()
	rt.mu.Lock()
	rt.lastCapabilityPrune = now // throttle global prune window so expired entry remains in maps
	rt.mu.Unlock()

	cacheKey := "k1"
	expiredToken, ok := state.registerCapability("tok-old", cacheKey, now.Add(5*time.Second), now, nil)
	if !ok || expiredToken != "tok-old" {
		t.Fatalf("initial registerCapability failed: token=%q ok=%v", expiredToken, ok)
	}
	if !state.settleCapabilities([]string{expiredToken}, true, now) {
		t.Fatal("initial settleCapabilities failed")
	}

	later := now.Add(10 * time.Second) // past tok-old expiry, within 30s prune throttle
	freshToken, ok := state.registerCapability("tok-new", cacheKey, later.Add(60*time.Second), later, nil)
	if !ok || freshToken != "tok-new" {
		t.Fatalf("registerCapability reused expired token: got=%q ok=%v, want tok-new", freshToken, ok)
	}
	if !state.settleCapabilities([]string{freshToken}, true, later) {
		t.Fatal("settleCapabilities failed for freshly registered token")
	}
}

func TestSecondPassFixesTMDBLanguageNormalizationAndImageCacheGen(t *testing.T) {
	withStableTMDBTestSecret(t)
	app := newTestApp(t)
	ciphertext, err := encryptTMDBReadToken(strings.Repeat("tmdb-token-", 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.db.saveTMDBSettings(TMDBSettings{Enabled: true, Language: "zh-CN", HistoryRetentionDays: 30}, ciphertext, true); err != nil {
		t.Fatal(err)
	}
	site := createWatchHistoryTestSite(t, app.db, false)
	ev := watchHistoryTestEvent(site.ID, "tmdb-lang-sess", time.Now().UnixMilli(), 100)
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE tmdb_jobs SET state='done'`); err != nil {
		t.Fatal(err)
	}

	// Submitting whitespace-padded " zh-CN " normalizes to "zh-CN" and must NOT reset done jobs.
	req := httptest.NewRequest(http.MethodPost, "/api/tmdb-settings", strings.NewReader(`{"enabled":true,"language":" zh-CN ","history_retention_days":60}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.handleTMDBSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleTMDBSettings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var state string
	if err := app.db.db.QueryRow(`SELECT state FROM tmdb_jobs LIMIT 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "done" {
		t.Fatalf("tmdb_jobs state = %q after same-language case difference, want done", state)
	}

	// Stale generation put must not repopulate image cache after clearImageCache.
	svc := newTMDBService(app.db, newTMDBClient(nil))
	genBeforeClear := svc.currentImageCacheGen()
	svc.clearImageCache()
	svc.putCachedImageForGen("https://image.tmdb.org/t/p/w342/a.jpg", []byte("stale"), "image/jpeg", time.Now(), genBeforeClear)
	if _, _, ok := svc.getCachedImage("https://image.tmdb.org/t/p/w342/a.jpg", time.Now()); ok {
		t.Fatal("stale generation write repopulated cleared TMDB image cache")
	}
}

func TestSecondPassFixesACMELockOwnerUniqueAndCertWorkerClose(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		owner := newACMELockOwner()
		if _, dup := seen[owner]; dup {
			t.Fatalf("duplicate ACME lock owner: %q", owner)
		}
		seen[owner] = struct{}{}
	}

	app := newTestApp(t)
	worker := newCertificateWorker(context.Background(), app.db, &panelCertificateManager{})
	if worker == nil {
		t.Fatal("expected non-nil certificate worker")
	}
	worker.cancel()
	worker.process(certificateJob{nodeID: 999999, attempt: 0})
	worker.mu.Lock()
	remaining := len(worker.retry)
	worker.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("certificateWorker scheduled %d retry timers after cancellation", remaining)
	}
	worker.close()
}

func TestSecondPassFixesUserIdentityAlternateSourceKeyMounts(t *testing.T) {
	reqJellyfin := watchHistorySourceAddressTestRequest(t, "https://jf.example", "/jellyfin/Users/u1/Items")
	alt := userIdentityAlternateSourceKeyFromRequest(reqJellyfin)
	wantRoot := watchHistorySourceDigest("https://jf.example:443", "")
	if alt != wantRoot {
		t.Fatalf("jellyfin alternate key=%q, want %q", alt, wantRoot)
	}

	reqTenant := watchHistorySourceAddressTestRequest(t, "https://tenant.example", "/sub/emby/Users/u1/Items")
	altTenant := userIdentityAlternateSourceKeyFromRequest(reqTenant)
	wantSub := watchHistorySourceDigest("https://tenant.example:443", "/sub")
	if altTenant != wantSub {
		t.Fatalf("tenant/emby alternate key=%q, want %q", altTenant, wantSub)
	}
}
