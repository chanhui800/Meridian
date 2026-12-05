package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestWebSocketRelaysPayloadLargerThanHeaderLimit(t *testing.T) {
	// Downstream tunnel traffic after HTTP 101 must not stay capped by the
	// 10 MiB response-header safety limit.
	const payloadSize = websocketResponseHeaderLimit + (256 << 10)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer ln.Close()

	upstreamErr := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			upstreamErr <- acceptErr
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if _, reqErr := http.ReadRequest(reader); reqErr != nil {
			upstreamErr <- reqErr
			return
		}
		reply := "HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"
		if _, writeErr := io.WriteString(conn, reply); writeErr != nil {
			upstreamErr <- writeErr
			return
		}
		chunk := bytes.Repeat([]byte("w"), 64<<10)
		remaining := payloadSize
		for remaining > 0 {
			n := len(chunk)
			if remaining < n {
				n = remaining
			}
			if _, writeErr := conn.Write(chunk[:n]); writeErr != nil {
				upstreamErr <- writeErr
				return
			}
			remaining -= n
		}
		upstreamErr <- nil
	}()

	inst := &ProxyInstance{server: &http.Server{}}
	srv := newWSProxyServer(t, ln.Addr().String(), inst, 0, UAHeaderPolicy{})
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := io.WriteString(conn, wsClientHandshake); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read 101 response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	received, err := io.Copy(io.Discard, reader)
	if err != nil {
		t.Fatalf("read tunnel payload: %v", err)
	}
	if received != payloadSize {
		t.Fatalf("relayed bytes = %d, want %d", received, payloadSize)
	}
	if err := <-upstreamErr; err != nil {
		t.Fatalf("upstream error: %v", err)
	}
}

func TestRecordHijackedResponseStatusUnwrapsNestedWriters(t *testing.T) {
	recorder := httptest.NewRecorder()
	edgeWriter := &edgeStatusWriter{ResponseWriter: recorder}
	logWriter := &requestLogResponseWriter{ResponseWriter: edgeWriter}

	recordHijackedResponseStatus(logWriter, http.StatusSwitchingProtocols)
	if logWriter.StatusCode() != http.StatusSwitchingProtocols {
		t.Fatalf("requestLogResponseWriter status = %d, want 101", logWriter.StatusCode())
	}
	if edgeWriter.status != http.StatusSwitchingProtocols {
		t.Fatalf("edgeStatusWriter status = %d, want 101", edgeWriter.status)
	}
}

func TestDynamicTransportPoolHTTP2StreamCancelPreservesSiblingStream(t *testing.T) {
	started := make(chan struct{}, 2)
	releaseSecond := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("upstream proto = %s, want HTTP/2", r.Proto)
		}
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "chunk-1:")
		if flusher != nil {
			flusher.Flush()
		}
		started <- struct{}{}
		if r.URL.Path == "/slow-cancel" {
			<-r.Context().Done()
			return
		}
		<-releaseSecond
		_, _ = io.WriteString(w, "chunk-2")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	clientTLS := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientTLS.NextProtos = []string{"h2", "http/1.1"}
	clientTLS.ServerName = "example.com"
	clientTLS.InsecureSkipVerify = true // local httptest TLS server uses self-signed cert
	serverAddr := server.Listener.Addr().String()
	runtime := newDynamicRuntime()
	policy, err := newDynamicSelfTargetPolicy("panel.example.test", 443, nil, func() ([]net.Addr, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	runtime.selfTargets.Store(policy)
	pool := newDynamicTransportPool(runtime, dynamicDefaultProfileLimits())
	pool.build = func(_ *url.URL, _ []net.IP, _ *dynamicSelfTargetPolicy) (*http.Transport, error) {
		return &http.Transport{
			TLSClientConfig:   clientTLS,
			ForceAttemptHTTP2: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
			},
		}, nil
	}
	defer pool.close()

	target1, _ := url.Parse("https://cdn.example.com/slow-cancel")
	target2, _ := url.Parse("https://cdn.example.com/survivor")
	pins := []net.IP{net.ParseIP("1.1.1.1")}
	lease1, err := pool.borrow(context.Background(), target1, pins, policy)
	if err != nil {
		t.Fatalf("borrow lease1: %v", err)
	}
	lease2, err := pool.borrow(context.Background(), target2, pins, policy)
	if err != nil {
		t.Fatalf("borrow lease2: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, err := http.NewRequestWithContext(ctx1, http.MethodGet, target1.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target2.String(), nil)
	if err != nil {
		t.Fatal(err)
	}

	resp1, err := lease1.RoundTrip(req1)
	if err != nil {
		t.Fatalf("req1 roundtrip: %v", err)
	}
	<-started
	resp2, err := lease2.RoundTrip(req2)
	if err != nil {
		t.Fatalf("req2 roundtrip: %v", err)
	}
	<-started

	// Abandon and cancel stream 1; under HTTP/2 this must NOT close the shared TLS conn.
	cancel1()
	_ = resp1.Body.Close()

	close(releaseSecond)
	body2, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil {
		t.Fatalf("sibling HTTP/2 stream failed after peer stream cancel: %v", err)
	}
	if string(body2) != "chunk-1:chunk-2" {
		t.Fatalf("sibling HTTP/2 body = %q, want chunk-1:chunk-2", string(body2))
	}
}

func TestEdgeWSReportClientRejectsNonAcceptedAck(t *testing.T) {
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		var report NodeReport
		if err := websocket.JSON.Receive(ws, &report); err != nil {
			return
		}
		_ = websocket.JSON.Send(ws, map[string]any{
			"accepted": false,
			"error":    "agent report rate or concurrency limit exceeded",
		})
	}))
	defer srv.Close()

	client := newEdgeWSReportClient(srv.URL, "test-token")
	defer client.close()

	_, err := client.report(context.Background(), NodeReport{Sequence: 1})
	if err == nil {
		t.Fatal("expected error for accepted=false WS ack, got nil")
	}
	var apiErr *edgeAPIError
	if !strings.Contains(err.Error(), "rate") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := err.(*edgeAPIError); !ok {
		t.Fatalf("expected *edgeAPIError, got %T (%v)", err, err)
	}
	_ = apiErr
}

func TestSendSSEEventConcurrentDoesNotRaceSharedSnapshot(t *testing.T) {
	app := newTestApp(t)
	app.panelHost = "panel.example.test"
	snap := &TrafficSnapshot{TotalRequests: 42}
	app.pm.dashboardSnapshotMu.Lock()
	app.pm.dashboardSnapshot = snap
	app.pm.dashboardSnapshotMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				if err := app.sendSSEEvent(rec, rec); err != nil {
					t.Errorf("sendSSEEvent: %v", err)
					return
				}
				if !strings.Contains(rec.Body.String(), `"panel_domain":"panel.example.test"`) {
					t.Errorf("missing panel_domain in SSE output: %s", rec.Body.String())
					return
				}
			}
		}()
	}
	wg.Wait()
	if snap.PanelDomain != "" {
		t.Fatalf("shared snapshot was mutated in place: PanelDomain=%q", snap.PanelDomain)
	}
}

func TestTelegramReportCycleTrafficUsesLifetimeWhenResetDayDisabled(t *testing.T) {
	app := newTestApp(t)
	settings := app.db.currentSystemSettings()
	settings.TrafficResetDay = 0
	settings.TrafficBillingMode = trafficBillingModeBidirectional
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSite("tg-cycle", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := app.db.addTraffic(site.ID, 1024, 2048); err != nil {
		t.Fatal(err)
	}
	stats, err := app.db.buildTelegramReportStats(now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CycleTraffic != stats.LifetimeTraffic || stats.CycleTraffic <= 0 {
		t.Fatalf("CycleTraffic=%d LifetimeTraffic=%d, want equal positive values", stats.CycleTraffic, stats.LifetimeTraffic)
	}
	if stats.TodayTraffic != stats.CycleTraffic {
		t.Fatalf("TodayTraffic=%d CycleTraffic=%d, want equal", stats.TodayTraffic, stats.CycleTraffic)
	}
	msg := buildTelegramReportMessage(stats)
	if !strings.Contains(msg, "累计流量（未设置重置日）："+formatTelegramBytes(stats.CycleTraffic)) {
		t.Fatalf("telegram report did not render non-zero lifetime cycle traffic:\n%s", msg)
	}
}

func TestDeleteSiteCleansUserIdentitiesInboxAndMemoryCaches(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "delete-cascade",
		PublicHost:  "delete-cascade.example.test",
		IngressMode: ingressModeHost,
		TargetURL:   "http://127.0.0.1:8096",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	nowMS := time.Now().UnixMilli()
	const userID = "11111111111111111111111111111111"
	const sourceKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	app.db.rememberUserIdentity(site.ID, sourceKey, userID, "alice", "tok-1", "dev-1", nowMS, true)
	if err := app.db.upsertSiteUserIdentity(siteUserIdentityEvent{
		SiteID: site.ID, SourceKey: sourceKey, UserID: userID, UserName: "alice", ObservedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	app.db.sourceNames.set(site.ID, sourceKey, "https://origin.example:443", "Origin Alpha")
	if _, err := app.db.db.Exec(`INSERT INTO watch_history_inbox(site_id,session_hash,observed_at_ms,payload_json,created_at_ms) VALUES(?,?,?,?,?)`,
		site.ID, strings.Repeat("b", 64), nowMS, `{}`, nowMS); err != nil {
		t.Fatal(err)
	}

	if err := app.db.DeleteSite(site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	var userRows, inboxRows int
	_ = app.db.db.QueryRow("SELECT COUNT(*) FROM site_user_identities WHERE site_id=?", site.ID).Scan(&userRows)
	_ = app.db.db.QueryRow("SELECT COUNT(*) FROM watch_history_inbox WHERE site_id=?", site.ID).Scan(&inboxRows)
	if userRows != 0 || inboxRows != 0 {
		t.Fatalf("rows after DeleteSite: site_user_identities=%d watch_history_inbox=%d, want 0/0", userRows, inboxRows)
	}
	if got := app.db.resolveUserNameByID(site.ID, sourceKey, userID); got != "" {
		t.Fatalf("user identity cache leaked after DeleteSite: %q", got)
	}
	if got := app.db.sourceNames.get(site.ID, sourceKey, "https://origin.example:443"); got != "" {
		t.Fatalf("source name cache leaked after DeleteSite: %q", got)
	}
}

func TestWatchHistoryPruneAndClearPreserveSourceNameUsedByRequestLogs(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now()
	ev := watchHistorySourceAddressTestEvent(t, site.ID, "https://origin-keep.example", "/emby", "item-keep", now)
	if _, err := database.writeWatchHistoryBatch([]watchHistoryEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`UPDATE watch_history_sources SET source_name='Kept Emby' WHERE site_id=? AND source_key=?`, site.ID, ev.SourceKey); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`INSERT INTO request_logs(site_id,site_name,source_name,source_key,resource_category,status_code,client_ip,user_agent,method,path,recorded_at_ms,timeline_at_ms)
		VALUES(?,?, '', ?, ?, 200, '198.51.100.1', 'test-agent', 'GET', '/emby/Items/1', ?, ?)`, site.ID, site.Name, ev.SourceKey, requestLogCategoryAPI, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	if err := database.clearWatchHistoryRows(site.ID); err != nil {
		t.Fatal(err)
	}
	var addr, name string
	if err := database.db.QueryRow(`SELECT source_address, source_name FROM watch_history_sources WHERE site_id=? AND source_key=?`, site.ID, ev.SourceKey).Scan(&addr, &name); err != nil {
		t.Fatalf("source_name row was deleted despite active request_logs reference: %v", err)
	}
	if addr != "" || name != "Kept Emby" {
		t.Fatalf("after clearWatchHistoryRows: source_address=%q source_name=%q, want ''/'Kept Emby'", addr, name)
	}
	logs, err := database.ListRequestLogs(RequestLogFilter{Query: "Kept Emby", Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].SourceName != "Kept Emby" {
		t.Fatalf("request_logs lost source_name after watch history clear: logs=%+v err=%v", logs, err)
	}
}

func TestHandleRequestLogsPageOneExposesHasMoreAndNextCursorAndRespectsHiddenSearch(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("page-site", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for i := 0; i < 3; i++ {
		app.db.EnqueueRequestLog(requestLogEvent{
			SiteID:           site.ID,
			SiteName:         site.Name,
			FinalNode:        "主控",
			UserName:         "secret-user",
			ResourceCategory: requestLogCategoryAPI,
			StatusCode:       http.StatusOK,
			ClientIP:         "198.51.100.44",
			Method:           http.MethodGet,
			Path:             fmt.Sprintf("/System/Info/%d", i),
			startedAtMS:      now + int64(i*1000),
		})
	}
	if err := app.db.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	app.handleRequestLogs(rec, httptest.NewRequest(http.MethodGet, "/api/request-logs?limit=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload RequestLogsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Logs) != 2 || !payload.HasMore || payload.NextCursor == "" {
		t.Fatalf("page 1 pagination broken: len=%d has_more=%v next_cursor=%q", len(payload.Logs), payload.HasMore, payload.NextCursor)
	}

	// Hide user and client IP: searching for hidden values must not match rows.
	settings := app.db.currentSystemSettings()
	settings.LogDisplayUser = false
	settings.LogDisplayClientIP = false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if hiddenUserLogs, err := app.db.ListRequestLogs(RequestLogFilter{Query: "secret-user", Limit: 10}); err != nil || len(hiddenUserLogs) != 0 {
		t.Fatalf("hidden user remained searchable: len=%d err=%v", len(hiddenUserLogs), err)
	}
	if hiddenIPLogs, err := app.db.ListRequestLogs(RequestLogFilter{Query: "198.51.100.44", Limit: 10}); err != nil || len(hiddenIPLogs) != 0 {
		t.Fatalf("hidden client_ip remained searchable: len=%d err=%v", len(hiddenIPLogs), err)
	}
}

func TestHandleSystemRestartDefaultPortForHTTPAndHTTPS(t *testing.T) {
	app := newTestApp(t)
	app.restartCh = nil

	// HTTP on port 80 must omit :80.
	if _, _, err := app.db.SaveManagedPanelSettings("panel.example.test", "nodes.example.test", 80, false); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.handleSystemRestart(rec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("http:80 restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["redirect_url"] != "http://panel.example.test" {
		t.Fatalf("http:80 redirect_url = %v, want http://panel.example.test", res["redirect_url"])
	}

	// HTTP on port 443 must include :443.
	if _, _, err := app.db.SaveManagedPanelSettings("panel.example.test", "nodes.example.test", 443, false); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	app.handleSystemRestart(rec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("http:443 restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	res = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["redirect_url"] != "http://panel.example.test:443" {
		t.Fatalf("http:443 redirect_url = %v, want http://panel.example.test:443", res["redirect_url"])
	}
}

func TestWatchHistorySearchEscapesLikeWildcards(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now().UnixMilli()
	ev1 := watchHistoryTestEvent(site.ID, "sess-plain", now, 100)
	ev1.UpstreamItemID = "plain"
	ev1.Title = "Normal Movie"
	ev2 := watchHistoryTestEvent(site.ID, "sess-pct", now+1000, 100)
	ev2.UpstreamItemID = "pct"
	ev2.Title = "100% Pure Action"
	if _, err := database.writeWatchHistoryBatch([]watchHistoryEvent{ev1, ev2}); err != nil {
		t.Fatal(err)
	}
	matches, err := database.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID, Query: "100%"})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].Title != "100% Pure Action" {
		t.Fatalf("wildcard search returned %+v, want only 100%% Pure Action", matches)
	}
}

func TestDynamicCapabilityRejectsInvalidTokenWithoutBlockingHTTP2BodyProbe(t *testing.T) {
	state := newDynamicSiteState(newDynamicRuntime(), dynamicDefaultProfileLimits())
	issuer := &dynamicCapabilityIssuer{
		key:    bytes.Repeat([]byte("k"), 32),
		siteID: 1,
		state:  state,
		policy: dynamicRedirectPolicy{},
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	req := httptest.NewRequest(http.MethodGet, "https://media.example.test"+dynamicRoutePrefix+"not-a-valid-token", pr)
	req.ProtoMajor = 2
	req.ContentLength = 0
	rec := httptest.NewRecorder()

	start := time.Now()
	issuer.serve(rec, req)
	elapsed := time.Since(start)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("invalid token blocked for %v (should fail before 1s HTTP/2 body probe)", elapsed)
	}
}

func TestValidateNodeRequestEventRejectsOversizedSourceName(t *testing.T) {
	err := validateNodeRequestEvent(NodeRequestEvent{
		EventID:      1,
		SiteID:       1,
		Method:       http.MethodGet,
		Path:         "/System/Info",
		StatusCode:   http.StatusOK,
		SourceName:   strings.Repeat("x", requestLogMaxSiteNameBytes+1),
		RecordedAtMS: time.Now().UnixMilli(),
	})
	if err == nil {
		t.Fatal("expected oversized SourceName to be rejected")
	}
}

func TestWebSocketTLSConfigForcesHTTP11ALPN(t *testing.T) {
	cfg := webSocketTLSConfig("origin.example.test")
	if len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != "http/1.1" {
		t.Fatalf("NextProtos = %v, want [http/1.1]", cfg.NextProtos)
	}
	if cfg.ServerName != "origin.example.test" || cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("unexpected TLS config: ServerName=%q MinVersion=%d", cfg.ServerName, cfg.MinVersion)
	}
	if _, err := url.Parse("wss://origin.example.test/socket"); err != nil {
		t.Fatal(err)
	}
}
