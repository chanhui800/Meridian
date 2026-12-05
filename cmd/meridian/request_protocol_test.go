package main

import (
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func trustRequestProtocolUpstream(t *testing.T, app *App, siteID int64, upstream *httptest.Server) {
	t.Helper()
	app.pm.mu.RLock()
	transport := app.pm.proxies[siteID].transport
	app.pm.mu.RUnlock()
	config := transport.TLSClientConfig.Clone()
	config.RootCAs = x509.NewCertPool()
	config.RootCAs.AddCert(upstream.Certificate())
	transport.TLSClientConfig = config
}

func TestRequestProtocolActualInboundAndUpstreamNegotiationAndReuse(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		upstreamTLS   bool
		upstreamHTTP2 bool
		inboundHTTP2  bool
	}{
		{name: "http11_to_plain_http11"},
		{name: "http11_to_tls_http11", upstreamTLS: true},
		{name: "http11_to_http2", upstreamTLS: true, upstreamHTTP2: true},
		{name: "http2_to_plain_http11", inboundHTTP2: true},
		{name: "http2_to_tls_http11", upstreamTLS: true, inboundHTTP2: true},
		{name: "http2_to_http2", upstreamTLS: true, upstreamHTTP2: true, inboundHTTP2: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("X-Observed-Upstream-Protocol", request.Proto)
				_, _ = io.WriteString(writer, "protocol response")
			}))
			upstream.EnableHTTP2 = scenario.upstreamHTTP2
			if scenario.upstreamTLS {
				upstream.StartTLS()
			} else {
				upstream.Start()
			}
			defer upstream.Close()
			app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, nil)
			if scenario.upstreamTLS {
				trustRequestProtocolUpstream(t, app, site.ID, upstream)
			}
			if scenario.inboundHTTP2 {
				secureProxy := httptest.NewUnstartedServer(proxy.Config.Handler)
				secureProxy.EnableHTTP2 = true
				secureProxy.StartTLS()
				defer secureProxy.Close()
				proxy = secureProxy
			}
			client := proxy.Client()
			client.Timeout = 5 * time.Second
			wantClientProtocol, wantUpstreamProtocol := "HTTP/1.1", "HTTP/1.1"
			if scenario.inboundHTTP2 {
				wantClientProtocol = "HTTP/2.0"
			}
			if scenario.upstreamHTTP2 {
				wantUpstreamProtocol = "HTTP/2.0"
			}
			for index, wantConnection := range []string{"new", "reused"} {
				path := "/System/Protocol/" + strconv.Itoa(index)
				response, err := client.Get(proxy.URL + path)
				if err != nil {
					t.Fatal(err)
				}
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "protocol response" || response.Proto != wantClientProtocol || response.Header.Get("X-Observed-Upstream-Protocol") != wantUpstreamProtocol {
					t.Fatalf("actual response=%d proto=%s upstream=%s body=%q err=%v", response.StatusCode, response.Proto, response.Header.Get("X-Observed-Upstream-Protocol"), body, readErr)
				}
				entry := waitRequestDiagnosticsLog(t, app, site.ID, path)
				if entry.ClientProtocol != wantClientProtocol || entry.UpstreamProtocol != wantUpstreamProtocol || len(entry.UpstreamAttempts) != 1 || entry.UpstreamAttempts[0].Protocol != wantUpstreamProtocol || entry.UpstreamAttempts[0].ConnectionState != wantConnection {
					t.Fatalf("negotiated protocol was lost or confused with inbound protocol: %+v", entry.RequestDiagnostics)
				}
			}
		})
	}
}

func TestRequestProtocolRedirectKeepsEveryProtocolAndClearsFailedFinalAttempt(t *testing.T) {
	for _, failFinal := range []bool{false, true} {
		name := "http2_to_http11"
		if failFinal {
			name = "http2_to_unreachable"
		}
		t.Run(name, func(t *testing.T) {
			final := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("X-Observed-Upstream-Protocol", request.Proto)
				_, _ = io.WriteString(writer, "redirect response")
			}))
			defer final.Close()
			finalURL := final.URL
			if failFinal {
				final.Close()
			}
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Proto != "HTTP/2.0" {
					http.Error(writer, "expected HTTP/2", http.StatusInternalServerError)
					return
				}
				writer.Header().Set("Location", finalURL+"/final?token=never-persist")
				writer.WriteHeader(http.StatusMovedPermanently)
			}))
			upstream.EnableHTTP2 = true
			upstream.StartTLS()
			defer upstream.Close()
			app, site, proxy := newUpstreamAttemptsProxy(t, upstream.URL, finalURL)
			trustRequestProtocolUpstream(t, app, site.ID, upstream)
			response, err := proxy.Client().Get(proxy.URL + "/Videos/protocol/stream")
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				t.Fatal(readErr)
			}
			entry := waitRequestDiagnosticsLog(t, app, site.ID, "/Videos/protocol/stream")
			if entry.ClientProtocol != "HTTP/1.1" || len(entry.UpstreamAttempts) != 2 || entry.UpstreamAttempts[0].Protocol != "HTTP/2.0" || entry.UpstreamAttempts[0].ResponseStatusCode != http.StatusMovedPermanently {
				t.Fatalf("redirect initial protocol=%+v", entry.RequestDiagnostics)
			}
			wantProtocol, wantStatus := "HTTP/1.1", http.StatusOK
			if failFinal {
				wantProtocol, wantStatus = "", http.StatusBadGateway
			} else if string(body) != "redirect response" || response.Header.Get("X-Observed-Upstream-Protocol") != "HTTP/1.1" {
				t.Fatalf("final response=%q protocol=%s", body, response.Header.Get("X-Observed-Upstream-Protocol"))
			}
			if response.StatusCode != wantStatus || entry.UpstreamProtocol != wantProtocol || entry.UpstreamAttempts[1].Protocol != wantProtocol {
				t.Fatalf("final protocol inherited an earlier attempt: %+v status=%d", entry.RequestDiagnostics, response.StatusCode)
			}
		})
	}
}

func TestRequestProtocolFailoverTracksHTTP2FailureAndHTTP11Backup(t *testing.T) {
	primary := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Proto != "HTTP/2.0" {
			http.Error(writer, "expected HTTP/2", http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusBadGateway)
	}))
	primary.EnableHTTP2 = true
	primary.StartTLS()
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, request.Proto)
	}))
	defer backup.Close()
	primaryTarget := mustFailoverURL(t, primary.URL)
	backupTarget := mustFailoverURL(t, backup.URL)
	base := primary.Client().Transport.(*http.Transport).Clone()
	defer base.CloseIdleConnections()
	transport := &failoverTransport{base: base, state: newUpstreamFailoverState()}
	request, tracker := withUpstreamAttemptsTracker(failoverRequest(t, http.MethodGet, "/System/Protocol", primaryTarget, []*url.URL{primaryTarget, backupTarget}))
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "HTTP/1.1" {
		t.Fatalf("backup response=%d %q err=%v", response.StatusCode, body, readErr)
	}
	result := tracker.snapshot(time.Now(), response.StatusCode, nil, nil)
	if result.UpstreamProtocol != "HTTP/1.1" || len(result.UpstreamAttempts) != 2 || result.UpstreamAttempts[0].Protocol != "HTTP/2.0" || result.UpstreamAttempts[0].ResponseStatusCode != http.StatusBadGateway || result.UpstreamAttempts[1].Protocol != "HTTP/1.1" || result.RetryCount == nil || *result.RetryCount != 1 {
		t.Fatalf("failover lost attempt protocol attribution: %+v", result)
	}
}

func TestRequestProtocolCacheHitDoesNotFabricateUpstreamProtocol(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		upstreamRequests.Add(1)
		writer.Header().Set("Content-Type", "text/css")
		_, _ = io.WriteString(writer, "body")
	}))
	defer upstream.Close()
	app, site, proxy := newRequestDiagnosticsProxy(t, upstream.URL, newAssetCache(filepath.Join(t.TempDir(), "cache")))
	for index := range 2 {
		if err := app.db.ClearRequestLogs(); err != nil {
			t.Fatal(err)
		}
		response, err := proxy.Client().Get(proxy.URL + "/file/protocol.css")
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "body" {
			t.Fatalf("cache response=%d %q err=%v", response.StatusCode, body, readErr)
		}
		entry := waitRequestDiagnosticsLog(t, app, site.ID, "/file/protocol.css")
		if entry.ClientProtocol != "HTTP/1.1" {
			t.Fatalf("cache path lost actual inbound protocol: %+v", entry.RequestDiagnostics)
		}
		if index == 0 && (entry.UpstreamProtocol != "HTTP/1.1" || len(entry.UpstreamAttempts) != 1 || entry.CacheLookup != "miss") {
			t.Fatalf("cache fill protocol=%+v", entry.RequestDiagnostics)
		}
		if index == 1 && (entry.UpstreamProtocol != "" || len(entry.UpstreamAttempts) != 0 || entry.CacheLookup != "hit") {
			t.Fatalf("cache hit invented a current upstream protocol: %+v", entry.RequestDiagnostics)
		}
	}
	if upstreamRequests.Load() != 1 {
		t.Fatalf("cache did not avoid the second upstream request: %d", upstreamRequests.Load())
	}
}

func TestRequestProtocolSanitationWireAndLegacyCompatibility(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.0", "HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			value := RequestDiagnostics{
				DiagnosticsVersion: 1, ClientProtocol: protocol, UpstreamProtocol: protocol,
				UpstreamAttempts: []RequestUpstreamAttempt{{AttemptIndex: 1, Protocol: protocol}},
			}
			encoded := requestDiagnosticsJSON(value)
			parsed := parseRequestDiagnosticsJSON(encoded)
			if !validRequestDiagnosticsWire(value) || encoded == "" || parsed.ClientProtocol != protocol || parsed.UpstreamProtocol != protocol || len(parsed.UpstreamAttempts) != 1 || parsed.UpstreamAttempts[0].Protocol != protocol {
				t.Fatalf("valid protocol did not survive JSON/wire: %+v JSON=%q", parsed, encoded)
			}
		})
	}
	for _, invalid := range []string{"h2", "HTTP/2", "HTTP/9.9", "http/1.1", "HTTP/2.0\r\nX-Secret: private", strings.Repeat("a", requestDiagnosticsMaxJSONBytes+1)} {
		for _, field := range []string{"client", "upstream", "attempt"} {
			t.Run(field+"-"+strconv.Itoa(len(invalid)), func(t *testing.T) {
				value := RequestDiagnostics{DiagnosticsVersion: 1, UpstreamAttempts: []RequestUpstreamAttempt{{AttemptIndex: 1}}}
				switch field {
				case "client":
					value.ClientProtocol = invalid
				case "upstream":
					value.UpstreamProtocol = invalid
				case "attempt":
					value.UpstreamAttempts[0].Protocol = invalid
				}
				if validRequestDiagnosticsWire(value) {
					t.Fatal("invalid protocol accepted on Agent wire")
				}
				parsed := parseRequestDiagnosticsJSON(requestDiagnosticsJSON(value))
				if parsed.ClientProtocol != "" || parsed.UpstreamProtocol != "" || len(parsed.UpstreamAttempts) != 1 || parsed.UpstreamAttempts[0].Protocol != "" {
					t.Fatalf("invalid protocol retained by sanitation: %+v", parsed)
				}
			})
		}
	}
	for _, legacyJSON := range []string{"", `{"diagnostics_version":1,"response_status_code":200}`, `{"diagnostics_version":1,"upstream_attempts":[{"attempt_index":1,"response_status_code":200}]}`} {
		parsed := parseRequestDiagnosticsJSON(legacyJSON)
		if parsed.ClientProtocol != "" || parsed.UpstreamProtocol != "" || len(parsed.UpstreamAttempts) > 0 && parsed.UpstreamAttempts[0].Protocol != "" || !validRequestDiagnosticsWire(parsed) {
			t.Fatalf("old Agent/history invented a protocol or failed validation: %+v", parsed)
		}
	}
	current := RequestDiagnostics{DiagnosticsVersion: 1, ClientProtocol: "HTTP/2.0", UpstreamProtocol: "HTTP/1.1"}
	var oldController struct {
		DiagnosticsVersion int `json:"diagnostics_version"`
	}
	if err := json.Unmarshal([]byte(requestDiagnosticsJSON(current)), &oldController); err != nil || oldController.DiagnosticsVersion != 1 {
		t.Fatalf("additive fields broke old Controller JSON decoding: %+v error=%v", oldController, err)
	}
	legacyDecoder := json.NewDecoder(strings.NewReader(requestDiagnosticsJSON(current)))
	legacyDecoder.DisallowUnknownFields()
	if err := legacyDecoder.Decode(&oldController); err == nil {
		t.Fatal("legacy strict HTTP report decoding must require the Controller to be upgraded before new Agents")
	}
}

func TestRequestProtocolPersistenceAndIndependentWriteDisplayMasks(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "protocol privacy", PublicHost: "protocol.example.test", IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096"})
	if err != nil {
		t.Fatal(err)
	}
	event := requestLogEvent{
		RequestDiagnostics: RequestDiagnostics{
			DiagnosticsVersion: 1, ClientProtocol: "HTTP/2.0", UpstreamProtocol: "HTTP/1.1",
			UpstreamAttempts: []RequestUpstreamAttempt{{AttemptIndex: 1, Protocol: "HTTP/1.1"}},
		},
		SiteID: site.ID, SiteName: site.Name, ResourceCategory: requestLogCategoryAPI,
		StatusCode: http.StatusOK, Method: http.MethodGet, Path: "/protocol/persisted",
	}
	app.db.EnqueueRequestLog(event)
	entry := waitRequestDiagnosticsLog(t, app, site.ID, event.Path)
	if entry.ClientProtocol != "HTTP/2.0" || entry.UpstreamProtocol != "HTTP/1.1" || len(entry.UpstreamAttempts) != 1 || entry.UpstreamAttempts[0].Protocol != "HTTP/1.1" {
		t.Fatalf("protocol lost during persistence: %+v", entry.RequestDiagnostics)
	}
	settings := app.db.currentSystemSettings()
	settings.LogDisplayCategory, settings.LogDisplayBackendAddress = false, false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	entry = waitRequestDiagnosticsLog(t, app, site.ID, event.Path)
	if entry.ClientProtocol != "" || entry.UpstreamProtocol != "" || len(entry.UpstreamAttempts) != 1 || entry.UpstreamAttempts[0].Protocol != "" {
		t.Fatalf("hidden protocol leaked through display mask: %+v", entry.RequestDiagnostics)
	}
	var storedJSON string
	if err := app.db.db.QueryRow("SELECT diagnostics_json FROM request_logs WHERE path=?", event.Path).Scan(&storedJSON); err != nil {
		t.Fatal(err)
	}
	stored := parseRequestDiagnosticsJSON(storedJSON)
	if stored.ClientProtocol != "HTTP/2.0" || stored.UpstreamProtocol != "HTTP/1.1" || stored.UpstreamAttempts[0].Protocol != "HTTP/1.1" {
		t.Fatalf("display mask changed persisted protocol observations: %+v", stored)
	}
	settings.LogDisplayCategory, settings.LogDisplayBackendAddress = true, true
	settings.LogWriteCategory, settings.LogWriteBackendAddress = false, false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	event.Path = "/protocol/not-written"
	app.db.EnqueueRequestLog(event)
	entry = waitRequestDiagnosticsLog(t, app, site.ID, event.Path)
	if entry.ClientProtocol != "" || entry.UpstreamProtocol != "" || len(entry.UpstreamAttempts) != 1 || entry.UpstreamAttempts[0].Protocol != "" {
		t.Fatalf("disabled write fields persisted protocols: %+v", entry.RequestDiagnostics)
	}
	if err := app.db.db.QueryRow("SELECT diagnostics_json FROM request_logs WHERE path=?", event.Path).Scan(&storedJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedJSON, "protocol") {
		t.Fatalf("disabled protocol fields remained in database: %s", storedJSON)
	}
}
