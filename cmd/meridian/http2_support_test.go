package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/websocket"
)

func writeSelfSignedTestCert(t *testing.T, certFile, keyFile string, hosts ...string) tls.Certificate {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: hosts[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: hosts, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if certFile != "" && keyFile != "" {
		if err := os.WriteFile(certFile, certificatePEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func http2TestRootCAs(t *testing.T, pair tls.Certificate) *x509.CertPool {
	t.Helper()
	certificate, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return pool
}

func http2TestProtocolClient(t *testing.T, pair tls.Certificate, useHTTP2 bool) *http.Client {
	t.Helper()
	config := &tls.Config{RootCAs: http2TestRootCAs(t, pair), MinVersion: tls.VersionTLS12}
	var transport http.RoundTripper
	if useHTTP2 {
		transport = &http2.Transport{TLSClientConfig: config, StrictMaxConcurrentStreams: true}
	} else {
		config.NextProtos = []string{"http/1.1"}
		transport = &http.Transport{TLSClientConfig: config, TLSNextProto: make(map[string]func(string, *tls.Conn) http.RoundTripper)}
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func assertHTTP2IngressStreamLimit(t *testing.T, address string, pair tls.Certificate) {
	t.Helper()
	connection, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", address, &tls.Config{
		RootCAs: http2TestRootCAs(t, pair), MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if connection.ConnectionState().NegotiatedProtocol != "h2" {
		t.Fatal("stream limit probe did not negotiate h2")
	}
	if _, err := io.WriteString(connection, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	framer := http2.NewFramer(connection, connection)
	if err := framer.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	frame, err := framer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	settings, ok := frame.(*http2.SettingsFrame)
	if !ok || settings.IsAck() {
		t.Fatalf("first HTTP/2 server frame=%T, want initial SETTINGS", frame)
	}
	limit, found := settings.Value(http2.SettingMaxConcurrentStreams)
	if !found || limit != maxHTTP2StreamsPerConnection {
		t.Fatalf("advertised HTTP/2 stream limit=%d present=%v, want %d", limit, found, maxHTTP2StreamsPerConnection)
	}
}

func testPanelHTTP2Config(t *testing.T) (*tls.Config, tls.Certificate) {
	t.Helper()
	directory := t.TempDir()
	certificatePath := filepath.Join(directory, "panel.crt")
	keyPath := filepath.Join(directory, "panel.key")
	pair := writeSelfSignedTestCert(t, certificatePath, keyPath, "localhost")
	manager := &panelCertificateManager{accountDir: directory, certFile: certificatePath, keyFile: keyPath}
	config, enabled, err := manager.tlsConfig(true)
	if err != nil || !enabled || config == nil {
		t.Fatalf("panel TLS config enabled=%v err=%v", enabled, err)
	}
	return config, pair
}

func TestPanelTLSConfigSupportsHTTP2AndHTTP11(t *testing.T) {
	config, pair := testPanelHTTP2Config(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newPanelHTTPServer(listener.Addr().String(), http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, request.Proto)
	}))
	if server.HTTP2 == nil || server.HTTP2.MaxConcurrentStreams != maxHTTP2StreamsPerConnection {
		got := 0
		if server.HTTP2 != nil {
			got = server.HTTP2.MaxConcurrentStreams
		}
		t.Fatalf("panel HTTP/2 stream limit=%d, want %d", got, maxHTTP2StreamsPerConnection)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(tls.NewListener(listener, config)) }()
	assertHTTP2IngressStreamLimit(t, listener.Addr().String(), pair)
	for _, useHTTP2 := range []bool{false, true} {
		client := http2TestProtocolClient(t, pair, useHTTP2)
		response, err := client.Get("https://" + listener.Addr().String() + "/ping")
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		want := "HTTP/1.1"
		if useHTTP2 {
			want = "HTTP/2.0"
		}
		if readErr != nil || response.StatusCode != http.StatusOK || response.Proto != want || string(body) != want {
			t.Fatalf("panel status=%d protocol=%s body=%q err=%v", response.StatusCode, response.Proto, body, readErr)
		}
	}
}

func TestHostAndPathSitesHaveRequestAdmissionLimits(t *testing.T) {
	app := newTestApp(t)
	tests := []struct {
		name        string
		ingressMode string
		pathPrefix  string
	}{
		{name: "host-h2-admission", ingressMode: ingressModeHost},
		{name: "path-h2-admission", ingressMode: ingressModePath, pathPrefix: "/limited"},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			publicHost := ""
			if test.ingressMode == ingressModeHost {
				publicHost = test.name + ".example.test"
			}
			site, err := app.db.CreateSiteRecord(Site{
				Name: test.name, PublicHost: publicHost, IngressMode: test.ingressMode,
				PathPrefix: test.pathPrefix, ListenPort: 20000 + index, TargetURL: "http://127.0.0.1:19999", PlaybackMode: "direct",
				StreamHosts: "[]", UAMode: "passthrough",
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
			if instance == nil || cap(instance.requestSlots) != maxSiteProxyRequests {
				t.Fatalf("site request admission capacity=%d, want %d", cap(instance.requestSlots), maxSiteProxyRequests)
			}
		})
	}
}

func TestDedicatedSiteTLSListenerSupportsHTTP2AndHTTP11(t *testing.T) {
	app := newTestApp(t)
	origin := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "dedicated-origin")
	}))
	defer origin.Close()
	config, pair := testPanelHTTP2Config(t)
	app.pm.SetSiteTLSConfig(config)
	port := freePort(t)
	releasePort(port)
	site, err := app.db.CreateSiteRecord(Site{Name: "dedicated-h2", ListenPort: port, IngressMode: ingressModePort, TargetURL: origin.URL, PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough"})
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
	if instance == nil || cap(instance.requestSlots) != maxSiteProxyRequests {
		t.Fatalf("site request admission capacity=%d, want %d", cap(instance.requestSlots), maxSiteProxyRequests)
	}
	if instance.server == nil || instance.server.HTTP2 == nil || instance.server.HTTP2.MaxConcurrentStreams != maxHTTP2StreamsPerConnection {
		t.Fatalf("dedicated HTTP/2 stream limit=%+v, want %d", instance.server.HTTP2, maxHTTP2StreamsPerConnection)
	}
	assertHTTP2IngressStreamLimit(t, fmt.Sprintf("127.0.0.1:%d", port), pair)
	for _, useHTTP2 := range []bool{false, true} {
		client := http2TestProtocolClient(t, pair, useHTTP2)
		path := fmt.Sprintf("/System/Protocol/%v", useHTTP2)
		response, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d%s", port, path))
		if err != nil {
			t.Fatalf("dedicated listener HTTP2=%v: %v", useHTTP2, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		want := "HTTP/1.1"
		if useHTTP2 {
			want = "HTTP/2.0"
		}
		if readErr != nil || response.StatusCode != http.StatusOK || response.Proto != want || string(body) != "dedicated-origin" {
			t.Fatalf("dedicated status=%d protocol=%s body=%q err=%v", response.StatusCode, response.Proto, body, readErr)
		}
		entry := waitRequestDiagnosticsLog(t, app, site.ID, path)
		if entry.ClientProtocol != want || entry.UpstreamProtocol != "HTTP/1.1" {
			t.Fatalf("dedicated listener diagnostics=%+v", entry.RequestDiagnostics)
		}
	}
}

func TestDedicatedSiteHTTP2RequestAdmissionRejectsAtCapacity(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	origin := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/hold" {
			entered <- struct{}{}
			<-release
		}
		_, _ = io.WriteString(writer, "origin")
	}))
	defer func() {
		releaseOnce.Do(func() { close(release) })
		origin.Close()
	}()

	app := newTestApp(t)
	config, pair := testPanelHTTP2Config(t)
	app.pm.SetSiteTLSConfig(config)
	port := freePort(t)
	releasePort(port)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "dedicated-h2-admission", ListenPort: port, IngressMode: ingressModePort,
		TargetURL: origin.URL, PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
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
	if instance == nil {
		t.Fatal("dedicated proxy instance was not installed")
	}
	// A one-slot gate makes this regression deterministic while exercising the
	// same non-blocking admission path configured at the production capacity.
	instance.requestSlots = make(chan struct{}, 1)
	client := http2TestProtocolClient(t, pair, true)
	baseURL := fmt.Sprintf("https://127.0.0.1:%d", port)

	firstResult := make(chan error, 1)
	go func() {
		response, requestErr := client.Get(baseURL + "/hold")
		if requestErr != nil {
			firstResult <- requestErr
			return
		}
		_, readErr := io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || response.ProtoMajor != 2 || readErr != nil {
			firstResult <- fmt.Errorf("first request status=%d protocol=%s read error=%v", response.StatusCode, response.Proto, readErr)
			return
		}
		firstResult <- nil
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first HTTP/2 request did not reach the upstream")
	}

	response, err := client.Get(baseURL + "/over-capacity")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over-capacity response status=%d protocol=%s", response.StatusCode, response.Proto)
	}

	releaseOnce.Do(func() { close(release) })
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}
	after, err := client.Get(baseURL + "/after-release")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, after.Body)
	_ = after.Body.Close()
	if after.ProtoMajor != 2 || after.StatusCode != http.StatusOK {
		t.Fatalf("request after release status=%d protocol=%s", after.StatusCode, after.Proto)
	}
	if got := len(instance.requestSlots); got != 0 {
		t.Fatalf("request admission slot leaked: %d occupied", got)
	}
}

func TestEdgeAgentTLSServerSupportsHTTP2AndHTTP11(t *testing.T) {
	pair := writeSelfSignedTestCert(t, "", "", "localhost")
	port := freePort(t)
	releasePort(port)
	runtime := &edgeAgentRuntime{certificate: &pair, handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, request.Proto)
	})}
	runtime.listen = func(_, _ string) (net.Listener, error) { return net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port)) }
	if err := runtime.startServer(port, "v4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.stopServer() })
	runtime.mu.Lock()
	server := runtime.server
	runtime.mu.Unlock()
	if server == nil {
		t.Fatal("Agent HTTP server was not installed")
	}
	if server.HTTP2 == nil || server.HTTP2.MaxConcurrentStreams != maxHTTP2StreamsPerConnection {
		t.Fatalf("Agent HTTP/2 stream limit=%+v, want %d", server.HTTP2, maxHTTP2StreamsPerConnection)
	}
	assertHTTP2IngressStreamLimit(t, fmt.Sprintf("127.0.0.1:%d", port), pair)
	for _, useHTTP2 := range []bool{false, true} {
		client := http2TestProtocolClient(t, pair, useHTTP2)
		response, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/health", port))
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		want := "HTTP/1.1"
		if useHTTP2 {
			want = "HTTP/2.0"
		}
		if readErr != nil || response.StatusCode != http.StatusOK || response.Proto != want || string(body) != want {
			t.Fatalf("Agent status=%d protocol=%s body=%q err=%v", response.StatusCode, response.Proto, body, readErr)
		}
	}
}

type agentStartupObservedListener struct {
	net.Listener
	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (listener *agentStartupObservedListener) Close() error {
	listener.closeOnce.Do(func() {
		listener.closeErr = listener.Listener.Close()
		close(listener.closed)
	})
	return listener.closeErr
}

func TestEdgeAgentAutoListenersStopAndRebindImmediately(t *testing.T) {
	// Keep Serve goroutines queued until startServer waits for their startup.
	// Probing first would hide a missing startup barrier by starting Serve.
	previousProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previousProcs)
	pair := writeSelfSignedTestCert(t, "", "", "localhost")
	port := freePort(t)
	releasePort(port)
	agentRuntime := &edgeAgentRuntime{certificate: &pair, handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, request.Proto)
	})}
	t.Cleanup(func() { agentRuntime.stopServer() })
	var opened []*agentStartupObservedListener
	agentRuntime.listen = func(network, _ string) (net.Listener, error) {
		host := "127.0.0.1"
		if network == "tcp6" {
			host = "::1"
		}
		listener, err := net.Listen(network, net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		observed := &agentStartupObservedListener{Listener: listener, closed: make(chan struct{})}
		opened = append(opened, observed)
		t.Cleanup(func() { _ = observed.Close() })
		return observed, nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		opened = nil
		if err := agentRuntime.startServer(port, "auto"); err != nil {
			t.Fatalf("start auto-family listener attempt %d: %v", attempt, err)
		}
		agentRuntime.stopServer()
		for index, listener := range opened {
			select {
			case <-listener.closed:
			default:
				t.Fatalf("immediate shutdown attempt %d returned before closing listener %d", attempt, index)
			}
		}
		if err := agentRuntime.startServer(port, "auto"); err != nil {
			t.Fatalf("immediate rebind attempt %d: %v", attempt, err)
		}
		client := http2TestProtocolClient(t, pair, attempt%2 == 0)
		response, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/health", port))
		if err != nil {
			t.Fatalf("probe auto-family listener attempt %d: %v", attempt, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		client.CloseIdleConnections()
		if readErr != nil || response.StatusCode != http.StatusOK || string(body) != response.Proto {
			t.Fatalf("auto-family attempt %d response=%d protocol=%s body=%q err=%v", attempt, response.StatusCode, response.Proto, body, readErr)
		}
		agentRuntime.stopServer()
	}
}

func TestNginxHTTP2Integration(t *testing.T) {
	address := os.Getenv("MERIDIAN_NGINX_HTTP2_ADDR")
	caFile := os.Getenv("MERIDIAN_NGINX_HTTP2_CA_FILE")
	if address == "" || caFile == "" {
		t.Skip("Nginx integration environment is not configured")
	}
	certificatePEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificatePEM) {
		t.Fatal("Nginx integration certificate is invalid")
	}
	h2Transport := &http2.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "localhost"}}
	t.Cleanup(h2Transport.CloseIdleConnections)
	h2Client := &http.Client{Transport: h2Transport}
	response, err := h2Client.Get("https://" + address + "/protocol")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.Proto != "HTTP/2.0" || response.StatusCode != http.StatusOK ||
		string(body) != "HTTP/1.1" || response.Header.Get("X-Backend-Protocol") != "HTTP/1.1" {
		t.Fatalf("Nginx H2 proxy response=%d %s upstream=%q body=%q err=%v", response.StatusCode, response.Proto, response.Header.Get("X-Backend-Protocol"), body, readErr)
	}
	h1Transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "localhost", NextProtos: []string{"http/1.1"}},
		TLSNextProto:    make(map[string]func(string, *tls.Conn) http.RoundTripper),
	}
	t.Cleanup(h1Transport.CloseIdleConnections)
	h1Client := &http.Client{Transport: h1Transport}
	h1Response, err := h1Client.Get("https://" + address + "/protocol")
	if err != nil {
		t.Fatal(err)
	}
	h1Body, readErr := io.ReadAll(h1Response.Body)
	_ = h1Response.Body.Close()
	if readErr != nil || h1Response.Proto != "HTTP/1.1" || h1Response.StatusCode != http.StatusOK ||
		string(h1Body) != "HTTP/1.1" || h1Response.Header.Get("X-Backend-Protocol") != "HTTP/1.1" {
		t.Fatalf("Nginx H1 proxy response=%d %s upstream=%q body=%q err=%v", h1Response.StatusCode, h1Response.Proto, h1Response.Header.Get("X-Backend-Protocol"), h1Body, readErr)
	}
	sseContext, cancelSSE := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelSSE()
	sseRequest, err := http.NewRequestWithContext(sseContext, http.MethodGet, "https://"+address+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseResponse, err := h2Client.Do(sseRequest)
	if err != nil {
		t.Fatal(err)
	}
	sseReader := bufio.NewReader(sseResponse.Body)
	var sseLines []string
	for len(sseLines) < 4 {
		line, lineErr := sseReader.ReadString('\n')
		if lineErr != nil {
			_ = sseResponse.Body.Close()
			t.Fatalf("Nginx SSE stream ended early: lines=%q err=%v", sseLines, lineErr)
		}
		sseLines = append(sseLines, strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"))
	}
	_ = sseResponse.Body.Close()
	if sseResponse.Proto != "HTTP/2.0" || sseResponse.StatusCode != http.StatusOK ||
		sseLines[0] != ": connected" || sseLines[1] != "" || sseLines[2] != "data: ready" || sseLines[3] != "" {
		t.Fatalf("Nginx SSE response=%d %s lines=%q", sseResponse.StatusCode, sseResponse.Proto, sseLines)
	}
	websocketConnection, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", address, &tls.Config{
		RootCAs: roots, ServerName: "localhost", NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer websocketConnection.Close()
	_ = websocketConnection.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintf(websocketConnection, "GET /embywebsocket HTTP/1.1\r\nHost: panel.example.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: synthetic\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	websocketReader := bufio.NewReader(websocketConnection)
	websocketResponse, err := http.ReadResponse(websocketReader, &http.Request{Method: http.MethodGet})
	if err != nil || websocketResponse.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("Nginx WebSocket handshake=%v err=%v", websocketResponse, err)
	}
	upstreamPreamble := make([]byte, len("upstream-ready"))
	if _, err := io.ReadFull(websocketReader, upstreamPreamble); err != nil || string(upstreamPreamble) != "upstream-ready" {
		t.Fatalf("Nginx WebSocket upstream preamble=%q err=%v", upstreamPreamble, err)
	}
	if _, err := io.WriteString(websocketConnection, "client-payload"); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, len("client-payload"))
	if _, err := io.ReadFull(websocketReader, echo); err != nil || string(echo) != "client-payload" {
		t.Fatalf("Nginx WebSocket echo=%q err=%v", echo, err)
	}
}

func TestAgentTLSWebSocketHeartbeatUsesHTTP11WithHTTP2Panel(t *testing.T) {
	if os.Getenv("MERIDIAN_HTTP2_HEARTBEAT_CHILD") == "1" {
		client := newEdgeWSReportClient(os.Getenv("MERIDIAN_HTTP2_HEARTBEAT_URL"), os.Getenv("MERIDIAN_HTTP2_HEARTBEAT_TOKEN"))
		if runtime.GOOS == "windows" {
			// Go's crypto/x509 ignores SSL_CERT_FILE on Windows; load the
			// test CA explicitly so certificate verification still runs.
			pemBytes, err := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
			if err != nil {
				t.Fatalf("read test CA: %v", err)
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pemBytes) {
				t.Fatal("append test CA failed")
			}
			client.rootCAs = roots
		}
		defer client.close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ack, err := client.report(ctx, NodeReport{BootID: "h2-heartbeat", Sequence: 1, InterfaceName: "synthetic0", RXBytes: 10, TXBytes: 20, AgentVersion: "test"})
		if err != nil || !ack.Accepted {
			t.Fatalf("actual Agent WS report ack=%+v err=%v", ack, err)
		}
		return
	}
	app := newTestApp(t)
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "h2-heartbeat", Address: "127.0.0.1", Port: 9090}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	observedProtocol := make(chan string, 1)
	wsServer := websocket.Server{
		Handshake: func(_ *websocket.Config, request *http.Request) error {
			observedProtocol <- request.Proto
			_, err := app.db.nodeByAgentToken(requestBearerToken(request), time.Now())
			return err
		},
		Handler: websocket.Handler(app.handleAgentWebSocket),
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/agent/ws" {
			wsServer.ServeHTTP(writer, request)
			return
		}
		_, _ = io.WriteString(writer, request.Proto)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	response, err := server.Client().Get(server.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.ProtoMajor != 2 {
		t.Fatal("test Panel did not accept HTTP/2")
	}
	certificatePath := filepath.Join(t.TempDir(), "fixture-ca.crt")
	if err := os.WriteFile(certificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-test.run=^TestAgentTLSWebSocketHeartbeatUsesHTTP11WithHTTP2Panel$", "-test.v")
	command.Env = append(os.Environ(), "MERIDIAN_HTTP2_HEARTBEAT_CHILD=1", "MERIDIAN_HTTP2_HEARTBEAT_URL="+server.URL, "MERIDIAN_HTTP2_HEARTBEAT_TOKEN="+token, "SSL_CERT_FILE="+certificatePath)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("actual TLS Agent heartbeat: %v\n%s", err, output)
	}
	select {
	case protocol := <-observedProtocol:
		if protocol != "HTTP/1.1" {
			t.Fatalf("Agent WS protocol=%s", protocol)
		}
	case <-ctx.Done():
		t.Fatal("Agent WS handshake did not reach the Panel")
	}
	updated, err := app.db.controlNodeByID(node.ID, time.Now())
	if err != nil || updated.lastReportSessionID != "h2-heartbeat" {
		t.Fatalf("TLS heartbeat was not persisted: session=%q err=%v", updated.lastReportSessionID, err)
	}
}

func TestWebSocketHandlerRejectsHTTP2BeforeHijacking(t *testing.T) {
	target, err := url.Parse("https://origin.example.test")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "https://proxy.example.test/embywebsocket", nil)
	request.Proto, request.ProtoMajor, request.ProtoMinor = "HTTP/2.0", 2, 0
	writer := httptest.NewRecorder()
	handleWebSocket(writer, request, target, target, UAHeaderPolicy{}, &ProxyInstance{}, 0, nil, 0)
	if writer.Code != http.StatusBadRequest || !bytes.Contains(writer.Body.Bytes(), []byte("HTTP/1.1")) {
		t.Fatalf("defensive H2 handler status=%d body=%q", writer.Code, writer.Body.String())
	}
}
