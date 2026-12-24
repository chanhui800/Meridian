package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
)

type TrafficLog struct {
	ID            int64  `json:"id"`
	SiteID        int64  `json:"site_id"`
	BytesIn       int64  `json:"bytes_in"`
	BytesOut      int64  `json:"bytes_out"`
	CacheBytesOut int64  `json:"cache_bytes_out,omitempty"`
	Requests      int64  `json:"requests"`
	RecordedAt    string `json:"recorded_at"`
	// RecordedAtMS is the local wall-clock bucket represented as an epoch in
	// the server's local timezone. traffic_logs intentionally stores wall-clock
	// text for backwards compatibility, so clients must not interpret the
	// driver's RFC3339/Z rendering as a UTC instant.
	RecordedAtMS int64 `json:"recorded_at_ms,omitempty"`
}

// SiteTraffic is the authoritative per-site traffic state: the persisted
// baseline plus in-memory pending bytes. TrafficUsed is always
// the configured billing projection of persisted and pending raw directions.
type SiteTraffic struct {
	ID                      int64  `json:"id"`
	Name                    string `json:"name"`
	Running                 bool   `json:"running"`
	TrafficQuota            int64  `json:"traffic_quota"`
	PersistedTraffic        int64  `json:"persisted_traffic"`
	BytesIn                 int64  `json:"bytes_in"`
	BytesOut                int64  `json:"bytes_out"`
	CacheBytesOut           int64  `json:"cache_bytes_out,omitempty"`
	CumulativeBytesIn       int64  `json:"cumulative_bytes_in"`
	CumulativeBytesOut      int64  `json:"cumulative_bytes_out"`
	CumulativeCacheBytesOut int64  `json:"cumulative_cache_bytes_out,omitempty"`
	TrafficUsed             int64  `json:"traffic_used"`
	MonthlyTraffic          int64  `json:"monthly_traffic"`
	Requests                int64  `json:"requests"`
	SampledAtMS             int64  `json:"sampled_at_ms,omitempty"`
	// AgentSampledAtMS is the timestamp captured on the remote Agent. It is
	// separate from SampledAtMS, which is the Controller receive timestamp.
	AgentSampledAtMS      int64   `json:"agent_sampled_at_ms,omitempty"`
	AgentDownloadBPS      float64 `json:"agent_download_bps,omitempty"`
	AgentUploadBPS        float64 `json:"agent_upload_bps,omitempty"`
	AgentRateValid        bool    `json:"agent_rate_valid,omitempty"`
	CacheSizeBytes        int64   `json:"cache_size_bytes,omitempty"`
	AgentRuntime          bool    `json:"agent_runtime,omitempty"`
	AgentReceivedAtMS     int64   `json:"agent_received_at_ms,omitempty"`
	AgentRateReceivedAtMS int64   `json:"agent_rate_received_at_ms,omitempty"`
	AgentCounterDomain    uint64  `json:"-"`
	AgentNodeID           int64   `json:"agent_node_id,omitempty"`
	AgentReportSessionID  string  `json:"-"`
	AgentCounterEpoch     uint64  `json:"-"`
}

type RealtimeTelemetryStatus struct {
	AgentSites        int   `json:"agent_sites"`
	StaleSites        int   `json:"stale_sites"`
	LastReceivedAtMS  int64 `json:"last_received_at_ms,omitempty"`
	LastSampledAtMS   int64 `json:"last_sampled_at_ms,omitempty"`
	MaxReceiveDelayMS int64 `json:"max_receive_delay_ms,omitempty"`
}

// TrafficSnapshot is the single authoritative global traffic payload shared by
// /api/dashboard, /api/traffic/overview and SSE events.
type TrafficSnapshot struct {
	TotalSites           int                      `json:"total_sites"`
	OnlineSites          int                      `json:"online_sites"`
	RunningSites         int                      `json:"running_sites"`
	TotalTraffic         int64                    `json:"total_traffic"`
	MonthlyTraffic       int64                    `json:"monthly_traffic"`
	MonthlyRequests      int64                    `json:"monthly_requests"`
	BillingMode          string                   `json:"billing_mode"`
	TrafficResetDay      int                      `json:"traffic_reset_day"`
	TotalRequests        int64                    `json:"total_requests"`
	UptimeSeconds        int64                    `json:"uptime_seconds"`
	PanelDomain          string                   `json:"panel_domain,omitempty"`
	PanelAccessURL       string                   `json:"panel_access_url,omitempty"`
	GeneratedAtMS        int64                    `json:"generated_at_ms"`
	LiveSites            []SiteTraffic            `json:"live_sites"`
	RealtimeTrend        *dashboardTrendPoint     `json:"realtime_trend,omitempty"`
	RealtimeEpoch        string                   `json:"realtime_epoch,omitempty"`
	RealtimeRevision     uint64                   `json:"realtime_revision,omitempty"`
	RealtimeBaseRevision uint64                   `json:"realtime_base_revision,omitempty"`
	RealtimeUpdates      []dashboardTrendPoint    `json:"realtime_updates,omitempty"`
	RealtimeTelemetry    *RealtimeTelemetryStatus `json:"realtime_telemetry,omitempty"`
	ClusterNIC           *ClusterNICSummary       `json:"cluster_nic,omitempty"`
}

// NodeSiteLiveTraffic is the last persisted runtime sample from an applied
// Agent. The dashboard overlays it after taking the local proxy snapshot.
type NodeSiteLiveTraffic struct {
	SiteID                   int64
	NodeID                   int64
	Running                  bool
	CumulativeBytesIn        int64
	CumulativeBytesOut       int64
	CumulativeCacheBytesOut  int64
	PersistedBytesIn         int64
	PersistedBytesOut        int64
	PersistedCacheBytesOut   int64
	Requests                 int64
	PersistedRequests        int64
	PersistedReportSessionID string
	PersistedCounterEpoch    uint64
	SampledAtMS              int64
	AgentSampledAtMS         int64
	ReceivedAtMS             int64
	DownloadBPS              float64
	UploadBPS                float64
	RateValid                bool
	RateReceivedAtMS         int64
	CounterDomain            uint64
	ReportSessionID          string
	CounterEpoch             uint64
	CacheSizeBytes           int64
}

// TrafficHistory is the single-site envelope returned by
// /api/traffic/{id}/snapshot: an atomically captured live snapshot plus the
// log window with pending bytes and requests merged into the current-minute bucket.
type TrafficHistory struct {
	Snapshot    SiteTraffic  `json:"snapshot"`
	Logs        []TrafficLog `json:"logs"`
	BillingMode string       `json:"billing_mode"`
}

func (d *DB) AddTraffic(siteID, bytesIn, bytesOut int64) {
	if err := d.addTraffic(siteID, bytesIn, bytesOut); err != nil {
		log.Printf("[traffic] failed to persist usage for site %d: %v", siteID, err)
	}
}

func (d *DB) addTraffic(siteID, bytesIn, bytesOut int64) error {
	return d.addTrafficWithRequests(siteID, bytesIn, bytesOut, 0)
}

func trafficMinuteBucket(now time.Time) string {
	nowLocal := now.In(time.Local)
	return time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), nowLocal.Hour(), nowLocal.Minute(), 0, 0, time.Local).Format("2006-01-02 15:04:05")
}

// trafficWallClockMillis converts the wall-clock bucket text stored in
// traffic_logs into an epoch using the server's local timezone. The SQLite
// driver may render the same text as RFC3339 with a trailing Z, but that Z is
// not the original instant; it is only the driver's representation of a
// timezone-less DATETIME value.
func trafficWallClockMillis(recordedAt string) int64 {
	t, err := time.Parse(time.RFC3339Nano, recordedAt)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02 15:04:05", recordedAt, time.Local)
	}
	if err != nil {
		return 0
	}
	wall := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
	return wall.UnixMilli()
}

func (d *DB) addTrafficWithRequests(siteID, bytesIn, bytesOut, requests int64) error {
	return d.addTrafficWithRequestsAndCacheAt(siteID, bytesIn, bytesOut, 0, requests, time.Now())
}

func (d *DB) addTrafficWithRequestsAndCache(siteID, bytesIn, bytesOut, cacheBytesOut, requests int64) error {
	return d.addTrafficWithRequestsAndCacheAt(siteID, bytesIn, bytesOut, cacheBytesOut, requests, time.Now())
}

func (d *DB) addTrafficWithRequestsAt(siteID, bytesIn, bytesOut, requests int64, now time.Time) error {
	return d.addTrafficWithRequestsAndCacheAt(siteID, bytesIn, bytesOut, 0, requests, now)
}

func (d *DB) addTrafficWithRequestsAndCacheAt(siteID, bytesIn, bytesOut, cacheBytesOut, requests int64, now time.Time) error {
	if cacheBytesOut < 0 {
		cacheBytesOut = 0
	}
	if cacheBytesOut > bytesOut {
		cacheBytesOut = bytesOut
	}
	minute := trafficMinuteBucket(now)
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO traffic_logs (site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at, recorded_at_ms)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(site_id, recorded_at) DO UPDATE SET
			local_bytes_in = CASE WHEN traffic_logs.local_bytes_in > 9223372036854775807 - excluded.bytes_in THEN 9223372036854775807 ELSE traffic_logs.local_bytes_in + excluded.bytes_in END,
			local_bytes_out = CASE WHEN traffic_logs.local_bytes_out > 9223372036854775807 - excluded.bytes_out THEN 9223372036854775807 ELSE traffic_logs.local_bytes_out + excluded.bytes_out END,
			local_cache_out = CASE WHEN traffic_logs.local_cache_out > 9223372036854775807 - excluded.cache_bytes_out THEN 9223372036854775807 ELSE traffic_logs.local_cache_out + excluded.cache_bytes_out END,
			bytes_in = CASE WHEN traffic_logs.bytes_in > 9223372036854775807 - excluded.bytes_in THEN 9223372036854775807 ELSE traffic_logs.bytes_in + excluded.bytes_in END,
			bytes_out = CASE WHEN traffic_logs.bytes_out > 9223372036854775807 - excluded.bytes_out THEN 9223372036854775807 ELSE traffic_logs.bytes_out + excluded.bytes_out END,
			cache_bytes_out = CASE WHEN traffic_logs.cache_bytes_out > 9223372036854775807 - excluded.cache_bytes_out THEN 9223372036854775807 ELSE traffic_logs.cache_bytes_out + excluded.cache_bytes_out END,
			requests = CASE WHEN traffic_logs.requests > 9223372036854775807 - excluded.requests THEN 9223372036854775807 ELSE traffic_logs.requests + excluded.requests END`,
		siteID, bytesIn, bytesOut, cacheBytesOut, requests, minute, trafficWallClockMillis(minute),
	); err != nil {
		return err
	}

	// Request-only checkpoints must not issue a no-op traffic_used update. In
	// addition to avoiding unnecessary writes, lifecycle shutdown relies on the
	// pre-close request-count checkpoint remaining independent from a later
	// byte-persistence failure after ingress has irreversibly closed.
	if bytesIn != 0 || bytesOut != 0 || cacheBytesOut != 0 {
		if !d.edgeEphemeral {
			if err := resetHostTrafficCycleTx(tx, now, d.currentSystemSettings().ScheduleTimezone); err != nil {
				return err
			}
			if err := addMachineProxyTrafficTx(tx, 0, bytesIn, bytesOut, cacheBytesOut, now.UnixMilli()); err != nil {
				return err
			}
		}
		totalBytes := saturatingAddInt64(bytesIn, bytesOut)
		if _, err := tx.Exec(
			`UPDATE sites SET
				traffic_used=CASE WHEN traffic_used > 9223372036854775807 - ? THEN 9223372036854775807 ELSE traffic_used + ? END,
				traffic_used_in=CASE WHEN traffic_used_in > 9223372036854775807 - ? THEN 9223372036854775807 ELSE traffic_used_in + ? END,
				traffic_used_out=CASE WHEN traffic_used_out > 9223372036854775807 - ? THEN 9223372036854775807 ELSE traffic_used_out + ? END,
				traffic_used_cache_out=CASE WHEN traffic_used_cache_out > 9223372036854775807 - ? THEN 9223372036854775807 ELSE traffic_used_cache_out + ? END,
				updated_at=CURRENT_TIMESTAMP WHERE id=?`,
			totalBytes, totalBytes, bytesIn, bytesIn, bytesOut, bytesOut, cacheBytesOut, cacheBytesOut, siteID,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (d *DB) GetTrafficLogs(siteID int64, hours int) ([]TrafficLog, error) {
	rows, err := d.db.Query(
		"SELECT id, site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at, recorded_at_ms FROM traffic_logs WHERE site_id=? AND (recorded_at_ms>=? OR (recorded_at_ms=0 AND recorded_at>=?)) ORDER BY recorded_at_ms, recorded_at",
		siteID, time.Now().Add(-time.Duration(hours)*time.Hour).UnixMilli(), time.Now().Add(-time.Duration(hours)*time.Hour).Format("2006-01-02 15:04:05"),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var logs []TrafficLog
	for rows.Next() {
		var l TrafficLog
		if err := rows.Scan(&l.ID, &l.SiteID, &l.BytesIn, &l.BytesOut, &l.CacheBytesOut, &l.Requests, &l.RecordedAt, &l.RecordedAtMS); err != nil {
			return nil, err
		}
		if l.RecordedAtMS == 0 {
			l.RecordedAtMS = trafficWallClockMillis(l.RecordedAt)
		}
		logs = append(logs, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if logs == nil {
		logs = []TrafficLog{}
	}
	nodeRows, err := d.db.Query("SELECT id,site_id,bytes_in,bytes_out,cache_bytes_out,requests,recorded_at_ms FROM node_site_traffic_logs WHERE site_id=? AND recorded_at_ms>=? ORDER BY recorded_at_ms", siteID, time.Now().Add(-time.Duration(hours)*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer nodeRows.Close()
	for nodeRows.Next() {
		var l TrafficLog
		if err := nodeRows.Scan(&l.ID, &l.SiteID, &l.BytesIn, &l.BytesOut, &l.CacheBytesOut, &l.Requests, &l.RecordedAtMS); err != nil {
			return nil, err
		}
		l.RecordedAt = time.UnixMilli(l.RecordedAtMS).In(time.Local).Format("2006-01-02 15:04:05")
		logs = append(logs, l)
	}
	if err := nodeRows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].RecordedAtMS < logs[j].RecordedAtMS })
	return logs, nil
}

// SumTrafficSince returns persisted billable traffic. A zero boundary uses
// lifetime counters, which remain intact after old history is pruned. The log
// table stores local wall-clock buckets for backwards compatibility. Use the
// same text format as trafficMinuteBucket instead of UTC serialization.
// saturatingSQLSum builds an exact 64-bit saturating SUM expression for
// non-negative SQLite INTEGER columns. Unlike binary '+', SQLite's SUM()
// aggregate aborts with "integer overflow" instead of promoting to REAL when
// summing multiple integer rows whose total exceeds math.MaxInt64.
func saturatingSQLSum(col string) string {
	hi := "COALESCE(SUM(CAST(" + col + " AS INTEGER) >> 32), 0)"
	lo := "COALESCE(SUM(CAST(" + col + " AS INTEGER) & 4294967295), 0)"
	return "CASE WHEN " + hi + " + (" + lo + " >> 32) > 2147483647 THEN 9223372036854775807 ELSE ((" + hi + " + (" + lo + " >> 32)) << 32) | (" + lo + " & 4294967295) END"
}

func (d *DB) SumTrafficSince(start time.Time, billingMode string) (int64, error) {
	if start.IsZero() {
		bySite, err := d.SumTrafficSinceBySite(start, billingMode)
		if err != nil {
			return 0, err
		}
		var total int64
		for _, used := range bySite {
			total = saturatingAddInt64(total, used)
		}
		return total, nil
	}
	var bytesIn, bytesOut, cacheBytesOut int64
	startMS := start.UnixMilli()
	startText := start.In(time.Local).Format("2006-01-02 15:04:05")
	err := d.db.QueryRow(`
		WITH source AS (
			SELECT bytes_in, bytes_out, cache_bytes_out
			FROM traffic_logs
			WHERE recorded_at_ms >= ? OR (recorded_at_ms = 0 AND recorded_at >= ?)
			UNION ALL
			SELECT bytes_in, bytes_out, cache_bytes_out
			FROM node_site_traffic_logs
			WHERE recorded_at_ms >= ?
		)
		SELECT `+saturatingSQLSum("bytes_in")+`, `+saturatingSQLSum("bytes_out")+`, `+saturatingSQLSum("cache_bytes_out")+`
		FROM source
	`, startMS, startText, startMS).Scan(&bytesIn, &bytesOut, &cacheBytesOut)
	return trafficBillableBytesWithCache(billingMode, bytesIn, bytesOut, cacheBytesOut), err
}

// SumTrafficSinceBySite returns the same billing-mode projection as
// SumTrafficSince, grouped by site so dashboards can show each node's current
// month usage without issuing one query per site.
func (d *DB) SumTrafficSinceBySite(start time.Time, billingMode string) (map[int64]int64, error) {
	return d.cachedTrafficSinceBySite(start, billingMode)
}

// SumRequestsSince returns persisted request counts in a time range. Request
// totals use the same Controller and Agent ledgers as the dashboard trend.
func (d *DB) SumRequestsSince(start time.Time) (int64, error) {
	return d.cachedRequestTotalSince(start)
}

type trafficTotalsQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryTrafficSinceBySite(ctx context.Context, queryer trafficTotalsQueryer, start time.Time, billingMode string) (map[int64]int64, error) {
	if start.IsZero() {
		return queryLifetimeTrafficBySite(ctx, queryer, billingMode)
	}
	startMS := start.UnixMilli()
	startText := start.In(time.Local).Format("2006-01-02 15:04:05")
	rows, err := queryer.QueryContext(ctx, `
		WITH source AS (
			SELECT site_id, bytes_in, bytes_out, cache_bytes_out
			FROM traffic_logs
			WHERE recorded_at_ms >= ? OR (recorded_at_ms = 0 AND recorded_at >= ?)
			UNION ALL
			SELECT site_id, bytes_in, bytes_out, cache_bytes_out
			FROM node_site_traffic_logs
			WHERE recorded_at_ms >= ?
		)
		SELECT site_id, `+saturatingSQLSum("bytes_in")+`, `+saturatingSQLSum("bytes_out")+`, `+saturatingSQLSum("cache_bytes_out")+`
		FROM source
		GROUP BY site_id
	`, startMS, startText, startMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]int64)
	for rows.Next() {
		var siteID, bytesIn, bytesOut, cacheBytesOut int64
		if err := rows.Scan(&siteID, &bytesIn, &bytesOut, &cacheBytesOut); err != nil {
			return nil, err
		}
		result[siteID] = trafficBillableBytesWithCache(billingMode, bytesIn, bytesOut, cacheBytesOut)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func queryLifetimeTrafficBySite(ctx context.Context, queryer trafficTotalsQueryer, billingMode string) (map[int64]int64, error) {
	rows, err := queryer.QueryContext(ctx, "SELECT id, traffic_used, traffic_used_in, traffic_used_out, traffic_used_cache_out FROM sites")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]int64)
	for rows.Next() {
		var site Site
		if err := rows.Scan(&site.ID, &site.TrafficUsed, &site.TrafficUsedIn, &site.TrafficUsedOut, &site.TrafficUsedCacheOut); err != nil {
			return nil, err
		}
		bytesIn, bytesOut := siteTrafficDirections(site)
		result[site.ID] = trafficBillableBytesWithCache(billingMode, bytesIn, bytesOut, site.TrafficUsedCacheOut)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// SumTrafficSinceForSite returns the billable bytes for one site and cycle.
// Directional columns remain raw so changing the billing mode never destroys
// the information needed to recalculate the current cycle.
func (d *DB) SumTrafficSinceForSite(siteID int64, start time.Time, billingMode string) (int64, error) {
	return sumTrafficSinceForSiteQuery(d.db, siteID, start, billingMode)
}

// sumTrafficSinceForSiteTx is the transaction-scoped equivalent used while
// building an Agent route snapshot. Keeping the usage read in that snapshot
// transaction makes the quota baseline consistent with the site assignment
// and avoids a second connection racing a telemetry flush.
func sumTrafficSinceForSiteTx(tx *sql.Tx, siteID int64, start time.Time, billingMode string) (int64, error) {
	if tx == nil {
		return 0, errors.New("nil traffic transaction")
	}
	return sumTrafficSinceForSiteQuery(tx, siteID, start, billingMode)
}

type trafficQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

func sumTrafficSinceForSiteQuery(queryer trafficQueryer, siteID int64, start time.Time, billingMode string) (int64, error) {
	if start.IsZero() {
		var site Site
		err := queryer.QueryRow("SELECT traffic_used, traffic_used_in, traffic_used_out, traffic_used_cache_out FROM sites WHERE id=?", siteID).
			Scan(&site.TrafficUsed, &site.TrafficUsedIn, &site.TrafficUsedOut, &site.TrafficUsedCacheOut)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		bytesIn, bytesOut := siteTrafficDirections(site)
		return trafficBillableBytesWithCache(billingMode, bytesIn, bytesOut, site.TrafficUsedCacheOut), nil
	}
	var bytesIn, bytesOut, cacheBytesOut int64
	startMS := start.UnixMilli()
	startText := start.In(time.Local).Format("2006-01-02 15:04:05")
	err := queryer.QueryRow(`
		WITH source AS (
			SELECT bytes_in, bytes_out, cache_bytes_out
			FROM traffic_logs
			WHERE site_id=? AND (recorded_at_ms >= ? OR (recorded_at_ms = 0 AND recorded_at >= ?))
			UNION ALL
			SELECT bytes_in, bytes_out, cache_bytes_out
			FROM node_site_traffic_logs
			WHERE site_id=? AND recorded_at_ms >= ?
		)
		SELECT `+saturatingSQLSum("bytes_in")+`, `+saturatingSQLSum("bytes_out")+`, `+saturatingSQLSum("cache_bytes_out")+`
		FROM source
		`, siteID, startMS, startText, siteID, startMS).Scan(&bytesIn, &bytesOut, &cacheBytesOut)
	return trafficBillableBytesWithCache(billingMode, bytesIn, bytesOut, cacheBytesOut), err
}

// NodeSiteLiveTrafficSnapshot returns the last Agent sample for each site
// whose applied node is currently serving it. During a scheduler transition
// the applied node remains authoritative until DNS and config converge.
func (d *DB) NodeSiteLiveTrafficSnapshot(now time.Time) (map[int64]NodeSiteLiveTraffic, error) {
	rows, err := d.db.Query(`
		SELECT
			sch.site_id,
			sch.applied_node_id,
			COALESCE(c.last_bytes_in, 0),
			COALESCE(c.last_bytes_out, 0),
			COALESCE(c.last_cache_bytes_out, 0),
			COALESCE(c.last_request_count, sch.agent_request_count, 0),
			COALESCE(c.last_request_count, 0),
			COALESCE(c.report_session_id, ''),
			COALESCE(c.boot_id, ''),
			COALESCE(c.cache_size_bytes, 0),
			COALESCE(c.updated_at_ms, 0),
			COALESCE(n.last_seen_at_ms, 0),
			COALESCE(n.enabled, 0),
			COALESCE(n.agent_listener_error, ''),
			COALESCE(sch.dns_status, ''),
			COALESCE(n.active_agent_session_id, ''),
			COALESCE(n.last_report_session_id, '')
		FROM site_node_schedules sch
		JOIN sites s ON s.id=sch.site_id
		JOIN control_nodes n ON n.id=sch.applied_node_id
		LEFT JOIN node_site_counters c
			ON c.site_id=sch.site_id AND c.node_id=sch.applied_node_id
		WHERE sch.enabled=1 AND s.enabled=1 AND sch.applied_node_id IS NOT NULL
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]NodeSiteLiveTraffic)
	liveOverlay := d.nodeLiveTrafficOverlay(now)
	for rows.Next() {
		var value NodeSiteLiveTraffic
		var nodeLastSeenMS int64
		var nodeEnabled int
		var listenerError, dnsStatus, activeSession, reportedSession, persistedBootID string
		if err := rows.Scan(&value.SiteID, &value.NodeID, &value.CumulativeBytesIn, &value.CumulativeBytesOut, &value.CumulativeCacheBytesOut, &value.Requests, &value.PersistedRequests, &value.PersistedReportSessionID, &persistedBootID, &value.CacheSizeBytes, &value.SampledAtMS, &nodeLastSeenMS, &nodeEnabled, &listenerError, &dnsStatus, &activeSession, &reportedSession); err != nil {
			return nil, err
		}
		value.PersistedBytesIn = value.CumulativeBytesIn
		value.PersistedBytesOut = value.CumulativeBytesOut
		value.PersistedCacheBytesOut = value.CumulativeCacheBytesOut
		if separator := strings.LastIndexByte(persistedBootID, ':'); separator >= 0 {
			value.PersistedCounterEpoch, _ = strconv.ParseUint(persistedBootID[separator+1:], 10, 64)
		}
		liveKey := nodeLiveTrafficKey{nodeID: value.NodeID, siteID: value.SiteID}
		// The overlay orders both report channels by capture sequence. A
		// delayed full report can have a newer database receive timestamp
		// without containing newer counters. Session changes still invalidate
		// the old overlay before the new Agent's first sample arrives.
		if live, ok := liveOverlay[liveKey]; ok && (activeSession == "" || activeSession == live.reportSessionID) {
			value.CumulativeBytesIn = live.CumulativeBytesIn
			value.CumulativeBytesOut = live.CumulativeBytesOut
			value.CumulativeCacheBytesOut = live.CumulativeCacheBytesOut
			value.Requests = live.Requests
			value.SampledAtMS = live.SampledAtMS
			value.AgentSampledAtMS = live.AgentSampledAtMS
			value.ReceivedAtMS = live.ReceivedAtMS
			value.DownloadBPS = live.DownloadBPS
			value.UploadBPS = live.UploadBPS
			value.RateValid = live.RateValid
			value.RateReceivedAtMS = live.RateReceivedAtMS
			value.CounterDomain = live.CounterDomain
			value.ReportSessionID = live.reportSessionID
			value.CounterEpoch = live.CounterEpoch
		}
		nodeFresh := nodeLastSeenMS > 0 && now.Sub(time.UnixMilli(nodeLastSeenMS)) <= nodeOnlineWindow &&
			(activeSession == "" || activeSession == reportedSession)
		siteFresh := value.SampledAtMS > 0 && now.Sub(time.UnixMilli(value.SampledAtMS)) <= nodeOnlineWindow
		value.Running = nodeEnabled != 0 && nodeFresh && siteFresh && strings.TrimSpace(listenerError) == "" && strings.EqualFold(strings.TrimSpace(dnsStatus), "active")
		result[value.SiteID] = value
	}
	return result, rows.Err()
}

// GetTrafficTrendLogs returns traffic rows in the requested wall-clock window.
// Rows are bounded to the selected range and grouped into the dashboard bucket
// by GetTrafficTrendLogsGrouped without changing the persisted schema.
func (d *DB) GetTrafficTrendLogs(siteID *int64, start, end time.Time) ([]TrafficLog, error) {
	return d.GetTrafficTrendLogsGrouped(siteID, start, end, time.Minute)
}

type trafficTrendRowsQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func queryTrafficTrendLogsGrouped(queryer trafficTrendRowsQueryer, siteID *int64, start, end time.Time, bucket time.Duration) ([]TrafficLog, error) {
	bucketMS := bucket.Milliseconds()
	if bucketMS < 1 {
		bucketMS = time.Minute.Milliseconds()
	}
	startMS, endMS := start.UnixMilli(), end.UnixMilli()
	query := `WITH source AS (
		SELECT site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at_ms FROM traffic_logs WHERE recorded_at_ms>=? AND recorded_at_ms<?
		UNION ALL
		SELECT site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at_ms FROM node_site_traffic_logs WHERE recorded_at_ms>=? AND recorded_at_ms<?
	), bucketed AS (
		SELECT site_id, bytes_in, bytes_out, cache_bytes_out, requests,
			(? + ((recorded_at_ms - ?) / ?) * ?) AS bucket_ms
		FROM source
	)
	SELECT site_id, ` + saturatingSQLSum("bytes_in") + `, ` + saturatingSQLSum("bytes_out") + `, ` + saturatingSQLSum("cache_bytes_out") + `, ` + saturatingSQLSum("requests") + `, bucket_ms
	FROM bucketed`
	args := []any{startMS, endMS, startMS, endMS, startMS, startMS, bucketMS, bucketMS}
	if siteID != nil {
		query += " WHERE site_id=?"
		args = append(args, *siteID)
	}
	query += " GROUP BY site_id, bucket_ms ORDER BY bucket_ms, site_id"
	rows, err := queryer.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	logs := make([]TrafficLog, 0)
	for rows.Next() {
		var l TrafficLog
		if err := rows.Scan(&l.SiteID, &l.BytesIn, &l.BytesOut, &l.CacheBytesOut, &l.Requests, &l.RecordedAtMS); err != nil {
			return nil, err
		}
		l.RecordedAt = time.UnixMilli(l.RecordedAtMS).In(time.Local).Format("2006-01-02 15:04:05")
		logs = append(logs, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Include any legacy traffic_logs rows whose recorded_at_ms is still 0 so
	// historical trends match SumTrafficSince / SumRequestsSince exactly.
	startText := start.In(time.Local).Format("2006-01-02 15:04:05")
	endText := end.In(time.Local).Format("2006-01-02 15:04:05")
	legacyQuery := "SELECT site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at FROM traffic_logs WHERE recorded_at_ms=0 AND recorded_at>=? AND recorded_at<?"
	legacyArgs := []any{startText, endText}
	if siteID != nil {
		legacyQuery += " AND site_id=?"
		legacyArgs = append(legacyArgs, *siteID)
	}
	legacyRows, err := queryer.Query(legacyQuery, legacyArgs...)
	if err != nil {
		return nil, err
	}
	defer legacyRows.Close()
	for legacyRows.Next() {
		var l TrafficLog
		if err := legacyRows.Scan(&l.SiteID, &l.BytesIn, &l.BytesOut, &l.CacheBytesOut, &l.Requests, &l.RecordedAt); err != nil {
			return nil, err
		}
		wallMS := trafficWallClockMillis(l.RecordedAt)
		if wallMS < startMS || wallMS >= endMS {
			continue
		}
		l.RecordedAtMS = startMS + ((wallMS-startMS)/bucketMS)*bucketMS
		l.RecordedAt = time.UnixMilli(l.RecordedAtMS).In(time.Local).Format("2006-01-02 15:04:05")
		logs = append(logs, l)
	}
	if err := legacyRows.Err(); err != nil {
		return nil, err
	}
	return logs, nil
}

// GetTrafficTrendLogsGrouped aggregates both controller and node traffic at
// the requested bucket in SQLite, keeping long dashboard ranges out of the Go
// heap. The returned rows are already ordered and can be fed directly to the
// dashboard bucket merger.
func (d *DB) GetTrafficTrendLogsGrouped(siteID *int64, start, end time.Time, bucket time.Duration) ([]TrafficLog, error) {
	return queryTrafficTrendLogsGrouped(d.db, siteID, start, end, bucket)
}

// GetTrafficTrendLogsGroupedSnapshot reads trend rows and the Agent counter
// baselines from one SQLite read transaction. The baseline timestamp is the
// exact moment the last full report was committed, rather than the HTTP
// request wall clock, so the dashboard can merge the live tail without a gap.
func (d *DB) GetTrafficTrendLogsGroupedSnapshot(siteID *int64, start, end time.Time, bucket time.Duration) ([]TrafficLog, map[int64]dashboardTrendBaseline, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	logs, err := queryTrafficTrendLogsGrouped(tx, siteID, start, end, bucket)
	if err != nil {
		return nil, nil, err
	}
	query := `SELECT c.site_id, c.last_bytes_in, c.last_bytes_out, c.last_request_count, c.updated_at_ms
		FROM node_site_counters c
		JOIN site_node_schedules sch ON sch.site_id=c.site_id AND sch.applied_node_id=c.node_id
		JOIN sites s ON s.id=c.site_id
		WHERE sch.enabled=1 AND s.enabled=1 AND c.updated_at_ms>0`
	args := make([]any, 0, 1)
	if siteID != nil {
		query += " AND c.site_id=?"
		args = append(args, *siteID)
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, nil, err
	}
	baselines := make(map[int64]dashboardTrendBaseline)
	for rows.Next() {
		var siteIDValue int64
		var baseline dashboardTrendBaseline
		if err := rows.Scan(&siteIDValue, &baseline.BytesIn, &baseline.BytesOut, &baseline.Requests, &baseline.SampledAtMS); err != nil {
			rows.Close()
			return nil, nil, err
		}
		baselines[siteIDValue] = baseline
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return logs, baselines, nil
}

// trafficLogRetention keeps minute-bucket rows for slightly longer than the
// largest dashboard trend window (366 days) while bounding table growth.
// Cycle and lifetime accounting live on the site/node rows and the persisted
// baselines, not in these history tables.
const trafficLogRetention = 400 * 24 * time.Hour

// trafficLogPruneInterval throttles the retention sweep to once a day; the
// DELETE is index-supported but still unnecessary work on every writer tick.
const trafficLogPruneInterval = 24 * time.Hour

// pruneTrafficLogs bounds traffic_logs and node_site_traffic_logs, which are
// written once per site/node per minute and previously grew without limit —
// eventually pushing the database past the backup size cap so exports failed
// exactly when a backup was most needed.
func (d *DB) pruneTrafficLogs(now time.Time) error {
	last := d.lastTrafficPruneMS.Load()
	if last != 0 && now.Sub(time.UnixMilli(last)) < trafficLogPruneInterval {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoffMS := now.Add(-trafficLogRetention).UnixMilli()
	if _, err := tx.Exec("DELETE FROM traffic_logs WHERE recorded_at_ms>0 AND recorded_at_ms<?", cutoffMS); err != nil {
		return err
	}
	// Legacy rows written before recorded_at_ms existed only carry the
	// DATETIME column and would otherwise be retained forever.
	cutoffText := now.Add(-trafficLogRetention).In(time.Local).Format("2006-01-02 15:04:05")
	if _, err := tx.Exec("DELETE FROM traffic_logs WHERE recorded_at_ms=0 AND recorded_at<?", cutoffText); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_traffic_logs WHERE recorded_at_ms<?", cutoffMS); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.lastTrafficPruneMS.Store(now.UnixMilli())
	return nil
}
