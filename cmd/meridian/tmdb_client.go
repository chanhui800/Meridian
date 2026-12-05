package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	tmdbAPIBaseURL     = "https://api.themoviedb.org/3"
	tmdbImageBaseURL   = "https://image.tmdb.org/t/p/w500"
	tmdbHTTPTimeout    = 10 * time.Second
	tmdbJSONMaxBytes   = 1 << 20
	tmdbPosterMaxBytes = 8 << 20
	tmdbCacheLifetime  = 180 * 24 * time.Hour
)

type tmdbAPIError struct {
	Code       string
	StatusCode int
	RetryAfter time.Duration
}

func (e *tmdbAPIError) Error() string {
	if e == nil {
		return "TMDB request failed"
	}
	return "TMDB request failed: " + e.Code
}

type tmdbClient struct {
	httpClient *http.Client
	apiBase    string
	imageBase  string
}

func newTMDBClient(client *http.Client) *tmdbClient {
	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		client = &http.Client{
			Timeout:   tmdbHTTPTimeout,
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &tmdbClient{httpClient: client, apiBase: tmdbAPIBaseURL, imageBase: tmdbImageBaseURL}
}

func newTMDBClientForTest(client *http.Client, apiBase, imageBase string) *tmdbClient {
	c := newTMDBClient(client)
	c.apiBase = strings.TrimRight(apiBase, "/")
	c.imageBase = strings.TrimRight(imageBase, "/")
	return c
}

func boundedRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var wait time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if when, err := http.ParseTime(value); err == nil {
		wait = when.Sub(now)
	}
	if wait <= 0 {
		return 0
	}
	if wait < time.Minute {
		return time.Minute
	}
	if wait > 6*time.Hour {
		return 6 * time.Hour
	}
	return wait
}

func (c *tmdbClient) doJSON(ctx context.Context, token, endpoint string, query url.Values, dst any) error {
	if c == nil || c.httpClient == nil {
		return &tmdbAPIError{Code: "client_unavailable"}
	}
	parsed, err := url.Parse(strings.TrimRight(c.apiBase, "/") + "/" + strings.TrimLeft(endpoint, "/"))
	if err != nil {
		return &tmdbAPIError{Code: "invalid_endpoint"}
	}
	parsed.RawQuery = query.Encode()
	// #nosec G704 -- production clients use the compile-time TMDB HTTPS base URL;
	// the only alternate base is supplied by the package-private test constructor.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return &tmdbAPIError{Code: "invalid_request"}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "Meridian/"+strings.TrimPrefix(appVersion, "v"))
	// #nosec G704 -- the request URL is assembled from the fixed production
	// TMDB base plus internally selected endpoints; redirects are rejected.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &tmdbAPIError{Code: "network"}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := "http_error"
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			code = "auth"
		case resp.StatusCode == http.StatusTooManyRequests:
			code = "rate_limited"
		case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooEarly:
			code = "network"
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			code = "client_error"
		case resp.StatusCode >= 500:
			code = "server"
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			code = "redirect"
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
		return &tmdbAPIError{Code: code, StatusCode: resp.StatusCode, RetryAfter: boundedRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return &tmdbAPIError{Code: "invalid_content_type", StatusCode: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, tmdbJSONMaxBytes+1))
	if err != nil {
		return &tmdbAPIError{Code: "read"}
	}
	if len(data) > tmdbJSONMaxBytes {
		return &tmdbAPIError{Code: "response_too_large"}
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return &tmdbAPIError{Code: "invalid_json"}
	}
	return nil
}

func (c *tmdbClient) testCredentials(ctx context.Context, token string) error {
	var response struct {
		Images struct {
			SecureBaseURL string `json:"secure_base_url"`
		} `json:"images"`
	}
	if err := c.doJSON(ctx, token, "/configuration", nil, &response); err != nil {
		return err
	}
	if !strings.HasPrefix(response.Images.SecureBaseURL, "https://") {
		return &tmdbAPIError{Code: "invalid_configuration"}
	}
	return nil
}

type tmdbLookupMedia struct {
	ID             int64
	SiteID         int64
	UpstreamItemID string
	JobRevision    int64
	DetailsVersion int
	MediaType      string
	Title          string
	OriginalTitle  string
	ProductionYear int
	SeriesName     string
	SeasonNumber   int
	EpisodeNumber  int
	TMDBType       string
	TMDBID         int64
	IMDBID         string
	TVDBID         string
}

type tmdbMetadata struct {
	TMDBType          string
	TMDBID            int64
	Title             string
	OriginalTitle     string
	Overview          string
	ReleaseYear       int
	ReleaseDate       string
	PosterPath        string
	BackdropPath      string
	VoteAverage       float64
	Genres            []string
	Status            string
	LastAirDate       string
	NextAirDate       string
	NextSeasonNumber  int
	NextEpisodeNumber int
	NextEpisodeName   string
	SeasonCount       int
	EpisodeCount      int
	Stills            []string
	Cast              []tmdbCastMember
	MatchMethod       string
}

type tmdbCastMember struct {
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path,omitempty"`
}

type tmdbCredits struct {
	Cast []tmdbCastMember `json:"cast"`
}

type tmdbGenre struct {
	Name string `json:"name"`
}

type tmdbImage struct {
	FilePath string `json:"file_path"`
	Language string `json:"iso_639_1"`
}

type tmdbNextEpisode struct {
	AirDate       string `json:"air_date"`
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Name          string `json:"name"`
}

type tmdbImages struct {
	Backdrops []tmdbImage `json:"backdrops"`
}

type tmdbSearchItem struct {
	ID               int64            `json:"id"`
	Title            string           `json:"title"`
	OriginalTitle    string           `json:"original_title"`
	Name             string           `json:"name"`
	OriginalName     string           `json:"original_name"`
	Overview         string           `json:"overview"`
	PosterPath       string           `json:"poster_path"`
	BackdropPath     string           `json:"backdrop_path"`
	ReleaseDate      string           `json:"release_date"`
	FirstAirDate     string           `json:"first_air_date"`
	LastAirDate      string           `json:"last_air_date"`
	VoteAverage      float64          `json:"vote_average"`
	VoteCount        int              `json:"vote_count"`
	Popularity       float64          `json:"popularity"`
	Genres           []tmdbGenre      `json:"genres"`
	Status           string           `json:"status"`
	NumberOfSeasons  int              `json:"number_of_seasons"`
	NumberOfEpisodes int              `json:"number_of_episodes"`
	NextEpisodeToAir *tmdbNextEpisode `json:"next_episode_to_air,omitempty"`
	Images           *tmdbImages      `json:"images,omitempty"`
	Credits          *tmdbCredits     `json:"credits,omitempty"`
}

func normalizeTMDBCast(value []tmdbCastMember) []tmdbCastMember {
	cast := make([]tmdbCastMember, 0, 20)
	for _, member := range value {
		name := requestLogSafeText(member.Name, 256)
		if name == "" {
			continue
		}
		profilePath := strings.TrimSpace(member.ProfilePath)
		if !validTMDBImagePath(profilePath) {
			profilePath = ""
		}
		cast = append(cast, tmdbCastMember{
			Name:        name,
			Character:   requestLogSafeText(member.Character, 256),
			ProfilePath: profilePath,
		})
		if len(cast) == 20 {
			break
		}
	}
	return cast
}

func normalizeTMDBDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 32 {
		return ""
	}
	if value == "" {
		return ""
	}
	if _, err := time.Parse("2006-01-02", value); err != nil {
		return ""
	}
	return value
}

func normalizeTMDBGenres(value []tmdbGenre) []string {
	genres := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	for _, genre := range value {
		name := requestLogSafeText(genre.Name, 128)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		genres = append(genres, name)
		if len(genres) == 8 {
			break
		}
	}
	return genres
}

func validTMDBImagePath(value string) bool {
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

func normalizeTMDBImages(value *tmdbImages) []string {
	return normalizeTMDBImagesForLanguage(value, "")
}

func normalizeTMDBImagesForLanguage(value *tmdbImages, language string) []string {
	if value == nil {
		return []string{}
	}
	preferred := tmdbImageLanguage(language)
	paths := make([]string, 0, 12)
	seen := make(map[string]struct{}, 12)
	// Retain TMDB's ranking within each group while preferring the selected
	// language, then the language-neutral images that most backdrops use.
	for priority := 0; priority < 3; priority++ {
		for _, image := range value.Backdrops {
			imageLanguage := tmdbImageLanguage(image.Language)
			imagePriority := 2
			if preferred != "" && imageLanguage == preferred {
				imagePriority = 0
			} else if imageLanguage == "" {
				imagePriority = 1
			}
			if imagePriority != priority {
				continue
			}
			imagePath := strings.TrimSpace(image.FilePath)
			if !validTMDBImagePath(imagePath) {
				continue
			}
			if _, exists := seen[imagePath]; exists {
				continue
			}
			seen[imagePath] = struct{}{}
			paths = append(paths, imagePath)
			if len(paths) == 12 {
				return paths
			}
		}
	}
	return paths
}

func normalizeTMDBStillPaths(value []string) []string {
	paths := make([]string, 0, 12)
	seen := make(map[string]struct{}, 12)
	for _, imagePath := range value {
		imagePath = strings.TrimSpace(imagePath)
		if !validTMDBImagePath(imagePath) {
			continue
		}
		if _, exists := seen[imagePath]; exists {
			continue
		}
		seen[imagePath] = struct{}{}
		paths = append(paths, imagePath)
		if len(paths) == 12 {
			break
		}
	}
	return paths
}

func tmdbImageLanguage(language string) string {
	return strings.ToLower(strings.SplitN(strings.TrimSpace(language), "-", 2)[0])
}

func tmdbDetailQuery(language string) url.Values {
	imageLanguages := []string{"null", "en"}
	if preferred := tmdbImageLanguage(language); preferred != "" && preferred != "en" {
		imageLanguages = append([]string{preferred}, imageLanguages...)
	}
	return url.Values{
		"language":               {language},
		"append_to_response":     {"credits,images"},
		"include_image_language": {strings.Join(imageLanguages, ",")},
	}
}

func (item tmdbSearchItem) metadata(tmdbType, method string) tmdbMetadata {
	title, original, date := item.Title, item.OriginalTitle, item.ReleaseDate
	if tmdbType == "tv" {
		title, original, date = item.Name, item.OriginalName, item.FirstAirDate
	}
	stills := normalizeTMDBImages(item.Images)
	backdropPath := strings.TrimSpace(item.BackdropPath)
	if !validTMDBImagePath(backdropPath) && len(stills) > 0 {
		backdropPath = stills[0]
	}
	metadata := tmdbMetadata{
		TMDBType: tmdbType, TMDBID: item.ID, Title: strings.TrimSpace(title), OriginalTitle: strings.TrimSpace(original),
		Overview: strings.TrimSpace(item.Overview), ReleaseYear: yearFromTMDBDate(date), ReleaseDate: normalizeTMDBDate(date),
		PosterPath: strings.TrimSpace(item.PosterPath), BackdropPath: backdropPath, VoteAverage: item.VoteAverage,
		Genres: normalizeTMDBGenres(item.Genres), Status: requestLogSafeText(item.Status, 128), LastAirDate: normalizeTMDBDate(item.LastAirDate),
		SeasonCount: item.NumberOfSeasons, EpisodeCount: item.NumberOfEpisodes, Stills: stills, MatchMethod: method,
		Cast: func() []tmdbCastMember {
			if item.Credits == nil {
				return []tmdbCastMember{}
			}
			return normalizeTMDBCast(item.Credits.Cast)
		}(),
	}
	if item.NextEpisodeToAir != nil {
		metadata.NextAirDate = normalizeTMDBDate(item.NextEpisodeToAir.AirDate)
		metadata.NextSeasonNumber = item.NextEpisodeToAir.SeasonNumber
		metadata.NextEpisodeNumber = item.NextEpisodeToAir.EpisodeNumber
		metadata.NextEpisodeName = requestLogSafeText(item.NextEpisodeToAir.Name, 256)
	}
	if metadata.VoteAverage < 0 || metadata.VoteAverage > 10 {
		metadata.VoteAverage = 0
	}
	return metadata
}

func yearFromTMDBDate(value string) int {
	if len(value) < 4 {
		return 0
	}
	year, _ := strconv.Atoi(value[:4])
	if year < 1800 || year > 3000 {
		return 0
	}
	return year
}

func tmdbTypeForMedia(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "video":
		return "movie"
	case "series", "season", "episode", "tv":
		return "tv"
	default:
		return ""
	}
}

var (
	tmdbTrailingYearPattern   = regexp.MustCompile(`[\s]*[\(\[（【]\s*(19|20)\d{2}\s*[\)\]）】]\s*$`)
	tmdbTrailingSeasonPattern = regexp.MustCompile(`(?i)[\s\-:：·]*((?:第\s*[0-9一二三四五六七八九十百]+\s*[季部])|(?:season\s*\d+)|(?:s\d{1,2}))\s*$`)
)

func normalizeTMDBTitle(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(value)), " "))
}

func stripTMDBTitleDecorators(value string) string {
	cleaned := strings.TrimSpace(value)
	for range 2 {
		next := strings.TrimSpace(tmdbTrailingYearPattern.ReplaceAllString(cleaned, ""))
		next = strings.TrimSpace(tmdbTrailingSeasonPattern.ReplaceAllString(next, ""))
		if next == cleaned || next == "" {
			break
		}
		cleaned = next
	}
	return cleaned
}

func normalizeTMDBLooseTitle(value string) string {
	cleaned := stripTMDBTitleDecorators(value)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		// Convert full-width ASCII variants (e.g. '：', '！', 'Ａ'-'Ｚ', '０'-'９') to half-width.
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		} else if r == 0x3000 {
			r = ' '
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
		} else if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func tmdbAPIErrorCodeIs(err error, code string) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := err.(*tmdbAPIError); ok && apiErr != nil {
		return apiErr.Code == code
	}
	return false
}

func selectConfidentTMDBCandidate(candidates []tmdbSearchItem, tmdbType string, media tmdbLookupMedia) (tmdbSearchItem, bool) {
	if len(candidates) == 0 {
		return tmdbSearchItem{}, false
	}
	if len(candidates) == 1 {
		return candidates[0], true
	}
	isEpisode := strings.EqualFold(strings.TrimSpace(media.MediaType), "episode")
	if !isEpisode && strings.TrimSpace(media.OriginalTitle) != "" {
		wantedOrig := normalizeTMDBLooseTitle(media.OriginalTitle)
		if wantedOrig != "" {
			narrowed := make([]tmdbSearchItem, 0, len(candidates))
			for _, candidate := range candidates {
				meta := candidate.metadata(tmdbType, "title")
				if normalizeTMDBLooseTitle(meta.OriginalTitle) == wantedOrig || normalizeTMDBLooseTitle(meta.Title) == wantedOrig {
					narrowed = append(narrowed, candidate)
				}
			}
			if len(narrowed) == 1 {
				return narrowed[0], true
			}
			if len(narrowed) > 1 {
				candidates = narrowed
			}
		}
	}
	if !isEpisode && media.ProductionYear > 0 {
		narrowed := make([]tmdbSearchItem, 0, len(candidates))
		for _, candidate := range candidates {
			meta := candidate.metadata(tmdbType, "title")
			if meta.ReleaseYear == media.ProductionYear {
				narrowed = append(narrowed, candidate)
			}
		}
		if len(narrowed) == 1 {
			return narrowed[0], true
		}
		if len(narrowed) > 1 {
			candidates = narrowed
		}
	}
	// When multiple TMDB entries share an identical title (very common for TV
	// series where Episode air years cannot filter the series first-air year),
	// pick the clearly dominant entry by vote count / poster presence rather
	// than permanently failing with no_confident_match.
	bestIdx, secondIdx := -1, -1
	for i, candidate := range candidates {
		if bestIdx == -1 || candidate.VoteCount > candidates[bestIdx].VoteCount ||
			(candidate.VoteCount == candidates[bestIdx].VoteCount && candidate.Popularity > candidates[bestIdx].Popularity) {
			secondIdx = bestIdx
			bestIdx = i
		} else if secondIdx == -1 || candidate.VoteCount > candidates[secondIdx].VoteCount ||
			(candidate.VoteCount == candidates[secondIdx].VoteCount && candidate.Popularity > candidates[secondIdx].Popularity) {
			secondIdx = i
		}
	}
	if bestIdx >= 0 && secondIdx >= 0 {
		best, second := candidates[bestIdx], candidates[secondIdx]
		if best.VoteCount >= 20 && best.VoteCount >= second.VoteCount*5 {
			return best, true
		}
		if best.VoteCount >= 10 && second.VoteCount == 0 && strings.TrimSpace(best.PosterPath) != "" {
			return best, true
		}
	}
	return tmdbSearchItem{}, false
}

func safeExternalID(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func (c *tmdbClient) lookupMedia(ctx context.Context, token, language string, media tmdbLookupMedia) (tmdbMetadata, error) {
	tmdbType := tmdbTypeForMedia(media.MediaType)
	if tmdbType == "" {
		return tmdbMetadata{}, &tmdbAPIError{Code: "unsupported_media_type"}
	}
	if media.TMDBType == "movie" || media.TMDBType == "tv" {
		tmdbType = media.TMDBType
	}
	// Emby/Jellyfin commonly put the TMDB episode ID in an Episode item, which
	// watch_history never persists. An episode row with tmdb_type='tv' and
	// tmdb_id>0 carries a resolved series ID (either from parent SeriesId
	// metadata or a prior lookup, even after cache clear resets details_version).
	isEpisode := strings.EqualFold(strings.TrimSpace(media.MediaType), "episode")
	resolvedEpisodeSeries := isEpisode && media.TMDBType == "tv" && media.TMDBID > 0
	var lastClientErr error
	if media.TMDBID > 0 && (!isEpisode || resolvedEpisodeSeries) {
		var item tmdbSearchItem
		err := c.doJSON(ctx, token, fmt.Sprintf("/%s/%d", tmdbType, media.TMDBID), tmdbDetailQuery(language), &item)
		if err == nil {
			// This response is already the detail document, including the requested
			// credits/images expansion; do not issue the same detail request twice.
			metadata := item.metadata(tmdbType, "tmdb_id")
			metadata.Stills = normalizeTMDBImagesForLanguage(item.Images, language)
			return metadata, nil
		}
		if !tmdbAPIErrorCodeIs(err, "client_error") {
			return tmdbMetadata{}, err
		}
		// Direct TMDB ID returned 4xx (e.g. deleted/stale ID in Emby): fall
		// back to external IDs and title search instead of failing permanently.
		lastClientErr = err
	}
	for _, external := range []struct {
		id     string
		source string
	}{
		{media.IMDBID, "imdb_id"},
		{media.TVDBID, "tvdb_id"},
	} {
		if !safeExternalID(external.id) {
			continue
		}
		var result struct {
			MovieResults []tmdbSearchItem `json:"movie_results"`
			TVResults    []tmdbSearchItem `json:"tv_results"`
		}
		query := url.Values{"external_source": {external.source}, "language": {language}}
		if err := c.doJSON(ctx, token, "/find/"+url.PathEscape(external.id), query, &result); err != nil {
			if !tmdbAPIErrorCodeIs(err, "client_error") {
				return tmdbMetadata{}, err
			}
			lastClientErr = err
			continue
		}
		matches := result.MovieResults
		if tmdbType == "tv" {
			matches = result.TVResults
		}
		if len(matches) == 1 {
			return c.enrichTMDBMetadata(ctx, token, language, matches[0].metadata(tmdbType, external.source))
		}
	}
	primaryTitle := strings.TrimSpace(media.Title)
	if tmdbType == "tv" && strings.TrimSpace(media.SeriesName) != "" {
		primaryTitle = strings.TrimSpace(media.SeriesName)
	}
	searchTitles := make([]string, 0, 3)
	seenQueries := make(map[string]struct{}, 3)
	addSearchTitle := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || len(candidate) > 256 {
			return
		}
		key := normalizeTMDBTitle(candidate)
		if _, exists := seenQueries[key]; exists {
			return
		}
		seenQueries[key] = struct{}{}
		searchTitles = append(searchTitles, candidate)
	}
	addSearchTitle(primaryTitle)
	if stripped := stripTMDBTitleDecorators(primaryTitle); stripped != "" {
		addSearchTitle(stripped)
	}
	if !isEpisode {
		addSearchTitle(media.OriginalTitle)
		if strippedOrig := stripTMDBTitleDecorators(media.OriginalTitle); strippedOrig != "" {
			addSearchTitle(strippedOrig)
		}
	}
	if len(searchTitles) == 0 {
		if lastClientErr != nil {
			return tmdbMetadata{}, lastClientErr
		}
		return tmdbMetadata{}, &tmdbAPIError{Code: "insufficient_metadata"}
	}
	wantedExact := make(map[string]struct{}, len(searchTitles))
	wantedLoose := make(map[string]struct{}, len(searchTitles))
	for _, title := range searchTitles {
		if norm := normalizeTMDBTitle(title); norm != "" {
			wantedExact[norm] = struct{}{}
		}
		if loose := normalizeTMDBLooseTitle(title); loose != "" {
			wantedLoose[loose] = struct{}{}
		}
	}
	searchSucceeded := false
	for _, queryTitle := range searchTitles {
		query := url.Values{"query": {queryTitle}, "language": {language}, "include_adult": {"false"}, "page": {"1"}}
		// An Episode's ProductionYear is its air year, not necessarily the series'
		// first-air year. Applying it to /search/tv would reject long-running shows.
		if media.ProductionYear > 0 && !isEpisode {
			if tmdbType == "movie" {
				query.Set("year", strconv.Itoa(media.ProductionYear))
			} else {
				query.Set("first_air_date_year", strconv.Itoa(media.ProductionYear))
			}
		}
		var result struct {
			Results []tmdbSearchItem `json:"results"`
		}
		if err := c.doJSON(ctx, token, "/search/"+tmdbType, query, &result); err != nil {
			if !tmdbAPIErrorCodeIs(err, "client_error") {
				return tmdbMetadata{}, err
			}
			lastClientErr = err
			continue
		}
		searchSucceeded = true
		exact := make([]tmdbSearchItem, 0, 2)
		loose := make([]tmdbSearchItem, 0, 2)
		for _, candidate := range result.Results {
			meta := candidate.metadata(tmdbType, "title")
			if media.ProductionYear > 0 && meta.ReleaseYear > 0 && !isEpisode && media.ProductionYear != meta.ReleaseYear {
				continue
			}
			_, titleExact := wantedExact[normalizeTMDBTitle(meta.Title)]
			_, origExact := wantedExact[normalizeTMDBTitle(meta.OriginalTitle)]
			if titleExact || origExact {
				exact = append(exact, candidate)
				continue
			}
			_, titleLoose := wantedLoose[normalizeTMDBLooseTitle(meta.Title)]
			_, origLoose := wantedLoose[normalizeTMDBLooseTitle(meta.OriginalTitle)]
			if titleLoose || origLoose {
				loose = append(loose, candidate)
			}
		}
		pool := exact
		if len(pool) == 0 {
			pool = loose
		}
		if chosen, ok := selectConfidentTMDBCandidate(pool, tmdbType, media); ok {
			metadata := chosen.metadata(tmdbType, "title")
			return c.enrichTMDBMetadata(ctx, token, language, metadata)
		}
	}
	if !searchSucceeded && lastClientErr != nil {
		return tmdbMetadata{}, lastClientErr
	}
	return tmdbMetadata{}, &tmdbAPIError{Code: "no_confident_match"}
}

// enrichTMDBMetadata follows a successful search/find match with the detail
// document. Search and /find responses intentionally omit credits and images,
// which otherwise makes valid TMDB matches look like they have no actors or
// stills in the watch-history dialog.
func (c *tmdbClient) enrichTMDBMetadata(ctx context.Context, token, language string, metadata tmdbMetadata) (tmdbMetadata, error) {
	if metadata.TMDBID <= 0 || (metadata.TMDBType != "movie" && metadata.TMDBType != "tv") {
		return metadata, nil
	}
	var detail tmdbSearchItem
	if err := c.doJSON(ctx, token, fmt.Sprintf("/%s/%d", metadata.TMDBType, metadata.TMDBID), tmdbDetailQuery(language), &detail); err != nil {
		return metadata, err
	}
	detailed := detail.metadata(metadata.TMDBType, metadata.MatchMethod)
	if detailed.Title != "" {
		metadata.Title = detailed.Title
	}
	if detailed.OriginalTitle != "" {
		metadata.OriginalTitle = detailed.OriginalTitle
	}
	if detailed.Overview != "" {
		metadata.Overview = detailed.Overview
	}
	if detailed.ReleaseYear > 0 {
		metadata.ReleaseYear = detailed.ReleaseYear
	}
	if detailed.ReleaseDate != "" {
		metadata.ReleaseDate = detailed.ReleaseDate
	}
	if detailed.PosterPath != "" {
		metadata.PosterPath = detailed.PosterPath
	}
	if detailed.BackdropPath != "" {
		metadata.BackdropPath = detailed.BackdropPath
	}
	if detailed.VoteAverage > 0 {
		metadata.VoteAverage = detailed.VoteAverage
	}
	if len(detailed.Genres) > 0 {
		metadata.Genres = detailed.Genres
	}
	if detailed.Status != "" {
		metadata.Status = detailed.Status
	}
	if detailed.LastAirDate != "" {
		metadata.LastAirDate = detailed.LastAirDate
	}
	if detailed.NextAirDate != "" {
		metadata.NextAirDate = detailed.NextAirDate
		metadata.NextSeasonNumber = detailed.NextSeasonNumber
		metadata.NextEpisodeNumber = detailed.NextEpisodeNumber
		metadata.NextEpisodeName = detailed.NextEpisodeName
	}
	if detailed.SeasonCount > 0 {
		metadata.SeasonCount = detailed.SeasonCount
	}
	if detailed.EpisodeCount > 0 {
		metadata.EpisodeCount = detailed.EpisodeCount
	}
	// A successful detail response is authoritative for bounded collections,
	// including an empty cast/stills list.
	metadata.Cast = detailed.Cast
	metadata.Stills = normalizeTMDBImagesForLanguage(detail.Images, language)
	return metadata, nil
}
