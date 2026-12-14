package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const pathTargetRoutePrefix = "/_proxy/v1/"
const pathTargetRedirectRoutePrefix = pathTargetRoutePrefix + "_redirect/"
const maxNestedPathTargetUnwrapDepth = 16

type pathTargetContextKey struct{}
type pathTargetCredentiallessContextKey struct{}

func pathTargetCredentiallessRequest(request *http.Request) bool {
	if request == nil {
		return false
	}
	credentialless, _ := request.Context().Value(pathTargetCredentiallessContextKey{}).(bool)
	return credentialless
}

func pathTargetRequestContext(ctx context.Context, requestURL *url.URL, target *url.URL) context.Context {
	ctx = context.WithValue(ctx, pathTargetContextKey{}, target)
	// This namespace only removes credentials. Forging it cannot restore
	// credentials or grant a target; ordinary explicit target routes keep their
	// original forwarding policy. Retain the restriction across nested routes
	// and force credentialless whenever nested unwrapping changes authority
	// relative to the outer path prefix.
	if requestURL != nil {
		credentialless := strings.Contains(requestURL.Path, pathTargetRedirectRoutePrefix) ||
			strings.Contains(requestURL.EscapedPath(), pathTargetRedirectRoutePrefix)
		if !credentialless {
			if _, _, _, nestedCredentialless, err := parsePathTargetRequestDetailed(requestURL); err == nil && nestedCredentialless {
				credentialless = true
			}
		}
		if credentialless {
			ctx = context.WithValue(ctx, pathTargetCredentiallessContextKey{}, true)
		}
	}
	return ctx
}

func pathTargetRoutePrefixForCredentials(credentialless bool) string {
	if credentialless {
		return pathTargetRedirectRoutePrefix
	}
	return pathTargetRoutePrefix
}

func parsePathTargetRequest(requestURL *url.URL) (*url.URL, string, string, error) {
	target, upstreamPath, rawPath, _, err := parsePathTargetRequestDetailed(requestURL)
	return target, upstreamPath, rawPath, err
}

func parsePathTargetRequestDetailed(requestURL *url.URL) (*url.URL, string, string, bool, error) {
	if requestURL == nil {
		return nil, "", "", false, fmt.Errorf("invalid path target")
	}
	escapedPath := requestURL.EscapedPath()
	if target, upstreamPath, rawPath, outerCredentialless, matched, err := parseCanonicalPathTargetDetailed(escapedPath); matched {
		if err != nil {
			return nil, "", "", false, err
		}
		if nestedTarget, nestedPath, nestedRawPath, nestedCredentialless, nested, nestedErr := parseNestedCanonicalPathTarget(target, upstreamPath, rawPath); nested {
			if nestedErr != nil {
				return nil, "", "", false, nestedErr
			}
			credentialless := outerCredentialless || nestedCredentialless || !sameRedirectAuthority(target, nestedTarget)
			return nestedTarget, nestedPath, nestedRawPath, credentialless, nil
		}
		return target, upstreamPath, rawPath, outerCredentialless, nil
	}

	var parsed *url.URL
	// Media clients commonly join their path field directly after the
	// gateway address, yielding /http://origin:port/base. Treat that
	// absolute URL path as the upstream base.
	if !strings.HasPrefix(requestURL.Path, "/") {
		return nil, "", "", false, fmt.Errorf("invalid path target")
	}
	var err error
	parsed, err = url.Parse(strings.TrimPrefix(escapedPath, "/"))
	if err != nil || !parsed.IsAbs() {
		parsed, err = url.Parse(strings.TrimPrefix(requestURL.Path, "/"))
	}
	if err != nil {
		return nil, "", "", false, fmt.Errorf("invalid path target URL")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if !parsed.IsAbs() || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, "", "", false, fmt.Errorf("path target must be an absolute HTTP(S) URL")
	}
	outerTarget := &url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	// Some media clients append a rewritten root-relative path to their
	// configured Emby base path. When that path contains the canonical route,
	// route it to its declared target instead of nesting it beneath the frontend.
	if target, upstreamPath, rawPath, nestedCredentialless, matched, nestedErr := parseNestedCanonicalPathTarget(outerTarget, parsed.Path, parsed.RawPath); matched {
		if nestedErr != nil {
			return nil, "", "", false, nestedErr
		}
		credentialless := nestedCredentialless || outerTarget.Host == "" || !sameRedirectAuthority(outerTarget, target)
		return target, upstreamPath, rawPath, credentialless, nil
	}
	if parsed.Host == "" || parsed.Hostname() == "" || parsed.Opaque != "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return nil, "", "", false, fmt.Errorf("invalid path target authority")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return nil, "", "", false, fmt.Errorf("path target contains an invalid port")
	}
	if port := parsed.Port(); port != "" {
		value, portErr := strconv.Atoi(port)
		if portErr != nil || value < 1 || value > 65535 {
			return nil, "", "", false, fmt.Errorf("path target contains an invalid port")
		}
	}
	return outerTarget, parsed.Path, parsed.RawPath, false, nil
}

// findCanonicalPathTargetPrefix locates the first /_proxy/v1/ (or
// /_proxy/v1/_redirect/) route inside an escaped path, unescaping each
// segment independently so percent-encoded unreserved spellings like
// /%5fproxy/v1/ cannot evade nested detection.
func findCanonicalPathTargetPrefix(escapedPath string) (remainder string, credentialless bool, matched bool) {
	if escapedPath == "" {
		return "", false, false
	}
	type segmentSpan struct {
		start int
		end   int
		value string
		valid bool
	}
	spans := make([]segmentSpan, 0, 8)
	offset := 0
	for {
		rel := strings.IndexByte(escapedPath[offset:], '/')
		var end int
		if rel < 0 {
			end = len(escapedPath)
		} else {
			end = offset + rel
		}
		rawSeg := escapedPath[offset:end]
		unescaped, err := url.PathUnescape(rawSeg)
		spans = append(spans, segmentSpan{start: offset, end: end, value: unescaped, valid: err == nil})
		if rel < 0 {
			break
		}
		offset = end + 1
	}
	for i := 0; i+1 < len(spans); i++ {
		if spans[i].valid && spans[i].value == "_proxy" && spans[i+1].valid && spans[i+1].value == "v1" {
			// Require a leading slash before _proxy and a slash after v1.
			if spans[i].start == 0 || escapedPath[spans[i].start-1] != '/' {
				continue
			}
			if spans[i+1].end >= len(escapedPath) || escapedPath[spans[i+1].end] != '/' {
				continue
			}
			afterV1 := spans[i+1].end + 1
			if i+2 < len(spans) && spans[i+2].valid && spans[i+2].value == "_redirect" &&
				spans[i+2].end < len(escapedPath) && escapedPath[spans[i+2].end] == '/' {
				return escapedPath[spans[i+2].end+1:], true, true
			}
			return escapedPath[afterV1:], false, true
		}
	}
	return "", false, false
}

func parseNestedCanonicalPathTarget(outerTarget *url.URL, path, rawPath string) (*url.URL, string, string, bool, bool, error) {
	escapedPath := (&url.URL{Path: path, RawPath: rawPath}).EscapedPath()
	rem, credentialless, matched := findCanonicalPathTargetPrefix(escapedPath)
	if !matched {
		return nil, "", "", false, false, nil
	}
	var (
		target       *url.URL
		upstreamPath string
		upstreamRaw  string
		err          error
	)
	prevTarget := outerTarget
	for depth := 0; depth < maxNestedPathTargetUnwrapDepth; depth++ {
		target, upstreamPath, upstreamRaw, err = parseCanonicalPathTargetRemainder(rem)
		if err != nil {
			return nil, "", "", false, true, err
		}
		if prevTarget != nil && prevTarget.Host != "" && !sameRedirectAuthority(prevTarget, target) {
			credentialless = true
		}
		prevTarget = target
		nextEscaped := (&url.URL{Path: upstreamPath, RawPath: upstreamRaw}).EscapedPath()
		nextRem, nextCredentialless, nextMatched := findCanonicalPathTargetPrefix(nextEscaped)
		if !nextMatched {
			return target, upstreamPath, upstreamRaw, credentialless, true, nil
		}
		if nextCredentialless {
			credentialless = true
		}
		rem = nextRem
	}
	return nil, "", "", false, true, fmt.Errorf("nested path target exceeds maximum depth")
}

func parseCanonicalPathTarget(escapedPath string) (*url.URL, string, string, bool, error) {
	target, upstreamPath, rawPath, _, matched, err := parseCanonicalPathTargetDetailed(escapedPath)
	return target, upstreamPath, rawPath, matched, err
}

func parseCanonicalPathTargetDetailed(escapedPath string) (*url.URL, string, string, bool, bool, error) {
	// Only match at the very beginning of escapedPath (index 0 == leading '/'),
	// and reject protocol-relative or backslash-prefixed paths ("//", "/\").
	if !strings.HasPrefix(escapedPath, "/") || (len(escapedPath) > 1 && (escapedPath[1] == '/' || escapedPath[1] == '\\')) {
		return nil, "", "", false, false, nil
	}
	seg1, rest1, ok1 := strings.Cut(escapedPath[1:], "/")
	if !ok1 {
		return nil, "", "", false, false, nil
	}
	u1, err1 := url.PathUnescape(seg1)
	if err1 != nil || u1 != "_proxy" {
		return nil, "", "", false, false, nil
	}
	seg2, rest2, ok2 := strings.Cut(rest1, "/")
	if !ok2 {
		return nil, "", "", false, false, nil
	}
	u2, err2 := url.PathUnescape(seg2)
	if err2 != nil || u2 != "v1" {
		return nil, "", "", false, false, nil
	}
	credentialless := false
	remaining := rest2
	if seg3, rest3, ok3 := strings.Cut(remaining, "/"); ok3 {
		if u3, err3 := url.PathUnescape(seg3); err3 == nil && u3 == "_redirect" {
			credentialless = true
			remaining = rest3
		}
	}
	target, upstreamPath, rawPath, err := parseCanonicalPathTargetRemainder(remaining)
	return target, upstreamPath, rawPath, credentialless, true, err
}

func parseCanonicalPathTargetRemainder(remaining string) (*url.URL, string, string, error) {
	scheme, remaining, ok := strings.Cut(remaining, "/")
	if !ok {
		return nil, "", "", fmt.Errorf("path target must include a scheme and authority")
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", "", fmt.Errorf("path target supports only http and https")
	}
	authority, escapedUpstreamPath, hasPath := strings.Cut(remaining, "/")
	if authority == "" {
		return nil, "", "", fmt.Errorf("path target authority is required")
	}
	pathValue := ""
	if hasPath {
		pathValue = "/" + escapedUpstreamPath
	}
	parsed, err := url.Parse(scheme + "://" + authority + pathValue)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" || parsed.Opaque != "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return nil, "", "", fmt.Errorf("invalid path target authority")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return nil, "", "", fmt.Errorf("path target contains an invalid port")
	}
	if port := parsed.Port(); port != "" {
		value, portErr := strconv.Atoi(port)
		if portErr != nil || value < 1 || value > 65535 {
			return nil, "", "", fmt.Errorf("path target contains an invalid port")
		}
	}
	return &url.URL{Scheme: scheme, Host: parsed.Host}, parsed.Path, parsed.RawPath, nil
}

func pathTargetRouteURL(target *url.URL) string {
	return pathTargetRouteURLWithCredentials(target, false)
}

// A browser normalizes literal and percent-encoded dot segments before sending
// a gateway URL. Check each wire-path segment separately so encoded slashes
// remain data and cannot make a safe segment look like a parent traversal.
func pathTargetRoutePathHasDotSegments(escapedPath string) bool {
	if strings.Contains(escapedPath, `\`) {
		return true
	}
	for {
		segment, remaining, more := strings.Cut(escapedPath, "/")
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "." || decoded == ".." {
			return true
		}
		if !more {
			return false
		}
		escapedPath = remaining
	}
}

func pathTargetRouteURLWithCredentials(target *url.URL, credentialless bool) string {
	if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" || strings.Contains(target.Host, `\`) {
		return ""
	}
	escapedPath := target.EscapedPath()
	if pathTargetRoutePathHasDotSegments(escapedPath) {
		return ""
	}
	path := pathTargetRoutePrefixForCredentials(credentialless) + target.Scheme + "/" + target.Host + escapedPath
	if target.RawQuery != "" {
		path += "?" + target.RawQuery
	} else if target.ForceQuery {
		path += "?"
	}
	return path
}

func rewritePathTargetResponse(resp *http.Response) {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return
	}
	upstream := resp.Request.URL
	if upstream.Scheme != "http" && upstream.Scheme != "https" || upstream.Host == "" {
		return
	}
	rewritePathTargetSetCookies(resp.Header, upstream)
	location := resp.Header.Get("Location")
	// Only validated gateway routes may survive the upstream redirect boundary.
	resp.Header.Del("Location")
	if location == "" {
		return
	}
	reference, err := url.Parse(location)
	if err != nil {
		return
	}
	resolved := upstream.ResolveReference(reference)
	if resolved.Scheme != "http" && resolved.Scheme != "https" || resolved.Host == "" || resolved.User != nil {
		return
	}
	// Clients can embed a canonical gateway route beneath a configured API
	// base, and an upstream can redirect to that same form. Compare the final
	// target selected by our parser, rather than the outer URL's authority.
	routeStr := pathTargetRouteURL(resolved)
	if routeStr == "" {
		return
	}
	routeURL, err := url.Parse(routeStr)
	if err != nil {
		return
	}
	target, targetPath, targetRawPath, parsedCredentialless, err := parsePathTargetRequestDetailed(routeURL)
	if err != nil {
		return
	}
	target.Path, target.RawPath = targetPath, targetRawPath
	target.RawQuery, target.ForceQuery = resolved.RawQuery, resolved.ForceQuery
	credentialless := pathTargetCredentiallessRequest(resp.Request) ||
		parsedCredentialless ||
		strings.Contains(routeURL.EscapedPath(), pathTargetRedirectRoutePrefix) || !sameRedirectAuthority(upstream, target)
	if sameRedirectAuthority(upstream, target) {
		// Equivalent case/default-port spellings should not move a session out
		// of the route prefix under which its cookie was issued.
		target.Scheme, target.Host = upstream.Scheme, upstream.Host
	}
	if route := pathTargetRouteURLWithCredentials(target, credentialless); route != "" {
		resp.Header.Set("Location", route)
	}
}

func rewritePathTargetSetCookies(header http.Header, upstream *url.URL) {
	if header == nil || upstream == nil {
		return
	}
	values := header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	bases := []string{pathTargetRoutePrefix + upstream.Scheme + "/" + upstream.Host, "/" + upstream.Scheme + "://" + upstream.Host}
	header.Del("Set-Cookie")
	for _, value := range values {
		cookie, err := http.ParseSetCookie(value)
		if err != nil {
			continue
		}
		cookie.Domain = ""
		cookiePath := cookie.Path
		if cookiePath == "" || !strings.HasPrefix(cookiePath, "/") {
			cookiePath = "/"
			if lastSlash := strings.LastIndexByte(upstream.EscapedPath(), '/'); lastSlash > 0 {
				cookiePath = upstream.EscapedPath()[:lastSlash]
			}
		}
		// Both documented forms select the same target. Keep independent cookie
		// aliases so a compatibility API request and a canonical media request
		// share a session without widening the cookie to other targets.
		for _, base := range bases {
			cookie.Path = base + cookiePath
			header.Add("Set-Cookie", cookie.String())
		}
	}
}
