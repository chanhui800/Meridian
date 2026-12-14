package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	userIdentityResponseBodyLimit = 256 << 10
	userIdentityMaxUserIDBytes    = 128
	userIdentityMaxUserNameBytes  = 128
	userIdentityMemoryLimit       = 4096
	userIdentityTokenTTL          = 7 * 24 * time.Hour
	userIdentityDeviceTTL         = 24 * time.Hour
	userIdentityLookupCooldown    = 5 * time.Minute
	userIdentityLookupTimeout     = 5 * time.Second
	userIdentityLookupConcurrency = 4
)

var userIdentityLookupSem = make(chan struct{}, userIdentityLookupConcurrency)

// embyUserIdentityLookupEnabled gates the bounded background username lookup.
// Production keeps it on; the test binary turns it off globally so tests that
// assert on every upstream request stay deterministic.
var embyUserIdentityLookupEnabled atomic.Bool

func init() { embyUserIdentityLookupEnabled.Store(true) }

type siteUserIdentityEvent struct {
	SiteID       int64
	SourceKey    string
	UserID       string
	UserName     string
	ObservedAtMS int64
}

type userIdentityLookupKey struct {
	siteID    int64
	sourceKey string
	id        string
}

type userIdentityCacheEntry struct {
	userID       string
	userName     string
	observedAtMS int64
	updatedAt    time.Time
	verified     bool
}

type userIdentityCache struct {
	mu             sync.RWMutex
	byUserID       map[userIdentityLookupKey]userIdentityCacheEntry
	byToken        map[userIdentityLookupKey]userIdentityCacheEntry
	byDevice       map[userIdentityLookupKey]userIdentityCacheEntry
	lookupCooldown map[userIdentityLookupKey]time.Time
}

func newUserIdentityCache() *userIdentityCache {
	return &userIdentityCache{
		byUserID:       make(map[userIdentityLookupKey]userIdentityCacheEntry),
		byToken:        make(map[userIdentityLookupKey]userIdentityCacheEntry),
		byDevice:       make(map[userIdentityLookupKey]userIdentityCacheEntry),
		lookupCooldown: make(map[userIdentityLookupKey]time.Time),
	}
}

func (c *userIdentityCache) copySiteEntries(fromSiteID, toSiteID int64, dst *userIdentityCache, now time.Time) {
	if c == nil || dst == nil || fromSiteID <= 0 || toSiteID <= 0 {
		return
	}
	c.mu.RLock()
	byUserID := make(map[userIdentityLookupKey]userIdentityCacheEntry)
	for k, v := range c.byUserID {
		if k.siteID == fromSiteID {
			byUserID[userIdentityLookupKey{siteID: toSiteID, sourceKey: k.sourceKey, id: k.id}] = v
		}
	}
	byToken := make(map[userIdentityLookupKey]userIdentityCacheEntry)
	for k, v := range c.byToken {
		if k.siteID == fromSiteID && (v.updatedAt.IsZero() || now.Sub(v.updatedAt) <= userIdentityTokenTTL) {
			byToken[userIdentityLookupKey{siteID: toSiteID, sourceKey: k.sourceKey, id: k.id}] = v
		}
	}
	byDevice := make(map[userIdentityLookupKey]userIdentityCacheEntry)
	for k, v := range c.byDevice {
		if k.siteID == fromSiteID && (v.updatedAt.IsZero() || now.Sub(v.updatedAt) <= userIdentityDeviceTTL) {
			byDevice[userIdentityLookupKey{siteID: toSiteID, sourceKey: k.sourceKey, id: k.id}] = v
		}
	}
	c.mu.RUnlock()

	dst.mu.Lock()
	defer dst.mu.Unlock()
	for k, v := range byUserID {
		if len(dst.byUserID) >= userIdentityMemoryLimit {
			break
		}
		dst.byUserID[k] = v
	}
	for k, v := range byToken {
		if len(dst.byToken) >= userIdentityMemoryLimit {
			break
		}
		dst.byToken[k] = v
	}
	for k, v := range byDevice {
		if len(dst.byDevice) >= userIdentityMemoryLimit {
			break
		}
		dst.byDevice[k] = v
	}
}

func (c *userIdentityCache) deleteSite(siteID int64) {
	if c == nil || siteID <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.byUserID {
		if key.siteID == siteID {
			delete(c.byUserID, key)
		}
	}
	for key := range c.byToken {
		if key.siteID == siteID {
			delete(c.byToken, key)
		}
	}
	for key := range c.byDevice {
		if key.siteID == siteID {
			delete(c.byDevice, key)
		}
	}
	for key := range c.lookupCooldown {
		if key.siteID == siteID {
			delete(c.lookupCooldown, key)
		}
	}
}

type embyObservedUserContextKey struct{}

type embyObservedUserTracker struct {
	mu       sync.RWMutex
	userID   string
	userName string
}

func (t *embyObservedUserTracker) Set(userID, userName string) {
	if t == nil {
		return
	}
	userID = normalizeEmbyUserID(userID)
	userName = sanitizeEmbyUserName(userName)
	if userID == "" && userName == "" {
		return
	}
	t.mu.Lock()
	if userID != "" {
		t.userID = userID
	}
	if userName != "" {
		t.userName = userName
	}
	t.mu.Unlock()
}

func (t *embyObservedUserTracker) Get() (string, string) {
	if t == nil {
		return "", ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.userID, t.userName
}

func embyObservedUserTrackerFromContext(ctx context.Context) *embyObservedUserTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(embyObservedUserContextKey{}).(*embyObservedUserTracker)
	return tracker
}

func normalizeEmbyUserID(raw string) string {
	cleaned := requestLogSafeText(raw, userIdentityMaxUserIDBytes)
	if cleaned == "" {
		return ""
	}
	lower := strings.ToLower(cleaned)
	if len(lower) == 32 && isHexString(lower) {
		return lower
	}
	if len(lower) == 36 && lower[8] == '-' && lower[13] == '-' && lower[18] == '-' && lower[23] == '-' {
		compact := strings.ReplaceAll(lower, "-", "")
		if len(compact) == 32 && isHexString(compact) {
			return compact
		}
	}
	return cleaned
}

func sanitizeEmbyUserName(raw string) string {
	return requestLogSafeText(raw, userIdentityMaxUserNameBytes)
}

func validSiteUserIdentityEvent(event siteUserIdentityEvent) bool {
	if event.SiteID <= 0 || event.ObservedAtMS <= 0 {
		return false
	}
	if event.SourceKey != "" && (len(event.SourceKey) != sha256.Size*2 || !isHexString(event.SourceKey)) {
		return false
	}
	userID := normalizeEmbyUserID(event.UserID)
	userName := sanitizeEmbyUserName(event.UserName)
	return userID != "" && userName != ""
}

func (d *DB) userIdentityTokenHash(siteID int64, sourceKey, token string) string {
	hashSiteID := siteID
	if d != nil && d.edgeEphemeral && len(d.edgeCentralSiteIDs) > 0 {
		if centralID := d.edgeCentralSiteIDs[siteID]; centralID > 0 {
			hashSiteID = centralID
		}
	}
	return embyIdentityTokenHash(hashSiteID, sourceKey, token)
}

func embyIdentityTokenHash(siteID int64, sourceKey, token string) string {
	token = strings.TrimSpace(token)
	if siteID <= 0 || token == "" || len(token) > watchHistoryMaxTokenBytes || strings.ContainsAny(token, "\r\n") {
		return ""
	}
	mac := hmac.New(sha256.New, jwtSecret)
	_, _ = mac.Write([]byte("meridian-user-identity-token-v1\x00"))
	_, _ = mac.Write([]byte(strconv.FormatInt(siteID, 10)))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(sourceKey))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

func splitNonEmptyPathSegments(path string) []string {
	rawParts := strings.Split(path, "/")
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part == "" {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

func isReservedEmbyUsersSegment(lower string) bool {
	switch lower {
	case "", ".", "..", "authenticatebyname", "authenticatewithquickconnect", "public", "me", "new", "forgotpassword", "configuration", "password", "images":
		return true
	default:
		return false
	}
}

func extractEmbyUserIDFromPath(path string) string {
	parts := splitNonEmptyPathSegments(path)
	for index, part := range parts {
		if !strings.EqualFold(part, "users") || index+1 >= len(parts) {
			continue
		}
		candidate := strings.TrimSpace(parts[index+1])
		if isReservedEmbyUsersSegment(strings.ToLower(candidate)) {
			continue
		}
		if decoded, err := url.PathUnescape(candidate); err == nil && decoded != "" {
			candidate = decoded
		}
		if normalized := normalizeEmbyUserID(candidate); normalized != "" && !isReservedEmbyUsersSegment(strings.ToLower(normalized)) {
			return normalized
		}
	}
	return ""
}

func stripEmbyFormatSuffix(seg string) string {
	for _, suffix := range []string{".json", ".xml", ".jsv", ".csv"} {
		if strings.HasSuffix(seg, suffix) && len(seg) > len(suffix) {
			return strings.TrimSuffix(seg, suffix)
		}
	}
	return seg
}

func embyUserIdentityRouteKind(method, path string) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	path = cleanUpstreamDotSegments(path)
	parts := splitNonEmptyPathSegments(strings.ToLower(path))
	n := len(parts)
	if n == 0 {
		return ""
	}
	last := stripEmbyFormatSuffix(parts[n-1])
	switch method {
	case http.MethodPost:
		if last == "authenticateuserbyname" {
			return "auth"
		}
		if n >= 2 && parts[n-2] == "users" && (last == "authenticatebyname" || last == "authenticatewithquickconnect") {
			return "auth"
		}
	case http.MethodGet:
		if n >= 2 && parts[n-2] == "quickconnect" && last == "connect" {
			return "auth"
		}
		if last == "sessions" {
			return "sessions"
		}
		if last == "users" {
			return "user_list"
		}
		if n >= 2 && parts[n-2] == "users" {
			if last == "public" {
				return "user_list"
			}
			if last == "me" {
				return "user_me"
			}
			if !isReservedEmbyUsersSegment(last) {
				return "user_profile"
			}
		}
	}
	return ""
}

func isEmbyUserIdentityPath(method, path string) bool {
	return embyUserIdentityRouteKind(method, path) != ""
}

func userIdentitySourceMount(path string) string {
	path = cleanUpstreamDotSegments(path)
	if mount, _, matched := watchHistorySourceRoute(path); matched {
		return mount
	}
	parts := splitNonEmptyPathSegments(path)
	for index, part := range parts {
		switch strings.ToLower(part) {
		case "users", "sessions", "items", "shows", "videos", "audio", "playback", "quickconnect", "library", "system", "embywebsocket", "socket",
			"displaypreferences", "genres", "studios", "persons", "artists", "musicgenres", "search", "playlists", "livetv", "plugins", "branding",
			"localization", "scheduledtasks", "mediainfo", "subtitles", "environment", "sync", "connect", "devices", "auth", "web",
			"useritems", "userviews", "userplayeditems", "userfavoriteitems", "movies", "tvshows", "collections", "trailers", "channels", "images",
			"packages", "repositories", "startup", "backup", "clientlog", "api":
			if index == 0 {
				return ""
			}
			return "/" + strings.Join(parts[:index], "/")
		}
	}
	return ""
}

func userIdentitySourceKeyFromRequest(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL)
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return ""
	}
	return watchHistorySourceDigest(authority, userIdentitySourceMount(request.URL.Path))
}

func userIdentityAlternateSourceKeyFromRequest(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL)
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return ""
	}
	mount := userIdentitySourceMount(request.URL.Path)
	altMount := pathTargetAlternateSourceMount(mount)
	if altMount == mount {
		return ""
	}
	return watchHistorySourceDigest(authority, altMount)
}

type embyRequestCredentials struct {
	userID         string
	headerUserID   string
	userName       string
	token          string
	tokenFromQuery bool
	deviceID       string
}

const watchBanMultiCredLimit = 16

type embyMultiRequestCredentials struct {
	tokens         []string
	userIDs        []string
	userNames      []string
	deviceIDs      []string
	truncated      bool
	malformedQuery bool
	malformedAuth  bool
}

func appendUniqueBounded(dst []string, value string, limit int) ([]string, bool) {
	if value == "" {
		return dst, false
	}
	for _, existing := range dst {
		if existing == value {
			return dst, false
		}
	}
	if len(dst) >= limit {
		return dst, true
	}
	return append(dst, value), false
}

func appendUniqueBoundedFold(dst []string, value string, limit int) ([]string, bool) {
	if value == "" {
		return dst, false
	}
	for _, existing := range dst {
		if strings.EqualFold(existing, value) {
			return dst, false
		}
	}
	if len(dst) >= limit {
		return dst, true
	}
	return append(dst, value), false
}

// splitCommaOutsideDoubleQuotes splits on commas outside double quotes only
// (Emby/Jellyfin only quote with '"', never '\'' or backslash escapes) and
// reports whether a double quote was left unclosed.
func splitCommaOutsideDoubleQuotes(raw string) ([]string, bool) {
	parts := make([]string, 0, 6)
	start := 0
	inQuote := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && ch == ',' {
			parts = append(parts, raw[start:i])
			start = i + 1
		}
	}
	parts = append(parts, raw[start:])
	return parts, inQuote
}

// scanEmbyAuthKeyValues scans whitespace- and comma-delimited key=value pairs
// (e.g. `MediaBrowser Client="App" Token="tok" DeviceId="dev"`), supporting
// both quoted and bare values so space-delimited Jellyfin headers cannot evade
// credential extraction.
func scanEmbyAuthKeyValues(raw string, add func(key, val string)) {
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && raw[i] != '=' && raw[i] != ',' && raw[i] != ' ' && raw[i] != '\t' {
			i++
		}
		key := strings.TrimSpace(raw[keyStart:i])
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n || raw[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		var val string
		if raw[i] == '"' {
			i++
			valStart := i
			for i < n && raw[i] != '"' {
				i++
			}
			val = raw[valStart:i]
			if i < n && raw[i] == '"' {
				i++
			}
		} else {
			valStart := i
			for i < n && raw[i] != ',' && raw[i] != ' ' && raw[i] != '\t' {
				i++
			}
			val = raw[valStart:i]
		}
		add(key, val)
	}
}

func extractAllEmbyAuthorizationValues(raw string, out *embyMultiRequestCredentials) {
	if raw == "" || out == nil {
		return
	}
	var trunc bool
	addPair := func(key, val string) {
		val = strings.Trim(strings.TrimSpace(val), `"`)
		if val == "" {
			return
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "token":
			out.tokens, trunc = appendUniqueBounded(out.tokens, val, watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
		case "userid":
			out.userIDs, trunc = appendUniqueBounded(out.userIDs, normalizeEmbyUserID(val), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
			if strings.ContainsAny(val, "%+") {
				if decoded, err := url.QueryUnescape(val); err == nil && decoded != "" && decoded != val {
					out.userIDs, trunc = appendUniqueBounded(out.userIDs, normalizeEmbyUserID(decoded), watchBanMultiCredLimit)
					out.truncated = out.truncated || trunc
				}
			}
		case "username":
			out.userNames, trunc = appendUniqueBoundedFold(out.userNames, sanitizeEmbyUserName(val), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
			if strings.ContainsAny(val, "%+") {
				if decoded, err := url.QueryUnescape(val); err == nil && decoded != "" && decoded != val {
					out.userNames, trunc = appendUniqueBoundedFold(out.userNames, sanitizeEmbyUserName(decoded), watchBanMultiCredLimit)
					out.truncated = out.truncated || trunc
				}
			}
		case "deviceid":
			out.deviceIDs, trunc = appendUniqueBounded(out.deviceIDs, requestLogSafeText(val, watchHistoryMaxIdentityBytes), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
			if strings.ContainsAny(val, "%+") {
				if decoded, err := url.QueryUnescape(val); err == nil && decoded != "" && decoded != val {
					out.deviceIDs, trunc = appendUniqueBounded(out.deviceIDs, requestLogSafeText(decoded, watchHistoryMaxIdentityBytes), watchBanMultiCredLimit)
					out.truncated = out.truncated || trunc
				}
			}
		}
	}
	// First run the quote-aware Emby authorization parser so quoted values
	// containing commas (e.g. DeviceId="iPad, Pro") match watch_sessions and
	// watch_bans identically.
	parsed := watchHistoryEmbyAuthorizationIdentity(raw)
	if parsed.token != "" {
		addPair("token", parsed.token)
	}
	if parsed.userID != "" {
		addPair("userid", parsed.userID)
	}
	if parsed.userName != "" {
		addPair("username", parsed.userName)
	}
	if parsed.deviceID != "" {
		addPair("deviceid", parsed.deviceID)
	}
	// Detect malformed quote structures (unclosed quotes or backslash-escaped
	// quotes) so parser differentials fail closed on banned hosts.
	quotedParts, unclosedQuote := splitCommaOutsideDoubleQuotes(raw)
	if unclosedQuote || strings.Contains(raw, `\"`) {
		out.malformedAuth = true
	}
	scanPart := func(part string) {
		part = strings.TrimSpace(part)
		if part == "" {
			return
		}
		if eqIdx := strings.IndexByte(part, '='); eqIdx > 0 {
			prefix := strings.TrimSpace(part[:eqIdx])
			if spaceIdx := strings.LastIndexAny(prefix, " \t"); spaceIdx >= 0 {
				prefix = strings.TrimSpace(prefix[spaceIdx+1:])
			}
			addPair(prefix, part[eqIdx+1:])
		}
	}
	for _, part := range quotedParts {
		scanPart(part)
	}
	// Also scan naive comma-split segments and whitespace-delimited key=value
	// pairs (matching Jellyfin/Emby AuthorizationContext tolerance).
	for _, part := range strings.Split(raw, ",") {
		scanPart(part)
	}
	scanEmbyAuthKeyValues(raw, addPair)
}

// extractAllEmbyRequestCredentials collects all non-empty candidate tokens,
// user IDs, usernames, and device IDs across every header occurrence, query
// parameter value, and path segment so a decoy header cannot shadow a banned
// credential carried elsewhere in the same request.
func extractAllEmbyRequestCredentials(request *http.Request) embyMultiRequestCredentials {
	var out embyMultiRequestCredentials
	if request == nil {
		return out
	}
	var trunc bool
	for _, header := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		for _, raw := range request.Header.Values(header) {
			extractAllEmbyAuthorizationValues(raw, &out)
		}
	}
	for _, header := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		for _, raw := range request.Header.Values(header) {
			out.tokens, trunc = appendUniqueBounded(out.tokens, strings.TrimSpace(raw), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
		}
	}
	for _, header := range []string{"X-Emby-User-Id", "X-MediaBrowser-User-Id"} {
		for _, raw := range request.Header.Values(header) {
			out.userIDs, trunc = appendUniqueBounded(out.userIDs, normalizeEmbyUserID(raw), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
		}
	}
	for _, header := range []string{"X-Emby-Device-Id", "X-MediaBrowser-Device-Id"} {
		for _, raw := range request.Header.Values(header) {
			out.deviceIDs, trunc = appendUniqueBounded(out.deviceIDs, requestLogSafeText(raw, watchHistoryMaxIdentityBytes), watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
		}
	}
	if request.URL != nil {
		if pathUID := extractEmbyUserIDFromPath(request.URL.Path); pathUID != "" {
			out.userIDs, trunc = appendUniqueBounded(out.userIDs, pathUID, watchBanMultiCredLimit)
			out.truncated = out.truncated || trunc
		}
		if cleanedPath := cleanUpstreamDotSegments(request.URL.Path); cleanedPath != request.URL.Path {
			if pathUID := extractEmbyUserIDFromPath(cleanedPath); pathUID != "" {
				out.userIDs, trunc = appendUniqueBounded(out.userIDs, pathUID, watchBanMultiCredLimit)
				out.truncated = out.truncated || trunc
			}
		}
		if request.URL.RawQuery != "" {
			qValues, err := url.ParseQuery(request.URL.RawQuery)
			if err != nil {
				out.malformedQuery = true
			}
			for key, vals := range qValues {
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "api_key", "apikey", "x-emby-token", "x-mediabrowser-token":
					for _, v := range vals {
						out.tokens, trunc = appendUniqueBounded(out.tokens, strings.TrimSpace(v), watchBanMultiCredLimit)
						out.truncated = out.truncated || trunc
					}
				case "userid", "user_id":
					for _, v := range vals {
						out.userIDs, trunc = appendUniqueBounded(out.userIDs, normalizeEmbyUserID(v), watchBanMultiCredLimit)
						out.truncated = out.truncated || trunc
					}
				case "deviceid", "device_id":
					for _, v := range vals {
						out.deviceIDs, trunc = appendUniqueBounded(out.deviceIDs, requestLogSafeText(v, watchHistoryMaxIdentityBytes), watchBanMultiCredLimit)
						out.truncated = out.truncated || trunc
					}
				}
			}
		}
	}
	return out
}

func extractEmbyRequestCredentials(request *http.Request) embyRequestCredentials {
	if request == nil {
		return embyRequestCredentials{}
	}
	var creds embyRequestCredentials
	for _, header := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		candidate := watchHistoryEmbyAuthorizationIdentity(request.Header.Get(header))
		if creds.headerUserID == "" {
			creds.headerUserID = normalizeEmbyUserID(candidate.userID)
		}
		if creds.userID == "" {
			creds.userID = normalizeEmbyUserID(candidate.userID)
		}
		if creds.userName == "" {
			creds.userName = sanitizeEmbyUserName(candidate.userName)
		}
		if creds.token == "" {
			creds.token = strings.TrimSpace(candidate.token)
		}
		if creds.deviceID == "" {
			creds.deviceID = requestLogSafeText(candidate.deviceID, watchHistoryMaxIdentityBytes)
		}
	}
	if creds.token == "" {
		for _, candidate := range []struct {
			value     string
			fromQuery bool
		}{
			{request.Header.Get("X-Emby-Token"), false},
			{request.Header.Get("X-MediaBrowser-Token"), false},
			{watchHistoryQueryValue(request, "api_key"), true},
			{watchHistoryQueryValue(request, "apiKey"), true},
			{watchHistoryQueryValue(request, "X-Emby-Token"), true},
			{watchHistoryQueryValue(request, "X-MediaBrowser-Token"), true},
		} {
			if value := strings.TrimSpace(candidate.value); value != "" {
				creds.token = value
				creds.tokenFromQuery = candidate.fromQuery
				break
			}
		}
	}
	if creds.userID == "" {
		for _, candidate := range []string{
			request.Header.Get("X-Emby-User-Id"),
			request.Header.Get("X-MediaBrowser-User-Id"),
			watchHistoryQueryValue(request, "UserId"),
			watchHistoryQueryValue(request, "userId"),
			watchHistoryQueryValue(request, "user_id"),
		} {
			if normalized := normalizeEmbyUserID(candidate); normalized != "" {
				creds.userID = normalized
				break
			}
		}
	}
	if creds.userID == "" && request.URL != nil {
		creds.userID = extractEmbyUserIDFromPath(request.URL.Path)
	}
	if creds.deviceID == "" {
		for _, candidate := range []string{
			request.Header.Get("X-Emby-Device-Id"),
			request.Header.Get("X-MediaBrowser-Device-Id"),
			watchHistoryQueryValue(request, "DeviceId"),
			watchHistoryQueryValue(request, "deviceId"),
		} {
			if cleaned := requestLogSafeText(candidate, watchHistoryMaxIdentityBytes); cleaned != "" {
				creds.deviceID = cleaned
				break
			}
		}
	}
	return creds
}

func evictOldestUserIdentityLocked(entries map[userIdentityLookupKey]userIdentityCacheEntry, now time.Time, ttl time.Duration) {
	if len(entries) < userIdentityMemoryLimit {
		return
	}
	if ttl > 0 {
		for key, entry := range entries {
			if now.Sub(entry.updatedAt) > ttl {
				delete(entries, key)
			}
		}
		if len(entries) < userIdentityMemoryLimit {
			return
		}
	}
	var oldestKey userIdentityLookupKey
	var oldest time.Time
	found := false
	for key, entry := range entries {
		if !found || entry.updatedAt.Before(oldest) {
			oldestKey, oldest, found = key, entry.updatedAt, true
		}
	}
	if found {
		delete(entries, oldestKey)
	}
}

func (d *DB) loadUserIdentityCache() {
	if d == nil || d.db == nil || d.userIdentities == nil {
		return
	}
	rows, err := d.db.Query(`SELECT site_id, source_key, user_id, user_name, updated_at_ms
		FROM site_user_identities ORDER BY updated_at_ms DESC LIMIT ?`, userIdentityMemoryLimit)
	if err != nil {
		return
	}
	defer rows.Close()
	now := time.Now()
	d.userIdentities.mu.Lock()
	defer d.userIdentities.mu.Unlock()
	for rows.Next() {
		var siteID, updatedAtMS int64
		var sourceKey, userID, userName string
		if err := rows.Scan(&siteID, &sourceKey, &userID, &userName, &updatedAtMS); err != nil {
			return
		}
		userID = normalizeEmbyUserID(userID)
		userName = sanitizeEmbyUserName(userName)
		if siteID <= 0 || userID == "" || userName == "" {
			continue
		}
		d.userIdentities.byUserID[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: userID}] = userIdentityCacheEntry{
			userID:       userID,
			userName:     userName,
			observedAtMS: updatedAtMS,
			updatedAt:    now,
		}
	}
}

func (d *DB) rememberUserIdentity(siteID int64, sourceKey, userID, userName, token, deviceID string, observedAtMS int64, persist bool) {
	d.rememberUserIdentityWithVerification(siteID, sourceKey, userID, userName, token, deviceID, observedAtMS, persist, false)
}

func (d *DB) rememberUserIdentityWithVerification(siteID int64, sourceKey, userID, userName, token, deviceID string, observedAtMS int64, persist, verifiedToken bool) {
	if d == nil || siteID <= 0 {
		return
	}
	userID = normalizeEmbyUserID(userID)
	userName = sanitizeEmbyUserName(userName)
	deviceID = requestLogSafeText(deviceID, watchHistoryMaxIdentityBytes)
	if userName == "" {
		return
	}
	if observedAtMS <= 0 {
		observedAtMS = time.Now().UnixMilli()
	}
	now := time.Now()
	tokenHash := d.userIdentityTokenHash(siteID, sourceKey, token)
	changedPersistent := false

	if d.userIdentities != nil {
		d.userIdentities.mu.Lock()
		if userID != "" {
			key := userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: userID}
			existing, ok := d.userIdentities.byUserID[key]
			if !ok || observedAtMS >= existing.observedAtMS {
				if !ok || existing.userName != userName || observedAtMS > existing.observedAtMS+int64((5*time.Minute)/time.Millisecond) {
					changedPersistent = true
				}
				if !ok {
					evictOldestUserIdentityLocked(d.userIdentities.byUserID, now, 0)
				}
				d.userIdentities.byUserID[key] = userIdentityCacheEntry{
					userID:       userID,
					userName:     userName,
					observedAtMS: observedAtMS,
					updatedAt:    now,
				}
			}
		}
		if tokenHash != "" {
			key := userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: tokenHash}
			existing, ok := d.userIdentities.byToken[key]
			// Never let an unverified heuristic binding overwrite or downgrade
			// a server-verified (AuthenticateByName AccessToken / GET /Users/Me) binding.
			canUpdate := !ok ||
				(verifiedToken && (!existing.verified || observedAtMS >= existing.observedAtMS)) ||
				(!existing.verified && observedAtMS >= existing.observedAtMS)
			if canUpdate {
				if !ok {
					evictOldestUserIdentityLocked(d.userIdentities.byToken, now, userIdentityTokenTTL)
				}
				d.userIdentities.byToken[key] = userIdentityCacheEntry{
					userID:       userID,
					userName:     userName,
					observedAtMS: observedAtMS,
					updatedAt:    now,
					verified:     verifiedToken || (ok && existing.verified),
				}
			}
		}
		if deviceID != "" {
			key := userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: deviceID}
			if _, ok := d.userIdentities.byDevice[key]; !ok {
				evictOldestUserIdentityLocked(d.userIdentities.byDevice, now, userIdentityDeviceTTL)
			}
			d.userIdentities.byDevice[key] = userIdentityCacheEntry{
				userID:       userID,
				userName:     userName,
				observedAtMS: observedAtMS,
				updatedAt:    now,
			}
		}
		d.userIdentities.mu.Unlock()
	}
	if persist && userID != "" && changedPersistent {
		d.EnqueueSiteUserIdentity(siteUserIdentityEvent{
			SiteID:       siteID,
			SourceKey:    sourceKey,
			UserID:       userID,
			UserName:     userName,
			ObservedAtMS: observedAtMS,
		})
	}
}

func (d *DB) EnqueueSiteUserIdentity(event siteUserIdentityEvent) bool {
	if d == nil {
		return false
	}
	event.UserID = normalizeEmbyUserID(event.UserID)
	event.UserName = sanitizeEmbyUserName(event.UserName)
	if !validSiteUserIdentityEvent(event) {
		return false
	}
	if d.edgeEphemeral {
		if d.edgeTelemetrySink != nil {
			d.edgeTelemetrySink(edgeTelemetryEvent{Kind: "user_identity", UserIdentity: event})
		}
		return true
	}
	command := dynamicObservationCommand{kind: dynamicObservationCommandUserIdentityUpsert, userIdentity: event}
	if !d.dynamicObservationGate.TryRLock() {
		return false
	}
	defer d.dynamicObservationGate.RUnlock()
	if d.dynamicObservationClosed.Load() || d.dynamicObservationQueue == nil {
		return false
	}
	select {
	case d.dynamicObservationQueue <- command:
		return true
	default:
		return false
	}
}

func upsertSiteUserIdentityTx(tx *sql.Tx, event siteUserIdentityEvent) error {
	event.UserID = normalizeEmbyUserID(event.UserID)
	event.UserName = sanitizeEmbyUserName(event.UserName)
	if !validSiteUserIdentityEvent(event) {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO site_user_identities (site_id, source_key, user_id, user_name, updated_at_ms)
		SELECT ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM sites WHERE id=?)
		ON CONFLICT(site_id, source_key, user_id) DO UPDATE SET
			user_name=CASE WHEN excluded.updated_at_ms>=site_user_identities.updated_at_ms OR site_user_identities.user_name='' THEN excluded.user_name ELSE site_user_identities.user_name END,
			updated_at_ms=MAX(site_user_identities.updated_at_ms, excluded.updated_at_ms)`,
		event.SiteID, event.SourceKey, event.UserID, event.UserName, event.ObservedAtMS, event.SiteID)
	return err
}

func backfillRecentRequestLogUserNameTx(tx *sql.Tx, siteID int64, sourceKey, userID, userName string, nowMS int64) error {
	userID = normalizeEmbyUserID(userID)
	userName = sanitizeEmbyUserName(userName)
	if tx == nil || siteID <= 0 || userID == "" || userName == "" {
		return nil
	}
	cutoffMS := nowMS - int64(recentRequestLogBackfillWindow/time.Millisecond)
	if cutoffMS < 0 {
		cutoffMS = 0
	}
	_, err := tx.Exec(`UPDATE request_logs SET user_name=?
		WHERE site_id=? AND recorded_at_ms>=? AND source_key=? AND user_id=? AND COALESCE(user_name,'')=''`,
		userName, siteID, cutoffMS, sourceKey, userID)
	return err
}

func (d *DB) upsertSiteUserIdentity(event siteUserIdentityEvent) error {
	if d == nil || d.db == nil {
		return nil
	}
	event.UserID = normalizeEmbyUserID(event.UserID)
	event.UserName = sanitizeEmbyUserName(event.UserName)
	if !validSiteUserIdentityEvent(event) {
		return nil
	}
	_, err := d.db.Exec(`INSERT INTO site_user_identities (site_id, source_key, user_id, user_name, updated_at_ms)
		SELECT ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM sites WHERE id=?)
		ON CONFLICT(site_id, source_key, user_id) DO UPDATE SET
			user_name=CASE WHEN excluded.updated_at_ms>=site_user_identities.updated_at_ms OR site_user_identities.user_name='' THEN excluded.user_name ELSE site_user_identities.user_name END,
			updated_at_ms=MAX(site_user_identities.updated_at_ms, excluded.updated_at_ms)`,
		event.SiteID, event.SourceKey, event.UserID, event.UserName, event.ObservedAtMS, event.SiteID)
	if err != nil {
		return err
	}
	if d.currentSystemSettings().LogWriteUser {
		cutoffMS := time.Now().UnixMilli() - int64(recentRequestLogBackfillWindow/time.Millisecond)
		if cutoffMS < 0 {
			cutoffMS = 0
		}
		_, _ = d.db.Exec(`UPDATE request_logs SET user_name=?
			WHERE site_id=? AND recorded_at_ms>=? AND source_key=? AND user_id=? AND COALESCE(user_name,'')=''`,
			event.UserName, event.SiteID, cutoffMS, event.SourceKey, event.UserID)
	}
	return nil
}

func (d *DB) lookupPersistedUserNameTx(tx *sql.Tx, siteID int64, sourceKey, userID string) string {
	userID = normalizeEmbyUserID(userID)
	if tx == nil || siteID <= 0 || userID == "" {
		return ""
	}
	var userName string
	if err := tx.QueryRow(`SELECT user_name FROM site_user_identities WHERE site_id=? AND source_key=? AND user_id=?`,
		siteID, sourceKey, userID).Scan(&userName); err != nil {
		return ""
	}
	return sanitizeEmbyUserName(userName)
}

// lookupUniquePersistedUserNameByIDTx returns a username for (siteID, userID)
// across path-target sources only when every known source for that site agrees
// on one unique username. Used strictly for request-log enrichment when a
// client carries its Emby UserId onto a redirected CDN/image/stream host.
func (d *DB) lookupUniquePersistedUserNameByIDTx(tx *sql.Tx, siteID int64, userID string) string {
	userID = normalizeEmbyUserID(userID)
	if tx == nil || siteID <= 0 || userID == "" {
		return ""
	}
	rows, err := tx.Query(`SELECT DISTINCT user_name FROM site_user_identities
		WHERE site_id=? AND user_id=? AND user_name<>'' LIMIT 2`, siteID, userID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	resolved := ""
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			return ""
		}
		candidate = sanitizeEmbyUserName(candidate)
		if candidate == "" {
			continue
		}
		if resolved != "" && resolved != candidate {
			return ""
		}
		resolved = candidate
	}
	return resolved
}

// resolveUniqueUserNameByIDForSite resolves a unique username for (siteID,
// userID) across all known sources of that site for request-log display when
// a path-target request targets an auxiliary image/CDN/stream host.
func (d *DB) resolveUniqueUserNameByIDForSite(siteID int64, userID string) string {
	userID = normalizeEmbyUserID(userID)
	if d == nil || siteID <= 0 || userID == "" {
		return ""
	}
	memResolved := ""
	if d.userIdentities != nil {
		d.userIdentities.mu.RLock()
		for key, entry := range d.userIdentities.byUserID {
			if key.siteID != siteID || key.id != userID || entry.userName == "" {
				continue
			}
			if memResolved != "" && memResolved != entry.userName {
				d.userIdentities.mu.RUnlock()
				return ""
			}
			memResolved = entry.userName
		}
		d.userIdentities.mu.RUnlock()
	}
	if d.edgeEphemeral || d.db == nil {
		return memResolved
	}
	rows, err := d.db.Query(`SELECT DISTINCT user_name FROM site_user_identities
		WHERE site_id=? AND user_id=? AND user_name<>'' LIMIT 2`, siteID, userID)
	if err != nil {
		return memResolved
	}
	defer rows.Close()
	dbResolved := ""
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			return memResolved
		}
		candidate = sanitizeEmbyUserName(candidate)
		if candidate == "" {
			continue
		}
		if dbResolved != "" && dbResolved != candidate {
			return ""
		}
		dbResolved = candidate
	}
	if dbResolved != "" {
		if memResolved != "" && memResolved != dbResolved {
			return ""
		}
		return dbResolved
	}
	return memResolved
}

func (d *DB) resolveUserNameByID(siteID int64, sourceKey, userID string) string {
	userID = normalizeEmbyUserID(userID)
	if d == nil || siteID <= 0 || userID == "" {
		return ""
	}
	if d.userIdentities != nil {
		d.userIdentities.mu.RLock()
		entry, ok := d.userIdentities.byUserID[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: userID}]
		d.userIdentities.mu.RUnlock()
		if ok && entry.userName != "" {
			return entry.userName
		}
	}
	if d.edgeEphemeral || d.db == nil {
		return ""
	}
	var userName string
	var updatedAtMS int64
	if err := d.db.QueryRow(`SELECT user_name, updated_at_ms FROM site_user_identities WHERE site_id=? AND source_key=? AND user_id=?`,
		siteID, sourceKey, userID).Scan(&userName, &updatedAtMS); err != nil {
		return ""
	}
	userName = sanitizeEmbyUserName(userName)
	if userName != "" {
		d.rememberUserIdentity(siteID, sourceKey, userID, userName, "", "", updatedAtMS, false)
	}
	return userName
}

// resolveUserIdentity resolves a login username and normalized user ID using
// strict priority: userID -> tokenHash -> deviceID -> explicit request userName.
func (d *DB) resolveUserIdentity(siteID int64, sourceKey, userID, token, deviceID, requestUserName string) (string, string) {
	userID = normalizeEmbyUserID(userID)
	deviceID = requestLogSafeText(deviceID, watchHistoryMaxIdentityBytes)
	requestUserName = sanitizeEmbyUserName(requestUserName)
	if d == nil || siteID <= 0 {
		return userID, requestUserName
	}
	now := time.Now()
	if userID != "" {
		if resolved := d.resolveUserNameByID(siteID, sourceKey, userID); resolved != "" {
			return userID, resolved
		}
	}
	if d.userIdentities != nil {
		tokenHash := d.userIdentityTokenHash(siteID, sourceKey, token)
		d.userIdentities.mu.RLock()
		if tokenHash != "" {
			if entry, ok := d.userIdentities.byToken[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: tokenHash}]; ok && now.Sub(entry.updatedAt) <= userIdentityTokenTTL && entry.userName != "" {
				resolvedID := entry.userID
				if resolvedID == "" {
					resolvedID = userID
				}
				d.userIdentities.mu.RUnlock()
				return resolvedID, entry.userName
			}
		}
		if deviceID != "" {
			if entry, ok := d.userIdentities.byDevice[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: deviceID}]; ok && now.Sub(entry.updatedAt) <= userIdentityDeviceTTL && entry.userName != "" {
				resolvedID := entry.userID
				if resolvedID == "" {
					resolvedID = userID
				}
				d.userIdentities.mu.RUnlock()
				return resolvedID, entry.userName
			}
		}
		d.userIdentities.mu.RUnlock()
	}
	return userID, requestUserName
}

// resolveTrustedTokenUserIdentity looks up ONLY a server-verified identity
// previously bound to the exact bearer token (never falling back to untrusted
// client-supplied UserId, DeviceId, or UserName headers).
func (d *DB) resolveTrustedTokenUserIdentity(siteID int64, sourceKey, token string) (string, string, bool) {
	if d == nil || d.userIdentities == nil || siteID <= 0 || strings.TrimSpace(token) == "" {
		return "", "", false
	}
	tokenHash := d.userIdentityTokenHash(siteID, sourceKey, token)
	if tokenHash == "" {
		return "", "", false
	}
	now := time.Now()
	d.userIdentities.mu.RLock()
	entry, ok := d.userIdentities.byToken[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: tokenHash}]
	d.userIdentities.mu.RUnlock()
	if !ok || !entry.verified || now.Sub(entry.updatedAt) > userIdentityTokenTTL || (entry.userName == "" && entry.userID == "") {
		return "", "", false
	}
	return normalizeEmbyUserID(entry.userID), sanitizeEmbyUserName(entry.userName), true
}

func (d *DB) resolveRequestUserIdentity(siteID int64, sourceKey string, request *http.Request) (string, string) {
	creds := extractEmbyRequestCredentials(request)
	resolvedID, resolvedName := d.resolveUserIdentity(siteID, sourceKey, creds.userID, creds.token, creds.deviceID, creds.userName)
	if resolvedName == "" {
		if altKey := userIdentityAlternateSourceKeyFromRequest(request); altKey != "" && altKey != sourceKey {
			altID, altName := d.resolveUserIdentity(siteID, altKey, resolvedID, creds.token, creds.deviceID, "")
			if altName != "" {
				resolvedName = altName
				if resolvedID == "" {
					resolvedID = altID
				}
			}
		}
	}
	if request != nil {
		if tracker := embyObservedUserTrackerFromContext(request.Context()); tracker != nil {
			obsID, obsName := tracker.Get()
			if obsName != "" {
				resolvedName = obsName
			}
			if obsID != "" {
				resolvedID = obsID
			}
		}
	}
	return resolvedID, resolvedName
}

// embyUserIdentityBodyObserver passively inspects small, successful Emby /
// Jellyfin auth and user profile JSON responses to learn UserId -> UserName
// mappings without modifying responses or adding upstream requests.
type embyUserIdentityBodyObserver struct {
	io.ReadCloser
	database           *DB
	siteID             int64
	sourceKey          string
	routeKind          string
	expectedPathUserID string
	reqHeaderUserID    string
	reqToken           string
	reqDeviceID        string
	contentEncoding    string
	contentLength      int64
	totalRead          int64
	payload            []byte
	overflow           bool
	tracker            *embyObservedUserTracker
	done               sync.Once
}

func (observer *embyUserIdentityBodyObserver) Read(buffer []byte) (int, error) {
	n, err := observer.ReadCloser.Read(buffer)
	if n > 0 {
		observer.totalRead += int64(n)
		if !observer.overflow {
			remaining := userIdentityResponseBodyLimit - len(observer.payload)
			if remaining > 0 {
				copyBytes := n
				if copyBytes > remaining {
					copyBytes = remaining
				}
				observer.payload = append(observer.payload, buffer[:copyBytes]...)
			}
			if n > remaining {
				observer.overflow = true
			}
		}
	}
	if err == io.EOF || (observer.contentLength >= 0 && observer.totalRead >= observer.contentLength) {
		observer.done.Do(observer.finish)
	}
	return n, err
}

func (observer *embyUserIdentityBodyObserver) Close() error {
	if observer.contentLength >= 0 && observer.totalRead == observer.contentLength {
		observer.done.Do(observer.finish)
	}
	return observer.ReadCloser.Close()
}

func decodeEmbyUserIdentityBody(payload []byte, contentEncoding string) ([]byte, bool) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return payload, true
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, false
		}
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, userIdentityResponseBodyLimit+1))
		if err != nil || len(decoded) > userIdentityResponseBodyLimit {
			return nil, false
		}
		return decoded, true
	case "deflate":
		reader := flate.NewReader(bytes.NewReader(payload))
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, userIdentityResponseBodyLimit+1))
		if err != nil || len(decoded) > userIdentityResponseBodyLimit {
			return nil, false
		}
		return decoded, true
	default:
		return nil, false
	}
}

func jsonMapStringField(root map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := root[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func isEmbyUserObjectMap(root map[string]any) bool {
	if root == nil {
		return false
	}
	// Media items carry Type (Movie/Episode/Series/Folder); user profiles do not.
	if itemType := jsonMapStringField(root, "Type"); itemType != "" {
		return false
	}
	if root["Policy"] != nil || root["HasPassword"] != nil || root["Configuration"] != nil || root["HasConfiguredPassword"] != nil || root["PrimaryImageTag"] != nil || root["ServerId"] != nil {
		return true
	}
	return false
}

func isEmbyUserProfileObjectForPath(root map[string]any, routeKind, expectedPathUserID string) bool {
	if isEmbyUserObjectMap(root) {
		return true
	}
	if root == nil || routeKind != "user_profile" || expectedPathUserID == "" {
		return false
	}
	if jsonMapStringField(root, "Type") != "" {
		return false
	}
	uid := normalizeEmbyUserID(jsonMapStringField(root, "Id", "ID"))
	uname := sanitizeEmbyUserName(jsonMapStringField(root, "Name"))
	return uid != "" && uid == expectedPathUserID && uname != ""
}

func (observer *embyUserIdentityBodyObserver) finish() {
	if observer == nil || observer.database == nil || observer.overflow || len(observer.payload) == 0 {
		return
	}
	payload, ok := decodeEmbyUserIdentityBody(observer.payload, observer.contentEncoding)
	if !ok || len(payload) == 0 {
		return
	}
	var value any
	if err := json.Unmarshal(payload, &value); err != nil || value == nil {
		return
	}
	nowMS := time.Now().UnixMilli()

	switch typed := value.(type) {
	case map[string]any:
		if userObj, hasUser := typed["User"].(map[string]any); hasUser {
			uid := normalizeEmbyUserID(jsonMapStringField(userObj, "Id", "ID"))
			uname := sanitizeEmbyUserName(jsonMapStringField(userObj, "Name"))
			accessToken := strings.TrimSpace(jsonMapStringField(typed, "AccessToken"))
			deviceID := observer.reqDeviceID
			if sessionObj, hasSession := typed["SessionInfo"].(map[string]any); hasSession {
				if uid == "" {
					uid = normalizeEmbyUserID(jsonMapStringField(sessionObj, "UserId", "UserID"))
				}
				if uname == "" {
					uname = sanitizeEmbyUserName(jsonMapStringField(sessionObj, "UserName"))
				}
				if sessionDevice := requestLogSafeText(jsonMapStringField(sessionObj, "DeviceId", "DeviceID"), watchHistoryMaxIdentityBytes); sessionDevice != "" {
					deviceID = sessionDevice
				}
			}
			if uname != "" {
				// Only the upstream-minted AccessToken returned by AuthenticateByName
				// is cryptographically proven to belong to this user; never bind the
				// client-supplied request token which Emby ignores during login.
				observer.database.rememberUserIdentityWithVerification(observer.siteID, observer.sourceKey, uid, uname, accessToken, deviceID, nowMS, true, accessToken != "")
				observer.tracker.Set(uid, uname)
			}
			return
		}
		if (observer.routeKind == "user_me" || observer.routeKind == "user_profile") && isEmbyUserProfileObjectForPath(typed, observer.routeKind, observer.expectedPathUserID) {
			uid := normalizeEmbyUserID(jsonMapStringField(typed, "Id", "ID"))
			uname := sanitizeEmbyUserName(jsonMapStringField(typed, "Name"))
			if uid != "" && uname != "" {
				verifiedToken := observer.routeKind == "user_me"
				bindCallerSession := verifiedToken
				if !bindCallerSession && (observer.reqHeaderUserID == "" || observer.reqHeaderUserID == uid) {
					// Only bind token/device on GET /Users/{id} if the token is not
					// already known to belong to a different caller (e.g., an admin
					// viewing another user's profile). Never mark GET /Users/{id} as
					// verifiedToken since an admin can fetch another user's profile.
					bindCallerSession = !observer.database.tokenBoundToOtherUser(observer.siteID, observer.sourceKey, observer.reqToken, uid)
				}
				if bindCallerSession {
					observer.database.rememberUserIdentityWithVerification(observer.siteID, observer.sourceKey, uid, uname, observer.reqToken, observer.reqDeviceID, nowMS, true, verifiedToken)
					observer.tracker.Set(uid, uname)
				} else {
					observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, "", "", nowMS, true)
				}
			}
		}
	case []any:
		switch observer.routeKind {
		case "user_list":
			limit := len(typed)
			if limit > 256 {
				limit = 256
			}
			for index := 0; index < limit; index++ {
				item, ok := typed[index].(map[string]any)
				if !ok || !isEmbyUserObjectMap(item) {
					continue
				}
				uid := normalizeEmbyUserID(jsonMapStringField(item, "Id", "ID"))
				uname := sanitizeEmbyUserName(jsonMapStringField(item, "Name"))
				if uid != "" && uname != "" {
					observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, "", "", nowMS, true)
				}
			}
		case "sessions":
			limit := len(typed)
			if limit > 128 {
				limit = 128
			}
			for index := 0; index < limit; index++ {
				item, ok := typed[index].(map[string]any)
				if !ok {
					continue
				}
				uid := normalizeEmbyUserID(jsonMapStringField(item, "UserId", "UserID"))
				uname := sanitizeEmbyUserName(jsonMapStringField(item, "UserName"))
				deviceID := requestLogSafeText(jsonMapStringField(item, "DeviceId", "DeviceID"), watchHistoryMaxIdentityBytes)
				if uid != "" && uname != "" {
					observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, "", deviceID, nowMS, true)
				}
			}
		}
	}
}

func (d *DB) tokenBoundToOtherUser(siteID int64, sourceKey, token, targetUserID string) bool {
	if d == nil || d.userIdentities == nil || siteID <= 0 || token == "" || targetUserID == "" {
		return false
	}
	tokenHash := d.userIdentityTokenHash(siteID, sourceKey, token)
	if tokenHash == "" {
		return false
	}
	now := time.Now()
	d.userIdentities.mu.RLock()
	entry, ok := d.userIdentities.byToken[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: tokenHash}]
	d.userIdentities.mu.RUnlock()
	return ok && now.Sub(entry.updatedAt) <= userIdentityTokenTTL && entry.userID != "" && entry.userID != targetUserID
}

func captureEmbyUserIdentity(response *http.Response, database *DB, siteID int64) error {
	if response == nil || database == nil || siteID <= 0 || response.Request == nil || response.Request.URL == nil ||
		response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices || response.Body == nil ||
		response.ContentLength > userIdentityResponseBodyLimit ||
		!strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "json") {
		return nil
	}
	routeKind := embyUserIdentityRouteKind(response.Request.Method, response.Request.URL.Path)
	if routeKind == "" {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" && encoding != "deflate" {
		return nil
	}
	creds := extractEmbyRequestCredentials(response.Request)
	capacity := 0
	if response.ContentLength > 0 {
		capacity = int(response.ContentLength)
	}
	expectedPathUserID := ""
	if routeKind == "user_profile" {
		expectedPathUserID = extractEmbyUserIDFromPath(response.Request.URL.Path)
	}
	response.Body = &embyUserIdentityBodyObserver{
		ReadCloser:         response.Body,
		database:           database,
		siteID:             siteID,
		sourceKey:          userIdentitySourceKeyFromRequest(response.Request),
		routeKind:          routeKind,
		expectedPathUserID: expectedPathUserID,
		reqHeaderUserID:    creds.headerUserID,
		reqToken:           creds.token,
		reqDeviceID:        creds.deviceID,
		contentEncoding:    encoding,
		contentLength:      response.ContentLength,
		payload:            make([]byte, 0, capacity),
		tracker:            embyObservedUserTrackerFromContext(response.Request.Context()),
	}
	return nil
}

func (d *DB) hasKnownUserIdentityForRequest(siteID int64, request *http.Request) bool {
	if d == nil || siteID <= 0 || request == nil {
		return false
	}
	sourceKey := userIdentitySourceKeyFromRequest(request)
	_, resolvedName := d.resolveRequestUserIdentity(siteID, sourceKey, request)
	return resolvedName != ""
}

func validEmbyUserIDForPathLookup(userID string) bool {
	if userID == "" || len(userID) > userIdentityMaxUserIDBytes {
		return false
	}
	if strings.ContainsAny(userID, "/\\?#%\r\n\t ") || strings.Contains(userID, "..") {
		return false
	}
	return !isReservedEmbyUsersSegment(strings.ToLower(userID))
}

func validEmbyMountForPathLookup(mount string) bool {
	if mount == "" {
		return true
	}
	if !strings.HasPrefix(mount, "/") || strings.HasPrefix(mount, "//") || strings.HasPrefix(mount, "/\\") || strings.ContainsAny(mount, "\\?#\r\n") || strings.Contains(mount, "..") {
		return false
	}
	return true
}

func (d *DB) claimUserIdentityLookupSlot(siteID int64, sourceKey, lookupID string, now time.Time) bool {
	if d == nil || d.userIdentities == nil || siteID <= 0 || lookupID == "" {
		return false
	}
	key := userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: lookupID}
	d.userIdentities.mu.Lock()
	defer d.userIdentities.mu.Unlock()
	if d.userIdentities.lookupCooldown == nil {
		d.userIdentities.lookupCooldown = make(map[userIdentityLookupKey]time.Time)
	}
	if last, ok := d.userIdentities.lookupCooldown[key]; ok && now.Sub(last) < userIdentityLookupCooldown {
		return false
	}
	if len(d.userIdentities.lookupCooldown) >= userIdentityMemoryLimit {
		for k, ts := range d.userIdentities.lookupCooldown {
			if now.Sub(ts) >= userIdentityLookupCooldown {
				delete(d.userIdentities.lookupCooldown, k)
			}
		}
		if len(d.userIdentities.lookupCooldown) >= userIdentityMemoryLimit {
			var oldestKey userIdentityLookupKey
			var oldest time.Time
			found := false
			for k, ts := range d.userIdentities.lookupCooldown {
				if !found || ts.Before(oldest) {
					oldestKey, oldest, found = k, ts, true
				}
			}
			if found {
				delete(d.userIdentities.lookupCooldown, oldestKey)
			}
		}
	}
	d.userIdentities.lookupCooldown[key] = now
	return true
}

func (d *DB) releaseUserIdentityLookupSlot(siteID int64, sourceKey, lookupID string) {
	if d == nil || d.userIdentities == nil || siteID <= 0 || lookupID == "" {
		return
	}
	key := userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: lookupID}
	d.userIdentities.mu.Lock()
	delete(d.userIdentities.lookupCooldown, key)
	d.userIdentities.mu.Unlock()
}

type embyUserIdentityLookupRequest struct {
	ctx            context.Context
	database       *DB
	transport      http.RoundTripper
	siteID         int64
	sourceKey      string
	upstream       *url.URL
	mount          string
	userID         string
	headerUserID   string
	token          string
	tokenFromQuery bool
	deviceID       string
	headers        http.Header
	observedAtMS   int64
}

// buildEmbyUserIdentityLookupHeaders mirrors the header preparation applied to
// the client's own proxied request (same credentials, UA policy, forwarding and
// configured upstream headers) so the lookup never sends anything to the
// upstream that the client request did not already send there.
func buildEmbyUserIdentityLookupHeaders(inbound *http.Request, upstream *url.URL, token string, policy UAHeaderPolicy, site Site, trustedProxies []*net.IPNet, configuredHeaders upstreamHeaderPolicy) http.Header {
	header := make(http.Header, 16)
	if inbound != nil {
		header = inbound.Header.Clone()
	}
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
		"Content-Length", "Content-Type", "Content-Encoding", "Expect",
		"Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since",
		"Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol",
	} {
		header.Del(name)
	}
	if inbound != nil {
		prepareUpstreamHeadersWithClientIPMode(header, inbound, policy, site.ClientIPMode, trustedProxies)
		applySiteForwardedHost(header, inbound, site)
	} else {
		applyUAHeaderPolicy(header, policy)
	}
	configuredHeaders.apply(header, upstream)
	header.Set("Accept", "application/json")
	header.Set("Accept-Encoding", "identity")
	if header.Get("X-Emby-Token") == "" && header.Get("X-MediaBrowser-Token") == "" && token != "" {
		header.Set("X-Emby-Token", token)
	}
	return header
}

func parseEmbyUserIdentityLookupBody(body []byte, contentEncoding, routeKind, expected string) (string, string) {
	decoded, ok := decodeEmbyUserIdentityBody(body, contentEncoding)
	if !ok || len(decoded) == 0 {
		return "", ""
	}
	if routeKind == "sessions" {
		expectedDevice := strings.TrimSpace(expected)
		if expectedDevice == "" {
			return "", ""
		}
		var sessions []map[string]any
		if err := json.Unmarshal(decoded, &sessions); err != nil || len(sessions) == 0 {
			return "", ""
		}
		if len(sessions) > 64 {
			// Refuse to infer caller identity from a truncated /Sessions list
			// where an uninspected entry might belong to a conflicting user.
			return "", ""
		}
		matchedUID, matchedName := "", ""
		for i := 0; i < len(sessions); i++ {
			item := sessions[i]
			if item == nil {
				continue
			}
			dev := requestLogSafeText(jsonMapStringField(item, "DeviceId", "DeviceID"), watchHistoryMaxIdentityBytes)
			if !strings.EqualFold(dev, expectedDevice) {
				continue
			}
			uid := normalizeEmbyUserID(jsonMapStringField(item, "UserId", "UserID"))
			uname := sanitizeEmbyUserName(jsonMapStringField(item, "UserName"))
			if uid == "" || uname == "" {
				continue
			}
			if matchedUID != "" && (matchedUID != uid || matchedName != uname) {
				return "", ""
			}
			matchedUID, matchedName = uid, uname
		}
		return matchedUID, matchedName
	}
	var root map[string]any
	if err := json.Unmarshal(decoded, &root); err != nil || root == nil {
		return "", ""
	}
	if !isEmbyUserProfileObjectForPath(root, routeKind, expected) {
		return "", ""
	}
	uid := normalizeEmbyUserID(jsonMapStringField(root, "Id", "ID"))
	uname := sanitizeEmbyUserName(jsonMapStringField(root, "Name"))
	if uid == "" || uname == "" {
		return "", ""
	}
	if expected != "" && uid != expected {
		return "", ""
	}
	return uid, uname
}

func executeEmbyUserIdentityLookup(req embyUserIdentityLookupRequest) {
	if req.database == nil || req.transport == nil || req.upstream == nil || req.siteID <= 0 || req.token == "" {
		return
	}
	type candidate struct {
		path      string
		routeKind string
		expected  string
		deviceQry string
	}
	candidates := make([]candidate, 0, 5)
	addCandidate := func(path, routeKind, expected, deviceQry string) {
		for _, existing := range candidates {
			if existing.path == path && existing.deviceQry == deviceQry {
				return
			}
		}
		candidates = append(candidates, candidate{
			path:      path,
			routeKind: routeKind,
			expected:  expected,
			deviceQry: deviceQry,
		})
	}
	upstreamHasEmbyPrefix := strings.HasSuffix(strings.TrimRight(strings.ToLower(req.upstream.Path), "/"), "/emby")
	if validEmbyUserIDForPathLookup(req.userID) {
		escapedID := url.PathEscape(req.userID)
		addCandidate(req.mount+"/Users/"+escapedID, "user_profile", req.userID, "")
		if req.mount == "" && !upstreamHasEmbyPrefix {
			addCandidate("/emby/Users/"+escapedID, "user_profile", req.userID, "")
		}
		addCandidate(req.mount+"/Users/Me", "user_me", "", "")
	} else {
		addCandidate(req.mount+"/Users/Me", "user_me", "", "")
		if req.mount == "" && !upstreamHasEmbyPrefix {
			addCandidate("/emby/Users/Me", "user_me", "", "")
		}
		// Native Emby servers do not expose /Users/Me; fall back to /Sessions
		// filtered by the caller's DeviceId when available.
		if req.deviceID != "" {
			addCandidate(req.mount+"/Sessions", "sessions", req.deviceID, req.deviceID)
			if req.mount == "" && !upstreamHasEmbyPrefix {
				addCandidate("/emby/Sessions", "sessions", req.deviceID, req.deviceID)
			}
		}
	}

	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, userIdentityLookupTimeout)
	defer cancel()

	for _, probe := range candidates {
		if ctx.Err() != nil {
			return
		}
		lookupURL := &url.URL{Path: probe.path}
		applyUpstreamURL(lookupURL, req.upstream)
		if probe.deviceQry != "" || (req.token != "" && req.tokenFromQuery) {
			query := lookupURL.Query()
			if probe.deviceQry != "" && query.Get("DeviceId") == "" {
				query.Set("DeviceId", probe.deviceQry)
			}
			if req.token != "" && req.tokenFromQuery {
				if query.Get("api_key") == "" && query.Get("X-Emby-Token") == "" && query.Get("X-MediaBrowser-Token") == "" {
					query.Set("api_key", req.token)
				}
			}
			lookupURL.RawQuery = query.Encode()
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, lookupURL.String(), nil)
		if err != nil {
			continue
		}
		httpReq.Host = req.upstream.Host
		httpReq.Header = req.headers.Clone()
		resp, err := req.transport.RoundTrip(httpReq)
		if err != nil || resp == nil {
			continue
		}
		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		contentEncoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		statusCode := resp.StatusCode
		var body []byte
		if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices &&
			strings.Contains(contentType, "json") &&
			(contentEncoding == "" || contentEncoding == "identity" || contentEncoding == "gzip" || contentEncoding == "deflate") &&
			resp.ContentLength <= userIdentityResponseBodyLimit {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, userIdentityResponseBodyLimit+1))
			if readErr == nil && len(raw) <= userIdentityResponseBodyLimit {
				body = raw
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		}
		_ = resp.Body.Close()

		if len(body) == 0 {
			continue
		}
		uid, uname := parseEmbyUserIdentityLookupBody(body, contentEncoding, probe.routeKind, probe.expected)
		if uid == "" || uname == "" {
			continue
		}
		verifiedToken := probe.routeKind == "user_me"
		observedAtMS := req.observedAtMS
		if observedAtMS <= 0 {
			observedAtMS = time.Now().UnixMilli()
		}
		if ctx.Err() != nil {
			return
		}
		if probe.routeKind == "sessions" {
			// /Sessions?DeviceId= does not prove token ownership of the returned
			// session; record userID->userName and deviceID->userName only, never
			// bind req.token into byToken.
			req.database.rememberUserIdentity(req.siteID, req.sourceKey, uid, uname, "", req.deviceID, observedAtMS, true)
			return
		}
		bindCallerSession := verifiedToken
		if !bindCallerSession && (req.headerUserID == "" || req.headerUserID == uid) {
			bindCallerSession = !req.database.tokenBoundToOtherUser(req.siteID, req.sourceKey, req.token, uid)
		}
		if bindCallerSession {
			req.database.rememberUserIdentityWithVerification(req.siteID, req.sourceKey, uid, uname, req.token, req.deviceID, observedAtMS, true, verifiedToken)
		} else {
			req.database.rememberUserIdentity(req.siteID, req.sourceKey, uid, uname, "", "", observedAtMS, true)
		}
		return
	}
}

// userIdentityLookupEligibleCategory limits background username lookups to
// lightweight Emby API traffic so media streams, segments and images never
// trigger extra upstream requests.
func userIdentityLookupEligibleCategory(category string) bool {
	switch category {
	case requestLogCategoryMetadata, requestLogCategoryPlayback, requestLogCategoryPlaybackSync, requestLogCategoryAPI, requestLogCategoryAuth:
		return true
	default:
		return false
	}
}

func maybeLookupEmbyUserIdentityAsync(
	ctx context.Context,
	database *DB,
	transport http.RoundTripper,
	site Site,
	upstream *url.URL,
	inbound *http.Request,
	sourceKey string,
	resolvedUserID string,
	policy UAHeaderPolicy,
	trustedProxies []*net.IPNet,
	configuredHeaders upstreamHeaderPolicy,
	backgroundWG *sync.WaitGroup,
) {
	if !embyUserIdentityLookupEnabled.Load() || database == nil || transport == nil || upstream == nil || inbound == nil || inbound.URL == nil || site.ID <= 0 {
		return
	}
	if pathTargetCredentiallessRequest(inbound) {
		return
	}
	creds := extractEmbyRequestCredentials(inbound)
	if creds.token == "" {
		return
	}
	userID := normalizeEmbyUserID(resolvedUserID)
	if userID == "" {
		userID = creds.userID
	}
	if userID != "" && !validEmbyUserIDForPathLookup(userID) {
		userID = ""
	}
	lookupKeyID := userID
	if lookupKeyID == "" {
		lookupKeyID = database.userIdentityTokenHash(site.ID, sourceKey, creds.token)
	}
	if lookupKeyID == "" {
		return
	}
	mount := userIdentitySourceMount(inbound.URL.Path)
	if !validEmbyMountForPathLookup(mount) {
		mount = ""
	}
	if !database.claimUserIdentityLookupSlot(site.ID, sourceKey, lookupKeyID, time.Now()) {
		return
	}
	upstreamCopy := *upstream
	req := embyUserIdentityLookupRequest{
		ctx:            ctx,
		database:       database,
		transport:      transport,
		siteID:         site.ID,
		sourceKey:      sourceKey,
		upstream:       &upstreamCopy,
		mount:          mount,
		userID:         userID,
		headerUserID:   creds.headerUserID,
		token:          creds.token,
		tokenFromQuery: creds.tokenFromQuery,
		deviceID:       creds.deviceID,
		headers:        buildEmbyUserIdentityLookupHeaders(inbound, &upstreamCopy, creds.token, policy, site, trustedProxies, configuredHeaders),
		observedAtMS:   time.Now().UnixMilli(),
	}
	select {
	case userIdentityLookupSem <- struct{}{}:
		if backgroundWG != nil {
			backgroundWG.Add(1)
		}
		go func() {
			if backgroundWG != nil {
				defer backgroundWG.Done()
			}
			defer func() { <-userIdentityLookupSem }()
			executeEmbyUserIdentityLookup(req)
		}()
	default:
		database.releaseUserIdentityLookupSlot(site.ID, sourceKey, lookupKeyID)
	}
}
