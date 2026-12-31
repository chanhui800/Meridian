package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPathPrefixPlaybackClassificationHelpers(t *testing.T) {
	t.Run("stripKnownSitePathPrefixes enforces segment boundaries and repeats", func(t *testing.T) {
		cases := []struct {
			path     string
			prefixes []string
			want     string
		}{
			{path: "/mysite/videos/42/stream", prefixes: []string{"/mysite"}, want: "/videos/42/stream"},
			{path: "/MySite/Videos/42/stream", prefixes: []string{"/mysite"}, want: "/Videos/42/stream"},
			{path: "/mysite/mysite/videos/42/stream", prefixes: []string{"/mysite"}, want: "/videos/42/stream"},
			{path: "/mysite/emby/videos/42/stream", prefixes: []string{"/mysite"}, want: "/emby/videos/42/stream"},
			{path: "/mysite-other/videos/42/stream", prefixes: []string{"/mysite"}, want: "/mysite-other/videos/42/stream"},
			{path: "/other/videos/42/stream", prefixes: []string{"/mysite"}, want: "/other/videos/42/stream"},
			{path: "/mysite", prefixes: []string{"/mysite"}, want: "/"},
		}
		for _, tc := range cases {
			if got := stripKnownSitePathPrefixes(tc.path, tc.prefixes...); got != tc.want {
				t.Fatalf("stripKnownSitePathPrefixes(%q, %v) = %q, want %q", tc.path, tc.prefixes, got, tc.want)
			}
		}
	})

	t.Run("isPlaybackRequestWithPrefixes matches prefixed playback routes without broadening APIs", func(t *testing.T) {
		cases := []struct {
			path     string
			prefixes []string
			want     bool
		}{
			{path: "/mysite/videos/42/stream", prefixes: []string{"/mysite"}, want: true},
			{path: "/mysite/audio/42/universal", prefixes: []string{"/mysite"}, want: true},
			{path: "/mysite/livetv/live.ts", prefixes: []string{"/mysite"}, want: true},
			{path: "/mysite/items/42/download", prefixes: []string{"/mysite"}, want: true},
			{path: "/mysite/emby/videos/42/stream", prefixes: []string{"/mysite"}, want: true},
			{path: "/mysite/mysite/videos/42/stream", prefixes: []string{"/mysite"}, want: true},
			{path: "/jellyfin/videos/42/stream", prefixes: nil, want: true},
			{path: "/videos/42/stream", prefixes: []string{"/videos"}, want: true},
			{path: "/other/videos/42/stream", prefixes: []string{"/mysite"}, want: false},
			{path: "/mysite/Users/AuthenticateByName", prefixes: []string{"/mysite"}, want: false},
		}
		for _, tc := range cases {
			if got := isPlaybackRequestWithPrefixes(tc.path, tc.prefixes...); got != tc.want {
				t.Fatalf("isPlaybackRequestWithPrefixes(%q, %v) = %t, want %t", tc.path, tc.prefixes, got, tc.want)
			}
		}
	})

	t.Run("request log classification recognizes prefixed stream and playbackinfo", func(t *testing.T) {
		streamReq := httptest.NewRequest(http.MethodGet, "https://panel.example/mysite/videos/42/stream", nil)
		if got := classifyRequestLogResourceWithPrefixes(streamReq, "/mysite"); got != requestLogCategoryStream {
			t.Fatalf("stream category = %q, want %q", got, requestLogCategoryStream)
		}
		infoReq := httptest.NewRequest(http.MethodPost, "https://panel.example/mysite/Items/42/PlaybackInfo", nil)
		if got := classifyRequestLogResourceWithPrefixes(infoReq, "/mysite"); got != requestLogCategoryPlayback {
			t.Fatalf("playbackinfo category = %q, want %q", got, requestLogCategoryPlayback)
		}
		apiReq := httptest.NewRequest(http.MethodGet, "https://panel.example/mysite/Users/Me", nil)
		if got := classifyRequestLogResourceWithPrefixes(apiReq, "/mysite"); got != requestLogCategoryAPI {
			t.Fatalf("api category = %q, want %q", got, requestLogCategoryAPI)
		}
	})
}

func TestPathPrefixSiteInternallyFollowsUpstreamPlaybackRedirects(t *testing.T) {
	runCase := func(t *testing.T, name, targetBasePath, requestPath string, wantStatus int, wantBody string, wantDynamicDial bool) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t)
			if err := app.pm.ConfigureDynamicDiscovery([]byte(strings.Repeat("p", 32)), "panel.example", 9090, nil); err != nil {
				t.Fatalf("ConfigureDynamicDiscovery: %v", err)
			}
			captures := make(chan redirectRuntimeDialCapture, 4)
			app.pm.dynamicRuntime.resolver = dynamicIPResolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
				if host == "media.example.com" || host == "cdn2.example.com" {
					return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
				}
				return nil, fmt.Errorf("unexpected host %q", host)
			})
			app.pm.dynamicTransportFactory = redirectRuntimeFactory(captures, func(req *http.Request) string {
				if req.Host == "media.example.com:443" && req.URL.Path == "/hop1" {
					return "HTTP/1.1 302 Found\r\nLocation: https://cdn2.example.com/final.mkv\r\nContent-Length: 0\r\n\r\n"
				}
				return "HTTP/1.1 206 Partial Content\r\nContent-Type: video/x-matroska\r\nContent-Range: bytes 0-7/100\r\nContent-Length: 8\r\n\r\nstreamok"
			})

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/multihop") {
					w.Header().Set("Location", "https://media.example.com/hop1")
					w.WriteHeader(http.StatusFound)
					return
				}
				w.Header().Set("Location", "https://media.example.com/movie.mkv")
				w.WriteHeader(http.StatusFound)
			}))
			defer upstream.Close()

			site, err := app.db.CreateSiteRecord(Site{
				Name:                "path-prefix-playback",
				IngressMode:         ingressModePath,
				PathPrefix:          "/mysite",
				TargetURL:           upstream.URL + targetBasePath,
				PlaybackMode:        "direct",
				MainVideoStreamMode: mainVideoStreamModeProxy,
				StreamHosts:         "[]",
				UAMode:              passthroughUAMode,
				Enabled:             true,
			})
			if err != nil {
				t.Fatalf("CreateSiteRecord: %v", err)
			}
			if err := app.pm.StartSite(*site); err != nil {
				t.Fatalf("StartSite: %v", err)
			}
			t.Cleanup(func() { app.pm.StopSite(site.ID) })

			router := app.publicHostRouter(http.NotFoundHandler())
			req := httptest.NewRequest(http.MethodGet, "https://panel.example"+requestPath, nil)
			req.Header.Set("Range", "bytes=0-7")
			req.Header.Set("If-Range", `"etag-v1"`)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			res := rr.Result()
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if res.StatusCode != wantStatus {
				t.Fatalf("status = %d (Location=%q, body=%q), want %d", res.StatusCode, res.Header.Get("Location"), string(body), wantStatus)
			}
			if wantBody != "" && string(body) != wantBody {
				t.Fatalf("body = %q, want %q", string(body), wantBody)
			}
			if wantDynamicDial {
				select {
				case cap := <-captures:
					if cap.err != nil {
						t.Fatalf("dynamic dial failed: %v", cap.err)
					}
					if gotRange := cap.request.Header.Get("Range"); gotRange != "bytes=0-7" {
						t.Fatalf("forwarded Range = %q, want bytes=0-7", gotRange)
					}
					if gotIfRange := cap.request.Header.Get("If-Range"); gotIfRange != `"etag-v1"` {
						t.Fatalf("forwarded If-Range = %q, want \"etag-v1\"", gotIfRange)
					}
				case <-time.After(time.Second):
					t.Fatal("expected dynamic redirect follow, but no dynamic dial occurred")
				}
			} else {
				select {
				case cap := <-captures:
					t.Fatalf("unexpected dynamic dial for non-playback path: %+v", cap)
				default:
				}
			}
		})
	}

	runCase(t, "double-prefixed videos path follows 302 and preserves Range/If-Range", "", "/mysite/mysite/videos/42/stream", http.StatusPartialContent, "streamok", true)
	runCase(t, "double-prefixed audio path follows 302", "", "/mysite/mysite/audio/42/universal", http.StatusPartialContent, "streamok", true)
	runCase(t, "double-prefixed livetv path follows 302", "", "/mysite/mysite/livetv/live", http.StatusPartialContent, "streamok", true)
	runCase(t, "custom upstream mount path follows 302", "/custombase", "/mysite/videos/42/stream", http.StatusPartialContent, "streamok", true)
	runCase(t, "multi-hop 302 on prefixed playback path follows both hops", "", "/mysite/mysite/videos/42/multihop", http.StatusPartialContent, "streamok", true)
	runCase(t, "non-playback API with double prefix does not follow external 302", "", "/mysite/mysite/Users/Me", http.StatusFound, "", false)
}

func TestShouldInternallyFollowDynamicRedirectRespectsConfiguredUpstreamBasePath(t *testing.T) {
	upstream, err := url.Parse("https://origin.example.net/custom")
	if err != nil {
		t.Fatal(err)
	}
	transport := &redirectFollowTransport{pathPrefix: "/mysite"}
	req := httptest.NewRequest(http.MethodGet, "https://origin.example.net/custom/videos/99/stream", nil)
	req = req.WithContext(context.WithValue(req.Context(), configuredUpstreamContextKey{}, upstream))
	if !transport.shouldInternallyFollowDynamicRedirect(req) {
		t.Fatal("expected playback path under configured upstream base path to follow redirect internally")
	}

	apiReq := httptest.NewRequest(http.MethodGet, "https://origin.example.net/custom/Users/Me", nil)
	apiReq = apiReq.WithContext(context.WithValue(apiReq.Context(), configuredUpstreamContextKey{}, upstream))
	if transport.shouldInternallyFollowDynamicRedirect(apiReq) {
		t.Fatal("unexpected internal redirect follow for non-playback API path")
	}
}

func TestStripKnownSitePathPrefixesPrefersLongestOverlappingPrefix(t *testing.T) {
	if got := stripKnownSitePathPrefixes("/media/v2/videos/42/stream", "/media", "/media/v2"); got != "/videos/42/stream" {
		t.Fatalf("got %q, want /videos/42/stream", got)
	}
	if !isPlaybackRequestWithPrefixes("/media/v2/videos/42/stream", "/media", "/media/v2") {
		t.Fatal("expected overlapping prefix playback path to match")
	}
}

func TestDirectModeMainVideoRedirectOffloadsWithDoublePrefixAndCustomBase(t *testing.T) {
	for _, tc := range []struct {
		name           string
		targetBasePath string
		requestPath    string
	}{
		{name: "double prefix", targetBasePath: "", requestPath: "/mysite/mysite/videos/42/stream"},
		{name: "custom upstream base", targetBasePath: "/custombase", requestPath: "/mysite/videos/42/stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(t)
			if err := app.pm.ConfigureDynamicDiscovery([]byte(strings.Repeat("d", 32)), "panel.example", 9090, nil); err != nil {
				t.Fatal(err)
			}
			app.pm.dynamicRuntime.resolver = dynamicIPResolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
				if host == "cdn.example.com" {
					return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
				}
				return nil, fmt.Errorf("unexpected host %q", host)
			})
			dialedCDN := false
			app.pm.dynamicTransportFactory = func(*url.URL, []net.IP, *dynamicSelfTargetPolicy) (*http.Transport, error) {
				dialedCDN = true
				return nil, fmt.Errorf("direct mode must not dial CDN")
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Extensionless signed CDN URL
				w.Header().Set("Location", "https://cdn.example.com/d/abc123?sign=one-time")
				w.WriteHeader(http.StatusFound)
			}))
			defer upstream.Close()
			site, err := app.db.CreateSiteRecord(Site{
				Name:                "direct-prefixed",
				IngressMode:         ingressModePath,
				PathPrefix:          "/mysite",
				TargetURL:           upstream.URL + tc.targetBasePath,
				PlaybackMode:        "direct",
				MainVideoStreamMode: mainVideoStreamModeDirect,
				StreamHosts:         "[]",
				UAMode:              passthroughUAMode,
				Enabled:             true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := app.pm.StartSite(*site); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { app.pm.StopSite(site.ID) })
			router := app.publicHostRouter(http.NotFoundHandler())
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "https://panel.example"+tc.requestPath, nil))
			if rr.Code != http.StatusTemporaryRedirect {
				t.Fatalf("status=%d location=%q want 307", rr.Code, rr.Header().Get("Location"))
			}
			if got := rr.Header().Get("Location"); got != "https://cdn.example.com:443/d/abc123?sign=one-time" && got != "https://cdn.example.com/d/abc123?sign=one-time" {
				t.Fatalf("Location=%q, want CDN direct target", got)
			}
			if dialedCDN {
				t.Fatal("direct mode dialed CDN through Meridian instead of offloading 307")
			}
		})
	}
}

func TestAssetCacheDynamicGuardAndSnapshotGenerationSafety(t *testing.T) {
	site := Site{
		ID:                 77,
		PathPrefix:         "/mysite",
		TargetURL:          "https://origin.example.com/custombase",
		AssetCacheEnabled:  true,
		AssetCacheTTLSec:   3600,
		AssetCacheMaxBytes: 16 << 20,
		AssetCacheRules:    "/*",
	}
	target, _ := url.Parse("https://origin.example.com/custombase/custombase/Items/42/PlaybackInfo")
	req := httptest.NewRequest(http.MethodGet, "https://panel.example/custombase/Items/42/PlaybackInfo", nil)
	if reason := assetCacheRequestReason(site, req, target); reason != "dynamic" {
		t.Fatalf("assetCacheRequestReason = %q, want dynamic", reason)
	}

	cache := newAssetCache(t.TempDir())
	cacheSite := Site{ID: 78, AssetCacheEnabled: true, AssetCacheTTLSec: 3600, AssetCacheMaxBytes: 16 << 20, AssetCacheRules: "*/file/*"}
	cacheTarget, _ := url.Parse("https://media.example/file/poster.jpg")
	if err := cache.activateAgentNamespaces(map[string]string{"site-78": assetCacheNamespace(cacheSite)}); err != nil {
		t.Fatal(err)
	}
	cacheReq := cache.request(cacheSite, httptest.NewRequest(http.MethodGet, "https://proxy.example/file/poster.jpg", nil), cacheTarget)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/jpeg"}}}
	if err := cache.write(cacheSite, cacheReq, resp, []byte("imgbytes"), time.Now()); err != nil {
		t.Fatal(err)
	}
	// Revoke namespace (remove + re-add allocates new generation pointer)
	if err := cache.activateAgentNamespaces(map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if err := cache.activateAgentNamespaces(map[string]string{"site-78": assetCacheNamespace(cacheSite)}); err != nil {
		t.Fatal(err)
	}
	if hit, err := cache.read(cacheReq, time.Now()); err != nil || hit != nil {
		t.Fatalf("stale generation read returned hit=%v err=%v, want nil", hit, err)
	}
}

func TestReuseVODCapabilityRotatesNearExpiryPlaylist(t *testing.T) {
	limits := dynamicDefaultProfileLimits()
	_, state := redirectRuntimeState(t, limits, nil)
	defer state.close()
	now := time.Now()
	nearExpiry := now.Add(5 * time.Minute)
	id, ok := state.registerCapability("old-vod-token", "vod:scope:1", nearExpiry, now, nil)
	if !ok || id != "old-vod-token" {
		t.Fatalf("registerCapability ok=%t id=%q", ok, id)
	}
	state.settlePlaybackCapabilities([]string{"old-vod-token"}, true, now, nil)
	if reused, ok := state.reuseVODCapability("vod:scope:1", now, time.Hour); ok || reused != "" {
		t.Fatalf("expected near-expiry VOD registration not to be reused, got %q", reused)
	}
	// Old registration must remain active for ongoing playback until its own expiry.
	if !state.useCapability("old-vod-token", now) {
		t.Fatal("existing near-expiry VOD registration should remain usable for active playback")
	}
}
