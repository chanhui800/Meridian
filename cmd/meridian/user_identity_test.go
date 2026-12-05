package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEmbyUserIdentityEndToEndProxyLogsAndWatchHistory(t *testing.T) {
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = bytes.Repeat([]byte("u"), 32)
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	const rawUserID = "0123456789abcdef0123456789abcdef"
	const accessToken = "emby-access-token-alice"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			if got := r.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("AuthenticateByName Accept-Encoding = %q, want identity", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"User":{"Id":"` + rawUserID + `","Name":"alice","HasPassword":true},"AccessToken":"` + accessToken + `","SessionInfo":{"DeviceId":"apple-tv-1","UserId":"` + rawUserID + `","UserName":"alice"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID+"/Items/Latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"item-101","Name":"Dune","Type":"Movie","ProductionYear":2021,"RunTimeTicks":90000000000}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Videos/item-101/stream":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("stream-bytes"))
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Sessions/Playing":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	dbPath := filepath.Join(t.TempDir(), "user-identity.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	settings := db.currentSystemSettings()
	settings.LogWriteMetadata = true
	if err := db.saveSystemSettings(settings); err != nil {
		db.Close()
		t.Fatal(err)
	}
	site, err := db.CreateSiteRecord(Site{
		Name:                "Emby Site",
		TargetURL:           upstream.URL,
		IngressMode:         ingressModeHost,
		PublicHost:          "emby.example.test",
		UAMode:              passthroughUAMode,
		WatchHistoryEnabled: true,
		Enabled:             true,
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	pm := NewProxyManager(db, nil)
	pm.SetHostOnlyIngressSafe(true)
	if err := pm.StartSite(*site); err != nil {
		db.Close()
		t.Fatal(err)
	}
	defer func() { _ = pm.StopSite(site.ID) }()
	handler, ok := pm.PublicHostHandler("emby.example.test")
	if !ok || handler == nil {
		db.Close()
		t.Fatal("missing host handler")
	}

	doReq := func(req *http.Request) *httptest.ResponseRecorder {
		req.Host = "emby.example.test"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Login via AuthenticateByName
	authReq := httptest.NewRequest(http.MethodPost, "http://emby.example.test/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"secret"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Accept-Encoding", "br, gzip")
	if rec := doReq(authReq); rec.Code != http.StatusOK {
		t.Fatalf("auth status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Fetch items with UserId in path
	itemsReq := httptest.NewRequest(http.MethodGet, "http://emby.example.test/emby/Users/"+rawUserID+"/Items/Latest", nil)
	itemsReq.Header.Set("X-Emby-Token", accessToken)
	if rec := doReq(itemsReq); rec.Code != http.StatusOK {
		t.Fatalf("items status = %d", rec.Code)
	}

	// 3. Stream request carrying ONLY api_key token (no UserId anywhere)
	streamReq := httptest.NewRequest(http.MethodGet, "http://emby.example.test/emby/Videos/item-101/stream?api_key="+accessToken, nil)
	if rec := doReq(streamReq); rec.Code != http.StatusOK {
		t.Fatalf("stream status = %d", rec.Code)
	}

	// 4. Playback start carrying ONLY UserId (no UserName)
	playReq := httptest.NewRequest(http.MethodPost, "http://emby.example.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"item-101","PlaySessionId":"ps-1","PositionTicks":120000000,"RunTimeTicks":90000000000,"PlayMethod":"DirectPlay"}`))
	playReq.Header.Set("Content-Type", "application/json")
	playReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Infuse", Device="Apple TV", DeviceId="apple-tv-1", UserId="`+rawUserID+`", Token="`+accessToken+`"`)
	if rec := doReq(playReq); rec.Code != http.StatusNoContent {
		t.Fatalf("play status = %d", rec.Code)
	}

	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Verify request logs resolved login username for all 4 requests including token-only stream & auth itself.
	logs, err := db.ListRequestLogs(RequestLogFilter{Query: "alice", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 4 {
		t.Fatalf("alice logs count = %d, want 4: %+v", len(logs), logs)
	}
	for _, entry := range logs {
		if entry.UserName != "alice" {
			t.Fatalf("log %s user_name = %q, want alice", entry.Path, entry.UserName)
		}
	}

	// Verify watch history & active playback resolved login username and support username search.
	history, err := db.ListWatchHistory(WatchHistoryFilter{Query: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].UserName != "alice" || history[0].UserID != rawUserID || history[0].Title != "Dune" {
		t.Fatalf("watch history = %+v", history)
	}
	active, err := db.ListActiveWatchHistory(WatchHistoryFilter{Query: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].UserName != "alice" || active[0].UserID != rawUserID {
		t.Fatalf("active watch history = %+v", active)
	}

	// Verify persistence across DB restart.
	_ = pm.StopSite(site.ID)
	db.Close()
	reopened, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.resolveUserNameByID(site.ID, "", strings.ToUpper(rawUserID)); got != "alice" {
		t.Fatalf("reopened resolveUserNameByID = %q, want alice", got)
	}
}

func TestEmbyUserIdentityProfileListBackfillAndDeviceFallback(t *testing.T) {
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = bytes.Repeat([]byte("v"), 32)
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	db, err := openDB(filepath.Join(t.TempDir(), "backfill.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:                "Jellyfin Site",
		TargetURL:           "https://origin.example.test",
		IngressMode:         ingressModeHost,
		PublicHost:          "jf.example.test",
		UAMode:              passthroughUAMode,
		WatchHistoryEnabled: true,
		Enabled:             true,
	})
	if err != nil {
		t.Fatal(err)
	}

	const hyphenatedID = "01234567-89AB-CDEF-0123-456789ABCDEF"
	const compactID = "0123456789abcdef0123456789abcdef"
	now := time.Now()

	// Write watch history & request log BEFORE username is known.
	if !db.EnqueueWatchHistory(watchHistoryEvent{
		SiteID:         site.ID,
		SessionHash:    watchHistorySessionDigest(site.ID, "ps-old", "", "movie-1", now),
		UpstreamItemID: "movie-1",
		EventType:      "progress",
		ObservedAtMS:   now.UnixMilli(),
		PositionTicks:  100,
		RunTimeTicks:   1000,
		Title:          "Arrival",
		MediaType:      "movie",
		UserID:         hyphenatedID,
		ClientName:     "VidHub",
	}) {
		t.Fatal("failed to enqueue watch history")
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		FinalNode:        "主控",
		UserID:           compactID,
		ResourceCategory: requestLogCategoryMetadata,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.10",
		Method:           http.MethodGet,
		Path:             "/Users/" + compactID + "/Views",
	})
	// Enable metadata write so the log above is recorded.
	settings := db.currentSystemSettings()
	settings.LogWriteMetadata = true
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		FinalNode:        "主控",
		UserID:           compactID,
		ResourceCategory: requestLogCategoryMetadata,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.10",
		Method:           http.MethodGet,
		Path:             "/Users/" + compactID + "/Views",
	})
	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Simulate passive observation of GET /Users/Public returning user list.
	listReq := httptest.NewRequest(http.MethodGet, "https://jf.example.test/Users/Public", nil)
	listResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       http.NoBody,
		Request:    listReq,
	}
	listBody := `[{"Id":"` + hyphenatedID + `","Name":"bob","HasPassword":true},{"Id":"movie-1","Name":"NotAUser","Type":"Movie"}]`
	listResp.Body = nopCloserString(listBody)
	listResp.ContentLength = int64(len(listBody))
	if err := captureEmbyUserIdentity(listResp, db, site.ID); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(listBody)+16)
	_, _ = listResp.Body.Read(buf)
	_ = listResp.Body.Close()

	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Previously recorded watch history, active playback, and request logs now resolve to "bob".
	history, err := db.ListWatchHistory(WatchHistoryFilter{Query: "bob"})
	if err != nil || len(history) != 1 || history[0].UserName != "bob" {
		t.Fatalf("backfilled history = %+v, err=%v", history, err)
	}
	active, err := db.ListActiveWatchHistory(WatchHistoryFilter{Query: "bob"})
	if err != nil || len(active) != 1 || active[0].UserName != "bob" {
		t.Fatalf("backfilled active = %+v, err=%v", active, err)
	}
	logs, err := db.ListRequestLogs(RequestLogFilter{Query: "bob"})
	if err != nil || len(logs) != 1 || logs[0].UserName != "bob" {
		t.Fatalf("backfilled logs = %+v, err=%v", logs, err)
	}

	// Also test GET /Users/Me profile response binds token & deviceID fallback.
	profileReq := httptest.NewRequest(http.MethodGet, "https://jf.example.test/emby/Users/Me", nil)
	profileReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-carol", Token="tok-carol"`)
	profileBody := `{"Id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Name":"carol","Configuration":{"PlayDefaultAudioTrack":true}}`
	profileResp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          nopCloserString(profileBody),
		ContentLength: int64(len(profileBody)),
		Request:       profileReq,
	}
	if err := captureEmbyUserIdentity(profileResp, db, site.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = profileResp.Body.Read(make([]byte, len(profileBody)+16))
	_ = profileResp.Body.Close()

	// Device-only fallback resolves carol.
	uid, uname := db.resolveUserIdentity(site.ID, "", "", "", "dev-carol", "")
	if uid != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || uname != "carol" {
		t.Fatalf("device fallback = (%q, %q), want (aaa..., carol)", uid, uname)
	}
	// Token-only fallback resolves carol.
	uid, uname = db.resolveUserIdentity(site.ID, "", "", "tok-carol", "", "")
	if uid != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || uname != "carol" {
		t.Fatalf("token fallback = (%q, %q), want (aaa..., carol)", uid, uname)
	}
}

func TestNodeReportSyncsUserIdentitiesAndEnrichesAgentLogsAndWatchHistory(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "agent-user-identity.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now()
	node, enrollmentToken, err := db.CreateControlNode(NodeCreateInput{
		Name: "edge-a", Address: "203.0.113.10", Priority: 100,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := db.EnrollControlNode(enrollmentToken, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	site, err := db.CreateSiteRecord(Site{
		Name:                "Edge Site",
		TargetURL:           "https://origin.example.test",
		IngressMode:         ingressModeHost,
		PublicHost:          "edge.example.test",
		UAMode:              passthroughUAMode,
		WatchHistoryEnabled: true,
		Enabled:             true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?`, node.ID, node.ID, site.ID); err != nil {
		t.Fatal(err)
	}

	const rawUserID = "0123456789abcdef0123456789abcdef"
	nowMS := now.UnixMilli()
	report := NodeReport{
		BootID:          "boot-1",
		ReportSessionID: "boot-1",
		CounterEpoch:    "kernel:eth0",
		InterfaceName:   "eth0",
		Sequence:        1,
		UserIdentities: []NodeUserIdentity{{
			SiteID:       site.ID,
			UserID:       rawUserID,
			UserName:     "diana",
			ObservedAtMS: nowMS,
		}},
		Events: []NodeRequestEvent{
			{
				EventID:          1,
				SiteID:           site.ID,
				Host:             site.PublicHost,
				Method:           http.MethodGet,
				Path:             "/emby/Users/" + rawUserID + "/Items",
				StatusCode:       http.StatusOK,
				ClientIP:         "198.51.100.22",
				UserID:           rawUserID,
				ResourceCategory: requestLogCategoryPlayback,
				RecordedAtMS:     nowMS,
			},
			{
				EventID:          2,
				SiteID:           site.ID,
				Host:             site.PublicHost,
				Method:           http.MethodPost,
				Path:             "/Sessions/Playing/Progress",
				StatusCode:       http.StatusNoContent,
				ResourceCategory: requestLogCategoryPlaybackSync,
				RecordedAtMS:     nowMS,
				SkipRequestLog:   true,
				WatchHistory: &watchHistoryEvent{
					SiteID:         site.ID,
					SessionHash:    watchHistorySessionDigest(site.ID, "ps-edge", "", "movie-edge", now),
					UpstreamItemID: "movie-edge",
					EventType:      "progress",
					ObservedAtMS:   nowMS,
					PositionTicks:  50,
					RunTimeTicks:   500,
					Title:          "Edge Movie",
					MediaType:      "movie",
					UserID:         rawUserID,
					ClientName:     "Hills",
				},
			},
		},
	}

	result, err := db.RecordNodeReportResult(token, report, now)
	if err != nil {
		t.Fatalf("RecordNodeReportResult: %v", err)
	}
	if len(result.AcceptedUserIdentitySiteIDs) != 1 || result.AcceptedUserIdentitySiteIDs[0] != site.ID {
		t.Fatalf("accepted user identity site IDs = %v, want [%d]", result.AcceptedUserIdentitySiteIDs, site.ID)
	}

	logs, err := db.ListRequestLogs(RequestLogFilter{Query: "diana"})
	if err != nil || len(logs) != 1 || logs[0].UserName != "diana" {
		t.Fatalf("agent logs = %+v, err=%v", logs, err)
	}
	active, err := db.ListActiveWatchHistory(WatchHistoryFilter{Query: "diana"})
	if err != nil || len(active) != 1 || active[0].UserName != "diana" {
		t.Fatalf("agent active watch history = %+v, err=%v", active, err)
	}
}

func TestRequestLogUserWriteAndDisplaySettings(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "log-user-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:        "Policy Site",
		TargetURL:   "https://origin.example.test",
		IngressMode: ingressModeHost,
		PublicHost:  "policy.example.test",
		UAMode:      passthroughUAMode,
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Legacy policy JSON without log_write_user defaults to true on Agent.
	var legacyPolicy AgentRequestLogPolicy
	if err := json.Unmarshal([]byte(`{"version":1,"log_enabled":true,"log_level":"info","log_write_api":true,"log_write_node":true}`), &legacyPolicy); err != nil {
		t.Fatal(err)
	}
	applyAgentRequestLogPolicy(db, &legacyPolicy)
	if !db.currentSystemSettings().LogWriteUser {
		t.Fatal("legacy AgentRequestLogPolicy without log_write_user should default LogWriteUser=true")
	}

	settings := defaultSystemSettings()
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		FinalNode:        "主控",
		UserName:         "alice",
		UserID:           "0123456789abcdef0123456789abcdef",
		ResourceCategory: requestLogCategoryAPI,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.30",
		Method:           http.MethodGet,
		Path:             "/System/Info",
	})
	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Hiding display masks user_name to "hidden".
	settings.LogDisplayUser = false
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	logs, err := db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].UserName != "hidden" {
		t.Fatalf("hidden display logs = %+v, err=%v", logs, err)
	}

	// Disabling LogWriteUser drops user identity on new rows.
	settings.LogDisplayUser = true
	settings.LogWriteUser = false
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		FinalNode:        "主控",
		UserName:         "bob",
		UserID:           "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ResourceCategory: requestLogCategoryAPI,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.31",
		Method:           http.MethodGet,
		Path:             "/System/Ping",
	})
	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	logs, err = db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) != 2 || logs[0].UserName != "" {
		t.Fatalf("write-disabled logs = %+v, err=%v", logs, err)
	}
}

func TestUserIdentityAdminViewingOtherProfileDoesNotPoisonCallerSession(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("admin-profile", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	const adminID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const bobID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const adminToken = "tok-admin-secret"
	const adminDevice = "dev-admin-browser"

	// Admin authenticates first -> token and device are bound to admin.
	app.db.rememberUserIdentity(site.ID, "", adminID, "admin", adminToken, adminDevice, time.Now().UnixMilli(), true)

	// Admin requests GET /Users/{bobID} using admin's token/device.
	req := httptest.NewRequest(http.MethodGet, "https://media.example.test/Users/"+bobID, nil)
	req.Header.Set("X-Emby-Token", adminToken)
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="`+adminDevice+`"`)
	tracker := &embyObservedUserTracker{}
	req = req.WithContext(context.WithValue(req.Context(), embyObservedUserContextKey{}, tracker))

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       nopCloserString(`{"Id":"` + bobID + `","Name":"bob","HasPassword":true}`),
		Request:    req,
	}
	if err := captureEmbyUserIdentity(resp, app.db, site.ID); err != nil {
		t.Fatalf("captureEmbyUserIdentity: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()

	// Bob's userID -> username mapping must be learned.
	if got := app.db.resolveUserNameByID(site.ID, "", bobID); got != "bob" {
		t.Fatalf("bob resolved name = %q, want bob", got)
	}
	// Admin's token and device must STILL resolve to admin (never poisoned to bob!).
	if _, got := app.db.resolveUserIdentity(site.ID, "", "", adminToken, "", ""); got != "admin" {
		t.Fatalf("admin token resolved to %q, want admin", got)
	}
	if _, got := app.db.resolveUserIdentity(site.ID, "", "", "", adminDevice, ""); got != "admin" {
		t.Fatalf("admin device resolved to %q, want admin", got)
	}
	if _, trackedName := tracker.Get(); trackedName != "" {
		t.Fatalf("cross-user profile response must not attribute request tracker to target user, got %q", trackedName)
	}
}

type stringReadCloser struct {
	*strings.Reader
}

func (stringReadCloser) Close() error { return nil }

func nopCloserString(value string) stringReadCloser {
	return stringReadCloser{Reader: strings.NewReader(value)}
}

func TestUserIdentitySourceKeyConsistentAcrossPathTargetMounts(t *testing.T) {
	target, err := url.Parse("https://origin.example.test:8920")
	if err != nil {
		t.Fatal(err)
	}
	const uid = "0123456789abcdef0123456789abcdef"
	makeReq := func(method, reqPath string) *http.Request {
		req := httptest.NewRequest(method, "https://proxy.example.test"+reqPath, nil)
		return req.WithContext(pathTargetRequestContext(req.Context(), req.URL, target))
	}

	expectedKey := watchHistorySourceDigest("https://origin.example.test:8920", "/emby")
	paths := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/emby/Users/" + uid},
		{http.MethodGet, "/emby/Users/" + uid + "/Items"},
		{http.MethodGet, "/emby/Users/" + uid + "/Views"},
		{http.MethodPost, "/emby/Sessions/Playing/Progress"},
		{http.MethodPost, "/emby/Items/12345/PlaybackInfo"},
		{http.MethodGet, "/emby/Videos/12345/stream.mkv"},
		{http.MethodGet, "/emby/DisplayPreferences/usersettings"},
		{http.MethodGet, "/emby/System/Info/Public"},
	}
	for _, tc := range paths {
		req := makeReq(tc.method, tc.path)
		if got := userIdentitySourceKeyFromRequest(req); got != expectedKey {
			t.Fatalf("userIdentitySourceKeyFromRequest(%s %s) = %q, want %q", tc.method, tc.path, got, expectedKey)
		}
	}
	// Watch history key for /emby/Sessions/Playing/Progress must equal userIdentitySourceKeyFromRequest for /emby/Users/{id}.
	whKey := watchHistorySourceKeyFromRequest(makeReq(http.MethodPost, "/emby/Sessions/Playing/Progress"))
	if whKey != expectedKey {
		t.Fatalf("watchHistorySourceKeyFromRequest = %q, want %q", whKey, expectedKey)
	}
}

func TestEmbyUserIdentityBackgroundLookupForAlreadyLoggedInClient(t *testing.T) {
	previousLookup := embyUserIdentityLookupEnabled.Swap(true)
	t.Cleanup(func() { embyUserIdentityLookupEnabled.Store(previousLookup) })
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = bytes.Repeat([]byte("z"), 32)
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	const rawUserID = "abcdef0123456789abcdef0123456789"
	const accessToken = "existing-client-token-hosplayer"
	var profileLookups atomic.Int32
	var seenToken atomic.Value
	var seenUA atomic.Value

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID:
			profileLookups.Add(1)
			seenToken.Store(r.Header.Get("X-Emby-Token"))
			seenUA.Store(r.Header.Get("User-Agent"))
			w.Header().Set("Content-Type", "application/json")
			// Minimal user profile JSON (without Policy/HasPassword) must still be accepted for verified /Users/{id}.
			_, _ = w.Write([]byte(`{"Id":"` + rawUserID + `","Name":"hos_alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID+"/Views":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID+"/Items/Latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"movie-77","Name":"Interstellar","Type":"Movie","ProductionYear":2014,"RunTimeTicks":90000000000}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Sessions/Playing":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	db, err := openDB(filepath.Join(t.TempDir(), "bg-lookup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settings := db.currentSystemSettings()
	settings.LogWriteMetadata = true
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	site, err := db.CreateSiteRecord(Site{
		Name:                "Already Logged In Site",
		TargetURL:           upstream.URL,
		IngressMode:         ingressModeHost,
		PublicHost:          "hos.example.test",
		UAMode:              passthroughUAMode,
		WatchHistoryEnabled: true,
		Enabled:             true,
	})
	if err != nil {
		t.Fatal(err)
	}

	pm := NewProxyManager(db, nil)
	pm.SetHostOnlyIngressSafe(true)
	if err := pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.StopSite(site.ID) }()
	handler, ok := pm.PublicHostHandler("hos.example.test")
	if !ok || handler == nil {
		t.Fatal("missing host handler")
	}

	doReq := func(req *http.Request) *httptest.ResponseRecorder {
		req.Host = "hos.example.test"
		req.Header.Set("User-Agent", "HosPlayer/1.0.6")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Client never calls AuthenticateByName or GET /Users/{id}; starts directly with /Views and /Items/Latest.
	req1 := httptest.NewRequest(http.MethodGet, "http://hos.example.test/emby/Users/"+rawUserID+"/Views", nil)
	req1.Header.Set("X-Emby-Token", accessToken)
	if rec := doReq(req1); rec.Code != http.StatusOK {
		t.Fatalf("views status = %d", rec.Code)
	}
	req2 := httptest.NewRequest(http.MethodGet, "http://hos.example.test/emby/Users/"+rawUserID+"/Items/Latest", nil)
	req2.Header.Set("X-Emby-Token", accessToken)
	if rec := doReq(req2); rec.Code != http.StatusOK {
		t.Fatalf("latest status = %d", rec.Code)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if db.resolveUserNameByID(site.ID, "", rawUserID) == "hos_alice" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := db.resolveUserNameByID(site.ID, "", rawUserID); got != "hos_alice" {
		t.Fatalf("resolved username after background lookup = %q, want hos_alice (lookups=%d)", got, profileLookups.Load())
	}
	if got := profileLookups.Load(); got != 1 {
		t.Fatalf("profile lookup count = %d, want 1 (deduplicated)", got)
	}
	if got, _ := seenToken.Load().(string); got != accessToken {
		t.Fatalf("lookup token = %q, want %q", got, accessToken)
	}
	if got, _ := seenUA.Load().(string); got != "HosPlayer/1.0.6" {
		t.Fatalf("lookup UA = %q, want HosPlayer/1.0.6", got)
	}

	// Subsequent playback request with only token (no UserId) immediately resolves hos_alice.
	playReq := httptest.NewRequest(http.MethodPost, "http://hos.example.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"movie-77","PlaySessionId":"ps-hos","PositionTicks":100,"RunTimeTicks":90000000000,"PlayMethod":"DirectPlay"}`))
	playReq.Header.Set("Content-Type", "application/json")
	playReq.Header.Set("X-Emby-Token", accessToken)
	if rec := doReq(playReq); rec.Code != http.StatusNoContent {
		t.Fatalf("play status = %d", rec.Code)
	}
	if err := db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// All 3 request logs (including the 2 made BEFORE lookup finished) resolve to hos_alice via site_user_identities JOIN.
	logs, err := db.ListRequestLogs(RequestLogFilter{Query: "hos_alice", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 {
		t.Fatalf("hos_alice logs count = %d, want 3: %+v", len(logs), logs)
	}
	history, err := db.ListWatchHistory(WatchHistoryFilter{Query: "hos_alice"})
	if err != nil || len(history) != 1 || history[0].UserName != "hos_alice" {
		t.Fatalf("hos_alice watch history = %+v, err=%v", history, err)
	}
}

func TestEmbyUserIdentityLookupFallbackToUsersMeAndConditionalHeaderStrip(t *testing.T) {
	previousLookup := embyUserIdentityLookupEnabled.Swap(true)
	t.Cleanup(func() { embyUserIdentityLookupEnabled.Store(previousLookup) })
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = bytes.Repeat([]byte("m"), 32)
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	const rawUserID = "fedcba9876543210fedcba9876543210"
	const accessToken = "token-only-users-me"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/Me":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"` + rawUserID + `","Name":"me_user","HasPassword":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID:
			if r.Header.Get("If-None-Match") != "" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"` + rawUserID + `","Name":"me_user","HasPassword":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Sessions/Playing/Progress":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	db, err := openDB(filepath.Join(t.TempDir(), "users-me.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	site, err := db.CreateSiteRecord(Site{
		Name:        "UsersMe Site",
		TargetURL:   upstream.URL,
		IngressMode: ingressModeHost,
		PublicHost:  "me.example.test",
		UAMode:      passthroughUAMode,
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	pm := NewProxyManager(db, nil)
	pm.SetHostOnlyIngressSafe(true)
	if err := pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.StopSite(site.ID) }()
	handler, _ := pm.PublicHostHandler("me.example.test")

	// Request carrying ONLY X-Emby-Token (no UserId) triggers GET /emby/Users/Me lookup.
	req := httptest.NewRequest(http.MethodPost, "http://me.example.test/emby/Sessions/Playing/Progress", strings.NewReader(`{}`))
	req.Host = "me.example.test"
	req.Header.Set("X-Emby-Token", accessToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("progress status = %d", rec.Code)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, got := db.resolveUserIdentity(site.ID, "", "", accessToken, "", ""); got == "me_user" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if uid, got := db.resolveUserIdentity(site.ID, "", "", accessToken, "", ""); uid != rawUserID || got != "me_user" {
		t.Fatalf("token-only lookup = (%q, %q), want (%q, me_user)", uid, got, rawUserID)
	}

	// Verify If-None-Match is stripped for unknown users on GET /emby/Users/{id} and preserved once known.
	knownReq := httptest.NewRequest(http.MethodGet, "http://me.example.test/emby/Users/"+rawUserID, nil)
	knownReq.Host = "me.example.test"
	knownReq.Header.Set("If-None-Match", `"etag-1"`)
	knownRec := httptest.NewRecorder()
	handler.ServeHTTP(knownRec, knownReq)
	if knownRec.Code != http.StatusNotModified {
		t.Fatalf("known user conditional GET status = %d, want 304", knownRec.Code)
	}
}

func TestEmbyUserIdentityPathTargetBackgroundLookupAndWatchHistoryJoin(t *testing.T) {
	previousLookup := embyUserIdentityLookupEnabled.Swap(true)
	t.Cleanup(func() { embyUserIdentityLookupEnabled.Store(previousLookup) })
	previousSecret, previousEphemeral := jwtSecret, jwtSecretEphemeral
	jwtSecret = bytes.Repeat([]byte("p"), 32)
	jwtSecretEphemeral = false
	t.Cleanup(func() { jwtSecret, jwtSecretEphemeral = previousSecret, previousEphemeral })

	const rawUserID = "1234567890abcdef1234567890abcdef"
	const accessToken = "path-target-client-token"
	var lookups atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID:
			lookups.Add(1)
			if r.Header.Get("X-Emby-Token") != accessToken || r.URL.Query().Get("api_key") != "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"` + rawUserID + `","Name":"pt_bob"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/"+rawUserID+"/Views":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Sessions/Playing":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/videos/999/original.mkv":
			w.Header().Set("Content-Type", "video/x-matroska")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("stream-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	app := newTestApp(t)
	settings := app.db.currentSystemSettings()
	settings.LogWriteMetadata = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(pathTargetTestPublicURL(t, app, upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{
		Name:                "path-target-users",
		PublicHost:          "pt-users.example.test",
		IngressMode:         ingressModeHost,
		UpstreamMode:        upstreamModePathTarget,
		UAMode:              passthroughUAMode,
		WatchHistoryEnabled: true,
		Enabled:             true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })
	handler, ok := app.pm.PublicHostHandler(site.PublicHost)
	if !ok || handler == nil {
		t.Fatal("missing path-target host handler")
	}

	doReq := func(method, upstreamPath string, body string) *httptest.ResponseRecorder {
		reqURL := "http://" + site.PublicHost + pathTargetRoutePrefix + "http/" + target.Host + upstreamPath
		req := httptest.NewRequest(method, reqURL, strings.NewReader(body))
		req.Header.Set("X-Emby-Token", accessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(context.WithValue(req.Context(), publicHostIngressContextKey{}, true))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := doReq(http.MethodGet, "/emby/Users/"+rawUserID+"/Views", ""); rec.Code != http.StatusOK {
		t.Fatalf("views status = %d", rec.Code)
	}
	expectedSourceKey := watchHistorySourceDigest(watchHistorySourceAuthority(target), "/emby")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if app.db.resolveUserNameByID(site.ID, expectedSourceKey, rawUserID) == "pt_bob" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := app.db.resolveUserNameByID(site.ID, expectedSourceKey, rawUserID); got != "pt_bob" {
		t.Fatalf("path-target resolved username = %q, want pt_bob (lookups=%d)", got, lookups.Load())
	}

	if rec := doReq(http.MethodPost, "/emby/Sessions/Playing", `{"ItemId":"pt-movie-1","PlaySessionId":"ps-pt","PositionTicks":100,"RunTimeTicks":90000000000,"PlayMethod":"DirectPlay"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("play status = %d", rec.Code)
	}
	// Emby clients frequently stream via /videos/{id}/original.mkv without /emby prefix.
	// It must still resolve the user learned on the /emby mount of the same authority.
	if rec := doReq(http.MethodGet, "/videos/999/original.mkv", ""); rec.Code != http.StatusPartialContent {
		t.Fatalf("stream status = %d", rec.Code)
	}
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	logs, err := app.db.ListRequestLogs(RequestLogFilter{Query: "pt_bob", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 {
		t.Fatalf("path-target pt_bob logs count = %d, want 3: %+v", len(logs), logs)
	}
	history, err := app.db.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID, Query: "pt_bob"})
	if err != nil || len(history) != 1 || history[0].UserName != "pt_bob" {
		t.Fatalf("path-target pt_bob watch history = %+v, err=%v", history, err)
	}
}
