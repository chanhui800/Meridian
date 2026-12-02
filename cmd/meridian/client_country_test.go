package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testCountryResolver(t *testing.T, country string) *clientCountryResolver {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "ip": strings.TrimPrefix(r.URL.Path, "/"), "country_code": country})
	}))
	t.Cleanup(server.Close)
	resolver, err := newClientCountryResolver(server.URL+"/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}

func TestClientCountryPolicyNormalizationAndMigration(t *testing.T) {
	app := newTestApp(t)
	settings := app.db.currentSystemSettings()
	if settings.ClientAccessEnabled || settings.ClientAccessAllowUnknown || settings.ClientAccessAllowedCountries != "CN" {
		t.Fatalf("unsafe defaults: %+v", settings)
	}
	settings.ClientAccessEnabled = true
	settings.ClientAccessAllowedCountries = " cn, us,CN "
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	loaded, err := app.db.loadSystemSettings()
	if err != nil || !loaded.ClientAccessEnabled || loaded.ClientAccessAllowedCountries != "CN,US" {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}
	for _, bad := range []string{"", "China", "ZZ", "CN;US", "CN,", "C1", "CN,未知"} {
		settings.ClientAccessAllowedCountries = bad
		if err := app.db.saveSystemSettings(settings); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestClientCountryAdmissionCountryAndUnknownDecisions(t *testing.T) {
	for _, country := range []string{"CN", "US", "HK", "MO", "TW", "SG", "JP", ""} {
		t.Run("country="+country, func(t *testing.T) {
			app := newTestApp(t)
			app.pm.clientCountries = testCountryResolver(t, country)
			settings := app.db.currentSystemSettings()
			request := httptest.NewRequest(http.MethodGet, "/System/Info", nil)
			request.RemoteAddr = "8.8.8.8:1234"
			if reason := app.pm.clientCountryAdmission(request); reason != "" {
				t.Fatal("disabled policy denied")
			}
			settings.ClientAccessEnabled = true
			if err := app.db.saveSystemSettings(settings); err != nil {
				t.Fatal(err)
			}
			reason := app.pm.clientCountryAdmission(request)
			want := "client_country_denied"
			if country == "CN" {
				want = ""
			} else if country == "" {
				want = "client_country_unknown"
			}
			if reason != want {
				t.Fatalf("reason=%q want=%q", reason, want)
			}
			settings.ClientAccessAllowUnknown = true
			if err := app.db.saveSystemSettings(settings); err != nil {
				t.Fatal(err)
			}
			if country == "" && app.pm.clientCountryAdmission(request) != "" {
				t.Fatal("unknown exception ignored")
			}
		})
	}
}

func TestClientCountryResolverRejectsUntrustedResults(t *testing.T) {
	for _, body := range []string{
		`{"success":true,"ip":"1.1.1.1","country_code":"CN"}`,
		`{"success":false,"ip":"8.8.8.8","country_code":"CN"}`,
		`{"success":true,"ip":"8.8.8.8","country_code":"ZZ"}`,
		`{"success":true,"country_code":"CN"}`,
		`{`, strings.Repeat("x", clientCountryResponseLimit+1),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) }))
		resolver, err := newClientCountryResolver(server.URL+"/{ip}", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if country := resolver.lookup(context.Background(), "8.8.8.8"); country != "" {
			t.Errorf("untrusted result %q => %s", body[:min(80, len(body))], country)
		}
		server.Close()
	}
	resolver := testCountryResolver(t, "CN")
	for _, address := range []string{"127.0.0.1", "10.0.0.1", "192.0.2.1", "::1", "fc00::1", "invalid"} {
		if country := resolver.lookup(context.Background(), address); country != "" {
			t.Errorf("special address %s => %s", address, country)
		}
	}
	if got := resolver.lookup(context.Background(), "::ffff:8.8.8.8"); got != "CN" {
		t.Fatalf("mapped IPv4=%q", got)
	}
	if got := resolver.lookup(context.Background(), "2606:4700:4700::1111"); got != "CN" {
		t.Fatalf("IPv6=%q", got)
	}
}

func TestClientCountryResolverEndpointAuthorityAndRedirects(t *testing.T) {
	for _, endpoint := range []string{
		"https://{ip}/country", "https://country-{ip}.example.test/lookup", "https://example.test:{ip}/lookup",
		"https://user:{ip}@example.test/lookup", "https://example.test/#lookup={ip}",
		"https://example.test/lookup", "https://example.test/{ip}/{ip}", "http://example.test/{ip}",
	} {
		if _, err := newClientCountryResolver(endpoint, nil); err == nil {
			t.Errorf("accepted endpoint %q", endpoint)
		}
	}
	var destinationHits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		destinationHits.Add(1)
		_, _ = fmt.Fprint(w, `{"success":true,"ip":"8.8.8.8","country_code":"CN"}`)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer source.Close()
	resolver, err := newClientCountryResolver(source.URL+"/?address={ip}", source.Client())
	if err != nil {
		t.Fatal(err)
	}
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "" || destinationHits.Load() != 0 {
		t.Fatalf("followed provider redirect: country=%q hits=%d", got, destinationHits.Load())
	}
	if source.Client().CheckRedirect != nil {
		t.Fatal("constructor mutated caller's client")
	}
}

func TestClientCountryResolverTimeoutIsUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	resolver, err := newClientCountryResolver(server.URL+"/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "" {
		t.Fatalf("timeout=%q", got)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("lookup deadline not bounded: %s", elapsed)
	}
}

func TestClientCountrySchema63MigrationDefaultsRemainDisabled(t *testing.T) {
	app := newTestApp(t)
	for _, column := range []string{"client_access_enabled", "client_access_allowed_countries", "client_access_allow_unknown"} {
		if _, err := app.db.db.Exec("ALTER TABLE system_settings DROP COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.db.db.Exec("PRAGMA user_version=63"); err != nil {
		t.Fatal(err)
	}
	if err := app.db.migrate(); err != nil {
		t.Fatal(err)
	}
	settings, err := app.db.loadSystemSettings()
	if err != nil || settings.ClientAccessEnabled || settings.ClientAccessAllowUnknown || settings.ClientAccessAllowedCountries != "CN" {
		t.Fatalf("migrated policy=%+v err=%v", settings, err)
	}
	var schema int
	if err := app.db.db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil || schema != databaseSchemaVersion {
		t.Fatalf("schema=%d err=%v", schema, err)
	}
}

func TestClientCountryResolverCoalescesAndBoundsWork(t *testing.T) {
	var requests atomic.Int32
	started := make(chan struct{}, 32)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		started <- struct{}{}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "ip": strings.TrimPrefix(r.URL.Path, "/"), "country_code": "CN"})
	}))
	defer server.Close()
	resolver, err := newClientCountryResolver(server.URL+"/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for i := 0; i < 20; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "CN" {
				t.Errorf("coalesced=%q", got)
			}
		}()
	}
	<-started
	for i := 1; i < clientCountryWorkers; i++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			resolver.lookup(context.Background(), fmt.Sprintf("9.9.9.%d", index))
		}(i)
	}
	for i := 1; i < clientCountryWorkers; i++ {
		<-started
	}
	if got := resolver.lookup(context.Background(), "1.1.1.1"); got != "" {
		t.Fatal("saturated resolver admitted unknown")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := resolver.lookup(ctx, "8.8.8.8"); got != "" {
		t.Fatal("canceled wait returned country")
	}
	close(release)
	group.Wait()
	if requests.Load() != clientCountryWorkers {
		t.Fatalf("requests=%d", requests.Load())
	}
	if resolver.lookup(context.Background(), "8.8.8.8") != "CN" || requests.Load() != clientCountryWorkers {
		t.Fatal("cached lookup refetched")
	}
}

func TestClientCountryAdmissionUsesTrustedClientIdentity(t *testing.T) {
	app := newTestApp(t)
	app.pm.clientCountries = testCountryResolver(t, "CN")
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "10.0.0.1:1234"
	request.Header.Set("X-Real-IP", "8.8.8.8")
	request.Header.Set("X-Forwarded-For", "8.8.8.8")
	request.Header.Set("CF-IPCountry", "CN")
	if app.pm.clientCountryAdmission(request) != "client_country_unknown" {
		t.Fatal("untrusted headers bypassed unknown identity")
	}
	trusted, err := parseTrustedProxyCIDRs("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	app.pm.SetTrustedProxies(trusted)
	if app.pm.clientCountryAdmission(request) != "" {
		t.Fatal("trusted normalized client was ignored")
	}
	request.Header.Set("X-Real-IP", "8.8.8.8, 1.1.1.1")
	if app.pm.clientCountryAdmission(request) != "client_country_unknown" {
		t.Fatal("comma chain accepted")
	}
	request.Header["X-Real-Ip"] = []string{"8.8.8.8", "1.1.1.1"}
	if app.pm.clientCountryAdmission(request) != "client_country_unknown" {
		t.Fatal("duplicate header accepted")
	}
}

func TestClientCountryPublicTrustedProxyRequiresClientIdentity(t *testing.T) {
	app := newTestApp(t)
	app.pm.clientCountries = testCountryResolver(t, "CN")
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	trusted, err := parseTrustedProxyCIDRs("8.8.8.8/32")
	if err != nil {
		t.Fatal(err)
	}
	app.pm.SetTrustedProxies(trusted)
	for _, test := range []struct {
		name   string
		values []string
	}{
		{name: "missing"},
		{name: "empty", values: []string{""}},
		{name: "invalid", values: []string{"invalid"}},
		{name: "comma chain", values: []string{"1.1.1.1, 9.9.9.9"}},
		{name: "duplicate", values: []string{"1.1.1.1", "9.9.9.9"}},
		{name: "duplicate same address", values: []string{"1.1.1.1", "1.1.1.1"}},
		{name: "address with port", values: []string{"1.1.1.1:1234"}},
		{name: "scoped IPv6", values: []string{"2001:4860:4860::8888%eth0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.RemoteAddr = "8.8.8.8:1234"
			request.Header["X-Real-Ip"] = test.values
			if reason := app.pm.clientCountryAdmission(request); reason != "client_country_unknown" {
				t.Fatalf("ambiguous trusted client identity used proxy country: %q", reason)
			}
		})
	}
	for _, value := range []string{"1.1.1.1", " ::ffff:1.1.1.1 "} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.RemoteAddr = "8.8.8.8:1234"
		request.Header.Set("X-Real-IP", value)
		if identity := clientCountryRequestIP(request, trusted); identity != "1.1.1.1" {
			t.Fatalf("canonical client=%q", identity)
		}
		if reason := app.pm.clientCountryAdmission(request); reason != "" {
			t.Fatalf("valid client identity denied: %q", reason)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "8.8.8.8:1234"
	if got := requestClientKey(request, trusted); got != "8.8.8.8" {
		t.Fatalf("country handling changed login key fallback: %q", got)
	}
	settings.ClientAccessAllowUnknown = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if reason := app.pm.clientCountryAdmission(request); reason != "" {
		t.Fatalf("explicit unknown opt-in ignored: %q", reason)
	}
}

func TestClientCountryProxyAdmissionBlocksBeforeUpstreamAndLogs(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	app := newTestApp(t)
	app.pm.clientCountries = testCountryResolver(t, "US")
	site, err := app.db.CreateSiteRecord(Site{Name: "country site", PublicHost: "country.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatal(err)
	}
	defer app.pm.StopSite(site.ID)
	app.pm.mu.RLock()
	instance := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/System/Info", "/socket", "/_meridian/dynamic/test"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.RemoteAddr = "8.8.8.8:1234"
		if path == "/socket" {
			request.Header.Set("Connection", "Upgrade")
			request.Header.Set("Upgrade", "websocket")
		}
		response := httptest.NewRecorder()
		instance.handler.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "client_country_denied") {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
	}
	if upstreamRequests.Load() != 0 {
		t.Fatal("denied request reached upstream")
	}
	logs, err := app.db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) == 0 {
		t.Fatalf("logs=%+v err=%v", logs, err)
	}
	for _, entry := range logs {
		if entry.StatusCode != http.StatusForbidden || entry.TerminationReason != "client_country_denied" {
			t.Fatalf("denial log=%+v", entry)
		}
	}
	settings.ClientAccessEnabled = false
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/System/Info", nil)
	request.RemoteAddr = "8.8.8.8:1234"
	response := httptest.NewRecorder()
	instance.handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || upstreamRequests.Load() != 1 {
		t.Fatalf("live disable status=%d upstream=%d", response.Code, upstreamRequests.Load())
	}
}

func TestClientCountryAgentLivePolicyAndHashCompatibility(t *testing.T) {
	config := AgentRuntimeConfig{SchemaVersion: 1, NodeGUID: "country-node", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t), Routes: []AgentSiteRoute{}}
	for _, version := range []string{"v1.9.28", "v1.9.61", "v1.11.18", "v1.11.21-pre1"} {
		before, err := agentConfigHashForVersion(config, version)
		if err != nil {
			t.Fatal(err)
		}
		config.ClientAccessPolicy = &AgentClientAccessPolicy{Version: 1, Enabled: true, AllowedCountries: "CN"}
		after, err := agentConfigHashForVersion(config, version)
		if err != nil || after != before {
			t.Fatalf("%s policy changed route hash", version)
		}
		config.ClientAccessPolicy = nil
	}
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	runtime.bundle = bundle
	bundle.manager.clientCountries = testCountryResolver(t, "US")
	config.ClientAccessPolicy = &AgentClientAccessPolicy{Version: 1, Enabled: true, AllowedCountries: "CN"}
	runtime.syncSiteTrafficLimits(config)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "8.8.8.8:1234"
	if reason := bundle.manager.clientCountryAdmission(request); reason != "client_country_denied" {
		t.Fatalf("Agent live enable=%q", reason)
	}
	config.ClientAccessPolicy.Enabled = false
	runtime.syncSiteTrafficLimits(config)
	if reason := bundle.manager.clientCountryAdmission(request); reason != "" {
		t.Fatalf("Agent live disable=%q", reason)
	}
}

func TestClientCountryAgentRouteAndAuthenticatedProbe(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "country-agent", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t), ProbeSecret: testEdgeRuntimeKey(t),
		ClientAccessPolicy: &AgentClientAccessPolicy{Version: 1, Enabled: true, AllowedCountries: "CN"},
		Routes: []AgentSiteRoute{{SiteID: 77, Host: "country.example.test", TargetURL: upstream.URL,
			Site: Site{Name: "country", PublicHost: "country.example.test", IngressMode: ingressModeHost, TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode}, FailoverTargets: "[]", StreamHostsRaw: "[]"}},
	}
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	bundle.manager.clientCountries = testCountryResolver(t, "US")
	request := httptest.NewRequest(http.MethodGet, "https://country.example.test/System/Info", nil)
	request.RemoteAddr = "8.8.8.8:1234"
	request.Header.Set("X-Meridian-Probe", config.ProbeSecret)
	response := httptest.NewRecorder()
	bundle.handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || upstreamRequests.Load() != 0 {
		t.Fatalf("Agent admitted foreign/probe-header request: %d", response.Code)
	}
	events := runtime.events.snapshot()
	if len(events) == 0 || events[0].TerminationReason != "client_country_denied" || !validRequestDiagnosticsWire(events[0].RequestDiagnostics) {
		t.Fatalf("Agent denial event=%+v", events)
	}
	for _, auth := range []bool{false, true} {
		request := httptest.NewRequest(http.MethodGet, "https://unassigned.example.test/.well-known/meridian-agent-health", nil)
		request.RemoteAddr = "8.8.8.8:1234"
		want := http.StatusNotFound
		if auth {
			request.Header.Set("X-Meridian-Probe", config.ProbeSecret)
			want = http.StatusOK
		}
		response := httptest.NewRecorder()
		bundle.handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("probe auth=%v code=%d", auth, response.Code)
		}
	}
}

func TestClientCountryControllerIngressAndCacheCannotBypass(t *testing.T) {
	for _, ingress := range []string{ingressModeHost, ingressModePath, ingressModePort} {
		t.Run(ingress, func(t *testing.T) {
			var upstreamRequests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamRequests.Add(1)
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", "5")
				_, _ = w.Write([]byte("image"))
			}))
			defer upstream.Close()
			app := newTestApp(t)
			app.pm.SetAssetCache(newAssetCache(t.TempDir()))
			app.pm.clientCountries = testCountryResolver(t, "US")
			trusted, err := parseTrustedProxyCIDRs("127.0.0.1/32,::1/128")
			if err != nil {
				t.Fatal(err)
			}
			app.pm.SetTrustedProxies(trusted)
			site := Site{ID: 19, Name: "country-cache", PublicHost: "country.example.test", IngressMode: ingress, TargetURL: upstream.URL, PlaybackMode: "direct", StreamHosts: "[]", UAMode: passthroughUAMode,
				AssetCacheEnabled: true, AssetCacheTTLSec: 3600, AssetCacheMaxBytes: 16 << 20, AssetCacheRules: "*/emby/Items/*/Images/*"}
			if ingress == ingressModePort {
				site.PublicHost = ""
				site.ListenPort = freePort(t)
				releasePort(site.ListenPort)
			}
			if ingress == ingressModePath {
				site.PublicHost = ""
				site.PathPrefix = "/country"
			}
			if err := app.pm.StartSite(site); err != nil {
				t.Fatal(err)
			}
			defer app.pm.StopSite(site.ID)
			router := app.publicHostRouter(http.NotFoundHandler())
			client := &http.Client{Timeout: 3 * time.Second}
			requestSite := func() *httptest.ResponseRecorder {
				requestPath := "/emby/Items/1/Images/Primary.jpg"
				if ingress == ingressModePath {
					requestPath = site.PathPrefix + requestPath
				}
				request := httptest.NewRequest(http.MethodGet, "http://country.example.test"+requestPath, nil)
				request.RemoteAddr = "8.8.8.8:1234"
				request.Header.Set("X-Real-IP", "8.8.8.8")
				response := httptest.NewRecorder()
				if ingress != ingressModePort {
					router.ServeHTTP(response, request)
					return response
				}
				request.URL.Host = "127.0.0.1:" + strconv.Itoa(site.ListenPort)
				request.RequestURI = ""
				actual, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer actual.Body.Close()
				response.WriteHeader(actual.StatusCode)
				for name, values := range actual.Header {
					response.Header()[name] = values
				}
				return response
			}
			if response := requestSite(); response.Code != http.StatusOK || response.Header().Get("X-Meridian-Cache") != "MISS" {
				t.Fatalf("warm status=%d header=%v", response.Code, response.Header())
			}
			if response := requestSite(); response.Code != http.StatusOK || response.Header().Get("X-Meridian-Cache") != "HIT" {
				t.Fatalf("hit status=%d header=%v", response.Code, response.Header())
			}
			if upstreamRequests.Load() != 1 {
				t.Fatalf("cache did not warm: %d", upstreamRequests.Load())
			}
			settings := app.db.currentSystemSettings()
			settings.ClientAccessEnabled = true
			if err := app.db.saveSystemSettings(settings); err != nil {
				t.Fatal(err)
			}
			if response := requestSite(); response.Code != http.StatusForbidden || response.Header().Get("X-Meridian-Cache") != "" {
				t.Fatalf("cache bypassed policy: %d %v", response.Code, response.Header())
			}
			if upstreamRequests.Load() != 1 {
				t.Fatal("denied request reached upstream")
			}
		})
	}
}

func TestClientCountryActivePolicyRemovesOldAgentAssignments(t *testing.T) {
	defaultTransport := http.DefaultTransport
	f := newSchedulerDNSFixture(t, false)
	if _, err := f.app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre1' WHERE id=?", f.node.ID); err != nil {
		t.Fatal(err)
	}
	settings := f.app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	schedulerTransport := http.DefaultTransport
	http.DefaultTransport = defaultTransport
	err := f.app.db.saveSystemSettings(settings)
	http.DefaultTransport = schedulerTransport
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.20' WHERE id=?", f.node.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.app.refreshSiteAssignments(f.now); err != nil {
		t.Fatal(err)
	}
	schedules, err := f.app.db.ListSiteNodeSchedules()
	if err != nil || len(schedules) != 1 || schedules[0].DesiredNodeID != 0 {
		t.Fatalf("old Agent remained eligible: %+v err=%v", schedules, err)
	}
}

func TestClientCountryActivationRejectsOldAgentsAndLaterAssignments(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "old-agent", Address: "203.0.113.10"}, now)
	if err != nil {
		t.Fatal(err)
	}
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	if err := app.db.saveSystemSettings(settings); err == nil || !strings.Contains(err.Error(), "requires Agent") {
		t.Fatalf("activation error=%v", err)
	}
	if app.db.currentSystemSettings().ClientAccessEnabled {
		t.Fatal("failed enable changed live policy")
	}
	if _, err := app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre1' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.20' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "scheduled country", PublicHost: "scheduled.example.test", IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:18096", PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err == nil || !strings.Contains(err.Error(), "requires Agent") {
		t.Fatalf("old-Agent assignment err=%v", err)
	}
}
