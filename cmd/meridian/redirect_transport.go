package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func dynamicTransportFailureReason(err error) string {
	if errors.Is(err, errDynamicTransportPoolClosed) || errors.Is(err, errDynamicTransportPolicyChanged) {
		return dynamicObservationReasonRuntimeUnavailable
	}
	var certificateVerification *tls.CertificateVerificationError
	var recordHeader tls.RecordHeaderError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var certificateInvalid x509.CertificateInvalidError
	var systemRoots x509.SystemRootsError
	if errors.As(err, &certificateVerification) || errors.As(err, &recordHeader) ||
		errors.As(err, &unknownAuthority) || errors.As(err, &hostnameError) ||
		errors.As(err, &certificateInvalid) || errors.As(err, &systemRoots) {
		return dynamicObservationReasonTLSFailure
	}
	var networkError *net.OpError
	if errors.As(err, &networkError) {
		return dynamicObservationReasonDialFailure
	}
	return dynamicObservationReasonResponseFailure
}

func dynamicTransportConstructionFailureReason(err error) string {
	if errors.Is(err, errDynamicSelfTarget) {
		return dynamicObservationReasonSelfTarget
	}
	if errors.Is(err, errDynamicTransportPoolClosed) || errors.Is(err, errDynamicTransportPolicyChanged) {
		return dynamicObservationReasonRuntimeUnavailable
	}
	return dynamicObservationReasonAddressDenied
}

func dynamicHandledRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func dynamicRejectedRedirectStatus(status int) bool {
	return status >= 300 && status < 400 && status != http.StatusNotModified && !dynamicHandledRedirectStatus(status)
}

func singleDynamicLocation(resp *http.Response) (string, bool) {
	if resp == nil {
		return "", false
	}
	values := resp.Header.Values("Location")
	if len(values) != 1 || values[0] == "" || values[0] != strings.TrimSpace(values[0]) {
		return "", false
	}
	return values[0], true
}

func replaceResponseWithMainVideoRedirect(resp *http.Response, target *url.URL) *http.Response {
	return replaceResponseWithMainVideoDirectTarget(resp, target)
}

func replaceResponseWithMainVideoDirectTarget(resp *http.Response, target *url.URL) *http.Response {
	if resp == nil || target == nil {
		return resp
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	resp.StatusCode = http.StatusTemporaryRedirect
	resp.Status = strconv.Itoa(http.StatusTemporaryRedirect) + " " + http.StatusText(http.StatusTemporaryRedirect)
	resp.Header = make(http.Header)
	resp.Header.Set("Location", target.String())
	resp.Header.Set("Cache-Control", "private, no-store")
	resp.Header.Set("Referrer-Policy", "no-referrer")
	resp.Header.Set("Content-Length", "0")
	resp.Body = http.NoBody
	resp.ContentLength = 0
	resp.Trailer = nil
	if resp.Request != nil {
		ctx := context.WithValue(resp.Request.Context(), mainVideoDirectResolvedContextKey{}, true)
		resp.Request = resp.Request.WithContext(ctx)
	}
	return resp
}

func mainVideoDirectFallbackTarget(ctx context.Context) *url.URL {
	if ctx == nil {
		return nil
	}
	target, _ := ctx.Value(mainVideoDirectFallbackContextKey{}).(*url.URL)
	return target
}

func mainVideoDirectResponseResolved(resp *http.Response) bool {
	if resp == nil || resp.Request == nil {
		return false
	}
	resolved, _ := resp.Request.Context().Value(mainVideoDirectResolvedContextKey{}).(bool)
	return resolved
}

func newMainVideoDirectFallbackResponse(req *http.Request, target *url.URL) *http.Response {
	if req == nil || target == nil {
		return nil
	}
	resp := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Status:     strconv.Itoa(http.StatusTemporaryRedirect) + " " + http.StatusText(http.StatusTemporaryRedirect),
		Header:     make(http.Header),
		Body:       http.NoBody,
		Request:    req,
	}
	return replaceResponseWithMainVideoDirectTarget(resp, target)
}

type dynamicTransportFactory func(*url.URL, []net.IP, *dynamicSelfTargetPolicy) (*http.Transport, error)

type redirectFollowTransport struct {
	base                     http.RoundTripper
	playbackHosts            map[string]bool
	configuredPlaybackTarget *url.URL
	configuredUpstreams      []*url.URL
	configuredAuthorities    map[string]bool
	disableLegacyRedirects   bool
	// Media requests should not make the client walk an intermediate dynamic
	// redirect chain.  Following a validated unknown authority inside the
	// proxy keeps the first byte on the same request and avoids the common
	// Emby 308 -> capability -> 502/context-canceled startup sequence.
	followUnknownRedirects  bool
	policy                  UAHeaderPolicy
	clientIPMode            string
	upstreamHeaderPolicy    upstreamHeaderPolicy
	dynamicTransportFactory dynamicTransportFactory
	dynamicPolicy           dynamicRedirectPolicy
	dynamicState            *dynamicSiteState
	capabilityIssuer        *dynamicCapabilityIssuer
	streamLeaseHeld         bool
	initialDynamicTransport *dynamicTransportLease
	// Capability serving has already classified a bodyless resource/manifest;
	// its backend path may no longer resemble the original playback endpoint.
	capabilityRequest bool
	pathPrefix        string
	mainVideoDirect   bool
	database          *DB
	siteID            int64
}

func configuredUpstreamBasePath(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if upstream, _ := ctx.Value(configuredUpstreamContextKey{}).(*url.URL); upstream != nil {
		return upstream.Path
	}
	return ""
}

func shouldInternallyFollowDynamicRedirect(r *http.Request) bool {
	return shouldInternallyFollowDynamicRedirectWithPrefixes(r)
}

func shouldInternallyFollowDynamicRedirectWithPrefixes(r *http.Request, prefixes ...string) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := r.URL.Path
	return isPlaybackRequestWithPrefixes(path, prefixes...) ||
		isPlaybackRedirectEndpointWithPrefixes(path, prefixes...) ||
		isPlaybackInfoRequestWithPrefixes(path, prefixes...) ||
		dynamicStructuredRequestSourceWithPrefixes(path, prefixes...) != "" ||
		isReservedDynamicRoute(path)
}

func (t *redirectFollowTransport) shouldInternallyFollowDynamicRedirect(r *http.Request) bool {
	if r == nil {
		return false
	}
	return shouldInternallyFollowDynamicRedirectWithPrefixes(r, t.pathPrefix, configuredUpstreamBasePath(r.Context()))
}

func (t *redirectFollowTransport) newDynamicTransport(target *url.URL, pinnedIPs []net.IP, selfTargets *dynamicSelfTargetPolicy) (*http.Transport, error) {
	if t.dynamicTransportFactory != nil {
		return t.dynamicTransportFactory(target, pinnedIPs, selfTargets)
	}
	return newDynamicTransport(target, pinnedIPs, selfTargets)
}

func (t *redirectFollowTransport) borrowDynamicTransport(ctx context.Context, target *url.URL, pinnedIPs []net.IP, selfTargets *dynamicSelfTargetPolicy) (*dynamicTransportLease, error) {
	return borrowDynamicTransport(ctx, t.dynamicState, target, pinnedIPs, selfTargets, t.dynamicTransportFactory)
}

// newDynamicRedirectRequest builds the follow-up request for an internally
// followed redirect. The redirect method is preserved and the body is never
// replayed: dynamic follows only admit bodyless GET/HEAD/PlaybackInfo
// requests, and a 307/308 that would require body replay fails closed
// upstream of this builder.
func (t *redirectFollowTransport) newDynamicRedirectRequest(ctx context.Context, previous *http.Request, target *url.URL) (*http.Request, string) {
	if previous == nil || target == nil {
		return nil, dynamicObservationReasonInvalidLocation
	}
	// #nosec G704 -- callers restrict target to an administrator-configured authority or a normalized, policy-checked, DNS-pinned dynamic URL before this request is sent.
	newRequest, err := http.NewRequestWithContext(t.configuredRedirectContext(ctx, target), previous.Method, target.String(), nil)
	if err != nil {
		return nil, dynamicObservationReasonInvalidLocation
	}
	newRequest.Host = target.Host
	return newRequest, ""
}

func (t *redirectFollowTransport) configuredRedirectContext(ctx context.Context, target *url.URL) context.Context {
	if target == nil {
		return ctx
	}
	playbackAllowed := !t.disableLegacyRedirects && t.configuredPlaybackTarget != nil &&
		t.playbackHosts[redirectHostKey(target)] && sameRedirectAuthority(t.configuredPlaybackTarget, target)
	selected, _ := ctx.Value(configuredUpstreamContextKey{}).(*url.URL)
	if selected != nil && sameRedirectAuthority(selected, target) {
		// One authority can host several configured bases. Prefer the most
		// specific matching base, including the original main/backup base when
		// a playback chain redirects back to it. An unconfigured path retains
		// the selected base; a response URL never supplies a new one.
		var matched *url.URL
		consider := func(candidate *url.URL) {
			if configuredUpstreamPathMatches(candidate, target) && (matched == nil ||
				len(strings.TrimSuffix(candidate.EscapedPath(), "/")) > len(strings.TrimSuffix(matched.EscapedPath(), "/"))) {
				matched = candidate
			}
		}
		consider(selected)
		for _, upstream := range t.configuredUpstreams {
			consider(upstream)
		}
		if playbackAllowed {
			consider(t.configuredPlaybackTarget)
		}
		if matched != nil && matched != selected {
			return context.WithValue(ctx, configuredUpstreamContextKey{}, matched)
		}
		return ctx
	}
	// Legacy switches to a configured playback authority keep that known base.
	// Unknown dynamic hops use an isolated context and cannot supply a base.
	if playbackAllowed {
		return context.WithValue(ctx, configuredUpstreamContextKey{}, t.configuredPlaybackTarget)
	}
	return ctx
}

func crossAuthorityHeaders(source http.Header, additionalAllowed ...string) http.Header {
	// Cross-authority requests enter a distinct trust domain. Rebuild only the
	// media negotiation/resume fields plus the Meridian-normalized User-Agent;
	// arbitrary identity, forwarding, and application headers may be secrets.
	allowed := []string{
		"Accept", "Accept-Encoding", "Cache-Control", "If-Modified-Since",
		"If-None-Match", "If-Range", "Pragma", "Range", "User-Agent",
	}
	allowed = append(allowed, additionalAllowed...)
	header := make(http.Header, len(allowed))
	for _, name := range allowed {
		if values := source.Values(name); len(values) > 0 {
			header[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}
	stripSensitiveRedirectHeaders(header)
	return header
}

func crossAuthorityRedirectHeaders(source http.Header) http.Header {
	return crossAuthorityHeaders(source)
}

func copyNormalizedClientIPHeaders(destination, source http.Header, mode string) {
	var names []string
	switch mode {
	case clientIPModeBoth:
		names = []string{"X-Real-IP", "X-Forwarded-For"}
	case clientIPModeRealIP:
		names = []string{"X-Real-IP"}
	}
	for _, name := range names {
		if values := source.Values(name); len(values) > 0 {
			destination[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}
}

func crossAuthorityRedirectHeadersWithClientIPMode(source http.Header, mode string) http.Header {
	header := crossAuthorityRedirectHeaders(source)
	copyNormalizedClientIPHeaders(header, source, mode)
	return header
}

func crossAuthorityWebSocketHeaders(source http.Header) http.Header {
	header := crossAuthorityHeaders(
		source,
		"Origin",
		"Sec-WebSocket-Extensions",
		"Sec-WebSocket-Key",
		"Sec-WebSocket-Protocol",
		"Sec-WebSocket-Version",
	)
	// These hop-by-hop fields are generated by Meridian, not copied from the
	// client. Rebuild them after the cross-authority allowlist has run.
	header.Set("Connection", "Upgrade")
	header.Set("Upgrade", "websocket")
	return header
}

func crossAuthorityWebSocketHeadersWithClientIPMode(source http.Header, mode string) http.Header {
	header := crossAuthorityWebSocketHeaders(source)
	copyNormalizedClientIPHeaders(header, source, mode)
	return header
}

func (t *redirectFollowTransport) observe(decision, reasonCode, authority string) {
	if t.database == nil || authority == "" {
		return
	}
	t.database.EnqueueDynamicObservation(dynamicObservationEvent{
		SiteID:             t.siteID,
		CanonicalAuthority: authority,
		Source:             dynamicObservationSourceRedirect,
		Decision:           decision,
		ReasonCode:         reasonCode,
	})
}

func (t *redirectFollowTransport) denied(reasonCode, authority string) error {
	t.observe(dynamicObservationDecisionDenied, reasonCode, authority)
	return newDynamicProxyError(reasonCode)
}

func dynamicRedirectURLKey(target *url.URL) string {
	if target == nil {
		return ""
	}
	if normalized, err := normalizeDynamicURL(target.String()); err == nil {
		return normalized.String()
	}
	return target.String()
}

func (t *redirectFollowTransport) roundTripLegacy(req *http.Request, resp *http.Response) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return resp, nil
	}
	for range 3 {
		if resp.StatusCode != 301 && resp.StatusCode != 302 && resp.StatusCode != 307 && resp.StatusCode != 308 {
			break
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			break
		}
		locURL, err := url.Parse(loc)
		if err != nil {
			break
		}
		locURL = req.URL.ResolveReference(locURL)
		locURL.Scheme = strings.ToLower(locURL.Scheme)
		if (locURL.Scheme != "http" && locURL.Scheme != "https") || locURL.User != nil || !t.playbackHosts[redirectHostKey(locURL)] {
			break
		}
		resp.Body.Close()
		// #nosec G704 -- the redirect authority must match an administrator-configured playback authority.
		newReq, err := http.NewRequestWithContext(t.configuredRedirectContext(req.Context(), locURL), req.Method, locURL.String(), nil)
		if err != nil {
			break
		}
		newReq.Host = locURL.Host
		if !sameRedirectAuthority(req.URL, locURL) {
			newReq.Header = crossAuthorityRedirectHeadersWithClientIPMode(req.Header, t.clientIPMode)
		} else {
			newReq.Header = req.Header.Clone()
		}
		applyUAHeaderPolicy(newReq.Header, t.policy)
		t.upstreamHeaderPolicy.apply(newReq.Header, locURL)
		if tracker := backendAddressTrackerFromContext(newReq.Context()); tracker != nil {
			tracker.SetURL(locURL)
		}
		recordRequestDiagnosticsRedirect(newReq.Context())
		resp, err = roundTripWithRequestDiagnostics(t.base, newReq, "configured")
		if err != nil {
			return nil, err
		}
		req = newReq
	}
	return resp, nil
}

func (t *redirectFollowTransport) roundTripDynamic(req *http.Request, resp *http.Response) (*http.Response, error) {
	var selfTargets *dynamicSelfTargetPolicy
	if t.dynamicState != nil && t.dynamicState.runtime != nil {
		selfTargets = t.dynamicState.runtime.selfTargets.Load()
	}
	dynamicActive := t.initialDynamicTransport != nil
	internallyFollow := t.capabilityRequest || t.shouldInternallyFollowDynamicRedirect(req)
	initialMainVideoDirect := mainVideoDirectFallbackTarget(req.Context()) != nil ||
		isMainVideoStreamRequestWithPrefixes(req, t.pathPrefix, configuredUpstreamBasePath(req.Context()))
	redirectsFollowed := 0
	visited := map[string]struct{}{dynamicRedirectURLKey(req.URL): struct{}{}}
	currentTransport := t.initialDynamicTransport
	var streamRelease func()
	streamLeaseHeld := t.streamLeaseHeld
	lease := &dynamicAuthorityLease{}

	closeResponse := func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if currentTransport != nil {
			currentTransport.Close()
			currentTransport = nil
		}
	}
	expectedStructuredSource, _ := req.Context().Value(dynamicExpectedStructuredSourceContextKey{}).(string)
	fail := func(reasonCode, authority string) (*http.Response, error) {
		closeResponse()
		lease.rollback()
		if streamRelease != nil {
			streamRelease()
			streamRelease = nil
		}
		return nil, t.denied(reasonCode, authority)
	}
	// releaseDynamicHops frees every per-request resource a previous dynamic
	// hop acquired (transport, stream slot, authority leases) on return paths
	// that hand the redirect back to the client instead of following it
	// internally. Without it the site stream permits and authority in-flight
	// counters leak a little on every client-redirected hop until the site
	// restarts.
	releaseDynamicHops := func() {
		closeResponse()
		lease.rollback()
		if streamRelease != nil {
			streamRelease()
			streamRelease = nil
		}
	}
	for {
		if resp == nil {
			return fail(dynamicObservationReasonResponseFailure, dynamicCanonicalAuthority(req.URL))
		}
		if dynamicRejectedRedirectStatus(resp.StatusCode) {
			return fail(dynamicObservationReasonUnsupportedStatus, dynamicCanonicalAuthority(req.URL))
		}
		if !dynamicHandledRedirectStatus(resp.StatusCode) {
			if !dynamicActive {
				return resp, nil
			}
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return fail(dynamicObservationReasonResponseFailure, dynamicCanonicalAuthority(req.URL))
			}
			if resp.Body == nil {
				resp.Body = http.NoBody
			}
			transport := currentTransport
			currentTransport = nil
			release := streamRelease
			streamRelease = nil
			resp.Body = &dynamicResponseBody{
				ReadCloser: resp.Body,
				trailers:   &resp.Trailer,
				release: func() {
					if transport != nil {
						transport.Close()
					}
					lease.rollbackOnBodyClose()
					if release != nil {
						release()
					}
				},
			}
			markDynamicResponse(resp, lease, expectedStructuredSource)
			return resp, nil
		}

		location, ok := singleDynamicLocation(resp)
		if !ok {
			return fail(dynamicObservationReasonInvalidLocation, dynamicCanonicalAuthority(req.URL))
		}
		locationURL, err := url.Parse(location)
		if err != nil {
			return fail(dynamicObservationReasonInvalidLocation, dynamicCanonicalAuthority(req.URL))
		}
		locationURL = req.URL.ResolveReference(locationURL)
		locationURL.Scheme = strings.ToLower(locationURL.Scheme)
		manualAuthority := redirectHostKey(locationURL)
		sameAuthority := sameRedirectAuthority(req.URL, locationURL)
		unknownAuthority := !sameAuthority && !t.configuredAuthorities[manualAuthority]
		upstreamBase := configuredUpstreamBasePath(req.Context())
		directMainVideo := t.mainVideoDirect &&
			expectedStructuredSource != dynamicDiscoverySourceHLS &&
			expectedStructuredSource != dynamicDiscoverySourceDASH &&
			(initialMainVideoDirect ||
				isMainVideoStreamRequestWithPrefixes(req, t.pathPrefix, upstreamBase) ||
				isMainVideoStreamURLWithPrefixes(locationURL, t.pathPrefix, upstreamBase))
		if directMainVideo && !unknownAuthority && locationURL.User == nil && (locationURL.Scheme == "http" || locationURL.Scheme == "https") {
			if tracker := backendAddressTrackerFromContext(req.Context()); tracker != nil {
				tracker.SetURL(locationURL)
			}
			releaseDynamicHops()
			return replaceResponseWithMainVideoRedirect(resp, locationURL), nil
		}
		if !dynamicActive && sameAuthority {
			observationAuthority := dynamicCanonicalAuthority(locationURL)
			if observationAuthority == "" {
				observationAuthority = dynamicCanonicalAuthority(req.URL)
			}
			if locationURL.User != nil || locationURL.Scheme != "http" && locationURL.Scheme != "https" {
				return fail(dynamicObservationReasonInvalidLocation, observationAuthority)
			}
			key := dynamicRedirectURLKey(locationURL)
			if _, seen := visited[key]; seen {
				return fail(dynamicObservationReasonRedirectLoop, observationAuthority)
			}
			if redirectsFollowed >= t.dynamicPolicy.limits.MaxRedirects {
				return fail(dynamicObservationReasonHopLimit, observationAuthority)
			}
			newReq, reasonCode := t.newDynamicRedirectRequest(req.Context(), req, locationURL)
			if reasonCode != "" {
				return fail(reasonCode, observationAuthority)
			}
			newReq.Header = req.Header.Clone()
			applyUAHeaderPolicy(newReq.Header, t.policy)
			t.upstreamHeaderPolicy.apply(newReq.Header, locationURL)
			if tracker := backendAddressTrackerFromContext(newReq.Context()); tracker != nil {
				tracker.SetURL(locationURL)
			}
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			// #nosec G704 -- this redirect remains on the already configured upstream authority.
			recordRequestDiagnosticsRedirect(newReq.Context())
			resp, err = roundTripWithRequestDiagnostics(t.base, newReq, "configured")
			if err != nil {
				return nil, err
			}
			req = newReq
			redirectsFollowed++
			visited[key] = struct{}{}
			continue
		}

		if !dynamicActive && !unknownAuthority {
			if t.disableLegacyRedirects || !t.playbackHosts[manualAuthority] || redirectsFollowed >= 3 {
				return resp, nil
			}
			scheme := strings.ToLower(locationURL.Scheme)
			if (scheme != "http" && scheme != "https") || locationURL.User != nil {
				return fail(dynamicObservationReasonInvalidLocation, dynamicCanonicalAuthority(req.URL))
			}
			newReq, reasonCode := t.newDynamicRedirectRequest(req.Context(), req, locationURL)
			if reasonCode != "" {
				return fail(reasonCode, dynamicCanonicalAuthority(req.URL))
			}
			if !sameRedirectAuthority(req.URL, locationURL) {
				newReq.Header = crossAuthorityRedirectHeadersWithClientIPMode(req.Header, t.clientIPMode)
			} else {
				newReq.Header = req.Header.Clone()
			}
			applyUAHeaderPolicy(newReq.Header, t.policy)
			t.upstreamHeaderPolicy.apply(newReq.Header, locationURL)
			if tracker := backendAddressTrackerFromContext(newReq.Context()); tracker != nil {
				tracker.SetURL(locationURL)
			}
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			// #nosec G704 -- the redirect authority must match an administrator-configured playback authority.
			recordRequestDiagnosticsRedirect(newReq.Context())
			resp, err = roundTripWithRequestDiagnostics(t.base, newReq, "configured")
			if err != nil {
				return nil, err
			}
			req = newReq
			redirectsFollowed++
			visited[dynamicRedirectURLKey(locationURL)] = struct{}{}
			continue
		}

		if !t.dynamicPolicy.sourceEnabled(dynamicDiscoverySourceRedirect) {
			return fail(dynamicObservationReasonUnsupportedStatus, dynamicCanonicalAuthority(req.URL))
		}
		normalized, err := normalizeDynamicURL(locationURL.String())
		if err != nil {
			return fail(dynamicObservationReasonInvalidLocation, dynamicCanonicalAuthority(req.URL))
		}
		authority := dynamicCanonicalAuthority(normalized)
		if !t.dynamicPolicy.available {
			return fail(dynamicObservationReasonRuntimeUnavailable, authority)
		}
		key := normalized.String()
		if _, seen := visited[key]; seen {
			return fail(dynamicObservationReasonRedirectLoop, authority)
		}
		if redirectsFollowed >= t.dynamicPolicy.limits.MaxRedirects {
			return fail(dynamicObservationReasonHopLimit, authority)
		}
		if directMainVideo {
			if reasonCode := t.dynamicPolicy.validateTarget(req.URL, normalized, selfTargets); reasonCode != "" {
				return fail(reasonCode, authority)
			}
			reservation, reasonCode := t.dynamicState.reserveAuthority(authority, time.Now())
			if reasonCode != "" {
				return fail(reasonCode, authority)
			}
			if _, reasonCode = reservation.resolve(req.Context(), normalized, selfTargets); reasonCode != "" {
				reservation.rollback()
				return fail(reasonCode, authority)
			}
			reservation.commit()
			if tracker := backendAddressTrackerFromContext(req.Context()); tracker != nil {
				tracker.SetURL(normalized)
			}
			t.observe(dynamicObservationDecisionAllowed, dynamicObservationReasonRedirectAllowed, authority)
			releaseDynamicHops()
			return replaceResponseWithMainVideoRedirect(resp, normalized), nil
		}
		if t.followUnknownRedirects && (internallyFollow || t.shouldInternallyFollowDynamicRedirect(req)) {
			if reasonCode := t.dynamicPolicy.validateTarget(req.URL, normalized, selfTargets); reasonCode != "" {
				return fail(reasonCode, authority)
			}
			reservation, reasonCode := t.dynamicState.reserveAuthority(authority, time.Now())
			if reasonCode != "" {
				return fail(reasonCode, authority)
			}
			attemptCtx := prepareRequestDiagnosticsAttempt(req.Context(), normalized, "dynamic")
			pinnedIPs, reasonCode := reservation.resolve(attemptCtx, normalized, selfTargets)
			if reasonCode != "" {
				reservation.rollback()
				return fail(reasonCode, authority)
			}
			if !streamLeaseHeld {
				var acquired bool
				streamRelease, acquired = t.dynamicState.acquireStream()
				if !acquired {
					reservation.rollback()
					return fail(dynamicObservationReasonCapacityLimit, authority)
				}
				streamLeaseHeld = true
			}
			transport, err := t.borrowDynamicTransport(attemptCtx, normalized, pinnedIPs, selfTargets)
			if err != nil {
				reservation.rollback()
				return fail(dynamicTransportConstructionFailureReason(err), authority)
			}
			newReq, reasonCode := t.newDynamicRedirectRequest(isolateDynamicRequestDiagnosticsContext(attemptCtx), req, normalized)
			if reasonCode != "" {
				transport.Close()
				reservation.rollback()
				return fail(reasonCode, authority)
			}
			newReq.Close = !transport.pooled()
			newReq.Header = dynamicRedirectHeaders(req.Header)
			if tracker := backendAddressTrackerFromContext(newReq.Context()); tracker != nil {
				tracker.SetURL(normalized)
			}
			closeResponse()
			resp = nil
			recordRequestDiagnosticsRedirect(newReq.Context())
			newResp, roundTripErr := transport.RoundTrip(newReq)
			if roundTripErr != nil {
				if newResp != nil && newResp.Body != nil {
					_ = newResp.Body.Close()
				}
				transport.Close()
				reservation.rollback()
				return fail(dynamicTransportFailureReason(roundTripErr), authority)
			}
			if newResp == nil {
				transport.Close()
				reservation.rollback()
				return fail(dynamicObservationReasonResponseFailure, authority)
			}
			newResp.Request = newReq
			lease.add(reservation)
			t.observe(dynamicObservationDecisionAllowed, dynamicObservationReasonRedirectAllowed, authority)
			currentTransport = transport
			resp = newResp
			req = newReq
			dynamicActive = true
			redirectsFollowed++
			visited[key] = struct{}{}
			continue
		}

		if t.capabilityIssuer != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
			route, discoveryErr := t.capabilityIssuer.mint(req.Context(), req.URL, normalized, dynamicDiscoverySourceRedirect)
			if discoveryErr != nil {
				return fail(discoveryErr.reasonCode, authority)
			}
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			resp.Body = http.NoBody
			resp.ContentLength = 0
			resp.Trailer = nil
			for _, name := range []string{"Content-Encoding", "Content-Language", "Content-MD5", "Content-Range", "Content-Type", "Digest", "ETag", "Last-Modified", "Trailer", "Transfer-Encoding"} {
				resp.Header.Del(name)
			}
			resp.Header.Set("Content-Length", "0")
			resp.Header.Set("Location", route)
			t.observe(dynamicObservationDecisionAllowed, dynamicObservationReasonRedirectAllowed, authority)
			releaseDynamicHops()
			markDynamicResponse(resp, nil, expectedStructuredSource)
			return resp, nil
		}
		if reasonCode := t.dynamicPolicy.validateTarget(req.URL, normalized, selfTargets); reasonCode != "" {
			return fail(reasonCode, authority)
		}
		reservation, reasonCode := t.dynamicState.reserveAuthority(authority, time.Now())
		if reasonCode != "" {
			return fail(reasonCode, authority)
		}
		attemptCtx := prepareRequestDiagnosticsAttempt(req.Context(), normalized, "dynamic")
		pinnedIPs, reasonCode := reservation.resolve(attemptCtx, normalized, selfTargets)
		if reasonCode != "" {
			reservation.rollback()
			return fail(reasonCode, authority)
		}
		if !streamLeaseHeld {
			var acquired bool
			streamRelease, acquired = t.dynamicState.acquireStream()
			if !acquired {
				reservation.rollback()
				return fail(dynamicObservationReasonCapacityLimit, authority)
			}
			streamLeaseHeld = true
		}
		transport, err := t.borrowDynamicTransport(attemptCtx, normalized, pinnedIPs, selfTargets)
		if err != nil {
			reservation.rollback()
			return fail(dynamicTransportConstructionFailureReason(err), authority)
		}

		// #nosec G704 -- target is normalized, policy-checked, DNS-pinned, and sent through a dedicated proxy-free transport.
		newReq, reasonCode := t.newDynamicRedirectRequest(isolateDynamicRequestDiagnosticsContext(attemptCtx), req, normalized)
		if reasonCode != "" {
			transport.Close()
			reservation.rollback()
			return fail(reasonCode, authority)
		}
		newReq.Close = !transport.pooled()
		newReq.Header = dynamicRedirectHeaders(req.Header)
		if tracker := backendAddressTrackerFromContext(newReq.Context()); tracker != nil {
			tracker.SetURL(normalized)
		}
		closeResponse()
		resp = nil
		recordRequestDiagnosticsRedirect(newReq.Context())
		newResp, roundTripErr := transport.RoundTrip(newReq)
		if roundTripErr != nil {
			if newResp != nil && newResp.Body != nil {
				_ = newResp.Body.Close()
			}
			transport.Close()
			reservation.rollback()
			return fail(dynamicTransportFailureReason(roundTripErr), authority)
		}
		if newResp == nil {
			transport.Close()
			reservation.rollback()
			return fail(dynamicObservationReasonResponseFailure, authority)
		}
		newResp.Request = newReq
		lease.add(reservation)
		t.observe(dynamicObservationDecisionAllowed, dynamicObservationReasonRedirectAllowed, authority)
		currentTransport = transport
		resp = newResp
		req = newReq
		dynamicActive = true
		redirectsFollowed++
		visited[key] = struct{}{}
	}
}

func (*redirectFollowTransport) requestDiagnosticsOwnsRoundTrip() {}

func (t *redirectFollowTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	directFallback := mainVideoDirectFallbackTarget(req.Context())
	resp, err := roundTripWithRequestDiagnostics(t.base, req, "configured")
	if err != nil {
		if t.mainVideoDirect && directFallback != nil {
			if tracker := backendAddressTrackerFromContext(req.Context()); tracker != nil {
				tracker.SetURL(directFallback)
			}
			return newMainVideoDirectFallbackResponse(req, directFallback), nil
		}
		return nil, err
	}
	if t.mainVideoDirect && directFallback != nil {
		if t.dynamicPolicy.configured && t.dynamicPolicy.sourceEnabled(dynamicDiscoverySourceRedirect) {
			resolved, resolveErr := t.roundTripDynamic(req, resp)
			if resolveErr != nil {
				return nil, resolveErr
			}
			if mainVideoDirectResponseResolved(resolved) {
				return resolved, nil
			}
			resp = resolved
		}
		if tracker := backendAddressTrackerFromContext(req.Context()); tracker != nil {
			tracker.SetURL(directFallback)
		}
		return replaceResponseWithMainVideoDirectTarget(resp, directFallback), nil
	}
	eligible, _ := req.Context().Value(dynamicRequestEligibleContextKey{}).(bool)
	if !t.dynamicPolicy.configured {
		if t.disableLegacyRedirects {
			return resp, nil
		}
		return t.roundTripLegacy(req, resp)
	}
	if !eligible || !t.dynamicPolicy.sourceEnabled(dynamicDiscoverySourceRedirect) {
		return resp, nil
	}
	return t.roundTripDynamic(req, resp)
}
