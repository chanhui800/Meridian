package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	tmdbWorkerInterval = 15 * time.Second
	tmdbJobLease       = 2 * time.Minute
	tmdbJobsPerWake    = 10
	// Gallery changes use the existing payload version and a bounded background
	// refresh. The last incompatible storage update remains at version 2 so an
	// upgrade keeps usable copied metadata until replacement details succeed.
	tmdbDetailsSchemaResetVersion = 2
	tmdbDetailsVersion            = 3
	tmdbDetailsRefreshScanLimit   = 50
	tmdbCastJSONMaxBytes          = 16 << 10
	tmdbGenresJSONMaxBytes        = 4 << 10
	tmdbStillsJSONMaxBytes        = 16 << 10
	tmdbImageCacheMaxEntries      = 256
	tmdbImageCacheMaxBytes        = 32 << 20
	tmdbImageCacheTTL             = 6 * time.Hour
)

type tmdbCachedImage struct {
	data        []byte
	contentType string
	storedAt    time.Time
	lastUsed    time.Time
}

type tmdbImageResult struct {
	data        []byte
	contentType string
}

func marshalTMDBCast(value []tmdbCastMember) string {
	data, err := json.Marshal(normalizeTMDBCast(value))
	if err != nil || len(data) > tmdbCastJSONMaxBytes {
		return "[]"
	}
	return string(data)
}

func marshalTMDBStrings(value []string, maxBytes int) string {
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxBytes {
		return "[]"
	}
	return string(data)
}

func decodeTMDBStrings(value string, maxBytes int, maxItems int, normalize func(string) string) []string {
	if len(value) == 0 || len(value) > maxBytes || maxItems <= 0 {
		return []string{}
	}
	var raw []string
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return []string{}
	}
	result := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, maxItems)
	for _, value := range raw {
		value = normalize(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) >= maxItems {
			break
		}
	}
	return result
}

func normalizeTMDBStoredDate(value string) string {
	if len(value) > 32 {
		return ""
	}
	return strings.TrimSpace(value)
}

func normalizeTMDBStoredStatus(value string) string {
	return requestLogSafeText(value, 128)
}

type tmdbService struct {
	db     *DB
	client *tmdbClient
	wake   chan struct{}

	detailsRefreshMu       sync.Mutex
	detailsRefreshCursor   int64
	detailsRefreshComplete bool
	credentialCheckClock   atomic.Int64

	imageCacheMu    sync.Mutex
	imageCache      map[string]*tmdbCachedImage
	imageCacheBytes int64
	imageCacheGen   uint64
	imageFetchGroup singleflight.Group
}

func newTMDBService(db *DB, client *tmdbClient) *tmdbService {
	if client == nil {
		client = newTMDBClient(nil)
	}
	return &tmdbService{
		db:         db,
		client:     client,
		wake:       make(chan struct{}, 1),
		imageCache: make(map[string]*tmdbCachedImage),
	}
}

func (s *tmdbService) clearImageCache() {
	if s == nil {
		return
	}
	s.imageCacheMu.Lock()
	s.imageCache = make(map[string]*tmdbCachedImage)
	s.imageCacheBytes = 0
	s.imageCacheGen++
	s.imageCacheMu.Unlock()
}

func (s *tmdbService) currentImageCacheGen() uint64 {
	if s == nil {
		return 0
	}
	s.imageCacheMu.Lock()
	gen := s.imageCacheGen
	s.imageCacheMu.Unlock()
	return gen
}

func (s *tmdbService) getCachedImage(key string, now time.Time) ([]byte, string, bool) {
	if s == nil || key == "" {
		return nil, "", false
	}
	s.imageCacheMu.Lock()
	defer s.imageCacheMu.Unlock()
	entry, ok := s.imageCache[key]
	if !ok {
		return nil, "", false
	}
	if now.Sub(entry.storedAt) > tmdbImageCacheTTL {
		s.imageCacheBytes -= int64(len(entry.data))
		delete(s.imageCache, key)
		return nil, "", false
	}
	entry.lastUsed = now
	return entry.data, entry.contentType, true
}

func (s *tmdbService) putCachedImage(key string, data []byte, contentType string, now time.Time) {
	s.putCachedImageForGen(key, data, contentType, now, s.currentImageCacheGen())
}

func (s *tmdbService) putCachedImageForGen(key string, data []byte, contentType string, now time.Time, expectedGen uint64) {
	if s == nil || key == "" || len(data) == 0 || int64(len(data)) > tmdbImageCacheMaxBytes/2 {
		return
	}
	s.imageCacheMu.Lock()
	defer s.imageCacheMu.Unlock()
	if s.imageCacheGen != expectedGen {
		return
	}
	if s.imageCache == nil {
		s.imageCache = make(map[string]*tmdbCachedImage)
	}
	if existing, ok := s.imageCache[key]; ok {
		s.imageCacheBytes -= int64(len(existing.data))
		delete(s.imageCache, key)
	}
	for k, entry := range s.imageCache {
		if now.Sub(entry.storedAt) > tmdbImageCacheTTL {
			s.imageCacheBytes -= int64(len(entry.data))
			delete(s.imageCache, k)
		}
	}
	for len(s.imageCache) >= tmdbImageCacheMaxEntries || s.imageCacheBytes+int64(len(data)) > tmdbImageCacheMaxBytes {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range s.imageCache {
			if oldestKey == "" || entry.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, entry.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		s.imageCacheBytes -= int64(len(s.imageCache[oldestKey].data))
		delete(s.imageCache, oldestKey)
	}
	s.imageCache[key] = &tmdbCachedImage{data: data, contentType: contentType, storedAt: now, lastUsed: now}
	s.imageCacheBytes += int64(len(data))
}

func (s *tmdbService) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Credential feedback is ordered by request start, including starts within
// one millisecond or after a backwards wall-clock correction. This clock is
// independent of job leases and media/playback observation timestamps.
func (s *tmdbService) credentialCheckStartedAtMS(nowMS, storedMS int64) int64 {
	for {
		previous := s.credentialCheckClock.Load()
		started := max(nowMS, storedMS, previous)
		if started < math.MaxInt64 {
			started++
		}
		if s.credentialCheckClock.CompareAndSwap(previous, started) {
			return started
		}
	}
}

func (s *tmdbService) Run(ctx context.Context) {
	if s == nil || s.db == nil || s.client == nil {
		return
	}
	ticker := time.NewTicker(tmdbWorkerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
		if ctx.Err() != nil {
			return
		}
		if stored, err := s.db.tmdbSettings(); err == nil && stored.Enabled && stored.TokenCiphertext != "" && stored.CredentialState != tmdbCredentialInvalid {
			if _, err := s.refreshLegacyDetails(time.Now().UnixMilli()); err != nil {
				log.Printf("[tmdb] queue detail refresh failed: %v", err)
			}
		}
		for i := 0; i < tmdbJobsPerWake; i++ {
			processed, err := s.runOne(ctx, time.Now())
			if err != nil {
				// runOne records retry state for claimable jobs. Keep the worker
				// alive so one transient database/network error cannot stop all
				// subsequent metadata processing.
				log.Printf("[tmdb] worker error: %v", err)
			}
			if !processed {
				break
			}
		}
	}
}

// refreshLegacyDetails walks the primary-key index once per process, reading at
// most 50 items and queuing at most the worker's 10 jobs per wake. It preserves
// copied details and cache rows; the worker replaces them only after success.
func (s *tmdbService) refreshLegacyDetails(nowMS int64) (int, error) {
	if s == nil || s.db == nil || s.db.db == nil {
		return 0, nil
	}
	s.detailsRefreshMu.Lock()
	defer s.detailsRefreshMu.Unlock()
	if s.detailsRefreshComplete {
		return 0, nil
	}
	tx, err := s.db.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT m.id, m.details_version, m.metadata_updated_at_ms, m.media_type,
		m.tmdb_type, m.tmdb_id, m.match_status, COALESCE(j.state,''), COALESCE(j.last_error_code,'')
		FROM media_items m LEFT JOIN tmdb_jobs j ON j.media_item_id=m.id
		WHERE m.id>? ORDER BY m.id LIMIT ?`, s.detailsRefreshCursor, tmdbDetailsRefreshScanLimit)
	if err != nil {
		return 0, err
	}
	type refreshCandidate struct {
		id, updatedMS, tmdbID                    int64
		version                                  int
		mediaType, tmdbType, method, state, code string
	}
	candidates := make([]refreshCandidate, 0, tmdbDetailsRefreshScanLimit)
	for rows.Next() {
		var item refreshCandidate
		if err := rows.Scan(&item.id, &item.version, &item.updatedMS, &item.mediaType, &item.tmdbType, &item.tmdbID, &item.method, &item.state, &item.code); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	cursor := s.detailsRefreshCursor
	queued, scanned := 0, 0
	for _, item := range candidates {
		cursor = item.id
		scanned++
		matched := item.method == "tmdb_id" || item.method == "imdb_id" || item.method == "tvdb_id" ||
			item.method == "title" || item.method == "cache"
		if item.version >= tmdbDetailsVersion || item.updatedMS <= 0 || item.tmdbID <= 0 || tmdbTypeForMedia(item.mediaType) == "" ||
			(item.tmdbType != "movie" && item.tmdbType != "tv") || !matched || (item.state != "" && item.state != "done") || item.code != "" {
			continue
		}
		result, err := tx.Exec(`INSERT INTO tmdb_jobs
			(media_item_id, state, attempts, next_attempt_at_ms, lease_until_ms, last_error_code, revision, updated_at_ms)
			VALUES (?, 'pending', 0, 0, 0, '', 0, ?)
			ON CONFLICT(media_item_id) DO UPDATE SET state='pending', attempts=0, next_attempt_at_ms=0,
			lease_until_ms=0, last_error_code='', revision=tmdb_jobs.revision+1, updated_at_ms=excluded.updated_at_ms
			WHERE tmdb_jobs.state='done' AND tmdb_jobs.last_error_code=''`, item.id, nowMS)
		if err != nil {
			return 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		queued += int(changed)
		if queued >= tmdbJobsPerWake {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.detailsRefreshCursor = cursor
	s.detailsRefreshComplete = len(candidates) < tmdbDetailsRefreshScanLimit && scanned == len(candidates)
	return queued, nil
}

func tmdbRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 8 {
		attempts = 8
	}
	delay := time.Minute * time.Duration(1<<uint(attempts-1))
	if delay > 6*time.Hour {
		return 6 * time.Hour
	}
	return delay
}

func (s *tmdbService) runOne(ctx context.Context, now time.Time) (bool, error) {
	stored, err := s.db.tmdbSettings()
	if err != nil || !stored.Enabled || stored.TokenCiphertext == "" || stored.CredentialState == tmdbCredentialInvalid {
		return false, err
	}
	testedAtMS := s.credentialCheckStartedAtMS(now.UnixMilli(), stored.LastTestedAtMS)
	token, err := decryptTMDBReadToken(stored.TokenCiphertext)
	if err != nil {
		if markErr := s.db.markTMDBCredentialResultForToken(stored.TokenCiphertext, tmdbCredentialInvalid, "decrypt", testedAtMS); markErr != nil {
			log.Printf("[tmdb] persist credential-invalid state failed: %v", markErr)
		}
		return false, err
	}
	job, found, err := s.db.claimTMDBJob(now.UnixMilli())
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if cached, ok, cacheErr := s.db.cachedTMDBMetadata(job, stored.Language, now.UnixMilli()); cacheErr == nil && ok {
		return true, s.db.completeTMDBJob(job.ID, job.JobRevision, cached, stored.Language, now.UnixMilli())
	}
	metadata, lookupErr := s.client.lookupMedia(ctx, token, stored.Language, job)
	if lookupErr == nil {
		completeErr := s.db.completeTMDBJob(job.ID, job.JobRevision, metadata, stored.Language, now.UnixMilli())
		if completeErr == nil {
			if markErr := s.db.markTMDBCredentialResultForToken(stored.TokenCiphertext, tmdbCredentialReady, "", testedAtMS); markErr != nil {
				log.Printf("[tmdb] persist credential-ready state failed: %v", markErr)
			}
			return true, nil
		}
		return true, completeErr
	}
	var apiErr *tmdbAPIError
	if !errors.As(lookupErr, &apiErr) {
		attempts := jobAttempts(job.ID, s.db)
		return true, s.db.retryTMDBJob(job.ID, job.JobRevision, "network", now.Add(tmdbRetryDelay(attempts)).UnixMilli())
	}
	switch apiErr.Code {
	case "auth":
		_ = s.db.markTMDBCredentialResultForToken(stored.TokenCiphertext, tmdbCredentialInvalid, "auth", testedAtMS)
		return true, s.db.retryTMDBJob(job.ID, job.JobRevision, "auth", now.Add(6*time.Hour).UnixMilli())
	case "no_confident_match", "insufficient_metadata", "unsupported_media_type", "client_error", "redirect":
		return true, s.db.finishTMDBJobWithoutMatch(job.ID, job.JobRevision, apiErr.Code, now.UnixMilli())
	default:
		wait := apiErr.RetryAfter
		attempts := jobAttempts(job.ID, s.db)
		if wait <= 0 {
			wait = tmdbRetryDelay(attempts)
		}
		return true, s.db.retryTMDBJob(job.ID, job.JobRevision, apiErr.Code, now.Add(wait).UnixMilli())
	}
}

func (d *DB) cachedTMDBMetadata(item tmdbLookupMedia, language string, nowMS int64) (tmdbMetadata, bool, error) {
	tmdbType := tmdbTypeForMedia(item.MediaType)
	if item.TMDBType == "movie" || item.TMDBType == "tv" {
		tmdbType = item.TMDBType
	}
	isEpisode := strings.EqualFold(strings.TrimSpace(item.MediaType), "episode")
	resolvedTMDBID := item.TMDBID
	// An episode row with tmdb_type='tv' and tmdb_id>0 carries a verified
	// series ID (resolved via parent SeriesId or a prior lookup). Legacy
	// episode rows without tmdb_type='tv' must not trust a raw episode ID.
	if isEpisode && item.TMDBType != "tv" {
		resolvedTMDBID = 0
	}
	// Reuse an already-resolved series TMDB ID across sibling episodes of the
	// same show (scoped to the same site and generic source) so binge-watching
	// episodes 2..N hits tmdb_cache immediately with zero redundant API calls.
	if isEpisode && resolvedTMDBID <= 0 && item.SiteID > 0 && strings.TrimSpace(item.SeriesName) != "" {
		sourceKey, _ := splitWatchHistoryStoredItemID(item.UpstreamItemID)
		var siblingTMDBID int64
		var err error
		if sourceKey != "" {
			prefix := watchHistorySourceItemPrefix + sourceKey + ":"
			upper := watchHistorySourceItemPrefix + sourceKey + ";"
			err = d.db.QueryRow(`SELECT tmdb_id FROM media_items
				WHERE site_id=? AND upstream_item_id>=? AND upstream_item_id<? AND media_type='episode'
				AND lower(trim(series_name))=lower(trim(?)) AND tmdb_type='tv' AND tmdb_id>0 AND details_version>=?
				ORDER BY metadata_updated_at_ms DESC LIMIT 1`,
				item.SiteID, prefix, upper, item.SeriesName, tmdbDetailsVersion).Scan(&siblingTMDBID)
		} else {
			err = d.db.QueryRow(`SELECT tmdb_id FROM media_items
				WHERE site_id=? AND substr(upstream_item_id,1,6)<>char(31)||'whs1:' AND media_type='episode'
				AND lower(trim(series_name))=lower(trim(?)) AND tmdb_type='tv' AND tmdb_id>0 AND details_version>=?
				ORDER BY metadata_updated_at_ms DESC LIMIT 1`,
				item.SiteID, item.SeriesName, tmdbDetailsVersion).Scan(&siblingTMDBID)
		}
		if err == nil && siblingTMDBID > 0 {
			resolvedTMDBID = siblingTMDBID
			tmdbType = "tv"
		}
	}
	if resolvedTMDBID <= 0 || tmdbType == "" {
		return tmdbMetadata{}, false, nil
	}
	var metadata tmdbMetadata
	metadata.TMDBType = tmdbType
	metadata.TMDBID = resolvedTMDBID
	var castJSON, genresJSON, stillsJSON string
	var detailsVersion int
	err := d.db.QueryRow(`SELECT title, original_title, overview, release_year, release_date, poster_path, backdrop_path,
		vote_average, genres_json, status, last_air_date, next_air_date, next_season_number, next_episode_number,
		next_episode_name, season_count, episode_count, stills_json, cast_json, details_version
		FROM tmdb_cache WHERE tmdb_type=? AND tmdb_id=? AND language=? AND expires_at_ms>?`, tmdbType, resolvedTMDBID, language, nowMS).Scan(
		&metadata.Title, &metadata.OriginalTitle, &metadata.Overview, &metadata.ReleaseYear, &metadata.ReleaseDate,
		&metadata.PosterPath, &metadata.BackdropPath, &metadata.VoteAverage, &genresJSON, &metadata.Status,
		&metadata.LastAirDate, &metadata.NextAirDate, &metadata.NextSeasonNumber, &metadata.NextEpisodeNumber,
		&metadata.NextEpisodeName, &metadata.SeasonCount, &metadata.EpisodeCount, &stillsJSON, &castJSON, &detailsVersion,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return tmdbMetadata{}, false, nil
	}
	if err != nil {
		return tmdbMetadata{}, false, err
	}
	if detailsVersion < tmdbDetailsVersion {
		return tmdbMetadata{}, false, nil
	}
	metadata.MatchMethod = "cache"
	metadata.Genres = decodeTMDBStrings(genresJSON, tmdbGenresJSONMaxBytes, 8, func(value string) string { return requestLogSafeText(value, 128) })
	metadata.Stills = decodeTMDBStrings(stillsJSON, tmdbStillsJSONMaxBytes, 12, func(value string) string {
		value = strings.TrimSpace(value)
		if !validTMDBImagePath(value) {
			return ""
		}
		return value
	})
	metadata.Cast = decodeTMDBCast(castJSON)
	return metadata, true, nil
}

func decodeTMDBCast(value string) []tmdbCastMember {
	if len(value) == 0 || len(value) > tmdbCastJSONMaxBytes {
		return []tmdbCastMember{}
	}
	var cast []tmdbCastMember
	if err := json.Unmarshal([]byte(value), &cast); err != nil {
		return []tmdbCastMember{}
	}
	return normalizeTMDBCast(cast)
}

func jobAttempts(mediaItemID int64, db *DB) int {
	if db == nil {
		return 1
	}
	var attempts int
	if err := db.db.QueryRow("SELECT attempts FROM tmdb_jobs WHERE media_item_id=?", mediaItemID).Scan(&attempts); err != nil || attempts < 1 {
		return 1
	}
	return attempts
}

func (d *DB) claimTMDBJob(nowMS int64) (tmdbLookupMedia, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return tmdbLookupMedia{}, false, err
	}
	defer tx.Rollback()
	var item tmdbLookupMedia
	err = tx.QueryRow(`SELECT m.id, m.site_id, m.upstream_item_id, j.revision, m.details_version, m.media_type, m.title, m.original_title, m.production_year,
		m.series_name, m.season_number, m.episode_number, m.tmdb_type, m.tmdb_id, m.imdb_id, m.tvdb_id
		FROM tmdb_jobs j JOIN media_items m ON m.id=j.media_item_id
		WHERE j.state IN ('pending','retry','running') AND j.next_attempt_at_ms<=? AND j.lease_until_ms<=?
		ORDER BY j.next_attempt_at_ms, j.media_item_id LIMIT 1`, nowMS, nowMS).Scan(
		&item.ID, &item.SiteID, &item.UpstreamItemID, &item.JobRevision, &item.DetailsVersion, &item.MediaType, &item.Title, &item.OriginalTitle, &item.ProductionYear,
		&item.SeriesName, &item.SeasonNumber, &item.EpisodeNumber, &item.TMDBType, &item.TMDBID, &item.IMDBID, &item.TVDBID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return tmdbLookupMedia{}, false, nil
	}
	if err != nil {
		return tmdbLookupMedia{}, false, err
	}
	result, err := tx.Exec(`UPDATE tmdb_jobs SET state='running', attempts=attempts+1, lease_until_ms=?, updated_at_ms=?
		WHERE media_item_id=? AND next_attempt_at_ms<=? AND lease_until_ms<=?`, nowMS+tmdbJobLease.Milliseconds(), nowMS, item.ID, nowMS, nowMS)
	if err != nil {
		return tmdbLookupMedia{}, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return tmdbLookupMedia{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return tmdbLookupMedia{}, false, err
	}
	return item, true, nil
}

func prepareTMDBJobResult(tx *sql.Tx, mediaItemID, expectedRevision, nowMS int64) (bool, error) {
	var state string
	var currentRevision int64
	if err := tx.QueryRow("SELECT state, revision FROM tmdb_jobs WHERE media_item_id=?", mediaItemID).Scan(&state, &currentRevision); err != nil {
		return false, err
	}
	if state == "running" && currentRevision == expectedRevision {
		return true, nil
	}
	if currentRevision != expectedRevision {
		if _, err := tx.Exec(`UPDATE tmdb_jobs SET state='pending', attempts=0, next_attempt_at_ms=0,
			lease_until_ms=0, last_error_code='', updated_at_ms=? WHERE media_item_id=?`, nowMS, mediaItemID); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (d *DB) completeTMDBJob(mediaItemID, expectedRevision int64, metadata tmdbMetadata, language string, nowMS int64) error {
	if mediaItemID <= 0 || metadata.TMDBID <= 0 || (metadata.TMDBType != "movie" && metadata.TMDBType != "tv") {
		return fmt.Errorf("invalid TMDB metadata")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := prepareTMDBJobResult(tx, mediaItemID, expectedRevision, nowMS)
	if err != nil {
		return err
	}
	if !current {
		return tx.Commit()
	}
	castJSON := marshalTMDBCast(metadata.Cast)
	genresJSON := marshalTMDBStrings(metadata.Genres, tmdbGenresJSONMaxBytes)
	stillsJSON := marshalTMDBStrings(normalizeTMDBStillPaths(metadata.Stills), tmdbStillsJSONMaxBytes)
	if _, err := tx.Exec(`INSERT INTO tmdb_cache
		(tmdb_type, tmdb_id, language, title, original_title, overview, release_year, release_date, poster_path, backdrop_path,
		 vote_average, genres_json, status, last_air_date, next_air_date, next_season_number, next_episode_number,
		 next_episode_name, season_count, episode_count, stills_json, cast_json, details_version, updated_at_ms, expires_at_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tmdb_type,tmdb_id,language) DO UPDATE SET title=excluded.title, original_title=excluded.original_title,
		overview=excluded.overview, release_year=excluded.release_year, release_date=excluded.release_date,
		poster_path=excluded.poster_path, backdrop_path=excluded.backdrop_path, vote_average=excluded.vote_average,
		genres_json=excluded.genres_json, status=excluded.status, last_air_date=excluded.last_air_date, next_air_date=excluded.next_air_date,
		next_season_number=excluded.next_season_number, next_episode_number=excluded.next_episode_number, next_episode_name=excluded.next_episode_name,
		season_count=excluded.season_count, episode_count=excluded.episode_count, stills_json=excluded.stills_json, cast_json=excluded.cast_json,
		details_version=excluded.details_version,
		updated_at_ms=excluded.updated_at_ms, expires_at_ms=excluded.expires_at_ms`,
		metadata.TMDBType, metadata.TMDBID, language, metadata.Title, metadata.OriginalTitle, metadata.Overview,
		metadata.ReleaseYear, normalizeTMDBStoredDate(metadata.ReleaseDate), metadata.PosterPath, metadata.BackdropPath,
		metadata.VoteAverage, genresJSON, normalizeTMDBStoredStatus(metadata.Status), normalizeTMDBStoredDate(metadata.LastAirDate),
		normalizeTMDBStoredDate(metadata.NextAirDate), metadata.NextSeasonNumber, metadata.NextEpisodeNumber,
		normalizeTMDBStoredStatus(metadata.NextEpisodeName), metadata.SeasonCount, metadata.EpisodeCount, stillsJSON, castJSON, tmdbDetailsVersion,
		nowMS, nowMS+tmdbCacheLifetime.Milliseconds()); err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE media_items SET tmdb_type=?, tmdb_id=?,
		title=CASE WHEN media_type<>'episode' AND title='' AND ?<>'' THEN ? ELSE title END,
		original_title=CASE WHEN media_type<>'episode' AND original_title='' AND ?<>'' THEN ? ELSE original_title END,
		series_name=CASE WHEN media_type='episode' AND series_name='' AND ?<>'' THEN ? ELSE series_name END,
		overview=?, poster_path=?, cast_json=?, details_version=?, backdrop_path=?, release_date=?, vote_average=?, genres_json=?, status=?,
		last_air_date=?, next_air_date=?, next_season_number=?, next_episode_number=?, next_episode_name=?, season_count=?, episode_count=?, stills_json=?,
		match_status=?, metadata_updated_at_ms=?, updated_at_ms=MAX(updated_at_ms,?) WHERE id=?`,
		metadata.TMDBType, metadata.TMDBID,
		metadata.Title, metadata.Title, metadata.OriginalTitle, metadata.OriginalTitle,
		metadata.Title, metadata.Title,
		metadata.Overview, metadata.PosterPath, castJSON, tmdbDetailsVersion, metadata.BackdropPath, normalizeTMDBStoredDate(metadata.ReleaseDate), metadata.VoteAverage,
		genresJSON, normalizeTMDBStoredStatus(metadata.Status), normalizeTMDBStoredDate(metadata.LastAirDate), normalizeTMDBStoredDate(metadata.NextAirDate),
		metadata.NextSeasonNumber, metadata.NextEpisodeNumber, normalizeTMDBStoredStatus(metadata.NextEpisodeName), metadata.SeasonCount, metadata.EpisodeCount,
		stillsJSON, metadata.MatchMethod, nowMS, nowMS, mediaItemID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if _, err := tx.Exec(`UPDATE tmdb_jobs SET state='done', lease_until_ms=0, last_error_code='', updated_at_ms=?
		WHERE media_item_id=? AND state='running' AND revision=?`, nowMS, mediaItemID, expectedRevision); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) retryTMDBJob(mediaItemID, expectedRevision int64, errorCode string, nextAttemptMS int64) error {
	if len(errorCode) > 64 {
		errorCode = errorCode[:64]
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	nowMS := time.Now().UnixMilli()
	current, err := prepareTMDBJobResult(tx, mediaItemID, expectedRevision, nowMS)
	if err != nil {
		return err
	}
	if !current {
		return tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE tmdb_jobs SET state='retry', lease_until_ms=0, next_attempt_at_ms=?, last_error_code=?, updated_at_ms=?
		WHERE media_item_id=? AND state='running' AND revision=?`, nextAttemptMS, errorCode, nowMS, mediaItemID, expectedRevision); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) finishTMDBJobWithoutMatch(mediaItemID, expectedRevision int64, reason string, nowMS int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := prepareTMDBJobResult(tx, mediaItemID, expectedRevision, nowMS)
	if err != nil {
		return err
	}
	if !current {
		return tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE media_items SET match_status=?, metadata_updated_at_ms=? WHERE id=?`, reason, nowMS, mediaItemID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tmdb_jobs SET state='done', lease_until_ms=0, last_error_code=?, updated_at_ms=?
		WHERE media_item_id=? AND state='running' AND revision=?`, reason, nowMS, mediaItemID, expectedRevision); err != nil {
		return err
	}
	return tx.Commit()
}

func validTMDBPosterPath(value string) bool {
	if len(value) < 2 || len(value) > 256 || value[0] != '/' || strings.Contains(value, "\\") || strings.Contains(value, "..") || strings.ContainsAny(value, "?#\x00") {
		return false
	}
	switch strings.ToLower(path.Ext(value)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	default:
		return false
	}
}

func (s *tmdbService) fetchPoster(ctx context.Context, mediaItemID int64) ([]byte, string, error) {
	return s.fetchWatchHistoryImage(ctx, mediaItemID, "poster", 0)
}

func (s *tmdbService) fetchWatchHistoryImage(ctx context.Context, mediaItemID int64, kind string, index int) ([]byte, string, error) {
	if s == nil || s.db == nil || s.client == nil || mediaItemID <= 0 {
		return nil, "", sql.ErrNoRows
	}
	var imagePath string
	switch kind {
	case "poster":
		if err := s.db.db.QueryRow("SELECT poster_path FROM media_items WHERE id=?", mediaItemID).Scan(&imagePath); err != nil {
			return nil, "", err
		}
		if !validTMDBPosterPath(imagePath) {
			return nil, "", sql.ErrNoRows
		}
	case "backdrop":
		if err := s.db.db.QueryRow("SELECT backdrop_path FROM media_items WHERE id=?", mediaItemID).Scan(&imagePath); err != nil {
			return nil, "", err
		}
		if !validTMDBImagePath(imagePath) {
			return nil, "", sql.ErrNoRows
		}
	case "still":
		var stillsJSON string
		if err := s.db.db.QueryRow("SELECT stills_json FROM media_items WHERE id=?", mediaItemID).Scan(&stillsJSON); err != nil {
			return nil, "", err
		}
		stills := decodeTMDBStrings(stillsJSON, tmdbStillsJSONMaxBytes, 12, func(value string) string {
			value = strings.TrimSpace(value)
			if !validTMDBImagePath(value) {
				return ""
			}
			return value
		})
		if index < 0 || index >= len(stills) {
			return nil, "", sql.ErrNoRows
		}
		imagePath = stills[index]
	case "cast":
		var castJSON string
		if err := s.db.db.QueryRow("SELECT cast_json FROM media_items WHERE id=?", mediaItemID).Scan(&castJSON); err != nil {
			return nil, "", err
		}
		cast := decodeTMDBCast(castJSON)
		if index < 0 || index >= len(cast) || !validTMDBImagePath(cast[index].ProfilePath) {
			return nil, "", sql.ErrNoRows
		}
		imagePath = cast[index].ProfilePath
	default:
		return nil, "", sql.ErrNoRows
	}
	if imagePath == "" {
		return nil, "", sql.ErrNoRows
	}
	base, err := url.Parse(strings.TrimRight(s.client.imageBase, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, "", fmt.Errorf("image service unavailable")
	}
	imageBase := base
	if kind == "backdrop" || kind == "still" {
		imageBase = tmdbImageBaseWithSize(base, "w1280")
	} else if kind == "cast" {
		imageBase = tmdbImageBaseWithSize(base, "w185")
	}
	imageURL := strings.TrimRight(imageBase.String(), "/") + imagePath
	if cachedData, cachedType, ok := s.getCachedImage(imageURL, time.Now()); ok {
		return cachedData, cachedType, nil
	}
	resultCh := s.imageFetchGroup.DoChan(imageURL, func() (any, error) {
		fetchGen := s.currentImageCacheGen()
		fetchCtx, cancel := context.WithTimeout(context.Background(), tmdbHTTPTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, imageURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "image/webp,image/png,image/jpeg")
		req.Header.Set("User-Agent", "Meridian/"+strings.TrimPrefix(appVersion, "v"))
		resp, err := s.client.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
			return nil, fmt.Errorf("image upstream status %d", resp.StatusCode)
		}
		if resp.ContentLength > tmdbPosterMaxBytes {
			return nil, fmt.Errorf("image too large")
		}
		contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			return nil, fmt.Errorf("invalid image content type")
		}
		switch contentType {
		case "image/jpeg", "image/png", "image/webp":
		default:
			return nil, fmt.Errorf("unsupported image content type")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, tmdbPosterMaxBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > tmdbPosterMaxBytes {
			return nil, fmt.Errorf("image too large")
		}
		s.putCachedImageForGen(imageURL, data, contentType, time.Now(), fetchGen)
		return tmdbImageResult{data: data, contentType: contentType}, nil
	})
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case res := <-resultCh:
		if res.Err != nil {
			return nil, "", res.Err
		}
		loaded := res.Val.(tmdbImageResult)
		return loaded.data, loaded.contentType, nil
	}
}

func tmdbImageBaseWithSize(base *url.URL, size string) *url.URL {
	if base == nil || strings.TrimSpace(size) == "" {
		return base
	}
	copyURL := *base
	parts := strings.Split(strings.Trim(copyURL.Path, "/"), "/")
	for index, part := range parts {
		if strings.HasPrefix(strings.ToLower(part), "w") && len(part) > 1 {
			parts[index] = size
			copyURL.Path = "/" + strings.Join(parts, "/")
			return &copyURL
		}
	}
	return &copyURL
}
