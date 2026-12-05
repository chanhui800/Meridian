package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchHistoryLegacyCollapseRespectsPendingStopAndActiveWindow(t *testing.T) {
	app := newTestApp(t)
	site := createWatchHistoryTestSite(t, app.db, true)
	now := time.Now().Truncate(time.Millisecond)
	staleHash := strings.Repeat("a", 64)
	pendingHash := strings.Repeat("b", 64)
	activeLegacyHash := strings.Repeat("d", 64)
	canonicalHash := strings.Repeat("c", 64)

	// Seed media item + an older stale unstopped row (10 minutes ago), a pending-stop row,
	// and a genuinely active legacy row (30s ago).
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{{
		SiteID:         site.ID,
		SessionHash:    staleHash,
		UpstreamItemID: "item-100",
		EventType:      "progress",
		ObservedAtMS:   now.Add(-10 * time.Minute).UnixMilli(),
		PositionTicks:  10_000_000,
		RunTimeTicks:   100_000_000,
		MediaType:      "movie",
		Title:          "Test Film",
		PlaySessionID:  "ps-reused",
	}}); err != nil {
		t.Fatalf("seed stale row: %v", err)
	}
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{{
		SiteID:         site.ID,
		SessionHash:    pendingHash,
		UpstreamItemID: "item-100",
		EventType:      "progress",
		ObservedAtMS:   now.Add(-20 * time.Second).UnixMilli(),
		PositionTicks:  20_000_000,
		RunTimeTicks:   100_000_000,
		MediaType:      "movie",
		Title:          "Test Film",
		PlaySessionID:  "ps-reused",
	}}); err != nil {
		t.Fatalf("seed pending-stop row: %v", err)
	}
	activeLegacyStart := now.Add(-30 * time.Second).UnixMilli()
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{{
		SiteID:         site.ID,
		SessionHash:    activeLegacyHash,
		UpstreamItemID: "item-100",
		EventType:      "progress",
		ObservedAtMS:   activeLegacyStart,
		PositionTicks:  22_000_000,
		RunTimeTicks:   100_000_000,
		MediaType:      "movie",
		Title:          "Test Film",
		PlaySessionID:  "ps-reused",
	}}); err != nil {
		t.Fatalf("seed active legacy row: %v", err)
	}
	pendingStopAt := now.Add(-5 * time.Second).UnixMilli()
	if _, err := app.db.db.Exec(
		`UPDATE watch_sessions SET client_stop_requested_at_ms=?, client_stop_outcome='pending' WHERE site_id=? AND session_hash=?`,
		pendingStopAt, site.ID, pendingHash,
	); err != nil {
		t.Fatalf("mark pending stop: %v", err)
	}

	// An out-of-order delayed event observed at now-10s (before pendingStopAt) under a new hash
	// must NOT delete the pending-stop row, must NOT delete or inherit started_at_ms from the 10-minute-old row,
	// and SHOULD collapse the active non-pending legacy row (carrying over its started_at_ms).
	delayedAt := now.Add(-10 * time.Second).UnixMilli()
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{{
		SiteID:         site.ID,
		SessionHash:    canonicalHash,
		UpstreamItemID: "item-100",
		EventType:      "progress",
		ObservedAtMS:   delayedAt,
		PositionTicks:  25_000_000,
		RunTimeTicks:   100_000_000,
		MediaType:      "movie",
		Title:          "Test Film",
		PlaySessionID:  "ps-reused",
	}}); err != nil {
		t.Fatalf("write canonical row: %v", err)
	}

	var staleCount, pendingCount, activeLegacyCount int
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM watch_sessions WHERE site_id=? AND session_hash=?`, site.ID, staleHash).Scan(&staleCount); err != nil {
		t.Fatal(err)
	}
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM watch_sessions WHERE site_id=? AND session_hash=?`, site.ID, pendingHash).Scan(&pendingCount); err != nil {
		t.Fatal(err)
	}
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM watch_sessions WHERE site_id=? AND session_hash=?`, site.ID, activeLegacyHash).Scan(&activeLegacyCount); err != nil {
		t.Fatal(err)
	}
	if staleCount != 1 {
		t.Fatalf("10-minute-old historical row was unexpectedly deleted")
	}
	if pendingCount != 1 {
		t.Fatalf("pending-stop row was unexpectedly deleted by older out-of-order event")
	}
	if activeLegacyCount != 0 {
		t.Fatalf("active non-pending legacy row should have been collapsed")
	}
	var canonicalStarted int64
	if err := app.db.db.QueryRow(`SELECT started_at_ms FROM watch_sessions WHERE site_id=? AND session_hash=?`, site.ID, canonicalHash).Scan(&canonicalStarted); err != nil {
		t.Fatal(err)
	}
	if canonicalStarted != activeLegacyStart {
		t.Fatalf("canonical started_at_ms = %d, want %d (carry over active legacy row only, not 10-minute-old row)", canonicalStarted, activeLegacyStart)
	}
}

func TestWatchHistoryLegacyAndBodyMergeUpdatesSessionHashAndSanitizesPlaySessionID(t *testing.T) {
	site := Site{ID: 42, WatchHistoryEnabled: true}
	now := time.Now().Truncate(time.Millisecond)
	rawPlayID := "ps-ctrl-\x00-123"
	sanitizedPlayID := requestLogSafeText(rawPlayID, watchHistoryMaxIdentityBytes)

	body := []byte(`{"ItemId":"ep-1","PlaySessionId":"ps-ctrl-\u0000-123","PositionTicks":1000,"Item":{"Id":"ep-1","Type":"Movie","Name":"Demo"}}`)
	req := httptest.NewRequest(http.MethodPost, "/Users/u1/PlayingItems/ep-1/Progress?PositionTicks=1000", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", "tok-1")
	capture := &watchHistoryBodyCapture{
		payload:       body,
		totalRead:     int64(len(body)),
		contentLength: int64(len(body)),
		complete:      true,
	}
	ev, ok := watchHistoryEventFromCapture(capture, nil, site, req, nil, http.StatusNoContent, now)
	if !ok {
		t.Fatal("expected valid merged watch history event")
	}
	wantHash := watchHistorySessionDigestWithSecret(watchHistoryDigestSecret(site), watchHistoryDigestSiteID(site), sanitizedPlayID, accountRetentionViewerKey(watchHistoryDigestSiteID(site), req, nil), "ep-1", now, "")
	if ev.PlaySessionID != sanitizedPlayID {
		t.Fatalf("PlaySessionID = %q, want %q", ev.PlaySessionID, sanitizedPlayID)
	}
	if ev.SessionHash != wantHash {
		t.Fatalf("merged SessionHash = %q, want %q", ev.SessionHash, wantHash)
	}
}

func TestWatchHistoryStopClockBackwardStepClampsResponseTimestamp(t *testing.T) {
	app := newTestApp(t)
	site := createWatchHistoryTestSite(t, app.db, true)
	futureObserved := time.Now().Add(5 * time.Second)
	body := []byte(`{"ItemId":"m-clock","PlaySessionId":"ps-clock","PositionTicks":5000}`)
	reqPlay := httptest.NewRequest(http.MethodPost, "/Sessions/Playing", bytes.NewReader(body))
	reqPlay.Header.Set("Content-Type", "application/json")
	reqPlay.Header.Set("X-Emby-Token", "tok-clock")
	playCap := &watchHistoryBodyCapture{payload: body, totalRead: int64(len(body)), contentLength: int64(len(body)), complete: true}
	finishWatchHistoryCapture(playCap, app.db, *site, reqPlay, nil, http.StatusNoContent, futureObserved)

	// Wait for the async watch-history writer to persist the playback row and record its stop proof.
	waitPlay := time.Now().Add(2 * time.Second)
	for {
		var count int
		if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM watch_sessions WHERE site_id=? AND play_session_id='ps-clock'`, site.ID).Scan(&count); err == nil && count == 1 {
			break
		}
		if time.Now().After(waitPlay) {
			t.Fatalf("timed out waiting for playback row")
		}
		time.Sleep(10 * time.Millisecond)
	}

	reqStop := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", bytes.NewReader(body))
	reqStop.Header.Set("Content-Type", "application/json")
	reqStop.Header.Set("X-Emby-Token", "tok-clock")
	stopCap := &watchHistoryBodyCapture{payload: body, totalRead: int64(len(body)), contentLength: int64(len(body)), complete: true}
	// Even though time.Now() is 5s behind futureObserved, finishWatchHistoryCapture must clamp StopResponseAtMS >= ClientStopRequestedAtMS.
	finishWatchHistoryCapture(stopCap, app.db, *site, reqStop, nil, http.StatusNoContent, futureObserved)

	deadline := time.Now().Add(2 * time.Second)
	for {
		var outcome string
		var stoppedAt int64
		err := app.db.db.QueryRow(`SELECT client_stop_outcome, stopped_at_ms FROM watch_sessions WHERE site_id=? AND play_session_id='ps-clock'`, site.ID).Scan(&outcome, &stoppedAt)
		if err == nil && outcome == "confirmed" && stoppedAt > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected confirmed stop despite backward wall clock, got outcome=%q stoppedAt=%d err=%v", outcome, stoppedAt, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPanelCertificateStatusRejectsMissingOrMismatchedPrivateKey(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "meridian.db")
	manager := newPanelCertificateManager(dbPath, nil)
	certA, keyA := selfSignedPanelPair(t)
	_, keyB := selfSignedPanelPair(t)

	certPath, keyPath := manager.panelAtomicPairPaths()
	if err := installCertificatePairAtomic(certPath, keyPath, certA, keyA); err != nil {
		t.Fatal(err)
	}
	settings := PanelSettings{PanelDomain: "panel.example.com", RouteDomain: "example.com", ListenPort: 9090, Configured: true}

	// Corrupt/mismatch the private key in the active directory.
	resolvedCert, resolvedKey := manager.panelPairPaths()
	if err := writePrivateFileAtomic(resolvedKey, keyB); err != nil {
		t.Fatal(err)
	}
	status := manager.status(settings, settings.PanelDomain, settings.RouteDomain, settings.ListenPort, true)
	if status.CertificateValid {
		t.Fatalf("status unexpectedly reported CertificateValid=true with mismatched private key (%s)", resolvedCert)
	}
	if err := os.Remove(resolvedKey); err != nil {
		t.Fatal(err)
	}
	status = manager.status(settings, settings.PanelDomain, settings.RouteDomain, settings.ListenPort, true)
	if status.CertificateValid {
		t.Fatalf("status unexpectedly reported CertificateValid=true with missing private key")
	}

	// readOptionalFile must treat a missing parent directory as non-existent rather than an error.
	data, exists, err := readOptionalFile(filepath.Join(dir, "nonexistent-parent", "fullchain.pem"))
	if err != nil || exists || len(data) != 0 {
		t.Fatalf("readOptionalFile missing parent = (%d bytes, exists=%v, err=%v), want (0, false, nil)", len(data), exists, err)
	}
}

func TestUserIdentityCacheIgnoresOlderObservedAtMS(t *testing.T) {
	app := newTestApp(t)
	newerMS := int64(2_000_000)
	olderMS := int64(1_000_000)
	app.db.rememberUserIdentity(1, "", "u-1", "NewName", "tok-1", "", newerMS, false)
	app.db.rememberUserIdentity(1, "", "u-1", "StaleName", "tok-1", "", olderMS, false)
	app.db.userIdentities.mu.RLock()
	gotUser := app.db.userIdentities.byUserID[userIdentityLookupKey{siteID: 1, sourceKey: "", id: normalizeEmbyUserID("u-1")}].userName
	gotToken := app.db.userIdentities.byToken[userIdentityLookupKey{siteID: 1, sourceKey: "", id: embyIdentityTokenHash(1, "", "tok-1")}].userName
	app.db.userIdentities.mu.RUnlock()
	if gotUser != "NewName" {
		t.Fatalf("byUserID cached userName = %q, want NewName", gotUser)
	}
	if gotToken != "NewName" {
		t.Fatalf("byToken cached userName = %q, want NewName", gotToken)
	}
}

func TestDashboardRealtimeSampleResetsOnSameMillisecondBillingModeChange(t *testing.T) {
	app := newTestApp(t)
	nowMS := time.Now().UnixMilli()
	app.pm.dashboardRealtimeMu.Lock()
	app.pm.dashboardRealtimeBillingMode = "both"
	app.pm.dashboardRealtimeLastMS = nowMS + 60_000
	app.pm.dashboardRealtimeEpoch = "old-epoch"
	app.pm.dashboardRealtimeMu.Unlock()

	settings := app.db.currentSystemSettings()
	settings.TrafficBillingMode = "outbound"
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	app.pm.captureDashboardRealtimeSample()

	app.pm.dashboardRealtimeMu.Lock()
	gotMode := app.pm.dashboardRealtimeBillingMode
	gotEpoch := app.pm.dashboardRealtimeEpoch
	app.pm.dashboardRealtimeMu.Unlock()
	if gotMode != "outbound" {
		t.Fatalf("dashboardRealtimeBillingMode = %q, want outbound", gotMode)
	}
	if gotEpoch == "old-epoch" {
		t.Fatalf("dashboardRealtimeEpoch did not rotate on billing mode change")
	}
}

func TestTMDBSelectConfidentCandidateRetainsProductionYearNarrowing(t *testing.T) {
	media := tmdbLookupMedia{MediaType: "movie", Title: "Overlap", ProductionYear: 2024}
	candidates := []tmdbSearchItem{
		{ID: 1, Title: "Overlap", ReleaseDate: "", VoteCount: 9000, Popularity: 100},
		{ID: 2, Title: "Overlap", ReleaseDate: "2024-03-01", VoteCount: 500, Popularity: 40},
		{ID: 3, Title: "Overlap", ReleaseDate: "2024-09-01", VoteCount: 5, Popularity: 2},
	}
	chosen, ok := selectConfidentTMDBCandidate(candidates, "movie", media)
	if !ok {
		t.Fatal("expected confident candidate from ProductionYear-narrowed set")
	}
	if chosen.ID != 2 {
		t.Fatalf("chosen.ID = %d, want 2 (undated candidate 1 must be excluded by ProductionYear narrowing)", chosen.ID)
	}
}

func TestHandleSSETerminatesAfterSessionRevocation(t *testing.T) {
	app := newTestApp(t)
	userID, err := app.db.CreateInitialUser("admin", "very-strong-password-123")
	if err != nil {
		t.Fatal(err)
	}
	token, err := generateTokenWithVersion(userID, "admin", 1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		app.handleSSE(rec, req)
	}()

	time.Sleep(150 * time.Millisecond)
	if err := app.db.RevokeUserSessions(userID); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
		if ctx.Err() != nil {
			t.Fatalf("handleSSE only exited on timeout, not session revocation")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("handleSSE did not terminate after session revocation")
	}
}
