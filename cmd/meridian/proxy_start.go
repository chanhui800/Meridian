package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	maxSiteProxyRequests         = 8192
	maxHTTP2StreamsPerConnection = 250
)

func http2ServerConfig() *http.HTTP2Config {
	return &http.HTTP2Config{MaxConcurrentStreams: maxHTTP2StreamsPerConnection}
}

func newConfiguredProxyTransport(pathTargetMode bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = secureTLSConfig("")
	// Attempt HTTP/2 over TLS ALPN on HTTPS upstreams (both fixed and
	// path-target) and fall back automatically to HTTP/1.1 when unsupported.
	transport.ForceAttemptHTTP2 = true
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 128
	return transport
}

func (pm *ProxyManager) StartSite(site Site) error {
	return pm.startSiteWithPlayback(site, nil, nil)
}

func (pm *ProxyManager) startSiteWithPlayback(site Site, previous *dynamicSiteState, failoverState *upstreamFailoverState) error {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	if pm.shutdownStarted.Load() {
		return errProxyManagerShuttingDown
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return fmt.Errorf("invalid public host: %w", err)
	}
	site.PublicHost = publicHost
	site.PathPrefix, err = normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return fmt.Errorf("invalid path prefix: %w", err)
	}
	site.IngressMode, err = normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return fmt.Errorf("invalid ingress configuration: %w", err)
	}
	if site.IngressMode == ingressModeUnset {
		return errUnsetIngress
	}
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return fmt.Errorf("invalid ingress configuration: path_prefix is required when ingress_mode is path")
	}
	upstreamMode, err := normalizeUpstreamMode(site.UpstreamMode)
	if err != nil {
		return fmt.Errorf("invalid upstream mode: %w", err)
	}
	pathTargetMode := upstreamMode == upstreamModePathTarget
	if pathTargetMode && site.IngressMode != ingressModeHost && site.IngressMode != ingressModePort {
		return fmt.Errorf("path-target upstream mode requires host or port ingress")
	}
	if pathTargetMode && (strings.TrimSpace(site.TargetURL) != "" || strings.TrimSpace(site.PlaybackTargetURL) != "" || site.AssetCacheEnabled) {
		return fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
	}
	if pathTargetMode {
		site.UpstreamMode = upstreamModePathTarget
		site.AssetCacheEnabled = false
		site.AccountRetentionDays = 0
		site.MainVideoStreamMode = mainVideoStreamModeProxy
	} else {
		site.UpstreamMode = ""
	}
	if err := pm.validateIngressSafety(site.IngressMode); err != nil {
		return err
	}
	var target *url.URL
	var failoverTargets []*url.URL
	var playbackTarget *url.URL
	var playbackHostsSet map[string]bool
	if !pathTargetMode {
		target, err = normalizeTargetURL(site.TargetURL)
		if err != nil {
			return fmt.Errorf("invalid target URL: %w", err)
		}
		failoverTargets, err = parseFailoverTargets(site.TargetURL, site.FailoverTargetList)
		if err != nil {
			return fmt.Errorf("invalid failover targets: %w", err)
		}
		playbackTarget, playbackHostsSet, err = resolvePlaybackConfiguration(site.PlaybackTargetURL, site.StreamHosts)
		if err != nil {
			return err
		}
		if isSuspiciousMediaLibraryCounts(site.MediaMovieCount, site.MediaSeriesCount, site.MediaEpisodeCount) {
			pm.database.markMediaCountsFallbackNeeded(site.ID)
		} else if site.MediaMovieCount > 0 || site.MediaSeriesCount > 0 || site.MediaEpisodeCount > 0 {
			pm.database.setMediaCountsFallbackResolved(site.ID, mediaLibraryCountEvent{
				SiteID:       site.ID,
				MovieCount:   site.MediaMovieCount,
				SeriesCount:  site.MediaSeriesCount,
				EpisodeCount: site.MediaEpisodeCount,
				ObservedAtMS: site.MediaCountUpdatedMS,
			})
		}
	} else {
		if len(site.FailoverTargetList) != 0 || strings.TrimSpace(site.StoredFailoverLines) != "" && strings.TrimSpace(site.StoredFailoverLines) != "[]" ||
			strings.TrimSpace(site.StreamHosts) != "" && strings.TrimSpace(site.StreamHosts) != "[]" || site.StoredUpstreamHeaders != "" && site.StoredUpstreamHeaders != "[]" {
			return fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		playbackHostsSet = make(map[string]bool)
	}

	policy, err := resolveUAHeaderPolicy(site)
	if err != nil {
		return fmt.Errorf("invalid UA profile: %w", err)
	}
	configuredHeaders := upstreamHeaderPolicy{}
	if pathTargetMode {
		configuredHeaders = upstreamHeaderPolicy{}
	} else if site.RuntimeUpstreamHeaders != nil {
		configuredHeaders = upstreamHeaderPolicy{authority: redirectHostKey(target), values: make(http.Header, len(site.RuntimeUpstreamHeaders))}
		for name, values := range site.RuntimeUpstreamHeaders {
			configuredHeaders.values[name] = append([]string(nil), values...)
		}
	} else {
		configuredHeaders, err = resolveUpstreamHeaderPolicy(site.StoredUpstreamHeaders, pm.upstreamHeaderKey, target)
		if err != nil {
			return fmt.Errorf("invalid upstream headers: %w", err)
		}
	}
	if site.AssetCacheEnabled {
		// Each running site has an immutable cache generation until its configuration is reloaded.
		site.AssetCacheNamespace = assetCacheNamespace(site)
	}
	redirectPolicy := dynamicRedirectPolicy{}
	if !pathTargetMode {
		redirectPolicy, err = newDynamicRedirectPolicy(pm.DynamicDiscoveryAvailable())
		if err != nil {
			return err
		}
	}
	configuredAuthorities := make(map[string]bool, len(playbackHostsSet)+1)
	if target != nil {
		configuredAuthorities[redirectHostKey(target)] = true
	}
	if len(failoverTargets) > 1 {
		for _, failoverTarget := range failoverTargets[1:] {
			configuredAuthorities[redirectHostKey(failoverTarget)] = true
		}
	}
	for authority := range playbackHostsSet {
		configuredAuthorities[authority] = true
	}
	var dynamicState *dynamicSiteState
	if failoverState == nil {
		failoverState = newUpstreamFailoverState()
	}
	if pathTargetMode {
		// Structured media rewriting still needs bounded per-site parse memory,
		// but this mode must never mint dynamic capabilities or validate targets
		// against the fixed-upstream discovery policy.
		dynamicState = newDynamicSiteState(pm.dynamicRuntime, dynamicDefaultProfileLimits())
	} else if redirectPolicy.configured {
		dynamicState = newDynamicSiteStateForReload(pm.dynamicRuntime, redirectPolicy.limits, previous)
	}
	var dynamicIssuer *dynamicCapabilityIssuer
	if redirectPolicy.configured {
		dynamicIssuer = &dynamicCapabilityIssuer{
			key:                   append([]byte(nil), pm.dynamicRouteKey...),
			siteID:                site.ID,
			policyRevision:        site.DynamicPolicyRevision,
			policy:                redirectPolicy,
			state:                 dynamicState,
			database:              pm.database,
			transportFactory:      pm.dynamicTransportFactory,
			configuredAuthorities: configuredAuthorities,
			primaryAuthority:      redirectHostKey(target),
			site:                  site,
			trustedProxies:        append([]*net.IPNet(nil), pm.trustedProxies...),
			uaPolicy:              policy,
			upstreamHeaderPolicy:  configuredHeaders,
			pathPrefix:            site.PathPrefix,
		}
	}
	instanceCtx, instanceCancel := context.WithCancel(context.Background())
	inst := &ProxyInstance{
		Site:           site,
		startedAt:      time.Now(),
		ctx:            instanceCtx,
		cancel:         instanceCancel,
		hijackedConns:  make(map[net.Conn]struct{}),
		trustedProxies: append([]*net.IPNet(nil), pm.trustedProxies...),
		dynamicState:   dynamicState,
		failoverState:  failoverState,
		trafficCounter: site.runtimeTrafficCounter,
	}
	if site.runtimeTrafficCounter != nil && site.runtimeTrafficCounter.requestSlots != nil {
		// Agent route bundles share this site-scoped gate across generations so
		// draining requests and newly routed requests consume the same capacity.
		inst.requestSlots = site.runtimeTrafficCounter.requestSlots
	} else {
		inst.requestSlots = make(chan struct{}, maxSiteProxyRequests)
	}
	installed := false
	defer func() {
		if !installed {
			instanceCancel()
			if dynamicState != nil {
				dynamicState.close()
			}
		}
	}()
	inst.persistedTraffic.Store(site.TrafficUsed)
	inst.persistedBytesIn.Store(site.TrafficUsedIn)
	inst.persistedBytesOut.Store(site.TrafficUsedOut)
	inst.persistedCacheBytesOut.Store(site.TrafficUsedCacheOut)
	if site.runtimeTrafficCycleConfigured {
		inst.trafficCycleUsage = site.runtimeTrafficCycleUsage
		inst.trafficCycleMode = site.runtimeTrafficBillingMode
		if site.runtimeTrafficCycleStartMS > 0 {
			inst.trafficCycleStart = time.UnixMilli(site.runtimeTrafficCycleStartMS)
		}
		inst.trafficAckedCumulativeIn = site.runtimeTrafficAckedCumulativeIn
		inst.trafficAckedCumulativeOut = site.runtimeTrafficAckedCumulativeOut
		inst.trafficAckedCumulativeCacheOut = site.runtimeTrafficAckedCumulativeCacheOut
		inst.trafficCycleAuthoritative = true
	}
	if inst.persistedBytesIn.Load() == 0 && inst.persistedBytesOut.Load() == 0 && site.TrafficUsed > 0 {
		legacyIn, legacyOut := legacyTrafficDirections(site.TrafficUsed)
		inst.persistedBytesIn.Store(legacyIn)
		inst.persistedBytesOut.Store(legacyOut)
	}

	isRedirectMode := playbackTarget != nil && site.PlaybackMode == "redirect"
	routedUpstream := func(r *http.Request) *url.URL {
		if pathTargetMode {
			if r == nil {
				return nil
			}
			upstream, _ := r.Context().Value(pathTargetContextKey{}).(*url.URL)
			return upstream
		}
		if isRedirectMode {
			return target
		}
		return upstreamTargetForRequestWithPrefixes(r, target, playbackTarget, site.PathPrefix, target.Path)
	}
	allowsFailover := func(r *http.Request, upstream *url.URL) bool {
		if len(failoverTargets) < 2 || !sameConfiguredUpstreamURL(upstream, target) || len(configuredHeaders.values) != 0 ||
			mainVideoDirectFallbackTarget(r.Context()) != nil {
			return false
		}
		if !isRedirectMode {
			return true
		}
		// Legacy media still uses the configured main line to discover its
		// playback destination. Ordinary APIs, including replayable PlaybackInfo,
		// can use the backup lines.
		path := r.URL.Path
		upstreamPath := ""
		if upstream != nil {
			upstreamPath = upstream.Path
		}
		source := dynamicStructuredRequestSourceWithPrefixes(path, site.PathPrefix, upstreamPath)
		if isPlaybackRequestWithPrefixes(path, site.PathPrefix, upstreamPath) ||
			isPlaybackRedirectEndpointWithPrefixes(path, site.PathPrefix, upstreamPath) ||
			source == dynamicDiscoverySourceHLS || source == dynamicDiscoverySourceDASH ||
			isMainVideoStreamRequestWithPrefixes(r, site.PathPrefix, upstreamPath) {
			return false
		}
		if dynamicState == nil {
			return true
		}
		now := time.Now()
		if dynamicState.hasLearnedPlaybackPath(path, now) {
			return false
		}
		stripped := stripKnownSitePathPrefixes(path, site.PathPrefix, upstreamPath)
		return stripped == path || !dynamicState.hasLearnedPlaybackPath(stripped, now)
	}
	proxyTransport := newConfiguredProxyTransport(pathTargetMode)
	var proxyRoundTripper http.RoundTripper = proxyTransport
	if pathTargetMode {
		guardedTransport, guardErr := newPathTargetTransport(proxyTransport, pm.dynamicRuntime.resolver, &pm.dynamicRuntime.selfTargets, pm.pathTargetDialer)
		if guardErr != nil {
			return fmt.Errorf("initialize path-target destination guard: %w", guardErr)
		}
		proxyTransport = guardedTransport.transport
		proxyRoundTripper = guardedTransport
	}
	inst.transport = proxyTransport
	configuredTransport := &requestDiagnosticsTransport{base: proxyRoundTripper, sourceRole: "configured"}
	if dynamicIssuer != nil {
		dynamicIssuer.configuredTransport = configuredTransport
	}

	proxy := &httputil.ReverseProxy{
		Transport:  configuredTransport,
		BufferPool: sharedProxyBufferPool,
		Rewrite: func(proxyReq *httputil.ProxyRequest) {
			ingressPrefix, _ := proxyReq.In.Context().Value(pathIngressContextKey{}).(string)
			upstream := routedUpstream(proxyReq.In)
			upstreamPath := ""
			if upstream != nil {
				upstreamPath = upstream.Path
			}
			if redirectPolicy.configured {
				if eligible := isDynamicRedirectEligibleRequestForStateWithPrefixes(proxyReq.In, dynamicState, site.PathPrefix, upstreamPath); eligible {
					ctx := context.WithValue(proxyReq.Out.Context(), dynamicRequestEligibleContextKey{}, true)
					proxyReq.Out = proxyReq.Out.WithContext(ctx)
				}
			}
			proxyReq.Out = proxyReq.Out.WithContext(context.WithValue(proxyReq.Out.Context(), configuredUpstreamContextKey{}, upstream))
			if tracker := backendAddressTrackerFromContext(proxyReq.Out.Context()); tracker != nil {
				tracker.SetURL(upstream)
			}
			originalURL := *proxyReq.Out.URL
			applyUpstreamURL(proxyReq.Out.URL, upstream)
			proxyReq.Out.Host = upstream.Host
			prepareUpstreamHeadersWithClientIPMode(proxyReq.Out.Header, proxyReq.In, policy, site.ClientIPMode, inst.trustedProxies)
			if !pathTargetMode && !sameRedirectAuthority(target, upstream) {
				// Direct playback can target a separate CDN. Treat that authority like
				// a cross-origin redirect and rebuild from a narrow allowlist so client
				// cookies, bearer tokens, and arbitrary secret headers cannot follow it.
				proxyReq.Out.Header = crossAuthorityRedirectHeadersWithClientIPMode(proxyReq.Out.Header, site.ClientIPMode)
			}
			applySiteForwardedHost(proxyReq.Out.Header, proxyReq.In, site)
			configuredHeaders.apply(proxyReq.Out.Header, upstream)
			if proxyReq.In != nil && proxyReq.In.URL != nil && isMediaLibraryCountsPath(proxyReq.In.URL.Path) {
				// Keep the small count response directly inspectable without ever
				// storing or replaying the client's authentication material.
				proxyReq.Out.Header.Set("Accept-Encoding", "identity")
			}
			if proxyReq.In != nil && isWatchHistoryMetadataRequest(proxyReq.In) {
				// Metadata observation only accepts identity-encoded JSON; preserve
				// the original response while making the bounded observer reliable.
				proxyReq.Out.Header.Set("Accept-Encoding", "identity")
			}
			if allowsFailover(proxyReq.In, upstream) {
				proxyReq.Out = withFailoverRequestPlan(proxyReq.Out, &originalURL, failoverTargets, target, redirectPolicy.limits.MaxBodyBytes)
			}
			source := dynamicStructuredRequestIdentityWithPrefixes(proxyReq.In, site.PathPrefix, upstreamPath)
			if pathTargetMode {
				source = pathTargetStructuredRequestIdentity(proxyReq.In)
			}
			if source != "" {
				ctx := context.WithValue(proxyReq.Out.Context(), dynamicExpectedStructuredSourceContextKey{}, source)
				if source == dynamicDiscoverySourcePlaybackInfo && proxyReq.In != nil && proxyReq.In.URL != nil {
					clientBase := *proxyReq.In.URL
					if ingressPrefix != "" {
						clientBase.Path = addIngressPathPrefix(clientBase.Path, ingressPrefix)
						clientBase.RawPath = ""
					}
					clientBase.Scheme = ""
					clientBase.Host = ""
					clientBase.User = nil
					clientBase.RawQuery = ""
					clientBase.ForceQuery = false
					clientBase.Fragment = ""
					clientBase.RawFragment = ""
					ctx = context.WithValue(ctx, dynamicPlaybackInfoBaseContextKey{}, &clientBase)
				}
				proxyReq.Out = proxyReq.Out.WithContext(ctx)
				if redirectPolicy.sourceEnabled(source) {
					proxyReq.Out.Header.Set("Accept-Encoding", "identity")
					for _, name := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
						proxyReq.Out.Header.Del(name)
					}
				} else if pathTargetMode {
					proxyReq.Out.Header.Set("Accept-Encoding", "identity")
				}
			}
			if proxyReq.In != nil && proxyReq.In.URL != nil && (isEmbyUserIdentityPath(proxyReq.In.Method, proxyReq.In.URL.Path) || (!pathTargetMode && proxyReq.In.Method == http.MethodGet && isMediaLibraryCountsPath(proxyReq.In.URL.Path)) || (pathTargetMode && isEmbySystemInfoPath(proxyReq.In.Method, proxyReq.In.URL.Path))) {
				proxyReq.Out.Header.Set("Accept-Encoding", "identity")
				if isEmbyUserIdentityPath(proxyReq.In.Method, proxyReq.In.URL.Path) && !pm.database.hasKnownUserIdentityForRequest(site.ID, proxyReq.In) {
					proxyReq.Out.Header.Del("If-None-Match")
					proxyReq.Out.Header.Del("If-Modified-Since")
				}
				if pathTargetMode && isEmbySystemInfoPath(proxyReq.In.Method, proxyReq.In.URL.Path) && !pm.database.hasKnownPathTargetSourceName(site.ID, proxyReq.In) {
					proxyReq.Out.Header.Del("If-None-Match")
					proxyReq.Out.Header.Del("If-Modified-Since")
				}
			}
			proxyReq.Out = ownConfiguredRequestDiagnosticsContext(proxyReq.Out)
		},
		ModifyResponse: func(resp *http.Response) error {
			observeRequestDiagnosticsResponse(resp)
			if err := captureMediaLibraryCounts(resp, pm.database, site.ID); err != nil {
				return err
			}
			if err := captureEmbyUserIdentity(resp, pm.database, site.ID); err != nil {
				return err
			}
			if pathTargetMode {
				if err := capturePathTargetSourceName(resp, pm.database, site.ID); err != nil {
					return err
				}
			}
			if site.WatchHistoryEnabled {
				if err := captureWatchHistoryMetadata(resp, pm.database, site.ID); err != nil {
					return err
				}
			}
			dynamicResponse := responseIsDynamic(resp)
			expectedSource := dynamicResponseExpectedStructuredSource(resp)
			rewriteRelative := ingressUsesPath(site.IngressMode) && dynamicIssuer != nil
			if err := rewriteDynamicStructuredResponseExpected(resp, dynamicIssuer, dynamicResponse || rewriteRelative, expectedSource, 0, false); err != nil {
				rollbackDynamicResponseAuthorities(resp)
				return err
			}
			if dynamicResponse && resp.StatusCode >= http.StatusBadRequest {
				sanitizeDynamicResourceErrorResponse(resp)
			}
			if resp.StatusCode < http.StatusBadRequest {
				commitDynamicResponseAuthorities(resp)
			} else {
				rollbackDynamicResponseAuthorities(resp)
			}
			if dynamicResponse {
				rebuildDynamicResponseHeadersWithPrefix(resp, site.PathPrefix)
			}
			stripPanelSessionSetCookies(resp.Header)
			if pathTargetMode {
				if err := rewritePathTargetStructuredResponse(resp, dynamicState); err != nil {
					var fatalErr *pathTargetFatalReadError
					if errors.As(err, &fatalErr) {
						if resp.Body != nil {
							_ = resp.Body.Close()
						}
						return err
					}
					log.Printf("[%s] path-target media rewrite unavailable", site.Name)
				}
				rewritePathTargetResponse(resp)
				return nil
			}
			if dynamicResponse {
				return nil
			}
			if !mainVideoDirectResponseResolved(resp) {
				upstreamBasePath := target.Path
				if resp.Request != nil {
					if upstream, _ := resp.Request.Context().Value(configuredUpstreamContextKey{}).(*url.URL); upstream != nil {
						upstreamBasePath = upstream.Path
					}
				}
				prefixPathIngressResponse(resp, site.PathPrefix, upstreamBasePath)
			}
			if err := prepareAssetCacheResponse(resp, pm.assetCache, site); err != nil {
				return err
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !isClientRequestCancellation(originalRequestContext(r.Context()), err) {
				requestDiagnosticsFromContext(r.Context()).markUpstreamError()
			}
			var discoveryErr *dynamicProxyError
			if errors.As(err, &discoveryErr) {
				log.Printf("[%s] dynamic discovery denied: %s", site.Name, discoveryErr.reasonCode)
				discoveryErr.writeResponse(w)
				return
			}
			if isClientRequestCancellation(originalRequestContext(r.Context()), err) {
				return
			}
			if pathTargetMode {
				// Transport errors can embed the full target URL, including the
				// query string. Keep dynamic-target failures free of request data.
				log.Printf("[%s] request-path upstream unavailable", site.Name)
			} else {
				log.Printf("[%s] proxy error: %v", site.Name, err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream unavailable"}`))
		},
	}
	if isRedirectMode || redirectPolicy.configured {
		proxy.Transport = &redirectFollowTransport{
			base:                     proxy.Transport,
			playbackHosts:            playbackHostsSet,
			configuredPlaybackTarget: playbackTarget,
			configuredUpstreams:      failoverTargets,
			configuredAuthorities:    configuredAuthorities,
			disableLegacyRedirects:   !isRedirectMode,
			followUnknownRedirects:   redirectPolicy.configured,
			policy:                   policy,
			clientIPMode:             site.ClientIPMode,
			upstreamHeaderPolicy:     configuredHeaders,
			dynamicPolicy:            redirectPolicy,
			dynamicTransportFactory:  pm.dynamicTransportFactory,
			dynamicState:             dynamicState,
			capabilityIssuer:         dynamicIssuer,
			pathPrefix:               site.PathPrefix,
			mainVideoDirect:          site.MainVideoStreamMode == mainVideoStreamModeDirect,
			database:                 pm.database,
			siteID:                   site.ID,
		}
	}
	if len(failoverTargets) > 1 {
		proxy.Transport = &failoverTransport{base: proxy.Transport, state: inst.failoverState}
	}

	// Speed limit in bytes/sec (field is in Mbps, 0 = unlimited)
	speedLimitBytes := int64(site.SpeedLimit) * 125000 // Mbps -> bytes/sec

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every ingress, including dedicated ports and WebSocket upgrades, shares
		// this admission boundary. Reject before parsing bodies, recording watch
		// activity or contacting upstream; admitted streams retain their context.
		if pm.database.rejectControllerNodeAdmission(w, site.ID) {
			return
		}
		requestController, accepted := inst.beginHTTPRequest(w)
		if !accepted {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			message := "site request capacity reached"
			if !inst.isAccepting() {
				message = "site is stopping"
			}
			_, _ = fmt.Fprintf(w, `{"error":%q}`, message)
			return
		}
		defer inst.endHTTPRequest(requestController)
		normalizeEmbeddedDynamicCapabilityRequestPath(r.URL)
		ingressPrefix, _ := r.Context().Value(pathIngressContextKey{}).(string)
		if site.PathPrefix != "" && ingressPrefix != site.PathPrefix && !isReservedDynamicRoute(r.URL.Path) {
			stripIngressPathPrefix(r.URL, site.PathPrefix)
		}
		if !pathTargetMode {
			cleanInboundRequestDotSegments(r.URL)
			normalizeEmbeddedDynamicCapabilityRequestPath(r.URL)
		}
		var requestPathTarget *url.URL
		var requestPathTargetPath, requestPathTargetRawPath string
		var requestPathTargetErr error
		if pathTargetMode {
			requestPathTarget, requestPathTargetPath, requestPathTargetRawPath, requestPathTargetErr = parsePathTargetRequest(r.URL)
		}
		requestStartedAt := time.Now()
		clientRequestContext := r.Context()
		requestCtx, requestCancel := context.WithCancel(r.Context())
		requestCtx = context.WithValue(requestCtx, originalRequestContextKey{}, clientRequestContext)
		if requestPathTarget != nil {
			requestCtx = pathTargetRequestContext(requestCtx, r.URL, requestPathTarget)
		}
		backendTracker := &backendAddressTracker{}
		requestCtx = context.WithValue(requestCtx, backendAddressContextKey{}, backendTracker)
		observedUser := &embyObservedUserTracker{}
		requestCtx = context.WithValue(requestCtx, embyObservedUserContextKey{}, observedUser)
		observedSourceName := &pathTargetObservedSourceNameTracker{}
		requestCtx = context.WithValue(requestCtx, pathTargetObservedSourceNameContextKey{}, observedSourceName)
		diagnostics := newRequestDiagnosticsTracker(requestStartedAt, r)
		requestCtx = context.WithValue(requestCtx, requestDiagnosticsContextKey{}, diagnostics)
		stopInstanceCancel := context.AfterFunc(inst.ctx, requestCancel)
		defer func() {
			stopInstanceCancel()
			requestCancel()
		}()
		r = r.WithContext(requestCtx)
		backendTracker.SetURL(routedUpstream(r))
		requestLogWriter := &requestLogResponseWriter{ResponseWriter: w, diagnostics: diagnostics}
		requestLogRequest := r
		if pathTargetMode {
			requestLogRequest = r.Clone(r.Context())
			logURL := *r.URL
			if requestPathTarget != nil {
				logURL.Path = requestPathTargetPath
				logURL.RawPath = requestPathTargetRawPath
			} else {
				// Malformed embedded URLs may contain userinfo. Never persist the
				// original target path when parsing failed.
				logURL.Path = pathTargetRoutePrefix + "invalid"
				logURL.RawPath = ""
			}
			requestLogRequest.URL = &logURL
		}
		requestLogEntry := newRequestLogEvent(site, requestLogRequest, inst.trustedProxies, policy)
		requestLogEntry.startedAtMS = requestStartedAt.UnixMilli()
		if pathTargetMode && requestPathTargetErr == nil {
			// Playback and stop observers use the resolved source API path rather
			// than the gateway path that embeds a target authority.
			r.URL.Path = requestPathTargetPath
			r.URL.RawPath = requestPathTargetRawPath
			cleanInboundRequestDotSegments(r.URL)
		}
		var watchHistoryCapture *watchHistoryBodyCapture
		countryDenialReason := ""
		defer func() {
			panicValue := recover()
			if panicValue != nil {
				diagnostics.markAborted()
			}
			requestEndedAt := time.Now()
			requestLogEntry.StatusCode = requestLogWriter.StatusCode()
			if errors.Is(clientRequestContext.Err(), context.Canceled) {
				requestLogEntry.StatusCode = clientClosedRequestStatus
			}
			requestLogEntry.OutboundColo = requestLogColo(requestLogWriter.Header().Get("CF-Ray"))
			if tracker := backendAddressTrackerFromContext(r.Context()); tracker != nil {
				requestLogEntry.BackendAddress = tracker.Get()
			}
			requestLogEntry.RequestDiagnostics = diagnostics.snapshot(requestEndedAt, requestLogWriter.ResponseStatusCode(), clientRequestContext.Err(), inst.ctx.Err())
			if countryDenialReason != "" {
				requestLogEntry.TerminationReason = countryDenialReason
			} else {
				if whEvent, whOK := finishWatchHistoryCapture(watchHistoryCapture, pm.database, site, r, inst.trustedProxies, diagnostics.upstreamResponseStatusCode(), requestStartedAt); whOK && (whEvent.Title == "" || whEvent.MediaType == "") {
					lookupUpstream := routedUpstream(r)
					if pathTargetMode {
						lookupUpstream = requestPathTarget
					} else if lookupUpstream != nil && !sameRedirectAuthority(target, lookupUpstream) {
						lookupUpstream = nil
					}
					if lookupUpstream != nil {
						maybeLookupWatchHistoryItemMetadataAsync(
							inst.ctx,
							pm.database,
							proxyRoundTripper,
							site,
							lookupUpstream,
							r,
							whEvent,
							policy,
							inst.trustedProxies,
							configuredHeaders,
							&inst.backgroundWG,
						)
					}
				}
				pm.accountRetention.Observe(site, r, inst.trustedProxies, requestLogEntry.ResourceCategory, requestLogEntry.StatusCode, requestStartedAt, requestEndedAt)
			}
			userSourceKey := userIdentitySourceKeyFromRequest(r)
			resolvedUserID, resolvedUserName := pm.database.resolveRequestUserIdentity(site.ID, userSourceKey, r)
			logUserName := resolvedUserName
			if pathTargetMode && logUserName == "" && resolvedUserID != "" {
				logUserName = pm.database.resolveUniqueUserNameByIDForSite(site.ID, resolvedUserID)
			}
			requestLogEntry.UserName = logUserName
			requestLogEntry.UserID = resolvedUserID
			requestLogEntry.SourceKey = userSourceKey
			if countryDenialReason == "" && !pathTargetMode && target != nil &&
				requestLogEntry.StatusCode >= http.StatusOK && requestLogEntry.StatusCode < http.StatusMultipleChoices &&
				!isReservedDynamicRoute(r.URL.Path) && r.Method != http.MethodOptions &&
				pm.database.needsMediaCountsFallback(site.ID) {
				lookupUpstream := routedUpstream(r)
				if lookupUpstream != nil && !sameRedirectAuthority(target, lookupUpstream) {
					lookupUpstream = nil
				}
				if lookupUpstream == nil {
					lookupUpstream = target
				}
				scheduleMediaCountsFallbackLookup(
					inst.ctx,
					pm.database,
					proxyRoundTripper,
					site,
					lookupUpstream,
					r,
					resolvedUserID,
					policy,
					inst.trustedProxies,
					configuredHeaders,
					&inst.backgroundWG,
				)
			}
			if countryDenialReason == "" && resolvedUserName == "" &&
				requestLogEntry.StatusCode >= http.StatusOK && requestLogEntry.StatusCode < http.StatusMultipleChoices &&
				userIdentityLookupEligibleCategory(requestLogEntry.ResourceCategory) &&
				!isReservedDynamicRoute(r.URL.Path) && r.Method != http.MethodOptions {
				lookupUpstream := routedUpstream(r)
				if pathTargetMode {
					lookupUpstream = requestPathTarget
				} else if lookupUpstream != nil && !sameRedirectAuthority(target, lookupUpstream) {
					// Never replay client credentials to a cross-authority upstream.
					lookupUpstream = nil
				}
				if lookupUpstream != nil {
					maybeLookupEmbyUserIdentityAsync(
						inst.ctx,
						pm.database,
						proxyRoundTripper,
						site,
						lookupUpstream,
						r,
						userSourceKey,
						resolvedUserID,
						policy,
						inst.trustedProxies,
						configuredHeaders,
						&inst.backgroundWG,
					)
				}
			}
			if pathTargetMode {
				sourceName := observedSourceName.Get()
				if sourceName == "" {
					sourceName = pm.database.resolvePathTargetSourceName(site.ID, userSourceKey, requestLogEntry.BackendAddress)
				}
				if sourceName == "" && countryDenialReason == "" && requestPathTarget != nil &&
					requestLogEntry.StatusCode >= http.StatusOK && requestLogEntry.StatusCode < http.StatusMultipleChoices &&
					userIdentityLookupEligibleCategory(requestLogEntry.ResourceCategory) &&
					r.Method != http.MethodOptions {
					maybeLookupPathTargetSourceNameAsync(
						inst.ctx,
						pm.database,
						proxyRoundTripper,
						site,
						requestPathTarget,
						r,
						policy,
						inst.trustedProxies,
						configuredHeaders,
						&inst.backgroundWG,
					)
				}
				requestLogEntry.SourceName = sourceName
			}
			pm.database.EnqueueRequestLog(requestLogEntry)
			if panicValue != nil {
				panic(panicValue)
			}
		}()
		w = requestLogWriter
		inst.trafficRequests().Add(1)
		inst.trafficPendingRequests().Add(1)
		if countryDenialReason = pm.clientCountryAdmission(r); countryDenialReason != "" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": countryDenialReason})
			return
		}
		if pm.watchBanAdmission(site, target, requestPathTarget, routedUpstream(r), r) {
			countryDenialReason = "watch_banned"
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "watch_banned", "message": "该账号在此后端已被限制观看"})
			return
		}
		watchHistoryCapture = startWatchHistoryCapture(site, r, requestLogEntry.ResourceCategory, pm.database)
		attachWatchHistoryStopIntentCapture(watchHistoryCapture, pm.database, site, r, inst.trustedProxies, requestStartedAt)

		// The Controller can refresh quota usage on an already running Agent
		// without rebuilding the proxy bundle. Read the live quota baseline from
		// the instance so a scheduled route cannot retain a stale zero quota.
		inst.trafficMu.Lock()
		trafficQuota := inst.Site.TrafficQuota
		inst.trafficMu.Unlock()
		if trafficQuota > 0 {
			// A configured quota is a hard limit, so an unreadable usage
			// baseline must fail closed with "enforcement unavailable" rather
			// than admitting traffic that the site may no longer be allowed to
			// carry. This is deliberately not 403: the quota is not known to be
			// exhausted, the check itself could not run.
			switch err := quotaUsageDecision(pm, inst, trafficQuota, time.Now()); err {
			case nil:
			case errTrafficQuotaExceeded:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"traffic quota exceeded"}`))
				return
			default:
				log.Printf("[%s] refusing request: %v", site.Name, errTrafficQuotaUnavailable)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte(`{"error":"traffic quota enforcement unavailable"}`))
				return
			}
		}
		if pathTargetMode {
			if requestPathTargetErr != nil {
				http.Error(w, "invalid path target", http.StatusBadRequest)
				return
			}
			if r.Method == http.MethodConnect {
				http.Error(w, "CONNECT tunneling is not supported", http.StatusMethodNotAllowed)
				return
			}
		}
		if !pathTargetMode && isReservedDynamicRoute(r.URL.Path) {
			var rw http.ResponseWriter
			if speedLimitBytes > 0 {
				limited := &rateLimitedWriter{
					ResponseWriter: w,
					bytesPerSec:    speedLimitBytes,
					written:        inst.trafficBytesOut(),
					cumulative:     inst.trafficCumulativeOut(),
					start:          time.Now(),
					ctx:            r.Context(),
				}
				if trafficQuota > 0 {
					rw = &quotaLimitedWriter{meteredWriter: meteredWriter{ResponseWriter: limited}, pm: pm, inst: inst, quota: trafficQuota}
				} else {
					rw = limited
				}
			} else {
				rw = pm.meteredOrQuotaWriter(w, inst, trafficQuota)
			}
			if dynamicIssuer == nil {
				writeDynamicCapabilityUnavailable(rw)
			} else {
				dynamicIssuer.serve(rw, r)
			}
			return
		}

		if site.MainVideoStreamMode == mainVideoStreamModeDirect {
			directUpstream := routedUpstream(r)
			directUpstreamPath := ""
			if directUpstream != nil {
				directUpstreamPath = directUpstream.Path
			}
			if isMainVideoStreamRequestWithPrefixes(r, site.PathPrefix, directUpstreamPath) {
				directTarget := mainVideoDirectTarget(r, directUpstream)
				if tracker := backendAddressTrackerFromContext(r.Context()); tracker != nil {
					tracker.SetURL(directTarget)
				}
				r = r.WithContext(context.WithValue(r.Context(), mainVideoDirectFallbackContextKey{}, directTarget))
			}
		}

		if webSocketRequiresHTTP11(r) {
			writeWebSocketHTTP11Required(w)
			return
		}
		if hasUpgradeIntent(r) {
			if !isWebSocketUpgrade(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid websocket upgrade"}`))
				return
			}
			handleWebSocket(w, r, routedUpstream(r), target, policy, inst, speedLimitBytes, pm, trafficQuota, configuredHeaders)
			return
		}

		cacheTarget := routedUpstream(r)
		var cacheHit *assetCacheHit
		r, cacheHit = prepareAssetCacheRequest(pm.assetCache, site, r, assetCacheTargetURL(r, cacheTarget))
		if cacheHit != nil {
			var cacheWriter http.ResponseWriter
			if speedLimitBytes > 0 {
				limited := &rateLimitedWriter{
					ResponseWriter: w,
					bytesPerSec:    speedLimitBytes,
					written:        inst.trafficCacheBytesOut(),
					cumulative:     inst.trafficCumulativeCacheOut(),
					start:          time.Now(),
					ctx:            r.Context(),
				}
				if trafficQuota > 0 {
					cacheWriter = &quotaLimitedWriter{meteredWriter: meteredWriter{ResponseWriter: limited}, pm: pm, inst: inst, quota: trafficQuota}
				} else {
					cacheWriter = limited
				}
			} else {
				cacheWriter = pm.meteredOrQuotaCacheWriter(w, inst, trafficQuota)
			}
			serveAssetCacheHit(cacheWriter, r, cacheHit)
			return
		}

		if r.Body != nil {
			if trafficQuota > 0 {
				r.Body = &quotaLimitedReader{meteredReader: meteredReader{ReadCloser: r.Body, read: inst.trafficBytesIn(), cumulative: inst.trafficCumulativeIn()}, pm: pm, inst: inst, quota: trafficQuota}
			} else {
				r.Body = &meteredReader{ReadCloser: r.Body, read: inst.trafficBytesIn(), cumulative: inst.trafficCumulativeIn()}
			}
		}
		if r.Method == http.MethodPost && allowsFailover(r, cacheTarget) {
			if err := prepareFailoverPlaybackInfoBodyWithWriter(w, r, redirectPolicy.limits.MaxBodyBytes); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid request body"}`))
				return
			}
		}

		var rw http.ResponseWriter
		if speedLimitBytes > 0 {
			limited := &rateLimitedWriter{
				ResponseWriter: w,
				bytesPerSec:    speedLimitBytes,
				written:        inst.trafficBytesOut(),
				cumulative:     inst.trafficCumulativeOut(),
				start:          time.Now(),
				ctx:            r.Context(),
			}
			// The inner writer already meters; pass nil counters so wrapping
			// does not double-count the same bytes.
			if trafficQuota > 0 {
				rw = &quotaLimitedWriter{meteredWriter: meteredWriter{ResponseWriter: limited}, pm: pm, inst: inst, quota: trafficQuota}
			} else {
				rw = limited
			}
		} else {
			rw = pm.meteredOrQuotaWriter(w, inst, trafficQuota)
		}
		proxy.ServeHTTP(rw, r) // #nosec G704 -- path-target sites intentionally proxy HTTP(S) destinations named in each request path, including private destinations.
	})

	inst.handler = handler
	var listener net.Listener
	var server *http.Server
	if ingressUsesPort(site.IngressMode) {
		listenAddr := fmt.Sprintf(":%d", site.ListenPort)
		listener, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", listenAddr, err)
		}
		listener = limitListener(listener, maxIngressConnections)
		if siteTLSConfig := pm.siteTLSConfigSnapshot(); siteTLSConfig != nil {
			listener = tls.NewListener(listener, siteTLSConfig)
		}
		server = &http.Server{
			Handler:           handler,
			HTTP2:             http2ServerConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       0,
			WriteTimeout:      0,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
		inst.server = server
		inst.listener = listener
	}
	closeNewListener := func() {
		if listener != nil {
			_ = listener.Close()
		}
	}

	pm.mu.Lock()
	if ingressUsesHost(site.IngressMode) {
		if assignedID, ok := pm.publicHosts[site.PublicHost]; ok && assignedID != site.ID {
			pm.mu.Unlock()
			closeNewListener()
			return fmt.Errorf("public_host %s is already assigned to another site", site.PublicHost)
		}
	}
	if ingressUsesPath(site.IngressMode) {
		if assignedID, ok := pm.pathPrefixes[site.PathPrefix]; ok && assignedID != site.ID {
			pm.mu.Unlock()
			closeNewListener()
			return fmt.Errorf("path_prefix %s is already assigned to another site", site.PathPrefix)
		}
	}
	existing := pm.proxies[site.ID]
	pm.mu.Unlock()
	if existing != nil {
		// Verify persistence before stopping the old instance. lifecycleMu pins the
		// selected instance while trafficMu serializes this flush, so the global
		// routing lock need not be held across a potentially slow SQLite write.
		if err := pm.flushProxyTraffic(existing); err != nil {
			closeNewListener()
			return fmt.Errorf("flush traffic of the instance being replaced: %w", err)
		}
	}

	if existing != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
		shutdownErr := existing.shutdown(shutdownCtx)
		shutdownCancel()
		if shutdownErr != nil {
			closeNewListener()
			return fmt.Errorf("drain the instance being replaced: %w", shutdownErr)
		}
		// Account for bytes produced after the pre-stop flush. If this fails, keep
		// the closed instance in the map with its counters so a retry can persist
		// them rather than silently orphaning traffic.
		if err := pm.flushProxyTraffic(existing); err != nil {
			closeNewListener()
			return fmt.Errorf("final traffic flush of the instance being replaced: %w", err)
		}
		// The 60s flusher mutates these Site fields under trafficMu; take the
		// same lock so a concurrent flush cannot hand us a torn baseline.
		existing.trafficMu.Lock()
		flushedTraffic := existing.Site.TrafficUsed
		flushedIn := existing.Site.TrafficUsedIn
		flushedOut := existing.Site.TrafficUsedOut
		flushedCacheOut := existing.Site.TrafficUsedCacheOut
		existing.trafficMu.Unlock()
		if flushedTraffic > inst.persistedTraffic.Load() ||
			(flushedTraffic == inst.persistedTraffic.Load() && (flushedIn > inst.persistedBytesIn.Load() || flushedOut > inst.persistedBytesOut.Load())) {
			inst.persistedTraffic.Store(flushedTraffic)
			inst.persistedBytesIn.Store(flushedIn)
			inst.persistedBytesOut.Store(flushedOut)
			inst.persistedCacheBytesOut.Store(flushedCacheOut)
			inst.Site.TrafficUsed = flushedTraffic
			inst.Site.TrafficUsedIn = flushedIn
			inst.Site.TrafficUsedOut = flushedOut
			inst.Site.TrafficUsedCacheOut = flushedCacheOut
		}
	}

	nextSelfTargets, snapshotErr := pm.buildDynamicSelfTargetPolicy()
	pm.mu.Lock()
	if err := pm.registerSiteHostLocked(site); err != nil {
		pm.mu.Unlock()
		closeNewListener()
		return err
	}
	if snapshotErr != nil {
		pm.dynamicRuntime.selfTargets.Store(nil)
	} else {
		pm.dynamicRuntime.selfTargets.Store(nextSelfTargets)
	}
	pm.proxies[site.ID] = inst
	pm.mu.Unlock()
	if snapshotErr != nil {
		log.Printf("dynamic discovery disabled until the next lifecycle refresh: %v", snapshotErr)
	}
	installed = true

	upstreamLogTarget := redactUpstreamURL(target)
	if pathTargetMode {
		upstreamLogTarget = "request-path target"
	}
	if server == nil {
		if ingressUsesPath(site.IngressMode) {
			log.Printf("[%s] shared-path proxy %s -> %s (UA: %s)", site.Name, site.PathPrefix, upstreamLogTarget, site.UAMode)
		} else {
			log.Printf("[%s] shared-host proxy %s -> %s (UA: %s)", site.Name, site.PublicHost, upstreamLogTarget, site.UAMode)
		}
		return nil
	}
	inst.portServing.Store(true)
	go func() {
		defer inst.portServing.Store(false)
		if len(playbackHostsSet) > 0 {
			hosts := make([]string, 0, len(playbackHostsSet))
			for h := range playbackHostsSet {
				hosts = append(hosts, h)
			}
			log.Printf("[%s] proxy :%d -> %s (playback hosts: %s, mode: %s, UA: %s)", site.Name, site.ListenPort, upstreamLogTarget, strings.Join(hosts, ", "), site.PlaybackMode, site.UAMode)
		} else {
			protocol := "http"
			if pm.siteTLSConfigSnapshot() != nil {
				protocol = "https"
			}
			log.Printf("[%s] %s :%d -> %s (UA: %s)", site.Name, protocol, site.ListenPort, upstreamLogTarget, site.UAMode)
		}
		err := server.Serve(listener)
		if inst.isAccepting() {
			// A Serve loop that disappears while the lifecycle gate is still open
			// makes a port-only site unavailable even though its instance remains in
			// the map. Record that state for API/runtime diagnostics.
			inst.portServeFailed.Store(true)
			if err != nil && err != http.ErrServerClosed {
				log.Printf("[%s] server error: %v", site.Name, err)
			} else {
				log.Printf("[%s] server stopped unexpectedly", site.Name)
			}
		}
	}()

	return nil
}

// meteredOrQuotaWriter returns the response writer that meters site traffic,
// wrapped with mid-stream quota enforcement when the site has a quota.
func (pm *ProxyManager) meteredOrQuotaWriter(w http.ResponseWriter, inst *ProxyInstance, trafficQuota int64) http.ResponseWriter {
	metered := meteredWriter{ResponseWriter: w, written: inst.trafficBytesOut(), cumulative: inst.trafficCumulativeOut()}
	if trafficQuota > 0 {
		return &quotaLimitedWriter{meteredWriter: metered, pm: pm, inst: inst, quota: trafficQuota}
	}
	return &metered
}

// meteredOrQuotaCacheWriter meters a locally served asset cache hit against
// the disjoint cache-hit outbound counter so bidirectional billing charges it
// once without dual-counter interleave races.
func (pm *ProxyManager) meteredOrQuotaCacheWriter(w http.ResponseWriter, inst *ProxyInstance, trafficQuota int64) http.ResponseWriter {
	metered := meteredWriter{
		ResponseWriter: w,
		written:        inst.trafficCacheBytesOut(),
		cumulative:     inst.trafficCumulativeCacheOut(),
	}
	if trafficQuota > 0 {
		return &quotaLimitedWriter{meteredWriter: metered, pm: pm, inst: inst, quota: trafficQuota}
	}
	return &metered
}
