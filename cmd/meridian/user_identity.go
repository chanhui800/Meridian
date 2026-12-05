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
	case "", "authenticatebyname", "authenticatewithquickconnect", "public", "me", "new", "forgotpassword", "configuration", "password", "images":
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

func embyUserIdentityRouteKind(method, path string) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	parts := splitNonEmptyPathSegments(strings.ToLower(path))
	n := len(parts)
	if n == 0 {
		return ""
	}
	switch method {
	case http.MethodPost:
		if n >= 2 && parts[n-2] == "users" && (parts[n-1] == "authenticatebyname" || parts[n-1] == "authenticatewithquickconnect") {
			return "auth"
		}
	case http.MethodGet:
		if n >= 2 && parts[n-2] == "quickconnect" && parts[n-1] == "connect" {
			return "auth"
		}
		if parts[n-1] == "sessions" {
			return "sessions"
		}
		if parts[n-1] == "users" {
			return "user_list"
		}
		if n >= 2 && parts[n-2] == "users" {
			last := parts[n-1]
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
	tokenHash := embyIdentityTokenHash(siteID, sourceKey, token)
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
			if !ok || observedAtMS >= existing.observedAtMS {
				if !ok {
					evictOldestUserIdentityLocked(d.userIdentities.byToken, now, userIdentityTokenTTL)
				}
				d.userIdentities.byToken[key] = userIdentityCacheEntry{
					userID:       userID,
					userName:     userName,
					observedAtMS: observedAtMS,
					updatedAt:    now,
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
	return err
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
		tokenHash := embyIdentityTokenHash(siteID, sourceKey, token)
		d.userIdentities.mu.RLock()
		if tokenHash != "" {
			if entry, ok := d.userIdentities.byToken[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: tokenHash}]; ok && now.Sub(entry.updatedAt) <= userIdentityTokenTTL && entry.userName != "" {
				resolvedID := userID
				if resolvedID == "" {
					resolvedID = entry.userID
				}
				d.userIdentities.mu.RUnlock()
				return resolvedID, entry.userName
			}
		}
		if deviceID != "" {
			if entry, ok := d.userIdentities.byDevice[userIdentityLookupKey{siteID: siteID, sourceKey: sourceKey, id: deviceID}]; ok && now.Sub(entry.updatedAt) <= userIdentityDeviceTTL && entry.userName != "" {
				resolvedID := userID
				if resolvedID == "" {
					resolvedID = entry.userID
				}
				d.userIdentities.mu.RUnlock()
				return resolvedID, entry.userName
			}
		}
		d.userIdentities.mu.RUnlock()
	}
	return userID, requestUserName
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
				token := accessToken
				if token == "" {
					token = observer.reqToken
				}
				observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, token, deviceID, nowMS, true)
				if observer.reqToken != "" && observer.reqToken != token {
					observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, observer.reqToken, deviceID, nowMS, false)
				}
				observer.tracker.Set(uid, uname)
			}
			return
		}
		if (observer.routeKind == "user_me" || observer.routeKind == "user_profile") && isEmbyUserProfileObjectForPath(typed, observer.routeKind, observer.expectedPathUserID) {
			uid := normalizeEmbyUserID(jsonMapStringField(typed, "Id", "ID"))
			uname := sanitizeEmbyUserName(jsonMapStringField(typed, "Name"))
			if uid != "" && uname != "" {
				bindCallerSession := observer.routeKind == "user_me"
				if !bindCallerSession && (observer.reqHeaderUserID == "" || observer.reqHeaderUserID == uid) {
					// Only bind token/device on GET /Users/{id} if the token is not
					// already known to belong to a different caller (e.g., an admin
					// viewing another user's profile).
					bindCallerSession = !observer.database.tokenBoundToOtherUser(observer.siteID, observer.sourceKey, observer.reqToken, uid)
				}
				if bindCallerSession {
					observer.database.rememberUserIdentity(observer.siteID, observer.sourceKey, uid, uname, observer.reqToken, observer.reqDeviceID, nowMS, true)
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
	tokenHash := embyIdentityTokenHash(siteID, sourceKey, token)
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

func parseEmbyUserIdentityLookupBody(body []byte, contentEncoding, routeKind, expectedUserID string) (string, string) {
	decoded, ok := decodeEmbyUserIdentityBody(body, contentEncoding)
	if !ok || len(decoded) == 0 {
		return "", ""
	}
	var root map[string]any
	if err := json.Unmarshal(decoded, &root); err != nil || root == nil {
		return "", ""
	}
	if !isEmbyUserProfileObjectForPath(root, routeKind, expectedUserID) {
		return "", ""
	}
	uid := normalizeEmbyUserID(jsonMapStringField(root, "Id", "ID"))
	uname := sanitizeEmbyUserName(jsonMapStringField(root, "Name"))
	if uid == "" || uname == "" {
		return "", ""
	}
	if expectedUserID != "" && uid != expectedUserID {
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
	}
	candidates := make([]candidate, 0, 3)
	addCandidate := func(path, routeKind, expected string) {
		for _, existing := range candidates {
			if existing.path == path {
				return
			}
		}
		candidates = append(candidates, candidate{
			path:      path,
			routeKind: routeKind,
			expected:  expected,
		})
	}
	upstreamHasEmbyPrefix := strings.HasSuffix(strings.TrimRight(strings.ToLower(req.upstream.Path), "/"), "/emby")
	if validEmbyUserIDForPathLookup(req.userID) {
		escapedID := url.PathEscape(req.userID)
		addCandidate(req.mount+"/Users/"+escapedID, "user_profile", req.userID)
		if req.mount == "" && !upstreamHasEmbyPrefix {
			addCandidate("/emby/Users/"+escapedID, "user_profile", req.userID)
		}
		addCandidate(req.mount+"/Users/Me", "user_me", "")
	} else {
		addCandidate(req.mount+"/Users/Me", "user_me", "")
		if req.mount == "" && !upstreamHasEmbyPrefix {
			addCandidate("/emby/Users/Me", "user_me", "")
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
		if req.token != "" && req.tokenFromQuery {
			query := lookupURL.Query()
			if query.Get("api_key") == "" && query.Get("X-Emby-Token") == "" && query.Get("X-MediaBrowser-Token") == "" {
				query.Set("api_key", req.token)
				lookupURL.RawQuery = query.Encode()
			}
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
		bindCallerSession := probe.routeKind == "user_me"
		if !bindCallerSession && (req.headerUserID == "" || req.headerUserID == uid) {
			bindCallerSession = !req.database.tokenBoundToOtherUser(req.siteID, req.sourceKey, req.token, uid)
		}
		observedAtMS := req.observedAtMS
		if observedAtMS <= 0 {
			observedAtMS = time.Now().UnixMilli()
		}
		if ctx.Err() != nil {
			return
		}
		if bindCallerSession {
			req.database.rememberUserIdentity(req.siteID, req.sourceKey, uid, uname, req.token, req.deviceID, observedAtMS, true)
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
		lookupKeyID = embyIdentityTokenHash(site.ID, sourceKey, creds.token)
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
