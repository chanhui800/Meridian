package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	watchHistoryBodyLimit             = 64 << 10
	watchHistoryMetadataLimit         = 1 << 20
	watchHistoryQueueCapacity         = 1024
	watchHistoryBatchSize             = 64
	watchHistoryGlobalRowLimit        = 50000
	watchHistoryInboxLimit            = 10000
	watchHistoryMaxIDBytes            = 256
	watchHistoryMaxTitleBytes         = 512
	watchHistoryMaxTextBytes          = 4096
	watchHistoryMetadataTTL           = 6 * time.Hour
	watchHistoryMetadataMax           = 4096
	watchHistoryActiveWindow          = 2 * time.Minute
	watchHistoryActiveLimit           = 48
	watchHistoryMaxIdentityBytes      = 512
	watchHistoryMaxTokenBytes         = 4096
	watchHistoryMaxSourceAddressBytes = 4096
	watchHistoryTokenCipherPrefix     = "wh1:"
	// Upstream item IDs are stripped of controls before capture. This reserved
	// separator keeps a generic source namespace distinct from every ordinary
	// fixed-upstream item ID without changing the existing SQLite schema.
	watchHistorySourceItemPrefix = "\x1fwhs1:"
)

type watchHistoryMetadataKey struct {
	siteID    int64
	itemID    string
	sourceKey string
}

type watchHistoryMetadataEntry struct {
	item      watchHistoryPlaybackItem
	updatedAt time.Time
}

type watchHistoryEvent struct {
	SiteID int64
	// SourceKey identifies only the authority and API mount of a path-target
	// source. It contains no URL, query, credential, or playback path.
	SourceKey string `json:"source_key,omitempty"`
	// SourceAddress contains only the canonical HTTP(S) authority and API mount.
	// Its digest must match SourceKey before an Agent event can persist it.
	SourceAddress       string `json:"source_address,omitempty"`
	SessionHash         string
	UpstreamItemID      string
	EventType           string
	ObservedAtMS        int64
	PositionTicks       int64
	RunTimeTicks        int64
	IsPaused            bool `json:"is_paused,omitempty"`
	firstObservedAtMS   int64
	firstObservedPaused bool
	coalescedWatchedMS  int64
	MetadataOnly        bool `json:"metadata_only,omitempty"`
	PlayMethod          string
	MediaType           string
	Title               string
	OriginalTitle       string
	ProductionYear      int
	SeriesName          string
	SeasonNumber        int
	EpisodeNumber       int
	TMDBType            string
	TMDBID              int64
	IMDBID              string
	TVDBID              string
	UserName            string
	UserID              string
	ClientName          string
	DeviceID            string
	DeviceName          string
	PlaySessionID       string
	TokenCiphertext     string
	// ClientIdentityHash is a keyed, process-local proof of the credential
	// observed on a successful playback request. It never reaches the UI.
	ClientIdentityHash      string `json:"client_identity_hash,omitempty"`
	ClientStopRequestedAtMS int64  `json:"client_stop_requested_at_ms,omitempty"`
	ClientStopOutcome       string `json:"client_stop_outcome,omitempty"`
	ResponseStatusCode      int    `json:"response_status_code,omitempty"`
	StopResponseAtMS        int64  `json:"stop_response_at_ms,omitempty"`
	sourceNodeID            int64
	seriesID                string
}

type WatchHistoryFilter struct {
	SiteID      int64
	MediaType   string
	Query       string
	UserName    string
	BackendHost string
	FromMS      int64
	ToMS        int64
	BeforeMS    int64
	BeforeID    int64
	Limit       int
}

type WatchHistoryEntry struct {
	ID                      int64                    `json:"id"`
	SiteID                  int64                    `json:"site_id"`
	SiteName                string                   `json:"site_name"`
	SourceKey               string                   `json:"source_key,omitempty"`
	SourceAddress           string                   `json:"source_address,omitempty"`
	SourceName              string                   `json:"source_name,omitempty"`
	BackendHost             string                   `json:"backend_host,omitempty"`
	IsBanned                bool                     `json:"is_banned,omitempty"`
	MediaItemID             int64                    `json:"media_item_id"`
	UpstreamItemID          string                   `json:"upstream_item_id"`
	MediaType               string                   `json:"media_type"`
	Title                   string                   `json:"title"`
	OriginalTitle           string                   `json:"original_title"`
	ProductionYear          int                      `json:"production_year"`
	SeriesName              string                   `json:"series_name"`
	SeasonNumber            int                      `json:"season_number"`
	EpisodeNumber           int                      `json:"episode_number"`
	TMDBType                string                   `json:"tmdb_type"`
	TMDBID                  int64                    `json:"tmdb_id"`
	Overview                string                   `json:"overview"`
	PosterPath              string                   `json:"poster_path"`
	BackdropPath            string                   `json:"backdrop_path"`
	ReleaseDate             string                   `json:"release_date"`
	VoteAverage             float64                  `json:"vote_average"`
	Genres                  []string                 `json:"genres"`
	Status                  string                   `json:"status"`
	LastAirDate             string                   `json:"last_air_date"`
	NextAirDate             string                   `json:"next_air_date"`
	NextSeasonNumber        int                      `json:"next_season_number"`
	NextEpisodeNumber       int                      `json:"next_episode_number"`
	NextEpisodeName         string                   `json:"next_episode_name"`
	SeasonCount             int                      `json:"season_count"`
	EpisodeCount            int                      `json:"episode_count"`
	Stills                  []string                 `json:"stills"`
	Cast                    []WatchHistoryCastMember `json:"cast"`
	MatchStatus             string                   `json:"match_status"`
	StartedAtMS             int64                    `json:"started_at_ms"`
	LastSeenAtMS            int64                    `json:"last_seen_at_ms"`
	StoppedAtMS             int64                    `json:"stopped_at_ms"`
	PositionTicks           int64                    `json:"position_ticks"`
	RunTimeTicks            int64                    `json:"runtime_ticks"`
	PlayMethod              string                   `json:"play_method"`
	Completed               bool                     `json:"completed"`
	UserName                string                   `json:"user_name"`
	UserID                  string                   `json:"user_id"`
	ClientName              string                   `json:"client_name"`
	DeviceID                string                   `json:"device_id"`
	DeviceName              string                   `json:"device_name"`
	PlaySessionID           string                   `json:"play_session_id"`
	TokenStored             bool                     `json:"token_stored"`
	ClientStopRequestedAtMS int64                    `json:"client_stop_requested_at_ms"`
	ClientStopOutcome       string                   `json:"client_stop_outcome"`
	sessionHash             string
}

func watchHistoryTokenKeyForSecret(secret []byte) []byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte("meridian-watch-history-token-v1\x00"))
	_, _ = hash.Write(secret)
	return hash.Sum(nil)
}

func encryptWatchHistoryToken(token string) (string, error) {
	if jwtSecretEphemeral {
		return "", errors.New("watch history token storage requires a stable JWT secret")
	}
	return encryptWatchHistoryTokenWithSecret(token, jwtSecret)
}

func encryptWatchHistoryTokenWithSecret(token string, secret []byte) (string, error) {
	token = strings.TrimSpace(token)
	if len(secret) < 32 || token == "" || len(token) > watchHistoryMaxTokenBytes || strings.ContainsAny(token, "\r\n") {
		return "", errors.New("invalid watch history token")
	}
	block, err := aes.NewCipher(watchHistoryTokenKeyForSecret(secret))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(token), []byte("meridian-watch-history-token"))
	return watchHistoryTokenCipherPrefix + base64.RawURLEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func decryptWatchHistoryToken(ciphertext string) (string, error) {
	if jwtSecretEphemeral {
		return "", errors.New("watch history token storage requires a stable JWT secret")
	}
	return decryptWatchHistoryTokenWithSecret(ciphertext, jwtSecret)
}

func decryptWatchHistoryTokenWithSecret(ciphertext string, secret []byte) (string, error) {
	if !strings.HasPrefix(ciphertext, watchHistoryTokenCipherPrefix) {
		return "", errors.New("invalid watch history token ciphertext")
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(ciphertext, watchHistoryTokenCipherPrefix))
	if err != nil {
		return "", err
	}
	if len(secret) < 32 {
		return "", errors.New("invalid watch history token secret")
	}
	block, err := aes.NewCipher(watchHistoryTokenKeyForSecret(secret))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(payload) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("invalid watch history token ciphertext")
	}
	plain, err := gcm.Open(nil, payload[:gcm.NonceSize()], payload[gcm.NonceSize():], []byte("meridian-watch-history-token"))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func decodeWatchHistoryStrings(value string, maxBytes, maxItems int, normalize func(string) string) []string {
	if len(value) == 0 || len(value) > maxBytes || maxItems <= 0 {
		return []string{}
	}
	var raw []string
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return []string{}
	}
	result := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, maxItems)
	for _, item := range raw {
		item = normalize(item)
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
		if len(result) >= maxItems {
			break
		}
	}
	return result
}

func decodeWatchHistoryGenres(value string) []string {
	return decodeWatchHistoryStrings(value, 4<<10, 8, func(item string) string { return requestLogSafeText(item, 128) })
}

func decodeWatchHistoryStills(value string) []string {
	return decodeWatchHistoryStrings(value, 16<<10, 12, func(item string) string {
		item = strings.TrimSpace(item)
		if !validTMDBImagePath(item) {
			return ""
		}
		return item
	})
}

// WatchHistoryCastMember contains only the public, bounded display fields
// needed by the details dialog. ProfilePath is a validated TMDB path; the
// browser still retrieves it through Meridian's same-origin image endpoint.
type WatchHistoryCastMember struct {
	Name        string `json:"name"`
	Character   string `json:"character,omitempty"`
	ProfilePath string `json:"profile_path,omitempty"`
}

func decodeWatchHistoryCast(value string) []WatchHistoryCastMember {
	if len(value) == 0 || len(value) > 16<<10 {
		return []WatchHistoryCastMember{}
	}
	var raw []WatchHistoryCastMember
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return []WatchHistoryCastMember{}
	}
	capacity := len(raw)
	if capacity > 20 {
		capacity = 20
	}
	cast := make([]WatchHistoryCastMember, 0, capacity)
	for _, member := range raw {
		name := requestLogSafeText(member.Name, 256)
		if name == "" {
			continue
		}
		cast = append(cast, WatchHistoryCastMember{
			Name:      name,
			Character: requestLogSafeText(member.Character, 256),
			ProfilePath: func() string {
				profilePath := strings.TrimSpace(member.ProfilePath)
				if !validTMDBImagePath(profilePath) {
					return ""
				}
				return profilePath
			}(),
		})
		if len(cast) >= 20 {
			break
		}
	}
	return cast
}

// watchHistoryBodyCapture observes bytes only while the upstream transport is
// already consuming them. It never pre-reads or delays the proxied request.
type watchHistoryBodyCapture struct {
	io.ReadCloser
	mu              sync.Mutex
	payload         []byte
	totalRead       int64
	contentLength   int64
	contentEncoding string
	overflow        bool
	complete        bool
	metadataDB      *DB
	stopObserved    sync.Once
	onComplete      func()
}

func (c *watchHistoryBodyCapture) Read(buffer []byte) (int, error) {
	n, err := c.ReadCloser.Read(buffer)
	c.mu.Lock()
	if n > 0 {
		c.totalRead += int64(n)
		remaining := watchHistoryBodyLimit - len(c.payload)
		if remaining > 0 {
			copyBytes := n
			if copyBytes > remaining {
				copyBytes = remaining
			}
			c.payload = append(c.payload, buffer[:copyBytes]...)
		}
		if c.totalRead > watchHistoryBodyLimit {
			c.overflow = true
		}
		if c.contentLength >= 0 && c.totalRead == c.contentLength {
			c.complete = true
		}
	}
	if err == io.EOF {
		c.complete = true
	}
	complete, onComplete := c.complete, c.onComplete
	c.mu.Unlock()
	if complete && onComplete != nil {
		c.stopObserved.Do(onComplete)
	}
	return n, err
}

func (c *watchHistoryBodyCapture) snapshot() ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overflow || !c.complete || len(c.payload) == 0 || c.contentLength >= 0 && c.totalRead != c.contentLength {
		return nil, false
	}
	if c.contentEncoding != "" && c.contentEncoding != "identity" && c.contentEncoding != "gzip" && c.contentEncoding != "deflate" {
		return nil, false
	}
	payload := append([]byte(nil), c.payload...)
	if strings.EqualFold(c.contentEncoding, "gzip") || strings.EqualFold(c.contentEncoding, "deflate") {
		var reader io.ReadCloser
		var err error
		if strings.EqualFold(c.contentEncoding, "gzip") {
			reader, err = gzip.NewReader(bytes.NewReader(payload))
		} else {
			reader = flate.NewReader(bytes.NewReader(payload))
		}
		if err != nil {
			return nil, false
		}
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, watchHistoryBodyLimit+1))
		if err != nil || len(decoded) > watchHistoryBodyLimit {
			return nil, false
		}
		return decoded, true
	}
	return payload, true
}

func watchHistoryPlaybackSyncMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	default:
		return false
	}
}

func startWatchHistoryCapture(site Site, request *http.Request, category string, metadataDB *DB) *watchHistoryBodyCapture {
	if !site.WatchHistoryEnabled || request == nil || !watchHistoryPlaybackSyncMethod(request.Method) || request.URL == nil ||
		(category != requestLogCategoryPlaybackSync && !(siteUsesPathTarget(site) && watchHistorySourceKeyFromRequest(request) != "" && isRequestLogPlaybackActivityPath(watchHistoryRequestPath(request)))) || request.Body == nil || request.Body == http.NoBody || request.ContentLength == 0 ||
		request.ContentLength > watchHistoryBodyLimit {
		return nil
	}
	// Hills and a few Android clients have sent the same bounded playback
	// payload as form data or with a non-JSON content type. Capture only this
	// allowlisted playback-sync route and let the bounded decoder decide whether
	// the body is JSON/form data; unsupported encodings fail closed at snapshot.
	encoding := strings.ToLower(strings.TrimSpace(request.Header.Get("Content-Encoding")))
	capacity := 0
	if request.ContentLength > 0 {
		capacity = int(request.ContentLength)
	}
	capture := &watchHistoryBodyCapture{
		ReadCloser:      request.Body,
		payload:         make([]byte, 0, capacity),
		contentLength:   request.ContentLength,
		contentEncoding: encoding,
		metadataDB:      metadataDB,
	}
	request.Body = capture
	return capture
}

type watchHistoryPlaybackItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	OriginalTitle     string            `json:"OriginalTitle"`
	Type              string            `json:"Type"`
	ProductionYear    int               `json:"ProductionYear"`
	SeriesID          string            `json:"SeriesId"`
	SeriesName        string            `json:"SeriesName"`
	ParentIndexNumber int               `json:"ParentIndexNumber"`
	IndexNumber       int               `json:"IndexNumber"`
	RunTimeTicks      int64             `json:"RunTimeTicks"`
	ProviderIDs       map[string]string `json:"ProviderIds"`
}

type watchHistoryPlaybackPayload struct {
	ItemID         string                    `json:"ItemId"`
	PlaySessionID  string                    `json:"PlaySessionId"`
	UserID         string                    `json:"UserId"`
	UserName       string                    `json:"UserName"`
	ClientName     string                    `json:"ClientName"`
	DeviceID       string                    `json:"DeviceId"`
	DeviceName     string                    `json:"DeviceName"`
	MediaSourceID  string                    `json:"MediaSourceId"`
	PositionTicks  int64                     `json:"PositionTicks"`
	RunTimeTicks   int64                     `json:"RunTimeTicks"`
	IsPaused       bool                      `json:"IsPaused"`
	PlayMethod     string                    `json:"PlayMethod"`
	Item           *watchHistoryPlaybackItem `json:"Item"`
	NowPlayingItem *watchHistoryPlaybackItem `json:"NowPlayingItem"`
}

type watchHistoryClientIdentity struct {
	userName, userID, clientName, deviceID, deviceName, token string
}

func watchHistoryEmbyAuthorizationIdentity(value string) watchHistoryClientIdentity {
	identity := watchHistoryClientIdentity{}
	offset := 0
	for offset < len(value) && isEmbyAuthWhitespace(value[offset]) {
		offset++
	}
	schemeStart := offset
	for offset < len(value) && isEmbyAuthToken(value[offset]) {
		offset++
	}
	if schemeStart == offset || (!strings.EqualFold(value[schemeStart:offset], "MediaBrowser") && !strings.EqualFold(value[schemeStart:offset], "Emby")) {
		return identity
	}
	for offset < len(value) && isEmbyAuthWhitespace(value[offset]) {
		offset++
	}
	attributes, ok := parseEmbyAuthorizationAttributes(value, offset)
	if !ok {
		return identity
	}
	for _, attribute := range attributes {
		candidate := value[attribute.valueStart:attribute.valueEnd]
		switch {
		case strings.EqualFold(attribute.name, "Token") && identity.token == "":
			identity.token = candidate
		case strings.EqualFold(attribute.name, "Client") && identity.clientName == "":
			identity.clientName = candidate
		case strings.EqualFold(attribute.name, "DeviceId") && identity.deviceID == "":
			identity.deviceID = candidate
		case strings.EqualFold(attribute.name, "Device") && identity.deviceName == "":
			identity.deviceName = candidate
		case strings.EqualFold(attribute.name, "UserId") && identity.userID == "":
			identity.userID = candidate
		case strings.EqualFold(attribute.name, "UserName") && identity.userName == "":
			identity.userName = candidate
		}
	}
	return identity
}

func watchHistoryClientIdentityFromRequest(request *http.Request, payload watchHistoryPlaybackPayload) watchHistoryClientIdentity {
	identity := watchHistoryClientIdentity{
		userName:   requestLogSafeText(payload.UserName, watchHistoryMaxIdentityBytes),
		userID:     requestLogSafeText(payload.UserID, watchHistoryMaxIdentityBytes),
		clientName: requestLogSafeText(payload.ClientName, watchHistoryMaxIdentityBytes),
		deviceID:   requestLogSafeText(payload.DeviceID, watchHistoryMaxIdentityBytes),
		deviceName: requestLogSafeText(payload.DeviceName, watchHistoryMaxIdentityBytes),
	}
	if request == nil {
		return identity
	}
	for _, header := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		candidate := watchHistoryEmbyAuthorizationIdentity(request.Header.Get(header))
		if identity.userName == "" {
			identity.userName = requestLogSafeText(candidate.userName, watchHistoryMaxIdentityBytes)
		}
		if identity.userID == "" {
			identity.userID = requestLogSafeText(candidate.userID, watchHistoryMaxIdentityBytes)
		}
		if identity.clientName == "" {
			identity.clientName = requestLogSafeText(candidate.clientName, watchHistoryMaxIdentityBytes)
		}
		if identity.deviceID == "" {
			identity.deviceID = requestLogSafeText(candidate.deviceID, watchHistoryMaxIdentityBytes)
		}
		if identity.deviceName == "" {
			identity.deviceName = requestLogSafeText(candidate.deviceName, watchHistoryMaxIdentityBytes)
		}
		if identity.token == "" {
			identity.token = candidate.token
		}
	}
	if identity.token == "" {
		for _, candidate := range []string{request.Header.Get("X-Emby-Token"), request.Header.Get("X-MediaBrowser-Token"), watchHistoryQueryValue(request, "api_key"), watchHistoryQueryValue(request, "apiKey")} {
			if candidate = strings.TrimSpace(candidate); candidate != "" {
				identity.token = candidate
				break
			}
		}
	}
	if identity.userID == "" {
		for _, param := range []string{"UserId", "userId", "user_id"} {
			if candidate := requestLogSafeText(watchHistoryQueryValue(request, param), watchHistoryMaxIdentityBytes); candidate != "" {
				identity.userID = candidate
				break
			}
		}
	}
	if identity.userID == "" && request.URL != nil {
		identity.userID = extractEmbyUserIDFromPath(watchHistoryRequestPath(request))
	}
	return identity
}

// watchHistoryMetadataBodyObserver inspects only small, successful item
// metadata responses. It never buffers media, manifests, images, or arbitrary
// API responses, and stores no credentials or request headers.
type watchHistoryMetadataBodyObserver struct {
	io.ReadCloser
	database        *DB
	siteID          int64
	sourceKey       string
	itemHint        string
	contentEncoding string
	payload         []byte
	overflow        bool
	done            sync.Once
}

func (observer *watchHistoryMetadataBodyObserver) Read(buffer []byte) (int, error) {
	n, err := observer.ReadCloser.Read(buffer)
	if n > 0 && !observer.overflow {
		remaining := watchHistoryMetadataLimit - len(observer.payload)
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

func (observer *watchHistoryMetadataBodyObserver) finish() {
	if observer == nil || observer.database == nil || observer.overflow || len(observer.payload) == 0 {
		return
	}
	payload := observer.payload
	if strings.EqualFold(observer.contentEncoding, "gzip") {
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return
		}
		decompressed, err := io.ReadAll(io.LimitReader(reader, watchHistoryMetadataLimit+1))
		_ = reader.Close()
		if err != nil || len(decompressed) > watchHistoryMetadataLimit {
			return
		}
		payload = decompressed
	} else if strings.EqualFold(observer.contentEncoding, "deflate") {
		reader := flate.NewReader(bytes.NewReader(payload))
		decompressed, err := io.ReadAll(io.LimitReader(reader, watchHistoryMetadataLimit+1))
		_ = reader.Close()
		if err != nil || len(decompressed) > watchHistoryMetadataLimit {
			return
		}
		payload = decompressed
	}
	var envelope struct {
		Items []watchHistoryPlaybackItem `json:"Items"`
	}
	var item watchHistoryPlaybackItem
	if err := json.Unmarshal(payload, &item); err == nil && strings.TrimSpace(item.ID) != "" {
		observer.database.rememberWatchHistoryMetadata(observer.siteID, item, observer.sourceKey)
		return
	}
	items := make([]watchHistoryPlaybackItem, 0)
	var rawItems []watchHistoryPlaybackItem
	if err := json.Unmarshal(payload, &rawItems); err == nil {
		items = append(items, rawItems...)
	} else if err := json.Unmarshal(payload, &envelope); err == nil {
		items = append(items, envelope.Items...)
	}
	for _, candidate := range items {
		if strings.TrimSpace(candidate.ID) == "" {
			continue
		}
		if observer.itemHint != "" && candidate.ID != observer.itemHint {
			continue
		}
		observer.database.rememberWatchHistoryMetadata(observer.siteID, candidate, observer.sourceKey)
		if observer.itemHint != "" {
			break
		}
	}
}

func (d *DB) rememberWatchHistoryMetadata(siteID int64, item watchHistoryPlaybackItem, sourceKeys ...string) {
	if d == nil || siteID <= 0 || strings.TrimSpace(item.ID) == "" {
		return
	}
	item.ID = requestLogSafeText(item.ID, watchHistoryMaxIDBytes)
	item.Name = requestLogSafeText(item.Name, watchHistoryMaxTitleBytes)
	item.OriginalTitle = requestLogSafeText(item.OriginalTitle, watchHistoryMaxTitleBytes)
	item.SeriesName = requestLogSafeText(item.SeriesName, watchHistoryMaxTitleBytes)
	if item.ID == "" {
		return
	}
	now := time.Now()
	d.watchHistoryMetadataMu.Lock()
	defer d.watchHistoryMetadataMu.Unlock()
	if d.watchHistoryMetadata == nil {
		d.watchHistoryMetadata = make(map[watchHistoryMetadataKey]watchHistoryMetadataEntry)
	}
	for key, entry := range d.watchHistoryMetadata {
		if now.Sub(entry.updatedAt) > watchHistoryMetadataTTL {
			delete(d.watchHistoryMetadata, key)
		}
	}
	key := watchHistoryMetadataKey{siteID: siteID, itemID: item.ID, sourceKey: watchHistoryOptionalSourceKey(sourceKeys)}
	if _, exists := d.watchHistoryMetadata[key]; !exists && len(d.watchHistoryMetadata) >= watchHistoryMetadataMax {
		var oldestKey watchHistoryMetadataKey
		var oldest time.Time
		for candidateKey, entry := range d.watchHistoryMetadata {
			if oldest.IsZero() || entry.updatedAt.Before(oldest) {
				oldestKey, oldest = candidateKey, entry.updatedAt
			}
		}
		if !oldest.IsZero() {
			delete(d.watchHistoryMetadata, oldestKey)
		}
	}
	d.watchHistoryMetadata[key] = watchHistoryMetadataEntry{item: item, updatedAt: now}
}

func (d *DB) watchHistoryMetadataFor(siteID int64, itemID string, sourceKeys ...string) (watchHistoryPlaybackItem, bool) {
	if d == nil || siteID <= 0 || strings.TrimSpace(itemID) == "" {
		return watchHistoryPlaybackItem{}, false
	}
	now := time.Now()
	d.watchHistoryMetadataMu.Lock()
	defer d.watchHistoryMetadataMu.Unlock()
	key := watchHistoryMetadataKey{siteID: siteID, itemID: itemID, sourceKey: watchHistoryOptionalSourceKey(sourceKeys)}
	entry, ok := d.watchHistoryMetadata[key]
	if !ok || now.Sub(entry.updatedAt) > watchHistoryMetadataTTL {
		if ok {
			delete(d.watchHistoryMetadata, key)
		}
		return watchHistoryPlaybackItem{}, false
	}
	return entry.item, true
}

func isWatchHistoryMetadataPath(path string) bool {
	parts := strings.Split(strings.Trim(strings.ToLower(path), "/"), "/")
	for index, part := range parts {
		if part != "items" || index+1 >= len(parts) || parts[index+1] == "" {
			continue
		}
		itemID := parts[index+1]
		if index+2 != len(parts) || itemID == "counts" || itemID == "latest" || itemID == "filters" || itemID == "images" || itemID == "resume" {
			continue
		}
		return true
	}
	return false
}

func isWatchHistoryMetadataCollectionPath(path string) bool {
	parts := strings.Split(strings.Trim(strings.ToLower(path), "/"), "/")
	if len(parts) == 0 {
		return false
	}
	last := parts[len(parts)-1]
	if last == "items" {
		return true
	}
	if last == "resume" || last == "latest" {
		for _, part := range parts[:len(parts)-1] {
			if part == "items" {
				return true
			}
		}
	}
	if last == "episodes" || last == "seasons" || last == "nextup" {
		for _, part := range parts[:len(parts)-1] {
			if part == "shows" {
				return true
			}
		}
	}
	return false
}

func watchHistoryMetadataItemHint(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	for index, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), "Items") && index+2 == len(parts) {
			itemID := strings.ToLower(strings.TrimSpace(parts[index+1]))
			if itemID == "counts" || itemID == "latest" || itemID == "filters" || itemID == "images" || itemID == "resume" {
				return ""
			}
			return requestLogSafeText(parts[index+1], watchHistoryMaxIDBytes)
		}
	}
	return ""
}

func isWatchHistoryMetadataRequest(request *http.Request) bool {
	if request == nil || request.URL == nil || request.Method != http.MethodGet {
		return false
	}
	return isWatchHistoryMetadataPath(request.URL.Path) || isWatchHistoryMetadataCollectionPath(request.URL.Path)
}

func captureWatchHistoryMetadata(response *http.Response, database *DB, siteID int64) error {
	if response == nil || database == nil || siteID <= 0 || response.Request == nil || response.Request.URL == nil ||
		response.Request.Method != http.MethodGet ||
		(!isWatchHistoryMetadataPath(response.Request.URL.Path) && !isWatchHistoryMetadataCollectionPath(response.Request.URL.Path)) ||
		response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices || response.Body == nil ||
		response.ContentLength > watchHistoryMetadataLimit || !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "json") {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" && encoding != "deflate" {
		return nil
	}
	capacity := 0
	if response.ContentLength > 0 {
		capacity = int(response.ContentLength)
	}
	response.Body = &watchHistoryMetadataBodyObserver{
		ReadCloser:      response.Body,
		database:        database,
		siteID:          siteID,
		sourceKey:       watchHistorySourceKeyFromRequest(response.Request),
		itemHint:        watchHistoryMetadataItemHint(response.Request),
		contentEncoding: encoding,
		payload:         make([]byte, 0, capacity),
	}
	return nil
}

func watchHistoryEventType(path string) string {
	path = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(path)), "/")
	switch {
	case strings.HasSuffix(path, "/progress"):
		return "progress"
	case strings.HasSuffix(path, "/stopped"):
		return "stopped"
	default:
		return "started"
	}
}

func watchHistoryProviderID(providerIDs map[string]string, name string) string {
	for key, value := range providerIDs {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			return requestLogSafeText(value, watchHistoryMaxIDBytes)
		}
	}
	return ""
}

func normalizeWatchHistoryMediaType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "movie":
		return "movie"
	case "episode":
		return "episode"
	case "series":
		return "series"
	default:
		return ""
	}
}

func watchHistoryOptionalSourceKey(sourceKeys []string) string {
	if len(sourceKeys) != 0 {
		return sourceKeys[0]
	}
	return ""
}

func watchHistorySourceMountAndRoute(path string) (string, string) {
	mount, route, _ := watchHistorySourceRoute(path)
	return mount, route
}

func watchHistorySourceRoute(path string) (string, string, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for index, part := range parts {
		route := parts[index:]
		matches := false
		switch strings.ToLower(part) {
		case "sessions":
			matches = len(route) >= 2 && strings.EqualFold(route[1], "playing") &&
				(len(route) == 2 || len(route) == 3 && (strings.EqualFold(route[2], "progress") || strings.EqualFold(route[2], "stopped")))
		case "users":
			matches = len(route) >= 3 && route[1] != "" &&
				(strings.EqualFold(route[2], "items") && (len(route) == 3 || len(route) == 4) ||
					len(route) == 5 && strings.EqualFold(route[2], "playingitems") && route[3] != "" && strings.EqualFold(route[4], "progress"))
		case "items":
			matches = len(route) == 1 || len(route) == 2
		case "shows":
			matches = len(route) == 2 && strings.EqualFold(route[1], "nextup") ||
				len(route) == 3 && (strings.EqualFold(route[2], "episodes") || strings.EqualFold(route[2], "seasons"))
		}
		if !matches {
			continue
		}
		// Recognize the complete API route, including Users/{id}/Items. A
		// resource name inside an arbitrary base path is part of the mount.
		mount := ""
		if index > 0 {
			mount = "/" + strings.Join(parts[:index], "/")
		}
		return mount, "/" + strings.Join(route, "/"), true
	}
	return "", path, false
}

func watchHistorySourceKeyFromRequest(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL)
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return ""
	}
	mount, _ := watchHistorySourceMountAndRoute(request.URL.Path)
	return watchHistorySourceDigest(authority, mount)
}

// Keep this authority normalization and digest identical to the original
// namespaced item IDs. Adding a display address must not fork existing sources.
func watchHistorySourceAuthority(target *url.URL) string {
	if target == nil || target.Host == "" {
		return ""
	}
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if host == "" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return ""
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(portNumber))
}

func watchHistorySourceDigest(authority, mount string) string {
	digest := sha256.Sum256([]byte("meridian-watch-history-source-v1\x00" + authority + "\x00" + mount))
	return fmt.Sprintf("%x", digest[:])
}

func watchHistorySourceAddressFromRequest(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL)
	mount, _ := watchHistorySourceMountAndRoute(request.URL.Path)
	return watchHistorySourceAddress(target, mount)
}

func watchHistorySourceAddress(target *url.URL, mount string) string {
	authority := watchHistorySourceAuthority(target)
	if authority == "" {
		return ""
	}
	scheme, host, _ := strings.Cut(authority, "://")
	// Construct a fresh URL so target userinfo, query credentials, fragments
	// and the playback resource path never enter the persisted address.
	address := (&url.URL{Scheme: scheme, Host: host, Path: mount}).String()
	if !validWatchHistorySourceAddress(watchHistorySourceDigest(authority, mount), address) {
		return ""
	}
	return address
}

func validWatchHistorySourceAddress(sourceKey, address string) bool {
	if address == "" {
		// Old Agents send only the digest; the next playback can supply the
		// address for every historical item from that same source.
		return true
	}
	if sourceKey == "" || len(address) > watchHistoryMaxSourceAddressBytes {
		return false
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return false
	}
	for _, char := range parsed.Path {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	authority := watchHistorySourceAuthority(parsed)
	if authority == "" || watchHistorySourceDigest(authority, parsed.Path) != sourceKey {
		return false
	}
	scheme, host, _ := strings.Cut(authority, "://")
	canonical := (&url.URL{Scheme: scheme, Host: host, Path: parsed.Path}).String()
	return canonical == address
}

func watchHistoryDisplaySourceAddress(sourceKey, address string) string {
	if address == "" || !validWatchHistorySourceAddress(sourceKey, address) {
		return ""
	}
	parsed, _ := url.Parse(address)
	// The full API mount is needed only to verify the source digest. History
	// responses expose the server authority, never its private mount path.
	parsed.Path, parsed.RawPath = "", ""
	parsed.RawQuery, parsed.Fragment, parsed.RawFragment = "", "", ""
	parsed.ForceQuery = false
	return parsed.String()
}

func watchHistoryRequestPath(request *http.Request) string {
	if request == nil || request.URL == nil {
		return ""
	}
	if target, _ := request.Context().Value(pathTargetContextKey{}).(*url.URL); target != nil {
		_, route := watchHistorySourceMountAndRoute(request.URL.Path)
		return route
	}
	return request.URL.Path
}

func watchHistoryStoredItemID(event watchHistoryEvent) string {
	if event.SourceKey == "" {
		return event.UpstreamItemID
	}
	return watchHistorySourceItemPrefix + event.SourceKey + ":" + event.UpstreamItemID
}

func splitWatchHistoryStoredItemID(stored string) (string, string) {
	if !strings.HasPrefix(stored, watchHistorySourceItemPrefix) {
		return "", stored
	}
	tail := strings.TrimPrefix(stored, watchHistorySourceItemPrefix)
	if len(tail) <= sha256.Size*2 || tail[sha256.Size*2] != ':' || !isHexString(tail[:sha256.Size*2]) {
		return "", stored
	}
	return tail[:sha256.Size*2], tail[sha256.Size*2+1:]
}

func watchHistoryDigestSiteID(site Site) int64 {
	if site.runtimeWatchHistorySiteID > 0 {
		return site.runtimeWatchHistorySiteID
	}
	return site.ID
}

func watchHistoryDigestSecret(site Site) []byte {
	if len(site.runtimeWatchHistorySecret) > 0 {
		return site.runtimeWatchHistorySecret
	}
	return jwtSecret
}

func watchHistorySessionDigest(siteID int64, playSessionID, fallbackIdentity, itemID string, observedAt time.Time, sourceKeys ...string) string {
	return watchHistorySessionDigestWithSecret(jwtSecret, siteID, playSessionID, fallbackIdentity, itemID, observedAt, sourceKeys...)
}

func watchHistorySessionDigestWithSecret(secret []byte, siteID int64, playSessionID, fallbackIdentity, itemID string, observedAt time.Time, sourceKeys ...string) string {
	if len(secret) == 0 {
		secret = jwtSecret
	}
	identity := strings.TrimSpace(playSessionID)
	if identity == "" {
		bucket := observedAt.Unix() / int64(accountRetentionSessionTTL/time.Second)
		identity = strings.Join([]string{"fallback", fallbackIdentity, itemID, strconv.FormatInt(bucket, 10)}, "\x00")
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("meridian-watch-history-session-v1\x00"))
	_, _ = mac.Write([]byte(strconv.FormatInt(siteID, 10)))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(identity))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(itemID))
	if sourceKey := watchHistoryOptionalSourceKey(sourceKeys); sourceKey != "" {
		_, _ = mac.Write([]byte("\x00path-target-source-v1\x00" + sourceKey))
	}
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func watchHistoryEventFromCapture(capture *watchHistoryBodyCapture, metadataDB *DB, site Site, request *http.Request, trustedProxies []*net.IPNet, statusCode int, observedAt time.Time) (watchHistoryEvent, bool) {
	if !site.WatchHistoryEnabled || request == nil || request.URL == nil || statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return watchHistoryEvent{}, false
	}
	legacyEvent, legacyOK := watchHistoryLegacyProgressEvent(site, request, trustedProxies, observedAt)
	payloadEvent, payloadOK := watchHistoryPlaybackEventFromCapture(capture, site, request, trustedProxies, observedAt)
	if legacyOK {
		// Some clients send the legacy query-string progress endpoint while also
		// including Item/NowPlayingItem in the JSON body. Keep the authoritative
		// progress/session fields from the legacy endpoint, but merge its richer
		// metadata instead of discarding it.
		if payloadOK {
			legacyEvent = mergeWatchHistoryEvents(legacyEvent, payloadEvent)
		}
		if metadataDB == nil && capture != nil {
			metadataDB = capture.metadataDB
		}
		legacyEvent = enrichWatchHistoryEvent(metadataDB, legacyEvent)
		legacyEvent = enrichWatchHistoryUserIdentity(metadataDB, request, legacyEvent)
		return legacyEvent, validWatchHistoryEvent(legacyEvent)
	}
	if payloadOK {
		if metadataDB == nil && capture != nil {
			metadataDB = capture.metadataDB
		}
		payloadEvent = enrichWatchHistoryEvent(metadataDB, payloadEvent)
		payloadEvent = enrichWatchHistoryUserIdentity(metadataDB, request, payloadEvent)
		return payloadEvent, validWatchHistoryEvent(payloadEvent)
	}
	return watchHistoryEvent{}, false
}

func enrichWatchHistoryUserIdentity(database *DB, request *http.Request, event watchHistoryEvent) watchHistoryEvent {
	if database == nil || event.SiteID <= 0 {
		return event
	}
	creds := extractEmbyRequestCredentials(request)
	lookupUserID := event.UserID
	if lookupUserID == "" {
		lookupUserID = creds.userID
	}
	lookupDeviceID := event.DeviceID
	if lookupDeviceID == "" {
		lookupDeviceID = creds.deviceID
	}
	lookupUserName := event.UserName
	if lookupUserName == "" {
		lookupUserName = creds.userName
	}
	resolvedID, resolvedName := database.resolveUserIdentity(event.SiteID, event.SourceKey, lookupUserID, creds.token, lookupDeviceID, lookupUserName)
	if event.UserID == "" && resolvedID != "" {
		event.UserID = resolvedID
	}
	if resolvedName != "" {
		event.UserName = resolvedName
	}
	return event
}

func enrichWatchHistoryEvent(database *DB, event watchHistoryEvent) watchHistoryEvent {
	if database == nil || event.UpstreamItemID == "" {
		return event
	}
	seriesID := requestLogSafeText(event.seriesID, watchHistoryMaxIDBytes)
	if item, ok := database.watchHistoryMetadataFor(event.SiteID, event.UpstreamItemID, event.SourceKey); ok {
		metadata := watchHistoryEvent{
			SiteID:         event.SiteID,
			SourceKey:      event.SourceKey,
			UpstreamItemID: event.UpstreamItemID,
			ObservedAtMS:   event.ObservedAtMS,
			MediaType:      normalizeWatchHistoryMediaType(item.Type),
			Title:          item.Name,
			OriginalTitle:  item.OriginalTitle,
			ProductionYear: item.ProductionYear,
			SeriesName:     item.SeriesName,
			SeasonNumber:   item.ParentIndexNumber,
			EpisodeNumber:  item.IndexNumber,
			RunTimeTicks:   item.RunTimeTicks,
		}
		if seriesID == "" {
			seriesID = requestLogSafeText(item.SeriesID, watchHistoryMaxIDBytes)
		}
		if metadata.MediaType == "movie" {
			metadata.TMDBType = "movie"
		} else if metadata.MediaType == "series" {
			metadata.TMDBType = "tv"
		}
		if metadata.MediaType != "episode" {
			tmdbID := watchHistoryProviderID(item.ProviderIDs, "Tmdb")
			if parsed, err := strconv.ParseInt(tmdbID, 10, 64); err == nil && parsed > 0 {
				metadata.TMDBID = parsed
			}
			metadata.IMDBID = watchHistoryProviderID(item.ProviderIDs, "Imdb")
			metadata.TVDBID = watchHistoryProviderID(item.ProviderIDs, "Tvdb")
		}
		event = fillWatchHistoryEventMetadata(event, metadata)
	}
	// Episodes never persist episode-level ProviderIds as series IDs, but when
	// the parent Series item was already observed via SeriesId we can inherit
	// the exact series-level TMDB/IMDB/TVDB IDs for direct, zero-ambiguity lookup.
	if event.MediaType == "episode" && seriesID != "" {
		if seriesItem, ok := database.watchHistoryMetadataFor(event.SiteID, seriesID, event.SourceKey); ok {
			seriesMeta := watchHistoryEvent{
				SeriesName:    seriesItem.Name,
				SeasonNumber:  -1,
				EpisodeNumber: -1,
			}
			if seriesMeta.SeriesName == "" {
				seriesMeta.SeriesName = seriesItem.SeriesName
			}
			if tmdbID := watchHistoryProviderID(seriesItem.ProviderIDs, "Tmdb"); tmdbID != "" {
				if parsed, err := strconv.ParseInt(tmdbID, 10, 64); err == nil && parsed > 0 {
					seriesMeta.TMDBType = "tv"
					seriesMeta.TMDBID = parsed
				}
			}
			seriesMeta.IMDBID = watchHistoryProviderID(seriesItem.ProviderIDs, "Imdb")
			seriesMeta.TVDBID = watchHistoryProviderID(seriesItem.ProviderIDs, "Tvdb")
			event = fillWatchHistoryEventMetadata(event, seriesMeta)
		}
	}
	return event
}

func fillWatchHistoryEventMetadata(current, candidate watchHistoryEvent) watchHistoryEvent {
	if current.MediaType == "" {
		current.MediaType = candidate.MediaType
	}
	if current.Title == "" {
		current.Title = candidate.Title
	}
	if current.OriginalTitle == "" {
		current.OriginalTitle = candidate.OriginalTitle
	}
	if current.ProductionYear <= 0 {
		current.ProductionYear = candidate.ProductionYear
	}
	if current.SeriesName == "" {
		current.SeriesName = candidate.SeriesName
	}
	if current.SeasonNumber < 0 {
		current.SeasonNumber = candidate.SeasonNumber
	}
	if current.EpisodeNumber < 0 {
		current.EpisodeNumber = candidate.EpisodeNumber
	}
	if current.RunTimeTicks <= 0 {
		current.RunTimeTicks = candidate.RunTimeTicks
	}
	if current.TMDBType == "" {
		current.TMDBType = candidate.TMDBType
	}
	if current.TMDBID <= 0 {
		current.TMDBID = candidate.TMDBID
	}
	if current.IMDBID == "" {
		current.IMDBID = candidate.IMDBID
	}
	if current.TVDBID == "" {
		current.TVDBID = candidate.TVDBID
	}
	return current
}

func watchHistoryPlaybackEventFromCapture(capture *watchHistoryBodyCapture, site Site, request *http.Request, trustedProxies []*net.IPNet, observedAt time.Time) (watchHistoryEvent, bool) {
	if capture == nil {
		return watchHistoryEvent{}, false
	}
	payloadBytes, ok := capture.snapshot()
	if !ok {
		return watchHistoryEvent{}, false
	}
	payload, ok := decodeWatchHistoryPlaybackPayload(payloadBytes)
	if !ok {
		return watchHistoryEvent{}, false
	}
	item := mergeWatchHistoryPlaybackItems(payload.Item, payload.NowPlayingItem)
	itemID := requestLogSafeText(payload.ItemID, watchHistoryMaxIDBytes)
	if item != nil && itemID == "" {
		itemID = requestLogSafeText(item.ID, watchHistoryMaxIDBytes)
	}
	if itemID == "" {
		return watchHistoryEvent{}, false
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	sourceKey := watchHistorySourceKeyFromRequest(request)
	if siteUsesPathTarget(site) && sourceKey == "" {
		return watchHistoryEvent{}, false
	}
	event := watchHistoryEvent{
		SiteID:         site.ID,
		SourceKey:      sourceKey,
		SourceAddress:  watchHistorySourceAddressFromRequest(request),
		UpstreamItemID: itemID,
		EventType:      watchHistoryEventType(request.URL.Path),
		ObservedAtMS:   observedAt.UnixMilli(),
		PositionTicks:  payload.PositionTicks,
		RunTimeTicks:   payload.RunTimeTicks,
		IsPaused:       payload.IsPaused,
		PlayMethod:     requestLogSafeText(payload.PlayMethod, 64),
		SeasonNumber:   -1,
		EpisodeNumber:  -1,
	}
	digestSiteID := watchHistoryDigestSiteID(site)
	digestSecret := watchHistoryDigestSecret(site)
	identity := watchHistoryClientIdentityFromRequest(request, payload)
	event.UserName = identity.userName
	event.UserID = identity.userID
	event.ClientName = identity.clientName
	event.DeviceID = identity.deviceID
	event.DeviceName = identity.deviceName
	event.PlaySessionID = requestLogSafeText(payload.PlaySessionID, watchHistoryMaxIdentityBytes)
	event.ClientIdentityHash = watchHistoryRequestIdentityHashWithSecret(digestSecret, digestSiteID, identity.token, identity.deviceID, identity.clientName, sourceKey)
	if identity.token != "" {
		event.TokenCiphertext, _ = encryptWatchHistoryToken(identity.token)
	}
	if event.PositionTicks < 0 {
		event.PositionTicks = 0
	}
	if event.RunTimeTicks < 0 {
		event.RunTimeTicks = 0
	}
	if item != nil {
		event.MediaType = normalizeWatchHistoryMediaType(item.Type)
		event.Title = requestLogSafeText(item.Name, watchHistoryMaxTitleBytes)
		event.OriginalTitle = requestLogSafeText(item.OriginalTitle, watchHistoryMaxTitleBytes)
		event.ProductionYear = item.ProductionYear
		event.seriesID = requestLogSafeText(item.SeriesID, watchHistoryMaxIDBytes)
		event.SeriesName = requestLogSafeText(item.SeriesName, watchHistoryMaxTitleBytes)
		event.SeasonNumber = item.ParentIndexNumber
		event.EpisodeNumber = item.IndexNumber
		if event.RunTimeTicks == 0 && item.RunTimeTicks > 0 {
			event.RunTimeTicks = item.RunTimeTicks
		}
		// Episode ProviderIds identify the episode itself. TMDB enrichment for an
		// episode is series-based, so persisting those IDs as series IDs can collide
		// with an unrelated show. Episodes are matched by SeriesName instead.
		if event.MediaType != "episode" {
			tmdbID := watchHistoryProviderID(item.ProviderIDs, "Tmdb")
			if parsed, err := strconv.ParseInt(tmdbID, 10, 64); err == nil && parsed > 0 {
				event.TMDBID = parsed
			}
			event.IMDBID = watchHistoryProviderID(item.ProviderIDs, "Imdb")
			event.TVDBID = watchHistoryProviderID(item.ProviderIDs, "Tvdb")
		}
	}
	switch event.MediaType {
	case "movie":
		event.TMDBType = "movie"
	case "series":
		event.TMDBType = "tv"
	}
	fallbackIdentity := accountRetentionViewerKey(digestSiteID, request, trustedProxies)
	event.SessionHash = watchHistorySessionDigestWithSecret(digestSecret, digestSiteID, event.PlaySessionID, fallbackIdentity, itemID, observedAt, sourceKey)
	return event, validWatchHistoryEvent(event)
}

func decodeWatchHistoryPlaybackPayload(payloadBytes []byte) (watchHistoryPlaybackPayload, bool) {
	var payload watchHistoryPlaybackPayload
	if err := json.Unmarshal(payloadBytes, &payload); err == nil {
		if strings.TrimSpace(payload.ItemID) != "" || payload.Item != nil || payload.NowPlayingItem != nil {
			return payload, true
		}
	}
	trimmed := bytes.TrimSpace(payloadBytes)
	if len(trimmed) == 0 || trimmed[0] == '{' || trimmed[0] == '[' {
		// Malformed JSON must not be reinterpreted as a form containing an
		// otherwise valid ItemId/session fragment.
		return watchHistoryPlaybackPayload{}, false
	}
	values, err := url.ParseQuery(string(payloadBytes))
	if err != nil {
		return watchHistoryPlaybackPayload{}, false
	}
	value := func(names ...string) string {
		for key, entries := range values {
			for _, name := range names {
				if strings.EqualFold(key, name) && len(entries) > 0 {
					return strings.TrimSpace(entries[0])
				}
			}
		}
		return ""
	}
	parseTicks := func(names ...string) (int64, bool) {
		raw := value(names...)
		if raw == "" {
			return 0, true
		}
		parsed, err := strconv.ParseInt(raw, 10, 64)
		return parsed, err == nil && parsed >= 0
	}
	payload.ItemID = value("ItemId", "ItemID")
	payload.PlaySessionID = value("PlaySessionId", "PlaySessionID")
	payload.UserID = value("UserId", "UserID")
	payload.UserName = value("UserName")
	payload.DeviceID = value("DeviceId", "DeviceID")
	payload.DeviceName = value("DeviceName")
	payload.MediaSourceID = value("MediaSourceId", "MediaSourceID")
	var positionOK, runtimeOK bool
	payload.PositionTicks, positionOK = parseTicks("PositionTicks")
	payload.RunTimeTicks, runtimeOK = parseTicks("RunTimeTicks")
	payload.IsPaused = isTruthyQueryParam(value("IsPaused"))
	payload.PlayMethod = value("PlayMethod")
	return payload, payload.ItemID != "" && positionOK && runtimeOK
}

func mergeWatchHistoryPlaybackItems(primary, secondary *watchHistoryPlaybackItem) *watchHistoryPlaybackItem {
	if primary == nil && secondary == nil {
		return nil
	}
	merged := watchHistoryPlaybackItem{}
	if primary != nil {
		merged = *primary
	}
	if secondary == nil {
		return &merged
	}
	if merged.ID == "" {
		merged.ID = secondary.ID
	}
	if merged.Name == "" {
		merged.Name = secondary.Name
	}
	if merged.OriginalTitle == "" {
		merged.OriginalTitle = secondary.OriginalTitle
	}
	if merged.Type == "" {
		merged.Type = secondary.Type
	}
	if merged.ProductionYear <= 0 {
		merged.ProductionYear = secondary.ProductionYear
	}
	if merged.SeriesID == "" {
		merged.SeriesID = secondary.SeriesID
	}
	if merged.SeriesName == "" {
		merged.SeriesName = secondary.SeriesName
	}
	if merged.ParentIndexNumber == 0 {
		merged.ParentIndexNumber = secondary.ParentIndexNumber
	}
	if merged.IndexNumber == 0 {
		merged.IndexNumber = secondary.IndexNumber
	}
	if merged.RunTimeTicks <= 0 {
		merged.RunTimeTicks = secondary.RunTimeTicks
	}
	if len(merged.ProviderIDs) == 0 {
		merged.ProviderIDs = secondary.ProviderIDs
	}
	return &merged
}

func watchHistoryQueryValue(request *http.Request, name string) string {
	if request == nil || request.URL == nil {
		return ""
	}
	for key, values := range request.URL.Query() {
		if strings.EqualFold(strings.TrimSpace(key), name) && len(values) > 0 {
			return strings.TrimSpace(values[0])
		}
	}
	return ""
}

func watchHistoryQueryTicks(request *http.Request, name string) (int64, bool) {
	value := watchHistoryQueryValue(request, name)
	if value == "" {
		return 0, true
	}
	ticks, err := strconv.ParseInt(value, 10, 64)
	return ticks, err == nil && ticks >= 0
}

func watchHistoryLegacyProgressEvent(site Site, request *http.Request, trustedProxies []*net.IPNet, observedAt time.Time) (watchHistoryEvent, bool) {
	if request == nil || request.URL == nil || !watchHistoryPlaybackSyncMethod(request.Method) {
		return watchHistoryEvent{}, false
	}
	rawItemID, ok := legacyPlaybackProgressItemID(watchHistoryRequestPath(request))
	if !ok {
		return watchHistoryEvent{}, false
	}
	itemID := requestLogSafeText(rawItemID, watchHistoryMaxIDBytes)
	positionTicks, positionOK := watchHistoryQueryTicks(request, "PositionTicks")
	runtimeTicks, runtimeOK := watchHistoryQueryTicks(request, "RunTimeTicks")
	if itemID == "" || !positionOK || !runtimeOK {
		return watchHistoryEvent{}, false
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	sourceKey := watchHistorySourceKeyFromRequest(request)
	if siteUsesPathTarget(site) && sourceKey == "" {
		return watchHistoryEvent{}, false
	}
	digestSiteID := watchHistoryDigestSiteID(site)
	digestSecret := watchHistoryDigestSecret(site)
	playSessionID := requestLogSafeText(watchHistoryQueryValue(request, "PlaySessionId"), watchHistoryMaxIDBytes)
	fallbackIdentity := accountRetentionViewerKey(digestSiteID, request, trustedProxies)
	event := watchHistoryEvent{
		SiteID:         site.ID,
		SourceKey:      sourceKey,
		SourceAddress:  watchHistorySourceAddressFromRequest(request),
		SessionHash:    watchHistorySessionDigestWithSecret(digestSecret, digestSiteID, playSessionID, fallbackIdentity, itemID, observedAt, sourceKey),
		UpstreamItemID: itemID,
		EventType:      "progress",
		ObservedAtMS:   observedAt.UnixMilli(),
		PositionTicks:  positionTicks,
		RunTimeTicks:   runtimeTicks,
		IsPaused:       isTruthyQueryParam(watchHistoryQueryValue(request, "IsPaused")),
		PlayMethod:     requestLogSafeText(watchHistoryQueryValue(request, "PlayMethod"), 64),
		SeasonNumber:   -1,
		EpisodeNumber:  -1,
	}
	payload := watchHistoryPlaybackPayload{PlaySessionID: playSessionID}
	identity := watchHistoryClientIdentityFromRequest(request, payload)
	event.UserName = identity.userName
	event.UserID = identity.userID
	event.ClientName = identity.clientName
	event.DeviceID = identity.deviceID
	event.DeviceName = identity.deviceName
	event.ClientIdentityHash = watchHistoryRequestIdentityHashWithSecret(digestSecret, digestSiteID, identity.token, identity.deviceID, identity.clientName, sourceKey)
	event.PlaySessionID = requestLogSafeText(playSessionID, watchHistoryMaxIdentityBytes)
	if identity.token != "" {
		event.TokenCiphertext, _ = encryptWatchHistoryToken(identity.token)
	}
	return event, validWatchHistoryEvent(event)
}

func validWatchHistoryEvent(event watchHistoryEvent) bool {
	return event.SiteID > 0 && len(event.SessionHash) == sha256.Size*2 && event.UpstreamItemID != "" &&
		(event.SourceKey == "" || len(event.SourceKey) == sha256.Size*2 && isHexString(event.SourceKey)) &&
		validWatchHistorySourceAddress(event.SourceKey, event.SourceAddress) &&
		len(event.UpstreamItemID) <= watchHistoryMaxIDBytes && event.ObservedAtMS > 0 && event.PositionTicks >= 0 && event.RunTimeTicks >= 0 &&
		len(event.Title) <= watchHistoryMaxTitleBytes && len(event.OriginalTitle) <= watchHistoryMaxTitleBytes &&
		len(event.SeriesName) <= watchHistoryMaxTitleBytes && len(event.IMDBID) <= watchHistoryMaxIDBytes && len(event.TVDBID) <= watchHistoryMaxIDBytes &&
		len(event.UserName) <= watchHistoryMaxIdentityBytes && len(event.UserID) <= watchHistoryMaxIdentityBytes && len(event.ClientName) <= watchHistoryMaxIdentityBytes && len(event.DeviceID) <= watchHistoryMaxIdentityBytes && len(event.DeviceName) <= watchHistoryMaxIdentityBytes && len(event.PlaySessionID) <= watchHistoryMaxIdentityBytes && len(event.TokenCiphertext) <= watchHistoryMaxTokenBytes && validWatchHistoryStopEvent(event)
}

func (d *DB) EnqueueWatchHistory(event watchHistoryEvent) bool {
	if d == nil || !validWatchHistoryEvent(event) {
		return false
	}
	if d.edgeEphemeral {
		if d.edgeWatchHistorySink != nil {
			accepted := d.edgeWatchHistorySink(event)
			if accepted && !event.MetadataOnly && d.watchHistoryStops != nil {
				d.watchHistoryStops.rememberPlayback(event)
			}
			return accepted
		}
		return false
	}
	command := dynamicObservationCommand{kind: dynamicObservationCommandWatchHistoryWrite, watchHistory: event}
	if !d.dynamicObservationGate.TryRLock() {
		d.droppedWatchHistory.Add(1)
		return false
	}
	defer d.dynamicObservationGate.RUnlock()
	if d.dynamicObservationClosed.Load() || d.dynamicObservationQueue == nil {
		d.droppedWatchHistory.Add(1)
		return false
	}
	select {
	case d.dynamicObservationQueue <- command:
		return true
	default:
		if d.persistWatchHistoryInbox(event) {
			return true
		}
		d.droppedWatchHistory.Add(1)
		return false
	}
}

// persistWatchHistoryInbox is the durable overflow path for the asynchronous
// watch-history writer. Playback must not silently lose a completed session
// merely because the in-memory queue is full or the writer is restarting.
func (d *DB) persistWatchHistoryInbox(event watchHistoryEvent) bool {
	inserted, err := d.persistWatchHistoryInboxBatch([]watchHistoryEvent{event})
	return err == nil && inserted == 1
}

func (d *DB) signalWatchHistoryInboxWake() {
	if d == nil || d.watchHistoryInboxWake == nil {
		return
	}
	select {
	case d.watchHistoryInboxWake <- struct{}{}:
	default:
	}
}

// persistWatchHistoryInboxBatch makes the asynchronous writer failure path
// durable in one transaction. Invalid events are skipped because they cannot
// be made valid by retrying; valid events remain recoverable across restarts.
func (d *DB) persistWatchHistoryInboxBatch(events []watchHistoryEvent) (int, error) {
	if d == nil || d.db == nil || d.edgeEphemeral {
		return 0, errors.New("watch history inbox unavailable")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM watch_history_inbox").Scan(&count); err != nil || count >= watchHistoryInboxLimit {
		if err == nil {
			err = errors.New("watch history inbox is full")
		}
		return 0, err
	}
	inserted := 0
	createdAt := time.Now().UnixMilli()
	for _, event := range events {
		if !validWatchHistoryEvent(event) {
			continue
		}
		payload, marshalErr := json.Marshal(event)
		if marshalErr != nil || len(payload) > watchHistoryBodyLimit {
			continue
		}
		if count+inserted >= watchHistoryInboxLimit {
			// Commit the rows already inserted before reporting that the
			// remaining batch could not fit. Returning a positive count without
			// committing would make callers believe events were durable when the
			// deferred rollback had discarded them.
			if err := tx.Commit(); err != nil {
				return 0, err
			}
			d.signalWatchHistoryInboxWake()
			return inserted, errors.New("watch history inbox is full")
		}
		if _, err := tx.Exec(`INSERT INTO watch_history_inbox(
			site_id,session_hash,observed_at_ms,payload_json,created_at_ms
		) VALUES(?,?,?,?,?)`, event.SiteID, event.SessionHash, event.ObservedAtMS, string(payload), createdAt); err != nil {
			return 0, err
		}
		inserted++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if inserted > 0 {
		d.signalWatchHistoryInboxWake()
	}
	return inserted, nil
}

func (d *DB) drainWatchHistoryInbox(now time.Time) {
	if d == nil || d.db == nil || d.edgeEphemeral {
		return
	}
	rows, err := d.db.Query("SELECT id,payload_json,attempts FROM watch_history_inbox WHERE next_attempt_at_ms<=? ORDER BY id LIMIT ?", now.UnixMilli(), watchHistoryBatchSize)
	if err != nil {
		log.Printf("[watch-history] inbox read failed: %v", err)
		return
	}
	type item struct {
		id       int64
		payload  string
		attempts int
	}
	items := make([]item, 0, watchHistoryBatchSize)
	for rows.Next() {
		var value item
		if err := rows.Scan(&value.id, &value.payload, &value.attempts); err != nil {
			_ = rows.Close()
			log.Printf("[watch-history] inbox row read failed: %v", err)
			return
		}
		items = append(items, value)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		log.Printf("[watch-history] inbox rows failed: %v", err)
		return
	}
	_ = rows.Close()
	if len(items) == 0 {
		return
	}
	events := make([]watchHistoryEvent, 0, len(items))
	validItems := make([]item, 0, len(items))
	invalidIDs := make([]int64, 0)
	for _, value := range items {
		var event watchHistoryEvent
		if err := json.Unmarshal([]byte(value.payload), &event); err != nil || !validWatchHistoryEvent(event) {
			invalidIDs = append(invalidIDs, value.id)
			continue
		}
		validItems = append(validItems, value)
		events = append(events, event)
	}
	if len(invalidIDs) > 0 {
		if tx, err := d.db.Begin(); err == nil {
			for _, id := range invalidIDs {
				_, _ = tx.Exec("DELETE FROM watch_history_inbox WHERE id=?", id)
			}
			_ = tx.Commit()
		}
	}
	if len(events) == 0 {
		return
	}
	if _, err := d.writeWatchHistoryBatch(events); err != nil {
		if tx, txErr := d.db.Begin(); txErr == nil {
			safeErr := requestLogSafeText(err.Error(), 512)
			for _, value := range validItems {
				attempts := value.attempts + 1
				if attempts > 8 {
					attempts = 8
				}
				delay := time.Second * time.Duration(1<<uint(attempts-1))
				if delay > 15*time.Minute {
					delay = 15 * time.Minute
				}
				_, _ = tx.Exec("UPDATE watch_history_inbox SET attempts=?,next_attempt_at_ms=?,last_error=? WHERE id=?", attempts, now.Add(delay).UnixMilli(), safeErr, value.id)
			}
			_ = tx.Commit()
		}
		log.Printf("[watch-history] inbox write failed: %v", err)
		return
	}
	if tx, err := d.db.Begin(); err == nil {
		for _, value := range validItems {
			_, _ = tx.Exec("DELETE FROM watch_history_inbox WHERE id=?", value.id)
		}
		_ = tx.Commit()
	}
}

func (d *DB) DroppedWatchHistory() uint64 {
	if d == nil {
		return 0
	}
	return d.droppedWatchHistory.Load()
}

const watchHistoryMaxActiveStepMS = int64(120 * 1000)

// Most playback never crosses midnight. Only checkpoint sessions that do,
// keeping the previous active total rather than approximating it from position.
// A long gap needs just the next observed day's checkpoint: no activity was
// recorded on any of the skipped days.
type watchDayCutoff struct{ startMS, beforeMS int64 }

func watchCutoff(from, to, activeDelta, accumulated int64, loc *time.Location) (watchDayCutoff, bool) {
	if from <= 0 || to <= from {
		return watchDayCutoff{}, false
	}
	midnight := watchHistoryStatsPeriodStart("day", time.UnixMilli(to), loc)
	if midnight <= from {
		return watchDayCutoff{}, false
	}
	before := max(int64(0), accumulated)
	if activeDelta > 0 {
		before += min(activeDelta, midnight-from)
	}
	return watchDayCutoff{midnight, before}, true
}

func storeWatchCutoff(tx *sql.Tx, id int64, cut watchDayCutoff) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO watch_session_cutoffs(session_id,day_start_ms,watched_before_ms) VALUES(?,?,?)`, id, cut.startMS, cut.beforeMS)
	return err
}

func mergeWatchHistoryMetadataOnly(base, meta watchHistoryEvent) watchHistoryEvent {
	if meta.MediaType != "" {
		base.MediaType = meta.MediaType
	}
	if meta.Title != "" {
		base.Title = meta.Title
	}
	if meta.OriginalTitle != "" {
		base.OriginalTitle = meta.OriginalTitle
	}
	if meta.ProductionYear > 0 {
		base.ProductionYear = meta.ProductionYear
	}
	if meta.SeriesName != "" {
		base.SeriesName = meta.SeriesName
	}
	if meta.SeasonNumber >= 0 {
		base.SeasonNumber = meta.SeasonNumber
	}
	if meta.EpisodeNumber >= 0 {
		base.EpisodeNumber = meta.EpisodeNumber
	}
	if meta.TMDBType != "" {
		base.TMDBType = meta.TMDBType
	}
	if meta.TMDBID > 0 {
		base.TMDBID = meta.TMDBID
	}
	if meta.IMDBID != "" {
		base.IMDBID = meta.IMDBID
	}
	if meta.TVDBID != "" {
		base.TVDBID = meta.TVDBID
	}
	if base.RunTimeTicks == 0 && meta.RunTimeTicks > 0 {
		base.RunTimeTicks = meta.RunTimeTicks
	}
	if base.SourceAddress == "" && meta.SourceAddress != "" {
		base.SourceAddress = meta.SourceAddress
	}
	return base
}

func mergeWatchHistoryEvents(current, candidate watchHistoryEvent) watchHistoryEvent {
	if candidate.MetadataOnly {
		return mergeWatchHistoryMetadataOnly(current, candidate)
	}
	if current.MetadataOnly {
		return mergeWatchHistoryMetadataOnly(candidate, current)
	}
	if current.firstObservedAtMS == 0 {
		current.firstObservedAtMS = current.ObservedAtMS
		current.firstObservedPaused = current.IsPaused
	}
	candFirstObs := candidate.firstObservedAtMS
	candFirstPaused := candidate.firstObservedPaused
	if candFirstObs == 0 {
		candFirstObs = candidate.ObservedAtMS
		candFirstPaused = candidate.IsPaused
	}
	current.coalescedWatchedMS += candidate.coalescedWatchedMS
	newer := candidate.ObservedAtMS > current.ObservedAtMS
	identityNewer := candidate.ObservedAtMS >= current.ObservedAtMS
	if candidate.SourceAddress != "" && (identityNewer || candidate.SourceKey == current.SourceKey) {
		current.SourceAddress = candidate.SourceAddress
	} else if identityNewer && candidate.SourceKey != current.SourceKey {
		current.SourceAddress = ""
	}
	if newer {
		if delta := candFirstObs - current.ObservedAtMS; !candFirstPaused && delta > 0 && delta <= watchHistoryMaxActiveStepMS {
			current.coalescedWatchedMS += delta
		}
		current.EventType = candidate.EventType
		current.ObservedAtMS = candidate.ObservedAtMS
		current.PositionTicks = candidate.PositionTicks
		current.RunTimeTicks = candidate.RunTimeTicks
		current.IsPaused = candidate.IsPaused
		if candidate.PlayMethod != "" {
			current.PlayMethod = candidate.PlayMethod
		}
	} else if candidate.ObservedAtMS < current.firstObservedAtMS {
		if delta := current.firstObservedAtMS - candidate.ObservedAtMS; !current.firstObservedPaused && delta > 0 && delta <= watchHistoryMaxActiveStepMS {
			current.coalescedWatchedMS += delta
		}
		current.firstObservedAtMS = candFirstObs
		current.firstObservedPaused = candFirstPaused
	} else if candidate.ObservedAtMS == current.ObservedAtMS {
		if candidate.EventType == "stopped" {
			current.EventType = "stopped"
		}
		if candidate.PositionTicks >= current.PositionTicks {
			current.PositionTicks = candidate.PositionTicks
			if candidate.RunTimeTicks > 0 {
				current.RunTimeTicks = candidate.RunTimeTicks
			}
			if candidate.PlayMethod != "" {
				current.PlayMethod = candidate.PlayMethod
			}
		} else if current.RunTimeTicks == 0 && candidate.RunTimeTicks > 0 {
			current.RunTimeTicks = candidate.RunTimeTicks
		}
	}
	if candidate.MediaType != "" {
		current.MediaType = candidate.MediaType
	}
	if candidate.Title != "" {
		current.Title = candidate.Title
	}
	if candidate.OriginalTitle != "" {
		current.OriginalTitle = candidate.OriginalTitle
	}
	if candidate.ProductionYear > 0 {
		current.ProductionYear = candidate.ProductionYear
	}
	if candidate.SeriesName != "" {
		current.SeriesName = candidate.SeriesName
	}
	if candidate.SeasonNumber >= 0 {
		current.SeasonNumber = candidate.SeasonNumber
	}
	if candidate.EpisodeNumber >= 0 {
		current.EpisodeNumber = candidate.EpisodeNumber
	}
	if candidate.TMDBType != "" {
		current.TMDBType = candidate.TMDBType
	}
	if candidate.TMDBID > 0 {
		current.TMDBID = candidate.TMDBID
	}
	if candidate.IMDBID != "" {
		current.IMDBID = candidate.IMDBID
	}
	if candidate.TVDBID != "" {
		current.TVDBID = candidate.TVDBID
	}
	if candidate.UserName != "" && (identityNewer || current.UserName == "") {
		current.UserName = candidate.UserName
	}
	if candidate.UserID != "" && (identityNewer || current.UserID == "") {
		current.UserID = candidate.UserID
	}
	if identityNewer && candidate.DeviceID != "" {
		current.DeviceID = candidate.DeviceID
	}
	if identityNewer && candidate.DeviceName != "" {
		current.DeviceName = candidate.DeviceName
	}
	if identityNewer && candidate.PlaySessionID != "" {
		if current.PlaySessionID == "" && candidate.SessionHash != "" &&
			current.SiteID == candidate.SiteID && current.UpstreamItemID == candidate.UpstreamItemID && current.SourceKey == candidate.SourceKey {
			current.SessionHash = candidate.SessionHash
		}
		current.PlaySessionID = candidate.PlaySessionID
	}
	if identityNewer && candidate.TokenCiphertext != "" {
		current.TokenCiphertext = candidate.TokenCiphertext
	}
	if identityNewer {
		current.SourceKey = candidate.SourceKey
		current.ClientIdentityHash = candidate.ClientIdentityHash
		current.sourceNodeID = candidate.sourceNodeID
		current.ResponseStatusCode = candidate.ResponseStatusCode
		if candidate.ClientName != "" {
			current.ClientName = candidate.ClientName
		}
	}
	return current
}

func watchHistoryCompleted(positionTicks, runtimeTicks int64) bool {
	if positionTicks <= 0 || runtimeTicks <= 0 {
		return false
	}
	return positionTicks >= runtimeTicks-runtimeTicks/10
}

func (d *DB) writeWatchHistoryBatch(batch []watchHistoryEvent) (int, error) {
	// Publish committed session identity proofs before another watch write or
	// overlay read can observe the new row with the previous client's proof.
	d.watchHistoryWriteMu.Lock()
	defer d.watchHistoryWriteMu.Unlock()
	merged := make(map[string]watchHistoryEvent, len(batch))
	timelines := make(map[string][]watchHistoryEvent, len(batch))
	stops := make([]watchHistoryEvent, 0)
	skipped := 0
	for _, event := range batch {
		if !validWatchHistoryEvent(event) {
			skipped++
			continue
		}
		if event.ClientStopOutcome != "" {
			stops = append(stops, event)
			continue
		}
		key := strconv.FormatInt(event.SiteID, 10) + "\x00" + event.SessionHash
		if !event.MetadataOnly {
			timelines[key] = append(timelines[key], event)
		}
		if current, ok := merged[key]; ok {
			merged[key] = mergeWatchHistoryEvents(current, event)
		} else {
			merged[key] = event
		}
	}
	if len(merged) == 0 && len(stops) == 0 {
		return skipped, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	siteExists := make(map[int64]bool)
	for key, event := range merged {
		exists, checked := siteExists[event.SiteID]
		if !checked {
			var count int
			if err := tx.QueryRow("SELECT COUNT(*) FROM sites WHERE id=?", event.SiteID).Scan(&count); err != nil {
				return 0, err
			}
			exists = count == 1
			siteExists[event.SiteID] = exists
		}
		if !exists {
			skipped++
			continue
		}
		var existingLastSeenMS, existingWatchedMS int64
		existingRow := false
		if scanErr := tx.QueryRow(`SELECT last_seen_at_ms, watched_ms FROM watch_sessions WHERE site_id=? AND session_hash=?`,
			event.SiteID, event.SessionHash).Scan(&existingLastSeenMS, &existingWatchedMS); scanErr == nil {
			existingRow = true
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return 0, scanErr
		}
		if event.MetadataOnly && !existingRow {
			// Asynchronous metadata backfills must never resurrect a watch
			// session that has already been deleted or cleared.
			skipped++
			continue
		}
		if err := persistWatchHistorySourceTx(tx, event); err != nil {
			return 0, err
		}
		storedItemID := watchHistoryStoredItemID(event)
		var previous struct {
			mediaType, title, originalTitle, seriesName, imdbID, tvdbID string
			productionYear, seasonNumber, episodeNumber                 int
			tmdbID                                                      int64
		}
		previousFound := true
		previousErr := tx.QueryRow(`SELECT media_type, title, original_title, production_year, series_name,
			season_number, episode_number, tmdb_id, imdb_id, tvdb_id FROM media_items WHERE site_id=? AND upstream_item_id=?`,
			event.SiteID, storedItemID).Scan(&previous.mediaType, &previous.title, &previous.originalTitle,
			&previous.productionYear, &previous.seriesName, &previous.seasonNumber, &previous.episodeNumber,
			&previous.tmdbID, &previous.imdbID, &previous.tvdbID)
		if errors.Is(previousErr, sql.ErrNoRows) {
			previousFound = false
		} else if previousErr != nil {
			return 0, previousErr
		}
		metadataImproved := previousFound && (event.MediaType != "" && event.MediaType != previous.mediaType ||
			event.Title != "" && event.Title != previous.title ||
			event.OriginalTitle != "" && event.OriginalTitle != previous.originalTitle ||
			event.ProductionYear > 0 && event.ProductionYear != previous.productionYear ||
			event.SeriesName != "" && event.SeriesName != previous.seriesName ||
			event.SeasonNumber >= 0 && event.SeasonNumber != previous.seasonNumber ||
			event.EpisodeNumber >= 0 && event.EpisodeNumber != previous.episodeNumber ||
			event.TMDBID > 0 && event.TMDBID != previous.tmdbID ||
			event.IMDBID != "" && event.IMDBID != previous.imdbID ||
			event.TVDBID != "" && event.TVDBID != previous.tvdbID)

		_, err := tx.Exec(`INSERT INTO media_items (
			site_id, upstream_item_id, media_type, title, original_title, production_year, series_name,
			season_number, episode_number, tmdb_type, tmdb_id, imdb_id, tvdb_id, created_at_ms, updated_at_ms
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(site_id, upstream_item_id) DO UPDATE SET
			media_type=CASE WHEN excluded.media_type<>'' THEN excluded.media_type ELSE media_items.media_type END,
			title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE media_items.title END,
			original_title=CASE WHEN excluded.original_title<>'' THEN excluded.original_title ELSE media_items.original_title END,
			production_year=CASE WHEN excluded.production_year>0 THEN excluded.production_year ELSE media_items.production_year END,
			series_name=CASE WHEN excluded.series_name<>'' THEN excluded.series_name ELSE media_items.series_name END,
			season_number=CASE WHEN excluded.season_number>=0 THEN excluded.season_number ELSE media_items.season_number END,
			episode_number=CASE WHEN excluded.episode_number>=0 THEN excluded.episode_number ELSE media_items.episode_number END,
			tmdb_type=CASE WHEN excluded.tmdb_type<>'' THEN excluded.tmdb_type ELSE media_items.tmdb_type END,
			tmdb_id=CASE WHEN excluded.tmdb_id>0 THEN excluded.tmdb_id ELSE media_items.tmdb_id END,
			imdb_id=CASE WHEN excluded.imdb_id<>'' THEN excluded.imdb_id ELSE media_items.imdb_id END,
			tvdb_id=CASE WHEN excluded.tvdb_id<>'' THEN excluded.tvdb_id ELSE media_items.tvdb_id END,
			updated_at_ms=MAX(media_items.updated_at_ms, excluded.updated_at_ms)`,
			event.SiteID, storedItemID, event.MediaType, event.Title, event.OriginalTitle, event.ProductionYear, event.SeriesName,
			event.SeasonNumber, event.EpisodeNumber, event.TMDBType, event.TMDBID, event.IMDBID, event.TVDBID, event.ObservedAtMS, event.ObservedAtMS)
		if err != nil {
			return 0, err
		}
		var mediaItemID int64
		if err := tx.QueryRow("SELECT id FROM media_items WHERE site_id=? AND upstream_item_id=?", event.SiteID, storedItemID).Scan(&mediaItemID); err != nil {
			return 0, err
		}
		if event.MetadataOnly {
			// Metadata-only backfill: enrich media_items / tmdb_jobs and fill
			// runtime_ticks if missing, without mutating playback timestamps,
			// watched_ms, or running legacy PlaySessionID dedupe.
			if event.RunTimeTicks > 0 {
				if _, err := tx.Exec(`UPDATE watch_sessions SET runtime_ticks=? WHERE site_id=? AND session_hash=? AND runtime_ticks=0`,
					event.RunTimeTicks, event.SiteID, event.SessionHash); err != nil {
					return 0, err
				}
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO tmdb_jobs (
				media_item_id, state, attempts, next_attempt_at_ms, lease_until_ms, last_error_code, updated_at_ms
			) VALUES (?, 'pending', 0, 0, 0, '', ?)`, mediaItemID, event.ObservedAtMS); err != nil {
				return 0, err
			}
			if metadataImproved {
				if _, err := tx.Exec(`UPDATE tmdb_jobs SET
					revision=revision+1,
					state=CASE WHEN state='running' THEN state ELSE 'pending' END,
					attempts=CASE WHEN state='running' THEN attempts ELSE 0 END,
					next_attempt_at_ms=CASE WHEN state='running' THEN next_attempt_at_ms ELSE 0 END,
					lease_until_ms=CASE WHEN state='running' THEN lease_until_ms ELSE 0 END,
					last_error_code=CASE WHEN state='running' THEN last_error_code ELSE '' END,
					updated_at_ms=?
					WHERE media_item_id=?`, event.ObservedAtMS, mediaItemID); err != nil {
					return 0, err
				}
			}
			continue
		}
		if event.UserName == "" && event.UserID != "" {
			if resolved := d.lookupPersistedUserNameTx(tx, event.SiteID, event.SourceKey, event.UserID); resolved != "" {
				event.UserName = resolved
			}
		}
		stoppedAtMS := int64(0)
		if event.EventType == "stopped" {
			stoppedAtMS = event.ObservedAtMS
		}
		completed := sqliteBool(watchHistoryCompleted(event.PositionTicks, event.RunTimeTicks))
		startedAtMS := event.ObservedAtMS
		steps := timelines[key]
		if len(steps) > 1 {
			sort.SliceStable(steps, func(i, j int) bool {
				return steps[i].ObservedAtMS < steps[j].ObservedAtMS
			})
		}
		batchWatchedDelta := int64(0)
		var cutoffs []watchDayCutoff
		loc := timezoneLocation(d.currentSystemSettings().ScheduleTimezone)
		allPaused := len(steps) > 0
		advanced := false
		if len(steps) > 0 {
			runningLastSeen := existingLastSeenMS
			startIdx := 0
			if !existingRow {
				runningLastSeen = steps[0].ObservedAtMS
				if !steps[0].IsPaused {
					allPaused = false
				}
				startIdx = 1
			}
			for i := startIdx; i < len(steps); i++ {
				step := steps[i]
				if !step.IsPaused {
					allPaused = false
				}
				if step.ObservedAtMS > runningLastSeen {
					advanced = true
					delta := step.ObservedAtMS - runningLastSeen
					if step.IsPaused || delta > watchHistoryMaxActiveStepMS {
						delta = 0
					}
					if cut, ok := watchCutoff(runningLastSeen, step.ObservedAtMS, delta, max(int64(0), existingWatchedMS)+batchWatchedDelta, loc); ok {
						cutoffs = append(cutoffs, cut)
					}
					batchWatchedDelta += delta
					runningLastSeen = step.ObservedAtMS
				}
			}
		}
		initialWatchedMS := batchWatchedDelta
		if event.firstObservedAtMS > 0 && event.firstObservedAtMS < startedAtMS {
			startedAtMS = event.firstObservedAtMS
		}
		if event.PlaySessionID != "" {
			// A prior Agent binary (before stable watch-history digest keys or
			// Controller canonicalization) may have inserted an active row for
			// the exact same (site_id, media_item_id, play_session_id) under a
			// different session_hash. Carry over its earliest started_at_ms and
			// remove the stale duplicate active rows within the live window so
			// upgrading an Agent mid-playback never leaves two concurrent
			// "now watching" cards, while never resurrecting a pending stop or
			// destroying old historical rows.
			activeFloorMS := event.ObservedAtMS - watchHistoryActiveWindow.Milliseconds()
			if activeFloorMS < 0 {
				activeFloorMS = 0
			}
			var legacyStarted, legacyWatched sql.NullInt64
			if err := tx.QueryRow(`SELECT MIN(started_at_ms), SUM(CASE WHEN watched_ms>0 THEN watched_ms ELSE 0 END) FROM watch_sessions
				WHERE site_id=? AND media_item_id=? AND play_session_id=? AND session_hash<>?
					AND stopped_at_ms=0 AND completed=0
					AND (client_stop_requested_at_ms=0 OR client_stop_requested_at_ms<?)
					AND last_seen_at_ms>=? AND last_seen_at_ms<=?`,
				event.SiteID, mediaItemID, event.PlaySessionID, event.SessionHash,
				event.ObservedAtMS, activeFloorMS, event.ObservedAtMS).Scan(&legacyStarted, &legacyWatched); err != nil {
				return 0, err
			}
			if legacyStarted.Valid && legacyStarted.Int64 > 0 && legacyStarted.Int64 < startedAtMS {
				startedAtMS = legacyStarted.Int64
			}
			if legacyWatched.Valid && legacyWatched.Int64 > 0 {
				initialWatchedMS += legacyWatched.Int64
			}
			if _, err := tx.Exec(`DELETE FROM watch_sessions
				WHERE site_id=? AND media_item_id=? AND play_session_id=? AND session_hash<>?
					AND stopped_at_ms=0 AND completed=0
					AND (client_stop_requested_at_ms=0 OR client_stop_requested_at_ms<?)
					AND last_seen_at_ms>=? AND last_seen_at_ms<=?`,
				event.SiteID, mediaItemID, event.PlaySessionID, event.SessionHash,
				event.ObservedAtMS, activeFloorMS, event.ObservedAtMS); err != nil {
				return 0, err
			}
		}
		insertWatchedMS := initialWatchedMS
		// Zero is reserved for pre-incremental legacy rows. A new session
		// starts with zero observed duration even if it resumed near the end.
		if !existingRow && insertWatchedMS == 0 {
			insertWatchedMS = -1
		}
		updateWatchedMS := existingWatchedMS
		if !event.MetadataOnly {
			if initialWatchedMS > 0 {
				if updateWatchedMS < 0 {
					updateWatchedMS = 0
				}
				updateWatchedMS += initialWatchedMS
			} else if existingRow && advanced && updateWatchedMS == 0 && allPaused {
				updateWatchedMS = -1
			}
		}
		_, err = tx.Exec(`INSERT INTO watch_sessions (
			site_id, media_item_id, session_hash, started_at_ms, last_seen_at_ms, stopped_at_ms,
			position_ticks, runtime_ticks, watched_ms, play_method, completed, user_name, user_id, client_name, device_id, device_name, play_session_id, token_ciphertext
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(site_id, session_hash) DO UPDATE SET
			media_item_id=excluded.media_item_id,
			started_at_ms=MIN(watch_sessions.started_at_ms, excluded.started_at_ms),
			watched_ms=?,
			last_seen_at_ms=MAX(watch_sessions.last_seen_at_ms, excluded.last_seen_at_ms),
			stopped_at_ms=CASE WHEN excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms AND excluded.last_seen_at_ms>watch_sessions.client_stop_requested_at_ms THEN excluded.stopped_at_ms WHEN excluded.stopped_at_ms>0 AND excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.last_seen_at_ms>=watch_sessions.client_stop_requested_at_ms THEN MAX(watch_sessions.stopped_at_ms, excluded.stopped_at_ms) ELSE watch_sessions.stopped_at_ms END,
			client_stop_requested_at_ms=CASE WHEN excluded.stopped_at_ms=0 AND excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms AND excluded.last_seen_at_ms>watch_sessions.client_stop_requested_at_ms THEN 0 ELSE watch_sessions.client_stop_requested_at_ms END,
			client_stop_outcome=CASE WHEN excluded.stopped_at_ms=0 AND excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms AND excluded.last_seen_at_ms>watch_sessions.client_stop_requested_at_ms THEN '' ELSE watch_sessions.client_stop_outcome END,
			position_ticks=CASE WHEN excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms OR (excluded.last_seen_at_ms=watch_sessions.last_seen_at_ms AND excluded.position_ticks>=watch_sessions.position_ticks) THEN excluded.position_ticks ELSE watch_sessions.position_ticks END,
			runtime_ticks=CASE WHEN excluded.runtime_ticks>0 AND (excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms OR watch_sessions.runtime_ticks=0 OR (excluded.last_seen_at_ms=watch_sessions.last_seen_at_ms AND excluded.position_ticks>=watch_sessions.position_ticks)) THEN excluded.runtime_ticks ELSE watch_sessions.runtime_ticks END,
			play_method=CASE WHEN excluded.play_method<>'' AND (excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms OR watch_sessions.play_method='' OR (excluded.last_seen_at_ms=watch_sessions.last_seen_at_ms AND excluded.position_ticks>=watch_sessions.position_ticks)) THEN excluded.play_method ELSE watch_sessions.play_method END,
			completed=CASE WHEN excluded.stopped_at_ms=0 AND excluded.last_seen_at_ms>watch_sessions.last_seen_at_ms AND excluded.last_seen_at_ms>watch_sessions.client_stop_requested_at_ms AND (watch_sessions.stopped_at_ms>0 OR watch_sessions.client_stop_requested_at_ms>0) THEN excluded.completed ELSE MAX(watch_sessions.completed, excluded.completed) END,
			user_name=CASE WHEN excluded.user_name<>'' AND (excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms OR watch_sessions.user_name='') THEN excluded.user_name ELSE watch_sessions.user_name END,
			user_id=CASE WHEN excluded.user_id<>'' AND (excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms OR watch_sessions.user_id='') THEN excluded.user_id ELSE watch_sessions.user_id END,
			client_name=CASE WHEN excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.client_name<>'' THEN excluded.client_name ELSE watch_sessions.client_name END,
			device_id=CASE WHEN excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.device_id<>'' THEN excluded.device_id ELSE watch_sessions.device_id END,
			device_name=CASE WHEN excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.device_name<>'' THEN excluded.device_name ELSE watch_sessions.device_name END,
			play_session_id=CASE WHEN excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.play_session_id<>'' THEN excluded.play_session_id ELSE watch_sessions.play_session_id END,
			token_ciphertext=CASE WHEN excluded.last_seen_at_ms>=watch_sessions.last_seen_at_ms AND excluded.token_ciphertext<>'' THEN excluded.token_ciphertext ELSE watch_sessions.token_ciphertext END`,
			event.SiteID, mediaItemID, event.SessionHash, startedAtMS, event.ObservedAtMS, stoppedAtMS,
			event.PositionTicks, event.RunTimeTicks, insertWatchedMS, event.PlayMethod, completed, event.UserName, event.UserID, event.ClientName, event.DeviceID, event.DeviceName, event.PlaySessionID, event.TokenCiphertext,
			updateWatchedMS)
		if err != nil {
			return 0, err
		}
		if len(cutoffs) > 0 {
			var sessionID int64
			if err := tx.QueryRow(`SELECT id FROM watch_sessions WHERE site_id=? AND session_hash=?`, event.SiteID, event.SessionHash).Scan(&sessionID); err != nil {
				return 0, err
			}
			for _, cut := range cutoffs {
				cut.beforeMS += initialWatchedMS - batchWatchedDelta
				if err := storeWatchCutoff(tx, sessionID, cut); err != nil {
					return 0, err
				}
			}
		}
		if d.watchHistoryStops != nil && d.watchHistoryStops.playbackChangesClient(event) {
			// A successful request from a different observed client/source must
			// never inherit a pending stop belonging to the previous identity.
			if _, err := tx.Exec(`UPDATE watch_sessions SET client_stop_requested_at_ms=0,client_stop_outcome='',stopped_at_ms=0
				WHERE site_id=? AND session_hash=? AND last_seen_at_ms<=?`, event.SiteID, event.SessionHash, event.ObservedAtMS); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tmdb_jobs (
			media_item_id, state, attempts, next_attempt_at_ms, lease_until_ms, last_error_code, updated_at_ms
		) VALUES (?, 'pending', 0, 0, 0, '', ?)`, mediaItemID, event.ObservedAtMS); err != nil {
			return 0, err
		}
		if metadataImproved {
			if _, err := tx.Exec(`UPDATE tmdb_jobs SET
				revision=revision+1,
				state=CASE WHEN state='running' THEN state ELSE 'pending' END,
				attempts=CASE WHEN state='running' THEN attempts ELSE 0 END,
				next_attempt_at_ms=CASE WHEN state='running' THEN next_attempt_at_ms ELSE 0 END,
				lease_until_ms=CASE WHEN state='running' THEN lease_until_ms ELSE 0 END,
				last_error_code=CASE WHEN state='running' THEN last_error_code ELSE '' END,
				updated_at_ms=?
				WHERE media_item_id=?`, event.ObservedAtMS, mediaItemID); err != nil {
				return 0, err
			}
		}
	}
	committedStops := make([]watchHistoryEvent, 0, len(stops))
	for _, event := range stops {
		resolved, updated, err := d.writeWatchHistoryStopTx(tx, event, merged)
		if err != nil {
			return 0, err
		}
		if updated {
			if err := persistWatchHistorySourceTx(tx, resolved); err != nil {
				return 0, err
			}
			committedStops = append(committedStops, resolved)
		} else {
			skipped++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if d.watchHistoryStops != nil {
		for _, event := range merged {
			if siteExists[event.SiteID] && !event.MetadataOnly {
				d.watchHistoryStops.rememberPlayback(event)
			}
		}
		for _, event := range committedStops {
			d.watchHistoryStops.committed(event)
		}
	}
	if len(merged) > 0 {
		d.notifyWatchHistoryWritten()
	}
	return skipped, nil
}

func persistWatchHistorySourceTx(tx *sql.Tx, event watchHistoryEvent) error {
	if event.SourceAddress == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO watch_history_sources (site_id, source_key, source_address)
		VALUES (?,?,?) ON CONFLICT(site_id,source_key) DO UPDATE SET source_address=excluded.source_address`,
		event.SiteID, event.SourceKey, event.SourceAddress)
	return err
}

func pruneWatchHistorySourcesTx(tx *sql.Tx) error {
	// Bound the namespaced prefix with ':' and its next byte ';' so SQLite
	// can use the existing (site_id,upstream_item_id) index for every source.
	// Keep rows whose path-target source_name is still referenced by request_logs
	// (clearing their watch-history source_address so address retention still expires).
	if _, err := tx.Exec(`UPDATE watch_history_sources SET source_address='' WHERE source_address<>'' AND source_name<>'' AND NOT EXISTS (
		SELECT 1 FROM media_items mi WHERE mi.site_id=watch_history_sources.site_id
			AND mi.upstream_item_id>=char(31)||'whs1:'||watch_history_sources.source_key||':'
			AND mi.upstream_item_id<char(31)||'whs1:'||watch_history_sources.source_key||';')
		AND EXISTS (
		SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id
			AND rl.source_key=watch_history_sources.source_key)`); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM watch_history_sources WHERE NOT EXISTS (
		SELECT 1 FROM media_items mi WHERE mi.site_id=watch_history_sources.site_id
			AND mi.upstream_item_id>=char(31)||'whs1:'||watch_history_sources.source_key||':'
			AND mi.upstream_item_id<char(31)||'whs1:'||watch_history_sources.source_key||';')
		AND (source_name='' OR NOT EXISTS (
			SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id
				AND rl.source_key=watch_history_sources.source_key))`)
	return err
}

func (d *DB) ListWatchHistory(filter WatchHistoryFilter) ([]WatchHistoryEntry, error) {
	if filter.SiteID < 0 || filter.FromMS < 0 || filter.ToMS < 0 || filter.BeforeMS < 0 || filter.BeforeID < 0 ||
		filter.FromMS > 0 && filter.ToMS > 0 && filter.FromMS > filter.ToMS {
		return nil, fmt.Errorf("invalid watch history filter")
	}
	rawMediaType := strings.TrimSpace(filter.MediaType)
	filter.MediaType = normalizeWatchHistoryMediaType(rawMediaType)
	if rawMediaType != "" && filter.MediaType == "" {
		return nil, fmt.Errorf("invalid watch history media type")
	}
	filter.Query = requestLogSafeText(filter.Query, watchHistoryMaxTitleBytes)
	if filter.Limit <= 0 {
		filter.Limit = 48
	}
	if filter.Limit > 101 {
		filter.Limit = 101
	}
	if err := d.flushDynamicObservationsIfSmall(); err != nil {
		return nil, err
	}
	d.watchHistoryWriteMu.RLock()
	defer d.watchHistoryWriteMu.RUnlock()
	conditions := []string{"1=1"}
	outerConditions := []string{"series_rank=1"}
	args := make([]any, 0, 12)
	if filter.SiteID > 0 {
		conditions = append(conditions, "ws.site_id=?")
		args = append(args, filter.SiteID)
	}
	if filter.MediaType != "" {
		conditions = append(conditions, "mi.media_type=?")
		args = append(args, filter.MediaType)
	}
	if filter.Query != "" {
		conditions = append(conditions, "(instr(lower(mi.title), lower(?))>0 OR instr(lower(mi.original_title), lower(?))>0 OR instr(lower(mi.series_name), lower(?))>0 OR instr(lower(COALESCE(NULLIF(ws.user_name, ''), su.user_name, '')), lower(?))>0 OR instr(lower(COALESCE(whs.source_name, '')), lower(?))>0 OR instr(lower(COALESCE(whs.source_address, '')), lower(?))>0 OR instr(lower(s.name), lower(?))>0 OR instr(lower(s.target_url), lower(?))>0 OR instr(lower(ws.device_name), lower(?))>0)")
		args = append(args, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query)
	}
	if _, userNorm := normalizeWatchBanUserName(filter.UserName); userNorm != "" {
		conditions = append(conditions, "lower(COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''))=?")
		args = append(args, userNorm)
	}
	if hostFilter := normalizeWatchBanBackendHost(filter.BackendHost); hostFilter != "" {
		conditions = append(conditions, "(instr(lower(COALESCE(NULLIF(whs.source_address,''), s.target_url)), ?)>0)")
		args = append(args, hostFilter)
	}
	if filter.FromMS > 0 {
		conditions = append(conditions, "ws.last_seen_at_ms>=?")
		args = append(args, filter.FromMS)
	}
	if filter.ToMS > 0 {
		conditions = append(conditions, "ws.last_seen_at_ms<=?")
		args = append(args, filter.ToMS)
	}
	if filter.BeforeMS > 0 {
		// Apply the cursor after choosing one representative per series. Applying
		// it inside the ranked source could make a completed episode reappear on a
		// later page after its preferred in-progress episode was filtered out.
		outerConditions = append(outerConditions, "(last_seen_at_ms<? OR (last_seen_at_ms=? AND history_id<?))")
		args = append(args, filter.BeforeMS, filter.BeforeMS, filter.BeforeID)
	}
	args = append(args, filter.Limit)
	// #nosec G202 -- conditions contains only fixed SQL fragments selected by
	// validated filters; every caller-supplied value remains a bound parameter.
	// Rank only the page identity and ordering fields. Large overview/cast/image
	// payloads are joined after LIMIT, while the representative and cursor keep
	// exactly the same ordering over the full filtered history.
	rows, err := d.db.Query(`WITH ranked_history AS (
		SELECT ws.id AS history_id, ws.last_seen_at_ms,
		ROW_NUMBER() OVER (
			PARTITION BY ws.site_id,
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END,
			CASE
				WHEN mi.media_type='episode' AND trim(mi.series_name)<>'' THEN 'series-name:'||lower(trim(mi.series_name))
				WHEN mi.media_type='episode' AND mi.tmdb_type='tv' AND mi.tmdb_id>0 THEN 'series-tmdb:'||CAST(mi.tmdb_id AS TEXT)
				ELSE 'media:'||CAST(mi.id AS TEXT)
			END
			ORDER BY CASE
				WHEN mi.media_type='episode' AND ws.completed=0 AND ws.runtime_ticks>0 THEN 0
				WHEN mi.media_type='episode' THEN 1
				ELSE 0
			END ASC,
				ws.last_seen_at_ms DESC, ws.id DESC
		) AS series_rank
		FROM watch_sessions ws
		JOIN media_items mi ON mi.id=ws.media_item_id
		JOIN sites s ON s.id=ws.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
		WHERE `+strings.Join(conditions, " AND ")+`
	), selected_page AS (
		SELECT history_id FROM ranked_history
		WHERE `+strings.Join(outerConditions, " AND ")+`
		ORDER BY last_seen_at_ms DESC, history_id DESC LIMIT ?
	)
	SELECT ws.id, ws.site_id, s.name, s.target_url, COALESCE(whs.source_address,''), COALESCE(whs.source_name,''), mi.id, mi.upstream_item_id, mi.media_type,
		mi.title, mi.original_title, mi.production_year, mi.series_name, mi.season_number, mi.episode_number,
		mi.tmdb_type, mi.tmdb_id, mi.overview, mi.poster_path, mi.backdrop_path, mi.release_date, mi.vote_average,
		mi.genres_json, mi.status, mi.last_air_date, mi.next_air_date, mi.next_season_number, mi.next_episode_number,
		mi.next_episode_name, mi.season_count, mi.episode_count, mi.stills_json, mi.cast_json, mi.match_status,
		ws.started_at_ms, ws.last_seen_at_ms, ws.stopped_at_ms, ws.position_ticks, ws.runtime_ticks, ws.play_method, ws.completed, ws.session_hash, ws.client_stop_requested_at_ms, ws.client_stop_outcome,
		COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''), ws.user_id, ws.client_name, ws.device_id, ws.device_name, ws.play_session_id, CASE WHEN ws.token_ciphertext<>'' THEN 1 ELSE 0 END
	FROM selected_page p JOIN watch_sessions ws ON ws.id=p.history_id
	JOIN media_items mi ON mi.id=ws.media_item_id JOIN sites s ON s.id=ws.site_id
	LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
		CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
	LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
		CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
	ORDER BY ws.last_seen_at_ms DESC, ws.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]WatchHistoryEntry, 0)
	for rows.Next() {
		var entry WatchHistoryEntry
		var siteTargetURL, castJSON, genresJSON, stillsJSON string
		var completed, tokenStored int
		if err := rows.Scan(&entry.ID, &entry.SiteID, &entry.SiteName, &siteTargetURL, &entry.SourceAddress, &entry.SourceName, &entry.MediaItemID, &entry.UpstreamItemID, &entry.MediaType,
			&entry.Title, &entry.OriginalTitle, &entry.ProductionYear, &entry.SeriesName, &entry.SeasonNumber, &entry.EpisodeNumber,
			&entry.TMDBType, &entry.TMDBID, &entry.Overview, &entry.PosterPath, &entry.BackdropPath, &entry.ReleaseDate, &entry.VoteAverage,
			&genresJSON, &entry.Status, &entry.LastAirDate, &entry.NextAirDate, &entry.NextSeasonNumber, &entry.NextEpisodeNumber,
			&entry.NextEpisodeName, &entry.SeasonCount, &entry.EpisodeCount, &stillsJSON, &castJSON, &entry.MatchStatus,
			&entry.StartedAtMS, &entry.LastSeenAtMS, &entry.StoppedAtMS, &entry.PositionTicks, &entry.RunTimeTicks, &entry.PlayMethod, &completed, &entry.sessionHash, &entry.ClientStopRequestedAtMS, &entry.ClientStopOutcome,
			&entry.UserName, &entry.UserID, &entry.ClientName, &entry.DeviceID, &entry.DeviceName, &entry.PlaySessionID, &tokenStored); err != nil {
			return nil, err
		}
		entry.SourceKey, entry.UpstreamItemID = splitWatchHistoryStoredItemID(entry.UpstreamItemID)
		rawSourceAddr := entry.SourceAddress
		entry.SourceAddress = watchHistoryDisplaySourceAddress(entry.SourceKey, entry.SourceAddress)
		if entry.SourceKey == "" {
			entry.SourceName = ""
			entry.BackendHost = normalizeWatchBanBackendHost(siteTargetURL)
		} else {
			entry.BackendHost = normalizeWatchBanBackendHost(rawSourceAddr)
			if entry.BackendHost == "" {
				entry.BackendHost = normalizeWatchBanBackendHost(siteTargetURL)
			}
			if entry.SourceName == "" {
				entry.SourceName = d.resolvePathTargetSourceName(entry.SiteID, entry.SourceKey, entry.SourceAddress)
			}
		}
		entry.IsBanned = d.isUserHostBanned(entry.UserName, entry.BackendHost)
		entry.Genres = decodeWatchHistoryGenres(genresJSON)
		entry.Stills = decodeWatchHistoryStills(stillsJSON)
		entry.Cast = decodeWatchHistoryCast(castJSON)
		entry.Completed = completed == 1
		entry.TokenStored = tokenStored == 1
		d.watchHistoryStops.overlay(&entry)
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (d *DB) ListActiveWatchHistory(filter WatchHistoryFilter) ([]WatchHistoryEntry, error) {
	return d.listActiveWatchHistoryAt(filter, time.Now())
}

func (d *DB) listActiveWatchHistoryAt(filter WatchHistoryFilter, now time.Time) ([]WatchHistoryEntry, error) {
	d.watchHistoryWriteMu.RLock()
	defer d.watchHistoryWriteMu.RUnlock()
	if filter.SiteID < 0 {
		return nil, fmt.Errorf("invalid watch history filter")
	}
	rawMediaType := strings.TrimSpace(filter.MediaType)
	filter.MediaType = normalizeWatchHistoryMediaType(rawMediaType)
	if rawMediaType != "" && filter.MediaType == "" {
		return nil, fmt.Errorf("invalid watch history media type")
	}
	filter.Query = requestLogSafeText(filter.Query, watchHistoryMaxTitleBytes)
	conditions := []string{"ws.stopped_at_ms=0", "ws.completed=0", "ws.last_seen_at_ms>=?"}
	args := []any{now.Add(-watchHistoryActiveWindow).UnixMilli()}
	if filter.SiteID > 0 {
		conditions = append(conditions, "ws.site_id=?")
		args = append(args, filter.SiteID)
	}
	if filter.MediaType != "" {
		conditions = append(conditions, "mi.media_type=?")
		args = append(args, filter.MediaType)
	}
	if filter.Query != "" {
		conditions = append(conditions, "(instr(lower(mi.title), lower(?))>0 OR instr(lower(mi.original_title), lower(?))>0 OR instr(lower(mi.series_name), lower(?))>0 OR instr(lower(COALESCE(NULLIF(ws.user_name, ''), su.user_name, '')), lower(?))>0 OR instr(lower(COALESCE(whs.source_name, '')), lower(?))>0 OR instr(lower(COALESCE(whs.source_address, '')), lower(?))>0 OR instr(lower(s.name), lower(?))>0 OR instr(lower(s.target_url), lower(?))>0 OR instr(lower(ws.device_name), lower(?))>0)")
		args = append(args, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query, filter.Query)
	}
	if _, userNorm := normalizeWatchBanUserName(filter.UserName); userNorm != "" {
		conditions = append(conditions, "lower(COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''))=?")
		args = append(args, userNorm)
	}
	if hostFilter := normalizeWatchBanBackendHost(filter.BackendHost); hostFilter != "" {
		conditions = append(conditions, "(instr(lower(COALESCE(NULLIF(whs.source_address,''), s.target_url)), ?)>0)")
		args = append(args, hostFilter)
	}
	// Read a bounded superset so pending stops can be overlaid immediately and
	// a denied result can restore activity before its asynchronous write lands.
	args = append(args, watchHistoryGlobalRowLimit)
	// #nosec G202 -- conditions contains only fixed SQL fragments selected by
	// validated filters; every caller-supplied value remains a bound parameter.
	rows, err := d.db.Query(`SELECT ws.id, ws.site_id, s.name, s.target_url, COALESCE(whs.source_address,''), COALESCE(whs.source_name,''), mi.id, mi.upstream_item_id, mi.media_type,
		mi.title, mi.original_title, mi.production_year, mi.series_name, mi.season_number, mi.episode_number,
		mi.tmdb_type, mi.tmdb_id, mi.overview, mi.poster_path, mi.backdrop_path, mi.release_date, mi.vote_average,
		mi.genres_json, mi.status, mi.last_air_date, mi.next_air_date, mi.next_season_number, mi.next_episode_number,
		mi.next_episode_name, mi.season_count, mi.episode_count, mi.stills_json, mi.cast_json, mi.match_status,
		ws.started_at_ms, ws.last_seen_at_ms, ws.stopped_at_ms, ws.position_ticks, ws.runtime_ticks, ws.play_method, ws.completed, ws.session_hash, ws.client_stop_requested_at_ms, ws.client_stop_outcome,
		COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''), ws.user_id, ws.client_name, ws.device_id, ws.device_name, ws.play_session_id, CASE WHEN ws.token_ciphertext<>'' THEN 1 ELSE 0 END
		FROM watch_sessions ws
		JOIN media_items mi ON mi.id=ws.media_item_id
		JOIN sites s ON s.id=ws.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY ws.last_seen_at_ms DESC, ws.id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]WatchHistoryEntry, 0)
	for rows.Next() {
		var entry WatchHistoryEntry
		var siteTargetURL, castJSON, genresJSON, stillsJSON string
		var completed, tokenStored int
		if err := rows.Scan(&entry.ID, &entry.SiteID, &entry.SiteName, &siteTargetURL, &entry.SourceAddress, &entry.SourceName, &entry.MediaItemID, &entry.UpstreamItemID, &entry.MediaType,
			&entry.Title, &entry.OriginalTitle, &entry.ProductionYear, &entry.SeriesName, &entry.SeasonNumber, &entry.EpisodeNumber,
			&entry.TMDBType, &entry.TMDBID, &entry.Overview, &entry.PosterPath, &entry.BackdropPath, &entry.ReleaseDate, &entry.VoteAverage,
			&genresJSON, &entry.Status, &entry.LastAirDate, &entry.NextAirDate, &entry.NextSeasonNumber, &entry.NextEpisodeNumber,
			&entry.NextEpisodeName, &entry.SeasonCount, &entry.EpisodeCount, &stillsJSON, &castJSON, &entry.MatchStatus,
			&entry.StartedAtMS, &entry.LastSeenAtMS, &entry.StoppedAtMS, &entry.PositionTicks, &entry.RunTimeTicks, &entry.PlayMethod, &completed, &entry.sessionHash, &entry.ClientStopRequestedAtMS, &entry.ClientStopOutcome,
			&entry.UserName, &entry.UserID, &entry.ClientName, &entry.DeviceID, &entry.DeviceName, &entry.PlaySessionID, &tokenStored); err != nil {
			return nil, err
		}
		entry.SourceKey, entry.UpstreamItemID = splitWatchHistoryStoredItemID(entry.UpstreamItemID)
		rawSourceAddr := entry.SourceAddress
		entry.SourceAddress = watchHistoryDisplaySourceAddress(entry.SourceKey, entry.SourceAddress)
		if entry.SourceKey == "" {
			entry.SourceName = ""
			entry.BackendHost = normalizeWatchBanBackendHost(siteTargetURL)
		} else {
			entry.BackendHost = normalizeWatchBanBackendHost(rawSourceAddr)
			if entry.BackendHost == "" {
				entry.BackendHost = normalizeWatchBanBackendHost(siteTargetURL)
			}
			if entry.SourceName == "" {
				entry.SourceName = d.resolvePathTargetSourceName(entry.SiteID, entry.SourceKey, entry.SourceAddress)
			}
		}
		entry.IsBanned = d.isUserHostBanned(entry.UserName, entry.BackendHost)
		entry.Completed = completed == 1
		entry.TokenStored = tokenStored == 1
		d.watchHistoryStops.overlay(&entry)
		if watchHistoryEntryHasStopIntent(entry) {
			continue
		}
		entry.Genres = decodeWatchHistoryGenres(genresJSON)
		entry.Stills = decodeWatchHistoryStills(stillsJSON)
		entry.Cast = decodeWatchHistoryCast(castJSON)
		entries = append(entries, entry)
		if len(entries) == watchHistoryActiveLimit {
			break
		}
	}
	return entries, rows.Err()
}

func (d *DB) ClearWatchHistory(siteID int64) error {
	if siteID < 0 {
		return fmt.Errorf("invalid site id")
	}
	return d.sendDynamicObservationControl(dynamicObservationCommandWatchHistoryClear, siteID)
}

func (d *DB) DeleteWatchHistory(historyID int64) error {
	if historyID <= 0 {
		return fmt.Errorf("invalid watch history id")
	}
	return d.sendDynamicObservationHistoryDelete(historyID)
}

func (d *DB) clearWatchHistoryRows(siteID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if siteID > 0 {
		// The inbox is a second durable event channel. Clear it in the same
		// transaction so an event queued before this command cannot recreate
		// history after the API reports success.
		if _, err := tx.Exec("DELETE FROM watch_history_inbox WHERE site_id=?", siteID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM tmdb_jobs WHERE media_item_id IN (SELECT id FROM media_items WHERE site_id=?)", siteID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM watch_sessions WHERE site_id=?", siteID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM media_items WHERE site_id=?", siteID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE watch_history_sources SET source_address='' WHERE site_id=? AND source_name<>'' AND EXISTS (
			SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id AND rl.source_key=watch_history_sources.source_key
		)`, siteID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM watch_history_sources WHERE site_id=? AND (source_name='' OR NOT EXISTS (
			SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id AND rl.source_key=watch_history_sources.source_key
		))`, siteID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM tmdb_cache WHERE NOT EXISTS (
			SELECT 1 FROM media_items mi WHERE mi.tmdb_type=tmdb_cache.tmdb_type AND mi.tmdb_id=tmdb_cache.tmdb_id
		)`); err != nil {
			return err
		}
		if err := pruneOrphanedSiteUserIdentitiesTx(tx, siteID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec("DELETE FROM watch_history_inbox"); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM tmdb_jobs"); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM watch_sessions"); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM media_items"); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE watch_history_sources SET source_address='' WHERE source_name<>'' AND EXISTS (
			SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id AND rl.source_key=watch_history_sources.source_key
		)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM watch_history_sources WHERE source_name='' OR NOT EXISTS (
			SELECT 1 FROM request_logs rl WHERE rl.site_id=watch_history_sources.site_id AND rl.source_key=watch_history_sources.source_key
		)`); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM tmdb_cache"); err != nil {
			return err
		}
		if err := pruneOrphanedSiteUserIdentitiesTx(tx, 0); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func pruneOrphanedSiteUserIdentitiesTx(tx *sql.Tx, siteID int64) error {
	if tx == nil {
		return nil
	}
	const orphanCondition = `NOT EXISTS (
		SELECT 1 FROM watch_sessions ws WHERE ws.site_id=site_user_identities.site_id
			AND CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END=site_user_identities.user_id
	) AND NOT EXISTS (
		SELECT 1 FROM request_logs rl WHERE rl.site_id=site_user_identities.site_id
			AND rl.source_key=site_user_identities.source_key AND rl.user_id=site_user_identities.user_id
	)`
	if siteID > 0 {
		_, err := tx.Exec(`DELETE FROM site_user_identities WHERE site_id=? AND `+orphanCondition, siteID)
		return err
	}
	_, err := tx.Exec(`DELETE FROM site_user_identities WHERE ` + orphanCondition)
	return err
}

func (d *DB) deleteWatchHistoryRow(historyID int64) error {
	if historyID <= 0 {
		return fmt.Errorf("invalid watch history id")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var mediaItemID, siteID int64
	var sessionHash string
	if err := tx.QueryRow("SELECT media_item_id,site_id,session_hash FROM watch_sessions WHERE id=?", historyID).Scan(&mediaItemID, &siteID, &sessionHash); errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM watch_history_inbox WHERE site_id=? AND session_hash=?", siteID, sessionHash); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM watch_sessions WHERE id=?", historyID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tmdb_jobs WHERE media_item_id=? AND NOT EXISTS (SELECT 1 FROM watch_sessions WHERE media_item_id=?)", mediaItemID, mediaItemID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM media_items WHERE id=? AND NOT EXISTS (SELECT 1 FROM watch_sessions WHERE media_item_id=?)", mediaItemID, mediaItemID); err != nil {
		return err
	}
	if err := pruneWatchHistorySourcesTx(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tmdb_cache WHERE NOT EXISTS (
		SELECT 1 FROM media_items mi WHERE mi.tmdb_type=tmdb_cache.tmdb_type AND mi.tmdb_id=tmdb_cache.tmdb_id
	)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) pruneWatchHistory() error {
	var retentionDays int
	if err := d.db.QueryRow("SELECT history_retention_days FROM tmdb_settings WHERE id=1").Scan(&retentionDays); err != nil {
		return err
	}
	now := time.Now()
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if retentionDays > 0 {
		cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixMilli()
		if _, err := tx.Exec("DELETE FROM watch_sessions WHERE last_seen_at_ms<?", cutoff); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM watch_sessions WHERE id IN (
		SELECT id FROM watch_sessions ORDER BY last_seen_at_ms DESC, id DESC LIMIT -1 OFFSET ?
	)`, watchHistoryGlobalRowLimit); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tmdb_jobs WHERE media_item_id IN (SELECT mi.id FROM media_items mi LEFT JOIN watch_sessions ws ON ws.media_item_id=mi.id WHERE ws.id IS NULL)"); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM media_items WHERE NOT EXISTS (SELECT 1 FROM watch_sessions ws WHERE ws.media_item_id=media_items.id)"); err != nil {
		return err
	}
	if err := pruneWatchHistorySourcesTx(tx); err != nil {
		return err
	}
	metadataCutoffMS := now.Add(-tmdbCacheLifetime).UnixMilli()
	if _, err := tx.Exec(`UPDATE tmdb_jobs SET state='pending', attempts=0, next_attempt_at_ms=0,
		lease_until_ms=0, last_error_code='', revision=revision+1, updated_at_ms=?
		WHERE media_item_id IN (
			SELECT id FROM media_items WHERE metadata_updated_at_ms>0 AND metadata_updated_at_ms<?
		)`, now.UnixMilli(), metadataCutoffMS); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE media_items SET overview='', poster_path='', details_version=0, backdrop_path='', release_date='', vote_average=0,
		genres_json='[]', status='', last_air_date='', next_air_date='', next_season_number=-1, next_episode_number=-1,
		next_episode_name='', season_count=0, episode_count=0, stills_json='[]', cast_json='[]', match_status='pending',
		metadata_updated_at_ms=0 WHERE metadata_updated_at_ms>0 AND metadata_updated_at_ms<?`, metadataCutoffMS); err != nil {
		return err
	}
	// TMDB cache follows the history lifecycle: expired entries and entries
	// no longer referenced by retained history are removed during the same
	// retention pass. Active history keeps its metadata available even when
	// the cache entry itself is older than the retention window.
	if _, err := tx.Exec(`DELETE FROM tmdb_cache WHERE
		(expires_at_ms>0 AND expires_at_ms<?) OR NOT EXISTS (
		SELECT 1 FROM media_items mi WHERE mi.tmdb_type=tmdb_cache.tmdb_type AND mi.tmdb_id=tmdb_cache.tmdb_id
		)`, now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
