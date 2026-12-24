package main

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type dashboardTrendCacheEntry struct {
	ExpiresAt time.Time
	Response  *dashboardTrendsResponse
}

const maxDashboardTrendCacheEntries = 128

func (pm *ProxyManager) dashboardTrendCached(key string, now time.Time) *dashboardTrendsResponse {
	pm.trendCacheMu.Lock()
	defer pm.trendCacheMu.Unlock()
	entry, ok := pm.trendCache[key]
	if !ok || entry.Response == nil || !now.Before(entry.ExpiresAt) {
		if ok {
			delete(pm.trendCache, key)
		}
		return nil
	}
	return entry.Response
}

func (pm *ProxyManager) cacheDashboardTrend(key string, response *dashboardTrendsResponse, expiresAt time.Time) {
	pm.trendCacheMu.Lock()
	defer pm.trendCacheMu.Unlock()
	if pm.trendCache == nil {
		pm.trendCache = make(map[string]dashboardTrendCacheEntry)
	}
	now := time.Now()
	for cacheKey, entry := range pm.trendCache {
		if !now.Before(entry.ExpiresAt) {
			delete(pm.trendCache, cacheKey)
		}
	}
	if len(pm.trendCache) >= maxDashboardTrendCacheEntries {
		oldestKey := ""
		var oldestExpiry time.Time
		for cacheKey, entry := range pm.trendCache {
			if oldestKey == "" || entry.ExpiresAt.Before(oldestExpiry) {
				oldestKey, oldestExpiry = cacheKey, entry.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(pm.trendCache, oldestKey)
		}
	}
	pm.trendCache[key] = dashboardTrendCacheEntry{ExpiresAt: expiresAt, Response: response}
}

type dashboardNICRate struct {
	BillingMode          string  `json:"billing_mode"`
	DownloadBPS          float64 `json:"download_bps"`
	UploadBPS            float64 `json:"upload_bps"`
	MeridianBPS          float64 `json:"meridian_bps"`
	RXBytes              int64   `json:"rx_bytes,omitempty"`
	TXBytes              int64   `json:"tx_bytes,omitempty"`
	TrafficBytes         int64   `json:"traffic_bytes,omitempty"`
	MeridianTrafficBytes int64   `json:"meridian_traffic_bytes,omitempty"`
	Available            bool    `json:"available,omitempty"`
}

type dashboardTrendPoint struct {
	nicTarget               string                        // Store the original site assignment for subsequent short-gap corrections.
	TimestampMS             int64                         `json:"timestamp_ms"`
	BucketEndMS             int64                         `json:"bucket_end_ms,omitempty"`
	Traffic                 int64                         `json:"traffic_bytes"`
	BytesIn                 int64                         `json:"bytes_in"`
	BytesOut                int64                         `json:"bytes_out"`
	CacheBytesOut           int64                         `json:"-"`
	Requests                int64                         `json:"requests"`
	DownloadBPS             float64                       `json:"download_bps"`
	UploadBPS               float64                       `json:"upload_bps"`
	SpeedUnavailable        bool                          `json:"speed_unavailable,omitempty"`
	UnavailableSites        int                           `json:"unavailable_sites,omitempty"`
	TotalAgentSites         int                           `json:"total_agent_sites,omitempty"`
	NICDownloadBPS          float64                       `json:"nic_download_bps,omitempty"`
	NICUploadBPS            float64                       `json:"nic_upload_bps,omitempty"`
	NICRXBytes              int64                         `json:"nic_rx_bytes,omitempty"`
	NICTXBytes              int64                         `json:"nic_tx_bytes,omitempty"`
	NICTrafficBytes         int64                         `json:"nic_traffic_bytes,omitempty"`
	NICMeridianBPS          *float64                      `json:"nic_meridian_bps,omitempty"`
	NICMeridianTrafficBytes *int64                        `json:"nic_meridian_traffic_bytes,omitempty"`
	NICAvailable            bool                          `json:"nic_available,omitempty"`
	NICMachineRates         map[string]dashboardNICRate   `json:"nic_machine_rates,omitempty"`
	SiteContributions       map[int64]dashboardTrendPoint `json:"site_contributions,omitempty"`
}

// dashboardTrendSummary provides server-authoritative aggregate KPIs for the
// active range so the dashboard summary bar stays consistent with the plotted
// points and top KPI cards across all tabs.
type dashboardTrendSummary struct {
	TotalTraffic          int64   `json:"total_traffic"`
	TotalBytesIn          int64   `json:"total_bytes_in"`
	TotalBytesOut         int64   `json:"total_bytes_out"`
	TotalRequests         int64   `json:"total_requests"`
	PeakDownloadBPS       float64 `json:"peak_download_bps"`
	PeakUploadBPS         float64 `json:"peak_upload_bps"`
	AvgDownloadBPS        float64 `json:"avg_download_bps"`
	AvgUploadBPS          float64 `json:"avg_upload_bps"`
	CurrentDownloadBPS    float64 `json:"current_download_bps"`
	CurrentUploadBPS      float64 `json:"current_upload_bps"`
	PeakRequests          int64   `json:"peak_requests"`
	PeakTraffic           int64   `json:"peak_traffic"`
	UnavailableSites      int     `json:"unavailable_sites,omitempty"`
	TotalAgentSites       int     `json:"total_agent_sites,omitempty"`
	NICTotalTraffic       int64   `json:"nic_total_traffic,omitempty"`
	NICTotalRX            int64   `json:"nic_total_rx,omitempty"`
	NICTotalTX            int64   `json:"nic_total_tx,omitempty"`
	NICPeakDownloadBPS    float64 `json:"nic_peak_download_bps,omitempty"`
	NICPeakUploadBPS      float64 `json:"nic_peak_upload_bps,omitempty"`
	NICAvgDownloadBPS     float64 `json:"nic_avg_download_bps,omitempty"`
	NICAvgUploadBPS       float64 `json:"nic_avg_upload_bps,omitempty"`
	NICCurrentDownloadBPS float64 `json:"nic_current_download_bps,omitempty"`
	NICCurrentUploadBPS   float64 `json:"nic_current_upload_bps,omitempty"`
	NICAvailable          bool    `json:"nic_available,omitempty"`
}

// dashboardTrendBaseline is the last cumulative Agent counter that is
// durably represented by node_site_traffic_logs. Realtime samples after this
// watermark can be converted to deltas without using the Controller wall
// clock as a proxy for persisted history.
type dashboardTrendBaseline struct {
	BytesIn     int64 `json:"bytes_in"`
	BytesOut    int64 `json:"bytes_out"`
	Requests    int64 `json:"requests"`
	SampledAtMS int64 `json:"sampled_at_ms"`
}

type dashboardTrendsResponse struct {
	SiteID         string `json:"site_id"`
	Range          string `json:"range"`
	Mode           string `json:"mode"`
	BillingMode    string `json:"billing_mode"`
	TimezoneOffset int    `json:"timezone_offset_minutes"`
	StartMS        int64  `json:"start_ms"`
	EndMS          int64  `json:"end_ms"`
	// AsOfMS is the history snapshot cutoff. Realtime points newer than this
	// instant can be merged without double-counting the current bucket.
	AsOfMS int64 `json:"as_of_ms"`
	// Keep this field in every response, including an empty object. The
	// dashboard uses its presence to distinguish a request-time as_of_ms
	// fallback from a durable live baseline when merging the client tail.
	LiveBaselines    map[int64]dashboardTrendBaseline `json:"live_baselines"`
	BucketSeconds    int64                            `json:"bucket_seconds"`
	Summary          dashboardTrendSummary            `json:"summary"`
	Points           []dashboardTrendPoint            `json:"points"`
	SiteSeries       []dashboardTrendSite             `json:"site_series"`
	RealtimePoints   []dashboardTrendPoint            `json:"realtime_points"`
	RealtimeEpoch    string                           `json:"realtime_epoch,omitempty"`
	RealtimeRevision uint64                           `json:"realtime_revision,omitempty"`
	NICTarget        string                           `json:"nic_target,omitempty"`
	ClusterNIC       *ClusterNICSummary               `json:"cluster_nic,omitempty"`
}

type dashboardTrendValidationError struct {
	message string
}

func (e dashboardTrendValidationError) Error() string {
	return e.message
}

var errDashboardTrendPolicyChanged = errors.New("traffic billing policy changed during dashboard sampling")

// dashboardTrendSite carries the same time buckets as the aggregate chart,
// allowing the hover card to explain which sites contributed to a point when
// the selector is set to “全部站点”.
type dashboardTrendSite struct {
	SiteID   int64                 `json:"site_id"`
	SiteName string                `json:"site_name"`
	Points   []dashboardTrendPoint `json:"points"`
}

type dashboardPendingTraffic struct {
	BytesIn       int64
	BytesOut      int64
	CacheBytesOut int64
	Requests      int64
}

func dashboardTrendWindowWithCustom(name string, now, customStart, customEnd time.Time) (string, time.Time, time.Time, time.Duration, error) {
	return dashboardTrendWindowWithLocation(name, now, customStart, customEnd, time.Local)
}

func dashboardTrendWindowWithLocation(name string, now, customStart, customEnd time.Time, location *time.Location) (string, time.Time, time.Time, time.Duration, error) {
	if location == nil {
		location = time.Local
	}
	var duration, bucket time.Duration
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "realtime":
		name, duration, bucket = "realtime", 30*time.Minute, time.Minute
	case "hour", "1h":
		name, duration, bucket = "hour", time.Hour, time.Minute
	case "6h", "6-hour":
		name, duration, bucket = "6h", 6*time.Hour, 5*time.Minute
	case "day", "24h":
		name, duration, bucket = "day", 24*time.Hour, time.Hour
	case "7d", "week":
		name, duration, bucket = "7d", 7*24*time.Hour, time.Hour
	case "month", "monthly":
		// “本月” means the natural calendar month: from the first day at
		// 00:00 through the current moment. It intentionally does not use the
		// configurable traffic billing reset day.
		name = "month"
		localNow := now.In(location)
		start := time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, location)
		elapsed := localNow.Sub(start)
		if elapsed < time.Minute {
			elapsed = time.Minute
		}
		candidates := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}
		bucket = 24 * time.Hour
		for _, candidate := range candidates {
			count := (elapsed + candidate - time.Nanosecond) / candidate
			if count <= 720 {
				bucket = candidate
				break
			}
		}
		count := (elapsed + bucket - time.Nanosecond) / bucket
		if count < 1 {
			count = 1
		}
		return name, start, start.Add(count * bucket), bucket, nil
	case "custom":
		name = "custom"
		start := customStart.In(location).Truncate(time.Minute)
		end := customEnd.In(location).Truncate(time.Minute)
		if start.IsZero() || end.IsZero() {
			return "", time.Time{}, time.Time{}, 0, dashboardTrendValidationError{message: "custom trend range requires start and end"}
		}
		if !end.After(start) {
			return "", time.Time{}, time.Time{}, 0, dashboardTrendValidationError{message: "custom trend range end must be after start"}
		}
		const maxCustomDuration = 366 * 24 * time.Hour
		if end.Sub(start) > maxCustomDuration {
			return "", time.Time{}, time.Time{}, 0, dashboardTrendValidationError{message: "custom trend range cannot exceed 366 days"}
		}
		// Keep the response compact while preserving minute precision for short
		// windows. The largest range returns at most roughly 720 points.
		candidates := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}
		duration = end.Sub(start)
		bucket = 24 * time.Hour
		for _, candidate := range candidates {
			if (duration+candidate-time.Nanosecond)/candidate <= 720 {
				bucket = candidate
				break
			}
		}
		return name, start, end, bucket, nil
	default:
		return "", time.Time{}, time.Time{}, 0, dashboardTrendValidationError{message: "invalid dashboard trend range"}
	}
	localNow := now.In(location)
	dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, location)
	elapsedToday := localNow.Sub(dayStart)
	if elapsedToday < 0 {
		elapsedToday = 0
	}
	bucketStart := dayStart.Add((elapsedToday / bucket) * bucket)
	end := bucketStart.Add(bucket)
	start := end.Add(-duration)
	return name, start, end, bucket, nil
}

func (pm *ProxyManager) pendingDashboardTraffic(siteID *int64) map[int64]dashboardPendingTraffic {
	result, _, _, unlock := pm.lockLocalDashboardTrendSnapshot(siteID, time.Now())
	unlock()
	return result
}

// lockLocalDashboardTrendSnapshot copies the selected local counters under
// trafficMu and releases every mutex before returning. The returned unlock
// function is retained for source compatibility with older callers, but is a
// no-op. In particular, callers must be able to perform SQLite history reads
// without holding all local traffic locks.
func (pm *ProxyManager) lockLocalDashboardTrendSnapshot(siteID *int64, sampledAt time.Time) (map[int64]dashboardPendingTraffic, map[int64]dashboardTrendBaseline, map[int64]uint64, func()) {
	pendingResult := make(map[int64]dashboardPendingTraffic)
	baselineResult := make(map[int64]dashboardTrendBaseline)
	generationResult := make(map[int64]uint64)
	if pm == nil {
		return pendingResult, baselineResult, generationResult, func() {}
	}
	pm.mu.RLock()
	ids := make([]int64, 0, len(pm.proxies))
	instances := make(map[int64]*ProxyInstance)
	for id, inst := range pm.proxies {
		if siteID != nil && *siteID != id {
			continue
		}
		ids = append(ids, id)
		instances[id] = inst
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		inst := instances[id]
		inst.trafficMu.Lock()
		pendingIn := inst.trafficBytesIn().Load()
		pendingOut, pendingCacheOut := inst.totalPendingBytesOut()
		pendingRequests := inst.trafficPendingRequests().Load()
		cumOut, _ := inst.totalCumulativeOut()
		baselineIn := inst.trafficCumulativeIn().Load() - pendingIn
		baselineOut := cumOut - pendingOut
		baselineRequests := inst.trafficRequests().Load() - pendingRequests
		if baselineIn < 0 {
			baselineIn = 0
		}
		if baselineOut < 0 {
			baselineOut = 0
		}
		if baselineRequests < 0 {
			baselineRequests = 0
		}
		pendingResult[id] = dashboardPendingTraffic{
			BytesIn: pendingIn, BytesOut: pendingOut, CacheBytesOut: pendingCacheOut, Requests: pendingRequests,
		}
		baselineResult[id] = dashboardTrendBaseline{
			BytesIn: baselineIn, BytesOut: baselineOut, Requests: baselineRequests,
			SampledAtMS: sampledAt.UnixMilli(),
		}
		if generation := inst.trafficFlushGeneration(); generation != nil {
			generationResult[id] = generation.Load()
		}
		inst.trafficMu.Unlock()
	}
	pm.mu.RUnlock()
	return pendingResult, baselineResult, generationResult, func() {}
}

// dashboardTrendGenerationsMatch reports whether every local instance still
// has the same flush generation captured before the SQLite history read. A
// successful flush advances that generation after its transaction commits;
// retrying when it changes prevents a snapshot from adding both the persisted
// row and the pre-flush pending counters.
func (pm *ProxyManager) dashboardTrendGenerationsMatch(siteID *int64, expected map[int64]uint64) bool {
	if pm == nil {
		return true
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for id, generation := range expected {
		if siteID != nil && *siteID != id {
			continue
		}
		inst, ok := pm.proxies[id]
		if !ok || inst == nil {
			return false
		}
		inst.trafficMu.Lock()
		current := uint64(0)
		if value := inst.trafficFlushGeneration(); value != nil {
			current = value.Load()
		}
		inst.trafficMu.Unlock()
		if current != generation {
			return false
		}
	}
	return true
}

// localDashboardTrendBaselines returns the controller-local cumulative
// counters that are already represented by traffic_logs at the same snapshot
// as pendingDashboardTraffic. Agent baselines come from SQLite; local proxy
// baselines are derived by subtracting the unflushed counters from the
// process-stable cumulative counters.
func (pm *ProxyManager) localDashboardTrendBaselines(siteID *int64, sampledAt time.Time) map[int64]dashboardTrendBaseline {
	_, baselines, _, unlock := pm.lockLocalDashboardTrendSnapshot(siteID, sampledAt)
	unlock()
	return baselines
}

func dashboardTrendPoints(start, end time.Time, bucket time.Duration, rangeName string, billingMode string, logs []TrafficLog, pending dashboardPendingTraffic, now ...time.Time) []dashboardTrendPoint {
	count := int((end.Sub(start) + bucket - time.Nanosecond) / bucket)
	if count < 1 {
		count = 1
	}
	points := make([]dashboardTrendPoint, count)
	endMS := end.UnixMilli()
	for i := range points {
		bStart := start.Add(time.Duration(i) * bucket)
		bEnd := start.Add(time.Duration(i+1) * bucket)
		if bEnd.After(end) {
			bEnd = end
		}
		points[i].TimestampMS = bStart.UnixMilli()
		if bEndMS := bEnd.UnixMilli(); bEndMS > points[i].TimestampMS {
			points[i].BucketEndMS = bEndMS
		} else {
			points[i].BucketEndMS = endMS
		}
	}
	bucketMS := bucket.Milliseconds()
	if bucketMS <= 0 {
		bucketMS = 1
	}
	for _, logRow := range logs {
		index := int((logRow.RecordedAtMS - start.UnixMilli()) / bucketMS)
		if index < 0 || index >= len(points) {
			continue
		}
		points[index].BytesIn += logRow.BytesIn
		points[index].BytesOut += logRow.BytesOut
		points[index].CacheBytesOut += logRow.CacheBytesOut
		points[index].Requests += logRow.Requests
	}
	// Pending controller-local counters belong to the current wall-clock
	// bucket only. Historical windows must remain immutable, and a window that
	// ends in the future must not receive today's pending bytes at its final
	// (future) bucket.
	current := time.Now()
	if len(now) > 0 && !now[0].IsZero() {
		current = now[0]
	}
	if !current.Before(start) && current.Before(end) {
		index := int((current.UnixMilli() - start.UnixMilli()) / bucketMS)
		if index >= 0 && index < len(points) {
			points[index].BytesIn += pending.BytesIn
			points[index].BytesOut += pending.BytesOut
			points[index].CacheBytesOut += pending.CacheBytesOut
			points[index].Requests += pending.Requests
		}
	}
	for i := range points {
		points[i].Traffic = trafficBillableBytesWithCache(billingMode, points[i].BytesIn, points[i].BytesOut, points[i].CacheBytesOut)
		seconds := bucket.Seconds()
		bucketStart := start.Add(time.Duration(i) * bucket)
		if rangeName == "custom" {
			bucketEnd := start.Add(time.Duration(i+1) * bucket)
			if bucketEnd.After(end) {
				seconds = end.Sub(bucketStart).Seconds()
			}
		} else if !current.Before(bucketStart) && current.Before(bucketStart.Add(bucket)) {
			// The final bucket is still accumulating. Clamp the denominator to
			// at least 60 seconds (matching the 1-minute ledger granularity) so
			// a report arriving 1 second past an hour/minute boundary cannot
			// produce an artificial 5x-60x speed spike.
			elapsed := current.Sub(bucketStart).Seconds()
			const minPartialBucketSeconds = 60.0
			if elapsed < minPartialBucketSeconds {
				elapsed = minPartialBucketSeconds
			}
			if elapsed < seconds {
				seconds = elapsed
			}
		}
		if seconds <= 0 {
			seconds = bucket.Seconds()
		}
		points[i].DownloadBPS = float64(points[i].BytesOut) / seconds
		points[i].UploadBPS = float64(points[i].BytesIn) / seconds
	}
	return points
}

func (pm *ProxyManager) dashboardTrends(siteID *int64, rangeName string, customWindow ...time.Time) (*dashboardTrendsResponse, error) {
	// Coalesce identical cold-cache requests. Dashboard tabs frequently mount
	// together, and the database is intentionally kept on a single writer
	// connection; only one caller should execute the trend query.
	customKey := ""
	for _, value := range customWindow {
		customKey += fmt.Sprintf("|%d", value.UnixNano())
	}
	siteKey := "all"
	if siteID != nil {
		siteKey = strconv.FormatInt(*siteID, 10)
	}
	settings := pm.database.currentSystemSettings()
	flightKey := fmt.Sprintf("%p|%s|%s|%s|%d%s", pm.database, siteKey, strings.ToLower(strings.TrimSpace(rangeName)), trafficBillingModeLabel(settings.TrafficBillingMode), settings.ScheduleTimezone, customKey)
	value, err, _ := pm.dashboardTrendGroup.Do(flightKey, func() (interface{}, error) {
		return pm.dashboardTrendsUncoalesced(siteID, rangeName, customWindow...)
	})
	if err != nil {
		return nil, err
	}
	return value.(*dashboardTrendsResponse), nil
}

func (pm *ProxyManager) dashboardTrendsUncoalesced(siteID *int64, rangeName string, customWindow ...time.Time) (*dashboardTrendsResponse, error) {
	for attempt := 0; attempt < 3; attempt++ {
		response, err := pm.dashboardTrendsWithCurrentPolicy(siteID, rangeName, customWindow...)
		if !errors.Is(err, errDashboardTrendPolicyChanged) {
			return response, err
		}
	}
	return nil, errDashboardTrendPolicyChanged
}

func (pm *ProxyManager) dashboardTrendsWithCurrentPolicy(siteID *int64, rangeName string, customWindow ...time.Time) (*dashboardTrendsResponse, error) {
	settings := pm.database.currentSystemSettings()
	billingMode := settings.TrafficBillingMode
	window := pm.dashboardRealtimeWindowSnapshot(siteID)
	if window.BillingMode != "" && window.BillingMode != trafficBillingModeLabel(billingMode) {
		// A policy edit can arrive between two sampler ticks. Bring the
		// authoritative window into that policy before combining it with
		// historical data rather than relabeling the old points.
		pm.captureDashboardRealtimeSample()
	}
	trendLocation := timezoneLocation(settings.ScheduleTimezone)
	var customStart, customEnd time.Time
	if len(customWindow) > 0 {
		if len(customWindow) != 2 {
			return nil, dashboardTrendValidationError{message: "custom trend range requires start and end"}
		}
		customStart, customEnd = customWindow[0], customWindow[1]
	}
	now := time.Now()
	name, start, end, bucket, err := dashboardTrendWindowWithLocation(rangeName, now, customStart, customEnd, trendLocation)
	if err != nil {
		return nil, err
	}
	siteKey := "all"
	if siteID != nil {
		siteKey = strconv.FormatInt(*siteID, 10)
	}
	dbVersion := pm.database.trafficTotalsVersionKey()
	cacheKey := ""
	if dbVersion != "" {
		cacheKey = fmt.Sprintf("%p|%s|%s|%s|%s|%d|%d|%d|%d", pm.database, dbVersion, siteKey, name, trafficBillingModeLabel(billingMode), start.UnixMilli(), end.UnixMilli(), bucket/time.Second, settings.ScheduleTimezone)
	}
	isLiveWindow := !now.Before(start) && now.Before(end)
	cacheTTL := 30 * time.Second
	if strings.EqualFold(name, "realtime") || isLiveWindow {
		cacheTTL = 2 * time.Second
	}
	if cacheKey != "" {
		if cached := pm.dashboardTrendCached(cacheKey, now); cached != nil {
			return pm.dashboardTrendWithRealtimeWindow(cached, siteID)
		}
	}
	var pendingBySite map[int64]dashboardPendingTraffic
	var localBaselines map[int64]dashboardTrendBaseline
	var logs []TrafficLog
	var liveBaselines map[int64]dashboardTrendBaseline
	var generations map[int64]uint64
	for attempt := 0; attempt < 3; attempt++ {
		pendingBySite, localBaselines, generations, _ = pm.lockLocalDashboardTrendSnapshot(siteID, now)
		logs, liveBaselines, err = pm.database.GetTrafficTrendLogsGroupedSnapshot(siteID, start, end, bucket)
		if err != nil {
			return nil, err
		}
		if attempt == 2 || pm.dashboardTrendGenerationsMatch(siteID, generations) {
			break
		}
	}
	if isLiveWindow {
		if nodeLiveBySite, liveErr := pm.database.NodeSiteLiveTrafficSnapshot(now); liveErr == nil {
			for liveSiteID, live := range nodeLiveBySite {
				if siteID != nil && *siteID != liveSiteID {
					continue
				}
				if pendingRequests := nodeLivePendingRequests(live); pendingRequests > 0 {
					entry := pendingBySite[liveSiteID]
					entry.Requests = saturatingAddInt64(entry.Requests, pendingRequests)
					pendingBySite[liveSiteID] = entry
				}
			}
		}
	}
	sites, err := pm.database.ListSites()
	if err != nil {
		return nil, err
	}
	selectedSites := make([]Site, 0, len(sites))
	for _, site := range sites {
		if siteID == nil || site.ID == *siteID {
			selectedSites = append(selectedSites, site)
		}
	}
	logsBySite := make(map[int64][]TrafficLog)
	for _, logRow := range logs {
		logsBySite[logRow.SiteID] = append(logsBySite[logRow.SiteID], logRow)
	}
	for localSiteID, baseline := range localBaselines {
		if _, exists := liveBaselines[localSiteID]; !exists {
			liveBaselines[localSiteID] = baseline
		}
	}
	var aggregatePending dashboardPendingTraffic
	for _, value := range pendingBySite {
		aggregatePending.BytesIn += value.BytesIn
		aggregatePending.BytesOut += value.BytesOut
		aggregatePending.CacheBytesOut += value.CacheBytesOut
		aggregatePending.Requests += value.Requests
	}
	points := dashboardTrendPoints(start, end, bucket, name, billingMode, logs, aggregatePending, now)
	siteSeries := make([]dashboardTrendSite, 0, len(selectedSites))
	for _, site := range selectedSites {
		siteSeries = append(siteSeries, dashboardTrendSite{
			SiteID:   site.ID,
			SiteName: site.Name,
			Points:   dashboardTrendPoints(start, end, bucket, name, billingMode, logsBySite[site.ID], pendingBySite[site.ID], now),
		})
	}
	// AsOfMS is a real persisted-history watermark whenever every selected
	// site is backed by an Agent counter baseline. Mixed local/Agent views keep
	// the request-time fallback because no single timestamp can describe both
	// sources; their per-site baselines are still returned for exact merges.
	asOfMS := now.UnixMilli()
	if len(selectedSites) > 0 {
		complete := true
		earliest := int64(0)
		for _, site := range selectedSites {
			baseline, ok := liveBaselines[site.ID]
			if !ok || baseline.SampledAtMS <= 0 {
				complete = false
				break
			}
			if earliest == 0 || baseline.SampledAtMS < earliest {
				earliest = baseline.SampledAtMS
			}
		}
		if complete && earliest > 0 {
			asOfMS = earliest
		}
	}
	if siteID != nil {
		if baseline, ok := liveBaselines[*siteID]; ok && baseline.SampledAtMS > 0 {
			asOfMS = baseline.SampledAtMS
		}
	}
	mode := "history"
	if name == "realtime" {
		mode = "realtime"
	}
	response := &dashboardTrendsResponse{
		SiteID: func() string {
			if siteID == nil {
				return "all"
			}
			return strconv.FormatInt(*siteID, 10)
		}(),
		Range:          name,
		Mode:           mode,
		BillingMode:    trafficBillingModeLabel(billingMode),
		TimezoneOffset: settings.ScheduleTimezone,
		StartMS:        start.UnixMilli(),
		EndMS:          end.UnixMilli(),
		AsOfMS:         asOfMS,
		LiveBaselines:  liveBaselines,
		BucketSeconds:  int64(bucket / time.Second),
		Summary:        computeDashboardTrendSummary(points, start, end, now, false),
		Points:         points,
		SiteSeries:     siteSeries,
	}
	response, err = pm.dashboardTrendWithRealtimeWindow(response, siteID)
	if err != nil {
		return nil, err
	}
	if cacheKey != "" {
		pm.cacheDashboardTrend(cacheKey, response, now.Add(cacheTTL))
	}
	return response, nil
}

func computeDashboardTrendSummary(points []dashboardTrendPoint, start, end, now time.Time, realtime bool) dashboardTrendSummary {
	var summary dashboardTrendSummary
	if len(points) == 0 {
		return summary
	}
	var validSpeedCount int
	var sumDownBPS, sumUpBPS float64
	for _, point := range points {
		summary.TotalTraffic = saturatingAddInt64(summary.TotalTraffic, point.Traffic)
		summary.TotalBytesIn = saturatingAddInt64(summary.TotalBytesIn, point.BytesIn)
		summary.TotalBytesOut = saturatingAddInt64(summary.TotalBytesOut, point.BytesOut)
		summary.TotalRequests = saturatingAddInt64(summary.TotalRequests, point.Requests)
		if point.Requests > summary.PeakRequests {
			summary.PeakRequests = point.Requests
		}
		if point.Traffic > summary.PeakTraffic {
			summary.PeakTraffic = point.Traffic
		}
		if !point.SpeedUnavailable {
			validSpeedCount++
			sumDownBPS += point.DownloadBPS
			sumUpBPS += point.UploadBPS
			if point.DownloadBPS > summary.PeakDownloadBPS {
				summary.PeakDownloadBPS = point.DownloadBPS
			}
			if point.UploadBPS > summary.PeakUploadBPS {
				summary.PeakUploadBPS = point.UploadBPS
			}
		}
	}
	last := points[len(points)-1]
	summary.CurrentDownloadBPS = last.DownloadBPS
	summary.CurrentUploadBPS = last.UploadBPS
	summary.UnavailableSites = last.UnavailableSites
	summary.TotalAgentSites = last.TotalAgentSites
	if realtime {
		if validSpeedCount > 0 {
			summary.AvgDownloadBPS = sumDownBPS / float64(validSpeedCount)
			summary.AvgUploadBPS = sumUpBPS / float64(validSpeedCount)
		}
		return summary
	}
	effectiveSeconds := end.Sub(start).Seconds()
	if !now.Before(start) && now.Before(end) {
		elapsed := now.Sub(start).Seconds()
		if elapsed < 60 {
			elapsed = 60
		}
		if elapsed < effectiveSeconds {
			effectiveSeconds = elapsed
		}
	}
	if effectiveSeconds > 0 {
		summary.AvgDownloadBPS = float64(summary.TotalBytesOut) / effectiveSeconds
		summary.AvgUploadBPS = float64(summary.TotalBytesIn) / effectiveSeconds
	}
	return summary
}

func (pm *ProxyManager) dashboardTrendWithRealtimeWindow(response *dashboardTrendsResponse, siteID *int64) (*dashboardTrendsResponse, error) {
	window := pm.dashboardRealtimeWindowSnapshot(siteID)
	currentBillingMode := trafficBillingModeLabel(pm.database.currentSystemSettings().TrafficBillingMode)
	if currentBillingMode != response.BillingMode || (window.BillingMode != "" && window.BillingMode != response.BillingMode) {
		return nil, errDashboardTrendPolicyChanged
	}
	// Cache entries are immutable. Refresh only the realtime portion on a copy
	// and obtain its epoch, revision and points from the same locked snapshot.
	current := *response
	current.RealtimePoints = window.Points
	current.RealtimeEpoch, current.RealtimeRevision = window.Epoch, window.Revision
	if current.Mode == "realtime" {
		current.Summary = computeDashboardTrendSummary(window.Points, time.Time{}, time.Time{}, time.Time{}, true)
	}
	return &current, nil
}

func normalizeNICTargetParam(raw string) (string, error) {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == "all" {
		return "all", nil
	}
	if raw == "host" {
		return "host", nil
	}
	if strings.HasPrefix(raw, "node:") {
		id, err := strconv.ParseInt(strings.TrimPrefix(raw, "node:"), 10, 64)
		if err != nil || id <= 0 {
			return "", dashboardTrendValidationError{message: "invalid nic target"}
		}
		return fmt.Sprintf("node:%d", id), nil
	}
	return "", dashboardTrendValidationError{message: "invalid nic target"}
}

// A max-direction plan is evaluated once per machine over the whole window,
// not by adding the larger direction of each individual sample.
func realtimeNICWindowBillable(points []dashboardTrendPoint, target string) int64 {
	type totals struct{ rx, tx int64 }
	byTarget := make(map[string]totals)
	var billed int64
	for _, p := range points {
		if len(p.NICMachineRates) == 0 {
			billed = saturatingAddInt64(billed, p.NICTrafficBytes)
			continue
		}
		for key, r := range p.NICMachineRates {
			if target != "all" && key != target {
				continue
			}
			if r.BillingMode != nicBillingModeMax {
				billed = saturatingAddInt64(billed, r.TrafficBytes)
				continue
			}
			t := byTarget[key]
			t.rx = saturatingAddInt64(t.rx, r.RXBytes)
			t.tx = saturatingAddInt64(t.tx, r.TXBytes)
			byTarget[key] = t
		}
	}
	for _, t := range byTarget {
		billed = saturatingAddInt64(billed, max(t.rx, t.tx))
	}
	return billed
}

func (pm *ProxyManager) overlayDashboardTrendsNIC(base *dashboardTrendsResponse, nicTarget string, now time.Time) (*dashboardTrendsResponse, error) {
	if base == nil || pm == nil || pm.database == nil {
		return base, nil
	}
	normalizedTarget, err := normalizeNICTargetParam(nicTarget)
	if err != nil {
		return nil, err
	}
	out := *base
	out.NICTarget = normalizedTarget
	out.Points = cloneDashboardTrendPoints(base.Points)
	out.RealtimePoints = cloneDashboardTrendPoints(base.RealtimePoints)

	clusterNIC, clusterErr := pm.database.ClusterNICSummary(now)
	if clusterErr == nil {
		out.ClusterNIC = &clusterNIC
	}

	machineModes := make(map[int64]string)
	if clusterErr == nil {
		for _, m := range clusterNIC.Machines {
			if strings.TrimSpace(m.BillingMode) != "" {
				machineModes[m.NodeID] = m.BillingMode
			}
		}
	}

	for i := range out.RealtimePoints {
		out.RealtimePoints[i] = projectRealtimePointForNICTarget(out.RealtimePoints[i], normalizedTarget)
	}

	var machineTotals map[int64]nicTrafficBucket
	var nicCoveredSecTotal float64
	var nicMinutePeakDown, nicMinutePeakUp float64
	if out.Mode != "realtime" && len(out.Points) > 0 && out.BucketSeconds > 0 {
		buckets, totals, queryErr := pm.database.QueryNICTrafficBucketsByMode(normalizedTarget, out.StartMS, out.EndMS, out.BucketSeconds, machineModes)
		if queryErr == nil {
			machineTotals = totals
			meridianBuckets, meridianErr := pm.database.QueryNICMeridianProxyBuckets(normalizedTarget, out.StartMS, out.EndMS, out.BucketSeconds, machineModes)
			nowMS := now.UnixMilli()
			bucketMS := out.BucketSeconds * 1000
			for i := range out.Points {
				pt := &out.Points[i]
				elapsedSec := float64(out.BucketSeconds)
				if pt.BucketEndMS > pt.TimestampMS {
					if span := float64(pt.BucketEndMS-pt.TimestampMS) / 1000.0; span > 0 && span < elapsedSec {
						elapsedSec = span
					}
				}
				if pt.TimestampMS <= nowMS && nowMS < pt.TimestampMS+bucketMS {
					partialSec := float64(nowMS-pt.TimestampMS) / 1000.0
					if partialSec < 60 {
						partialSec = 60
					}
					if partialSec < elapsedSec {
						elapsedSec = partialSec
					}
				}
				if b, ok := buckets[pt.TimestampMS]; ok {
					nicDenom := elapsedSec
					if b.CoveredSeconds >= 60 && b.CoveredSeconds < nicDenom {
						nicDenom = b.CoveredSeconds
					}
					pt.NICRXBytes = b.RXBytes
					pt.NICTXBytes = b.TXBytes
					pt.NICTrafficBytes = b.BillableBytes
					if nicDenom > 0 {
						pt.NICDownloadBPS = float64(b.RXBytes) / nicDenom
						pt.NICUploadBPS = float64(b.TXBytes) / nicDenom
						nicCoveredSecTotal += nicDenom
					}
					if b.PeakRXBPS > nicMinutePeakDown {
						nicMinutePeakDown = b.PeakRXBPS
					}
					if b.PeakTXBPS > nicMinutePeakUp {
						nicMinutePeakUp = b.PeakTXBPS
					}
					pt.NICAvailable = true
				}
				if meridianErr == nil {
					mb := meridianBuckets[pt.TimestampMS]
					mBytes := mb.BillableBytes
					mBPS := float64(0)
					if elapsedSec > 0 {
						mBPS = float64(mb.PayloadBytes) / elapsedSec
					}
					pt.NICMeridianTrafficBytes = &mBytes
					pt.NICMeridianBPS = &mBPS
				}
			}
		}
	}

	// Recompute NIC KPIs onto Summary without altering any proxy summary field.
	var nicTotalTraffic, nicTotalRX, nicTotalTX int64
	var nicPeakDown, nicPeakUp, nicSumDown, nicSumUp float64
	var nicValidCount int
	summaryPoints := out.Points
	if out.Mode == "realtime" {
		summaryPoints = out.RealtimePoints
	}
	for _, pt := range summaryPoints {
		nicTotalTraffic = saturatingAddInt64(nicTotalTraffic, pt.NICTrafficBytes)
		nicTotalRX = saturatingAddInt64(nicTotalRX, pt.NICRXBytes)
		nicTotalTX = saturatingAddInt64(nicTotalTX, pt.NICTXBytes)
		if pt.NICAvailable {
			nicValidCount++
			nicSumDown += pt.NICDownloadBPS
			nicSumUp += pt.NICUploadBPS
			if pt.NICDownloadBPS > nicPeakDown {
				nicPeakDown = pt.NICDownloadBPS
			}
			if pt.NICUploadBPS > nicPeakUp {
				nicPeakUp = pt.NICUploadBPS
			}
		}
	}
	if out.Mode != "realtime" {
		// In multi-minute / multi-hour ranges, report the true 1-minute peak
		// speed rather than a 1-hour smeared average.
		if nicMinutePeakDown > nicPeakDown {
			nicPeakDown = nicMinutePeakDown
		}
		if nicMinutePeakUp > nicPeakUp {
			nicPeakUp = nicMinutePeakUp
		}
	}
	if out.Mode != "realtime" && len(machineTotals) > 0 {
		// Sum per-machine period billable totals so mixed billing modes across
		// machines and max(RX, TX) period ceilings stay mathematically exact.
		var exactTotal int64
		for _, tot := range machineTotals {
			exactTotal = saturatingAddInt64(exactTotal, tot.BillableBytes)
		}
		nicTotalTraffic = exactTotal
	}
	if out.Mode == "realtime" {
		nicTotalTraffic = realtimeNICWindowBillable(out.RealtimePoints, normalizedTarget)
	}
	out.Summary.NICTotalTraffic = nicTotalTraffic
	out.Summary.NICTotalRX = nicTotalRX
	out.Summary.NICTotalTX = nicTotalTX
	out.Summary.NICPeakDownloadBPS = nicPeakDown
	out.Summary.NICPeakUploadBPS = nicPeakUp
	out.Summary.NICAvailable = nicValidCount > 0 || (out.ClusterNIC != nil && out.ClusterNIC.RateAvailable)
	if out.Mode == "realtime" {
		if nicValidCount > 0 {
			out.Summary.NICAvgDownloadBPS = nicSumDown / float64(nicValidCount)
			out.Summary.NICAvgUploadBPS = nicSumUp / float64(nicValidCount)
		}
		if len(out.RealtimePoints) > 0 {
			last := out.RealtimePoints[len(out.RealtimePoints)-1]
			out.Summary.NICCurrentDownloadBPS = last.NICDownloadBPS
			out.Summary.NICCurrentUploadBPS = last.NICUploadBPS
		}
	} else {
		effectiveSec := nicCoveredSecTotal
		if effectiveSec < 60 {
			effectiveSec = float64(out.EndMS-out.StartMS) / 1000.0
			if nowMS := now.UnixMilli(); out.StartMS <= nowMS && nowMS < out.EndMS {
				elapsed := float64(nowMS-out.StartMS) / 1000.0
				if elapsed < 60 {
					elapsed = 60
				}
				if elapsed < effectiveSec {
					effectiveSec = elapsed
				}
			}
		}
		if effectiveSec > 0 {
			out.Summary.NICAvgDownloadBPS = float64(nicTotalRX) / effectiveSec
			out.Summary.NICAvgUploadBPS = float64(nicTotalTX) / effectiveSec
		}
		if len(out.RealtimePoints) > 0 {
			last := out.RealtimePoints[len(out.RealtimePoints)-1]
			out.Summary.NICCurrentDownloadBPS = last.NICDownloadBPS
			out.Summary.NICCurrentUploadBPS = last.NICUploadBPS
		}
	}
	return &out, nil
}

func parseDashboardTrendCustomTime(value string, location *time.Location) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, errors.New("custom trend time is required")
	}
	if location == nil {
		location = time.Local
	}
	parsed, err := time.ParseInLocation("2006-01-02T15:04", value, location)
	if err != nil {
		return time.Time{}, errors.New("custom trend time must use YYYY-MM-DDTHH:MM")
	}
	return parsed, nil
}

func (a *App) handleDashboardTrends(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rangeName := r.URL.Query().Get("range")
	siteText := strings.TrimSpace(r.URL.Query().Get("site_id"))
	var siteID *int64
	if siteText != "" && !strings.EqualFold(siteText, "all") {
		id, err := strconv.ParseInt(siteText, 10, 64)
		if err != nil || id <= 0 {
			a.jsonErr(w, http.StatusBadRequest, "invalid site id")
			return
		}
		if _, err := a.db.GetSite(id); err != nil {
			a.jsonErr(w, http.StatusNotFound, "site not found")
			return
		}
		siteID = &id
	}
	var customWindow []time.Time
	if strings.EqualFold(strings.TrimSpace(rangeName), "custom") {
		location := timezoneLocation(a.db.currentSystemSettings().ScheduleTimezone)
		start, startErr := parseDashboardTrendCustomTime(r.URL.Query().Get("start"), location)
		end, endErr := parseDashboardTrendCustomTime(r.URL.Query().Get("end"), location)
		if startErr != nil || endErr != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid custom trend time; use YYYY-MM-DDTHH:MM")
			return
		}
		customWindow = []time.Time{start, end}
	}
	started := time.Now()
	nicTarget := strings.TrimSpace(r.URL.Query().Get("nic_target"))
	trend, err := a.pm.dashboardTrends(siteID, rangeName, customWindow...)
	if err == nil && (nicTarget != "" || (siteID == nil && trend.Mode == "realtime")) {
		trend, err = a.pm.overlayDashboardTrendsNIC(trend, nicTarget, time.Now())
	}
	if err != nil {
		var validationErr dashboardTrendValidationError
		if errors.As(err, &validationErr) {
			a.jsonErr(w, http.StatusBadRequest, validationErr.Error())
			return
		}
		a.jsonErr(w, http.StatusInternalServerError, "load dashboard trends failed")
		return
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		logDashboardSlow("/api/dashboard-trends", elapsed)
	}
	w.Header().Set("Server-Timing", "trend;dur="+formatTimingDuration(time.Since(started)))
	a.jsonOK(w, trend)
}
