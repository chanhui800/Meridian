package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func normalizeTargetURL(addr string) (*url.URL, error) {
	addr = strings.TrimSpace(addr)
	addr = strings.ReplaceAll(addr, "：", ":")
	if addr == "" {
		return nil, fmt.Errorf("target URL is required")
	}
	if len(addr) > 2048 {
		return nil, fmt.Errorf("target URL is too long")
	}
	explicitScheme := strings.Contains(addr, "://")
	if !explicitScheme {
		addr = "http://" + addr
	}
	parsed, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if !explicitScheme && parsed.Port() == "443" {
		parsed.Scheme = "https"
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" || parsed.Opaque != "" {
		return nil, fmt.Errorf("invalid target URL")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("target URL must not contain credentials")
	}
	if parsed.Fragment != "" {
		return nil, fmt.Errorf("target URL must not contain a fragment")
	}
	if port := parsed.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return nil, fmt.Errorf("target URL contains an invalid port")
		}
	}
	return parsed, nil
}

// redactUpstreamURL keeps operator logs useful without retaining credentials,
// paths, or signed query parameters from configured upstreams.
func redactUpstreamURL(target *url.URL) string {
	if target == nil || target.Scheme == "" || target.Host == "" {
		return "configured upstream"
	}
	return strings.ToLower(target.Scheme) + "://" + target.Host
}

func redirectHostKey(target *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if host == "" {
		return ""
	}
	port := target.Port()
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	authority := host
	if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if port != "" && !((scheme == "http" && port == "80") || (scheme == "https" && port == "443")) {
		authority = net.JoinHostPort(host, port)
	}
	return scheme + "://" + authority
}

// sameRedirectAuthority reports whether two URLs share scheme, host, and
// effective port. Redirects that stay within the same authority may keep the
// client's headers; anything else is a cross-origin hop.
func sameRedirectAuthority(from, to *url.URL) bool {
	return redirectHostKey(from) == redirectHostKey(to)
}

// sameConfiguredUpstreamURL compares complete configured routes, rather than
// their authority or failover health key. Query bytes and escaped paths can
// select a different playback backend even when the decoded path is identical.
// One trailing base slash is immaterial when joinURLPath appends a request.
func sameConfiguredUpstreamURL(first, second *url.URL) bool {
	if first == nil || second == nil || first.User != nil || second.User != nil ||
		first.Opaque != "" || second.Opaque != "" || first.Fragment != "" || second.Fragment != "" {
		return false
	}
	authority := redirectHostKey(first)
	return authority != "" && authority == redirectHostKey(second) &&
		strings.TrimSuffix(first.EscapedPath(), "/") == strings.TrimSuffix(second.EscapedPath(), "/") &&
		first.RawQuery == second.RawQuery && first.ForceQuery == second.ForceQuery
}

func configuredUpstreamPathMatches(upstream, target *url.URL) bool {
	if upstream == nil || target == nil || !sameRedirectAuthority(upstream, target) {
		return false
	}
	basePath := strings.TrimSuffix(upstream.EscapedPath(), "/")
	targetPath := target.EscapedPath()
	return basePath == "" || targetPath == basePath || strings.HasPrefix(targetPath, basePath+"/")
}

func singleJoiningSlash(a, b string) string {
	aSlash := strings.HasSuffix(a, "/")
	bSlash := strings.HasPrefix(b, "/")
	switch {
	case aSlash && bSlash:
		return a + b[1:]
	case !aSlash && !bSlash:
		return a + "/" + b
	default:
		return a + b
	}
}

func joinURLPath(base, request *url.URL) (joinedPath, joinedRawPath string) {
	if base.RawPath == "" && request.RawPath == "" {
		return singleJoiningSlash(base.Path, request.Path), ""
	}
	basePath := base.EscapedPath()
	requestPath := request.EscapedPath()
	baseSlash := strings.HasSuffix(basePath, "/")
	requestSlash := strings.HasPrefix(requestPath, "/")
	switch {
	case baseSlash && requestSlash:
		return base.Path + request.Path[1:], basePath + requestPath[1:]
	case !baseSlash && !requestSlash:
		return base.Path + "/" + request.Path, basePath + "/" + requestPath
	default:
		return base.Path + request.Path, basePath + requestPath
	}
}

// cleanInboundRequestDotSegments collapses dot segments on an inbound request
// URL in-place so pre-upstream classifiers (reserved routes, dynamic redirect
// eligibility, PlaybackInfo detection, watch-ban admission) observe the exact
// same canonical path that applyUpstreamURL forwards upstream.
func cleanInboundRequestDotSegments(requestURL *url.URL) {
	if requestURL == nil || requestURL.Path == "" {
		return
	}
	candidate := "/" + strings.TrimPrefix(requestURL.Path, "/")
	if cleaned := cleanUpstreamDotSegments(candidate); cleaned != requestURL.Path {
		requestURL.Path = cleaned
		requestURL.RawPath = ""
	}
}

func applyUpstreamURL(requestURL, upstream *url.URL) {
	requestURL.Scheme = upstream.Scheme
	requestURL.Host = upstream.Host
	// Collapse dot segments on the client-supplied path BEFORE joining the
	// administrator-configured upstream base path so a request like /../admin
	// cannot pop off upstream.Path (e.g. /emby) and escape to /admin.
	cleanInboundRequestDotSegments(requestURL)
	requestURL.Path, requestURL.RawPath = joinURLPath(upstream, requestURL)
	switch {
	case upstream.RawQuery == "":
	case requestURL.RawQuery == "":
		requestURL.RawQuery = upstream.RawQuery
	default:
		requestURL.RawQuery = upstream.RawQuery + "&" + requestURL.RawQuery
	}
}

// cleanUpstreamDotSegments resolves . and .. segments in an already-rooted
// URL path, preserving a trailing slash. Requests without dot segments are
// returned unchanged.
func cleanUpstreamDotSegments(p string) string {
	if p == "" || !strings.Contains(p, "/.") {
		return p
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		cleaned = "/"
	}
	if strings.HasSuffix(p, "/") && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	return cleaned
}

func normalizePublicHost(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	value = strings.TrimSuffix(value, ".")
	if value == "" || len(value) > 253 || !strings.Contains(value, ".") {
		return "", fmt.Errorf("public_host must be a fully-qualified DNS name")
	}
	if strings.ContainsAny(value, "/:*[]") || net.ParseIP(value) != nil {
		return "", fmt.Errorf("public_host must not contain a scheme, path, port, wildcard, or IP address")
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("public_host contains an invalid DNS label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", fmt.Errorf("public_host must use ASCII DNS labels; encode international names as punycode")
			}
		}
	}
	return value, nil
}

// normalizeRoutePrefix validates the single DNS label used by the optional
// domain-prefix ingress. The full public_host remains the persisted routing
// key so existing databases and Host routing stay compatible.
func normalizeRoutePrefix(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimSuffix(value, ".")
	if value == "" || len(value) > 63 || value[0] == '-' || value[len(value)-1] == '-' {
		return "", fmt.Errorf("route_prefix must be a valid DNS label")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return "", fmt.Errorf("route_prefix must use only ASCII letters, digits, and hyphens")
		}
	}
	return value, nil
}

var reservedPathIngressPrefixes = map[string]struct{}{
	"api": {}, "css": {}, "js": {}, "index.html": {}, "favicon.svg": {}, "_meridian": {},
}

// normalizePathPrefix validates the single URL path segment used by shared
// path ingress. A single segment keeps routing deterministic and prevents a
// site from shadowing panel APIs or embedded assets.
func normalizePathPrefix(value string) (string, error) {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "/")
	value = strings.ToLower(value)
	if value == "" {
		return "", nil
	}
	if len(value) > 64 {
		return "", fmt.Errorf("path_prefix must not exceed 64 characters")
	}
	if _, reserved := reservedPathIngressPrefixes[value]; reserved {
		return "", fmt.Errorf("path_prefix conflicts with a reserved panel path")
	}
	for _, r := range value {
		if r > unicode.MaxASCII || !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return "", fmt.Errorf("path_prefix must use only ASCII letters, digits, hyphens, and underscores")
		}
	}
	return "/" + value, nil
}

func ingressPathMatches(requestPath, prefix string) bool {
	return prefix != "" && (requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/"))
}

// normalizeEmbeddedIngressRequestPath accepts clients that request the
// historical /emby/<entry>/... form. Emby may construct this form when its
// Base URL is /emby and the external path entry is forwarded separately.
func normalizeEmbeddedIngressRequestPath(requestURL *url.URL, prefix string) bool {
	if requestURL == nil || prefix == "" || requestURL.Path == "" {
		return false
	}
	pathValue := requestURL.Path
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embedded := appBase + prefix
		if len(pathValue) < len(embedded) || !strings.EqualFold(pathValue[:len(embedded)], embedded) {
			continue
		}
		if len(pathValue) != len(embedded) && pathValue[len(embedded)] != '/' {
			continue
		}
		requestURL.Path = prefix + appBase + pathValue[len(embedded):]
		requestURL.RawPath = ""
		return true
	}
	return false
}

func normalizeStrippedIngressRequestPath(requestURL *url.URL, prefix string) bool {
	if requestURL == nil || prefix == "" || requestURL.Path == "" {
		return false
	}
	normalized := normalizeEmbeddedIngressPathPrefix(requestURL.Path, prefix)
	if normalized == requestURL.Path {
		return false
	}
	requestURL.Path = normalized
	requestURL.RawPath = ""
	return true
}

// normalizeEmbeddedIngressPathPrefix fixes Emby/Jellyfin responses that place
// X-Forwarded-Prefix after their own application base. For an external entry
// /sntp, Emby can return /emby/sntp/videos/... even though the public route is
// /sntp/emby/videos/.... Only known application-base boundaries are adjusted;
// arbitrary path segments are left untouched.
func normalizeEmbeddedIngressPathPrefix(route, prefix string) string {
	if route == "" || prefix == "" || route[0] != '/' {
		return route
	}
	pathEnd := len(route)
	if index := strings.IndexAny(route, "?#"); index >= 0 {
		pathEnd = index
	}
	pathValue := route[:pathEnd]
	suffix := route[pathEnd:]
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embedded := appBase + prefix
		if len(pathValue) < len(embedded) || !strings.EqualFold(pathValue[:len(embedded)], embedded) {
			continue
		}
		if len(pathValue) != len(embedded) && pathValue[len(embedded)] != '/' {
			continue
		}
		remainder := pathValue[len(embedded):]
		// Keep an intentionally named /videos-style entry intact when it is
		// indistinguishable from a real Emby media route. Other paths, including
		// vendor-specific playback routes such as /emya/video, are unambiguous.
		if isKnownMediaApplicationRoute(prefix) {
			continue
		}
		return pathValue[:len(appBase)] + remainder + suffix
	}
	return route
}

func isKnownMediaApplicationRoute(pathValue string) bool {
	if pathValue == "" || pathValue[0] != '/' {
		return false
	}
	segment := pathValue[1:]
	if index := strings.IndexByte(segment, '/'); index >= 0 {
		segment = segment[:index]
	}
	if index := strings.IndexAny(segment, "?#"); index >= 0 {
		segment = segment[:index]
	}
	switch strings.ToLower(segment) {
	case "videos", "items", "users", "sessions", "library", "playback", "socket", "system", "web", "api":
		return true
	default:
		return false
	}
}

func stripIngressPathPrefix(requestURL *url.URL, prefix string) {
	if !stripIngressPathPrefixOnce(requestURL, prefix) {
		return
	}
	// A second equal segment can be the application's real base (/videos or
	// /emby). Only the reserved capability namespace proves that additional
	// entry segments are client-added wrappers rather than application data.
	capability := *requestURL
	for stripIngressPathPrefixOnce(&capability, prefix) {
	}
	normalizeEmbeddedDynamicCapabilityRequestPath(&capability)
	if isReservedDynamicRoute(capability.Path) {
		requestURL.Path, requestURL.RawPath = capability.Path, capability.RawPath
	}
}

func stripIngressPathPrefixOnce(requestURL *url.URL, prefix string) bool {
	if requestURL == nil || prefix == "" || !ingressPathMatches(requestURL.Path, prefix) {
		return false
	}
	rawPrefix := (&url.URL{Path: prefix}).EscapedPath()
	path := strings.TrimPrefix(requestURL.Path, prefix)
	if path == "" {
		path = "/"
	}
	requestURL.Path = path
	if requestURL.RawPath != "" {
		rawPath := strings.TrimPrefix(requestURL.RawPath, rawPrefix)
		if rawPath == "" {
			rawPath = "/"
		}
		requestURL.RawPath = rawPath
	}
	return true
}

func addIngressPathPrefix(route, prefix string) string {
	route = normalizeEmbeddedIngressPathPrefix(route, prefix)
	if prefix == "" || route == "" || route[0] != '/' || ingressPathMatches(route, prefix) {
		return route
	}
	return prefix + route
}

func stripUpstreamBasePath(route, basePath string) string {
	basePath = strings.TrimSuffix(basePath, "/")
	if basePath == "" || basePath == "/" {
		return route
	}
	if route == basePath {
		return "/"
	}
	if strings.HasPrefix(route, basePath+"/") {
		return strings.TrimPrefix(route, basePath)
	}
	return route
}

func pathIngressCookiePath(cookiePath, upstreamBasePath, prefix string) string {
	if cookiePath == "" || cookiePath[0] != '/' || prefix == "" {
		return cookiePath
	}
	mapped := stripUpstreamBasePath(cookiePath, upstreamBasePath)
	mapped = addIngressPathPrefix(mapped, prefix)
	if cookiePath == "/" || strings.HasSuffix(cookiePath, "/") {
		mapped = strings.TrimSuffix(mapped, "/") + "/"
	}
	return mapped
}

func prefixPathIngressSetCookies(header http.Header, prefix, upstreamBasePath string) {
	if header == nil || prefix == "" {
		return
	}
	values := header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	header.Del("Set-Cookie")
	for _, value := range values {
		cookie, err := http.ParseSetCookie(value)
		if err != nil {
			continue
		}
		cookie.Path = pathIngressCookiePath(cookie.Path, upstreamBasePath, prefix)
		header.Add("Set-Cookie", cookie.String())
	}
}

func prefixPathIngressResponse(resp *http.Response, prefix, upstreamBasePath string) {
	if resp == nil || prefix == "" {
		return
	}
	prefixPathIngressSetCookies(resp.Header, prefix, upstreamBasePath)
	location := resp.Header.Get("Location")
	if location == "" {
		return
	}
	parsed, err := url.Parse(location)
	if err != nil || parsed.Path == "" {
		return
	}
	if parsed.IsAbs() || parsed.Host != "" {
		if resp.Request == nil || resp.Request.URL == nil || !sameRedirectAuthority(parsed, resp.Request.URL) {
			return
		}
		parsed.Scheme = ""
		parsed.Host = ""
		parsed.User = nil
	}
	parsed.Path = addIngressPathPrefix(stripUpstreamBasePath(parsed.Path, upstreamBasePath), prefix)
	parsed.RawPath = ""
	resp.Header.Set("Location", parsed.String())
}

func normalizeRouteDomain(value string) (string, error) {
	return normalizePublicHost(value)
}

func routeHostForPrefix(prefix, domain string) (string, error) {
	prefix, err := normalizeRoutePrefix(prefix)
	if err != nil {
		return "", err
	}
	domain, err = normalizeRouteDomain(domain)
	if err != nil {
		return "", fmt.Errorf("invalid route domain: %w", err)
	}
	if domain == "" {
		return "", fmt.Errorf("PANEL_ROUTE_DOMAIN is required for domain-prefix ingress")
	}
	host := prefix + "." + domain
	if len(host) > 253 {
		return "", fmt.Errorf("route host is too long")
	}
	return host, nil
}

func routePrefixFromHost(host, domain string) string {
	host, err := normalizePublicHost(host)
	if err != nil {
		return ""
	}
	domain, err = normalizeRouteDomain(domain)
	if err != nil || domain == "" {
		return ""
	}
	suffix := "." + domain
	if !strings.HasSuffix(host, suffix) {
		return ""
	}
	prefix := strings.TrimSuffix(host, suffix)
	if strings.Contains(prefix, ".") {
		return ""
	}
	prefix, err = normalizeRoutePrefix(prefix)
	if err != nil {
		return ""
	}
	return prefix
}

func normalizeIngressMode(value, publicHost string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	if mode == "" {
		if publicHost != "" {
			mode = ingressModeHost
		} else {
			mode = ingressModePort
		}
	}
	switch mode {
	case ingressModeUnset:
		if publicHost != "" {
			return "", fmt.Errorf("public_host must be empty when ingress_mode is unset")
		}
	case ingressModePort, ingressModePath:
		if publicHost != "" {
			return "", fmt.Errorf("public_host must be empty when ingress_mode is %s", mode)
		}
	case ingressModeHost, ingressModeBoth:
		if publicHost == "" {
			return "", fmt.Errorf("public_host is required when ingress_mode is %s", mode)
		}
	default:
		return "", fmt.Errorf("ingress_mode must be unset, port, path, host, or both")
	}
	return mode, nil
}

func ingressUsesPort(mode string) bool {
	return mode == ingressModePort || mode == ingressModeBoth
}

func ingressUsesHost(mode string) bool {
	return mode == ingressModeHost || mode == ingressModeBoth
}

func ingressUsesPath(mode string) bool { return mode == ingressModePath }

func ingressUsesPanel(mode string) bool { return ingressUsesHost(mode) || ingressUsesPath(mode) }

const internalHostOnlyPortStart = 8001

func nextAvailableInternalSitePort(sites []Site, panelPort int) (int, error) {
	used := make(map[int]struct{}, len(sites)+1)
	if panelPort >= 1 && panelPort <= 65535 {
		used[panelPort] = struct{}{}
	}
	for _, site := range sites {
		if site.ListenPort >= 1 && site.ListenPort <= 65535 {
			used[site.ListenPort] = struct{}{}
		}
	}
	for port := internalHostOnlyPortStart; port <= 65535; port++ {
		if _, exists := used[port]; !exists {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no internal site port is available")
}

func isReservedDynamicRoute(requestPath string) bool {
	return requestPath == strings.TrimSuffix(dynamicRoutePrefix, "/") || strings.HasPrefix(requestPath, dynamicRoutePrefix)
}

// normalizeEmbeddedDynamicCapabilityRequestPath accepts the reserved dynamic
// route when an Emby/Jellyfin client prepends the server's application Base
// URL. Some servers advertise /emby or /jellyfin even though Meridian's
// capability route is rooted at /_meridian/d/. Only the reserved namespace is
// normalized; ordinary application requests keep their original paths.
func normalizeEmbeddedDynamicCapabilityRequestPath(requestURL *url.URL) bool {
	if requestURL == nil || requestURL.Path == "" {
		return false
	}
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embeddedRoot := appBase + strings.TrimSuffix(dynamicRoutePrefix, "/")
		embeddedPrefix := appBase + dynamicRoutePrefix
		if !strings.EqualFold(requestURL.Path, embeddedRoot) &&
			(len(requestURL.Path) < len(embeddedPrefix) || !strings.EqualFold(requestURL.Path[:len(embeddedPrefix)], embeddedPrefix)) {
			continue
		}
		requestURL.Path = requestURL.Path[len(appBase):]
		requestURL.RawPath = ""
		return true
	}
	return false
}

func requestPublicHost(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" || strings.HasPrefix(hostport, "[") {
		return ""
	}
	host := hostport
	if parsedHost, _, err := net.SplitHostPort(hostport); err == nil {
		host = parsedHost
	} else if strings.Contains(hostport, ":") {
		return ""
	}
	normalized, err := normalizePublicHost(host)
	if err != nil {
		return ""
	}
	return normalized
}

func validateSiteSettings(name string, listenPort int, targetURL, playbackTargetURL, playbackMode string, streamHosts []string, uaMode, customUserAgent, customClient, customVersion string, quota int64, speedLimit int) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 || strings.ContainsAny(name, "\r\n") {
		return fmt.Errorf("name must be 1-100 characters without line breaks")
	}
	if listenPort < 1 || listenPort > 65535 {
		return fmt.Errorf("listen_port must be between 1 and 65535")
	}
	if len(targetURL) > maxTargetURLLength {
		return fmt.Errorf("target_url must not exceed %d bytes", maxTargetURLLength)
	}
	if _, err := normalizeTargetURL(targetURL); err != nil {
		return fmt.Errorf("invalid target_url: %w", err)
	}
	if strings.TrimSpace(playbackTargetURL) != "" {
		if len(playbackTargetURL) > maxTargetURLLength {
			return fmt.Errorf("playback_target_url must not exceed %d bytes", maxTargetURLLength)
		}
		if _, err := normalizeTargetURL(playbackTargetURL); err != nil {
			return fmt.Errorf("invalid playback_target_url: %w", err)
		}
	}
	if playbackMode != "direct" && playbackMode != "redirect" {
		return fmt.Errorf("playback_mode must be direct or redirect")
	}
	if _, _, _, _, err := normalizeUAConfig(uaMode, customUserAgent, customClient, customVersion); err != nil {
		return err
	}
	if quota < 0 || speedLimit < 0 {
		return fmt.Errorf("traffic_quota and speed_limit must not be negative")
	}
	if speedLimit > maxSpeedLimitMbps {
		return fmt.Errorf("speed_limit must not exceed %d Mbps", maxSpeedLimitMbps)
	}
	playbackAddressCount := len(streamHosts)
	if strings.TrimSpace(playbackTargetURL) != "" {
		playbackAddressCount++
	}
	if playbackAddressCount > maxPlaybackAddresses {
		return fmt.Errorf("playback addresses must contain at most %d entries", maxPlaybackAddresses)
	}
	for _, host := range streamHosts {
		if len(host) > maxTargetURLLength {
			return fmt.Errorf("stream host must not exceed %d bytes", maxTargetURLLength)
		}
		if _, err := normalizeTargetURL(host); err != nil {
			return fmt.Errorf("invalid stream host %q: %w", host, err)
		}
	}
	return nil
}

func validatePathTargetSiteSettings(name string, listenPort int, uaMode, customUserAgent, customClient, customVersion string, quota int64, speedLimit int) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 || strings.ContainsAny(name, "\r\n") {
		return fmt.Errorf("name must be 1-100 characters without line breaks")
	}
	if listenPort < 1 || listenPort > 65535 {
		return fmt.Errorf("listen_port must be between 1 and 65535")
	}
	if _, _, _, _, err := normalizeUAConfig(uaMode, customUserAgent, customClient, customVersion); err != nil {
		return err
	}
	if quota < 0 || speedLimit < 0 {
		return fmt.Errorf("traffic_quota and speed_limit must not be negative")
	}
	if speedLimit > maxSpeedLimitMbps {
		return fmt.Errorf("speed_limit must not exceed %d Mbps", maxSpeedLimitMbps)
	}
	return nil
}

func normalizeMainVideoStreamMode(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return mainVideoStreamModeProxy, nil
	}
	if value != mainVideoStreamModeProxy && value != mainVideoStreamModeDirect {
		return "", fmt.Errorf("main_video_stream_mode must be proxy or direct")
	}
	return value, nil
}

func isMainVideoStreamURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	pathValue := strings.ToLower(target.Path)
	for _, suffix := range []string{
		".m3u8", ".m3u", ".mpd", ".ts", ".m4s",
		".srt", ".ass", ".vtt", ".sub",
		".jpg", ".jpeg", ".gif", ".png", ".svg", ".ico", ".webp",
		".js", ".css", ".woff", ".woff2", ".ttf", ".otf", ".map", ".webmanifest",
	} {
		if strings.HasSuffix(pathValue, suffix) {
			return false
		}
	}
	for _, suffix := range []string{".mp4", ".m4v", ".ogv", ".webm", ".mkv", ".mov", ".avi", ".wmv", ".flv"} {
		if strings.HasSuffix(pathValue, suffix) {
			return true
		}
	}
	parts := strings.Split(strings.Trim(pathValue, "/"), "/")
	if len(parts) > 0 && (parts[0] == "emby" || parts[0] == "jellyfin") {
		parts = parts[1:]
	}
	if len(parts) >= 3 && parts[0] == "videos" && parts[1] != "" {
		name := parts[2]
		if dot := strings.IndexByte(name, '.'); dot >= 0 {
			name = name[:dot]
		}
		switch name {
		case "stream", "original", "download", "file":
			return true
		}
	}
	if len(parts) >= 3 && parts[0] == "items" && parts[1] != "" && parts[2] == "download" {
		return true
	}
	for key, values := range target.Query() {
		if !strings.EqualFold(key, "Static") && !strings.EqualFold(key, "Download") {
			continue
		}
		for _, value := range values {
			if strings.EqualFold(value, "true") {
				return true
			}
		}
	}
	return false
}

func isMainVideoStreamURLWithPrefixes(target *url.URL, prefixes ...string) bool {
	if target == nil {
		return false
	}
	if isMainVideoStreamURL(target) {
		return true
	}
	stripped := stripKnownSitePathPrefixes(target.Path, prefixes...)
	if stripped == target.Path {
		return false
	}
	clone := *target
	clone.Path = stripped
	clone.RawPath = ""
	return isMainVideoStreamURL(&clone)
}

func isMainVideoStreamRequest(r *http.Request) bool {
	return isMainVideoStreamRequestWithPrefixes(r)
}

func isMainVideoStreamRequestWithPrefixes(r *http.Request, prefixes ...string) bool {
	return r != nil && r.URL != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		!hasUpgradeIntent(r) && !isReservedDynamicRoute(r.URL.Path) &&
		!isPlaybackInfoRequestWithPrefixes(r.URL.Path, prefixes...) &&
		isMainVideoStreamURLWithPrefixes(r.URL, prefixes...)
}

func mainVideoDirectTarget(r *http.Request, upstream *url.URL) *url.URL {
	if r == nil || r.URL == nil || upstream == nil {
		return nil
	}
	target := *r.URL
	base := *upstream
	// Configured base queries can contain origin-only credentials. Direct mode
	// exposes only authentication that was already present in the client URL.
	base.RawQuery = ""
	base.ForceQuery = false
	applyUpstreamURL(&target, &base)
	target.User = nil
	target.Fragment = ""
	target.RawFragment = ""
	return &target
}

func writeMainVideoDirectRedirect(w http.ResponseWriter, target *url.URL) {
	if w == nil || target == nil {
		return
	}
	w.Header().Set("Location", target.String())
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusTemporaryRedirect)
}

// stripKnownSitePathPrefixes strips known site ingress or upstream mount
// prefixes at path-segment boundaries solely for playback/API classification.
// It never strips arbitrary unknown segments or mutates forwarded URLs.
func stripKnownSitePathPrefixes(pathValue string, prefixes ...string) string {
	if pathValue == "" || len(prefixes) == 0 {
		return pathValue
	}
	normalized := make([]string, 0, len(prefixes))
	for _, raw := range prefixes {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "/" {
			continue
		}
		if !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + trimmed
		}
		trimmed = strings.TrimRight(trimmed, "/")
		if trimmed == "" {
			continue
		}
		normalized = append(normalized, trimmed)
	}
	if len(normalized) == 0 {
		return pathValue
	}
	sort.Slice(normalized, func(i, j int) bool {
		return len(normalized[i]) > len(normalized[j])
	})
	current := pathValue
	for progressed := true; progressed; {
		progressed = false
		for _, prefix := range normalized {
			if len(current) < len(prefix) || !strings.EqualFold(current[:len(prefix)], prefix) {
				continue
			}
			if len(current) != len(prefix) && current[len(prefix)] != '/' {
				continue
			}
			rest := current[len(prefix):]
			if rest == "" {
				rest = "/"
			}
			if rest != current {
				current = rest
				progressed = true
				break
			}
		}
	}
	return current
}

func isPlaybackRequest(path string) bool {
	path = strings.ToLower(path)
	switch {
	case strings.HasPrefix(path, "/videos/"),
		strings.HasPrefix(path, "/emby/videos/"),
		strings.HasPrefix(path, "/jellyfin/videos/"),
		strings.HasPrefix(path, "/audio/"),
		strings.HasPrefix(path, "/emby/audio/"),
		strings.HasPrefix(path, "/jellyfin/audio/"),
		strings.HasPrefix(path, "/livetv/"),
		strings.HasPrefix(path, "/emby/livetv/"),
		strings.HasPrefix(path, "/jellyfin/livetv/"):
		return true
	case strings.HasPrefix(path, "/items/"),
		strings.HasPrefix(path, "/emby/items/"),
		strings.HasPrefix(path, "/jellyfin/items/"):
		return strings.Contains(path, "/download") || strings.Contains(path, "/file")
	default:
		return false
	}
}

func isPlaybackRequestWithPrefixes(path string, prefixes ...string) bool {
	if isPlaybackRequest(path) {
		return true
	}
	stripped := stripKnownSitePathPrefixes(path, prefixes...)
	return stripped != path && isPlaybackRequest(stripped)
}

func isPlaybackRedirectEndpoint(pathValue string) bool {
	pathValue = strings.ToLower(pathValue)
	return pathValue == "/emya/video" || pathValue == "/emby/emya/video" || pathValue == "/jellyfin/emya/video" ||
		pathValue == "/emya/subtitle" || pathValue == "/emby/emya/subtitle" || pathValue == "/jellyfin/emya/subtitle"
}

func isPlaybackRedirectEndpointWithPrefixes(pathValue string, prefixes ...string) bool {
	if isPlaybackRedirectEndpoint(pathValue) {
		return true
	}
	stripped := stripKnownSitePathPrefixes(pathValue, prefixes...)
	return stripped != pathValue && isPlaybackRedirectEndpoint(stripped)
}

func isPlaybackInfoRequest(path string) bool {
	parts := strings.Split(strings.ToLower(path), "/")
	if len(parts) == 4 {
		return parts[0] == "" && parts[1] == "items" && parts[2] != "" && parts[3] == "playbackinfo"
	}
	return len(parts) == 5 && parts[0] == "" && (parts[1] == "emby" || parts[1] == "jellyfin") && parts[2] == "items" && parts[3] != "" && parts[4] == "playbackinfo"
}

func isPlaybackInfoRequestWithPrefixes(path string, prefixes ...string) bool {
	if isPlaybackInfoRequest(path) {
		return true
	}
	stripped := stripKnownSitePathPrefixes(path, prefixes...)
	return stripped != path && isPlaybackInfoRequest(stripped)
}

func dynamicStructuredRequestSource(requestPath string) string {
	return dynamicStructuredRequestSourceWithPrefixes(requestPath)
}

func dynamicStructuredRequestSourceWithPrefixes(requestPath string, prefixes ...string) string {
	requestPath = strings.ToLower(requestPath)
	switch {
	case isPlaybackInfoRequestWithPrefixes(requestPath, prefixes...):
		return dynamicDiscoverySourcePlaybackInfo
	case strings.HasSuffix(requestPath, ".m3u8"), strings.HasSuffix(requestPath, ".m3u"):
		return dynamicDiscoverySourceHLS
	case strings.HasSuffix(requestPath, ".mpd"):
		return dynamicDiscoverySourceDASH
	default:
		return ""
	}
}

func dynamicStructuredRequestIdentity(r *http.Request) string {
	return dynamicStructuredRequestIdentityWithPrefixes(r)
}

func dynamicStructuredRequestIdentityWithPrefixes(r *http.Request, prefixes ...string) string {
	if r == nil || r.URL == nil {
		return ""
	}
	source := dynamicStructuredRequestSourceWithPrefixes(r.URL.Path, prefixes...)
	if !dynamicStructuredMethodAllowed(source, r.Method) {
		return ""
	}
	return source
}

// A generic target supplies its API mount in the request itself. Classify the
// terminal API route without changing the actual upstream path or broadening
// the fixed-site classifier used by redirect eligibility and failover.
func pathTargetStructuredRequestIdentity(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	parts := strings.Split(strings.ToLower(r.URL.Path), "/")
	if len(parts) >= 4 && parts[0] == "" && parts[len(parts)-3] == "items" &&
		parts[len(parts)-2] != "" && parts[len(parts)-1] == "playbackinfo" &&
		dynamicStructuredMethodAllowed(dynamicDiscoverySourcePlaybackInfo, r.Method) {
		return dynamicDiscoverySourcePlaybackInfo
	}
	return dynamicStructuredRequestIdentity(r)
}

func isDynamicRedirectEligibleRequest(r *http.Request) bool {
	return isDynamicRedirectEligibleRequestWithPrefixes(r)
}

func isDynamicRedirectEligibleRequestWithPrefixes(r *http.Request, prefixes ...string) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet && r.Method != http.MethodHead || hasUpgradeIntent(r) {
		return false
	}
	return isPlaybackRequestWithPrefixes(r.URL.Path, prefixes...) ||
		isPlaybackRedirectEndpointWithPrefixes(r.URL.Path, prefixes...) ||
		isPlaybackInfoRequestWithPrefixes(r.URL.Path, prefixes...) ||
		dynamicStructuredRequestSourceWithPrefixes(r.URL.Path, prefixes...) != ""
}

func isDynamicRedirectEligibleRequestForState(r *http.Request, state *dynamicSiteState) bool {
	return isDynamicRedirectEligibleRequestForStateWithPrefixes(r, state)
}

func isDynamicRedirectEligibleRequestForStateWithPrefixes(r *http.Request, state *dynamicSiteState, prefixes ...string) bool {
	if isDynamicRedirectEligibleRequestWithPrefixes(r, prefixes...) {
		return true
	}
	if r == nil || r.URL == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) || hasUpgradeIntent(r) || state == nil {
		return false
	}
	now := time.Now()
	if state.hasLearnedPlaybackPath(r.URL.Path, now) {
		return true
	}
	stripped := stripKnownSitePathPrefixes(r.URL.Path, prefixes...)
	return stripped != r.URL.Path && state.hasLearnedPlaybackPath(stripped, now)
}

func upstreamTargetForRequest(r *http.Request, apiTarget, playbackTarget *url.URL) *url.URL {
	return upstreamTargetForRequestWithPrefixes(r, apiTarget, playbackTarget)
}

func upstreamTargetForRequestWithPrefixes(r *http.Request, apiTarget, playbackTarget *url.URL, prefixes ...string) *url.URL {
	if playbackTarget != nil && r != nil && r.URL != nil && isPlaybackRequestWithPrefixes(r.URL.Path, prefixes...) {
		return playbackTarget
	}
	return apiTarget
}

// resolvePlaybackConfiguration is the single interpretation of the persisted
// playback fields used by both runtime routing and diagnostics. The first
// stream_hosts entry becomes the effective playback target only when the
// dedicated playback_target_url is empty; every configured authority remains
// an allowed redirect destination.
func resolvePlaybackConfiguration(playbackTargetURL, streamHostsRaw string) (*url.URL, map[string]bool, error) {
	var playbackTarget *url.URL
	var err error
	if strings.TrimSpace(playbackTargetURL) != "" {
		playbackTarget, err = normalizeTargetURL(playbackTargetURL)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid playback target URL: %w", err)
		}
	}
	var extraHosts []string
	if strings.TrimSpace(streamHostsRaw) != "" {
		if err := json.Unmarshal([]byte(streamHostsRaw), &extraHosts); err != nil {
			return nil, nil, fmt.Errorf("invalid stream_hosts: %w", err)
		}
	}
	playbackHosts := make(map[string]bool, len(extraHosts)+1)
	if playbackTarget != nil {
		playbackHosts[redirectHostKey(playbackTarget)] = true
	}
	for _, raw := range extraHosts {
		parsed, err := normalizeTargetURL(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid stream host %q: %w", raw, err)
		}
		playbackHosts[redirectHostKey(parsed)] = true
		if playbackTarget == nil {
			playbackTarget = parsed
		}
	}
	return playbackTarget, playbackHosts, nil
}

// writeWebSocketGatewayError answers a hijacked client directly, since the
// http.ResponseWriter is no longer usable once the connection is taken over.
