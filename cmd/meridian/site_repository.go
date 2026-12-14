package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errInvalidSiteOrder = errors.New("invalid site order")

type Site struct {
	ID                          int64                `json:"id"`
	SortOrder                   int64                `json:"sort_order"`
	Name                        string               `json:"name"`
	IconName                    string               `json:"icon_name"`
	IconURL                     string               `json:"icon_url"`
	ListenPort                  int                  `json:"listen_port"`
	PublicHost                  string               `json:"public_host"`
	PathPrefix                  string               `json:"path_prefix"`
	IngressMode                 string               `json:"ingress_mode"`
	UpstreamMode                string               `json:"upstream_mode,omitempty"`
	TargetURL                   string               `json:"target_url"`
	PrimaryLineName             string               `json:"primary_line_name"`
	PlaybackTargetURL           string               `json:"playback_target_url"`
	PlaybackMode                string               `json:"playback_mode"`
	MainVideoStreamMode         string               `json:"main_video_stream_mode"`
	FailoverTargets             string               `json:"-"`
	FailoverTargetList          []string             `json:"failover_targets"`
	StoredFailoverLines         string               `json:"-"`
	FailoverLines               []FailoverLine       `json:"failover_lines"`
	StreamHosts                 string               `json:"-"`
	StreamHostList              []string             `json:"stream_hosts"`
	UAMode                      string               `json:"ua_mode"`
	CustomUserAgent             string               `json:"custom_user_agent"`
	CustomClient                string               `json:"custom_client"`
	CustomVersion               string               `json:"custom_version"`
	ClientIPMode                string               `json:"client_ip_mode"`
	StoredUpstreamHeaders       string               `json:"-"`
	UpstreamHeaders             []UpstreamHeaderView `json:"upstream_headers"`
	DynamicPolicyRevision       int64                `json:"dynamic_policy_revision"`
	AssetCacheEnabled           bool                 `json:"asset_cache_enabled"`
	AssetCacheTTLSec            int                  `json:"asset_cache_ttl_sec"`
	AssetCacheMaxBytes          int64                `json:"asset_cache_max_bytes"`
	AssetCacheRules             string               `json:"asset_cache_rules"`
	WatchHistoryEnabled         bool                 `json:"watch_history_enabled"`
	AccountRetentionDays        int                  `json:"account_retention_days"`
	AccountRetentionStartedMS   int64                `json:"account_retention_started_at_ms"`
	AccountRetentionCompletedMS int64                `json:"account_retention_last_completed_at_ms"`
	MediaMovieCount             int64                `json:"media_movie_count"`
	MediaSeriesCount            int64                `json:"media_series_count"`
	MediaEpisodeCount           int64                `json:"media_episode_count"`
	MediaCountUpdatedMS         int64                `json:"media_count_updated_at_ms"`
	Enabled                     bool                 `json:"enabled"`
	TrafficQuota                int64                `json:"traffic_quota"`
	TrafficUsed                 int64                `json:"traffic_used"`
	TrafficUsedIn               int64                `json:"-"`
	TrafficUsedOut              int64                `json:"-"`
	TrafficUsedCacheOut         int64                `json:"-"`
	SpeedLimit                  int                  `json:"speed_limit"`
	CreatedAt                   string               `json:"created_at"`
	UpdatedAt                   string               `json:"updated_at"`
	RuntimeUpstreamHeaders      map[string][]string  `json:"-"`
	// AssetCacheNamespace is runtime-only. Agent runtimes recreate their local
	// SQLite rows whenever a configuration is applied, so cache identity must
	// come from the controller rather than the local row ID.
	AssetCacheNamespace string `json:"-"`
	// Agent runtime-only watch-history identity overrides. Local SQLite row IDs
	// and process-local jwtSecret change across hot applies and Agent restarts,
	// so watch-history digests use the Controller SiteID and a persistent
	// Agent-scoped HMAC secret instead.
	runtimeWatchHistorySiteID int64
	runtimeWatchHistorySecret []byte
	// Agent runtime-only quota state. These values are populated from the
	// Controller's route snapshot and never persisted in the site row.
	runtimeTrafficCycleUsage         int64
	runtimeTrafficCycleStartMS       int64
	runtimeTrafficBillingMode        string
	runtimeTrafficCycleConfigured    bool
	runtimeTrafficAckedCumulativeIn       int64
	runtimeTrafficAckedCumulativeOut      int64
	runtimeTrafficAckedCumulativeCacheOut int64
	runtimeTrafficCounter                 *edgeSiteTrafficCounter
}

func hydrateSiteConfiguration(site *Site, assetCacheEnabled, watchHistoryEnabled int) error {
	upstreamMode, err := normalizeUpstreamMode(site.UpstreamMode)
	if err != nil {
		return err
	}
	// Keep the fixed mode absent from JSON to preserve the existing Agent
	// runtime payload and hash for every legacy fixed-upstream site.
	if upstreamMode == upstreamModeFixed {
		site.UpstreamMode = ""
	} else {
		site.UpstreamMode = upstreamMode
	}
	if upstreamMode == upstreamModePathTarget && site.IngressMode == ingressModePath {
		return fmt.Errorf("path-target upstream mode requires host or port ingress")
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return err
	}
	site.PublicHost = publicHost
	pathPrefix, err := normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return err
	}
	site.PathPrefix = pathPrefix
	site.PrimaryLineName, err = normalizePrimaryLineName(site.PrimaryLineName)
	if err != nil {
		return err
	}
	site.ClientIPMode, err = normalizeClientIPMode(site.ClientIPMode)
	if err != nil {
		return err
	}
	ingressMode, err := normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return err
	}
	site.IngressMode = ingressMode
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return fmt.Errorf("path_prefix is required when ingress_mode is path")
	}
	if site.IngressMode != ingressModePath && site.PathPrefix != "" {
		return fmt.Errorf("path_prefix must be empty when ingress_mode is %s", site.IngressMode)
	}
	if err := json.Unmarshal([]byte(site.StreamHosts), &site.StreamHostList); err != nil {
		return fmt.Errorf("invalid stored stream_hosts: %w", err)
	}
	if site.StreamHostList == nil {
		site.StreamHostList = []string{}
	}
	if err := json.Unmarshal([]byte(site.FailoverTargets), &site.FailoverTargetList); err != nil {
		return fmt.Errorf("invalid stored failover_targets: %w", err)
	}
	if site.FailoverTargetList == nil {
		site.FailoverTargetList = []string{}
	}
	var lines []FailoverLine
	var enabledTargets []string
	if upstreamMode == upstreamModePathTarget {
		if len(site.FailoverTargetList) != 0 {
			return fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		lines = []FailoverLine{}
		enabledTargets = []string{}
		site.StoredFailoverLines = "[]"
	} else {
		lines, enabledTargets, err = decodeStoredFailoverLines(site.StoredFailoverLines, site.TargetURL, site.FailoverTargetList)
		if err != nil {
			return err
		}
	}
	site.FailoverLines = lines
	site.FailoverTargetList = enabledTargets
	enabledJSON, _ := json.Marshal(enabledTargets)
	site.FailoverTargets = string(enabledJSON)
	views, err := upstreamHeaderViews(site.StoredUpstreamHeaders)
	if err != nil {
		return err
	}
	site.UpstreamHeaders = views
	site.AssetCacheEnabled = assetCacheEnabled == 1
	site.WatchHistoryEnabled = watchHistoryEnabled == 1
	if err := normalizeAssetCacheConfig(site); err != nil {
		return err
	}
	if _, err := normalizeAccountRetentionDays(site.AccountRetentionDays); err != nil {
		return err
	}
	if site.AccountRetentionStartedMS < 0 || site.AccountRetentionCompletedMS < 0 ||
		site.MediaMovieCount < -1 || site.MediaSeriesCount < -1 || site.MediaEpisodeCount < -1 || site.MediaCountUpdatedMS < 0 {
		return fmt.Errorf("invalid stored account retention or media count state")
	}
	return nil
}

func (d *DB) ListSites() ([]Site, error) {
	rows, err := d.db.Query("SELECT id, sort_order, name, icon_name, icon_url, listen_port, public_host, path_prefix, ingress_mode, upstream_mode, target_url, primary_line_name, playback_target_url, playback_mode, main_video_stream_mode, failover_targets, failover_lines, stream_hosts, ua_mode, custom_user_agent, custom_client, custom_version, client_ip_mode, upstream_headers, dynamic_policy_revision, asset_cache_enabled, asset_cache_ttl_sec, asset_cache_max_bytes, asset_cache_rules, watch_history_enabled, account_retention_days, account_retention_started_at_ms, account_retention_last_completed_at_ms, media_movie_count, media_series_count, media_episode_count, media_count_updated_at_ms, enabled, traffic_quota, traffic_used, traffic_used_in, traffic_used_out, traffic_used_cache_out, speed_limit, created_at, updated_at FROM sites ORDER BY sort_order, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sites []Site
	for rows.Next() {
		var s Site
		var enabled, assetCacheEnabled, watchHistoryEnabled int
		if err := rows.Scan(&s.ID, &s.SortOrder, &s.Name, &s.IconName, &s.IconURL, &s.ListenPort, &s.PublicHost, &s.PathPrefix, &s.IngressMode, &s.UpstreamMode, &s.TargetURL, &s.PrimaryLineName, &s.PlaybackTargetURL, &s.PlaybackMode, &s.MainVideoStreamMode, &s.FailoverTargets, &s.StoredFailoverLines, &s.StreamHosts, &s.UAMode, &s.CustomUserAgent, &s.CustomClient, &s.CustomVersion, &s.ClientIPMode, &s.StoredUpstreamHeaders, &s.DynamicPolicyRevision, &assetCacheEnabled, &s.AssetCacheTTLSec, &s.AssetCacheMaxBytes, &s.AssetCacheRules, &watchHistoryEnabled, &s.AccountRetentionDays, &s.AccountRetentionStartedMS, &s.AccountRetentionCompletedMS, &s.MediaMovieCount, &s.MediaSeriesCount, &s.MediaEpisodeCount, &s.MediaCountUpdatedMS, &enabled, &s.TrafficQuota, &s.TrafficUsed, &s.TrafficUsedIn, &s.TrafficUsedOut, &s.TrafficUsedCacheOut, &s.SpeedLimit, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		s.Enabled = enabled == 1
		if err := hydrateSiteConfiguration(&s, assetCacheEnabled, watchHistoryEnabled); err != nil {
			return nil, fmt.Errorf("site %d: %w", s.ID, err)
		}
		sites = append(sites, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if sites == nil {
		sites = []Site{}
	}
	return sites, nil
}

const siteSelectColumns = `id, sort_order, name, icon_name, icon_url, listen_port, public_host, path_prefix, ingress_mode, upstream_mode, target_url, primary_line_name, playback_target_url, playback_mode, main_video_stream_mode, failover_targets, failover_lines, stream_hosts, ua_mode, custom_user_agent, custom_client, custom_version, client_ip_mode, upstream_headers, dynamic_policy_revision, asset_cache_enabled, asset_cache_ttl_sec, asset_cache_max_bytes, asset_cache_rules, watch_history_enabled, account_retention_days, account_retention_started_at_ms, account_retention_last_completed_at_ms, media_movie_count, media_series_count, media_episode_count, media_count_updated_at_ms, enabled, traffic_quota, traffic_used, traffic_used_in, traffic_used_out, traffic_used_cache_out, speed_limit, created_at, updated_at`

func scanSite(scanner rowScanner) (*Site, error) {
	var s Site
	var enabled, assetCacheEnabled, watchHistoryEnabled int
	err := scanner.Scan(&s.ID, &s.SortOrder, &s.Name, &s.IconName, &s.IconURL, &s.ListenPort, &s.PublicHost, &s.PathPrefix, &s.IngressMode, &s.UpstreamMode, &s.TargetURL, &s.PrimaryLineName, &s.PlaybackTargetURL, &s.PlaybackMode, &s.MainVideoStreamMode, &s.FailoverTargets, &s.StoredFailoverLines, &s.StreamHosts, &s.UAMode, &s.CustomUserAgent, &s.CustomClient, &s.CustomVersion, &s.ClientIPMode, &s.StoredUpstreamHeaders, &s.DynamicPolicyRevision, &assetCacheEnabled, &s.AssetCacheTTLSec, &s.AssetCacheMaxBytes, &s.AssetCacheRules, &watchHistoryEnabled, &s.AccountRetentionDays, &s.AccountRetentionStartedMS, &s.AccountRetentionCompletedMS, &s.MediaMovieCount, &s.MediaSeriesCount, &s.MediaEpisodeCount, &s.MediaCountUpdatedMS, &enabled, &s.TrafficQuota, &s.TrafficUsed, &s.TrafficUsedIn, &s.TrafficUsedOut, &s.TrafficUsedCacheOut, &s.SpeedLimit, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	s.Enabled = enabled == 1
	if err := hydrateSiteConfiguration(&s, assetCacheEnabled, watchHistoryEnabled); err != nil {
		return nil, fmt.Errorf("site %d: %w", s.ID, err)
	}
	return &s, nil
}

func (d *DB) GetSite(id int64) (*Site, error) {
	return scanSite(d.db.QueryRow("SELECT "+siteSelectColumns+" FROM sites WHERE id=?", id))
}

func getSiteTx(tx *sql.Tx, id int64) (*Site, error) {
	if tx == nil {
		return nil, errors.New("nil database transaction")
	}
	return scanSite(tx.QueryRow("SELECT "+siteSelectColumns+" FROM sites WHERE id=?", id))
}

func (d *DB) CreateSite(name string, port int, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode string, quota int64, speedLimit int) (*Site, error) {
	return d.CreateSiteWithCustomUA(name, port, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode, "", "", "", quota, speedLimit)
}

func (d *DB) CreateSiteWithCustomUA(name string, port int, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode, customUserAgent, customClient, customVersion string, quota int64, speedLimit int) (*Site, error) {
	return d.CreateSiteRecord(Site{
		Name:              name,
		ListenPort:        port,
		TargetURL:         targetURL,
		PlaybackTargetURL: playbackTargetURL,
		PlaybackMode:      playbackMode,
		StreamHosts:       streamHosts,
		UAMode:            uaMode,
		CustomUserAgent:   customUserAgent,
		CustomClient:      customClient,
		CustomVersion:     customVersion,
		TrafficQuota:      quota,
		SpeedLimit:        speedLimit,
	})
}

func (d *DB) CreateSiteRecord(site Site) (*Site, error) {
	var err error
	upstreamMode, err := normalizeUpstreamMode(site.UpstreamMode)
	if err != nil {
		return nil, err
	}
	if upstreamMode == upstreamModeFixed {
		site.UpstreamMode = ""
	} else {
		site.UpstreamMode = upstreamMode
	}
	site.IconName, site.IconURL, err = normalizeSiteIconSelection(site.IconName, site.IconURL)
	if err != nil {
		return nil, err
	}
	if site.IconName != "" {
		pack, packErr := d.SiteIconPack()
		if packErr != nil {
			return nil, packErr
		}
		site.IconName, site.IconURL, err = pack.validateNewSelection(site.IconName, site.IconURL)
		if err != nil {
			return nil, err
		}
	}
	site.PrimaryLineName, err = normalizePrimaryLineName(site.PrimaryLineName)
	if err != nil {
		return nil, err
	}
	site.MainVideoStreamMode, err = normalizeMainVideoStreamMode(site.MainVideoStreamMode)
	if err != nil {
		return nil, err
	}
	if site.StreamHosts == "" {
		site.StreamHosts = "[]"
	}
	if site.FailoverTargets == "" {
		site.FailoverTargets = "[]"
	}
	var failoverTargetList []string
	if err := json.Unmarshal([]byte(site.FailoverTargets), &failoverTargetList); err != nil {
		return nil, fmt.Errorf("invalid failover_targets: %w", err)
	}
	var lines []FailoverLine
	var enabledTargets []string
	if upstreamMode == upstreamModePathTarget {
		if len(failoverTargetList) != 0 || strings.TrimSpace(site.StoredFailoverLines) != "" && strings.TrimSpace(site.StoredFailoverLines) != "[]" {
			return nil, fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		lines = []FailoverLine{}
		enabledTargets = []string{}
		site.StoredFailoverLines = "[]"
	} else {
		lines, enabledTargets, err = decodeStoredFailoverLines(site.StoredFailoverLines, site.TargetURL, failoverTargetList)
		if err != nil {
			return nil, err
		}
	}
	site.FailoverLines = lines
	failoverJSON, _ := json.Marshal(enabledTargets)
	site.FailoverTargets = string(failoverJSON)
	lineJSON, _ := json.Marshal(lines)
	site.StoredFailoverLines = string(lineJSON)
	if site.StoredUpstreamHeaders == "" {
		site.StoredUpstreamHeaders = "[]"
	}
	if strings.TrimSpace(site.UAMode) == "" {
		site.UAMode = passthroughUAMode
	}
	site.ClientIPMode, err = normalizeClientIPMode(site.ClientIPMode)
	if err != nil {
		return nil, err
	}
	if err := normalizeAssetCacheConfig(&site); err != nil {
		return nil, err
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return nil, err
	}
	site.PublicHost = publicHost
	site.PathPrefix, err = normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return nil, err
	}
	site.IngressMode, err = normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return nil, err
	}
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return nil, fmt.Errorf("path_prefix is required when ingress_mode is path")
	}
	if site.IngressMode != ingressModePath && site.PathPrefix != "" {
		return nil, fmt.Errorf("path_prefix must be empty when ingress_mode is %s", site.IngressMode)
	}
	if upstreamMode == upstreamModePathTarget {
		if site.IngressMode == ingressModePath {
			return nil, fmt.Errorf("path-target upstream mode requires host or port ingress")
		}
		if strings.TrimSpace(site.TargetURL) != "" || strings.TrimSpace(site.PlaybackTargetURL) != "" ||
			strings.TrimSpace(site.StreamHosts) != "[]" || len(enabledTargets) != 0 || site.StoredUpstreamHeaders != "[]" {
			return nil, fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		site.AssetCacheEnabled = false
		site.MainVideoStreamMode = mainVideoStreamModeProxy
		site.AccountRetentionDays = 0
	} else if _, err := normalizeTargetURL(site.TargetURL); err != nil {
		return nil, fmt.Errorf("invalid target URL: %w", err)
	}
	site.AccountRetentionDays, err = normalizeAccountRetentionDays(site.AccountRetentionDays)
	if err != nil {
		return nil, err
	}
	if site.AccountRetentionDays > 0 && site.AccountRetentionStartedMS == 0 {
		site.AccountRetentionStartedMS = time.Now().UnixMilli()
	}
	site.DynamicPolicyRevision = 1
	res, err := d.db.Exec(
		"INSERT INTO sites (sort_order, name, icon_name, icon_url, listen_port, public_host, path_prefix, ingress_mode, upstream_mode, target_url, primary_line_name, playback_target_url, playback_mode, main_video_stream_mode, failover_targets, failover_lines, stream_hosts, ua_mode, custom_user_agent, custom_client, custom_version, client_ip_mode, upstream_headers, dynamic_policy_revision, asset_cache_enabled, asset_cache_ttl_sec, asset_cache_max_bytes, asset_cache_rules, watch_history_enabled, account_retention_days, account_retention_started_at_ms, traffic_quota, speed_limit) VALUES ((SELECT COALESCE(MAX(sort_order), -1) + 1 FROM sites),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		site.Name, site.IconName, site.IconURL, site.ListenPort, site.PublicHost, site.PathPrefix, site.IngressMode, upstreamMode, site.TargetURL, site.PrimaryLineName, site.PlaybackTargetURL, site.PlaybackMode, site.MainVideoStreamMode, site.FailoverTargets, site.StoredFailoverLines, site.StreamHosts, site.UAMode, site.CustomUserAgent, site.CustomClient, site.CustomVersion, site.ClientIPMode, site.StoredUpstreamHeaders, site.DynamicPolicyRevision, sqliteBool(site.AssetCacheEnabled), site.AssetCacheTTLSec, site.AssetCacheMaxBytes, site.AssetCacheRules, sqliteBool(site.WatchHistoryEnabled), site.AccountRetentionDays, site.AccountRetentionStartedMS, site.TrafficQuota, site.SpeedLimit,
	)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return d.GetSite(id)
}

func (d *DB) ReorderSites(siteIDs []int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query("SELECT id FROM sites")
	if err != nil {
		return err
	}
	stored := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		stored[id] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(siteIDs) != len(stored) {
		return fmt.Errorf("%w: site_ids must contain every site exactly once", errInvalidSiteOrder)
	}

	seen := make(map[int64]struct{}, len(siteIDs))
	for position, id := range siteIDs {
		if id <= 0 {
			return fmt.Errorf("%w: invalid site id", errInvalidSiteOrder)
		}
		if _, ok := stored[id]; !ok {
			return fmt.Errorf("%w: site %d does not exist", errInvalidSiteOrder, id)
		}
		if _, ok := seen[id]; ok {
			return fmt.Errorf("%w: site %d is duplicated", errInvalidSiteOrder, id)
		}
		seen[id] = struct{}{}
		if _, err := tx.Exec("UPDATE sites SET sort_order=?, updated_at=CURRENT_TIMESTAMP WHERE id=?", position, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) UpdateSite(id int64, name string, port int, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode string, quota int64, speedLimit int) error {
	return d.UpdateSiteWithCustomUA(id, name, port, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode, "", "", "", quota, speedLimit)
}

func (d *DB) UpdateSiteWithCustomUA(id int64, name string, port int, targetURL, playbackTargetURL, playbackMode, streamHosts, uaMode, customUserAgent, customClient, customVersion string, quota int64, speedLimit int) error {
	site, err := d.GetSite(id)
	if err != nil {
		return err
	}
	site.Name = name
	site.ListenPort = port
	site.TargetURL = targetURL
	site.PlaybackTargetURL = playbackTargetURL
	site.PlaybackMode = playbackMode
	site.StreamHosts = streamHosts
	site.UAMode = uaMode
	site.CustomUserAgent = customUserAgent
	site.CustomClient = customClient
	site.CustomVersion = customVersion
	site.TrafficQuota = quota
	site.SpeedLimit = speedLimit
	return d.UpdateSiteRecord(*site)
}

func (d *DB) UpdateSiteRecord(site Site) error {
	return d.updateSiteRecord(site, false)
}

// UpdateSiteIcon updates only the presentation metadata owned by the icon
// picker. Keeping this as a narrow operation means choosing an icon never
// re-submits proxy, ingress, or credential settings from a stale edit form.
func (d *DB) UpdateSiteIcon(id int64, name, imageURL string) (*Site, error) {
	name, imageURL, err := normalizeSiteIconSelection(name, imageURL)
	if err != nil {
		return nil, err
	}
	pack, err := d.SiteIconPack()
	if err != nil {
		return nil, err
	}
	name, imageURL, err = pack.validateNewSelection(name, imageURL)
	if err != nil {
		return nil, err
	}
	result, err := d.db.Exec("UPDATE sites SET icon_name=?, icon_url=?, updated_at=CURRENT_TIMESTAMP WHERE id=?", name, imageURL, id)
	if err != nil {
		return nil, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if affected == 0 {
		return nil, sql.ErrNoRows
	}
	return d.GetSite(id)
}

type siteHostAliasSnapshot struct {
	NodeID                  int64
	PublicHost              string
	ExpiresAtMS             int64
	CreatedAtMS             int64
	AckedAtMS               int64
	FinalizationExpiresAtMS int64
}

type siteUpdateSnapshot struct {
	Site        Site
	HostAliases []siteHostAliasSnapshot
}

func (d *DB) snapshotSiteUpdate(site Site) (siteUpdateSnapshot, error) {
	snapshot := siteUpdateSnapshot{Site: site, HostAliases: []siteHostAliasSnapshot{}}
	rows, err := d.db.Query(`SELECT node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms
		FROM site_node_host_aliases WHERE site_id=? ORDER BY node_id,public_host`, site.ID)
	if err != nil {
		return siteUpdateSnapshot{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var alias siteHostAliasSnapshot
		if err := rows.Scan(&alias.NodeID, &alias.PublicHost, &alias.ExpiresAtMS, &alias.CreatedAtMS, &alias.AckedAtMS, &alias.FinalizationExpiresAtMS); err != nil {
			return siteUpdateSnapshot{}, err
		}
		snapshot.HostAliases = append(snapshot.HostAliases, alias)
	}
	if err := rows.Err(); err != nil {
		return siteUpdateSnapshot{}, err
	}
	return snapshot, nil
}

func (d *DB) restoreSiteRecord(site Site) error {
	snapshot, err := d.snapshotSiteUpdate(site)
	if err != nil {
		return err
	}
	return d.restoreSiteSnapshot(snapshot)
}

func (d *DB) restoreSiteSnapshot(snapshot siteUpdateSnapshot) error {
	if snapshot.Site.DynamicPolicyRevision < 1 {
		return fmt.Errorf("cannot restore a dynamic policy revision below 1")
	}
	aliases := append([]siteHostAliasSnapshot(nil), snapshot.HostAliases...)
	return d.updateSiteRecordWithAliases(snapshot.Site, true, &aliases)
}

func (d *DB) updateSiteRecord(site Site, restoreRevision bool) error {
	return d.updateSiteRecordWithAliases(site, restoreRevision, nil)
}

func (d *DB) updateSiteRecordWithAliases(site Site, restoreRevision bool, aliasSnapshot *[]siteHostAliasSnapshot) error {
	var err error
	upstreamMode, err := normalizeUpstreamMode(site.UpstreamMode)
	if err != nil {
		return err
	}
	if upstreamMode == upstreamModeFixed {
		site.UpstreamMode = ""
	} else {
		site.UpstreamMode = upstreamMode
	}
	site.IconName, site.IconURL, err = normalizeSiteIconSelection(site.IconName, site.IconURL)
	if err != nil {
		return err
	}
	// A normal site edit often round-trips the icon fields from an older pack.
	// Preserve that exact persisted pair when it is unchanged, even if the
	// current pack now contains the same name at a different URL. Only a new
	// selection is checked against the current pack.
	var storedIconName, storedIconURL string
	iconLookupErr := d.db.QueryRow("SELECT icon_name,icon_url FROM sites WHERE id=?", site.ID).Scan(&storedIconName, &storedIconURL)
	if iconLookupErr != nil && !errors.Is(iconLookupErr, sql.ErrNoRows) {
		return iconLookupErr
	}
	unchangedIcon := iconLookupErr == nil && strings.EqualFold(strings.TrimSpace(site.IconName), strings.TrimSpace(storedIconName)) && site.IconURL == storedIconURL
	if unchangedIcon {
		site.IconName, site.IconURL = storedIconName, storedIconURL
	} else if site.IconName != "" {
		pack, packErr := d.SiteIconPack()
		if packErr != nil {
			return packErr
		}
		site.IconName, site.IconURL, err = pack.validateNewSelection(site.IconName, site.IconURL)
		if err != nil {
			return err
		}
	}
	site.PrimaryLineName, err = normalizePrimaryLineName(site.PrimaryLineName)
	if err != nil {
		return err
	}
	site.ClientIPMode, err = normalizeClientIPMode(site.ClientIPMode)
	if err != nil {
		return err
	}
	site.MainVideoStreamMode, err = normalizeMainVideoStreamMode(site.MainVideoStreamMode)
	if err != nil {
		return err
	}
	if site.StreamHosts == "" {
		site.StreamHosts = "[]"
	}
	if site.FailoverTargets == "" {
		site.FailoverTargets = "[]"
	}
	var failoverTargetList []string
	if err := json.Unmarshal([]byte(site.FailoverTargets), &failoverTargetList); err != nil {
		return fmt.Errorf("invalid failover_targets: %w", err)
	}
	var lines []FailoverLine
	var enabledTargets []string
	if upstreamMode == upstreamModePathTarget {
		if len(failoverTargetList) != 0 || strings.TrimSpace(site.StoredFailoverLines) != "" && strings.TrimSpace(site.StoredFailoverLines) != "[]" {
			return fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		lines = []FailoverLine{}
		enabledTargets = []string{}
		site.StoredFailoverLines = "[]"
	} else {
		lines, enabledTargets, err = decodeStoredFailoverLines(site.StoredFailoverLines, site.TargetURL, failoverTargetList)
		if err != nil {
			return err
		}
	}
	failoverJSON, _ := json.Marshal(enabledTargets)
	site.FailoverTargets = string(failoverJSON)
	lineJSON, _ := json.Marshal(lines)
	site.StoredFailoverLines = string(lineJSON)
	if site.StoredUpstreamHeaders == "" {
		site.StoredUpstreamHeaders = "[]"
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return err
	}
	site.PublicHost = publicHost
	site.PathPrefix, err = normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return err
	}
	site.IngressMode, err = normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return err
	}
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return fmt.Errorf("path_prefix is required when ingress_mode is path")
	}
	if site.IngressMode != ingressModePath && site.PathPrefix != "" {
		return fmt.Errorf("path_prefix must be empty when ingress_mode is %s", site.IngressMode)
	}
	if upstreamMode == upstreamModePathTarget {
		if site.IngressMode == ingressModePath {
			return fmt.Errorf("path-target upstream mode requires host or port ingress")
		}
		if strings.TrimSpace(site.TargetURL) != "" || strings.TrimSpace(site.PlaybackTargetURL) != "" ||
			strings.TrimSpace(site.StreamHosts) != "[]" || len(enabledTargets) != 0 || site.StoredUpstreamHeaders != "[]" {
			return fmt.Errorf("path-target upstream mode cannot use fixed upstream settings")
		}
		site.AssetCacheEnabled = false
		site.MainVideoStreamMode = mainVideoStreamModeProxy
		site.AccountRetentionDays = 0
	} else if _, err := normalizeTargetURL(site.TargetURL); err != nil {
		return fmt.Errorf("invalid target URL: %w", err)
	}
	if err := normalizeAssetCacheConfig(&site); err != nil {
		return err
	}
	site.AccountRetentionDays, err = normalizeAccountRetentionDays(site.AccountRetentionDays)
	if err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var currentTargetURL, currentHeaders, currentPublicHost, currentUpstreamMode string
	queryErr := tx.QueryRow("SELECT target_url, upstream_headers, public_host, upstream_mode FROM sites WHERE id=?", site.ID).Scan(&currentTargetURL, &currentHeaders, &currentPublicHost, &currentUpstreamMode)
	if queryErr != nil && !errors.Is(queryErr, sql.ErrNoRows) {
		return queryErr
	}
	if queryErr == nil && currentUpstreamMode == upstreamModeFixed && upstreamMode == upstreamModeFixed {
		currentTarget, currentErr := normalizeTargetURL(currentTargetURL)
		newTarget, newErr := normalizeTargetURL(site.TargetURL)
		if currentErr != nil {
			return fmt.Errorf("stored target_url is invalid: %w", currentErr)
		}
		if newErr != nil {
			return fmt.Errorf("invalid target_url: %w", newErr)
		}
		if !sameRedirectAuthority(currentTarget, newTarget) && site.StoredUpstreamHeaders == currentHeaders {
			// Data-layer callers must not accidentally carry an origin secret to
			// a different scheme/host/port. The HTTP API may supply freshly
			// encrypted v2 values for the new authority; unchanged ciphertext is
			// always cleared here, even if a caller bypasses the handler checks.
			site.StoredUpstreamHeaders = "[]"
		}
	} else if upstreamMode == upstreamModePathTarget {
		site.StoredUpstreamHeaders = "[]"
	} else if upstreamMode == upstreamModeFixed {
		if _, err := normalizeTargetURL(site.TargetURL); err != nil {
			return fmt.Errorf("invalid target URL: %w", err)
		}
	}
	// Restore the exact alias lifecycle captured before a failed update. A
	// rollback must not create an alias for the failed candidate host.
	if aliasSnapshot != nil {
		if _, err := tx.Exec("DELETE FROM site_node_host_aliases WHERE site_id=?", site.ID); err != nil {
			return err
		}
		for _, alias := range *aliasSnapshot {
			if _, err := tx.Exec(`INSERT INTO site_node_host_aliases(site_id,node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms)
				VALUES(?,?,?,?,?,?,?)`, site.ID, alias.NodeID, alias.PublicHost, alias.ExpiresAtMS, alias.CreatedAtMS, alias.AckedAtMS, alias.FinalizationExpiresAtMS); err != nil {
				return err
			}
		}
	}
	// Keep the former public host as a short-lived alias for nodes that may
	// still have buffered events from the previous Agent route. This is
	// site-specific authorization state; the old host is never accepted for a
	// different site and the alias expires automatically.
	oldHost := strings.ToLower(strings.TrimSpace(currentPublicHost))
	newHost := strings.ToLower(strings.TrimSpace(site.PublicHost))
	if aliasSnapshot == nil && oldHost != "" && oldHost != newHost {
		aliasRows, aliasErr := tx.Query(`SELECT desired_node_id, applied_node_id
			FROM site_node_schedules WHERE site_id=?`, site.ID)
		if aliasErr != nil {
			return aliasErr
		}
		var nodeIDs []int64
		for aliasRows.Next() {
			var desiredID, appliedID sql.NullInt64
			if scanErr := aliasRows.Scan(&desiredID, &appliedID); scanErr != nil {
				aliasRows.Close()
				return scanErr
			}
			for _, value := range []sql.NullInt64{desiredID, appliedID} {
				if !value.Valid || value.Int64 <= 0 {
					continue
				}
				nodeIDs = append(nodeIDs, value.Int64)
			}
		}
		if rowsErr := aliasRows.Err(); rowsErr != nil {
			aliasRows.Close()
			return rowsErr
		}
		aliasRows.Close()
		nowAlias := time.Now()
		seenNodes := make(map[int64]struct{})
		for _, nodeID := range nodeIDs {
			if _, seen := seenNodes[nodeID]; seen {
				continue
			}
			seenNodes[nodeID] = struct{}{}
			if _, execErr := tx.Exec(`INSERT INTO site_node_host_aliases(site_id,node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms)
				VALUES(?,?,?,?,?,?,?) ON CONFLICT(site_id,node_id,public_host) DO UPDATE SET expires_at_ms=excluded.expires_at_ms,created_at_ms=excluded.created_at_ms,acked_at_ms=0,finalization_expires_at_ms=0`,
				site.ID, nodeID, oldHost, nowAlias.Add(siteNodeDrainWindow).UnixMilli(), nowAlias.UnixMilli(), 0, 0); execErr != nil {
				return execErr
			}
		}
	}
	args := []interface{}{
		site.Name, site.IconName, site.IconURL, site.ListenPort, site.PublicHost, site.PathPrefix, site.IngressMode, upstreamMode, site.TargetURL, site.PrimaryLineName,
		site.PlaybackTargetURL, site.PlaybackMode, site.MainVideoStreamMode, site.FailoverTargets, site.StoredFailoverLines, site.StreamHosts, site.UAMode,
		site.CustomUserAgent, site.CustomClient, site.CustomVersion, site.ClientIPMode, site.StoredUpstreamHeaders,
	}
	// The dynamic policy is process-wide and no longer site-configurable, so
	// dynamic_policy_revision never advances here; snapshot rollback still
	// restores the stored revision.
	revisionExpression := "dynamic_policy_revision=dynamic_policy_revision"
	if restoreRevision {
		revisionExpression = "dynamic_policy_revision=?"
		args = append(args, site.DynamicPolicyRevision)
	}
	args = append(args, sqliteBool(site.AssetCacheEnabled), site.AssetCacheTTLSec, site.AssetCacheMaxBytes, site.AssetCacheRules, sqliteBool(site.WatchHistoryEnabled))
	retentionExpression := "account_retention_last_completed_at_ms=CASE WHEN account_retention_days=0 AND ?>0 THEN 0 ELSE account_retention_last_completed_at_ms END, account_retention_started_at_ms=CASE WHEN account_retention_days=0 AND ?>0 THEN ? WHEN ?>0 THEN account_retention_started_at_ms ELSE 0 END, account_retention_days=?"
	if restoreRevision {
		retentionExpression = "account_retention_days=?, account_retention_started_at_ms=?, account_retention_last_completed_at_ms=?"
		args = append(args, site.AccountRetentionDays, site.AccountRetentionStartedMS, site.AccountRetentionCompletedMS)
	} else {
		args = append(args, site.AccountRetentionDays, site.AccountRetentionDays, time.Now().UnixMilli(), site.AccountRetentionDays, site.AccountRetentionDays)
	}
	args = append(args, site.TrafficQuota, site.SpeedLimit, site.ID)
	_, err = tx.Exec(
		"UPDATE sites SET name=?, icon_name=?, icon_url=?, listen_port=?, public_host=?, path_prefix=?, ingress_mode=?, upstream_mode=?, target_url=?, primary_line_name=?, playback_target_url=?, playback_mode=?, main_video_stream_mode=?, failover_targets=?, failover_lines=?, stream_hosts=?, ua_mode=?, custom_user_agent=?, custom_client=?, custom_version=?, client_ip_mode=?, upstream_headers=?, "+revisionExpression+", asset_cache_enabled=?, asset_cache_ttl_sec=?, asset_cache_max_bytes=?, asset_cache_rules=?, watch_history_enabled=?, "+retentionExpression+", traffic_quota=?, speed_limit=?, updated_at=CURRENT_TIMESTAMP WHERE id=?",
		args...,
	)
	if err != nil {
		return err
	}
	// Any persisted site runtime change invalidates the Agent route snapshot in
	// the same transaction. Without this, an Agent can continue serving the
	// previous target/headers while the scheduler believes its config is
	// current.
	nowMS := time.Now().UnixMilli()
	if _, err := tx.Exec(`UPDATE site_node_schedules
		SET config_hash='',
			config_pending_since_ms=CASE WHEN enabled=1 THEN ? ELSE 0 END,
			schedule_revision=schedule_revision+1,
			updated_at_ms=?
		WHERE site_id=?`, nowMS, nowMS, site.ID); err != nil {
		return err
	}
	if err := markAgentConfigsDirtyForSiteTx(tx, site.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) DeleteSite(id int64) error {
	// Order the site deletion after every observation already accepted by the
	// nonblocking queue. The explicit child delete below then prevents those
	// events from reappearing even on databases where foreign keys were disabled
	// by an older deployment.
	if err := d.flushDynamicObservations(); err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM traffic_logs WHERE site_id=?", id); err != nil {
		return err
	}
	// Foreign keys are not enforced by the SQLite DSN, so the node traffic
	// ledger needs the same explicit cascade as traffic_logs above.
	if _, err := tx.Exec("DELETE FROM node_site_traffic_logs WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM dynamic_observations WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM request_logs WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_drains WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_host_aliases WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_probe_failures WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_counters WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_counter_epochs WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tmdb_jobs WHERE media_item_id IN (SELECT id FROM media_items WHERE site_id=?)", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM watch_sessions WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM media_items WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM watch_history_sources WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM watch_history_inbox WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_user_identities WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_schedules WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_records WHERE site_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tmdb_cache WHERE NOT EXISTS (
		SELECT 1 FROM media_items mi WHERE mi.tmdb_type=tmdb_cache.tmdb_type AND mi.tmdb_id=tmdb_cache.tmdb_id
	)`); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sites WHERE id=?", id); err != nil {
		return err
	}
	if err := d.commitControllerNodeAdmission(tx); err != nil {
		return err
	}
	if d.userIdentities != nil {
		d.userIdentities.deleteSite(id)
	}
	if d.sourceNames != nil {
		d.sourceNames.deleteSite(id)
	}
	return nil
}

func (d *DB) ToggleSite(id int64) (bool, error) {
	var enabled int
	if err := d.db.QueryRow("SELECT enabled FROM sites WHERE id=?", id).Scan(&enabled); err != nil {
		return false, err
	}
	newVal := 1 - enabled
	if err := d.SetSiteEnabled(id, newVal == 1); err != nil {
		return false, err
	}
	return newVal == 1, nil
}

func (d *DB) SetSiteEnabled(id int64, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fixedNodeID, desiredNodeID, appliedNodeID sql.NullInt64
	var publicHost string
	if err := tx.QueryRow("SELECT fixed_node_id,desired_node_id,applied_node_id FROM site_node_schedules WHERE site_id=?", id).Scan(&fixedNodeID, &desiredNodeID, &appliedNodeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := tx.QueryRow("SELECT public_host FROM sites WHERE id=?", id).Scan(&publicHost); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	result, err := tx.Exec("UPDATE sites SET enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?", value, id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("updated %d site rows, want 1", rows)
	}
	nowMS := time.Now().UnixMilli()
	if _, err := tx.Exec(`UPDATE site_node_schedules
		SET config_hash='',
			dns_status=CASE WHEN ?=0 AND (enabled=1 OR desired_node_id IS NOT NULL OR applied_node_id IS NOT NULL OR
				COALESCE(cf_zone_id,'')<>'' OR COALESCE(cf_record_id,'')<>'' OR COALESCE(cf_record_type,'')<>'' OR
				COALESCE(applied_address,'')<>'' OR dns_status<>'disabled') THEN 'waiting' ELSE dns_status END,
			last_error=CASE WHEN ?=0 THEN '' ELSE last_error END,
			config_pending_since_ms=CASE WHEN enabled=1 AND ?=1 THEN ? ELSE 0 END,
			schedule_revision=schedule_revision+1,
			updated_at_ms=?
		WHERE site_id=?`, value, value, value, nowMS, nowMS, id); err != nil {
		return err
	}
	if enabled {
		if _, err := tx.Exec("DELETE FROM agent_route_revocations WHERE site_id=?", id); err != nil {
			return err
		}
	} else {
		nodeIDs, err := siteNodeRevocationIDsTx(tx, id,
			func() int64 {
				if fixedNodeID.Valid {
					return fixedNodeID.Int64
				}
				return 0
			}(),
			func() int64 {
				if desiredNodeID.Valid {
					return desiredNodeID.Int64
				}
				return 0
			}(),
			func() int64 {
				if appliedNodeID.Valid {
					return appliedNodeID.Int64
				}
				return 0
			}())
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=?", id); err != nil {
			return err
		}
		for _, nodeID := range nodeIDs {
			if _, err := tx.Exec("INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms) VALUES(?,?,?,?)", nodeID, id, strings.ToLower(strings.TrimSpace(publicHost)), time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		// The revocation set includes current and drain-only generations. Mark
		// that exact set dirty so every Agent receives the ForceStop command
		// promptly; the site schedule helper only knows desired/applied nodes.
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, nodeIDs...); err != nil {
			return err
		}
	}
	if enabled {
		if err := markAgentConfigsDirtyForSiteTx(tx, id); err != nil {
			return err
		}
	}
	return d.commitControllerNodeAdmission(tx)
}
