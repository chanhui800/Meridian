package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	pathTargetSourceNameResponseBodyLimit = 128 << 10
	pathTargetSourceNameCacheLimit        = 4096
	pathTargetSourceNameLookupCooldown    = 5 * time.Minute
	pathTargetSourceNameLookupTimeout     = 5 * time.Second
	pathTargetSourceNameLookupConcurrency = 4
)

var pathTargetSourceNameLookupSem = make(chan struct{}, pathTargetSourceNameLookupConcurrency)

// pathTargetSourceNameLookupEnabled gates bounded background /System/Info/Public
// lookups for path-target upstreams whose ServerName has not yet been observed.
// Production keeps it on; TestMain turns it off globally so unrelated proxy
// tests that assert on exact upstream request counts stay deterministic.
var pathTargetSourceNameLookupEnabled atomic.Bool

func init() { pathTargetSourceNameLookupEnabled.Store(true) }

type pathTargetSourceNameEvent struct {
	SiteID        int64
	SourceKey     string
	SourceAddress string
	SourceName    string
}

type pathTargetSourceNameKey struct {
	siteID int64
	key    string
}

type pathTargetSourceNameEntry struct {
	name      string
	updatedAt time.Time
}

type pathTargetSourceNameCache struct {
	mu             sync.RWMutex
	bySourceKey    map[pathTargetSourceNameKey]pathTargetSourceNameEntry
	byAuthority    map[pathTargetSourceNameKey]pathTargetSourceNameEntry
	lookupCooldown map[pathTargetSourceNameKey]time.Time
}

func newPathTargetSourceNameCache() *pathTargetSourceNameCache {
	return &pathTargetSourceNameCache{
		bySourceKey:    make(map[pathTargetSourceNameKey]pathTargetSourceNameEntry),
		byAuthority:    make(map[pathTargetSourceNameKey]pathTargetSourceNameEntry),
		lookupCooldown: make(map[pathTargetSourceNameKey]time.Time),
	}
}

func evictOldestPathTargetSourceNameLocked(entries map[pathTargetSourceNameKey]pathTargetSourceNameEntry) {
	if len(entries) < pathTargetSourceNameCacheLimit {
		return
	}
	var oldestKey pathTargetSourceNameKey
	var oldest time.Time
	found := false
	for k, entry := range entries {
		if !found || entry.updatedAt.Before(oldest) {
			oldestKey, oldest, found = k, entry.updatedAt, true
		}
	}
	if found {
		delete(entries, oldestKey)
	}
}

func (c *pathTargetSourceNameCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.bySourceKey)
	clear(c.byAuthority)
	clear(c.lookupCooldown)
}

func (c *pathTargetSourceNameCache) deleteSite(siteID int64) {
	if c == nil || siteID <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.bySourceKey {
		if k.siteID == siteID {
			delete(c.bySourceKey, k)
		}
	}
	for k := range c.byAuthority {
		if k.siteID == siteID {
			delete(c.byAuthority, k)
		}
	}
	for k := range c.lookupCooldown {
		if k.siteID == siteID {
			delete(c.lookupCooldown, k)
		}
	}
}

func (c *pathTargetSourceNameCache) copyEntriesForSite(fromSiteID, toSiteID int64, dst *pathTargetSourceNameCache) {
	if c == nil || dst == nil || fromSiteID <= 0 || toSiteID <= 0 {
		return
	}
	c.mu.RLock()
	sourceKeys := make(map[string]pathTargetSourceNameEntry)
	authorities := make(map[string]pathTargetSourceNameEntry)
	for k, entry := range c.bySourceKey {
		if k.siteID == fromSiteID && entry.name != "" {
			sourceKeys[k.key] = entry
		}
	}
	for k, entry := range c.byAuthority {
		if k.siteID == fromSiteID && entry.name != "" {
			authorities[k.key] = entry
		}
	}
	c.mu.RUnlock()
	if len(sourceKeys) == 0 && len(authorities) == 0 {
		return
	}
	dst.mu.Lock()
	defer dst.mu.Unlock()
	for key, entry := range sourceKeys {
		dstKey := pathTargetSourceNameKey{siteID: toSiteID, key: key}
		if _, exists := dst.bySourceKey[dstKey]; !exists {
			evictOldestPathTargetSourceNameLocked(dst.bySourceKey)
		}
		dst.bySourceKey[dstKey] = entry
	}
	for key, entry := range authorities {
		dstKey := pathTargetSourceNameKey{siteID: toSiteID, key: key}
		if _, exists := dst.byAuthority[dstKey]; !exists {
			evictOldestPathTargetSourceNameLocked(dst.byAuthority)
		}
		dst.byAuthority[dstKey] = entry
	}
}

func (c *pathTargetSourceNameCache) set(siteID int64, sourceKey, authority, name string) {
	if c == nil || siteID <= 0 {
		return
	}
	name = requestLogSafeText(name, requestLogMaxSiteNameBytes)
	if name == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if sourceKey != "" {
		key := pathTargetSourceNameKey{siteID: siteID, key: sourceKey}
		if _, exists := c.bySourceKey[key]; !exists {
			evictOldestPathTargetSourceNameLocked(c.bySourceKey)
		}
		c.bySourceKey[key] = pathTargetSourceNameEntry{name: name, updatedAt: now}
	}
	if authority != "" {
		key := pathTargetSourceNameKey{siteID: siteID, key: authority}
		if _, exists := c.byAuthority[key]; !exists {
			evictOldestPathTargetSourceNameLocked(c.byAuthority)
		}
		c.byAuthority[key] = pathTargetSourceNameEntry{name: name, updatedAt: now}
	}
}

func (c *pathTargetSourceNameCache) get(siteID int64, sourceKey, authority string) string {
	if c == nil || siteID <= 0 {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if sourceKey != "" {
		if entry := c.bySourceKey[pathTargetSourceNameKey{siteID: siteID, key: sourceKey}]; entry.name != "" {
			return entry.name
		}
	}
	if authority != "" {
		if entry := c.byAuthority[pathTargetSourceNameKey{siteID: siteID, key: authority}]; entry.name != "" {
			return entry.name
		}
	}
	return ""
}

type pathTargetObservedSourceNameContextKey struct{}

type pathTargetObservedSourceNameTracker struct {
	mu   sync.RWMutex
	name string
}

func (t *pathTargetObservedSourceNameTracker) Set(name string) {
	if t == nil {
		return
	}
	name = requestLogSafeText(name, requestLogMaxSiteNameBytes)
	if name == "" {
		return
	}
	t.mu.Lock()
	t.name = name
	t.mu.Unlock()
}

func (t *pathTargetObservedSourceNameTracker) Get() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.name
}

func pathTargetObservedSourceNameTrackerFromContext(ctx context.Context) *pathTargetObservedSourceNameTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(pathTargetObservedSourceNameContextKey{}).(*pathTargetObservedSourceNameTracker)
	return tracker
}

// isEmbySystemInfoPath matches GET /System/Info, GET /System/Info/Public, and
// GET /System/Endpoint (including /emby, /jellyfin, or custom mount prefixes in
// path-target mode).
func isEmbySystemInfoPath(method, requestPath string) bool {
	if !strings.EqualFold(strings.TrimSpace(method), http.MethodGet) {
		return false
	}
	parts := splitNonEmptyPathSegments(strings.ToLower(requestPath))
	n := len(parts)
	if n >= 2 && parts[n-2] == "system" && parts[n-1] == "info" {
		return true
	}
	if n >= 3 && parts[n-3] == "system" && parts[n-2] == "info" && parts[n-1] == "public" {
		return true
	}
	return false
}

// pathTargetAlternateSourceMount returns the sibling Emby/Jellyfin mount
// ("/emby" <-> "", "/tenant/emby" <-> "/tenant", "/jellyfin" <-> "", etc.)
// so a ServerName captured on /System/Info/Public also resolves for /emby/...
// requests and vice versa.
func pathTargetAlternateSourceMount(mount string) string {
	mount = strings.TrimSpace(mount)
	lower := strings.ToLower(mount)
	switch {
	case lower == "":
		return "/emby"
	case lower == "/emby" || lower == "/jellyfin":
		return ""
	case strings.HasSuffix(lower, "/emby"):
		return mount[:len(mount)-len("/emby")]
	case strings.HasSuffix(lower, "/jellyfin"):
		return mount[:len(mount)-len("/jellyfin")]
	default:
		return ""
	}
}

// pathTargetCanonicalSourceKeys returns the primary and optional alternate
// source key/address pairs for a path-target authority + mount so both /emby
// and root-mounted requests resolve to the same discovered ServerName.
func pathTargetCanonicalSourceKeys(target *url.URL, authority, mount string) []struct {
	sourceKey     string
	sourceAddress string
} {
	if authority == "" {
		return nil
	}
	primaryKey := watchHistorySourceDigest(authority, mount)
	primaryAddr := ""
	if target != nil {
		primaryAddr = watchHistorySourceAddress(target, mount)
	}
	pairs := make([]struct {
		sourceKey     string
		sourceAddress string
	}, 0, 2)
	pairs = append(pairs, struct {
		sourceKey     string
		sourceAddress string
	}{sourceKey: primaryKey, sourceAddress: primaryAddr})
	altMount := pathTargetAlternateSourceMount(mount)
	if altMount != mount {
		altKey := watchHistorySourceDigest(authority, altMount)
		if altKey != primaryKey {
			altAddr := ""
			if target != nil {
				altAddr = watchHistorySourceAddress(target, altMount)
			}
			pairs = append(pairs, struct {
				sourceKey     string
				sourceAddress string
			}{sourceKey: altKey, sourceAddress: altAddr})
		}
	}
	return pairs
}

func pathTargetCanonicalAuthorityString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return watchHistorySourceAuthority(parsed)
}

func decodePathTargetSourceNameBody(payload []byte, contentEncoding string) ([]byte, bool) {
	switch {
	case contentEncoding == "" || strings.EqualFold(contentEncoding, "identity"):
		return payload, true
	case strings.EqualFold(contentEncoding, "gzip"):
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, false
		}
		decoded, err := io.ReadAll(io.LimitReader(reader, pathTargetSourceNameResponseBodyLimit+1))
		_ = reader.Close()
		if err != nil || len(decoded) > pathTargetSourceNameResponseBodyLimit {
			return nil, false
		}
		return decoded, true
	case strings.EqualFold(contentEncoding, "deflate"):
		reader := flate.NewReader(bytes.NewReader(payload))
		decoded, err := io.ReadAll(io.LimitReader(reader, pathTargetSourceNameResponseBodyLimit+1))
		_ = reader.Close()
		if err != nil || len(decoded) > pathTargetSourceNameResponseBodyLimit {
			return nil, false
		}
		return decoded, true
	default:
		return nil, false
	}
}

func parsePathTargetServerNameJSON(payload []byte, contentEncoding string) string {
	decoded, ok := decodePathTargetSourceNameBody(payload, contentEncoding)
	if !ok || len(decoded) == 0 {
		return ""
	}
	decoded = bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF})
	var info struct {
		ServerName string `json:"ServerName"`
	}
	if err := json.Unmarshal(decoded, &info); err != nil {
		return ""
	}
	return requestLogSafeText(info.ServerName, requestLogMaxSiteNameBytes)
}

type pathTargetSourceNameObserver struct {
	io.ReadCloser
	database        *DB
	siteID          int64
	sourceKey       string
	sourceAddress   string
	altSourceKey    string
	altSourceAddr   string
	authority       string
	tracker         *pathTargetObservedSourceNameTracker
	contentEncoding string
	contentLength   int64
	totalRead       int64
	payload         []byte
	overflow        bool
	done            sync.Once
}

func (o *pathTargetSourceNameObserver) Read(buf []byte) (int, error) {
	n, err := o.ReadCloser.Read(buf)
	if n > 0 {
		o.totalRead += int64(n)
		if !o.overflow {
			remaining := pathTargetSourceNameResponseBodyLimit - len(o.payload)
			if remaining > 0 {
				copyBytes := n
				if copyBytes > remaining {
					copyBytes = remaining
				}
				o.payload = append(o.payload, buf[:copyBytes]...)
			}
			if n > remaining {
				o.overflow = true
			}
		}
	}
	if err == io.EOF || (o.contentLength >= 0 && o.totalRead >= o.contentLength) {
		o.done.Do(o.finish)
	}
	return n, err
}

func (o *pathTargetSourceNameObserver) Close() error {
	if o.contentLength >= 0 && o.totalRead == o.contentLength {
		o.done.Do(o.finish)
	}
	return o.ReadCloser.Close()
}

func (o *pathTargetSourceNameObserver) finish() {
	if o == nil || o.database == nil || o.overflow || len(o.payload) == 0 {
		return
	}
	name := parsePathTargetServerNameJSON(o.payload, o.contentEncoding)
	if name == "" {
		return
	}
	if o.tracker != nil {
		o.tracker.Set(name)
	}
	o.database.recordPathTargetSourceName(o.siteID, o.sourceKey, o.sourceAddress, o.authority, name)
	if o.altSourceKey != "" && o.altSourceKey != o.sourceKey {
		o.database.recordPathTargetSourceName(o.siteID, o.altSourceKey, o.altSourceAddr, o.authority, name)
	}
}

func capturePathTargetSourceName(resp *http.Response, database *DB, siteID int64) error {
	if resp == nil || database == nil || siteID <= 0 || resp.Request == nil || resp.Request.URL == nil ||
		resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices ||
		resp.Body == nil || resp.Body == http.NoBody ||
		resp.ContentLength > pathTargetSourceNameResponseBodyLimit ||
		!isEmbySystemInfoPath(resp.Request.Method, resp.Request.URL.Path) {
		return nil
	}
	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	// Some Emby/reverse-proxy upstreams omit Content-Type or send text/plain
	// for JSON payloads; reject clearly non-JSON media types (html/image/video)
	// while still inspecting json, text/plain, or empty Content-Type responses.
	if contentType != "" && !strings.Contains(contentType, "json") && !strings.HasPrefix(contentType, "text/plain") {
		return nil
	}
	target, _ := resp.Request.Context().Value(pathTargetContextKey{}).(*url.URL)
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" && encoding != "deflate" {
		return nil
	}
	mount := userIdentitySourceMount(resp.Request.URL.Path)
	pairs := pathTargetCanonicalSourceKeys(target, authority, mount)
	if len(pairs) == 0 {
		return nil
	}
	sourceKey, sourceAddress := pairs[0].sourceKey, pairs[0].sourceAddress
	altSourceKey, altSourceAddr := "", ""
	if len(pairs) > 1 {
		altSourceKey, altSourceAddr = pairs[1].sourceKey, pairs[1].sourceAddress
	}
	capacity := 0
	if resp.ContentLength > 0 {
		capacity = int(min(resp.ContentLength, int64(pathTargetSourceNameResponseBodyLimit)))
	}
	resp.Body = &pathTargetSourceNameObserver{
		ReadCloser:      resp.Body,
		database:        database,
		siteID:          siteID,
		sourceKey:       sourceKey,
		sourceAddress:   sourceAddress,
		altSourceKey:    altSourceKey,
		altSourceAddr:   altSourceAddr,
		authority:       authority,
		tracker:         pathTargetObservedSourceNameTrackerFromContext(resp.Request.Context()),
		contentEncoding: encoding,
		contentLength:   resp.ContentLength,
		payload:         make([]byte, 0, capacity),
	}
	return nil
}

func (d *DB) hasKnownPathTargetSourceName(siteID int64, request *http.Request) bool {
	if d == nil || siteID <= 0 || request == nil || request.URL == nil {
		return false
	}
	target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL)
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return false
	}
	mount := userIdentitySourceMount(request.URL.Path)
	sourceKey := watchHistorySourceDigest(authority, mount)
	return d.resolvePathTargetSourceName(siteID, sourceKey, authority) != ""
}

func (d *DB) claimPathTargetSourceNameLookupSlot(siteID int64, lookupKey string, now time.Time) bool {
	if d == nil || siteID <= 0 || lookupKey == "" {
		return false
	}
	if d.sourceNames == nil {
		return false
	}
	key := pathTargetSourceNameKey{siteID: siteID, key: lookupKey}
	d.sourceNames.mu.Lock()
	defer d.sourceNames.mu.Unlock()
	if d.sourceNames.lookupCooldown == nil {
		d.sourceNames.lookupCooldown = make(map[pathTargetSourceNameKey]time.Time)
	}
	if last, ok := d.sourceNames.lookupCooldown[key]; ok && now.Sub(last) < pathTargetSourceNameLookupCooldown {
		return false
	}
	if len(d.sourceNames.lookupCooldown) >= pathTargetSourceNameCacheLimit {
		for k, ts := range d.sourceNames.lookupCooldown {
			if now.Sub(ts) >= pathTargetSourceNameLookupCooldown {
				delete(d.sourceNames.lookupCooldown, k)
			}
		}
		if len(d.sourceNames.lookupCooldown) >= pathTargetSourceNameCacheLimit {
			var oldestKey pathTargetSourceNameKey
			var oldest time.Time
			found := false
			for k, ts := range d.sourceNames.lookupCooldown {
				if !found || ts.Before(oldest) {
					oldestKey, oldest, found = k, ts, true
				}
			}
			if found {
				delete(d.sourceNames.lookupCooldown, oldestKey)
			}
		}
	}
	d.sourceNames.lookupCooldown[key] = now
	return true
}

func (d *DB) releasePathTargetSourceNameLookupSlot(siteID int64, lookupKey string) {
	if d == nil || d.sourceNames == nil || siteID <= 0 || lookupKey == "" {
		return
	}
	key := pathTargetSourceNameKey{siteID: siteID, key: lookupKey}
	d.sourceNames.mu.Lock()
	delete(d.sourceNames.lookupCooldown, key)
	d.sourceNames.mu.Unlock()
}

type pathTargetSourceNameLookupRequest struct {
	ctx       context.Context
	database  *DB
	transport http.RoundTripper
	siteID    int64
	upstream  *url.URL
	authority string
	mount     string
	headers   http.Header
}

// buildPathTargetSourceNameLookupHeaders prepares safe public probe headers
// for /System/Info/Public without forwarding cookies, tokens, or auth headers.
// Preserve the inbound User-Agent before applying UA policy so passthrough sites
// do not fall back to Go's default User-Agent and get blocked by upstream WAFs.
func buildPathTargetSourceNameLookupHeaders(inbound *http.Request, upstream *url.URL, policy UAHeaderPolicy, site Site, trustedProxies []*net.IPNet, configuredHeaders upstreamHeaderPolicy) http.Header {
	header := make(http.Header, 8)
	if inbound != nil {
		if ua := strings.TrimSpace(inbound.Header.Get("User-Agent")); ua != "" {
			header.Set("User-Agent", ua)
		}
		prepareUpstreamHeadersWithClientIPMode(header, inbound, policy, site.ClientIPMode, trustedProxies)
		applySiteForwardedHost(header, inbound, site)
	} else {
		applyUAHeaderPolicy(header, policy)
	}
	configuredHeaders.apply(header, upstream)
	header.Set("Accept", "application/json")
	header.Set("Accept-Encoding", "identity")
	return header
}

func executePathTargetSourceNameLookup(req pathTargetSourceNameLookupRequest) {
	if req.database == nil || req.transport == nil || req.upstream == nil || req.siteID <= 0 || req.authority == "" {
		return
	}
	candidates := make([]string, 0, 3)
	addCandidate := func(path string) {
		for _, existing := range candidates {
			if existing == path {
				return
			}
		}
		candidates = append(candidates, path)
	}
	mount := strings.TrimRight(req.mount, "/")
	if mount != "" {
		addCandidate(mount + "/System/Info/Public")
		if alt := pathTargetAlternateSourceMount(mount); alt != "" && alt != mount {
			addCandidate(alt + "/System/Info/Public")
		}
	}
	addCandidate("/emby/System/Info/Public")
	addCandidate("/System/Info/Public")

	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, pathTargetSourceNameLookupTimeout)
	defer cancel()

	for _, probePath := range candidates {
		if ctx.Err() != nil {
			return
		}
		lookupURL := &url.URL{Path: probePath}
		applyUpstreamURL(lookupURL, req.upstream)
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
		statusCode := resp.StatusCode
		contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		contentEncoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		var body []byte
		if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices &&
			(contentType == "" || strings.Contains(contentType, "json") || strings.HasPrefix(contentType, "text/plain")) &&
			(contentEncoding == "" || contentEncoding == "identity" || contentEncoding == "gzip" || contentEncoding == "deflate") &&
			resp.ContentLength <= pathTargetSourceNameResponseBodyLimit {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, pathTargetSourceNameResponseBodyLimit+1))
			if readErr == nil && len(raw) <= pathTargetSourceNameResponseBodyLimit {
				body = raw
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		}
		_ = resp.Body.Close()
		if len(body) == 0 {
			continue
		}
		name := parsePathTargetServerNameJSON(body, contentEncoding)
		if name == "" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		pairs := pathTargetCanonicalSourceKeys(req.upstream, req.authority, req.mount)
		for _, pair := range pairs {
			req.database.recordPathTargetSourceName(req.siteID, pair.sourceKey, pair.sourceAddress, req.authority, name)
		}
		return
	}
}

// maybeLookupPathTargetSourceNameAsync performs a bounded, credentialless
// background GET /System/Info/Public probe when a path-target upstream has
// served successful Emby API traffic without passing through /System/Info
// (for example, clients with cached server metadata or returning 304).
func maybeLookupPathTargetSourceNameAsync(
	ctx context.Context,
	database *DB,
	transport http.RoundTripper,
	site Site,
	upstream *url.URL,
	inbound *http.Request,
	policy UAHeaderPolicy,
	trustedProxies []*net.IPNet,
	configuredHeaders upstreamHeaderPolicy,
	backgroundWG *sync.WaitGroup,
) {
	if !pathTargetSourceNameLookupEnabled.Load() || database == nil || transport == nil || upstream == nil || inbound == nil || inbound.URL == nil || site.ID <= 0 {
		return
	}
	if pathTargetCredentiallessRequest(inbound) {
		return
	}
	authority := watchHistorySourceAuthority(upstream)
	if authority == "" {
		return
	}
	mount := userIdentitySourceMount(inbound.URL.Path)
	if !validEmbyMountForPathLookup(mount) {
		mount = ""
	}
	sourceKey := watchHistorySourceDigest(authority, mount)
	if database.resolvePathTargetSourceName(site.ID, sourceKey, authority) != "" {
		return
	}
	if !database.claimPathTargetSourceNameLookupSlot(site.ID, sourceKey, time.Now()) {
		return
	}
	upstreamCopy := *upstream
	upstreamCopy.Path = ""
	upstreamCopy.RawPath = ""
	upstreamCopy.RawQuery = ""
	upstreamCopy.ForceQuery = false
	upstreamCopy.Fragment = ""
	upstreamCopy.RawFragment = ""
	req := pathTargetSourceNameLookupRequest{
		ctx:       ctx,
		database:  database,
		transport: transport,
		siteID:    site.ID,
		upstream:  &upstreamCopy,
		authority: authority,
		mount:     mount,
		headers:   buildPathTargetSourceNameLookupHeaders(inbound, &upstreamCopy, policy, site, trustedProxies, configuredHeaders),
	}
	select {
	case pathTargetSourceNameLookupSem <- struct{}{}:
		if backgroundWG != nil {
			backgroundWG.Add(1)
		}
		go func() {
			if backgroundWG != nil {
				defer backgroundWG.Done()
			}
			defer func() { <-pathTargetSourceNameLookupSem }()
			executePathTargetSourceNameLookup(req)
		}()
	default:
		database.releasePathTargetSourceNameLookupSlot(site.ID, sourceKey)
	}
}

func (d *DB) loadPathTargetSourceNameCache() {
	if d == nil || d.db == nil || d.sourceNames == nil {
		return
	}
	rows, err := d.db.Query(`SELECT site_id, source_key, source_address, source_name FROM watch_history_sources WHERE source_name<>'' LIMIT ?`, pathTargetSourceNameCacheLimit)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var siteID int64
		var sourceKey, sourceAddress, sourceName string
		if err := rows.Scan(&siteID, &sourceKey, &sourceAddress, &sourceName); err != nil {
			continue
		}
		d.sourceNames.set(siteID, sourceKey, pathTargetCanonicalAuthorityString(sourceAddress), sourceName)
	}
}

func (d *DB) reloadPathTargetSourceNameCache(siteID int64) {
	if d == nil || d.sourceNames == nil {
		return
	}
	if siteID > 0 {
		d.sourceNames.deleteSite(siteID)
		if d.db == nil {
			return
		}
		rows, err := d.db.Query(`SELECT source_key, source_address, source_name FROM watch_history_sources WHERE site_id=? AND source_name<>'' LIMIT ?`, siteID, pathTargetSourceNameCacheLimit)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var sourceKey, sourceAddress, sourceName string
			if err := rows.Scan(&sourceKey, &sourceAddress, &sourceName); err != nil {
				continue
			}
			d.sourceNames.set(siteID, sourceKey, pathTargetCanonicalAuthorityString(sourceAddress), sourceName)
		}
		return
	}
	d.sourceNames.clear()
	d.loadPathTargetSourceNameCache()
}

func (d *DB) recordPathTargetSourceName(siteID int64, sourceKey, sourceAddress, authority, sourceName string) {
	if d == nil || siteID <= 0 {
		return
	}
	sourceName = requestLogSafeText(sourceName, requestLogMaxSiteNameBytes)
	if sourceName == "" {
		return
	}
	if sourceKey != "" && (len(sourceKey) != 64 || !isHexString(sourceKey)) {
		sourceKey = ""
	}
	if !validWatchHistorySourceAddress(sourceKey, sourceAddress) {
		sourceAddress = ""
	}
	if authority == "" && sourceAddress != "" {
		authority = pathTargetCanonicalAuthorityString(sourceAddress)
	}
	if d.sourceNames != nil {
		d.sourceNames.set(siteID, sourceKey, authority, sourceName)
	}
	if d.edgeEphemeral || sourceKey == "" {
		return
	}
	command := dynamicObservationCommand{
		kind: dynamicObservationCommandSourceNameUpsert,
		sourceName: pathTargetSourceNameEvent{
			SiteID:        siteID,
			SourceKey:     sourceKey,
			SourceAddress: sourceAddress,
			SourceName:    sourceName,
		},
	}
	if !d.dynamicObservationGate.TryRLock() {
		return
	}
	defer d.dynamicObservationGate.RUnlock()
	if d.dynamicObservationClosed.Load() || d.dynamicObservationQueue == nil {
		return
	}
	select {
	case d.dynamicObservationQueue <- command:
	default:
	}
}

func (d *DB) resolvePathTargetSourceName(siteID int64, sourceKey, backendAddress string) string {
	if d == nil || siteID <= 0 || d.sourceNames == nil {
		return ""
	}
	return d.sourceNames.get(siteID, sourceKey, pathTargetCanonicalAuthorityString(backendAddress))
}

const recentRequestLogBackfillWindow = 10 * time.Minute

func backfillRecentRequestLogSourceNameTx(tx *sql.Tx, siteID int64, sourceKey, sourceName string, nowMS int64) error {
	if tx == nil || siteID <= 0 || len(sourceKey) != 64 || !isHexString(sourceKey) || sourceName == "" {
		return nil
	}
	cutoffMS := nowMS - int64(recentRequestLogBackfillWindow/time.Millisecond)
	if cutoffMS < 0 {
		cutoffMS = 0
	}
	_, err := tx.Exec(`UPDATE request_logs SET source_name=?
		WHERE site_id=? AND recorded_at_ms>=? AND source_key=? AND COALESCE(source_name,'')=''`,
		sourceName, siteID, cutoffMS, sourceKey)
	return err
}

func (d *DB) upsertPathTargetSourceName(event pathTargetSourceNameEvent) error {
	if d == nil || d.db == nil || event.SiteID <= 0 || len(event.SourceKey) != 64 || !isHexString(event.SourceKey) {
		return nil
	}
	name := requestLogSafeText(event.SourceName, requestLogMaxSiteNameBytes)
	if name == "" {
		return nil
	}
	addr := event.SourceAddress
	if !validWatchHistorySourceAddress(event.SourceKey, addr) {
		addr = ""
	}
	_, err := d.db.Exec(`INSERT INTO watch_history_sources (site_id, source_key, source_address, source_name)
		SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM sites WHERE id=?)
		ON CONFLICT(site_id, source_key) DO UPDATE SET
			source_name=excluded.source_name,
			source_address=CASE WHEN excluded.source_address<>'' THEN excluded.source_address ELSE watch_history_sources.source_address END`,
		event.SiteID, event.SourceKey, addr, name, event.SiteID)
	if err != nil {
		return err
	}
	if d.currentSystemSettings().LogWriteNode {
		cutoffMS := time.Now().UnixMilli() - int64(recentRequestLogBackfillWindow/time.Millisecond)
		if cutoffMS < 0 {
			cutoffMS = 0
		}
		_, _ = d.db.Exec(`UPDATE request_logs SET source_name=?
			WHERE site_id=? AND recorded_at_ms>=? AND source_key=? AND COALESCE(source_name,'')=''`,
			name, event.SiteID, cutoffMS, event.SourceKey)
	}
	return nil
}
