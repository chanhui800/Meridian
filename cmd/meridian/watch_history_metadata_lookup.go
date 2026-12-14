package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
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
	watchHistoryMetadataLookupCooldown    = 5 * time.Minute
	watchHistoryMetadataLookupTimeout     = 5 * time.Second
	watchHistoryMetadataLookupConcurrency = 4
)

var watchHistoryMetadataLookupSem = make(chan struct{}, watchHistoryMetadataLookupConcurrency)

// watchHistoryMetadataLookupEnabled gates bounded background Emby/Jellyfin
// item metadata lookups when playback starts or reports progress for an item
// missing from the passive metadata cache (for example, auto-next episodes or
// right after an Edge Agent restart). Production keeps it on; TestMain turns it
// off globally so unrelated proxy tests stay deterministic.
var watchHistoryMetadataLookupEnabled atomic.Bool

func init() { watchHistoryMetadataLookupEnabled.Store(true) }

func validWatchHistoryItemIDForLookup(itemID string) bool {
	if itemID == "" || len(itemID) > watchHistoryMaxIDBytes {
		return false
	}
	if strings.ContainsAny(itemID, "/\\?#%\r\n\t ") || strings.Contains(itemID, "..") {
		return false
	}
	return true
}

func (d *DB) claimWatchHistoryMetadataLookupSlot(siteID int64, sourceKey, itemID string, now time.Time) bool {
	if d == nil || siteID <= 0 || itemID == "" {
		return false
	}
	key := watchHistoryMetadataKey{siteID: siteID, itemID: itemID, sourceKey: sourceKey}
	d.watchHistoryMetadataMu.Lock()
	defer d.watchHistoryMetadataMu.Unlock()
	if d.watchHistoryMetadataCooldown == nil {
		d.watchHistoryMetadataCooldown = make(map[watchHistoryMetadataKey]time.Time)
	}
	if last, ok := d.watchHistoryMetadataCooldown[key]; ok && now.Sub(last) < watchHistoryMetadataLookupCooldown {
		return false
	}
	if len(d.watchHistoryMetadataCooldown) >= watchHistoryMetadataMax {
		for k, ts := range d.watchHistoryMetadataCooldown {
			if now.Sub(ts) >= watchHistoryMetadataLookupCooldown {
				delete(d.watchHistoryMetadataCooldown, k)
			}
		}
		if len(d.watchHistoryMetadataCooldown) >= watchHistoryMetadataMax {
			var oldestKey watchHistoryMetadataKey
			var oldest time.Time
			found := false
			for k, ts := range d.watchHistoryMetadataCooldown {
				if !found || ts.Before(oldest) {
					oldestKey, oldest, found = k, ts, true
				}
			}
			if found {
				delete(d.watchHistoryMetadataCooldown, oldestKey)
			}
		}
	}
	d.watchHistoryMetadataCooldown[key] = now
	return true
}

func (d *DB) releaseWatchHistoryMetadataLookupSlot(siteID int64, sourceKey, itemID string) {
	if d == nil || siteID <= 0 || itemID == "" {
		return
	}
	key := watchHistoryMetadataKey{siteID: siteID, itemID: itemID, sourceKey: sourceKey}
	d.watchHistoryMetadataMu.Lock()
	delete(d.watchHistoryMetadataCooldown, key)
	d.watchHistoryMetadataMu.Unlock()
}

type watchHistoryMetadataLookupRequest struct {
	ctx            context.Context
	database       *DB
	transport      http.RoundTripper
	siteID         int64
	sourceKey      string
	upstream       *url.URL
	mount          string
	userID         string
	token          string
	tokenFromQuery bool
	headers        http.Header
	event          watchHistoryEvent
}

func decodeWatchHistoryLookupBody(payload []byte, contentEncoding string) ([]byte, bool) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return payload, true
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, false
		}
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, watchHistoryMetadataLimit+1))
		if err != nil || len(decoded) > watchHistoryMetadataLimit {
			return nil, false
		}
		return decoded, true
	case "deflate":
		reader := flate.NewReader(bytes.NewReader(payload))
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, watchHistoryMetadataLimit+1))
		if err != nil || len(decoded) > watchHistoryMetadataLimit {
			return nil, false
		}
		return decoded, true
	default:
		return nil, false
	}
}

func parseWatchHistoryMetadataLookupBody(body []byte, contentEncoding, expectedItemID string) (watchHistoryPlaybackItem, bool) {
	decoded, ok := decodeWatchHistoryLookupBody(body, contentEncoding)
	if !ok || len(decoded) == 0 {
		return watchHistoryPlaybackItem{}, false
	}
	decoded = bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF})

	matches := func(candidate watchHistoryPlaybackItem) bool {
		id := requestLogSafeText(candidate.ID, watchHistoryMaxIDBytes)
		if id == "" || (expectedItemID != "" && id != expectedItemID) {
			return false
		}
		return strings.TrimSpace(candidate.Name) != "" || normalizeWatchHistoryMediaType(candidate.Type) != ""
	}

	var single watchHistoryPlaybackItem
	if err := json.Unmarshal(decoded, &single); err == nil && matches(single) {
		return single, true
	}
	var rawItems []watchHistoryPlaybackItem
	if err := json.Unmarshal(decoded, &rawItems); err == nil {
		for _, candidate := range rawItems {
			if matches(candidate) {
				return candidate, true
			}
		}
	}
	var envelope struct {
		Items []watchHistoryPlaybackItem `json:"Items"`
	}
	if err := json.Unmarshal(decoded, &envelope); err == nil {
		for _, candidate := range envelope.Items {
			if matches(candidate) {
				return candidate, true
			}
		}
	}
	return watchHistoryPlaybackItem{}, false
}

func fetchWatchHistoryMetadataItem(ctx context.Context, req watchHistoryMetadataLookupRequest, targetItemID string) (watchHistoryPlaybackItem, bool) {
	if !validWatchHistoryItemIDForLookup(targetItemID) {
		return watchHistoryPlaybackItem{}, false
	}
	type candidate struct {
		path  string
		query url.Values
	}
	candidates := make([]candidate, 0, 4)
	addCandidate := func(path string, query url.Values) {
		encodedQuery := ""
		if query != nil {
			encodedQuery = query.Encode()
		}
		for _, existing := range candidates {
			existingQuery := ""
			if existing.query != nil {
				existingQuery = existing.query.Encode()
			}
			if existing.path == path && existingQuery == encodedQuery {
				return
			}
		}
		candidates = append(candidates, candidate{path: path, query: query})
	}
	upstreamHasEmbyPrefix := strings.HasSuffix(strings.TrimRight(strings.ToLower(req.upstream.Path), "/"), "/emby")
	escapedItemID := url.PathEscape(targetItemID)
	if validEmbyUserIDForPathLookup(req.userID) {
		escapedUserID := url.PathEscape(req.userID)
		addCandidate(req.mount+"/Users/"+escapedUserID+"/Items/"+escapedItemID, nil)
		if req.mount == "" && !upstreamHasEmbyPrefix {
			addCandidate("/emby/Users/"+escapedUserID+"/Items/"+escapedItemID, nil)
		}
	}
	itemsQuery := url.Values{
		"Ids":    []string{targetItemID},
		"Fields": []string{"ProviderIds,OriginalTitle,ProductionYear"},
	}
	addCandidate(req.mount+"/Items", itemsQuery)
	if req.mount == "" && !upstreamHasEmbyPrefix {
		addCandidate("/emby/Items", itemsQuery)
	}

	for _, probe := range candidates {
		if ctx.Err() != nil {
			return watchHistoryPlaybackItem{}, false
		}
		lookupURL := &url.URL{Path: probe.path}
		applyUpstreamURL(lookupURL, req.upstream)
		query := lookupURL.Query()
		for key, values := range probe.query {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		if req.token != "" && req.tokenFromQuery {
			if query.Get("api_key") == "" && query.Get("X-Emby-Token") == "" && query.Get("X-MediaBrowser-Token") == "" {
				query.Set("api_key", req.token)
			}
		}
		lookupURL.RawQuery = query.Encode()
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
			(contentType == "" || strings.Contains(contentType, "json") || strings.HasPrefix(contentType, "text/plain")) &&
			(contentEncoding == "" || contentEncoding == "identity" || contentEncoding == "gzip" || contentEncoding == "deflate") &&
			resp.ContentLength <= watchHistoryMetadataLimit {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, watchHistoryMetadataLimit+1))
			if readErr == nil && len(raw) <= watchHistoryMetadataLimit {
				body = raw
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		}
		_ = resp.Body.Close()
		if len(body) == 0 {
			continue
		}
		if item, ok := parseWatchHistoryMetadataLookupBody(body, contentEncoding, targetItemID); ok {
			return item, true
		}
	}
	return watchHistoryPlaybackItem{}, false
}

func executeWatchHistoryItemMetadataLookup(req watchHistoryMetadataLookupRequest) {
	if req.database == nil || req.transport == nil || req.upstream == nil || req.siteID <= 0 || req.token == "" || !validWatchHistoryItemIDForLookup(req.event.UpstreamItemID) {
		return
	}
	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, watchHistoryMetadataLookupTimeout)
	defer cancel()

	item, ok := fetchWatchHistoryMetadataItem(ctx, req, req.event.UpstreamItemID)
	if !ok || ctx.Err() != nil {
		return
	}
	req.database.rememberWatchHistoryMetadata(req.siteID, item, req.sourceKey)

	// When an episode references a parent series not yet in the cache, fetch
	// the parent Series item once so TMDB receives the exact series-level IDs.
	if normalizeWatchHistoryMediaType(item.Type) == "episode" {
		seriesID := requestLogSafeText(item.SeriesID, watchHistoryMaxIDBytes)
		if validWatchHistoryItemIDForLookup(seriesID) {
			if _, cached := req.database.watchHistoryMetadataFor(req.siteID, seriesID, req.sourceKey); !cached && ctx.Err() == nil {
				if seriesItem, seriesOK := fetchWatchHistoryMetadataItem(ctx, req, seriesID); seriesOK {
					req.database.rememberWatchHistoryMetadata(req.siteID, seriesItem, req.sourceKey)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	enriched := enrichWatchHistoryEvent(req.database, req.event)
	// Preserve the original event timestamp and zero incremental duration so
	// re-enqueuing only fills missing media metadata and re-queues TMDB without
	// altering watched_ms, started_at_ms, last_seen_at_ms, or stopped_at_ms.
	enriched.IsPaused = true
	enriched.coalescedWatchedMS = 0
	enriched.MetadataOnly = true
	if enriched.Title == "" && enriched.MediaType == "" {
		return
	}
	req.database.EnqueueWatchHistory(enriched)
}

func maybeLookupWatchHistoryItemMetadataAsync(
	ctx context.Context,
	database *DB,
	transport http.RoundTripper,
	site Site,
	upstream *url.URL,
	inbound *http.Request,
	event watchHistoryEvent,
	policy UAHeaderPolicy,
	trustedProxies []*net.IPNet,
	configuredHeaders upstreamHeaderPolicy,
	backgroundWG *sync.WaitGroup,
) {
	if !watchHistoryMetadataLookupEnabled.Load() || database == nil || transport == nil || upstream == nil || inbound == nil || inbound.URL == nil || site.ID <= 0 {
		return
	}
	if event.Title != "" && event.MediaType != "" {
		return
	}
	if !validWatchHistoryItemIDForLookup(event.UpstreamItemID) || pathTargetCredentiallessRequest(inbound) {
		return
	}
	creds := extractEmbyRequestCredentials(inbound)
	if creds.token == "" {
		return
	}
	userID := normalizeEmbyUserID(event.UserID)
	if userID == "" {
		userID = creds.userID
	}
	if userID != "" && !validEmbyUserIDForPathLookup(userID) {
		userID = ""
	}
	mount := userIdentitySourceMount(inbound.URL.Path)
	if !validEmbyMountForPathLookup(mount) {
		mount = ""
	}
	if !database.claimWatchHistoryMetadataLookupSlot(site.ID, event.SourceKey, event.UpstreamItemID, time.Now()) {
		return
	}
	upstreamCopy := *upstream
	upstreamCopy.RawQuery = ""
	upstreamCopy.ForceQuery = false
	upstreamCopy.Fragment = ""
	upstreamCopy.RawFragment = ""
	req := watchHistoryMetadataLookupRequest{
		ctx:            ctx,
		database:       database,
		transport:      transport,
		siteID:         site.ID,
		sourceKey:      event.SourceKey,
		upstream:       &upstreamCopy,
		mount:          mount,
		userID:         userID,
		token:          creds.token,
		tokenFromQuery: creds.tokenFromQuery,
		headers:        buildEmbyUserIdentityLookupHeaders(inbound, &upstreamCopy, creds.token, policy, site, trustedProxies, configuredHeaders),
		event:          event,
	}
	select {
	case watchHistoryMetadataLookupSem <- struct{}{}:
		if backgroundWG != nil {
			backgroundWG.Add(1)
		}
		go func() {
			if backgroundWG != nil {
				defer backgroundWG.Done()
			}
			defer func() { <-watchHistoryMetadataLookupSem }()
			executeWatchHistoryItemMetadataLookup(req)
		}()
	default:
		database.releaseWatchHistoryMetadataLookupSlot(site.ID, event.SourceKey, event.UpstreamItemID)
	}
}
