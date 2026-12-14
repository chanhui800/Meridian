package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestWatchBanCreateListDeleteAndAutoHarvest(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	nowMS := now.UnixMilli()

	site, err := app.db.CreateSite("Cinema Alpha", 19201, "https://emby-a.example.com:8920", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	siteID := site.ID

	rawToken := "secret-emby-token-abcdef1234567890"
	tokenCipher, err := encryptWatchHistoryToken(rawToken)
	if err != nil {
		t.Fatalf("encryptWatchHistoryToken: %v", err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO media_items(id,site_id,upstream_item_id,media_type,title,created_at_ms,updated_at_ms) VALUES(101,?,'item-1','Movie','Test Film',?,?)`, siteID, nowMS, nowMS); err != nil {
		t.Fatalf("insert media_items: %v", err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO watch_sessions(id,site_id,media_item_id,session_hash,started_at_ms,last_seen_at_ms,stopped_at_ms,position_ticks,runtime_ticks,play_method,completed,user_name,user_id,device_id,device_name,client_name,play_session_id,token_ciphertext)
		VALUES(201,?,101,'hash-201',?,?,0,12000000000,36000000000,'DirectPlay',0,'alice','uid-alice-001','dev-appletv-01','Living Room TV','Infuse','ps-201',?)`,
		siteID, nowMS-60_000, nowMS-5_000, tokenCipher); err != nil {
		t.Fatalf("insert watch_sessions: %v", err)
	}

	activeBefore, err := app.db.ListActiveWatchHistory(WatchHistoryFilter{})
	if err != nil {
		t.Fatalf("ListActiveWatchHistory before ban: %v", err)
	}
	if len(activeBefore) != 1 || activeBefore[0].BackendHost != "emby-a.example.com" || activeBefore[0].IsBanned {
		t.Fatalf("unexpected active before ban: %+v", activeBefore)
	}

	// Create ban directly from the active session.
	ban, err := app.db.CreateWatchBan(WatchBanCreateRequest{
		SessionID: 201,
		Reason:    "共享账号异常播放",
	})
	if err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}
	if ban.UserName != "alice" || ban.BackendHost != "emby-a.example.com" {
		t.Fatalf("unexpected ban target: %+v", ban)
	}
	if ban.LinkedDeviceCount != 1 || ban.LinkedTokenCount != 1 || ban.LinkedUserIDCount != 1 {
		t.Fatalf("expected harvested device/token/user_id counts = 1/1/1, got %+v", ban)
	}

	// Ban JSON must never leak the raw token.
	encoded, _ := json.Marshal(ban)
	if strings.Contains(string(encoded), rawToken) {
		t.Fatalf("watch ban JSON leaked raw token")
	}

	// Active session should immediately be stopped and vanish from 正在观看.
	activeAfter, err := app.db.ListActiveWatchHistory(WatchHistoryFilter{})
	if err != nil {
		t.Fatalf("ListActiveWatchHistory after ban: %v", err)
	}
	if len(activeAfter) != 0 {
		t.Fatalf("expected active session to be stopped after ban, got %d", len(activeAfter))
	}

	// History entry should reflect is_banned=true and backend_host.
	history, err := app.db.ListWatchHistory(WatchHistoryFilter{UserName: "ALICE"})
	if err != nil {
		t.Fatalf("ListWatchHistory: %v", err)
	}
	if len(history) != 1 || !history[0].IsBanned || history[0].BackendHost != "emby-a.example.com" {
		t.Fatalf("unexpected history entry after ban: %+v", history)
	}

	// Delete ban restores clean state.
	if err := app.db.DeleteWatchBan(ban.ID); err != nil {
		t.Fatalf("DeleteWatchBan: %v", err)
	}
	bans, err := app.db.ListWatchBans()
	if err != nil {
		t.Fatalf("ListWatchBans: %v", err)
	}
	if len(bans) != 0 {
		t.Fatalf("expected 0 bans after delete, got %d", len(bans))
	}
	if app.db.isUserHostBanned("alice", "emby-a.example.com") {
		t.Fatalf("expected alice@emby-a.example.com to be unbanned")
	}
}

func TestWatchBanRequestMatchingAndHostIsolation(t *testing.T) {
	app := newTestApp(t)
	nowMS := time.Now().UnixMilli()

	site, err := app.db.CreateSite("Cinema Beta", 19202, "https://origin-one.example.com:8920", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	siteID := site.ID
	rawToken := "tok-banned-998877665544332211"
	tokenCipher, err := encryptWatchHistoryToken(rawToken)
	if err != nil {
		t.Fatalf("encryptWatchHistoryToken: %v", err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO media_items(id,site_id,upstream_item_id,media_type,title,created_at_ms,updated_at_ms) VALUES(102,?,'item-2','Movie','Stream Film',?,?)`, siteID, nowMS, nowMS); err != nil {
		t.Fatalf("insert media_items: %v", err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO watch_sessions(id,site_id,media_item_id,session_hash,started_at_ms,last_seen_at_ms,stopped_at_ms,user_name,user_id,device_id,token_ciphertext)
		VALUES(202,?,102,'hash-202',?,?,0,'bob','uid-bob-123','dev-ipad-99',?)`,
		siteID, nowMS-30_000, nowMS-1_000, tokenCipher); err != nil {
		t.Fatalf("insert watch_sessions: %v", err)
	}

	if _, err := app.db.CreateWatchBan(WatchBanCreateRequest{SessionID: 202}); err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	// 1. Blocked by linked DeviceId alone (no Username, no Token).
	reqDeviceOnly := httptest.NewRequest(http.MethodGet, "https://proxy.example.com/emby/videos/102/stream.mkv?DeviceId=dev-ipad-99", nil)
	if !app.db.matchWatchBanRequest(siteID, "", []string{"origin-one.example.com"}, reqDeviceOnly) {
		t.Fatalf("expected request with banned linked DeviceId to be blocked")
	}

	// 2. Blocked by linked Token alone (different device, no Username).
	reqTokenOnly := httptest.NewRequest(http.MethodGet, "https://proxy.example.com/emby/videos/102/stream.mkv?api_key="+rawToken+"&DeviceId=dev-new-01", nil)
	if !app.db.matchWatchBanRequest(siteID, "", []string{"origin-one.example.com"}, reqTokenOnly) {
		t.Fatalf("expected request with banned linked token to be blocked")
	}

	// 3. Blocked by AuthenticateByName JSON body for banned username on same backend host.
	loginBody := `{"Username":"Bob","Pw":"irrelevant"}`
	reqLogin := httptest.NewRequest(http.MethodPost, "https://proxy.example.com/emby/Users/AuthenticateByName", strings.NewReader(loginBody))
	if !app.db.matchWatchBanRequest(siteID, "", []string{"origin-one.example.com"}, reqLogin) {
		t.Fatalf("expected AuthenticateByName for banned username to be blocked")
	}
	// Body must remain readable after peek.
	var peekCheck map[string]string
	if err := json.NewDecoder(reqLogin.Body).Decode(&peekCheck); err != nil || peekCheck["Username"] != "Bob" {
		t.Fatalf("expected login body to remain intact after peek, got err=%v body=%+v", err, peekCheck)
	}

	// 4. Same user / device / token on a DIFFERENT backend host is NOT blocked.
	reqOtherHost := httptest.NewRequest(http.MethodGet, "https://proxy.example.com/emby/videos/102/stream.mkv?DeviceId=dev-ipad-99&api_key="+rawToken, nil)
	if app.db.matchWatchBanRequest(siteID, "", []string{"origin-two.example.com"}, reqOtherHost) {
		t.Fatalf("expected ban scoped to origin-one.example.com not to affect origin-two.example.com")
	}

	// 5. Different user on the SAME backend host is NOT blocked.
	reqOtherUser := httptest.NewRequest(http.MethodGet, "https://proxy.example.com/emby/Items?DeviceId=dev-charlie&api_key=other-token-xyz", nil)
	if app.db.matchWatchBanRequest(siteID, "", []string{"origin-one.example.com"}, reqOtherUser) {
		t.Fatalf("expected unrelated user on same backend host to be allowed")
	}
}

func TestWatchBanAgentPolicySyncAndHashIndependence(t *testing.T) {
	app := newTestApp(t)
	baseCfg := AgentRuntimeConfig{
		SchemaVersion: agentConfigSchemaVersion,
		NodeGUID:      "node-guid-1",
		EntryMode:     "direct",
		HTTPSPort:     443,
		ListenFamily:  "v4",
		WatchBanPolicy: app.db.currentAgentWatchBanPolicy(),
	}
	hashBefore, err := hashAgentConfigPayload(baseCfg, false)
	if err != nil {
		t.Fatalf("hashAgentConfigPayload before: %v", err)
	}

	if _, err := app.db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "eve",
		BackendHost: "https://edge-emby.example.com:8920/emby",
		DeviceID:    "dev-eve-01",
		Reason:      "异常并发",
	}); err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	policy := app.db.currentAgentWatchBanPolicy()
	if policy == nil || len(policy.Rules) != 1 || policy.Rules[0].BackendHost != "edge-emby.example.com" {
		t.Fatalf("unexpected agent watch ban policy: %+v", policy)
	}
	baseCfg.WatchBanPolicy = policy
	hashAfter, err := hashAgentConfigPayload(baseCfg, false)
	if err != nil {
		t.Fatalf("hashAgentConfigPayload after: %v", err)
	}
	if hashBefore != hashAfter {
		t.Fatalf("watch ban policy change must not change route ConfigHash (%s != %s)", hashBefore, hashAfter)
	}

	// Apply policy to an ephemeral Edge Agent DB and verify enforcement.
	edgeDB, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB memory: %v", err)
	}
	defer edgeDB.Close()
	edgeDB.edgeEphemeral = true
	applyAgentWatchBanPolicy(edgeDB, policy)

	req := httptest.NewRequest(http.MethodGet, "https://edge.example.com/emby/videos/9/stream.mkv?DeviceId=dev-eve-01", nil)
	if !edgeDB.matchWatchBanRequest(1, "", []string{"edge-emby.example.com"}, req) {
		t.Fatalf("expected Edge Agent DB to block banned device after policy sync")
	}
	if !app.db.watchBanPolicyNeedsRefresh(NodeReport{WatchBanRevision: 1, WatchBanHash: "stale"}) {
		t.Fatalf("expected stale Agent report to trigger watch ban refresh")
	}
	if app.db.watchBanPolicyNeedsRefresh(NodeReport{WatchBanRevision: policy.Revision, WatchBanHash: policy.Hash}) {
		t.Fatalf("expected up-to-date Agent report not to trigger watch ban refresh")
	}
}

func TestWatchHistoryStatsPeriodsAndAccountSearch(t *testing.T) {
	app := newTestApp(t)
	loc := timezoneLocation(app.db.currentSystemSettings().ScheduleTimezone)
	now := time.Date(2026, 12, 6, 15, 30, 0, 0, loc) // Sunday
	todayMS := now.Add(-1 * time.Hour).UnixMilli()
	thisWeekMS := now.Add(-48 * time.Hour).UnixMilli()  // Friday same week
	thisMonthMS := now.Add(-120 * time.Hour).UnixMilli() // Dec 1 same month
	oldMonthMS := now.Add(-40 * 24 * time.Hour).UnixMilli()

	site, err := app.db.CreateSite("Stats Site", 19203, "https://stats-emby.example.com:8920", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	siteID := site.ID
	for i := 1; i <= 4; i++ {
		if _, err := app.db.db.Exec(`INSERT INTO media_items(id,site_id,upstream_item_id,media_type,title,created_at_ms,updated_at_ms) VALUES(?,?,'m-'||?,'Movie','Movie '||?, ?, ?)`,
			300+i, siteID, i, i, oldMonthMS, todayMS); err != nil {
			t.Fatalf("insert media_item %d: %v", i, err)
		}
	}
	// alice: 1 play today (600s), 1 play this week (1200s), 1 play 40d ago (1800s)
	// bob: 1 play this month (900s)
	sessions := []struct {
		id     int64
		media  int64
		seenMS int64
		pos    int64
		user   string
		dev    string
	}{
		{401, 301, todayMS, 600 * 10000000, "alice", "dev-a1"},
		{402, 302, thisWeekMS, 1200 * 10000000, "alice", "dev-a2"},
		{403, 303, oldMonthMS, 1800 * 10000000, "alice", "dev-a1"},
		{404, 304, thisMonthMS, 900 * 10000000, "bob", "dev-b1"},
	}
	for _, s := range sessions {
		watchedMS := s.pos / 10_000
		if _, err := app.db.db.Exec(`INSERT INTO watch_sessions(id,site_id,media_item_id,session_hash,started_at_ms,last_seen_at_ms,stopped_at_ms,position_ticks,runtime_ticks,watched_ms,completed,user_name,device_id)
			VALUES(?,?,?,'sh-'||?,?,?,?,?,36000000000,?,1,?,?)`,
			s.id, siteID, s.media, s.id, s.seenMS-watchedMS, s.seenMS, s.seenMS, s.pos, watchedMS, s.user, s.dev); err != nil {
			t.Fatalf("insert session %d: %v", s.id, err)
		}
	}

	dayStats, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "day"}, now)
	if err != nil {
		t.Fatalf("day stats: %v", err)
	}
	if dayStats.Summary.TotalUsers != 1 || dayStats.Summary.TotalPlays != 1 || dayStats.Summary.TotalWatchedSeconds != 600 {
		t.Fatalf("unexpected day stats: %+v", dayStats.Summary)
	}

	weekStats, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "week"}, now)
	if err != nil {
		t.Fatalf("week stats: %v", err)
	}
	// Sunday Dec 6 -> Monday was Nov 30; Dec 1 (thisMonthMS) is also in this week!
	if weekStats.Summary.TotalUsers != 2 || weekStats.Summary.TotalPlays != 3 {
		t.Fatalf("unexpected week stats: %+v", weekStats.Summary)
	}

	allStats, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "all"}, now)
	if err != nil {
		t.Fatalf("all stats: %v", err)
	}
	if allStats.Summary.TotalUsers != 2 || allStats.Summary.TotalPlays != 4 || allStats.Users[0].UserName != "alice" || allStats.Users[0].DeviceCount != 2 {
		t.Fatalf("unexpected all stats: %+v", allStats)
	}

	// Account search filters stats cleanly.
	bobStats, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "all", Query: "bob"}, now)
	if err != nil {
		t.Fatalf("bob search stats: %v", err)
	}
	if len(bobStats.Users) != 1 || bobStats.Users[0].UserName != "bob" {
		t.Fatalf("expected only bob in search results, got %+v", bobStats.Users)
	}

	// HTTP endpoints work end-to-end.
	reqStats := httptest.NewRequest(http.MethodGet, "/api/watch-history/stats?period=all&q=alice", nil)
	recStats := httptest.NewRecorder()
	app.handleWatchHistoryItem(recStats, reqStats)
	if recStats.Code != http.StatusOK {
		t.Fatalf("stats HTTP status = %d body=%s", recStats.Code, recStats.Body.String())
	}

	body, _ := json.Marshal(WatchBanCreateRequest{UserName: "bob", BackendHost: "stats-emby.example.com", Reason: "test"})
	reqBan := httptest.NewRequest(http.MethodPost, "/api/watch-history/bans", bytes.NewReader(body))
	recBan := httptest.NewRecorder()
	app.handleWatchHistoryItem(recBan, reqBan)
	if recBan.Code != http.StatusOK {
		t.Fatalf("ban create HTTP status = %d body=%s", recBan.Code, recBan.Body.String())
	}
	var created struct {
		Ban WatchBanEntry `json:"ban"`
	}
	if err := json.Unmarshal(recBan.Body.Bytes(), &created); err != nil || created.Ban.ID <= 0 {
		t.Fatalf("decode created ban failed: %v body=%s", err, recBan.Body.String())
	}

	reqList := httptest.NewRequest(http.MethodGet, "/api/watch-history/bans", nil)
	recList := httptest.NewRecorder()
	app.handleWatchHistoryItem(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("ban list HTTP status = %d body=%s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		Items      []WatchBanEntry    `json:"items"`
		Candidates WatchBanCandidates `json:"candidates"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode ban list failed: %v", err)
	}
	if len(listResp.Candidates.Users) < 2 || len(listResp.Candidates.BackendHosts) < 1 || listResp.Candidates.BackendHosts[0].Host != "stats-emby.example.com" {
		t.Fatalf("expected ban candidates from sessions & sites, got %+v", listResp.Candidates)
	}

	reqDel := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/watch-history/bans/%d", created.Ban.ID), nil)
	recDel := httptest.NewRecorder()
	app.handleWatchHistoryItem(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("ban delete HTTP status = %d body=%s", recDel.Code, recDel.Body.String())
	}

	// After clearing watch history and request logs, stale user identities must not reappear in ban candidates.
	if err := app.db.ClearWatchHistory(0); err != nil {
		t.Fatalf("clear watch history: %v", err)
	}
	if err := app.db.ClearRequestLogs(); err != nil {
		t.Fatalf("clear request logs: %v", err)
	}
	afterClear, err := app.db.ListWatchBanCandidates()
	if err != nil {
		t.Fatalf("list candidates after clear: %v", err)
	}
	if len(afterClear.Users) != 0 {
		t.Fatalf("expected 0 user candidates after clearing history/logs/bans, got %+v", afterClear.Users)
	}
}

func TestSystemUpdateForceRefreshBypassesCache(t *testing.T) {
	app := newTestApp(t)
	prevVersion := appVersion
	appVersion = "v1.11.22-pre16"
	t.Cleanup(func() {
		appVersion = prevVersion
		systemUpdateLatestCache.Lock()
		systemUpdateLatestCache.version = ""
		systemUpdateLatestCache.notes = ""
		systemUpdateLatestCache.fetchedAt = time.Time{}
		systemUpdateLatestCache.Unlock()
	})

	// Seed a fresh 5-minute cache entry pointing to v1.11.21.
	systemUpdateLatestCache.Lock()
	systemUpdateLatestCache.version = "v1.11.21"
	systemUpdateLatestCache.notes = "old notes"
	systemUpdateLatestCache.fetchedAt = time.Now()
	systemUpdateLatestCache.Unlock()

	// Normal request hits cache and sees v1.11.21 (update_available=false).
	recCached := httptest.NewRecorder()
	app.handleSystemUpdateStatus(recCached, httptest.NewRequest(http.MethodGet, "/api/system/update", nil))
	if recCached.Code != http.StatusOK {
		t.Fatalf("cached update status = %d", recCached.Code)
	}
	if recCached.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", recCached.Header().Get("Cache-Control"))
	}
	var cachedStatus systemUpdateStatus
	if err := json.Unmarshal(recCached.Body.Bytes(), &cachedStatus); err != nil {
		t.Fatalf("decode cached status: %v", err)
	}
	if cachedStatus.LatestVersion != "v1.11.21" || cachedStatus.UpdateAvailable {
		t.Fatalf("expected cached v1.11.21 with update_available=false, got %+v", cachedStatus)
	}

	// Intercept http.DefaultTransport so ?refresh=1 serves v1.11.22 without external network.
	origTransport := http.DefaultTransport
	var sawNoCache bool
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Cache-Control") == "no-cache" {
			sawNoCache = true
		}
		if req.URL.Host == "api.github.com" {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.WriteString(`{"tag_name":"v1.11.22","body":"# v1.11.22\nfresh","draft":false,"prerelease":false}`)
			return rec.Result(), nil
		}
		return origTransport.RoundTrip(req)
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	// Force refresh bypasses the 5-minute cache and immediately detects v1.11.22.
	recFresh := httptest.NewRecorder()
	app.handleSystemUpdateStatus(recFresh, httptest.NewRequest(http.MethodGet, "/api/system/update?refresh=1", nil))
	if recFresh.Code != http.StatusOK {
		t.Fatalf("refresh update status = %d body=%s", recFresh.Code, recFresh.Body.String())
	}
	var freshStatus systemUpdateStatus
	if err := json.Unmarshal(recFresh.Body.Bytes(), &freshStatus); err != nil {
		t.Fatalf("decode fresh status: %v", err)
	}
	if !sawNoCache {
		t.Fatalf("expected Cache-Control: no-cache on forced upstream request")
	}
	if freshStatus.LatestVersion != "v1.11.22" || !freshStatus.UpdateAvailable || freshStatus.ReleaseNotes != "# v1.11.22\nfresh" {
		t.Fatalf("expected fresh v1.11.22 with update_available=true, got %+v", freshStatus)
	}

	// Verify URL host normalization helper edge cases.
	u, _ := url.Parse("https://Origin.Example.com:8920/emby")
	if got := watchBanHostFromURL(u); got != "origin.example.com" {
		t.Fatalf("watchBanHostFromURL = %q, want origin.example.com", got)
	}
}

func TestWatchHistoryIncrementalWatchedDurationIgnoresSeekResumeAndPause(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("Duration Site", freePort(t), "https://dur.example.com", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	base := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	sessHash := strings.Repeat("a", 64)

	// Simulate resuming at 01:30:00 (5400s), playing 30s (3 x 10s syncs),
	// seeking forward to 01:55:00 (6900s) during the 4th 10s interval,
	// pausing (IsPaused=true) for 20s, idling 10m (>120s gap), then playing 10s more.
	// True active playback duration = 10 + 10 + 10 + 10 (seek step) + 0 (paused) + 0 (10m gap) + 10 = 50s!
	steps := []struct {
		offset time.Duration
		posSec int64
		paused bool
		etype  string
	}{
		{0, 5400, false, "start"},
		{10 * time.Second, 5410, false, "progress"},
		{20 * time.Second, 5420, false, "progress"},
		{30 * time.Second, 5430, false, "progress"},
		{40 * time.Second, 6900, false, "progress"},             // big seek forward; only 10s wall time elapsed
		{60 * time.Second, 6900, true, "progress"},              // paused: must add 0
		{11 * time.Minute, 6900, false, "progress"},             // resumed after 10m gap (>120s): must add 0
		{11*time.Minute + 10*time.Second, 6910, false, "stopped"}, // 10s active step before stop
	}
	for _, st := range steps {
		app.db.EnqueueWatchHistory(watchHistoryEvent{
			SiteID:         site.ID,
			SessionHash:    sessHash,
			UpstreamItemID: "movie-dur-1",
			EventType:      st.etype,
			ObservedAtMS:   base.Add(st.offset).UnixMilli(),
			PositionTicks:  st.posSec * 10_000_000,
			RunTimeTicks:   7200 * 10_000_000,
			IsPaused:       st.paused,
			MediaType:      "movie",
			Title:          "Duration Test Movie",
			UserName:       "alice",
			DeviceID:       "dev-dur-1",
		})
		if err := app.db.flushDynamicObservations(); err != nil {
			t.Fatalf("flush step %v: %v", st.offset, err)
		}
	}

	stats, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "all"}, base.Add(12*time.Minute))
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if len(stats.Users) != 1 {
		t.Fatalf("expected 1 user, got %+v", stats.Users)
	}
	if stats.Users[0].WatchedSeconds != 50 {
		t.Fatalf("expected exact incremental watched_seconds=50 (ignoring 90m resume, seek jump, pause & 10m idle), got %d", stats.Users[0].WatchedSeconds)
	}
	if stats.Summary.TotalWatchedSeconds != 50 {
		t.Fatalf("summary total_watched_seconds = %d, want 50", stats.Summary.TotalWatchedSeconds)
	}

	// Also verify batch coalescing (multiple steps flushed together in a single batch).
	batchHash := strings.Repeat("b", 64)
	for i := 0; i < 4; i++ {
		app.db.EnqueueWatchHistory(watchHistoryEvent{
			SiteID:         site.ID,
			SessionHash:    batchHash,
			UpstreamItemID: "movie-dur-2",
			EventType:      "progress",
			ObservedAtMS:   base.Add(time.Duration(i*15) * time.Second).UnixMilli(),
			PositionTicks:  int64(3600+i*15) * 10_000_000,
			RunTimeTicks:   7200 * 10_000_000,
			IsPaused:       false,
			MediaType:      "movie",
			Title:          "Coalesced Movie",
			UserName:       "bob",
			DeviceID:       "dev-dur-2",
		})
	}
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatalf("flush coalesced: %v", err)
	}
	stats2, err := app.db.getWatchHistoryStatsAt(WatchHistoryStatsFilter{Period: "all", Query: "bob"}, base.Add(12*time.Minute))
	if err != nil {
		t.Fatalf("stats bob: %v", err)
	}
	if len(stats2.Users) != 1 || stats2.Users[0].WatchedSeconds != 45 {
		t.Fatalf("expected coalesced bob watched_seconds=45 (3x15s), got %+v", stats2.Users)
	}
}

func TestWatchBanPolicyVersionCompatibilityAndAckDecoupling(t *testing.T) {
	for _, tc := range []struct {
		version string
		wantKey bool
		wantAck bool
	}{
		{"v1.11.22", false, false},
		{"v1.11.23-pre1", false, false},
		{"v1.11.23-pre4", false, false},
		{"v1.11.23", false, false},
		{"v1.11.24", true, false},
		{"v1.11.25-pre1", true, true},
		{"v1.11.25", true, true},
		{"v1.12.0", true, true},
		{"dev", true, true},
		{"", true, false},
	} {
		if got := agentSupportsWatchBanTokenKey(tc.version); got != tc.wantKey {
			t.Fatalf("agentSupportsWatchBanTokenKey(%q) = %v, want %v", tc.version, got, tc.wantKey)
		}
		if got := agentSupportsPolicyChangedAck(tc.version); got != tc.wantAck {
			t.Fatalf("agentSupportsPolicyChangedAck(%q) = %v, want %v", tc.version, got, tc.wantAck)
		}
	}

	app := newTestApp(t)

	// 1. Empty policy: v1.11.23-pre4 computes hash without TokenKey.
	legacyEmpty := app.db.currentAgentWatchBanPolicyForVersion("v1.11.23-pre4")
	modernEmpty := app.db.currentAgentWatchBanPolicyForVersion("v1.11.25-pre1")
	if legacyEmpty.TokenKey != "" {
		t.Fatalf("expected legacy empty policy to omit TokenKey, got %q", legacyEmpty.TokenKey)
	}
	if modernEmpty.TokenKey == "" {
		t.Fatalf("expected modern empty policy to include TokenKey")
	}
	if legacyEmpty.Hash == modernEmpty.Hash {
		t.Fatalf("expected legacy and modern policy hashes to differ when TokenKey is present")
	}
	if app.db.watchBanPolicyNeedsRefresh(NodeReport{
		AgentVersion:     "v1.11.23-pre4",
		WatchBanRevision: legacyEmpty.Revision,
		WatchBanHash:     legacyEmpty.Hash,
	}) {
		t.Fatalf("expected v1.11.23-pre4 Agent with matching legacy empty hash not to trigger refresh loop")
	}

	// 2. Populated policy with token hash: legacy receives compatible rules without TokenKey/TokenHashes.
	site, err := app.db.CreateSite("Compat Ban Site", 19209, "https://compat-emby.example.com:8920", "passthrough", "", "", "", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	encToken, err := encryptWatchHistoryToken("secret-emby-token-01")
	if err != nil {
		t.Fatalf("encryptWatchHistoryToken: %v", err)
	}
	nowMS := time.Now().UnixMilli()
	if _, err := app.db.db.Exec(`INSERT INTO media_items(id,site_id,upstream_item_id,media_type,title,created_at_ms,updated_at_ms) VALUES(601,?,'item-c1','Movie','Compat Movie',?,?)`,
		site.ID, nowMS, nowMS); err != nil {
		t.Fatalf("insert media_items: %v", err)
	}
	if _, err := app.db.db.Exec(`INSERT INTO watch_sessions(id,site_id,media_item_id,session_hash,started_at_ms,last_seen_at_ms,stopped_at_ms,position_ticks,runtime_ticks,play_method,completed,user_name,user_id,device_id,device_name,client_name,play_session_id,token_ciphertext) VALUES(701,?,601,?,?,?,0,600000000,3600000000,'DirectPlay',0,'eve','uid-eve','dev-eve-compat','TV','Client','ps-701',?)`,
		site.ID, strings.Repeat("c", 64), nowMS, nowMS, encToken); err != nil {
		t.Fatalf("insert watch_sessions: %v", err)
	}
	if _, err := app.db.CreateWatchBan(WatchBanCreateRequest{
		UserName:    "eve",
		BackendHost: "compat-emby.example.com",
	}); err != nil {
		t.Fatalf("CreateWatchBan: %v", err)
	}

	legacyPopulated := app.db.currentAgentWatchBanPolicyForVersion("v1.11.23-pre4")
	modernPopulated := app.db.currentAgentWatchBanPolicyForVersion("v1.11.25-pre1")
	if legacyPopulated.TokenKey != "" {
		t.Fatalf("expected legacy populated policy to omit TokenKey")
	}
	if len(legacyPopulated.Rules) != 1 || len(legacyPopulated.Rules[0].TokenHashes) != 0 {
		t.Fatalf("expected legacy populated rule to strip TokenHashes, got %+v", legacyPopulated.Rules)
	}
	if len(legacyPopulated.Rules[0].DeviceIDs) != 1 || legacyPopulated.Rules[0].DeviceIDs[0] != "dev-eve-compat" {
		t.Fatalf("expected legacy populated rule to retain DeviceIDs, got %+v", legacyPopulated.Rules[0].DeviceIDs)
	}
	if len(modernPopulated.Rules) != 1 || len(modernPopulated.Rules[0].TokenHashes) != 1 {
		t.Fatalf("expected modern populated rule to retain HMAC TokenHashes, got %+v", modernPopulated.Rules)
	}
	if app.db.watchBanPolicyNeedsRefresh(NodeReport{
		AgentVersion:     "v1.11.23-pre4",
		WatchBanRevision: legacyPopulated.Revision,
		WatchBanHash:     legacyPopulated.Hash,
	}) {
		t.Fatalf("expected v1.11.23-pre4 Agent matching legacy populated hash not to trigger refresh")
	}

	// 3. Report ACK flags: v1.11.25+ separates policy_changed from config_changed;
	// v1.11.24 falls back to config_changed for backward compatibility.
	caPolicy := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	cleanNode := ControlNode{
		ConfigDirty:           false,
		DesiredConfigHash:     "route-hash-1",
		DesiredConfigRevision: 7,
	}
	staleModernReport := NodeReport{
		AgentVersion:          "v1.11.25-pre1",
		AppliedConfigHash:     "route-hash-1",
		AppliedConfigRevision: 7,
		ClientAccessRevision:  caPolicy.Revision,
		ClientAccessHash:      caPolicy.Hash,
		WatchBanRevision:      1,
		WatchBanHash:          "stale-hash",
	}
	cfgChanged, policyChanged := nodeReportAckRefreshFlags(cleanNode, staleModernReport, app.db)
	if cfgChanged || !policyChanged {
		t.Fatalf("v1.11.25-pre1 policy drift: got config_changed=%v policy_changed=%v, want false/true", cfgChanged, policyChanged)
	}

	staleLegacyReport := staleModernReport
	staleLegacyReport.AgentVersion = "v1.11.24"
	cfgChanged, policyChanged = nodeReportAckRefreshFlags(cleanNode, staleLegacyReport, app.db)
	if !cfgChanged || !policyChanged {
		t.Fatalf("v1.11.24 policy drift: got config_changed=%v policy_changed=%v, want true/true", cfgChanged, policyChanged)
	}

	matchedPre4Report := staleModernReport
	matchedPre4Report.AgentVersion = "v1.11.23-pre4"
	matchedPre4Report.WatchBanRevision = legacyPopulated.Revision
	matchedPre4Report.WatchBanHash = legacyPopulated.Hash
	cfgChanged, policyChanged = nodeReportAckRefreshFlags(cleanNode, matchedPre4Report, app.db)
	if cfgChanged || policyChanged {
		t.Fatalf("v1.11.23-pre4 matched legacy policy: got config_changed=%v policy_changed=%v, want false/false", cfgChanged, policyChanged)
	}
}

func TestEdgeApplyReportAckRefreshDecouplesPolicyFromUpdate(t *testing.T) {
	base := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)
	var lastPolicyRefreshAt time.Time

	// First policy-only ACK triggers immediate config fetch without invalidating binary updates.
	inv, fetch, immediate := edgeApplyReportAckRefresh(edgeReportAck{PolicyChanged: true}, base, &lastPolicyRefreshAt, 15*time.Second)
	if inv || !fetch || !immediate {
		t.Fatalf("first policy refresh: got inv=%v fetch=%v immediate=%v, want false/true/true", inv, fetch, immediate)
	}

	// Repeated un-converged policy ACK within cooldown must not spin or cancel binary updates.
	inv, fetch, immediate = edgeApplyReportAckRefresh(edgeReportAck{PolicyChanged: true}, base.Add(2*time.Second), &lastPolicyRefreshAt, 15*time.Second)
	if inv || fetch || immediate {
		t.Fatalf("throttled policy refresh: got inv=%v fetch=%v immediate=%v, want false/false/false", inv, fetch, immediate)
	}

	// After cooldown elapses, retry once again without invalidating binary updates.
	inv, fetch, immediate = edgeApplyReportAckRefresh(edgeReportAck{PolicyChanged: true}, base.Add(16*time.Second), &lastPolicyRefreshAt, 15*time.Second)
	if inv || !fetch || !immediate {
		t.Fatalf("post-cooldown policy refresh: got inv=%v fetch=%v immediate=%v, want false/true/true", inv, fetch, immediate)
	}

	// Once policy converges (!PolicyChanged), cooldown resets so the next edit applies immediately.
	inv, fetch, immediate = edgeApplyReportAckRefresh(edgeReportAck{}, base.Add(17*time.Second), &lastPolicyRefreshAt, 15*time.Second)
	if inv || fetch || immediate || !lastPolicyRefreshAt.IsZero() {
		t.Fatalf("converged ack: got inv=%v fetch=%v immediate=%v last=%v, want false/false/false/zero", inv, fetch, immediate, lastPolicyRefreshAt)
	}
	inv, fetch, immediate = edgeApplyReportAckRefresh(edgeReportAck{PolicyChanged: true}, base.Add(18*time.Second), &lastPolicyRefreshAt, 15*time.Second)
	if inv || !fetch || !immediate {
		t.Fatalf("next edit after convergence: got inv=%v fetch=%v immediate=%v, want false/true/true", inv, fetch, immediate)
	}

	// Route config change still invalidates in-flight binary updates and triggers immediate refresh.
	inv, fetch, immediate = edgeApplyReportAckRefresh(edgeReportAck{ConfigChanged: true, PolicyChanged: true}, base.Add(19*time.Second), &lastPolicyRefreshAt, 15*time.Second)
	if !inv || !fetch || !immediate || !lastPolicyRefreshAt.IsZero() {
		t.Fatalf("route config changed: got inv=%v fetch=%v immediate=%v last=%v, want true/true/true/zero", inv, fetch, immediate, lastPolicyRefreshAt)
	}
}
