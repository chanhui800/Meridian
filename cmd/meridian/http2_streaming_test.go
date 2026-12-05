package main

import (
	"bufio"
	"bytes"
	"context"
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

func newHTTP2StreamingSite(t *testing.T, origin http.Handler, speedLimit int, quota int64, connections *atomic.Int32) (*App, Site, *ProxyInstance, *httptest.Server, *http.Client) {
	t.Helper()
	upstream := httptest.NewServer(origin)
	t.Cleanup(upstream.Close)
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "http2-streaming", PublicHost: "stream.example.test", IngressMode: ingressModeHost,
		TargetURL: upstream.URL, PlaybackMode: "direct", UAMode: "passthrough", StreamHosts: "[]",
		SpeedLimit: speedLimit, TrafficQuota: quota,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })
	app.pm.mu.RLock()
	instance := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()
	proxy := httptest.NewUnstartedServer(instance.handler)
	proxy.EnableHTTP2 = true
	if connections != nil {
		proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		}
	}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	client := http2TestProtocolClient(t, proxy.TLS.Certificates[0], true)
	return app, *site, instance, proxy, client
}

func TestHTTP2MultiplexedRangesUseOneConnectionAndActualMetering(t *testing.T) {
	const streams = 4
	const rangeBytes = 8192
	payload := make([]byte, streams*rangeBytes)
	for index := range payload {
		payload[index] = byte(index % 251)
	}
	arrived := make(chan struct{}, streams)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var connections atomic.Int32
	app, site, instance, proxy, client := newHTTP2StreamingSite(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/System/HTTP2Warm" {
			writer.Header().Set("Content-Length", "0")
			return
		}
		select {
		case arrived <- struct{}{}:
		case <-request.Context().Done():
			return
		}
		select {
		case <-release:
		case <-request.Context().Done():
			return
		}
		http.ServeContent(writer, request, "sample.mp4", time.Time{}, bytes.NewReader(payload))
	}), 0, 0, &connections)
	warm, err := client.Get(proxy.URL + "/System/HTTP2Warm")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, warm.Body)
	_ = warm.Body.Close()
	if warm.ProtoMajor != 2 {
		t.Fatalf("warm protocol=%s", warm.Proto)
	}
	errors := make(chan error, streams)
	for index := range streams {
		go func() {
			path := fmt.Sprintf("/Videos/range-%d/stream", index)
			request, err := http.NewRequest(http.MethodGet, proxy.URL+path, nil)
			if err != nil {
				errors <- err
				return
			}
			start, end := index*rangeBytes, (index+1)*rangeBytes-1
			request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			response, err := client.Do(request)
			if err != nil {
				errors <- err
				return
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			wantRange := fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload))
			if readErr != nil || response.ProtoMajor != 2 || response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Range") != wantRange || !bytes.Equal(body, payload[start:end+1]) {
				errors <- fmt.Errorf("range %d status=%d proto=%s content-range=%q bytes=%d err=%v", index, response.StatusCode, response.Proto, response.Header.Get("Content-Range"), len(body), readErr)
				return
			}
			errors <- nil
		}()
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for range streams {
		select {
		case <-arrived:
		case <-deadline.C:
			t.Fatal("upstream requests did not overlap on the HTTP/2 connection")
		}
	}
	releaseOnce.Do(func() { close(release) })
	for range streams {
		if err := <-errors; err != nil {
			t.Error(err)
		}
	}
	if connections.Load() != 1 {
		t.Fatalf("multiplexed ranges opened %d incoming connections, want 1", connections.Load())
	}
	if written := instance.trafficCumulativeOut().Load(); written != streams*rangeBytes {
		t.Fatalf("actual cumulative bytes=%d want=%d", written, streams*rangeBytes)
	}
	for index := range streams {
		entry := waitRequestDiagnosticsLog(t, app, site.ID, fmt.Sprintf("/Videos/range-%d/stream", index))
		if entry.ResponseStatusCode != http.StatusPartialContent || entry.BodyBytesWritten == nil || *entry.BodyBytesWritten != rangeBytes || entry.ClientProtocol != "HTTP/2.0" || entry.UpstreamProtocol != "HTTP/1.1" {
			t.Fatalf("range %d actual diagnostics=%+v", index, entry.RequestDiagnostics)
		}
	}
}

func TestHTTP2RangeRateLimitAndQuotaWritersPreserveAccounting(t *testing.T) {
	payload := bytes.Repeat([]byte("rate-data"), 16384)
	app, site, instance, proxy, client := newHTTP2StreamingSite(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.ServeContent(writer, request, "sample.mp4", time.Time{}, bytes.NewReader(payload))
	}), 1, 100<<20, nil)
	request, err := http.NewRequest(http.MethodGet, proxy.URL+"/Videos/rate/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Range", "bytes=0-65535")
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	elapsed := time.Since(started)
	if readErr != nil || response.ProtoMajor != 2 || response.StatusCode != http.StatusPartialContent || !bytes.Equal(body, payload[:65536]) || response.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-65535/%d", len(payload)) {
		t.Fatalf("limited range status=%d proto=%s bytes=%d err=%v", response.StatusCode, response.Proto, len(body), readErr)
	}
	if elapsed < 350*time.Millisecond {
		t.Fatalf("1 Mbps limit transferred 65536 bytes in %s", elapsed)
	}
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/Videos/rate/stream")
	if instance.trafficCumulativeOut().Load() != int64(len(body)) || entry.BodyBytesWritten == nil || *entry.BodyBytesWritten != int64(len(body)) || entry.TerminationReason != "completed" {
		t.Fatalf("actual rate/quota writer accounting bytes=%d diagnostics=%+v", instance.trafficCumulativeOut().Load(), entry.RequestDiagnostics)
	}
}

type http2ZeroReader struct{}

func (http2ZeroReader) Read(payload []byte) (int, error) {
	clear(payload)
	return len(payload), nil
}

func TestHTTP2QuotaInterruptsStreamingAndRejectsLaterRequests(t *testing.T) {
	const totalBytes = 2 * quotaCheckBytes
	originFinished := make(chan struct{})
	var finishedOnce sync.Once
	var originRequests atomic.Int32
	app, site, instance, proxy, client := newHTTP2StreamingSite(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		originRequests.Add(1)
		defer finishedOnce.Do(func() { close(originFinished) })
		writer.Header().Set("Content-Type", "video/mp4")
		writer.Header().Set("Content-Length", fmt.Sprint(totalBytes))
		_, _ = io.CopyN(writer, http2ZeroReader{}, totalBytes)
	}), 0, 1<<20, nil)
	response, err := client.Get(proxy.URL + "/Videos/quota/stream")
	if err != nil {
		t.Fatal(err)
	}
	received, readErr := io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusOK || readErr == nil || received <= 0 || received >= totalBytes {
		t.Fatalf("quota stream status=%d proto=%s bytes=%d err=%v", response.StatusCode, response.Proto, received, readErr)
	}
	select {
	case <-originFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("quota interruption did not stop the upstream transfer")
	}
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/Videos/quota/stream")
	if entry.TerminationReason == "completed" || entry.BodyBytesWritten == nil || *entry.BodyBytesWritten != instance.trafficCumulativeOut().Load() || *entry.BodyBytesWritten < received || *entry.BodyBytesWritten >= totalBytes {
		t.Fatalf("quota interruption accounting received=%d cumulative=%d diagnostics=%+v", received, instance.trafficCumulativeOut().Load(), entry.RequestDiagnostics)
	}
	rejected, err := client.Get(proxy.URL + "/Videos/quota-after/stream")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, rejected.Body)
	_ = rejected.Body.Close()
	if rejected.ProtoMajor != 2 || rejected.StatusCode != http.StatusForbidden || originRequests.Load() != 1 {
		t.Fatalf("post-quota status=%d proto=%s origin requests=%d", rejected.StatusCode, rejected.Proto, originRequests.Load())
	}
}

func TestHTTP2StreamCancellationReleasesUpstreamAndRequestSlot(t *testing.T) {
	originCanceled := make(chan struct{})
	app, site, instance, proxy, client := newHTTP2StreamingSite(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/System/Info/Public" {
			_, _ = io.WriteString(writer, "alive")
			return
		}
		writer.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(writer, "initial-stream-data")
		if err := http.NewResponseController(writer).Flush(); err != nil {
			return
		}
		<-request.Context().Done()
		close(originCanceled)
	}), 0, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL+"/Videos/cancel/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	initial := make([]byte, len("initial-stream-data"))
	if _, err := io.ReadFull(response.Body, initial); err != nil || string(initial) != "initial-stream-data" || response.ProtoMajor != 2 {
		t.Fatalf("initial streaming proto=%s body=%q err=%v", response.Proto, initial, err)
	}
	cancel()
	_ = response.Body.Close()
	select {
	case <-originCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP/2 stream cancellation did not reach upstream")
	}
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/Videos/cancel/stream")
	if entry.TerminationReason != "client_canceled" || entry.StatusCode != clientClosedRequestStatus || entry.BodyBytesWritten == nil || *entry.BodyBytesWritten != int64(len(initial)) {
		t.Fatalf("canceled stream diagnostics=%+v status=%d", entry.RequestDiagnostics, entry.StatusCode)
	}
	active := 1
	deadline := time.Now().Add(3 * time.Second)
	for active != 0 && time.Now().Before(deadline) {
		instance.lifecycleMu.Lock()
		active = len(instance.activeHTTP)
		instance.lifecycleMu.Unlock()
		if active != 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if active != 0 {
		t.Fatalf("canceled HTTP/2 stream retained %d active request slots", active)
	}
	check, err := client.Get(proxy.URL + "/System/Info/Public")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(check.Body)
	_ = check.Body.Close()
	if readErr != nil || check.ProtoMajor != 2 || check.StatusCode != http.StatusOK || string(body) != "alive" {
		t.Fatalf("remaining HTTP/2 connection status=%d proto=%s body=%q err=%v", check.StatusCode, check.Proto, body, readErr)
	}
}

func TestHTTP2DashboardSSEFlushesBeforeCompletionAndReleasesSlot(t *testing.T) {
	app := newTestApp(t)
	userID, err := app.db.CreateInitialUser("sse-test", "synthetic-test-password")
	if err != nil {
		t.Fatal(err)
	}
	token, err := generateTokenWithVersion(userID, "sse-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	handlerFinished := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/events", app.authMiddleware(func(writer http.ResponseWriter, request *http.Request) {
		defer close(handlerFinished)
		app.handleSSE(writer, request)
	}))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := http2TestProtocolClient(t, server.TLS.Certificates[0], true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
		t.Fatalf("dashboard SSE status=%d proto=%s type=%s", response.StatusCode, response.Proto, response.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != ": meridian-connected\n" {
		t.Fatalf("dashboard initial frame=%q err=%v", line, err)
	}
	dataFrames := 0
	for dataFrames < 2 {
		line, err = reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "data: ") {
			dataFrames++
		}
	}
	select {
	case <-handlerFinished:
		t.Fatal("SSE frames arrived only after the handler completed")
	default:
	}
	if app.sseConnections.Load() != 1 {
		t.Fatalf("active SSE slots=%d", app.sseConnections.Load())
	}
	cancel()
	_ = response.Body.Close()
	select {
	case <-handlerFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("dashboard SSE did not release its handler after cancellation")
	}
	if app.sseConnections.Load() != 0 {
		t.Fatalf("canceled SSE retained %d slots", app.sseConnections.Load())
	}
}
