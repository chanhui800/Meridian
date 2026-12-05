package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type stopCancelResponseWriter struct {
	http.ResponseWriter
	cancel context.CancelFunc
}

func (writer *stopCancelResponseWriter) WriteHeader(status int) {
	if status >= 200 {
		writer.cancel()
	}
	writer.ResponseWriter.WriteHeader(status)
}

func stopTestHostController(t *testing.T, target string) (*App, *Site, http.Handler) {
	t.Helper()
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "stop-confirm-controller", PublicHost: "stop-confirm.example.test", IngressMode: ingressModeHost,
		TargetURL: target, PlaybackMode: "direct", StreamHosts: "[]", UAMode: passthroughUAMode, WatchHistoryEnabled: true,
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
		t.Fatal("controller proxy handler unavailable")
	}
	return app, site, handler
}

func stopTestRequest(t *testing.T, ctx context.Context, host, path, token string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://"+host+path, strings.NewReader(`{"ItemId":"item-1","PlaySessionId":"session-1","UserId":"user-a","PositionTicks":100,"RunTimeTicks":1000}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Token="%s", Client="Origami", DeviceId="phone-a"`, token))
	return request.WithContext(context.WithValue(request.Context(), publicHostIngressContextKey{}, true))
}

func waitStopTestOutcome(t *testing.T, database *DB, siteID int64, outcome string) WatchHistoryEntry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := database.ListWatchHistory(WatchHistoryFilter{SiteID: siteID})
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 1 && entries[0].ClientStopOutcome == outcome {
			return entries[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("stop outcome never became %q: %+v", outcome, entries)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProxyStopIntentActual204SurvivesClientCancellation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	app, site, handler := stopTestHostController(t, upstream.URL)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "confirm-secret"))
	if response.Code != http.StatusNoContent {
		t.Fatalf("initial playback status=%d", response.Code)
	}
	if entries, err := app.db.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID}); err != nil || len(entries) != 1 {
		t.Fatalf("initial playback count=%d err=%v", len(entries), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response = httptest.NewRecorder()
	handler.ServeHTTP(&stopCancelResponseWriter{ResponseWriter: response, cancel: cancel}, stopTestRequest(t, ctx, site.PublicHost, "/Sessions/Playing/Stopped", "confirm-secret"))
	if ctx.Err() != context.Canceled || response.Code != http.StatusNoContent {
		t.Fatal("test did not cancel the client after the actual origin 204")
	}
	entry := waitStopTestOutcome(t, app.db, site.ID, "confirmed")
	if entry.StoppedAtMS == 0 || entry.ClientStopRequestedAtMS == 0 {
		t.Fatalf("actual origin 204 was discarded because the client canceled: %+v", entry)
	}
	assertStopTestActive(t, app.db, site.ID, time.Now(), 0)
}

func TestProxyStopIntentOriginDenialsKeepPlaybackActive(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if strings.HasSuffix(r.URL.Path, "/Stopped") {
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			app, site, handler := stopTestHostController(t, upstream.URL)
			handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "denial-secret"))
			if entries, err := app.db.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID}); err != nil || len(entries) != 1 {
				t.Fatalf("initial playback count=%d err=%v", len(entries), err)
			}
			handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Stopped", "denial-secret"))
			entry := waitStopTestOutcome(t, app.db, site.ID, "denied")
			if entry.StoppedAtMS != 0 || entry.Completed {
				t.Fatal("rejected stop fabricated successful playback completion")
			}
			assertStopTestActive(t, app.db, site.ID, time.Now(), 1)
		})
	}
}

func TestProxyStopIntentUnmatchedIncomingRequestsKeepActive(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/Stopped") {
			received <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	defer close(release)
	app, site, handler := stopTestHostController(t, upstream.URL)
	handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "original-account-secret"))
	if entries, err := app.db.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID}); err != nil || len(entries) != 1 {
		t.Fatalf("original playback count=%d err=%v", len(entries), err)
	}
	otherSite, err := app.db.CreateSiteRecord(Site{Name: "unmatched-other", ListenPort: freePort(t), PublicHost: "unmatched-other.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pm.StartSite(*otherSite); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(otherSite.ID) })
	otherHandler, _ := app.pm.PublicHostHandler(otherSite.PublicHost)
	for _, tc := range []struct {
		name, token, body string
		otherSite         bool
	}{
		{name: "other account same known session", token: "other-account-secret", body: `{"ItemId":"item-1","PlaySessionId":"session-1"}`},
		{name: "other site same known session", token: "original-account-secret", body: `{"ItemId":"item-1","PlaySessionId":"session-1"}`, otherSite: true},
		{name: "replayed wrong session", token: "original-account-secret", body: `{"ItemId":"item-1","PlaySessionId":"wrong-session"}`},
		{name: "malformed playback body", token: "original-account-secret", body: `{"ItemId":"item-1","PlaySessionId":"session-1","PositionTicks":"invalid"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			targetHandler, host := handler, site.PublicHost
			if tc.otherSite {
				targetHandler, host = otherHandler, otherSite.PublicHost
			}
			request := httptest.NewRequest(http.MethodPost, "https://"+host+"/Sessions/Playing/Stopped", strings.NewReader(tc.body)).WithContext(context.WithValue(ctx, publicHostIngressContextKey{}, true))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Token="%s", Client="Origami", DeviceId="phone-a"`, tc.token))
			done := make(chan struct{})
			go func() {
				targetHandler.ServeHTTP(httptest.NewRecorder(), request)
				close(done)
			}()
			select {
			case <-received:
			case <-time.After(time.Second):
				t.Fatal("origin never consumed the unmatched stop")
			}
			assertStopTestActive(t, app.db, site.ID, time.Now(), 1)
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("unmatched stop did not obey client cancellation")
			}
		})
	}
	var count int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM watch_sessions").Scan(&count); err != nil || count != 1 {
		t.Fatalf("unmatched incoming stops created sessions: count=%d err=%v", count, err)
	}
}

func TestEdgeStopIntentAuthenticatedReportAndACKWithLoggingDisabled(t *testing.T) {
	stopReceived := make(chan struct{})
	releaseStop := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/Stopped") {
			close(stopReceived)
			select {
			case <-releaseStop:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	t.Cleanup(func() { close(releaseStop) })
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "stop-agent", Address: "203.0.113.45", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	// The Agent's local site is ID 1; allocate a different Controller ID so
	// the test catches accidental recomputation of its process-local proof.
	if _, err := app.db.CreateSiteRecord(Site{Name: "other-central-site", ListenPort: freePort(t), PublicHost: "other-central.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL}); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "stop-agent-site", PublicHost: "stop-agent.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", node.ID, site.ID); err != nil {
		t.Fatal(err)
	}
	settings := app.db.currentSystemSettings()
	settings.LogEnabled = false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	if err := runtime.events.initWithRawKey(runtime.stateDir, bytes.Repeat([]byte("s"), 32), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.events.close() })
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "stop-agent-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t), RequestLogPolicy: newAgentRequestLogPolicy(settings),
		Routes: []AgentSiteRoute{{
			SiteID: site.ID, Host: site.PublicHost, TargetURL: upstream.URL, PlaybackMode: "direct", FailoverTargets: "[]", StreamHostsRaw: "[]",
			Site: Site{Name: "stop-agent", TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth, WatchHistoryEnabled: true},
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	bundle.handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "edge-stop-secret"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		bundle.handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, ctx, site.PublicHost, "/Sessions/Playing/Stopped", "edge-stop-secret"))
		close(done)
	}()
	select {
	case <-stopReceived:
	case <-time.After(time.Second):
		t.Fatal("Agent origin never received the stop body")
	}
	deadline := time.Now().Add(time.Second)
	var pendingEvents []NodeRequestEvent
	for {
		pendingEvents = runtime.events.snapshot()
		if len(pendingEvents) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Agent did not spool progress and immediate stop intent: count=%d", len(pendingEvents))
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, event := range pendingEvents {
		if event.Priority != nodeEventPriorityCritical || !event.SkipRequestLog || event.WatchHistory == nil || event.Authorization != "" || event.Query != "" || event.Body != "" || event.WatchHistory.TokenCiphertext != "" {
			t.Fatal("Agent stop did not use the bounded structured critical event chain")
		}
		if event.WatchHistory.ClientIdentityHash == watchHistoryRequestIdentityHash(site.ID, "edge-stop-secret", "phone-a", "Origami") {
			t.Fatal("test did not isolate the Agent's local credential proof from the Controller")
		}
	}
	encoded, err := json.Marshal(pendingEvents)
	if err != nil || strings.Contains(string(encoded), "edge-stop-secret") {
		t.Fatal("Agent report contains a plaintext playback credential")
	}
	report := NodeReport{BootID: "stop-report-session", ReportSessionID: "stop-report-session", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0", Events: pendingEvents}
	result, err := app.db.RecordNodeReportResult(agentToken, report, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != 2 {
		t.Fatalf("authenticated first progress/stop report ACK=%d err=%v", len(result.AcceptedEventUIDs), err)
	}
	entry := waitStopTestOutcome(t, app.db, site.ID, "pending")
	if entry.StoppedAtMS != 0 {
		t.Fatal("Agent pending stop was presented as origin-confirmed")
	}
	assertStopTestActive(t, app.db, site.ID, time.Now(), 0)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Agent stop did not obey client cancellation")
	}
	deadline = time.Now().Add(time.Second)
	var completedEvents []NodeRequestEvent
	for {
		completedEvents = runtime.events.snapshot()
		if len(completedEvents) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Agent did not spool the unconfirmed stop result")
		}
		time.Sleep(5 * time.Millisecond)
	}
	report.Events, report.Sequence = completedEvents, 2
	result, err = app.db.RecordNodeReportResult(agentToken, report, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != 3 {
		t.Fatalf("Agent duplicate/result ACK=%d err=%v", len(result.AcceptedEventUIDs), err)
	}
	entry = waitStopTestOutcome(t, app.db, site.ID, "unconfirmed")
	if entry.StoppedAtMS != 0 {
		t.Fatal("canceled Agent stop fabricated origin confirmation")
	}
	if err := runtime.events.ack(completedEvents); err != nil || runtime.events.depth() != 0 {
		t.Fatalf("accepted critical events were not ACKed: depth=%d err=%v", runtime.events.depth(), err)
	}
	report.Sequence = 3
	if _, err := app.db.RecordNodeReportResult(agentToken, report, time.Now()); err != nil {
		t.Fatal(err)
	}
	var sessionCount, logCount int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM watch_sessions WHERE site_id=?", site.ID).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM request_logs WHERE site_id=?", site.ID).Scan(&logCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 1 || logCount != 0 {
		t.Fatalf("Agent replay/log policy changed playback effects: sessions=%d logs=%d", sessionCount, logCount)
	}
}

func TestEdgeAgentRestartAndRouteReorderKeepSingleActiveSession(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "restart-agent", Address: "203.0.113.46", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	otherSite, err := app.db.CreateSiteRecord(Site{Name: "other-restart-site", ListenPort: freePort(t), PublicHost: "other-restart.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "target-restart-site", PublicHost: "target-restart.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Site{otherSite, site} {
		if _, err := app.db.SaveSiteNodeSchedule(s.ID, true, "fixed", node.ID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", node.ID, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	stateDir := t.TempDir()
	spoolKey := bytes.Repeat([]byte{0x6b}, 32)
	makeRoute := func(s *Site) AgentSiteRoute {
		return AgentSiteRoute{
			SiteID: s.ID, Host: s.PublicHost, TargetURL: upstream.URL, PlaybackMode: "direct", FailoverTargets: "[]", StreamHostsRaw: "[]",
			Site: Site{Name: s.Name, ListenPort: s.ListenPort, TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth, WatchHistoryEnabled: true},
		}
	}

	// Simulate process 1 (before Agent upgrade/restart): target site gets local ID 1.
	runtime1 := &edgeAgentRuntime{stateDir: stateDir}
	if err := runtime1.events.initWithRawKey(stateDir, spoolKey, nil); err != nil {
		t.Fatal(err)
	}
	bundle1, err := buildEdgeProxy(AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "restart-agent-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		RequestLogPolicy: newAgentRequestLogPolicy(SystemSettings{LogEnabled: false, LogLevel: "info"}),
		Routes:           []AgentSiteRoute{makeRoute(site)},
	}, runtime1)
	if err != nil {
		_ = runtime1.events.close()
		t.Fatal(err)
	}
	bundle1.handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "restart-user-token"))
	events1 := runtime1.events.snapshot()
	if len(events1) != 1 || events1[0].WatchHistory == nil {
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatalf("process 1 spooled events=%d, want 1", len(events1))
	}
	firstProof := events1[0].WatchHistory.ClientIdentityHash
	if firstProof == watchHistoryRequestIdentityHash(site.ID, "restart-user-token", "phone-a", "Origami") {
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatal("Agent proof was not isolated from Controller jwtSecret")
	}
	result, err := app.db.RecordNodeReportResult(agentToken, NodeReport{
		BootID: "boot-1", ReportSessionID: "session-1", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0", Events: events1,
	}, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != 1 {
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatalf("process 1 report ACK=%d err=%v", len(result.AcceptedEventUIDs), err)
	}
	if err := runtime1.events.ack(events1); err != nil {
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatal(err)
	}
	bundle1.close()
	if err := runtime1.events.close(); err != nil {
		t.Fatal(err)
	}

	// Simulate process 2 (after Agent upgrade/restart with different ephemeral
	// jwtSecret and shifted local route ID = 2, reusing the same stateDir/spoolKey).
	savedSecret := append([]byte(nil), jwtSecret...)
	jwtSecret = bytes.Repeat([]byte{0x9c}, 32)
	runtime2 := &edgeAgentRuntime{stateDir: stateDir}
	if err := runtime2.events.initWithRawKey(stateDir, spoolKey, nil); err != nil {
		jwtSecret = savedSecret
		t.Fatal(err)
	}
	defer func() { _ = runtime2.events.close() }()
	bundle2, err := buildEdgeProxy(AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "restart-agent-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		RequestLogPolicy: newAgentRequestLogPolicy(SystemSettings{LogEnabled: false, LogLevel: "info"}),
		Routes:           []AgentSiteRoute{makeRoute(otherSite), makeRoute(site)},
	}, runtime2)
	if err != nil {
		jwtSecret = savedSecret
		t.Fatal(err)
	}
	defer bundle2.close()
	// Progress and then Stopped on the restarted Agent.
	bundle2.handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Progress", "restart-user-token"))
	bundle2.handler.ServeHTTP(httptest.NewRecorder(), stopTestRequest(t, t.Context(), site.PublicHost, "/Sessions/Playing/Stopped", "restart-user-token"))
	// Restore Controller's stable jwtSecret before Controller ingests the report.
	jwtSecret = savedSecret

	deadline := time.Now().Add(time.Second)
	var events2 []NodeRequestEvent
	for {
		events2 = runtime2.events.snapshot()
		if len(events2) >= 2 {
			hasConfirmed := false
			for _, ev := range events2 {
				if ev.WatchHistory != nil && ev.WatchHistory.ClientStopOutcome == "confirmed" {
					hasConfirmed = true
					break
				}
			}
			if hasConfirmed {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarted Agent did not spool progress + confirmed stop: count=%d", len(events2))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if events2[0].WatchHistory.ClientIdentityHash != firstProof {
		t.Fatal("Agent restart or route reordering changed ClientIdentityHash")
	}
	result, err = app.db.RecordNodeReportResult(agentToken, NodeReport{
		BootID: "boot-1", ReportSessionID: "session-2", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0", Events: events2,
	}, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != len(events2) {
		t.Fatalf("process 2 report ACK=%d/%d err=%v", len(result.AcceptedEventUIDs), len(events2), err)
	}
	var sessionCount int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM watch_sessions WHERE site_id=?", site.ID).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 1 {
		t.Fatalf("Agent restart created duplicate watch_sessions rows: count=%d, want 1", sessionCount)
	}
	entry := waitStopTestOutcome(t, app.db, site.ID, "confirmed")
	if entry.StoppedAtMS == 0 {
		t.Fatalf("confirmed stop after Agent restart did not set stopped_at_ms: %+v", entry)
	}
	assertStopTestActive(t, app.db, site.ID, time.Now(), 0)
}

func TestEdgeFallbackSessionWithoutPlaySessionIDSurvivesRestartAndHotApply(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	app := newTestApp(t)
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "fallback-agent", Address: "203.0.113.47", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	otherSite, err := app.db.CreateSiteRecord(Site{Name: "fallback-other", ListenPort: freePort(t), PublicHost: "fallback-other.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "fallback-target", PublicHost: "fallback-target.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Site{otherSite, site} {
		if _, err := app.db.SaveSiteNodeSchedule(s.ID, true, "fixed", node.ID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", node.ID, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	makeFallbackReq := func(path string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "https://"+site.PublicHost+path, strings.NewReader(`{"ItemId":"fallback-item","UserId":"user-a","PositionTicks":100,"RunTimeTicks":1000}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Token="fallback-secret", Client="Origami", DeviceId="phone-a"`)
		return req.WithContext(context.WithValue(req.Context(), publicHostIngressContextKey{}, true))
	}
	makeRoute := func(s *Site) AgentSiteRoute {
		return AgentSiteRoute{
			SiteID: s.ID, Host: s.PublicHost, TargetURL: upstream.URL, PlaybackMode: "direct", FailoverTargets: "[]", StreamHostsRaw: "[]",
			Site: Site{Name: s.Name, ListenPort: s.ListenPort, TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth, WatchHistoryEnabled: true},
		}
	}

	stateDir := t.TempDir()
	spoolKey := bytes.Repeat([]byte{0x4a}, 32)
	runtime1 := &edgeAgentRuntime{stateDir: stateDir}
	if err := runtime1.events.initWithRawKey(stateDir, spoolKey, nil); err != nil {
		t.Fatal(err)
	}
	bundle1, err := buildEdgeProxy(AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "fallback-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		RequestLogPolicy: newAgentRequestLogPolicy(SystemSettings{LogEnabled: false, LogLevel: "info"}),
		Routes:           []AgentSiteRoute{makeRoute(site)},
	}, runtime1)
	if err != nil {
		_ = runtime1.events.close()
		t.Fatal(err)
	}
	runtime1.bundle = bundle1
	bundle1.handler.ServeHTTP(httptest.NewRecorder(), makeFallbackReq("/Sessions/Playing/Progress"))

	// Hot apply shifts route order (local ID 1 -> 2) and must copy stop state so
	// an immediate /Stopped without another /Progress is still accepted.
	bundle2, err := buildEdgeProxy(AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "fallback-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		RequestLogPolicy: newAgentRequestLogPolicy(SystemSettings{LogEnabled: false, LogLevel: "info"}),
		Routes:           []AgentSiteRoute{makeRoute(otherSite), makeRoute(site)},
	}, runtime1)
	if err != nil {
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatal(err)
	}
	bundle2.handler.ServeHTTP(httptest.NewRecorder(), makeFallbackReq("/Sessions/Playing/Stopped"))

	deadline := time.Now().Add(time.Second)
	var events []NodeRequestEvent
	for {
		events = runtime1.events.snapshot()
		hasConfirmed := false
		for _, ev := range events {
			if ev.WatchHistory != nil && ev.WatchHistory.ClientStopOutcome == "confirmed" {
				hasConfirmed = true
				break
			}
		}
		if hasConfirmed {
			break
		}
		if time.Now().After(deadline) {
			bundle2.close()
			bundle1.close()
			_ = runtime1.events.close()
			t.Fatalf("hot-applied Agent did not spool confirmed stop: count=%d", len(events))
		}
		time.Sleep(5 * time.Millisecond)
	}
	firstHash := events[0].WatchHistory.SessionHash
	for i, ev := range events {
		if ev.WatchHistory == nil || ev.WatchHistory.SessionHash != firstHash {
			bundle2.close()
			bundle1.close()
			_ = runtime1.events.close()
			t.Fatalf("fallback SessionHash drifted at event %d across hot apply", i)
		}
	}
	result, err := app.db.RecordNodeReportResult(agentToken, NodeReport{
		BootID: "boot-fb", ReportSessionID: "session-fb", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0", Events: events,
	}, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != len(events) {
		bundle2.close()
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatalf("fallback report ACK=%d/%d err=%v", len(result.AcceptedEventUIDs), len(events), err)
	}
	if err := runtime1.events.ack(events); err != nil {
		bundle2.close()
		bundle1.close()
		_ = runtime1.events.close()
		t.Fatal(err)
	}
	bundle2.close()
	bundle1.close()
	if err := runtime1.events.close(); err != nil {
		t.Fatal(err)
	}
	// Also verify a full process restart with a rotated ephemeral jwtSecret keeps
	// the exact same fallback SessionHash and merges into the single session row.
	savedSecret := append([]byte(nil), jwtSecret...)
	jwtSecret = bytes.Repeat([]byte{0x5e}, 32)
	runtime2 := &edgeAgentRuntime{stateDir: stateDir}
	if err := runtime2.events.initWithRawKey(stateDir, spoolKey, nil); err != nil {
		jwtSecret = savedSecret
		t.Fatal(err)
	}
	defer func() { _ = runtime2.events.close() }()
	bundle3, err := buildEdgeProxy(AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "fallback-guid", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		RequestLogPolicy: newAgentRequestLogPolicy(SystemSettings{LogEnabled: false, LogLevel: "info"}),
		Routes:           []AgentSiteRoute{makeRoute(otherSite), makeRoute(site)},
	}, runtime2)
	if err != nil {
		jwtSecret = savedSecret
		t.Fatal(err)
	}
	defer bundle3.close()
	bundle3.handler.ServeHTTP(httptest.NewRecorder(), makeFallbackReq("/Sessions/Playing/Progress"))
	bundle3.handler.ServeHTTP(httptest.NewRecorder(), makeFallbackReq("/Sessions/Playing/Stopped"))
	jwtSecret = savedSecret
	deadline = time.Now().Add(time.Second)
	var restartEvents []NodeRequestEvent
	for {
		restartEvents = runtime2.events.snapshot()
		hasConfirmed := false
		for _, ev := range restartEvents {
			if ev.WatchHistory != nil && ev.WatchHistory.ClientStopOutcome == "confirmed" {
				hasConfirmed = true
				break
			}
		}
		if hasConfirmed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarted fallback Agent did not spool confirmed stop: count=%d", len(restartEvents))
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i, ev := range restartEvents {
		if ev.WatchHistory == nil || ev.WatchHistory.SessionHash != firstHash {
			t.Fatalf("fallback SessionHash drifted at event %d across Agent restart", i)
		}
	}
	result, err = app.db.RecordNodeReportResult(agentToken, NodeReport{
		BootID: "boot-fb", ReportSessionID: "session-fb-2", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0", Events: restartEvents,
	}, time.Now())
	if err != nil || len(result.AcceptedEventUIDs) != len(restartEvents) {
		t.Fatalf("restarted fallback report ACK=%d/%d err=%v", len(result.AcceptedEventUIDs), len(restartEvents), err)
	}
	var sessionCount int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM watch_sessions WHERE site_id=?", site.ID).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 1 {
		t.Fatalf("fallback session hot apply/restart created duplicate rows: count=%d", sessionCount)
	}
	assertStopTestActive(t, app.db, site.ID, time.Now(), 0)
}

func TestControllerCanonicalizesPlaySessionHashAcrossNodesAndDirect(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	app := newTestApp(t)
	now := time.Now()
	node1, enroll1, err := app.db.CreateControlNode(NodeCreateInput{Name: "node-1", Address: "203.0.113.51", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token1, err := app.db.EnrollControlNode(enroll1, now)
	if err != nil {
		t.Fatal(err)
	}
	node2, enroll2, err := app.db.CreateControlNode(NodeCreateInput{Name: "node-2", Address: "203.0.113.52", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token2, err := app.db.EnrollControlNode(enroll2, now)
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "failover-site", PublicHost: "failover.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, WatchHistoryEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node1.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", node1.ID, site.ID); err != nil {
		t.Fatal(err)
	}

	// Also pre-seed a legacy active row produced by an older Agent binary
	// (different session_hash, same site_id + media_item_id + play_session_id)
	// to verify upgrading an Agent mid-playback collapses the legacy row instead
	// of leaving two concurrent active sessions.
	baseMS := now.Add(-10 * time.Second).UnixMilli()
	legacyHash := strings.Repeat("f", 64)
	if _, err := app.db.writeWatchHistoryBatch([]watchHistoryEvent{{
		SiteID: site.ID, SessionHash: legacyHash, UpstreamItemID: "item-shared",
		EventType: "progress", ObservedAtMS: baseMS - 5000, PositionTicks: 50, RunTimeTicks: 1000,
		UserID: "user-1", UserName: "alice", DeviceID: "dev-1", ClientName: "Emby", PlaySessionID: "shared-play-session",
		ClientIdentityHash: strings.Repeat("9", 64), ResponseStatusCode: http.StatusNoContent,
	}}); err != nil {
		t.Fatal(err)
	}

	// Simulate an older Agent (different arbitrary SessionHash) on node1 and a
	// second Agent on node2 reporting the exact same PlaySessionId.
	ev1 := watchHistoryEvent{
		SiteID: site.ID, SessionHash: strings.Repeat("1", 64), UpstreamItemID: "item-shared",
		EventType: "progress", ObservedAtMS: baseMS, PositionTicks: 100, RunTimeTicks: 1000,
		UserID: "user-1", UserName: "alice", DeviceID: "dev-1", ClientName: "Emby", PlaySessionID: "shared-play-session",
		ClientIdentityHash: strings.Repeat("a", 64), ResponseStatusCode: http.StatusNoContent,
	}
	ev2 := ev1
	ev2.SessionHash = strings.Repeat("2", 64)
	ev2.ObservedAtMS = baseMS + 5000
	ev2.PositionTicks = 200
	ev2.ClientIdentityHash = strings.Repeat("b", 64)

	if _, err := app.db.RecordNodeReportResult(token1, NodeReport{
		BootID: "b1", ReportSessionID: "s1", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0",
		Events: []NodeRequestEvent{{
			EventID: 1, EventUID: strings.Repeat("d", 32), SiteID: site.ID, Host: site.PublicHost,
			Method: http.MethodPost, Path: "/Sessions/Playing/Progress", StatusCode: http.StatusNoContent,
			RecordedAtMS: ev1.ObservedAtMS, ResourceCategory: requestLogCategoryPlaybackSync,
			Priority: nodeEventPriorityCritical, SkipRequestLog: true, WatchHistory: &ev1,
		}},
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", node2.ID, site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReportResult(token2, NodeReport{
		BootID: "b2", ReportSessionID: "s2", CounterEpoch: "kernel:eth0", Sequence: 1, InterfaceName: "eth0",
		Events: []NodeRequestEvent{{
			EventID: 1, EventUID: strings.Repeat("e", 32), SiteID: site.ID, Host: site.PublicHost,
			Method: http.MethodPost, Path: "/Sessions/Playing/Progress", StatusCode: http.StatusNoContent,
			RecordedAtMS: ev2.ObservedAtMS, ResourceCategory: requestLogCategoryPlaybackSync,
			Priority: nodeEventPriorityCritical, SkipRequestLog: true, WatchHistory: &ev2,
		}},
	}, now); err != nil {
		t.Fatal(err)
	}

	var sessionCount int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM watch_sessions WHERE site_id=?", site.ID).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 1 {
		t.Fatalf("same PlaySessionId across two Agents created %d sessions, want 1", sessionCount)
	}
	entries, err := app.db.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID})
	if err != nil || len(entries) != 1 || entries[0].PositionTicks != 200 || entries[0].StartedAtMS != baseMS-5000 {
		t.Fatalf("unexpected canonicalized session entries=%+v err=%v", entries, err)
	}
}
