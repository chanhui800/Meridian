package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// Match net/http.Transport's default response-header limit so the manual
	// WebSocket handshake path has the same compatibility envelope.
	websocketResponseHeaderLimit = 10 << 20
	websocketHandshakeReadBuffer = 4 << 10
	websocketHandshakeWriteTimeout = 10 * time.Second
)

var errWebSocketResponseHeaderTooLarge = errors.New("websocket upstream response headers exceed limit")

type websocketHandshakeReader struct {
	reader   io.Reader
	read     int64
	disabled bool
}

func (r *websocketHandshakeReader) Read(payload []byte) (int, error) {
	if r.disabled {
		return r.reader.Read(payload)
	}
	const maxReadAhead = websocketResponseHeaderLimit + websocketHandshakeReadBuffer
	remaining := maxReadAhead - r.read
	if remaining <= 0 {
		return 0, errWebSocketResponseHeaderTooLarge
	}
	if int64(len(payload)) > remaining {
		payload = payload[:remaining]
	}
	n, err := r.reader.Read(payload)
	r.read += int64(n)
	return n, err
}

func readWebSocketHandshakeResponse(conn net.Conn, request *http.Request) (*bufio.Reader, *http.Response, error) {
	limited := &websocketHandshakeReader{reader: conn}
	reader := bufio.NewReaderSize(limited, websocketHandshakeReadBuffer)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return reader, nil, err
	}
	// ReadResponse may have read a few tunnel bytes past the header delimiter.
	// Keep the same bufio.Reader for the relay and exclude its unread bytes from
	// the header-size calculation.
	consumed := limited.read - int64(reader.Buffered())
	if consumed > websocketResponseHeaderLimit {
		return reader, nil, errWebSocketResponseHeaderTooLarge
	}
	// Once the handshake headers are validated, lift the header read cap so the
	// WebSocket tunnel can relay unbounded downstream payload bytes.
	limited.disabled = true
	return reader, response, nil
}

func writeWebSocketGatewayError(conn net.Conn) {
	const body = `{"error":"upstream refused websocket upgrade"}`
	_ = conn.SetWriteDeadline(time.Now().Add(websocketHandshakeWriteTimeout))
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

func webSocketTLSConfig(host string) *tls.Config {
	cfg := secureTLSConfig(host)
	cfg.NextProtos = []string{"http/1.1"}
	return cfg
}

func recordHijackedResponseStatus(writer http.ResponseWriter, statusCode int) {
	for current := writer; current != nil; {
		if recorder, ok := current.(interface{ setHijackedResponseStatus(int) }); ok {
			recorder.setHijackedResponseStatus(statusCode)
		}
		unwrapper, ok := current.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		next := unwrapper.Unwrap()
		if next == current {
			return
		}
		current = next
	}
}

func handleWebSocket(w http.ResponseWriter, r *http.Request, target, primaryTarget *url.URL, policy UAHeaderPolicy, inst *ProxyInstance, speedLimitBytes int64, pm *ProxyManager, trafficQuota int64, upstreamPolicies ...upstreamHeaderPolicy) {
	// Nothing on this path reads r.Body, so a body would be left sitting in the
	// hijacked buffer and relayed verbatim to the upstream.
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		http.Error(w, "websocket upgrade must not carry a body", http.StatusBadRequest)
		return
	}
	scheme := "ws"
	if target.Scheme == "https" {
		scheme = "wss"
	}
	if r.ProtoMajor >= 2 {
		writeWebSocketHTTP11Required(w)
		return
	}
	// Hijack client connection
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket not supported", 500)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		log.Printf("[WS] hijack error: %v", err)
		return
	}
	defer clientConn.Close()
	if !inst.trackHijackedConn(clientConn) {
		return
	}
	defer inst.untrackHijackedConn(clientConn)
	responseStatusRecorded := false
	recordResponseStatus := func(statusCode int) {
		recordHijackedResponseStatus(w, statusCode)
		responseStatusRecorded = true
	}
	defer func() {
		if !responseStatusRecorded && r.Context().Err() == nil {
			recordResponseStatus(http.StatusBadGateway)
		}
	}()

	upstreamURL := *r.URL
	applyUpstreamURL(&upstreamURL, target)
	diagnosticsRequest := r.Clone(r.Context())
	diagnosticsRequest.URL = &upstreamURL
	_, upstreamAttempt := beginRequestDiagnosticsRoundTrip(diagnosticsRequest, "configured")
	upstreamAttemptFinished := false
	finishUpstreamAttempt := func(response *http.Response, attemptErr error) {
		if upstreamAttemptFinished {
			return
		}
		upstreamAttemptFinished = true
		finishRequestDiagnosticsRoundTrip(upstreamAttempt, response, attemptErr, r.Context().Err())
	}
	defer func() {
		if !upstreamAttemptFinished {
			finishUpstreamAttempt(nil, errors.New("websocket upstream request ended before a response"))
		}
	}()

	// Connect to upstream
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var upstreamConn net.Conn
	port := target.Port()
	if port == "" {
		if scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}
	host := net.JoinHostPort(target.Hostname(), port)
	if scheme == "wss" {
		if siteUsesPathTarget(inst.Site) {
			upstreamConn, err = dialPathTargetWebSocket(r.Context(), target, pm)
			if err == nil {
				secureConn := tls.Client(upstreamConn, webSocketTLSConfig(target.Hostname()))
				handshakeCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				err = secureConn.HandshakeContext(handshakeCtx)
				cancel()
				if err != nil {
					_ = upstreamConn.Close()
				} else {
					upstreamConn = secureConn
				}
			}
		} else {
			tlsDialer := &tls.Dialer{NetDialer: dialer, Config: webSocketTLSConfig(target.Hostname())}
			upstreamConn, err = tlsDialer.DialContext(r.Context(), "tcp", host)
		}
	} else {
		if siteUsesPathTarget(inst.Site) {
			upstreamConn, err = dialPathTargetWebSocket(r.Context(), target, pm)
		} else {
			upstreamConn, err = dialer.DialContext(r.Context(), "tcp", host)
		}
	}
	if err != nil {
		if siteUsesPathTarget(inst.Site) {
			log.Printf("[WS] path-target destination unavailable")
		} else {
			log.Printf("[WS] upstream dial error: %v", err)
		}
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	defer upstreamConn.Close()

	// Send upgrade request to upstream
	if err := upstreamConn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		log.Printf("[WS] set handshake deadline: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	reqLine := fmt.Sprintf("%s %s HTTP/1.1\r\n", r.Method, upstreamURL.RequestURI())
	if _, err := io.WriteString(upstreamConn, reqLine); err != nil { // #nosec G705 -- net/http rejects control characters in the parsed method and RequestURI.
		log.Printf("[WS] write request line: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	upstreamHeader := prepareWebSocketUpstreamHeadersWithClientIPMode(r, target, policy, inst.trustedProxies, inst.Site.ClientIPMode, upstreamPolicies...)
	if primaryTarget != nil && !sameRedirectAuthority(primaryTarget, target) {
		// A separately configured playback/CDN authority is a different trust
		// domain. Preserve only WebSocket negotiation fields and normalized client
		// identity; browser/API credentials must stay with the main origin.
		upstreamHeader = crossAuthorityWebSocketHeadersWithClientIPMode(upstreamHeader, inst.Site.ClientIPMode)
		upstreamHeader.Set("Host", target.Host)
	}
	applySiteForwardedHost(upstreamHeader, r, inst.Site)
	if err := upstreamHeader.Write(upstreamConn); err != nil {
		log.Printf("[WS] write request headers: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	if _, err := io.WriteString(upstreamConn, "\r\n"); err != nil {
		log.Printf("[WS] finish request headers: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	if err := upstreamConn.SetWriteDeadline(time.Time{}); err != nil {
		log.Printf("[WS] clear handshake deadline: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}

	// Require a real protocol switch before relaying any raw bytes. Without this
	// check the tunnel starts regardless of what the upstream answered, so if the
	// upstream ignored the upgrade and stayed in HTTP keep-alive mode, whatever
	// the client sends next reaches it as requests that never passed through
	// removeClientForwardingHeaders/setTrustedForwardingHeaders/applyUAProfileHeaders.
	if err := upstreamConn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		log.Printf("[WS] set handshake read deadline: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	// Read through a buffered reader and keep using it below: ReadResponse may
	// consume bytes past the headers, and those belong to the tunnel.
	upstreamReader, resp, err := readWebSocketHandshakeResponse(upstreamConn, r)
	if err != nil {
		log.Printf("[WS] read upstream handshake: %v", err)
		finishUpstreamAttempt(nil, err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	finishUpstreamAttempt(resp, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		!headerHasToken(resp.Header, "Connection", "upgrade") {
		// The body is deliberately not relayed. An upstream that answers a
		// handshake with a normal response must not turn this path into an
		// unmetered, unthrottled transfer channel.
		log.Printf("[WS] upstream refused upgrade: status %d", resp.StatusCode)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	// The raw connection owns the response stream. Closing it directly avoids
	// draining an ordinary HTTP body when an upstream declines the upgrade.
	if err := upstreamConn.SetReadDeadline(time.Time{}); err != nil {
		log.Printf("[WS] clear handshake read deadline: %v", err)
		recordResponseStatus(http.StatusBadGateway)
		writeWebSocketGatewayError(clientConn)
		return
	}
	stripPanelSessionSetCookies(resp.Header)
	if siteUsesPathTarget(inst.Site) {
		rewritePathTargetSetCookies(resp.Header, &upstreamURL)
	} else {
		prefixPathIngressSetCookies(resp.Header, inst.Site.PathPrefix, target.Path)
	}

	// Relay the switch verbatim; the client needs Sec-WebSocket-Accept.
	if err := clientConn.SetWriteDeadline(time.Now().Add(websocketHandshakeWriteTimeout)); err != nil {
		log.Printf("[WS] set client handshake write deadline: %v", err)
		recordResponseStatus(http.StatusBadGateway)
		return
	}
	recordResponseStatus(http.StatusSwitchingProtocols)
	if _, err := io.WriteString(clientConn, "HTTP/1.1 101 Switching Protocols\r\n"); err != nil {
		log.Printf("[WS] write handshake response: %v", err)
		return
	}
	if err := resp.Header.Write(clientConn); err != nil {
		log.Printf("[WS] write handshake headers: %v", err)
		return
	}
	if _, err := io.WriteString(clientConn, "\r\n"); err != nil {
		log.Printf("[WS] finish handshake response: %v", err)
		return
	}
	if err := clientConn.SetWriteDeadline(time.Time{}); err != nil {
		log.Printf("[WS] clear client handshake write deadline: %v", err)
		return
	}

	log.Printf("[WS] tunnel established: client <-> %s", target.Host)

	// Bidirectional copy. Both directions are metered per chunk; only the
	// download direction is paced, matching rateLimitedWriter on the HTTP path.
	var tunnelQuota *quotaTunnelProbe
	if trafficQuota > 0 {
		tunnelQuota = &quotaTunnelProbe{pm: pm, inst: inst, limit: trafficQuota}
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(&tunnelWriter{dst: upstreamConn, counter: inst.trafficBytesIn(), cumulative: inst.trafficCumulativeIn(), start: time.Now(), quota: tunnelQuota}, clientBuf)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(&tunnelWriter{dst: clientConn, counter: inst.trafficBytesOut(), cumulative: inst.trafficCumulativeOut(), bytesPerSec: speedLimitBytes, start: time.Now(), quota: tunnelQuota}, upstreamReader)
		done <- struct{}{}
	}()
	// The first closed direction must tear down its counterpart, then both copy
	// goroutines must finish before the request leaves activeRequests. Otherwise
	// shutdown can perform its final traffic flush while the second goroutine is
	// still incrementing the old instance's counters.
	<-done
	_ = clientConn.Close()
	_ = upstreamConn.Close()
	<-done
}

func writeWebSocketHTTP11Required(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"error":"websocket upgrade requires HTTP/1.1"}`))
}
