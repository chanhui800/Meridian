package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

const beijingTimezoneOffsetMinutes = 480

func timezoneLocation(offsetMinutes int) *time.Location {
	if offsetMinutes < -720 || offsetMinutes > 840 {
		offsetMinutes = beijingTimezoneOffsetMinutes
	}
	sign := "+"
	value := offsetMinutes
	if value < 0 {
		sign = "-"
		value = -value
	}
	return time.FixedZone(fmt.Sprintf("UTC%s%02d:%02d", sign, value/60, value%60), offsetMinutes*60)
}

func timezoneLabel(offsetMinutes int) string {
	return timezoneLocation(offsetMinutes).String()
}

type SystemSettings struct {
	UIMode                       string `json:"ui_mode"`
	UIRadius                     int    `json:"ui_radius"`
	TrafficBillingMode           string `json:"traffic_billing_mode"`
	TrafficResetDay              int    `json:"traffic_reset_day"`
	ProbeTimeoutMS               int    `json:"probe_timeout_ms"`
	PingCacheMinutes             int    `json:"ping_cache_minutes"`
	ScheduleTimezone             int    `json:"schedule_timezone_offset"`
	ClientAccessEnabled          bool   `json:"client_access_enabled"`
	ClientAccessAllowedCountries string `json:"client_access_allowed_countries"`
	ClientAccessAllowUnknown     bool   `json:"client_access_allow_unknown"`
	ClientAccessLookupMode       string `json:"client_access_lookup_mode"`
	ClientAccessRelayCIDRs       string `json:"client_access_relay_cidrs"`
	ClientAccessRevision         int64  `json:"client_access_revision"`
	LogEnabled                   bool   `json:"log_enabled"`
	LogLevel                     string `json:"log_level"`
	LogRetentionDays             int    `json:"log_retention_days"`
	// Legacy storage columns retained for database compatibility. They were
	// never consumed by the single-process writer and are intentionally no
	// longer exposed as configurable API fields.
	LogWriteDelayMinutes     int    `json:"-"`
	LogFlushThreshold        int    `json:"-"`
	LogBatchSize             int    `json:"log_batch_size"`
	LogRetryCount            int    `json:"log_retry_count"`
	LogRetryBackoffMS        int    `json:"log_retry_backoff_ms"`
	LogTaskLeaseMS           int    `json:"-"`
	LogWriteImage            bool   `json:"log_write_image"`
	LogWritePlayback         bool   `json:"log_write_playback"`
	LogWriteMetadata         bool   `json:"log_write_metadata"`
	LogWriteVideo            bool   `json:"log_write_video"`
	LogWriteSubtitle         bool   `json:"log_write_subtitle"`
	LogWriteAsset            bool   `json:"log_write_asset"`
	LogWriteWebSocket        bool   `json:"log_write_websocket"`
	LogWriteAPI              bool   `json:"log_write_api"`
	LogWriteAuth             bool   `json:"log_write_auth"`
	LogWriteNode             bool   `json:"log_write_node"`
	LogWriteUser             bool   `json:"log_write_user"`
	LogWriteCategory         bool   `json:"log_write_category"`
	LogWriteStatus           bool   `json:"log_write_status"`
	LogWriteClientIP         bool   `json:"log_write_client_ip"`
	LogWriteColo             bool   `json:"log_write_colo"`
	LogWriteUA               bool   `json:"log_write_ua"`
	LogWriteUpstreamUA       bool   `json:"log_write_upstream_ua"`
	LogWriteBackendAddress   bool   `json:"log_write_backend_address"`
	LogWriteTimeline         bool   `json:"log_write_timeline"`
	LogDisplayClientIP       bool   `json:"log_display_client_ip"`
	LogDisplayColo           bool   `json:"log_display_colo"`
	LogDisplayUA             bool   `json:"log_display_ua"`
	LogDisplayUpstreamUA     bool   `json:"log_display_upstream_ua"`
	LogDisplayBackendAddress bool   `json:"log_display_backend_address"`
	LogDisplayNode           bool   `json:"log_display_node"`
	LogDisplayUser           bool   `json:"log_display_user"`
	LogDisplayCategory       bool   `json:"log_display_category"`
	LogDisplayStatus         bool   `json:"log_display_status"`
	LogDisplayTimeline       bool   `json:"log_display_timeline"`
	LogSearchMode            string `json:"-"`
}

func defaultSystemSettings() SystemSettings {
	return SystemSettings{
		UIMode: "novice", UIRadius: 10, TrafficBillingMode: trafficBillingModeBidirectional, TrafficResetDay: 1, ProbeTimeoutMS: 5000, PingCacheMinutes: 10,
		ScheduleTimezone:             beijingTimezoneOffsetMinutes,
		ClientAccessAllowedCountries: "CN",
		ClientAccessLookupMode:       "strict",
		LogEnabled:                   true, LogLevel: "info", LogRetentionDays: 30, LogFlushThreshold: 1,
		LogBatchSize: 50, LogRetryCount: 2, LogRetryBackoffMS: 75, LogTaskLeaseMS: 300000,
		LogWriteImage: false, LogWritePlayback: true, LogWriteMetadata: false, LogWriteVideo: true, LogWriteSubtitle: true, LogWriteAsset: true, LogWriteWebSocket: true, LogWriteAPI: true, LogWriteAuth: true,
		LogWriteNode: true, LogWriteUser: true, LogWriteCategory: true, LogWriteStatus: true, LogWriteClientIP: true, LogWriteUA: true, LogWriteUpstreamUA: true, LogWriteBackendAddress: true, LogWriteTimeline: true,
		LogDisplayClientIP: true, LogDisplayUA: true, LogDisplayUpstreamUA: true, LogDisplayBackendAddress: true, LogDisplayNode: true, LogDisplayUser: true, LogDisplayCategory: true, LogDisplayStatus: true, LogDisplayTimeline: true, LogSearchMode: "like",
	}
}

func normalizeSystemSettings(settings SystemSettings) (SystemSettings, error) {
	var countryErr error
	settings.ClientAccessAllowedCountries, countryErr = normalizeClientCountries(settings.ClientAccessAllowedCountries)
	if countryErr != nil {
		return settings, countryErr
	}
	settings.ClientAccessLookupMode, countryErr = normalizeClientAccessLookupMode(settings.ClientAccessLookupMode)
	if countryErr != nil {
		return settings, countryErr
	}
	settings.ClientAccessRelayCIDRs, countryErr = normalizeClientAccessRelayCIDRs(settings.ClientAccessRelayCIDRs)
	if countryErr != nil {
		return settings, countryErr
	}
	settings.UIMode = strings.ToLower(strings.TrimSpace(settings.UIMode))
	settings.TrafficBillingMode = strings.ToLower(strings.TrimSpace(settings.TrafficBillingMode))
	if settings.TrafficBillingMode == "" {
		settings.TrafficBillingMode = trafficBillingModeBidirectional
	}
	settings.LogLevel = strings.ToLower(strings.TrimSpace(settings.LogLevel))
	settings.LogSearchMode = strings.ToLower(strings.TrimSpace(settings.LogSearchMode))
	if settings.UIMode != "novice" && settings.UIMode != "expert" {
		return settings, fmt.Errorf("ui_mode must be novice or expert")
	}
	if settings.TrafficBillingMode != trafficBillingModeBidirectional && settings.TrafficBillingMode != trafficBillingModeOutbound {
		return settings, fmt.Errorf("traffic_billing_mode must be outbound or bidirectional")
	}
	if settings.TrafficResetDay < 0 || settings.TrafficResetDay > 31 {
		return settings, fmt.Errorf("traffic_reset_day must be 0 (disabled) or between 1 and 31")
	}
	if settings.ScheduleTimezone < -720 || settings.ScheduleTimezone > 840 {
		return settings, fmt.Errorf("schedule_timezone_offset must be between -720 and 840 minutes")
	}
	if settings.UIRadius < 0 || settings.UIRadius > 24 || settings.ProbeTimeoutMS < 1000 || settings.ProbeTimeoutMS > 180000 || settings.PingCacheMinutes < 0 || settings.PingCacheMinutes > 1440 {
		return settings, fmt.Errorf("invalid system UI settings")
	}
	if settings.LogLevel != "info" && settings.LogLevel != "error" {
		return settings, fmt.Errorf("log_level must be info or error")
	}
	if settings.LogSearchMode != "like" && settings.LogSearchMode != "fts" {
		return settings, fmt.Errorf("log_search_mode must be like or fts")
	}
	if settings.LogRetentionDays < 1 || settings.LogRetentionDays > 365 || settings.LogWriteDelayMinutes < 0 || settings.LogWriteDelayMinutes > 60 || settings.LogFlushThreshold < 1 || settings.LogFlushThreshold > 1000 || settings.LogBatchSize < 1 || settings.LogBatchSize > 100 || settings.LogRetryCount < 0 || settings.LogRetryCount > 10 || settings.LogRetryBackoffMS < 0 || settings.LogRetryBackoffMS > 5000 || settings.LogTaskLeaseMS < 1000 || settings.LogTaskLeaseMS > 900000 {
		return settings, fmt.Errorf("invalid log storage settings")
	}
	return settings, nil
}

func (d *DB) loadSystemSettings() (SystemSettings, error) {
	settings := defaultSystemSettings()
	var enabled, writeImage, writePlayback, writeMetadata, writeVideo, writeSubtitle, writeAsset, writeWebSocket, writeAPI, writeAuth, writeNode, writeUser, writeCategory, writeStatus, writeIP, writeColo, writeUA, writeUpstreamUA, writeBackendAddress, writeTimeline, displayIP, displayColo, displayUA, displayUpstreamUA, displayBackendAddress, displayNode, displayUser, displayCategory, displayStatus, displayTimeline, clientAccessEnabled, clientAccessAllowUnknown int
	err := d.db.QueryRow(`SELECT ui_mode, ui_radius, traffic_billing_mode, traffic_reset_day, probe_timeout_ms, ping_cache_minutes, schedule_timezone_offset,
		log_enabled, log_level, log_retention_days, log_write_delay_minutes, log_flush_threshold, log_batch_size,
		log_retry_count, log_retry_backoff_ms, log_task_lease_ms, log_write_image, log_write_playback, log_write_metadata, log_write_video, log_write_subtitle, log_write_asset, log_write_websocket, log_write_api, log_write_auth,
		log_write_node, log_write_user, log_write_category, log_write_status, log_write_client_ip, log_write_colo, log_write_ua, log_write_upstream_ua, log_write_backend_address, log_write_timeline, log_display_client_ip, log_display_colo,
		log_display_ua, log_display_upstream_ua, log_display_backend_address, log_display_node, log_display_user, log_display_category, log_display_status, log_display_timeline, log_search_mode,
		client_access_enabled, client_access_allowed_countries, client_access_allow_unknown,
		client_access_lookup_mode, client_access_relay_cidrs, client_access_revision FROM system_settings WHERE id=1`).Scan(
		&settings.UIMode, &settings.UIRadius, &settings.TrafficBillingMode, &settings.TrafficResetDay, &settings.ProbeTimeoutMS, &settings.PingCacheMinutes, &settings.ScheduleTimezone,
		&enabled, &settings.LogLevel, &settings.LogRetentionDays, &settings.LogWriteDelayMinutes, &settings.LogFlushThreshold, &settings.LogBatchSize,
		&settings.LogRetryCount, &settings.LogRetryBackoffMS, &settings.LogTaskLeaseMS, &writeImage, &writePlayback, &writeMetadata, &writeVideo, &writeSubtitle, &writeAsset, &writeWebSocket, &writeAPI, &writeAuth,
		&writeNode, &writeUser, &writeCategory, &writeStatus, &writeIP, &writeColo, &writeUA, &writeUpstreamUA, &writeBackendAddress, &writeTimeline, &displayIP, &displayColo, &displayUA, &displayUpstreamUA, &displayBackendAddress, &displayNode, &displayUser, &displayCategory, &displayStatus, &displayTimeline, &settings.LogSearchMode,
		&clientAccessEnabled, &settings.ClientAccessAllowedCountries, &clientAccessAllowUnknown,
		&settings.ClientAccessLookupMode, &settings.ClientAccessRelayCIDRs, &settings.ClientAccessRevision)
	if err != nil {
		return settings, err
	}
	settings.LogEnabled = enabled == 1
	settings.ClientAccessEnabled, settings.ClientAccessAllowUnknown = clientAccessEnabled == 1, clientAccessAllowUnknown == 1
	settings.LogWriteImage, settings.LogWritePlayback, settings.LogWriteMetadata = writeImage == 1, writePlayback == 1, writeMetadata == 1
	settings.LogWriteVideo, settings.LogWriteAPI, settings.LogWriteAuth = writeVideo == 1, writeAPI == 1, writeAuth == 1
	settings.LogWriteSubtitle, settings.LogWriteAsset, settings.LogWriteWebSocket = writeSubtitle == 1, writeAsset == 1, writeWebSocket == 1
	settings.LogWriteNode, settings.LogWriteUser, settings.LogWriteCategory, settings.LogWriteStatus = writeNode == 1, writeUser == 1, writeCategory == 1, writeStatus == 1
	settings.LogWriteClientIP, settings.LogWriteColo, settings.LogWriteUA, settings.LogWriteUpstreamUA, settings.LogWriteBackendAddress = writeIP == 1, writeColo == 1, writeUA == 1, writeUpstreamUA == 1, writeBackendAddress == 1
	settings.LogWriteTimeline = writeTimeline == 1
	settings.LogDisplayClientIP, settings.LogDisplayColo, settings.LogDisplayUA, settings.LogDisplayUpstreamUA, settings.LogDisplayBackendAddress = displayIP == 1, displayColo == 1, displayUA == 1, displayUpstreamUA == 1, displayBackendAddress == 1
	settings.LogDisplayNode, settings.LogDisplayUser, settings.LogDisplayCategory, settings.LogDisplayStatus, settings.LogDisplayTimeline = displayNode == 1, displayUser == 1, displayCategory == 1, displayStatus == 1, displayTimeline == 1
	return normalizeSystemSettings(settings)
}

func (d *DB) currentSystemSettings() SystemSettings {
	if d != nil {
		if current := d.systemSettings.Load(); current != nil {
			return *current
		}
	}
	return defaultSystemSettings()
}

func (d *DB) saveSystemSettings(settings SystemSettings) error {
	d.systemSettingsSaveMu.Lock()
	defer d.systemSettingsSaveMu.Unlock()
	return d.saveSystemSettingsLocked(settings)
}

// saveSystemSettingsLocked persists settings while the caller holds
// systemSettingsSaveMu. The HTTP handler uses this form so its read-modify-
// write transaction is serialized as one operation with concurrent requests.
func (d *DB) saveSystemSettingsLocked(settings SystemSettings) error {
	settings, err := normalizeSystemSettings(settings)
	if err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if settings.ClientAccessEnabled {
		if err := requireClientAccessAgentSupport(tx); err != nil {
			return err
		}
	}
	if err := prepareClientAccessPolicySaveTx(tx, &settings); err != nil {
		return err
	}
	var previousScheduleTimezone, previousResetDay int
	if err := tx.QueryRow("SELECT schedule_timezone_offset, traffic_reset_day FROM system_settings WHERE id=1").Scan(&previousScheduleTimezone, &previousResetDay); err != nil {
		previousScheduleTimezone = settings.ScheduleTimezone
		previousResetDay = settings.TrafficResetDay
	}
	_, err = tx.Exec(`UPDATE system_settings SET ui_mode=?, ui_radius=?, traffic_billing_mode=?, traffic_reset_day=?, probe_timeout_ms=?, ping_cache_minutes=?, schedule_timezone_offset=?,
		log_enabled=?, log_level=?, log_retention_days=?, log_write_delay_minutes=?, log_flush_threshold=?, log_batch_size=?,
		log_retry_count=?, log_retry_backoff_ms=?, log_task_lease_ms=?, log_write_image=?, log_write_playback=?, log_write_metadata=?, log_write_video=?, log_write_subtitle=?, log_write_asset=?, log_write_websocket=?, log_write_api=?, log_write_auth=?,
		log_write_node=?, log_write_user=?, log_write_category=?, log_write_status=?, log_write_client_ip=?, log_write_colo=?, log_write_ua=?, log_write_upstream_ua=?, log_write_backend_address=?, log_write_timeline=?, log_display_client_ip=?, log_display_colo=?,
		log_display_ua=?, log_display_upstream_ua=?, log_display_backend_address=?, log_display_node=?, log_display_user=?, log_display_category=?, log_display_status=?, log_display_timeline=?, log_search_mode=?,
		client_access_enabled=?, client_access_allowed_countries=?, client_access_allow_unknown=?,
		client_access_lookup_mode=?, client_access_relay_cidrs=?, client_access_revision=?, updated_at=CURRENT_TIMESTAMP WHERE id=1`,
		settings.UIMode, settings.UIRadius, settings.TrafficBillingMode, settings.TrafficResetDay, settings.ProbeTimeoutMS, settings.PingCacheMinutes, settings.ScheduleTimezone,
		sqliteBool(settings.LogEnabled), settings.LogLevel, settings.LogRetentionDays, settings.LogWriteDelayMinutes, settings.LogFlushThreshold, settings.LogBatchSize,
		settings.LogRetryCount, settings.LogRetryBackoffMS, settings.LogTaskLeaseMS, sqliteBool(settings.LogWriteImage), sqliteBool(settings.LogWritePlayback), sqliteBool(settings.LogWriteMetadata), sqliteBool(settings.LogWriteVideo), sqliteBool(settings.LogWriteSubtitle), sqliteBool(settings.LogWriteAsset), sqliteBool(settings.LogWriteWebSocket), sqliteBool(settings.LogWriteAPI), sqliteBool(settings.LogWriteAuth),
		sqliteBool(settings.LogWriteNode), sqliteBool(settings.LogWriteUser), sqliteBool(settings.LogWriteCategory), sqliteBool(settings.LogWriteStatus), sqliteBool(settings.LogWriteClientIP), sqliteBool(settings.LogWriteColo), sqliteBool(settings.LogWriteUA), sqliteBool(settings.LogWriteUpstreamUA), sqliteBool(settings.LogWriteBackendAddress), sqliteBool(settings.LogWriteTimeline), sqliteBool(settings.LogDisplayClientIP), sqliteBool(settings.LogDisplayColo),
		sqliteBool(settings.LogDisplayUA), sqliteBool(settings.LogDisplayUpstreamUA), sqliteBool(settings.LogDisplayBackendAddress), sqliteBool(settings.LogDisplayNode), sqliteBool(settings.LogDisplayUser), sqliteBool(settings.LogDisplayCategory), sqliteBool(settings.LogDisplayStatus), sqliteBool(settings.LogDisplayTimeline), settings.LogSearchMode,
		sqliteBool(settings.ClientAccessEnabled), settings.ClientAccessAllowedCountries, sqliteBool(settings.ClientAccessAllowUnknown),
		settings.ClientAccessLookupMode, settings.ClientAccessRelayCIDRs, settings.ClientAccessRevision)
	if err != nil {
		return err
	}
	now := time.Now()
	if previousScheduleTimezone != settings.ScheduleTimezone {
		if err := rebaseActiveNodeCyclesForTimezoneTx(tx, previousScheduleTimezone, settings.ScheduleTimezone, now); err != nil {
			return err
		}
	}
	if previousResetDay != settings.TrafficResetDay {
		if _, err := tx.Exec(`UPDATE system_settings SET site_alert_boundary_ms=NULL, site_alert_cycle_id=NULL WHERE id=1`); err != nil {
			return err
		}
	} else if previousScheduleTimezone != settings.ScheduleTimezone && settings.TrafficResetDay > 0 {
		oldLoc := timezoneLocation(previousScheduleTimezone)
		newLoc := timezoneLocation(settings.ScheduleTimezone)
		oldCycle := trafficCycleStart(now.In(oldLoc), settings.TrafficResetDay, oldLoc)
		newCycle := trafficCycleStart(now.In(newLoc), settings.TrafficResetDay, newLoc)
		if !oldCycle.IsZero() && !newCycle.IsZero() && oldCycle.UnixMilli() != newCycle.UnixMilli() {
			oldMS, newMS := oldCycle.UnixMilli(), newCycle.UnixMilli()
			if _, err := tx.Exec(`UPDATE system_settings SET
				site_alert_cycle_id=CASE WHEN site_alert_boundary_ms=? THEN COALESCE(site_alert_cycle_id,?) ELSE ? END,
				site_alert_boundary_ms=? WHERE id=1`, oldMS, oldMS, oldMS, newMS); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.systemSettings.Store(&settings)
	configureProbeClient(time.Duration(settings.ProbeTimeoutMS) * time.Millisecond)
	return nil
}

func (a *App) handleSystemSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.jsonOK(w, a.db.currentSystemSettings())
	case http.MethodPost:
		// Read the bounded request body before acquiring systemSettingsSaveMu so
		// a slow client cannot stall concurrent system-settings updates.
		rawBody, err := readBoundedJSONRequestBody(w, r, 64<<10)
		if err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid system settings")
			return
		}
		a.db.systemSettingsSaveMu.Lock()
		settings := a.db.currentSystemSettings()
		if err := decodeJSONBytesAllowUnknown(rawBody, &settings); err != nil {
			a.db.systemSettingsSaveMu.Unlock()
			a.jsonErr(w, http.StatusBadRequest, "invalid system settings")
			return
		}
		if err := a.db.saveSystemSettingsLocked(settings); err != nil {
			a.db.systemSettingsSaveMu.Unlock()
			a.jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		a.db.systemSettingsSaveMu.Unlock()
		a.notifyClientAccessPolicyChanged()
		a.jsonOK(w, a.db.currentSystemSettings())
	default:
		w.Header().Set("Allow", "GET, POST")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

type dashboardInsights struct {
	LogHealthy      bool   `json:"log_healthy"`
	LogStatus       string `json:"log_status"`
	LatestLogMS     int64  `json:"latest_log_ms"`
	LogCountToday   int64  `json:"log_count_today"`
	DroppedLogs     uint64 `json:"dropped_logs"`
	ScheduleEnabled bool   `json:"schedule_enabled"`
	ScheduleStatus  string `json:"schedule_status"`
	ScheduleLabel   string `json:"schedule_label"`
	LastSentKey     string `json:"last_sent_key"`
}

func (a *App) dashboardInsightsSnapshot() dashboardInsights {
	location := timezoneLocation(a.db.currentSystemSettings().ScheduleTimezone)
	now := time.Now().In(location)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
	settings := a.db.currentSystemSettings()
	insights := dashboardInsights{LogHealthy: settings.LogEnabled, LogStatus: "disabled", ScheduleStatus: "disabled"}
	_ = a.db.db.QueryRow(`SELECT COALESCE(MAX(recorded_at_ms),0), COUNT(*) FROM request_logs WHERE recorded_at_ms>=? AND recorded_at_ms<?`, start.UnixMilli(), start.AddDate(0, 0, 1).UnixMilli()).Scan(&insights.LatestLogMS, &insights.LogCountToday)
	insights.DroppedLogs = a.db.DroppedRequestLogs()
	if insights.LogHealthy {
		insights.LogStatus = "healthy"
		if insights.DroppedLogs > 0 {
			insights.LogStatus = "degraded"
		}
	}
	if stored, err := a.db.telegramReportSettings(); err == nil {
		insights.ScheduleEnabled = stored.Enabled
		if stored.Enabled {
			insights.ScheduleStatus = "healthy"
		}
		insights.LastSentKey = stored.LastSentKey
		insights.ScheduleLabel = stored.ScheduleTime + " " + timezoneLabel(settings.ScheduleTimezone)
		if stored.Frequency == "weekly" {
			insights.ScheduleLabel = "每周 " + insights.ScheduleLabel
		} else {
			insights.ScheduleLabel = "每天 " + insights.ScheduleLabel
		}
	}
	return insights
}

func (a *App) handleDashboardInsights(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	started := time.Now()
	a.jsonOK(w, a.dashboardInsightsSnapshot())
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		logDashboardSlow("/api/dashboard-insights", elapsed)
	}
}
