package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	accountRetentionMaxDays               = 3650
	accountRetentionRequiredPlaybackSyncs = 5
	accountRetentionSessionTTL            = 6 * time.Hour
	accountRetentionRecompletionCooldown  = time.Hour
	mediaLibraryCountBodyLimit            = 64 << 10
	mediaLibraryCountMaxValue             = int64(1_000_000_000_000)
)

type accountRetentionCompletionEvent struct {
	SiteID              int64
	ExpectedStartedAtMS int64
	CompletedAtMS       int64
	Done                func(bool)
}

type mediaLibraryCountEvent struct {
	SiteID       int64
	MovieCount   int64
	SeriesCount  int64
	EpisodeCount int64
	ObservedAtMS int64
}

type mediaLibraryCountsBodyObserver struct {
	io.ReadCloser
	database *DB
	siteID   int64
	payload  []byte
	overflow bool
	done     sync.Once
}

func (observer *mediaLibraryCountsBodyObserver) Read(buffer []byte) (int, error) {
	n, err := observer.ReadCloser.Read(buffer)
	if n > 0 && !observer.overflow {
		remaining := mediaLibraryCountBodyLimit - len(observer.payload)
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
	if err == io.EOF {
		observer.done.Do(observer.finish)
	}
	return n, err
}

func (observer *mediaLibraryCountsBodyObserver) finish() {
	if observer.overflow || len(observer.payload) == 0 {
		return
	}
	var counts struct {
		MovieCount   *int64 `json:"MovieCount"`
		SeriesCount  *int64 `json:"SeriesCount"`
		EpisodeCount *int64 `json:"EpisodeCount"`
	}
	if json.Unmarshal(observer.payload, &counts) != nil || counts.MovieCount == nil || counts.SeriesCount == nil || counts.EpisodeCount == nil {
		return
	}
	if isSuspiciousMediaLibraryCounts(*counts.MovieCount, *counts.SeriesCount, *counts.EpisodeCount) {
		observer.database.markMediaCountsFallbackNeeded(observer.siteID)
		return
	}
	observer.database.clearMediaCountsFallbackNeeded(observer.siteID)
	observer.database.EnqueueMediaLibraryCounts(mediaLibraryCountEvent{
		SiteID:       observer.siteID,
		MovieCount:   *counts.MovieCount,
		SeriesCount:  *counts.SeriesCount,
		EpisodeCount: *counts.EpisodeCount,
		ObservedAtMS: time.Now().UnixMilli(),
	})
}

func normalizeAccountRetentionDays(days int) (int, error) {
	if days < 0 || days > accountRetentionMaxDays {
		return 0, fmt.Errorf("account_retention_days must be between 0 and %d", accountRetentionMaxDays)
	}
	return days, nil
}

type accountRetentionStatus struct {
	Enabled        bool
	RemainingDays  int
	DueAtMS        int64
	CompletedToday bool
}

func accountRetentionStatusAt(site Site, now time.Time, location *time.Location) accountRetentionStatus {
	status := accountRetentionStatus{Enabled: site.AccountRetentionDays > 0 && site.AccountRetentionStartedMS > 0}
	if !status.Enabled {
		return status
	}
	if location == nil {
		location = time.UTC
	}
	started := time.UnixMilli(site.AccountRetentionStartedMS)
	due := started.Add(time.Duration(site.AccountRetentionDays) * 24 * time.Hour)
	status.DueAtMS = due.UnixMilli()
	if remaining := due.Sub(now); remaining > 0 {
		status.RemainingDays = int(math.Ceil(remaining.Hours() / 24))
	}
	if site.AccountRetentionCompletedMS > 0 {
		localNow := now.In(location)
		dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, location)
		completed := time.UnixMilli(site.AccountRetentionCompletedMS)
		status.CompletedToday = !completed.Before(dayStart) && completed.Before(dayStart.AddDate(0, 0, 1))
	}
	return status
}

type accountRetentionSession struct {
	SiteID            int64
	CycleStartedAtMS  int64
	PlaybackSyncCount int
	LastObservedAt    time.Time
	CompletionPending bool
}

type accountRetentionTracker struct {
	mu                sync.Mutex
	database          *DB
	sessions          map[string]*accountRetentionSession
	cycleOverrides    map[int64]int64
	lastCompletedAtMS map[int64]int64
	lastSweep         time.Time
}

// accountRetentionSessionLimit bounds the tracker's memory; identities
// beyond the cap evict by oldest observation after expiry has been applied.
const accountRetentionSessionLimit = 8192

// accountRetentionSweepInterval throttles the expiry sweep: the hot path used
// to scan every session on every playback-sync observation, which made the
// aggregate O(N^2) under load.
const accountRetentionSweepInterval = time.Minute

func newAccountRetentionTracker(database *DB) *accountRetentionTracker {
	return &accountRetentionTracker{
		database:          database,
		sessions:          make(map[string]*accountRetentionSession),
		cycleOverrides:    make(map[int64]int64),
		lastCompletedAtMS: make(map[int64]int64),
	}
}

func (tracker *accountRetentionTracker) SyncSiteCycle(siteID int64, startedAtMS, completedAtMS int64) {
	if tracker == nil || siteID <= 0 {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if startedAtMS > tracker.cycleOverrides[siteID] {
		tracker.cycleOverrides[siteID] = startedAtMS
	}
	if completedAtMS > tracker.lastCompletedAtMS[siteID] {
		tracker.lastCompletedAtMS[siteID] = completedAtMS
	}
}

// sweepLocked expires stale sessions. It runs at most once per sweep interval;
// capacity eviction is handled separately on the new-session path so a full
// tracker never turns the observation hot path into a full-map scan.
func (tracker *accountRetentionTracker) sweepLocked(now time.Time) {
	tracker.lastSweep = now
	for key, session := range tracker.sessions {
		if now.Sub(session.LastObservedAt) > accountRetentionSessionTTL {
			delete(tracker.sessions, key)
		}
	}
}

// evictOldestLocked keeps the bounded tracker at its limit when a new
// identity arrives. Expired entries are preferred, otherwise the least
// recently observed identity is removed. This scan only runs when creating a
// session at capacity, never for observations that reuse an existing key.
func (tracker *accountRetentionTracker) evictOldestLocked(now time.Time) {
	var oldestKey string
	var oldestSeen time.Time
	found := false
	for key, session := range tracker.sessions {
		if session == nil {
			delete(tracker.sessions, key)
			return
		}
		seen := session.LastObservedAt
		if now.Sub(seen) > accountRetentionSessionTTL {
			delete(tracker.sessions, key)
			return
		}
		if !found || seen.Before(oldestSeen) {
			oldestKey, oldestSeen, found = key, seen, true
		}
	}
	if found {
		delete(tracker.sessions, oldestKey)
	}
}

func accountRetentionViewerKey(siteID int64, request *http.Request, trustedProxies []*net.IPNet) string {
	if request == nil {
		return ""
	}
	queryAPIKey := ""
	queryAPIKeyCamel := ""
	if request.URL != nil {
		queryAPIKey = request.URL.Query().Get("api_key")
		queryAPIKeyCamel = request.URL.Query().Get("apiKey")
	}
	identity := ""
	for _, candidate := range []string{
		request.Header.Get("X-Emby-Token"),
		request.Header.Get("X-MediaBrowser-Token"),
		queryAPIKey,
		queryAPIKeyCamel,
	} {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			identity = "token:" + candidate
			break
		}
	}
	if identity == "" {
		for _, headerName := range []string{"X-Emby-Authorization", "Authorization"} {
			if token, deviceID := accountRetentionEmbyIdentity(request.Header.Get(headerName)); token != "" {
				identity = "token:" + token
				break
			} else if identity == "" && deviceID != "" {
				identity = "device:" + deviceID
			}
		}
	}
	if identity == "" {
		if authorization := strings.TrimSpace(request.Header.Get("Authorization")); authorization != "" {
			identity = "authorization:" + authorization
		}
	}
	if identity == "" {
		identity = "anonymous"
	}
	parts := []string{strconv.FormatInt(siteID, 10), identity}
	if identity == "anonymous" {
		// Only the anonymous fallback needs volatile client markers: a viewer
		// holding a token or device identity must not fork retention sessions
		// by rotating User-Agent or roaming between IPs.
		parts = append(parts, requestClientKey(request, trustedProxies), request.Header.Get("User-Agent"))
	}
	raw := strings.Join(parts, "\x00")
	digest := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", digest[:])
}

func accountRetentionEmbyIdentity(value string) (token, deviceID string) {
	offset := 0
	for offset < len(value) && isEmbyAuthWhitespace(value[offset]) {
		offset++
	}
	schemeStart := offset
	for offset < len(value) && isEmbyAuthToken(value[offset]) {
		offset++
	}
	if schemeStart == offset || (!strings.EqualFold(value[schemeStart:offset], "MediaBrowser") && !strings.EqualFold(value[schemeStart:offset], "Emby")) {
		return "", ""
	}
	for offset < len(value) && isEmbyAuthWhitespace(value[offset]) {
		offset++
	}
	attributes, ok := parseEmbyAuthorizationAttributes(value, offset)
	if !ok {
		return "", ""
	}
	for _, attribute := range attributes {
		switch {
		case strings.EqualFold(attribute.name, "Token") && token == "":
			token = value[attribute.valueStart:attribute.valueEnd]
		case strings.EqualFold(attribute.name, "DeviceId") && deviceID == "":
			deviceID = value[attribute.valueStart:attribute.valueEnd]
		}
	}
	return token, deviceID
}

func accountRetentionSuccessfulStatus(statusCode int) bool {
	return statusCode >= 200 && statusCode < 400
}

func (tracker *accountRetentionTracker) Observe(site Site, request *http.Request, trustedProxies []*net.IPNet, category string, statusCode int, startedAt, endedAt time.Time) {
	if tracker == nil || tracker.database == nil || site.ID <= 0 || site.AccountRetentionDays <= 0 || site.AccountRetentionStartedMS <= 0 ||
		!accountRetentionSuccessfulStatus(statusCode) || category != requestLogCategoryPlaybackSync {
		return
	}
	key := accountRetentionViewerKey(site.ID, request, trustedProxies)
	if key == "" {
		return
	}
	if endedAt.Before(startedAt) {
		endedAt = startedAt
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.lastSweep.IsZero() || endedAt.Sub(tracker.lastSweep) >= accountRetentionSweepInterval {
		tracker.sweepLocked(endedAt)
	}
	cycleStartedAtMS := site.AccountRetentionStartedMS
	if override := tracker.cycleOverrides[site.ID]; override > cycleStartedAtMS {
		cycleStartedAtMS = override
	} else if site.AccountRetentionStartedMS > override {
		tracker.cycleOverrides[site.ID] = site.AccountRetentionStartedMS
	}
	lastCompletedAtMS := site.AccountRetentionCompletedMS
	if recorded := tracker.lastCompletedAtMS[site.ID]; recorded > lastCompletedAtMS {
		lastCompletedAtMS = recorded
	} else if site.AccountRetentionCompletedMS > recorded {
		tracker.lastCompletedAtMS[site.ID] = site.AccountRetentionCompletedMS
	}
	// A retention window is measured in days (1..3650). Once retention has
	// already completed within the cooldown window, skip redundant playback
	// sync completions so continuous streaming does not hammer SQLite or churn
	// legacy Agent config hashes every ~50 seconds.
	if lastCompletedAtMS > 0 && endedAt.UnixMilli()-lastCompletedAtMS < accountRetentionRecompletionCooldown.Milliseconds() {
		return
	}
	session := tracker.sessions[key]
	if session == nil || session.SiteID != site.ID || session.CycleStartedAtMS != cycleStartedAtMS {
		if session == nil {
			for len(tracker.sessions) >= accountRetentionSessionLimit {
				tracker.evictOldestLocked(endedAt)
				if len(tracker.sessions) >= accountRetentionSessionLimit {
					break
				}
			}
		}
		session = &accountRetentionSession{SiteID: site.ID, CycleStartedAtMS: cycleStartedAtMS}
		tracker.sessions[key] = session
	}
	session.LastObservedAt = endedAt
	if session.CompletionPending {
		return
	}
	session.PlaybackSyncCount++
	if session.PlaybackSyncCount < accountRetentionRequiredPlaybackSyncs {
		return
	}

	completedAtMS := endedAt.UnixMilli()
	if completedAtMS <= cycleStartedAtMS {
		if cycleStartedAtMS == math.MaxInt64 {
			return
		}
		completedAtMS = cycleStartedAtMS + 1
	}
	session.CompletionPending = true
	enqueued := tracker.database.EnqueueAccountRetentionCompletion(accountRetentionCompletionEvent{
		SiteID:              site.ID,
		ExpectedStartedAtMS: cycleStartedAtMS,
		CompletedAtMS:       completedAtMS,
		Done: func(updated bool) {
			tracker.mu.Lock()
			defer tracker.mu.Unlock()
			if updated {
				tracker.cycleOverrides[site.ID] = completedAtMS
				if completedAtMS > tracker.lastCompletedAtMS[site.ID] {
					tracker.lastCompletedAtMS[site.ID] = completedAtMS
				}
				for sessionKey, current := range tracker.sessions {
					if current.SiteID == site.ID {
						delete(tracker.sessions, sessionKey)
					}
				}
				return
			}
			if current := tracker.sessions[key]; current != nil && current.CycleStartedAtMS == cycleStartedAtMS {
				current.CompletionPending = false
			}
		},
	})
	if !enqueued {
		session.CompletionPending = false
	}
}

func (d *DB) EnqueueAccountRetentionCompletion(event accountRetentionCompletionEvent) bool {
	if d == nil || event.SiteID <= 0 || event.ExpectedStartedAtMS <= 0 || event.CompletedAtMS < event.ExpectedStartedAtMS {
		return false
	}
	if d.edgeEphemeral {
		if d.edgeTelemetrySink != nil {
			d.edgeTelemetrySink(edgeTelemetryEvent{Kind: "retention", Retention: event})
		}
		// Observe holds its tracker mutex while enqueueing; complete the local
		// session asynchronously so the callback cannot self-deadlock.
		if event.Done != nil {
			go event.Done(true)
		}
		return true
	}
	command := dynamicObservationCommand{kind: dynamicObservationCommandAccountRetentionComplete, retention: event}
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

func (d *DB) EnqueueMediaLibraryCounts(event mediaLibraryCountEvent) bool {
	if d == nil || event.SiteID <= 0 || event.ObservedAtMS <= 0 || event.MovieCount < 0 || event.SeriesCount < 0 || event.EpisodeCount < 0 ||
		event.MovieCount > mediaLibraryCountMaxValue || event.SeriesCount > mediaLibraryCountMaxValue || event.EpisodeCount > mediaLibraryCountMaxValue {
		return false
	}
	if d.edgeEphemeral {
		if d.edgeTelemetrySink != nil {
			d.edgeTelemetrySink(edgeTelemetryEvent{Kind: "media_counts", Media: event})
		}
		return true
	}
	command := dynamicObservationCommand{kind: dynamicObservationCommandMediaCountsUpdate, mediaCounts: event}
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

func isMediaLibraryCountsPath(path string) bool {
	path = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(path)), "/")
	if strings.Contains(path, "/users/") {
		return false
	}
	return path == "/items/counts" || strings.HasSuffix(path, "/items/counts")
}

// isUnfilteredMediaLibraryCountsQuery ensures we only capture Emby's global,
// non-deduplicated /Items/Counts response. Queries scoped by UserId,
// IsFavorite, library filters, or collection-grouping options return
// user-filtered/deduplicated or favorites-only counts that would otherwise
// cause the stored media totals to oscillate across client requests.
func isUnfilteredMediaLibraryCountsQuery(rawQuery string) bool {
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
		case "api_key",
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

func captureMediaLibraryCounts(response *http.Response, database *DB, siteID int64) error {
	if response == nil || database == nil || siteID <= 0 || response.Request == nil || response.Request.URL == nil ||
		response.Request.Method != http.MethodGet || !isMediaLibraryCountsPath(response.Request.URL.Path) ||
		response.StatusCode < 200 || response.StatusCode >= 300 || response.Body == nil ||
		response.ContentLength > mediaLibraryCountBodyLimit ||
		!strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "json") {
		return nil
	}
	rawQuery := response.Request.URL.RawQuery
	unfiltered := isUnfilteredMediaLibraryCountsQuery(rawQuery)
	resolved, hasResolved := database.resolvedMediaCountsFallback(siteID)
	canPatch := hasResolved && isPatchableMediaLibraryCountsQuery(rawQuery)
	if !unfiltered && !canPatch {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" {
		return nil
	}
	if canPatch {
		raw, err := io.ReadAll(io.LimitReader(response.Body, mediaLibraryCountBodyLimit+1))
		if err != nil {
			return err
		}
		if len(raw) > mediaLibraryCountBodyLimit {
			// Exceeded bound; replay untouched without altering framing.
			response.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(raw), response.Body),
				Closer: response.Body,
			}
			return nil
		}
		_ = response.Body.Close()
		patched, suspicious, validReal := patchMediaLibraryCountsJSON(raw, resolved)
		if suspicious {
			database.markMediaCountsFallbackNeeded(siteID)
		}
		if len(patched) > 0 {
			response.Body = io.NopCloser(bytes.NewReader(patched))
			response.ContentLength = int64(len(patched))
			response.Header.Set("Content-Length", strconv.Itoa(len(patched)))
			response.Header.Del("Transfer-Encoding")
			response.Header.Del("ETag")
			return nil
		}
		response.Body = io.NopCloser(bytes.NewReader(raw))
		if unfiltered && validReal {
			var counts struct {
				MovieCount   *int64 `json:"MovieCount"`
				SeriesCount  *int64 `json:"SeriesCount"`
				EpisodeCount *int64 `json:"EpisodeCount"`
			}
			if json.Unmarshal(raw, &counts) == nil && counts.MovieCount != nil && counts.SeriesCount != nil && counts.EpisodeCount != nil {
				database.clearMediaCountsFallbackNeeded(siteID)
				ev := mediaLibraryCountEvent{
					SiteID:       siteID,
					MovieCount:   *counts.MovieCount,
					SeriesCount:  *counts.SeriesCount,
					EpisodeCount: *counts.EpisodeCount,
					ObservedAtMS: time.Now().UnixMilli(),
				}
				database.setMediaCountsFallbackResolved(siteID, ev)
				database.EnqueueMediaLibraryCounts(ev)
			}
		}
		return nil
	}
	capacity := 0
	if response.ContentLength > 0 {
		capacity = int(response.ContentLength)
	}
	response.Body = &mediaLibraryCountsBodyObserver{
		ReadCloser: response.Body,
		database:   database,
		siteID:     siteID,
		payload:    make([]byte, 0, capacity),
	}
	return nil
}
