package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mediaCountsFallbackSuccessCooldown = 6 * time.Hour
	mediaCountsFallbackFailureCooldown = 10 * time.Minute
	mediaCountsFallbackTimeout         = 15 * time.Second
	mediaCountsFallbackBodyLimit       = 256 << 10
	mediaCountsFallbackMaxViews        = 20
	mediaCountsFallbackConcurrency     = 2
)

var mediaCountsFallbackSem = make(chan struct{}, mediaCountsFallbackConcurrency)

// mediaCountsFallbackLookupEnabled gates bounded background /Users/{uid}/Items
// fallback probes for fixed sites whose /Items/Counts endpoint returns
// placeholder/fake totals (such as 0/0/0 or 7/7/7). Production keeps it on;
// TestMain disables it globally so unrelated proxy tests remain deterministic.
var mediaCountsFallbackLookupEnabled atomic.Bool

func init() { mediaCountsFallbackLookupEnabled.Store(true) }

// isSuspiciousMediaLibraryCounts detects placeholder or anti-scrape dummy
// counts returned by custom Emby gateways or proxy overrides (e.g. 0/0/0,
// 7/7/7, or episode counts <= series counts). Negative sentinel values (-1)
// mean unsynced and are not treated as fake responses.
func isSuspiciousMediaLibraryCounts(movies, series, episodes int64) bool {
	if movies < 0 || series < 0 || episodes < 0 {
		return false
	}
	if movies == 0 && series == 0 && episodes == 0 {
		return true
	}
	if movies == series && series == episodes && movies <= 100 {
		return true
	}
	if series > 0 && episodes > 0 && episodes <= series {
		return true
	}
	return false
}

type mediaCountsFallbackState struct {
	mu          sync.Mutex
	needed      map[int64]bool
	nextAllowed map[int64]time.Time
	inFlight    map[int64]bool
	resolved    map[int64]mediaLibraryCountEvent
}

func newMediaCountsFallbackState() *mediaCountsFallbackState {
	return &mediaCountsFallbackState{
		needed:      make(map[int64]bool),
		nextAllowed: make(map[int64]time.Time),
		inFlight:    make(map[int64]bool),
		resolved:    make(map[int64]mediaLibraryCountEvent),
	}
}

func (s *mediaCountsFallbackState) copySiteState(fromSiteID, toSiteID int64, dst *mediaCountsFallbackState) {
	if s == nil || dst == nil || fromSiteID <= 0 || toSiteID <= 0 {
		return
	}
	s.mu.Lock()
	needed := s.needed[fromSiteID]
	next := s.nextAllowed[fromSiteID]
	res, hasRes := s.resolved[fromSiteID]
	s.mu.Unlock()
	if !needed && next.IsZero() && !hasRes {
		return
	}
	dst.mu.Lock()
	if needed {
		dst.needed[toSiteID] = true
	}
	if !next.IsZero() {
		dst.nextAllowed[toSiteID] = next
	}
	if hasRes {
		res.SiteID = toSiteID
		dst.resolved[toSiteID] = res
	}
	dst.mu.Unlock()
}

func (d *DB) setMediaCountsFallbackResolved(siteID int64, event mediaLibraryCountEvent) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return
	}
	if (event.MovieCount <= 0 && event.SeriesCount <= 0 && event.EpisodeCount <= 0) ||
		isSuspiciousMediaLibraryCounts(event.MovieCount, event.SeriesCount, event.EpisodeCount) {
		return
	}
	event.SiteID = siteID
	s := d.mediaCountsFallback
	s.mu.Lock()
	s.resolved[siteID] = event
	s.mu.Unlock()
}

func (d *DB) resolvedMediaCountsFallback(siteID int64) (mediaLibraryCountEvent, bool) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return mediaLibraryCountEvent{}, false
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	ev, ok := s.resolved[siteID]
	s.mu.Unlock()
	return ev, ok
}

// isPatchableMediaLibraryCountsQuery returns true for global or user-scoped
// /Items/Counts queries that do not request a filtered subset such as favorites
// (IsFavorite). Used strictly when patching upstream dummy responses (e.g.
// 0/0/0) back to Emby clients.
func isPatchableMediaLibraryCountsQuery(rawQuery string) bool {
	rawQuery = strings.TrimSpace(rawQuery)
	if rawQuery == "" {
		return true
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	for key, vals := range values {
		hasValue := false
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				hasValue = true
				break
			}
		}
		if !hasValue {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "userid",
			"api_key",
			"x-emby-token",
			"x-mediabrowser-token",
			"x-emby-client",
			"x-emby-device-name",
			"x-emby-device-id",
			"x-emby-client-version",
			"x-emby-language",
			"x-emby-authorization",
			"_", "t", "ts", "timestamp", "nocache":
			continue
		case "format", "reqformat":
			for _, v := range vals {
				trimmed := strings.TrimSpace(v)
				if trimmed != "" && !strings.EqualFold(trimmed, "json") {
					return false
				}
			}
			continue
		default:
			return false
		}
	}
	return true
}

func patchMediaLibraryCountsJSON(raw []byte, resolved mediaLibraryCountEvent) ([]byte, bool, bool) {
	var counts struct {
		MovieCount   *int64 `json:"MovieCount"`
		SeriesCount  *int64 `json:"SeriesCount"`
		EpisodeCount *int64 `json:"EpisodeCount"`
	}
	if json.Unmarshal(raw, &counts) != nil || counts.MovieCount == nil || counts.SeriesCount == nil || counts.EpisodeCount == nil {
		return nil, false, false
	}
	if !isSuspiciousMediaLibraryCounts(*counts.MovieCount, *counts.SeriesCount, *counts.EpisodeCount) {
		return nil, false, true
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return nil, true, false
	}
	payload["MovieCount"] = resolved.MovieCount
	payload["SeriesCount"] = resolved.SeriesCount
	if resolved.EpisodeCount > 0 {
		payload["EpisodeCount"] = resolved.EpisodeCount
	}
	patched, err := json.Marshal(payload)
	if err != nil {
		return nil, true, false
	}
	return patched, true, false
}

func (d *DB) markMediaCountsFallbackNeeded(siteID int64) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	s.needed[siteID] = true
	s.mu.Unlock()
}

func (d *DB) clearMediaCountsFallbackNeeded(siteID int64) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	delete(s.needed, siteID)
	delete(s.nextAllowed, siteID)
	s.mu.Unlock()
}

func (d *DB) needsMediaCountsFallback(siteID int64) bool {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return false
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.needed[siteID] || s.inFlight[siteID] {
		return false
	}
	if next := s.nextAllowed[siteID]; !next.IsZero() && time.Now().Before(next) {
		return false
	}
	return true
}

func (d *DB) claimMediaCountsFallbackSlot(siteID int64, now time.Time) bool {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return false
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.needed[siteID] || s.inFlight[siteID] {
		return false
	}
	if next := s.nextAllowed[siteID]; !next.IsZero() && now.Before(next) {
		return false
	}
	s.inFlight[siteID] = true
	return true
}

func (d *DB) finishMediaCountsFallbackSlot(siteID int64, succeeded bool, now time.Time) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	delete(s.inFlight, siteID)
	if succeeded {
		s.nextAllowed[siteID] = now.Add(mediaCountsFallbackSuccessCooldown)
	} else {
		s.nextAllowed[siteID] = now.Add(mediaCountsFallbackFailureCooldown)
	}
	s.mu.Unlock()
}

func (d *DB) releaseMediaCountsFallbackSlot(siteID int64) {
	if d == nil || d.mediaCountsFallback == nil || siteID <= 0 {
		return
	}
	s := d.mediaCountsFallback
	s.mu.Lock()
	delete(s.inFlight, siteID)
	s.mu.Unlock()
}

type mediaCountsFallbackRequest struct {
	ctx            context.Context
	database       *DB
	transport      http.RoundTripper
	siteID         int64
	upstream       *url.URL
	mount          string
	userID         string
	token          string
	tokenFromQuery bool
	headers        http.Header
}

func scheduleMediaCountsFallbackLookup(
	ctx context.Context,
	database *DB,
	transport http.RoundTripper,
	site Site,
	upstream *url.URL,
	inbound *http.Request,
	resolvedUserID string,
	policy UAHeaderPolicy,
	trustedProxies []*net.IPNet,
	configuredHeaders upstreamHeaderPolicy,
	backgroundWG *sync.WaitGroup,
) {
	if !mediaCountsFallbackLookupEnabled.Load() || database == nil || transport == nil || upstream == nil || inbound == nil || inbound.URL == nil || site.ID <= 0 {
		return
	}
	if !database.needsMediaCountsFallback(site.ID) {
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
	if !validEmbyUserIDForPathLookup(userID) {
		return
	}
	mount := userIdentitySourceMount(stripKnownSitePathPrefixes(inbound.URL.Path, site.PathPrefix))
	if !validEmbyMountForPathLookup(mount) {
		mount = ""
	}
	if !database.claimMediaCountsFallbackSlot(site.ID, time.Now()) {
		return
	}
	upstreamCopy := *upstream
	upstreamCopy.RawQuery = ""
	upstreamCopy.ForceQuery = false
	upstreamCopy.Fragment = ""
	upstreamCopy.RawFragment = ""
	req := mediaCountsFallbackRequest{
		ctx:            ctx,
		database:       database,
		transport:      transport,
		siteID:         site.ID,
		upstream:       &upstreamCopy,
		mount:          mount,
		userID:         userID,
		token:          creds.token,
		tokenFromQuery: creds.tokenFromQuery,
		headers:        buildEmbyUserIdentityLookupHeaders(inbound, &upstreamCopy, creds.token, policy, site, trustedProxies, configuredHeaders),
	}
	select {
	case mediaCountsFallbackSem <- struct{}{}:
		if backgroundWG != nil {
			backgroundWG.Add(1)
		}
		go func() {
			if backgroundWG != nil {
				defer backgroundWG.Done()
			}
			defer func() { <-mediaCountsFallbackSem }()
			executeMediaCountsFallbackLookup(req)
		}()
	default:
		database.releaseMediaCountsFallbackSlot(site.ID)
	}
}

func decodeMediaCountsFallbackBody(raw []byte, contentEncoding string) ([]byte, bool) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return raw, true
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, mediaCountsFallbackBodyLimit+1))
		if err != nil || len(decoded) > mediaCountsFallbackBodyLimit {
			return nil, false
		}
		return decoded, true
	case "deflate":
		reader := flate.NewReader(bytes.NewReader(raw))
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, mediaCountsFallbackBodyLimit+1))
		if err != nil || len(decoded) > mediaCountsFallbackBodyLimit {
			return nil, false
		}
		return decoded, true
	default:
		return nil, false
	}
}

func mediaCountsFallbackRoundTripJSON(ctx context.Context, req mediaCountsFallbackRequest, probePath string, query url.Values) (int, []byte, bool) {
	if ctx.Err() != nil {
		return 0, nil, false
	}
	if req.tokenFromQuery && req.token != "" {
		query.Set("api_key", req.token)
	}
	lookupURL := &url.URL{
		Path:     probePath,
		RawQuery: query.Encode(),
	}
	applyUpstreamURL(lookupURL, req.upstream)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, lookupURL.String(), nil)
	if err != nil {
		return 0, nil, false
	}
	httpReq.Host = req.upstream.Host
	httpReq.Header = req.headers.Clone()
	resp, err := req.transport.RoundTrip(httpReq)
	if err != nil || resp == nil {
		return 0, nil, false
	}
	defer resp.Body.Close()
	statusCode := resp.StatusCode
	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	contentEncoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices ||
		(contentType != "" && !strings.Contains(contentType, "json") && !strings.HasPrefix(contentType, "text/plain")) ||
		resp.ContentLength > mediaCountsFallbackBodyLimit {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return statusCode, nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, mediaCountsFallbackBodyLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > mediaCountsFallbackBodyLimit {
		return statusCode, nil, false
	}
	decoded, ok := decodeMediaCountsFallbackBody(raw, contentEncoding)
	if !ok || len(decoded) == 0 {
		return statusCode, nil, false
	}
	return statusCode, decoded, true
}

func parseTotalRecordCountJSON(body []byte) (int64, bool) {
	var payload struct {
		TotalRecordCount *int64 `json:"TotalRecordCount"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.TotalRecordCount == nil {
		return 0, false
	}
	if *payload.TotalRecordCount < 0 || *payload.TotalRecordCount > mediaLibraryCountMaxValue {
		return 0, false
	}
	return *payload.TotalRecordCount, true
}

func queryMediaCountsFallbackTotal(ctx context.Context, req mediaCountsFallbackRequest, itemsPath, itemType, parentID string) (int64, bool) {
	for _, limit := range []string{"0", "1"} {
		query := url.Values{
			"IncludeItemTypes":       {itemType},
			"Recursive":              {"true"},
			"Limit":                  {limit},
			"EnableTotalRecordCount": {"true"},
		}
		if limit == "1" {
			query.Set("Fields", "BasicSyncInfo")
		}
		if parentID != "" {
			query.Set("ParentId", parentID)
		}
		status, body, ok := mediaCountsFallbackRoundTripJSON(ctx, req, itemsPath, query)
		if ok {
			if count, parsed := parseTotalRecordCountJSON(body); parsed {
				return count, true
			}
		}
		// Only retry with Limit=1 when Limit=0 was rejected (HTTP 400/422) or
		// returned a JSON payload without TotalRecordCount.
		if limit == "0" && status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && !(status >= 200 && status < 300) {
			return 0, false
		}
	}
	return 0, false
}

func validEmbyViewIDForLookup(viewID string) bool {
	if viewID == "" || len(viewID) > 64 {
		return false
	}
	for i := 0; i < len(viewID); i++ {
		c := viewID[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func queryMediaCountsFallbackViaViews(ctx context.Context, req mediaCountsFallbackRequest, baseMount string) (movies, series, episodes int64, ok bool) {
	viewsPath := baseMount + "/Users/" + req.userID + "/Views"
	_, body, fetched := mediaCountsFallbackRoundTripJSON(ctx, req, viewsPath, url.Values{})
	if !fetched {
		return 0, 0, 0, false
	}
	var viewsPayload struct {
		Items []struct {
			ID             string `json:"Id"`
			Name           string `json:"Name"`
			CollectionType string `json:"CollectionType"`
		} `json:"Items"`
	}
	if json.Unmarshal(body, &viewsPayload) != nil || len(viewsPayload.Items) == 0 {
		return 0, 0, 0, false
	}
	itemsPath := baseMount + "/Users/" + req.userID + "/Items"
	seen := make(map[string]struct{}, len(viewsPayload.Items))
	inspected := 0
	anySuccess := false
	for _, view := range viewsPayload.Items {
		if ctx.Err() != nil || inspected >= mediaCountsFallbackMaxViews {
			break
		}
		id := strings.TrimSpace(view.ID)
		if !validEmbyViewIDForLookup(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		colType := strings.ToLower(strings.TrimSpace(view.CollectionType))
		switch colType {
		case "music", "books", "playlists", "boxsets", "livetv", "folders", "audiobooks", "podcasts":
			continue
		}
		inspected++
		switch colType {
		case "movies":
			if c, valid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Movie", id); valid {
				movies += c
				anySuccess = true
			}
		case "tvshows":
			sc, sValid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Series", id)
			ec, eValid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Episode", id)
			if sValid {
				series += sc
				anySuccess = true
			}
			// Ignore Episode totals that simply echo Series count (custom gateways
			// that ignore IncludeItemTypes=Episode inside tvshows views).
			if eValid && (sc == 0 || ec > sc) {
				episodes += ec
				anySuccess = true
			}
		default:
			mc, mValid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Movie", id)
			sc, sValid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Series", id)
			ec, eValid := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Episode", id)
			if mValid && sValid && eValid && mc > 0 && mc == sc && sc == ec {
				// Custom gateway ignored IncludeItemTypes even with ParentId; avoid
				// triple-counting by classifying via library name hint when possible.
				lowerName := strings.ToLower(strings.TrimSpace(view.Name))
				switch {
				case strings.Contains(lowerName, "电影") || strings.Contains(lowerName, "movie"):
					movies += mc
					anySuccess = true
				case strings.Contains(lowerName, "剧") || strings.Contains(lowerName, "番") ||
					strings.Contains(lowerName, "动漫") || strings.Contains(lowerName, "综艺") ||
					strings.Contains(lowerName, "纪录") || strings.Contains(lowerName, "tv") ||
					strings.Contains(lowerName, "series") || strings.Contains(lowerName, "anime"):
					series += sc
					anySuccess = true
				}
				continue
			}
			if mValid {
				movies += mc
				anySuccess = true
			}
			if sValid {
				series += sc
				anySuccess = true
			}
			if eValid && (sc == 0 || ec > sc) {
				episodes += ec
				anySuccess = true
			}
		}
	}
	return movies, series, episodes, anySuccess
}

func executeMediaCountsFallbackLookup(req mediaCountsFallbackRequest) {
	succeeded := false
	defer func() {
		req.database.finishMediaCountsFallbackSlot(req.siteID, succeeded, time.Now())
	}()
	if req.database == nil || req.transport == nil || req.upstream == nil || req.siteID <= 0 || req.userID == "" {
		return
	}
	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, mediaCountsFallbackTimeout)
	defer cancel()

	mounts := make([]string, 0, 2)
	addMount := func(m string) {
		m = strings.TrimRight(m, "/")
		for _, existing := range mounts {
			if existing == m {
				return
			}
		}
		mounts = append(mounts, m)
	}
	if req.mount != "" {
		addMount(req.mount)
	}
	addMount("/emby")
	addMount("")

	var movies, series, episodes int64
	var gotAny bool
	for _, m := range mounts {
		if ctx.Err() != nil {
			return
		}
		itemsPath := m + "/Users/" + req.userID + "/Items"
		mc, mOK := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Movie", "")
		sc, sOK := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Series", "")
		ec, eOK := queryMediaCountsFallbackTotal(ctx, req, itemsPath, "Episode", "")
		if mOK || sOK || eOK {
			pass1Valid := (mc > 0 || sc > 0 || ec > 0) && !isSuspiciousMediaLibraryCounts(mc, sc, ec)
			if pass1Valid {
				movies, series, episodes = mc, sc, ec
				gotAny = true
				break
			}
			// Global query returned 0/0/0 or suspicious identical totals (e.g. custom
			// gateway ignoring IncludeItemTypes without ParentId); fall back to
			// summing per-view library totals.
			vm, vs, ve, vOK := queryMediaCountsFallbackViaViews(ctx, req, m)
			if vOK && (vm > 0 || vs > 0 || ve > 0) && !isSuspiciousMediaLibraryCounts(vm, vs, ve) {
				movies, series, episodes = vm, vs, ve
				gotAny = true
				break
			}
		}
	}
	if !gotAny {
		return
	}
	event := mediaLibraryCountEvent{
		SiteID:       req.siteID,
		MovieCount:   movies,
		SeriesCount:  series,
		EpisodeCount: episodes,
		ObservedAtMS: time.Now().UnixMilli(),
	}
	req.database.setMediaCountsFallbackResolved(req.siteID, event)
	if req.database.EnqueueMediaLibraryCounts(event) {
		succeeded = true
		log.Printf("[media-counts] site=%d fallback totals movies=%d series=%d episodes=%d", req.siteID, movies, series, episodes)
	}
}
