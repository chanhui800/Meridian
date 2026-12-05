package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTP2WebSocketIntentUsesProductionRouteAndKeepsOrdinaryGET(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		upstreamRequests.Add(1)
		_, _ = io.WriteString(writer, "ordinary-http")
	}))
	defer upstream.Close()
	app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, nil)
	secureProxy := httptest.NewUnstartedServer(proxy.Config.Handler)
	secureProxy.EnableHTTP2 = true
	secureProxy.StartTLS()
	defer secureProxy.Close()
	for index, path := range []string{"/embywebsocket", "/System/Info/Public"} {
		for _, field := range []string{"Sec-WebSocket-Key", "Sec-WebSocket-Version"} {
			request, err := http.NewRequest(http.MethodGet, secureProxy.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(field, "synthetic-handshake")
			response, err := secureProxy.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil || response.ProtoMajor != 2 || response.StatusCode != http.StatusBadRequest || response.Header.Get("Upgrade") != "" || !strings.Contains(string(body), "requires HTTP/1.1") {
				t.Fatalf("H2 handshake field=%s proto=%s status=%d body=%q err=%v", field, response.Proto, response.StatusCode, body, readErr)
			}
		}
		response, err := secureProxy.Client().Get(secureProxy.URL + path + fmt.Sprintf("?ordinary=%d", index))
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil || response.ProtoMajor != 2 || response.StatusCode != http.StatusOK || string(body) != "ordinary-http" {
			t.Fatalf("ordinary H2 request proto=%s status=%d body=%q err=%v", response.Proto, response.StatusCode, body, readErr)
		}
	}
	if upstreamRequests.Load() != 2 {
		t.Fatalf("unsupported H2 WebSocket attempts reached upstream: requests=%d", upstreamRequests.Load())
	}
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/System/Info/Public")
	if entry.ClientProtocol != "HTTP/2.0" {
		t.Fatalf("H2 route lost inbound protocol: %+v", entry.RequestDiagnostics)
	}
}

func TestHTTP11WebSocketWorksThroughProductionTLSRoute(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !isWebSocketUpgrade(request) {
			http.Error(writer, "expected handshake", http.StatusBadRequest)
			return
		}
		connection, buffer, err := writer.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer connection.Close()
		_, _ = buffer.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: synthetic\r\n\r\n")
		_ = buffer.Flush()
		_, _ = io.Copy(connection, buffer)
	}))
	defer upstream.Close()
	app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, nil)
	secureProxy := httptest.NewUnstartedServer(proxy.Config.Handler)
	secureProxy.EnableHTTP2 = true
	secureProxy.StartTLS()
	defer secureProxy.Close()
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(secureProxy.Certificate())
	connection, err := tls.Dial("tcp", secureProxy.Listener.Addr().String(), &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs, NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(connection, "GET /embywebsocket HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: synthetic\r\nSec-WebSocket-Version: 13\r\n\r\n", secureProxy.Listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("actual H1 WebSocket response=%v err=%v", response, err)
	}
	if _, err := io.WriteString(connection, "protocol-echo"); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, len("protocol-echo"))
	if _, err := io.ReadFull(reader, payload); err != nil || string(payload) != "protocol-echo" {
		t.Fatalf("actual H1 tunnel payload=%q err=%v", payload, err)
	}
	_ = connection.Close()
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/embywebsocket")
	assertHTTP11WebSocketLogTermination(t, entry, http.StatusSwitchingProtocols, "completed")
	if entry.ClientProtocol != "HTTP/1.1" ||
		entry.UpstreamProtocol != "HTTP/1.1" || len(entry.UpstreamAttempts) != 1 ||
		entry.UpstreamAttempts[0].Protocol != "HTTP/1.1" || entry.UpstreamAttempts[0].ResponseStatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("successful H1 WebSocket handshake protocol/status was not logged: %+v", entry)
	}
}

func assertHTTP11WebSocketLogTermination(t *testing.T, entry RequestLog, responseStatus int, completedReason string) {
	t.Helper()
	if entry.ResponseStatusCode != responseStatus {
		t.Fatalf("WebSocket actual response status=%d, want %d: %+v", entry.ResponseStatusCode, responseStatus, entry)
	}
	// The observed handshake is separate from the logical request outcome.
	// Closing a hijacked connection can cancel net/http's original context;
	// existing logging gives that cancellation priority over site shutdown.
	if entry.StatusCode != responseStatus && entry.StatusCode != clientClosedRequestStatus {
		t.Fatalf("WebSocket logical request status=%d: %+v", entry.StatusCode, entry)
	}
	if entry.StatusCode == clientClosedRequestStatus && entry.TerminationReason != "client_canceled" {
		t.Fatalf("WebSocket canceled request status lacks cancellation reason: %+v", entry)
	}
	// Cancellation can occur between sampling the logical status and sampling
	// the diagnostic termination reason, so the response status may accompany
	// client_canceled as well as the non-canceled outcome.
	if entry.TerminationReason != completedReason && entry.TerminationReason != "client_canceled" {
		t.Fatalf("WebSocket termination=%s, want %s or client_canceled: %+v", entry.TerminationReason, completedReason, entry)
	}
}

func dialHTTP11WebSocketTLSRoute(t *testing.T, server *httptest.Server, path string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(server.Certificate())
	connection, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", server.Listener.Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: rootCAs, NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	if err := connection.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(connection, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: synthetic\r\nSec-WebSocket-Version: 13\r\n\r\n", path, server.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	return connection, reader, response
}

func TestHTTP11WebSocketUpstreamFailureLogsActualProtocolAndGatewayStatus(t *testing.T) {
	for _, test := range []struct {
		name           string
		handshake      string
		upstreamStatus int
		protocol       string
		outcome        string
	}{
		{
			name:           "normal-response-refuses-upgrade",
			handshake:      "HTTP/1.1 200 OK\r\nContent-Length: 17\r\n\r\nnever-forward-me!",
			upstreamStatus: http.StatusOK, protocol: "HTTP/1.1", outcome: "response",
		},
		{
			name:           "invalid-protocol-switch",
			handshake:      "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: unsupported\r\n\r\n",
			upstreamStatus: http.StatusSwitchingProtocols, protocol: "HTTP/1.1", outcome: "response",
		},
		{
			name:    "connection-closes-without-response",
			outcome: "error",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				connection, buffer, err := writer.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer connection.Close()
				_, _ = buffer.WriteString(test.handshake)
				_ = buffer.Flush()
			}))
			defer upstream.Close()
			app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, nil)
			secureProxy := httptest.NewUnstartedServer(proxy.Config.Handler)
			secureProxy.EnableHTTP2 = true
			secureProxy.StartTLS()
			defer secureProxy.Close()
			connection, _, response := dialHTTP11WebSocketTLSRoute(t, secureProxy, "/embywebsocket")
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			_ = connection.Close()
			if readErr != nil || response.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "never-forward") {
				t.Fatalf("WebSocket refusal response=%d body=%q err=%v", response.StatusCode, body, readErr)
			}
			entry := waitRequestDiagnosticsLog(t, app, site.ID, "/embywebsocket")
			assertHTTP11WebSocketLogTermination(t, entry, http.StatusBadGateway, "completed")
			if entry.ClientProtocol != "HTTP/1.1" || entry.UpstreamProtocol != test.protocol || len(entry.UpstreamAttempts) != 1 {
				t.Fatalf("WebSocket refusal diagnostics=%+v", entry)
			}
			attempt := entry.UpstreamAttempts[0]
			if attempt.Protocol != test.protocol || attempt.ResponseStatusCode != test.upstreamStatus || attempt.Outcome != test.outcome {
				t.Fatalf("WebSocket refusal upstream attempt=%+v", attempt)
			}
		})
	}
}

func TestHTTP11WebSocketSiteStopPreservesObservedHandshake(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		connection, buffer, err := writer.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer connection.Close()
		_, _ = buffer.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: synthetic\r\n\r\n")
		_ = buffer.Flush()
		_, _ = io.Copy(io.Discard, buffer)
	}))
	defer upstream.Close()
	app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, nil)
	secureProxy := httptest.NewUnstartedServer(proxy.Config.Handler)
	secureProxy.EnableHTTP2 = true
	secureProxy.StartTLS()
	defer secureProxy.Close()
	connection, _, response := dialHTTP11WebSocketTLSRoute(t, secureProxy, "/embywebsocket")
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WebSocket handshake status=%d", response.StatusCode)
	}
	if err := app.pm.StopSite(site.ID); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	entry := waitRequestDiagnosticsLog(t, app, site.ID, "/embywebsocket")
	assertHTTP11WebSocketLogTermination(t, entry, http.StatusSwitchingProtocols, "site_stopping")
	if entry.ClientProtocol != "HTTP/1.1" || entry.UpstreamProtocol != "HTTP/1.1" || len(entry.UpstreamAttempts) != 1 {
		t.Fatalf("site stop overwrote observed WebSocket handshake: %+v", entry)
	}
	if attempt := entry.UpstreamAttempts[0]; attempt.Protocol != "HTTP/1.1" || attempt.ResponseStatusCode != http.StatusSwitchingProtocols || attempt.Outcome != "response" {
		t.Fatalf("site stop changed upstream handshake: %+v", attempt)
	}
}
