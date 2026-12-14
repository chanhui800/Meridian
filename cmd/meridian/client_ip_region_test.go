package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientIPRegionResolverClassifiesLocalAddresses(t *testing.T) {
	resolver, err := newClientIPRegionResolver("off", nil)
	if err != nil || resolver != nil {
		t.Fatalf("disabled resolver=%#v err=%v", resolver, err)
	}
	if _, got := clientIPRegionStatic("127.0.0.1"); got != clientIPRegionLocal {
		t.Fatalf("loopback region=%q", got)
	}
	if _, got := clientIPRegionStatic("203.0.113.10"); got != clientIPRegionLocal {
		t.Fatalf("documentation region=%q", got)
	}
	if _, got := clientIPRegionStatic("not-an-ip"); got != clientIPRegionUnknown {
		t.Fatalf("invalid region=%q", got)
	}
}

func TestClientIPRegionResolverFetchesAndCaches(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/8.8.8.8" {
			t.Errorf("path=%q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"success":true,"country":"美国","region":"加利福尼亚州","city":"圣何塞"}`)
	}))
	defer server.Close()
	resolver, err := newClientIPRegionResolver(server.URL+"/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if got := resolver.lookup("8.8.8.8"); got != clientIPRegionPending {
		t.Fatalf("first lookup=%q", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := resolver.lookup("8.8.8.8"); got == "美国 · 加利福尼亚州 · 圣何塞" {
			if requests.Load() != 1 {
				t.Fatalf("requests=%d, want 1", requests.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("region lookup did not complete; requests=%d", requests.Load())
}

func TestClientIPRegionResolverDefaultEndpointsAndValidation(t *testing.T) {
	resolver, err := newClientIPRegionResolver("", nil)
	if err != nil {
		t.Fatalf("default resolver err=%v", err)
	}
	if len(resolver.endpoints) != 2 {
		t.Fatalf("default endpoints len=%d, want 2", len(resolver.endpoints))
	}
	if resolver.endpoints[0].template != defaultClientIPRegionEndpoint {
		t.Fatalf("primary=%q, want %q", resolver.endpoints[0].template, defaultClientIPRegionEndpoint)
	}
	if resolver.endpoints[1].template != defaultClientIPRegionFallbackEndpoint {
		t.Fatalf("fallback=%q, want %q", resolver.endpoints[1].template, defaultClientIPRegionFallbackEndpoint)
	}
	for _, bad := range []string{
		"http://example.test/get?ip={ip}",
		"https://{ip}/get",
		"https://ip9.com.cn/get",
		"https://ip9.com.cn/get?ip={ip}&b={ip}",
	} {
		if _, err := newClientIPRegionResolver(bad, nil); err == nil {
			t.Errorf("accepted invalid endpoint %q", bad)
		}
	}
	if _, err := newClientIPRegionResolver(defaultClientIPRegionFallbackEndpoint, nil); err != nil {
		t.Fatalf("expected explicit ip-api.com HTTP endpoint to be accepted, got %v", err)
	}
}

func TestClientIPRegionResolverParsesIP9AndFallsBackToIPAPI(t *testing.T) {
	var primaryHits, fallbackHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		ip := r.URL.Query().Get("ip")
		w.Header().Set("Content-Type", "application/json")
		switch ip {
		case "223.5.5.5":
			_, _ = fmt.Fprint(w, `{"ret":200,"data":{"ip":"223.5.5.5","country":"中国","country_code":"cn","prov":"浙江","city":"杭州","isp":"阿里云"}}`)
		case "2001:4860:4860::8888":
			_, _ = fmt.Fprint(w, `{"ret":200,"data":{"ip":"2001:4860:4860::8888","country":"美国","country_code":"us","prov":"","city":"","isp":"Google"}}`)
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, `{"ret":500}`)
		}
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/1.1.1.1") {
			_, _ = fmt.Fprint(w, `{"status":"success","country":"Australia","regionName":"New South Wales","city":"Sydney","isp":"Cloudflare, Inc.","org":"APNIC and Cloudflare DNS Resolver project","as":"AS13335 Cloudflare, Inc."}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"fail","message":"reserved range"}`)
	}))
	defer fallback.Close()

	ep1, err := parseClientIPRegionEndpoint(primary.URL+"/get?ip={ip}", false)
	if err != nil {
		t.Fatal(err)
	}
	ep2, err := parseClientIPRegionEndpoint(fallback.URL+"/json/{ip}?fields=status,message,country,regionName,city,isp,as,org", true)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &clientIPRegionResolver{
		endpoints: []clientIPRegionEndpoint{ep1, ep2},
		client:    primary.Client(),
		cache:     make(map[string]clientIPRegionCacheEntry),
		inflight:  make(map[string]struct{}),
	}

	gotCN, err := resolver.fetch("223.5.5.5")
	if err != nil || gotCN != "中国 · 浙江 · 杭州 · 阿里云" {
		t.Fatalf("ip9 CN=%q err=%v", gotCN, err)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("fallback should not be called on primary hit, got %d", fallbackHits.Load())
	}

	gotV6, err := resolver.fetch("2001:4860:4860::8888")
	if err != nil || gotV6 != "美国 · Google" {
		t.Fatalf("ip9 IPv6=%q err=%v", gotV6, err)
	}

	gotFallback, err := resolver.fetch("1.1.1.1")
	if err != nil || gotFallback != "Australia · New South Wales · Sydney · Cloudflare, Inc." {
		t.Fatalf("fallback ip-api=%q err=%v", gotFallback, err)
	}
	if primaryHits.Load() != 3 || fallbackHits.Load() != 1 {
		t.Fatalf("hits primary=%d fallback=%d, want 3/1", primaryHits.Load(), fallbackHits.Load())
	}

	// Mismatched IP in ip9 response must be rejected.
	if _, err := parseClientIPRegionResponse([]byte(`{"ret":200,"data":{"ip":"9.9.9.9","country":"中国"}}`), "8.8.8.8"); err == nil {
		t.Fatalf("expected IP mismatch in ip9 response to be rejected")
	}
}

func TestClientCountryResolverParsesIP9Response(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := r.URL.Query().Get("ip")
		w.Header().Set("Content-Type", "application/json")
		switch ip {
		case "223.5.5.5":
			_, _ = fmt.Fprint(w, `{"ret":200,"data":{"ip":"223.5.5.5","country":"中国","country_code":"cn","prov":"浙江","city":"杭州"}}`)
		case "2001:4860:4860::8888":
			_, _ = fmt.Fprint(w, `{"ret":200,"data":{"ip":"2001:4860:4860::8888","country":"美国","country_code":"us"}}`)
		case "8.8.4.4":
			_, _ = fmt.Fprint(w, `{"ret":200,"data":{"ip":"1.1.1.1","country":"中国","country_code":"cn"}}`)
		default:
			_, _ = fmt.Fprint(w, `{"ret":500,"data":{"ip":"8.8.8.8","country_code":"cn"}}`)
		}
	}))
	defer server.Close()

	resolver, err := newClientCountryResolver(server.URL+"/get?ip={ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if got := resolver.lookup(context.Background(), "223.5.5.5"); got != "CN" {
		t.Fatalf("ip9 IPv4 country=%q, want CN", got)
	}
	if got := resolver.lookup(context.Background(), "2001:4860:4860::8888"); got != "US" {
		t.Fatalf("ip9 IPv6 country=%q, want US", got)
	}
	if got := resolver.lookup(context.Background(), "8.8.4.4"); got != "" {
		t.Fatalf("ip9 mismatched IP country=%q, want empty", got)
	}
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "" {
		t.Fatalf("ip9 ret!=200 country=%q, want empty", got)
	}
}

func TestClientIPRegionResolverQueuesMoreThanEightConcurrentIPsWithoutDropping(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		time.Sleep(15 * time.Millisecond)
		ip := r.URL.Query().Get("ip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ret":200,"data":{"ip":%q,"country":"中国","prov":"广东","city":"深圳","isp":"电信"}}`, ip)
	}))
	defer server.Close()

	resolver, err := newClientIPRegionResolver(server.URL+"/get?ip={ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}

	ips := make([]string, 20)
	for i := range ips {
		ips[i] = fmt.Sprintf("1.2.3.%d", i+1)
		if got := resolver.lookup(ips[i]); got != clientIPRegionPending {
			t.Fatalf("initial lookup(%s)=%q, want %q", ips[i], got, clientIPRegionPending)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, ip := range ips {
			got := resolver.lookup(ip)
			if got == clientIPRegionUnknown {
				t.Fatalf("ip %s was dropped to %q instead of queued", ip, got)
			}
			if got != "中国 · 广东 · 深圳 · 电信" {
				allDone = false
				break
			}
		}
		if allDone {
			if maxInFlight.Load() > clientIPRegionMaxWorkers {
				t.Fatalf("max concurrent workers=%d, want <= %d", maxInFlight.Load(), clientIPRegionMaxWorkers)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for 20 queued IP lookups to finish")
}

func TestHandleRequestLogRegionsEndpointAndPrefetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := r.URL.Query().Get("ip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ret":200,"data":{"ip":%q,"country":"中国","prov":"上海","city":"上海","isp":"联通"}}`, ip)
	}))
	defer server.Close()

	resolver, err := newClientIPRegionResolver(server.URL+"/get?ip={ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(filepath.Join(t.TempDir(), "ip-region-prefetch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.onRequestLogClientIP = resolver.prefetch
	site, err := db.CreateSite("Region Site", freePort(t), "https://origin.example.com", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID:           site.ID,
		SiteName:         site.Name,
		ResourceCategory: requestLogCategoryAPI,
		StatusCode:       http.StatusOK,
		ClientIP:         "114.114.114.114",
		Method:           http.MethodGet,
		Path:             "/System/Info",
	})

	app := &App{db: db, clientIPRegions: resolver}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodPost, "/api/request-logs/regions", strings.NewReader(`{"ips":["114.114.114.114","127.0.0.1","114.114.114.114"]}`))
		rec := httptest.NewRecorder()
		app.handleRequestLogRegions(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "中国 · 上海 · 联通") && strings.Contains(body, clientIPRegionLocal) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("prefetched IP region did not resolve via /api/request-logs/regions")
}
