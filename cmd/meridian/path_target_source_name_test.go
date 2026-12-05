package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsEmbySystemInfoPath(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/System/Info", true},
		{http.MethodGet, "/System/Info/Public", true},
		{http.MethodGet, "/emby/System/Info", true},
		{http.MethodGet, "/emby/System/Info/Public", true},
		{http.MethodGet, "/tenant/emby/System/Info/Public/", true},
		{http.MethodPost, "/emby/System/Info/Public", false},
		{http.MethodGet, "/emby/System/Ping", false},
		{http.MethodGet, "/emby/Items/123", false},
	} {
		if got := isEmbySystemInfoPath(tc.method, tc.path); got != tc.want {
			t.Fatalf("isEmbySystemInfoPath(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestCapturePathTargetSourceNameUpdatesWatchHistoryAndRequestLogs(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now()

	// 1. Plain JSON GET /emby/System/Info/Public on path-target A.
	reqA := watchHistorySourceAddressTestRequest(t, "https://origin-a.example", "/emby/System/Info/Public")
	reqA.Method = http.MethodGet
	respA := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       io.NopCloser(bytes.NewBufferString(`{"ServerName":"Nebula Emby","Version":"4.8.10"}`)),
		Request:    reqA,
	}
	capturePathTargetSourceName(respA, database, site.ID)
	if _, err := io.ReadAll(respA.Body); err != nil {
		t.Fatal(err)
	}
	_ = respA.Body.Close()

	// 2. Gzip-encoded GET /tenant/emby/System/Info on path-target B.
	var gzBuf bytes.Buffer
	gzWriter := gzip.NewWriter(&gzBuf)
	_, _ = gzWriter.Write([]byte(`{"ServerName":"Aurora Media"}`))
	_ = gzWriter.Close()
	reqB := watchHistorySourceAddressTestRequest(t, "https://origin-b.example:8920", "/tenant/emby/System/Info")
	reqB.Method = http.MethodGet
	respB := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":     []string{"application/json"},
			"Content-Encoding": []string{"gzip"},
		},
		Body:    io.NopCloser(bytes.NewReader(gzBuf.Bytes())),
		Request: reqB,
	}
	capturePathTargetSourceName(respB, database, site.ID)
	if _, err := io.ReadAll(respB.Body); err != nil {
		t.Fatal(err)
	}
	_ = respB.Body.Close()

	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Write path-target and fixed-upstream watch history events.
	evA := watchHistorySourceAddressTestEvent(t, site.ID, "https://origin-a.example", "/emby", "item-a", now)
	evB := watchHistorySourceAddressTestEvent(t, site.ID, "https://origin-b.example:8920", "/tenant/emby", "item-b", now.Add(time.Millisecond))
	evFixed := watchHistoryTestEvent(site.ID, "fixed-sess", now.Add(2*time.Millisecond).UnixMilli(), 100)
	evFixed.UpstreamItemID = "fixed-item"
	if skipped, err := database.writeWatchHistoryBatch([]watchHistoryEvent{evA, evB, evFixed}); err != nil || skipped != 0 {
		t.Fatalf("writeWatchHistoryBatch skipped=%d err=%v", skipped, err)
	}

	for _, list := range []func(WatchHistoryFilter) ([]WatchHistoryEntry, error){database.ListWatchHistory, database.ListActiveWatchHistory} {
		entries, err := list(WatchHistoryFilter{SiteID: site.ID})
		if err != nil || len(entries) != 3 {
			t.Fatalf("entries=%d err=%v, want 3", len(entries), err)
		}
		gotNames := make(map[string]string)
		for _, entry := range entries {
			gotNames[entry.UpstreamItemID] = entry.SourceName
		}
		if gotNames["item-a"] != "Nebula Emby" {
			t.Fatalf("item-a source_name=%q, want Nebula Emby", gotNames["item-a"])
		}
		if gotNames["item-b"] != "Aurora Media" {
			t.Fatalf("item-b source_name=%q, want Aurora Media", gotNames["item-b"])
		}
		if gotNames["fixed-item"] != "" {
			t.Fatalf("fixed-item source_name=%q, want empty", gotNames["fixed-item"])
		}
	}

	// Query watch history by detected source_name.
	filteredHistory, err := database.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID, Query: "Nebula"})
	if err != nil || len(filteredHistory) != 1 || filteredHistory[0].SourceName != "Nebula Emby" {
		t.Fatalf("filteredHistory=%#v err=%v", filteredHistory, err)
	}

	// Request logs inherit resolved source_name and support searching by it.
	database.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		SourceKey:        evA.SourceKey,
		FinalNode:        "主控",
		ResourceCategory: requestLogCategoryPlayback,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.10",
		BackendAddress:   "https://origin-a.example:443",
		Method:           http.MethodPost,
		Path:             "/emby/Items/item-a/PlaybackInfo",
	})
	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	logs, err := database.ListRequestLogs(RequestLogFilter{Query: "Nebula", Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].SourceName != "Nebula Emby" {
		t.Fatalf("logs=%#v err=%v", logs, err)
	}
}

func TestPathTargetSourceNameAgentSyncAndLegacyStrip(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now()

	event := watchHistorySourceAddressTestEvent(t, site.ID, "https://edge-origin.example", "/emby", "edge-item", now)
	nodeEvent := NodeRequestEvent{
		SiteID:           site.ID,
		SourceKey:        event.SourceKey,
		SourceName:       "Edge Emby Site",
		ResourceCategory: requestLogCategoryMetadata,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.20",
		BackendAddress:   "https://edge-origin.example:443",
		Method:           http.MethodGet,
		Path:             "/emby/System/Info/Public",
		RecordedAtMS:     now.UnixMilli(),
		WatchHistory:     &event,
	}
	if err := database.processNodeEventFromSource(nodeEvent, 5); err != nil {
		t.Fatalf("processNodeEventFromSource: %v", err)
	}
	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	// Also verify recordNodeRequestEventTx persists source_name into request_logs.
	tx, err := database.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	logEvent := nodeEvent
	logEvent.ResourceCategory = requestLogCategoryPlayback
	logEvent.Path = "/emby/Items/edge-item/PlaybackInfo"
	if err := database.recordNodeRequestEventTx(tx, 5, logEvent, nil); err != nil {
		_ = tx.Rollback()
		t.Fatalf("recordNodeRequestEventTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	entries, err := database.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID})
	if err != nil || len(entries) != 1 || entries[0].SourceName != "Edge Emby Site" {
		t.Fatalf("watch history entries=%#v err=%v", entries, err)
	}
	logs, err := database.ListRequestLogs(RequestLogFilter{Query: "Edge Emby", Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].SourceName != "Edge Emby Site" {
		t.Fatalf("request logs=%#v err=%v", logs, err)
	}

	stripped, changed := edgeReportWithoutProtocols(NodeReport{Events: []NodeRequestEvent{nodeEvent}})
	if !changed || len(stripped.Events) != 1 || stripped.Events[0].SourceName != "" {
		t.Fatalf("legacy stripped report retained source_name (changed=%v): %#v", changed, stripped.Events)
	}
}

func TestCapturePathTargetSourceNameCrossMountAndContentTypeResilience(t *testing.T) {
	database := openWatchHistoryTestDB(t)
	site := createWatchHistoryTestSite(t, database, true)
	now := time.Now()

	// Upstream sends text/plain JSON with UTF-8 BOM on root /System/Info/Public.
	req := watchHistorySourceAddressTestRequest(t, "https://cross-mount.example", "/System/Info/Public")
	req.Method = http.MethodGet
	bomPayload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"ServerName":"CrossMount Emby"}`)...)
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		ContentLength: int64(len(bomPayload)),
		Body:          io.NopCloser(bytes.NewReader(bomPayload)),
		Request:       req,
	}
	if err := capturePathTargetSourceName(resp, database, site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}

	// Playback and logs arrive under /emby mount (different source_key from root "").
	evEmby := watchHistorySourceAddressTestEvent(t, site.ID, "https://cross-mount.example", "/emby", "item-cm", now)
	if skipped, err := database.writeWatchHistoryBatch([]watchHistoryEvent{evEmby}); err != nil || skipped != 0 {
		t.Fatalf("writeWatchHistoryBatch skipped=%d err=%v", skipped, err)
	}
	entries, err := database.ListWatchHistory(WatchHistoryFilter{SiteID: site.ID, Query: "CrossMount"})
	if err != nil || len(entries) != 1 || entries[0].SourceName != "CrossMount Emby" {
		t.Fatalf("cross-mount watch history=%#v err=%v", entries, err)
	}

	// Request logs written earlier with empty source_name still resolve via backend_address cache.
	database.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		SourceKey:        "",
		FinalNode:        "主控",
		ResourceCategory: requestLogCategoryPlayback,
		StatusCode:       http.StatusOK,
		ClientIP:         "198.51.100.30",
		BackendAddress:   "https://cross-mount.example:443",
		Method:           http.MethodPost,
		Path:             "/emby/Items/item-cm/PlaybackInfo",
	})
	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	logs, err := database.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].SourceName != "CrossMount Emby" {
		t.Fatalf("cross-mount request logs=%#v err=%v", logs, err)
	}
}

func TestPathTargetSourceNameBackgroundLookupAndConditionalStrip(t *testing.T) {
	prevLookup := pathTargetSourceNameLookupEnabled.Swap(true)
	t.Cleanup(func() { pathTargetSourceNameLookupEnabled.Store(prevLookup) })

	var publicProbes atomic.Int32
	var receivedAuthOnProbe atomic.Bool
	var sawConditionalOnSystemInfo atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/u1/Items/Latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/emby/System/Info/Public":
			publicProbes.Add(1)
			if r.Header.Get("X-Emby-Token") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				receivedAuthOnProbe.Store(true)
			}
			if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
				sawConditionalOnSystemInfo.Store(true)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ServerName":"Background Probed Emby"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	database := openWatchHistoryTestDB(t)
	settings := database.currentSystemSettings()
	settings.LogWriteMetadata = true
	if err := database.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	site, err := database.CreateSiteRecord(Site{
		Name:         "Generic Proxy",
		UpstreamMode: upstreamModePathTarget,
		IngressMode:  ingressModeHost,
		PublicHost:   "generic.example.test",
		UAMode:       passthroughUAMode,
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pm := NewProxyManager(database, nil)
	pm.SetHostOnlyIngressSafe(true)
	upstreamPort := strconv.Itoa(upstream.Listener.Addr().(*net.TCPAddr).Port)
	pm.dynamicRuntime.resolver = pathTargetResolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "path-target.test" {
			return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
		}
		return nil, nil
	})
	pm.pathTargetDialer = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	if err := pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.StopSite(site.ID) }()
	handler, ok := pm.PublicHostHandler("generic.example.test")
	if !ok || handler == nil {
		t.Fatal("missing host handler")
	}

	publicAuthority := "http://path-target.test:" + upstreamPort
	targetPrefix := "/_proxy/v1/http/path-target.test:" + upstreamPort

	// 1. Client skips /System/Info entirely and hits /emby/Users/u1/Items/Latest with credentials.
	req := httptest.NewRequest(http.MethodGet, "http://generic.example.test"+targetPrefix+"/emby/Users/u1/Items/Latest", nil)
	req.Host = "generic.example.test"
	req.Header.Set("X-Emby-Token", "secret-client-token")
	req.Header.Set("Cookie", "sid=secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("items status=%d body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	var resolved string
	for time.Now().Before(deadline) {
		resolved = database.resolvePathTargetSourceName(site.ID, "", publicAuthority)
		if resolved != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if resolved != "Background Probed Emby" {
		t.Fatalf("resolved source name=%q, want Background Probed Emby (probes=%d)", resolved, publicProbes.Load())
	}
	if receivedAuthOnProbe.Load() {
		t.Fatal("background /System/Info/Public probe leaked client credentials")
	}

	// 2. Verify conditional headers are stripped on /System/Info/Public when source name is unknown.
	database.sourceNames.deleteSite(site.ID)
	sysReq := httptest.NewRequest(http.MethodGet, "http://generic.example.test"+targetPrefix+"/emby/System/Info/Public", nil)
	sysReq.Host = "generic.example.test"
	sysReq.Header.Set("If-None-Match", `"etag-cached"`)
	sysReq.Header.Set("If-Modified-Since", "Mon, 01 Jan 2024 00:00:00 GMT")
	sysRec := httptest.NewRecorder()
	handler.ServeHTTP(sysRec, sysReq)
	if sysRec.Code != http.StatusOK {
		t.Fatalf("system info status=%d, want 200 (conditional stripped)", sysRec.Code)
	}
	if sawConditionalOnSystemInfo.Load() {
		t.Fatal("If-None-Match / If-Modified-Since should be stripped when source name is unknown")
	}
	if err := database.flushDynamicObservations(); err != nil {
		t.Fatal(err)
	}
	logs, err := database.ListRequestLogs(RequestLogFilter{Query: "Background Probed Emby", Limit: 10})
	if err != nil || len(logs) == 0 {
		t.Fatalf("expected logs with Background Probed Emby, got=%#v err=%v", logs, err)
	}
}
