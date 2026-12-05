package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestPathTargetHTTPSNegotiatesHTTP2WithHTTP11Fallback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enableHTTP2 bool
		wantProto   string
	}{
		{name: "http2-origin", enableHTTP2: true, wantProto: "HTTP/2.0"},
		{name: "http11-fallback", enableHTTP2: false, wantProto: "HTTP/1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observedProtocol := make(chan string, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				observedProtocol <- request.Proto
				_, _ = io.WriteString(writer, request.Proto)
			}))
			server.EnableHTTP2 = tc.enableHTTP2
			pair := writeSelfSignedTestCert(t, "", "", "path-target.test")
			server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
			if !tc.enableHTTP2 {
				server.TLS.NextProtos = []string{"http/1.1"}
			}
			server.StartTLS()
			t.Cleanup(server.Close)
			port := server.Listener.Addr().(*net.TCPAddr).Port
			policies := pathTargetTestPolicy(t)
			runtime := newDynamicRuntime()
			runtime.selfTargets.Store(policies)
			base := newConfiguredProxyTransport(true)
			base.TLSClientConfig.RootCAs = http2TestRootCAs(t, pair)
			guard, err := newPathTargetTransport(base, pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
			}), &runtime.selfTargets, func(ctx context.Context, network, address string) (net.Conn, error) {
				_, requestedPort, splitErr := net.SplitHostPort(address)
				if splitErr != nil || requestedPort != strconv.Itoa(port) {
					return nil, fmt.Errorf("unexpected pinned path-target authority %q", address)
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(guard.CloseIdleConnections)
			request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://path-target.test:%d/probe", port), nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := guard.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil || response.Proto != tc.wantProto || string(body) != tc.wantProto {
				t.Fatalf("path-target response=%s body=%q err=%v; want %s", response.Proto, body, readErr, tc.wantProto)
			}
			if got := <-observedProtocol; got != tc.wantProto {
				t.Fatalf("path-target upstream negotiated %s, want %s", got, tc.wantProto)
			}
		})
	}
}

type pathTargetResolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (f pathTargetResolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

type pathTargetDialCapture struct {
	mu        sync.Mutex
	addresses []string
}

func (c *pathTargetDialCapture) dial(_ context.Context, _, address string) (net.Conn, error) {
	c.mu.Lock()
	c.addresses = append(c.addresses, address)
	c.mu.Unlock()
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		request, err := http.ReadRequest(bufio.NewReader(server))
		if err != nil {
			return
		}
		_ = request.Body.Close()
		_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}()
	return client, nil
}

func (c *pathTargetDialCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.addresses...)
}

func pathTargetTestPolicy(t *testing.T, localAddresses ...net.Addr) *dynamicSelfTargetPolicy {
	t.Helper()
	policy, err := newDynamicSelfTargetPolicy("panel.example.com", 9090, []Site{{PublicHost: "media.example.com"}}, func() ([]net.Addr, error) {
		return append([]net.Addr(nil), localAddresses...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func pathTargetTestRoundTripper(t *testing.T, resolver dynamicIPResolver, policy *dynamicSelfTargetPolicy, dial dynamicDialContextFunc) *pathTargetTransport {
	t.Helper()
	runtime := newDynamicRuntime()
	runtime.selfTargets.Store(policy)
	base := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		return url.Parse("http://proxy.example.com:3128")
	}}
	guarded, err := newPathTargetTransport(base, resolver, &runtime.selfTargets, dial)
	if err != nil {
		t.Fatal(err)
	}
	guarded.transport.DisableKeepAlives = true
	t.Cleanup(guarded.CloseIdleConnections)
	return guarded
}

func pathTargetTestRequest(target string) *http.Request {
	request, _ := http.NewRequest(http.MethodGet, target, nil)
	return request
}

// pathTargetTestPublicURL maps an httptest listener to a synthetic public
// hostname/IP. Production validation remains unchanged: the test-only dialer
// translates only the pinned synthetic address back to the local listener.
func pathTargetTestPublicURL(t *testing.T, app *App, serverURL string) string {
	t.Helper()
	pathTargetTestConfigureApp(t, app)
	return pathTargetTestAliasURL(t, serverURL)
}

func pathTargetTestConfigureApp(t *testing.T, app *App) {
	t.Helper()
	if app == nil || app.pm == nil || app.pm.dynamicRuntime == nil {
		t.Fatal("path-target test app must have an initialized proxy manager")
	}
	if app.pm.dynamicRuntime.selfTargets.Load() == nil {
		if err := app.pm.ConfigureDynamicDiscovery(nil, "panel.example.test", 9090, nil); err != nil {
			t.Fatalf("initialize path-target self-target policy: %v", err)
		}
	}
	pathTargetTestConfigureAppEgress(app)
}

func pathTargetTestAliasURL(t *testing.T, serverURL string) string {
	t.Helper()
	target, err := url.Parse(serverURL)
	if err != nil || target == nil || target.Scheme != "http" || target.Port() == "" {
		t.Fatalf("parse httptest target %q: %v", serverURL, err)
	}
	if ip := net.ParseIP(target.Hostname()); ip == nil || !ip.IsLoopback() {
		t.Fatalf("test upstream %q is not a loopback httptest listener", serverURL)
	}
	target.Host = net.JoinHostPort("path-target.test", target.Port())
	return target.String()
}

func pathTargetTestConfigureAppEgress(app *App) {
	app.pm.dynamicRuntime.resolver = pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	})
	app.pm.pathTargetDialer = pathTargetTestDialer
}

func pathTargetTestDialer(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, splitErr := net.SplitHostPort(address)
	if splitErr != nil || host != "8.8.8.8" {
		return nil, fmt.Errorf("test dialer received unexpected pinned target %q", address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
}

func pathTargetTestConfigureEdgeRuntime(runtime *edgeAgentRuntime) {
	runtime.resolver = pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	})
	runtime.pathTargetDialer = pathTargetTestDialer
}

func TestPathTargetTransportRejectsPrivateAndSpecialIPLiteralTargets(t *testing.T) {
	for _, target := range []string{
		"http://127.0.0.1/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://192.168.0.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://[::1]/",
		"http://[fc00::1]/",
		"http://[fe80::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://224.0.0.1/",
		"http://240.0.0.1/",
	} {
		t.Run(target, func(t *testing.T) {
			dial := &pathTargetDialCapture{}
			resolver := pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
				t.Fatal("IP literal unexpectedly triggered DNS")
				return nil, nil
			})
			guarded := pathTargetTestRoundTripper(t, resolver, pathTargetTestPolicy(t), dial.dial)
			if _, err := guarded.RoundTrip(pathTargetTestRequest(target)); err == nil {
				t.Fatalf("RoundTrip(%q) unexpectedly succeeded", target)
			}
			if got := dial.snapshot(); len(got) != 0 {
				t.Fatalf("blocked target was dialed at %v", got)
			}
		})
	}
}

func TestPathTargetTransportRejectsDNSWithAnyNonPublicAnswer(t *testing.T) {
	for _, answers := range [][]net.IPAddr{
		{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("127.0.0.1")}},
		{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("169.254.169.254")}},
		{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("fc00::1")}},
	} {
		dial := &pathTargetDialCapture{}
		resolver := pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
			return answers, nil
		})
		guarded := pathTargetTestRoundTripper(t, resolver, pathTargetTestPolicy(t), dial.dial)
		if _, err := guarded.RoundTrip(pathTargetTestRequest("http://media.example.net:8080/video")); err == nil {
			t.Fatalf("mixed DNS answer set %v unexpectedly succeeded", answers)
		}
		if got := dial.snapshot(); len(got) != 0 {
			t.Fatalf("mixed DNS answer set was dialed at %v", got)
		}
	}
}

func TestPathTargetTransportRejectsPublicIPAssignedToLocalInterface(t *testing.T) {
	localIP := net.ParseIP("8.8.8.8")
	policy := pathTargetTestPolicy(t, &net.IPNet{IP: localIP, Mask: net.CIDRMask(32, 32)})
	dial := &pathTargetDialCapture{}
	guarded := pathTargetTestRoundTripper(t, pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: localIP}}, nil
	}), policy, dial.dial)
	if _, err := guarded.RoundTrip(pathTargetTestRequest("http://media.example.net:8080/video")); err == nil {
		t.Fatal("public address assigned to a local interface unexpectedly succeeded")
	}
	if got := dial.snapshot(); len(got) != 0 {
		t.Fatalf("local interface address was dialed at %v", got)
	}
}

func TestPathTargetTransportPinsPublicDNSAnswersForDialAndPreservesHost(t *testing.T) {
	dial := &pathTargetDialCapture{}
	var lookups int
	resolver := pathTargetResolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
		lookups++
		if host != "media.example.net" {
			t.Fatalf("resolver host=%q, want media.example.net", host)
		}
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	})
	guarded := pathTargetTestRoundTripper(t, resolver, pathTargetTestPolicy(t), dial.dial)
	request := pathTargetTestRequest("http://media.example.net:8080/video?q=1")
	response, err := guarded.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("response=%d body=%q err=%v", response.StatusCode, body, readErr)
	}
	if got := dial.snapshot(); len(got) != 1 || got[0] != "8.8.8.8:8080" {
		t.Fatalf("dial addresses=%v, want pinned public IP 8.8.8.8:8080", got)
	}
	if lookups != 1 {
		t.Fatalf("DNS lookups=%d, want one validated lookup", lookups)
	}
	if guarded.transport.Proxy != nil {
		t.Fatal("path-target transport retained ProxyFromEnvironment")
	}
}

func TestPathTargetTransportPinsPublicIPv4AndIPv6Literals(t *testing.T) {
	for _, test := range []struct {
		target string
		want   string
	}{
		{target: "http://8.8.8.8:8080/video", want: "8.8.8.8:8080"},
		{target: "http://[2001:4860:4860::8888]:8080/video", want: "[2001:4860:4860::8888]:8080"},
	} {
		t.Run(test.target, func(t *testing.T) {
			dial := &pathTargetDialCapture{}
			resolver := pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
				t.Fatal("IP literal unexpectedly triggered DNS")
				return nil, nil
			})
			guarded := pathTargetTestRoundTripper(t, resolver, pathTargetTestPolicy(t), dial.dial)
			response, err := guarded.RoundTrip(pathTargetTestRequest(test.target))
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if got := dial.snapshot(); len(got) != 1 || got[0] != test.want {
				t.Fatalf("dial addresses=%v, want %s", got, test.want)
			}
		})
	}
}

func TestPathTargetTransportRevalidatesDNSOnEveryRequestAndBlocksRebinding(t *testing.T) {
	dial := &pathTargetDialCapture{}
	var lookups int
	resolver := pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		lookups++
		if lookups == 1 {
			return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	})
	guarded := pathTargetTestRoundTripper(t, resolver, pathTargetTestPolicy(t), dial.dial)
	first, err := guarded.RoundTrip(pathTargetTestRequest("http://media.example.net:8080/video"))
	if err != nil {
		t.Fatalf("first RoundTrip: %v", err)
	}
	_, _ = io.Copy(io.Discard, first.Body)
	_ = first.Body.Close()
	if _, err := guarded.RoundTrip(pathTargetTestRequest("http://media.example.net:8080/video")); err == nil {
		t.Fatal("second request succeeded after DNS changed to link-local metadata")
	}
	if got := dial.snapshot(); len(got) != 1 || got[0] != "8.8.8.8:8080" {
		t.Fatalf("dial addresses=%v, want only first validated public address", got)
	}
	if lookups != 2 {
		t.Fatalf("DNS lookups=%d, want each request to resolve and revalidate", lookups)
	}
}

func TestPathTargetTransportRejectsSelfHostAlias(t *testing.T) {
	dial := &pathTargetDialCapture{}
	guarded := pathTargetTestRoundTripper(t, pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}), pathTargetTestPolicy(t), dial.dial)
	if _, err := guarded.RoundTrip(pathTargetTestRequest("https://media.example.com/video")); err == nil {
		t.Fatal("configured site host unexpectedly reached through path-target")
	}
	if got := dial.snapshot(); len(got) != 0 {
		t.Fatalf("self-target alias was dialed at %v", got)
	}
}

func TestPathTargetDialUsesOneBudgetAndLeavesFullTimeoutForLastAddress(t *testing.T) {
	var attemptDeadlines []time.Duration
	guarded := pathTargetTestRoundTripper(t, pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("1.1.1.1")}}, nil
	}), pathTargetTestPolicy(t), func(ctx context.Context, _, address string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, fmt.Errorf("dial attempt for %s has no deadline", address)
		}
		attemptDeadlines = append(attemptDeadlines, time.Until(deadline))
		host, _, _ := net.SplitHostPort(address)
		if host == "8.8.8.8" {
			return nil, fmt.Errorf("simulated blackholed first address")
		}
		client, peer := net.Pipe()
		t.Cleanup(func() { _ = client.Close(); _ = peer.Close() })
		return client, nil
	})
	target := pathTargetTestRequest("http://media.example.net:8080/video").URL
	resolved, err := guarded.resolveTarget(context.Background(), target)
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	ctx := context.WithValue(context.Background(), pathTargetResolvedAddressesContextKey{}, resolved)
	conn, err := guarded.dialContext(ctx, "tcp", "media.example.net:8080")
	if err != nil {
		t.Fatalf("dial pinned addresses: %v", err)
	}
	_ = conn.Close()
	if len(attemptDeadlines) != 2 {
		t.Fatalf("dial attempts=%d, want one per validated address", len(attemptDeadlines))
	}
	if attemptDeadlines[0] <= time.Second || attemptDeadlines[0] > dynamicPinnedFallbackAttemptTimeout+250*time.Millisecond {
		t.Fatalf("first address deadline=%s, want the short fallback limit", attemptDeadlines[0])
	}
	if attemptDeadlines[1] < 20*time.Second || attemptDeadlines[1] > dynamicPinnedDialTimeout+250*time.Millisecond {
		t.Fatalf("last address deadline=%s, want the remaining overall dial budget", attemptDeadlines[1])
	}
}

func TestPathTargetWebSocketDialBoundsDNSResolution(t *testing.T) {
	var observedDeadline time.Time
	guarded := pathTargetTestRoundTripper(t, pathTargetResolverFunc(func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		observedDeadline, _ = ctx.Deadline()
		return nil, fmt.Errorf("stop after observing the DNS deadline")
	}), pathTargetTestPolicy(t), (&pathTargetDialCapture{}).dial)
	target, err := url.Parse("https://media.example.net/video")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guarded.dialTarget(context.Background(), target, "tcp"); err == nil {
		t.Fatal("dialTarget unexpectedly succeeded without DNS answers")
	}
	remaining := time.Until(observedDeadline)
	if observedDeadline.IsZero() || remaining <= 0 || remaining > dynamicDNSResolutionTimeout {
		t.Fatalf("WebSocket target resolution deadline remaining=%s, want (0,%s]", remaining, dynamicDNSResolutionTimeout)
	}
}

func TestPathTargetTransportRejectsMissingPolicy(t *testing.T) {
	runtime := newDynamicRuntime()
	guarded, err := newPathTargetTransport(&http.Transport{}, pathTargetResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}), &runtime.selfTargets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guarded.RoundTrip(pathTargetTestRequest("http://media.example.net/video")); err == nil {
		t.Fatal("request without a destination policy unexpectedly succeeded")
	}
}

func TestNormalizedPathTargetAuthorityRejectsInvalidSchemeAndAuthority(t *testing.T) {
	for _, target := range []*url.URL{
		{Scheme: "file", Host: "media.example.net"},
		{Scheme: "http", Host: "media.example.net:", Path: "/"},
		{Scheme: "http", Host: "[fe80::1%25eth0]"},
		{Scheme: "https", Host: "user@media.example.net"},
	} {
		if _, _, _, err := normalizedPathTargetAuthority(target); err == nil {
			t.Fatalf("normalizedPathTargetAuthority(%q) unexpectedly succeeded", target.String())
		}
	}
	if !pathTargetHostnameIsLocal("sub.LOCALHOST.") {
		t.Fatal("subdomain of localhost was not rejected")
	}
}
