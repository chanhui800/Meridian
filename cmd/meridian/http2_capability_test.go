package main

import (
	"bytes"
	"context"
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

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func newHTTP2CapabilityProductionRoute(t *testing.T) (*httptest.Server, string, *atomic.Int32) {
	t.Helper()
	app := newTestApp(t)
	key := bytes.Repeat([]byte{0x65}, 32)
	if err := app.pm.ConfigureDynamicDiscovery(key, "panel.example.com", 9090, func() ([]net.Addr, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	app.pm.dynamicRuntime.resolver = dynamicIPResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	})
	hits := &atomic.Int32{}
	app.pm.dynamicTransportFactory = redirectRuntimeFactory(make(chan redirectRuntimeDialCapture, 32), func(request *http.Request) string {
		hits.Add(1)
		payload := "cap-media-ok"
		status := "200 OK"
		rangeHeader := ""
		if request.Header.Get("Range") == "bytes=0-2" {
			payload, status, rangeHeader = "cap", "206 Partial Content", "Content-Range: bytes 0-2/12\r\n"
		}
		length := len(payload)
		if request.Method == http.MethodHead {
			payload = ""
		}
		return fmt.Sprintf("HTTP/1.1 %s\r\nContent-Type: video/mp2t\r\nContent-Length: %d\r\n%s\r\n%s", status, length, rangeHeader, payload)
	})
	site, err := app.db.CreateSiteRecord(Site{
		Name: "http2-capability", PublicHost: "capability.example.com", IngressMode: ingressModeHost,
		TargetURL: "http://origin.example.com", PlaybackMode: "direct", UAMode: "passthrough", StreamHosts: "[]",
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
	policy, err := newDynamicRedirectPolicy(app.pm.DynamicDiscoveryAvailable())
	if err != nil {
		t.Fatal(err)
	}
	// Mint into the production site's state. The request itself then traverses
	// StartSite's real handler, admission and response-writer wrappers.
	issuer := &dynamicCapabilityIssuer{key: key, siteID: site.ID, policyRevision: site.DynamicPolicyRevision, policy: policy, state: instance.dynamicState}
	route, mintErr := issuer.mint(t.Context(), mustStructuredURL(t, "https://api.example.com/live.m3u8"), mustStructuredURL(t, "https://cdn.example.com/segment.ts"), dynamicDiscoverySourceHLS)
	if mintErr != nil {
		t.Fatal(mintErr)
	}
	server := httptest.NewUnstartedServer(instance.handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, route, hits
}

func TestHTTP2CapabilityProductionRouteAcceptsEmptyGETHEADAndRange(t *testing.T) {
	server, route, hits := newHTTP2CapabilityProductionRoute(t)
	for _, useHTTP2 := range []bool{false, true} {
		protocol := "HTTP/1.1"
		if useHTTP2 {
			protocol = "HTTP/2.0"
		}
		client := http2TestProtocolClient(t, server.TLS.Certificates[0], useHTTP2)
		for _, method := range []string{http.MethodGet, http.MethodHead, "RANGE"} {
			t.Run(protocol+"/"+method, func(t *testing.T) {
				requestMethod := method
				if method == "RANGE" {
					requestMethod = http.MethodGet
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				request, err := http.NewRequestWithContext(ctx, requestMethod, server.URL+route, nil)
				if err != nil {
					t.Fatal(err)
				}
				wantBody, wantStatus := "cap-media-ok", http.StatusOK
				if method == http.MethodHead {
					wantBody = ""
				} else if method == "RANGE" {
					request.Header.Set("Range", "bytes=0-2")
					wantBody, wantStatus = "cap", http.StatusPartialContent
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if readErr != nil || response.Proto != protocol || response.StatusCode != wantStatus || string(body) != wantBody {
					t.Fatalf("empty capability %s response=%d protocol=%s body=%q read=%v; want %d %q", method, response.StatusCode, response.Proto, body, readErr, wantStatus, wantBody)
				}
				if method == "RANGE" && response.Header.Get("Content-Range") != "bytes 0-2/12" {
					t.Fatalf("capability lost Content-Range: %v", response.Header)
				}
			})
		}
		client.CloseIdleConnections()
	}
	if hits.Load() != 6 {
		t.Fatalf("capability reached upstream %d times, want 6", hits.Load())
	}
}

func TestHTTP2CapabilityProductionRouteRejectsRequestBodies(t *testing.T) {
	server, route, hits := newHTTP2CapabilityProductionRoute(t)
	for _, useHTTP2 := range []bool{false, true} {
		client := http2TestProtocolClient(t, server.TLS.Certificates[0], useHTTP2)
		for _, unknownLength := range []bool{false, true} {
			body := io.Reader(strings.NewReader("x"))
			if unknownLength {
				body = io.NopCloser(body)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+route, body)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			_, readErr := io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			cancel()
			wantProtocol := "HTTP/1.1"
			if useHTTP2 {
				wantProtocol = "HTTP/2.0"
			}
			if readErr != nil || response.StatusCode != http.StatusNotFound || response.Proto != wantProtocol {
				t.Fatalf("request body h2=%t unknown=%t response=%d %s err=%v", useHTTP2, unknownLength, response.StatusCode, response.Proto, readErr)
			}
		}
		client.CloseIdleConnections()
	}
	if hits.Load() != 0 {
		t.Fatalf("rejected request body reached upstream %d times", hits.Load())
	}
}

func TestHTTP2CapabilityProductionRouteRejectsUnfinishedOrMismatchedEmptyBody(t *testing.T) {
	server, route, hits := newHTTP2CapabilityProductionRoute(t)
	for _, payload := range []string{"", "x"} {
		t.Run(fmt.Sprintf("payload-bytes-%d", len(payload)), func(t *testing.T) {
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			connection, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", server.Listener.Addr().String(), &tls.Config{
				RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			if err := connection.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if connection.ConnectionState().NegotiatedProtocol != "h2" {
				t.Fatal("raw capability request did not negotiate h2")
			}
			if _, err := io.WriteString(connection, http2.ClientPreface); err != nil {
				t.Fatal(err)
			}
			framer := http2.NewFramer(connection, connection)
			framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
			if err := framer.WriteSettings(); err != nil {
				t.Fatal(err)
			}
			var headers bytes.Buffer
			encoder := hpack.NewEncoder(&headers)
			for _, field := range []hpack.HeaderField{
				{Name: ":method", Value: http.MethodGet}, {Name: ":scheme", Value: "https"},
				{Name: ":authority", Value: server.Listener.Addr().String()}, {Name: ":path", Value: route},
				{Name: "content-length", Value: "0"},
			} {
				if err := encoder.WriteField(field); err != nil {
					t.Fatal(err)
				}
			}
			// An advertised zero length is not enough: without END_STREAM the
			// peer can stall or send contradictory DATA after the headers.
			if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headers.Bytes(), EndHeaders: true}); err != nil {
				t.Fatal(err)
			}
			if payload != "" {
				if err := framer.WriteData(1, true, []byte(payload)); err != nil {
					t.Fatal(err)
				}
			}
			status := ""
			for status == "" {
				frame, err := framer.ReadFrame()
				if err != nil {
					t.Fatalf("unfinished capability body did not receive bounded rejection: %v", err)
				}
				switch frame := frame.(type) {
				case *http2.SettingsFrame:
					if !frame.IsAck() {
						if err := framer.WriteSettingsAck(); err != nil {
							t.Fatal(err)
						}
					}
				case *http2.MetaHeadersFrame:
					if frame.StreamID == 1 {
						for _, field := range frame.Fields {
							if field.Name == ":status" {
								status = field.Value
							}
						}
					}
				case *http2.RSTStreamFrame:
					if payload != "" && frame.StreamID == 1 && frame.ErrCode == http2.ErrCodeProtocol {
						return // The HTTP/2 parser can reject the length mismatch first.
					}
					t.Fatalf("unexpected H2 stream reset: %v", frame)
				}
			}
			if status != "404" {
				t.Fatalf("unfinished capability body status=%s, want 404", status)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("unfinished or mismatched body reached upstream %d times", hits.Load())
	}
}
