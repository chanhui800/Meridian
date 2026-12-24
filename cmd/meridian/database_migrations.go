package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	migrationRetryDelay    = 25 * time.Millisecond
	migrationRetryDeadline = 5 * time.Second
	// databaseSchemaVersion is independent from the application and backup
	// format versions. It is persisted in SQLite so restores can reject a
	// database whose columns/state are newer than this binary understands.
	databaseSchemaVersion                      = 70
	watchHistorySourceBackfillSiteLimit        = 128
	watchHistorySourceBackfillSourceLimit      = 4096
	watchHistorySourceBackfillPerCategoryLimit = 256
	watchHistorySourceBackfillCandidateLimit   = 4096
)

func (d *DB) migrate() error {
	deadline := time.Now().Add(migrationRetryDeadline)
	for {
		err := d.migrateOnce()
		if err == nil || !isSQLiteBusyError(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(migrationRetryDelay)
	}
}

func isSQLiteBusyError(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	// SQLite encodes the primary result code in the low byte of extended errors.
	switch sqliteErr.Code() & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
		return true
	default:
		return false
	}
}

func isSQLiteUniqueConstraintError(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return true
	default:
		return false
	}
}

func (d *DB) migrateOnce() error {
	ctx := context.Background()
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var needsControlNodesRebuild bool
	var controlNodesSQL string
	if err := conn.QueryRowContext(ctx, "SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='control_nodes'").Scan(&controlNodesSQL); err == nil {
		needsControlNodesRebuild = strings.Contains(controlNodesSQL, "CHECK(billing_mode IN ('outbound','bidirectional'))")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if needsControlNodesRebuild {
		var priorFK int
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&priorFK); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return err
		}
		if priorFK != 0 {
			defer func() {
				_, _ = conn.ExecContext(ctx, "PRAGMA foreign_keys = ON")
			}()
		}
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()
	var previousSchemaVersion int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&previousSchemaVersion); err != nil {
		return err
	}
	if previousSchemaVersion > databaseSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d", previousSchemaVersion, databaseSchemaVersion)
	}

	if _, err := conn.ExecContext(ctx, `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT UNIQUE NOT NULL,
		password_hash TEXT NOT NULL,
		session_version INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
		CREATE TABLE IF NOT EXISTS sites (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sort_order INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL,
			icon_name TEXT NOT NULL DEFAULT '',
			icon_url TEXT NOT NULL DEFAULT '',
			listen_port INTEGER NOT NULL UNIQUE,
			public_host TEXT NOT NULL DEFAULT '',
			path_prefix TEXT NOT NULL DEFAULT '',
			ingress_mode TEXT NOT NULL DEFAULT 'port',
			upstream_mode TEXT NOT NULL DEFAULT 'fixed',
			target_url TEXT NOT NULL,
		primary_line_name TEXT NOT NULL DEFAULT '主线路',
		playback_target_url TEXT NOT NULL DEFAULT '',
		playback_mode TEXT NOT NULL DEFAULT 'direct',
		main_video_stream_mode TEXT NOT NULL DEFAULT 'proxy',
		failover_targets TEXT NOT NULL DEFAULT '[]',
		failover_lines TEXT NOT NULL DEFAULT '[]',
		stream_hosts TEXT NOT NULL DEFAULT '[]',
		ua_mode TEXT DEFAULT 'passthrough',
		custom_user_agent TEXT NOT NULL DEFAULT '',
		custom_client TEXT NOT NULL DEFAULT '',
		custom_version TEXT NOT NULL DEFAULT '',
		client_ip_mode TEXT NOT NULL DEFAULT 'both',
		upstream_headers TEXT NOT NULL DEFAULT '[]',
		dynamic_discovery_enabled INTEGER NOT NULL DEFAULT 1,
		dynamic_profile TEXT NOT NULL DEFAULT 'compatible',
		dynamic_discovery_sources TEXT NOT NULL DEFAULT '["redirect","playback_info"]',
		dynamic_domain_rules TEXT NOT NULL DEFAULT '[]',
		dynamic_allow_https_downgrade INTEGER NOT NULL DEFAULT 1,
		dynamic_policy_revision INTEGER NOT NULL DEFAULT 1,
		asset_cache_enabled INTEGER NOT NULL DEFAULT 0,
		asset_cache_ttl_sec INTEGER NOT NULL DEFAULT 86400,
		asset_cache_max_bytes BIGINT NOT NULL DEFAULT 536870912,
		asset_cache_rules TEXT NOT NULL DEFAULT '*/file/*\n*/emby/Items/*/Images/*',
		watch_history_enabled INTEGER NOT NULL DEFAULT 0,
		account_retention_days INTEGER NOT NULL DEFAULT 0,
		account_retention_started_at_ms INTEGER NOT NULL DEFAULT 0,
		account_retention_last_completed_at_ms INTEGER NOT NULL DEFAULT 0,
		media_movie_count INTEGER NOT NULL DEFAULT -1,
		media_series_count INTEGER NOT NULL DEFAULT -1,
		media_episode_count INTEGER NOT NULL DEFAULT -1,
		media_count_updated_at_ms INTEGER NOT NULL DEFAULT 0,
		enabled INTEGER DEFAULT 1,
		traffic_quota BIGINT DEFAULT 0,
		traffic_used BIGINT DEFAULT 0,
		traffic_used_in BIGINT NOT NULL DEFAULT 0,
		traffic_used_out BIGINT NOT NULL DEFAULT 0,
		speed_limit INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS traffic_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		bytes_in BIGINT DEFAULT 0,
		bytes_out BIGINT DEFAULT 0,
		requests BIGINT NOT NULL DEFAULT 0,
		recorded_at DATETIME NOT NULL,
		recorded_at_ms INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_traffic_site_time ON traffic_logs(site_id, recorded_at);
	CREATE TABLE IF NOT EXISTS request_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		site_name TEXT NOT NULL,
		resource_category TEXT NOT NULL,
		status_code INTEGER NOT NULL,
		client_ip TEXT NOT NULL,
		user_agent TEXT NOT NULL,
		upstream_user_agent TEXT NOT NULL DEFAULT '',
		backend_address TEXT NOT NULL DEFAULT '',
		inbound_colo TEXT NOT NULL DEFAULT '',
		outbound_colo TEXT NOT NULL DEFAULT '',
		user_name TEXT NOT NULL DEFAULT '',
		user_id TEXT NOT NULL DEFAULT '',
		source_key TEXT NOT NULL DEFAULT '',
		source_name TEXT NOT NULL DEFAULT '',
		method TEXT NOT NULL,
		path TEXT NOT NULL,
		diagnostics_json TEXT NOT NULL DEFAULT '',
		recorded_at_ms INTEGER NOT NULL,
		timeline_at_ms INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_request_logs_time ON request_logs(recorded_at_ms DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_request_logs_category_status ON request_logs(resource_category, status_code, recorded_at_ms DESC);
	CREATE INDEX IF NOT EXISTS idx_request_logs_site_time ON request_logs(site_id, recorded_at_ms DESC, id DESC);
	CREATE TABLE IF NOT EXISTS media_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		upstream_item_id TEXT NOT NULL,
		media_type TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		original_title TEXT NOT NULL DEFAULT '',
		production_year INTEGER NOT NULL DEFAULT 0,
		series_name TEXT NOT NULL DEFAULT '',
		season_number INTEGER NOT NULL DEFAULT -1,
		episode_number INTEGER NOT NULL DEFAULT -1,
		tmdb_type TEXT NOT NULL DEFAULT '',
		tmdb_id INTEGER NOT NULL DEFAULT 0,
		imdb_id TEXT NOT NULL DEFAULT '',
		tvdb_id TEXT NOT NULL DEFAULT '',
		overview TEXT NOT NULL DEFAULT '',
		poster_path TEXT NOT NULL DEFAULT '',
		cast_json TEXT NOT NULL DEFAULT '[]',
		details_version INTEGER NOT NULL DEFAULT 0,
		backdrop_path TEXT NOT NULL DEFAULT '',
		release_date TEXT NOT NULL DEFAULT '',
		vote_average REAL NOT NULL DEFAULT 0,
		genres_json TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT '',
		last_air_date TEXT NOT NULL DEFAULT '',
		next_air_date TEXT NOT NULL DEFAULT '',
		next_season_number INTEGER NOT NULL DEFAULT -1,
		next_episode_number INTEGER NOT NULL DEFAULT -1,
		next_episode_name TEXT NOT NULL DEFAULT '',
		season_count INTEGER NOT NULL DEFAULT 0,
		episode_count INTEGER NOT NULL DEFAULT 0,
		stills_json TEXT NOT NULL DEFAULT '[]',
		match_status TEXT NOT NULL DEFAULT 'pending',
		metadata_updated_at_ms INTEGER NOT NULL DEFAULT 0,
		created_at_ms INTEGER NOT NULL,
		updated_at_ms INTEGER NOT NULL,
		UNIQUE(site_id, upstream_item_id)
	);
	CREATE INDEX IF NOT EXISTS idx_media_items_site_updated ON media_items(site_id, updated_at_ms DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_media_items_tmdb ON media_items(tmdb_type, tmdb_id);
	CREATE TABLE IF NOT EXISTS watch_history_sources (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		source_key TEXT NOT NULL,
		source_address TEXT NOT NULL,
		source_name TEXT NOT NULL DEFAULT '',
		PRIMARY KEY(site_id, source_key)
	);
	CREATE TABLE IF NOT EXISTS site_user_identities (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		source_key TEXT NOT NULL DEFAULT '',
		user_id TEXT NOT NULL,
		user_name TEXT NOT NULL,
		updated_at_ms INTEGER NOT NULL,
		PRIMARY KEY(site_id, source_key, user_id)
	);
	CREATE INDEX IF NOT EXISTS idx_site_user_identities_site_updated ON site_user_identities(site_id, updated_at_ms DESC);
	CREATE TABLE IF NOT EXISTS watch_sessions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
		session_hash TEXT NOT NULL,
		started_at_ms INTEGER NOT NULL,
		last_seen_at_ms INTEGER NOT NULL,
		stopped_at_ms INTEGER NOT NULL DEFAULT 0,
		position_ticks INTEGER NOT NULL DEFAULT 0,
		runtime_ticks INTEGER NOT NULL DEFAULT 0,
		play_method TEXT NOT NULL DEFAULT '',
		completed INTEGER NOT NULL DEFAULT 0,
		user_name TEXT NOT NULL DEFAULT '',
		user_id TEXT NOT NULL DEFAULT '',
		device_id TEXT NOT NULL DEFAULT '',
		device_name TEXT NOT NULL DEFAULT '',
		client_name TEXT NOT NULL DEFAULT '',
		play_session_id TEXT NOT NULL DEFAULT '',
		token_ciphertext TEXT NOT NULL DEFAULT '',
		UNIQUE(site_id, session_hash)
	);
	CREATE INDEX IF NOT EXISTS idx_watch_sessions_time ON watch_sessions(last_seen_at_ms DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_watch_sessions_site_time ON watch_sessions(site_id, last_seen_at_ms DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_watch_sessions_media_time ON watch_sessions(media_item_id, last_seen_at_ms DESC);
	CREATE TABLE IF NOT EXISTS watch_session_cutoffs (
		session_id INTEGER NOT NULL REFERENCES watch_sessions(id) ON DELETE CASCADE,
		day_start_ms INTEGER NOT NULL,
		watched_before_ms INTEGER NOT NULL,
		PRIMARY KEY(session_id, day_start_ms)
	) WITHOUT ROWID;
	CREATE TRIGGER IF NOT EXISTS watch_session_cutoffs_delete AFTER DELETE ON watch_sessions
	BEGIN DELETE FROM watch_session_cutoffs WHERE session_id=OLD.id; END;
	CREATE TABLE IF NOT EXISTS tmdb_jobs (
		media_item_id INTEGER PRIMARY KEY REFERENCES media_items(id) ON DELETE CASCADE,
		state TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
		lease_until_ms INTEGER NOT NULL DEFAULT 0,
		last_error_code TEXT NOT NULL DEFAULT '',
		revision INTEGER NOT NULL DEFAULT 0,
		updated_at_ms INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_tmdb_jobs_due ON tmdb_jobs(state, next_attempt_at_ms, lease_until_ms);
	CREATE TABLE IF NOT EXISTS tmdb_cache (
		tmdb_type TEXT NOT NULL,
		tmdb_id INTEGER NOT NULL,
		language TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT '',
		original_title TEXT NOT NULL DEFAULT '',
		overview TEXT NOT NULL DEFAULT '',
		release_year INTEGER NOT NULL DEFAULT 0,
		poster_path TEXT NOT NULL DEFAULT '',
		cast_json TEXT NOT NULL DEFAULT '[]',
		details_version INTEGER NOT NULL DEFAULT 0,
		backdrop_path TEXT NOT NULL DEFAULT '',
		release_date TEXT NOT NULL DEFAULT '',
		vote_average REAL NOT NULL DEFAULT 0,
		genres_json TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT '',
		last_air_date TEXT NOT NULL DEFAULT '',
		next_air_date TEXT NOT NULL DEFAULT '',
		next_season_number INTEGER NOT NULL DEFAULT -1,
		next_episode_number INTEGER NOT NULL DEFAULT -1,
		next_episode_name TEXT NOT NULL DEFAULT '',
		season_count INTEGER NOT NULL DEFAULT 0,
		episode_count INTEGER NOT NULL DEFAULT 0,
		stills_json TEXT NOT NULL DEFAULT '[]',
		updated_at_ms INTEGER NOT NULL,
		expires_at_ms INTEGER NOT NULL,
		PRIMARY KEY(tmdb_type, tmdb_id, language)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS idx_tmdb_cache_expiry ON tmdb_cache(expires_at_ms);
	CREATE TABLE IF NOT EXISTS tmdb_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 0,
		token_ciphertext TEXT NOT NULL DEFAULT '',
		language TEXT NOT NULL DEFAULT 'zh-CN',
		history_retention_days INTEGER NOT NULL DEFAULT 90,
		credential_state TEXT NOT NULL DEFAULT 'unconfigured',
		last_error_code TEXT NOT NULL DEFAULT '',
		last_tested_at_ms INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	INSERT OR IGNORE INTO tmdb_settings (id) VALUES (1);
	CREATE TABLE IF NOT EXISTS panel_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		panel_domain TEXT NOT NULL DEFAULT '',
		route_domain TEXT NOT NULL DEFAULT '',
		listen_port INTEGER NOT NULL DEFAULT 0,
		tls_enabled INTEGER NOT NULL DEFAULT 0,
		configured INTEGER NOT NULL DEFAULT 0,
		acme_email TEXT NOT NULL DEFAULT '',
		acme_dns_provider TEXT NOT NULL DEFAULT 'cloudflare',
		acme_token_ciphertext TEXT NOT NULL DEFAULT '',
		acme_staging INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	INSERT OR IGNORE INTO panel_settings (id) VALUES (1);
	CREATE TABLE IF NOT EXISTS acme_issue_lock (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		owner TEXT NOT NULL DEFAULT '',
		expires_at_ms INTEGER NOT NULL DEFAULT 0
	);
	INSERT OR IGNORE INTO acme_issue_lock (id) VALUES (1);
	CREATE TABLE IF NOT EXISTS telegram_report_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 0,
		bot_token_ciphertext TEXT NOT NULL DEFAULT '',
		chat_id TEXT NOT NULL DEFAULT '',
		schedule_time TEXT NOT NULL DEFAULT '20:00',
		frequency TEXT NOT NULL DEFAULT 'daily',
		weekday INTEGER NOT NULL DEFAULT 1,
		traffic_warning_percent INTEGER NOT NULL DEFAULT 80,
		last_sent_key TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	INSERT OR IGNORE INTO telegram_report_settings (id) VALUES (1);
	-- One row per alert already delivered, so a resource that sits above the
	-- threshold for days is announced once per billing cycle instead of on every
	-- scheduler tick. alert_bucket lets a resource escalate once it crosses the
	-- next step, and cycle_start separates one billing cycle from the next.
	CREATE TABLE IF NOT EXISTS telegram_traffic_alerts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL,
		resource_id INTEGER NOT NULL,
		cycle_start_ms INTEGER NOT NULL DEFAULT 0,
		alert_bucket INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL DEFAULT '',
		used_bytes BIGINT NOT NULL DEFAULT 0,
		limit_bytes BIGINT NOT NULL DEFAULT 0,
		remaining_bytes BIGINT NOT NULL DEFAULT 0,
		cycle_traffic BIGINT NOT NULL DEFAULT 0,
		daily_traffic BIGINT NOT NULL DEFAULT 0,
		sent_at_ms INTEGER NOT NULL DEFAULT 0,
		UNIQUE(kind, resource_id, cycle_start_ms, alert_bucket)
	);
	CREATE INDEX IF NOT EXISTS idx_telegram_traffic_alerts_sent ON telegram_traffic_alerts(sent_at_ms DESC);
	CREATE TABLE IF NOT EXISTS system_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		ui_mode TEXT NOT NULL DEFAULT 'novice', ui_radius INTEGER NOT NULL DEFAULT 10,
		traffic_billing_mode TEXT NOT NULL DEFAULT 'bidirectional', traffic_reset_day INTEGER NOT NULL DEFAULT 1,
		probe_timeout_ms INTEGER NOT NULL DEFAULT 5000, ping_cache_minutes INTEGER NOT NULL DEFAULT 10,
		schedule_timezone_offset INTEGER NOT NULL DEFAULT 480,
		log_enabled INTEGER NOT NULL DEFAULT 1, log_level TEXT NOT NULL DEFAULT 'info',
		log_retention_days INTEGER NOT NULL DEFAULT 30, log_write_delay_minutes INTEGER NOT NULL DEFAULT 0,
		log_flush_threshold INTEGER NOT NULL DEFAULT 1, log_batch_size INTEGER NOT NULL DEFAULT 50,
		log_retry_count INTEGER NOT NULL DEFAULT 2, log_retry_backoff_ms INTEGER NOT NULL DEFAULT 75,
		log_task_lease_ms INTEGER NOT NULL DEFAULT 300000,
		log_write_image INTEGER NOT NULL DEFAULT 0, log_write_playback INTEGER NOT NULL DEFAULT 1, log_write_metadata INTEGER NOT NULL DEFAULT 0,
		log_write_video INTEGER NOT NULL DEFAULT 1, log_write_api INTEGER NOT NULL DEFAULT 1, log_write_auth INTEGER NOT NULL DEFAULT 1,
		log_write_subtitle INTEGER NOT NULL DEFAULT 1, log_write_asset INTEGER NOT NULL DEFAULT 1, log_write_websocket INTEGER NOT NULL DEFAULT 1,
		log_resource_taxonomy_version INTEGER NOT NULL DEFAULT 1,
		log_write_node INTEGER NOT NULL DEFAULT 1, log_write_user INTEGER NOT NULL DEFAULT 1, log_write_category INTEGER NOT NULL DEFAULT 1, log_write_status INTEGER NOT NULL DEFAULT 1,
		log_write_client_ip INTEGER NOT NULL DEFAULT 1, log_write_colo INTEGER NOT NULL DEFAULT 0,
		log_write_ua INTEGER NOT NULL DEFAULT 1, log_write_upstream_ua INTEGER NOT NULL DEFAULT 1, log_write_backend_address INTEGER NOT NULL DEFAULT 1, log_write_timeline INTEGER NOT NULL DEFAULT 1, log_display_client_ip INTEGER NOT NULL DEFAULT 1,
		log_display_colo INTEGER NOT NULL DEFAULT 0, log_display_ua INTEGER NOT NULL DEFAULT 1, log_display_upstream_ua INTEGER NOT NULL DEFAULT 1, log_display_backend_address INTEGER NOT NULL DEFAULT 1,
		log_display_node INTEGER NOT NULL DEFAULT 1, log_display_user INTEGER NOT NULL DEFAULT 1, log_display_category INTEGER NOT NULL DEFAULT 1,
		log_display_status INTEGER NOT NULL DEFAULT 1, log_display_timeline INTEGER NOT NULL DEFAULT 1,
		log_search_mode TEXT NOT NULL DEFAULT 'like', updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	INSERT OR IGNORE INTO system_settings (id) VALUES (1);
	CREATE TABLE IF NOT EXISTS control_nodes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		guid TEXT NOT NULL UNIQUE,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		icon_name TEXT NOT NULL DEFAULT '',
		icon_url TEXT NOT NULL DEFAULT '',
		address TEXT NOT NULL DEFAULT '',
		address_source TEXT NOT NULL DEFAULT 'manual',
		address_v4 TEXT NOT NULL DEFAULT '',
		address_v6 TEXT NOT NULL DEFAULT '',
		address_v6_source TEXT NOT NULL DEFAULT '',
		dns_publish TEXT NOT NULL DEFAULT 'auto' CHECK(dns_publish IN ('auto','v4','v6')),
		reported_net_addresses TEXT NOT NULL DEFAULT '[]',
		reported_interfaces TEXT NOT NULL DEFAULT '[]',
		-- Deprecated schema-61 compatibility column; Controller behavior ignores it.
		listen_interface TEXT NOT NULL DEFAULT '',
		entry_mode TEXT NOT NULL DEFAULT 'direct' CHECK(entry_mode IN ('direct','shared')),
		http_port INTEGER NOT NULL DEFAULT 0,
		https_port INTEGER NOT NULL DEFAULT 443,
		enabled INTEGER NOT NULL DEFAULT 1,
		priority INTEGER NOT NULL DEFAULT 100,
		traffic_quota BIGINT NOT NULL DEFAULT 0,
		billing_mode TEXT NOT NULL DEFAULT 'outbound' CHECK(billing_mode IN ('outbound','inbound','bidirectional','max')),
		reset_day INTEGER NOT NULL DEFAULT 1 CHECK(reset_day BETWEEN 0 AND 31),
		cycle_started_at_ms INTEGER NOT NULL DEFAULT 0,
		period_rx_bytes BIGINT NOT NULL DEFAULT 0,
		period_tx_bytes BIGINT NOT NULL DEFAULT 0,
		lifetime_rx_bytes BIGINT NOT NULL DEFAULT 0,
		lifetime_tx_bytes BIGINT NOT NULL DEFAULT 0,
		last_raw_rx_bytes BIGINT NOT NULL DEFAULT 0,
		last_raw_tx_bytes BIGINT NOT NULL DEFAULT 0,
		last_boot_id TEXT NOT NULL DEFAULT '',
		last_report_session_id TEXT NOT NULL DEFAULT '',
		active_agent_session_id TEXT NOT NULL DEFAULT '',
		agent_session_epoch BIGINT NOT NULL DEFAULT 0,
		agent_lease_id TEXT NOT NULL DEFAULT '',
		last_sequence BIGINT NOT NULL DEFAULT 0,
		interface_name TEXT NOT NULL DEFAULT '',
		agent_version TEXT NOT NULL DEFAULT '',
		desired_config_hash TEXT NOT NULL DEFAULT '',
		config_dirty INTEGER NOT NULL DEFAULT 0,
		applied_config_hash TEXT NOT NULL DEFAULT '',
		config_revision BIGINT NOT NULL DEFAULT 0,
		desired_config_revision BIGINT NOT NULL DEFAULT 0,
		applied_config_revision BIGINT NOT NULL DEFAULT 0,
		agent_apply_error TEXT NOT NULL DEFAULT '',
		agent_apply_error_at_ms INTEGER NOT NULL DEFAULT 0,
		agent_apply_failures BIGINT NOT NULL DEFAULT 0,
		agent_listener_error TEXT NOT NULL DEFAULT '',
		event_spool_error TEXT NOT NULL DEFAULT '',
		event_queue_depth INTEGER NOT NULL DEFAULT 0,
		event_dropped BIGINT NOT NULL DEFAULT 0,
		cache_clear_generation BIGINT NOT NULL DEFAULT 0,
		cache_clear_applied_generation BIGINT NOT NULL DEFAULT 0,
		enrollment_token_hash TEXT NOT NULL DEFAULT '',
		enrollment_expires_at_ms INTEGER NOT NULL DEFAULT 0,
		uninstall_request_id TEXT NOT NULL DEFAULT '',
		uninstall_requested_at_ms INTEGER NOT NULL DEFAULT 0,
		deletion_pending INTEGER NOT NULL DEFAULT 0,
		probe_secret_ciphertext TEXT NOT NULL DEFAULT '',
		agent_token_hash TEXT NOT NULL DEFAULT '',
		enrolled_at_ms INTEGER NOT NULL DEFAULT 0,
		last_seen_at_ms INTEGER NOT NULL DEFAULT 0,
		created_at_ms INTEGER NOT NULL,
		updated_at_ms INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_control_nodes_last_seen ON control_nodes(last_seen_at_ms DESC);
	CREATE INDEX IF NOT EXISTS idx_control_nodes_enrollment_token ON control_nodes(enrollment_token_hash);
	CREATE INDEX IF NOT EXISTS idx_control_nodes_agent_token ON control_nodes(agent_token_hash);
	CREATE TABLE IF NOT EXISTS node_scheduler_settings (
		id INTEGER PRIMARY KEY CHECK(id = 1),
		mode TEXT NOT NULL DEFAULT 'auto' CHECK(mode IN ('auto','manual')),
		manual_node_id INTEGER,
		active_node_id INTEGER,
		updated_at_ms INTEGER NOT NULL DEFAULT 0
	);
	INSERT OR IGNORE INTO node_scheduler_settings (id) VALUES (1);
	CREATE TABLE IF NOT EXISTS site_node_schedules (
		site_id INTEGER PRIMARY KEY,
		enabled INTEGER NOT NULL DEFAULT 0,
		mode TEXT NOT NULL DEFAULT 'global' CHECK(mode IN ('global','fixed')),
		fixed_node_id INTEGER,
		desired_node_id INTEGER,
		applied_node_id INTEGER,
		applied_node_port INTEGER NOT NULL DEFAULT 0,
		cf_zone_id TEXT NOT NULL DEFAULT '',
		cf_record_id TEXT NOT NULL DEFAULT '',
		cf_record_type TEXT NOT NULL DEFAULT '',
		applied_address TEXT NOT NULL DEFAULT '',
		dns_status TEXT NOT NULL DEFAULT 'disabled',
		config_hash TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		schedule_revision BIGINT NOT NULL DEFAULT 1,
		config_pending_since_ms INTEGER NOT NULL DEFAULT 0,
		created_at_ms INTEGER NOT NULL DEFAULT 0,
		updated_at_ms INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_site_node_schedules_desired ON site_node_schedules(desired_node_id,enabled);
	CREATE TABLE IF NOT EXISTS site_node_dns_records (
		site_id INTEGER NOT NULL,
		family TEXT NOT NULL CHECK(family IN ('v4','v6')),
		zone_id TEXT NOT NULL DEFAULT '',
		record_id TEXT NOT NULL DEFAULT '',
		record_type TEXT NOT NULL DEFAULT '',
		address TEXT NOT NULL DEFAULT '',
		updated_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(site_id,family)
	);
	CREATE TABLE IF NOT EXISTS site_node_probe_failures (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		failed_until_ms INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		updated_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(site_id,node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_site_node_probe_failures_until ON site_node_probe_failures(site_id,failed_until_ms);
	-- A completed DNS move leaves the former node authorized only long enough
	-- to report already-admitted stream traffic. This is Controller-owned
	-- lifecycle state, never an external TLS/DNS namespace.
	CREATE TABLE IF NOT EXISTS site_node_drains (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		public_host TEXT NOT NULL DEFAULT '',
		expires_at_ms INTEGER NOT NULL,
		created_at_ms INTEGER NOT NULL,
		acked_at_ms INTEGER NOT NULL DEFAULT 0,
		finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(site_id,node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_site_node_drains_node_expiry ON site_node_drains(node_id,expires_at_ms);
	-- Former public hosts remain accepted until the Agent acknowledges the
	-- replacement configuration, followed by a bounded finalization window.
	-- This is separate from DNS/node drains because a site rename can happen
	-- without a node move.
	CREATE TABLE IF NOT EXISTS site_node_host_aliases (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		public_host TEXT NOT NULL,
		expires_at_ms INTEGER NOT NULL,
		created_at_ms INTEGER NOT NULL,
		acked_at_ms INTEGER NOT NULL DEFAULT 0,
		finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(site_id,node_id,public_host)
	);
	CREATE INDEX IF NOT EXISTS idx_site_node_host_aliases_node_expiry ON site_node_host_aliases(node_id,expires_at_ms);
	CREATE TABLE IF NOT EXISTS node_tls_cleanup_jobs (
		node_guid TEXT PRIMARY KEY,
		created_at_ms INTEGER NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		updated_at_ms INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS agent_route_revocations (
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		-- Deliberately no sites foreign key: a revocation is a durable
		-- force-stop tombstone and must survive the site row being deleted.
		site_id INTEGER NOT NULL,
		public_host TEXT NOT NULL DEFAULT '',
		created_at_ms INTEGER NOT NULL,
		acked_at_ms INTEGER NOT NULL DEFAULT 0,
		finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(node_id,site_id)
	) WITHOUT ROWID;
	`); err != nil {
		return err
	}
	if err := ensureDynamicObservationSchema(ctx, conn); err != nil {
		return err
	}
	if err := validateDynamicObservationSchema(ctx, conn); err != nil {
		return err
	}
	var hasTMDBJobRevision int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('tmdb_jobs') WHERE name='revision'").Scan(&hasTMDBJobRevision); err != nil {
		return err
	}
	if hasTMDBJobRevision == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE tmdb_jobs ADD COLUMN revision INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	var hasSessionVersion int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='session_version'").Scan(&hasSessionVersion); err != nil {
		return err
	}
	if hasSessionVersion == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE users ADD COLUMN session_version INTEGER NOT NULL DEFAULT 1"); err != nil {
			return err
		}
	}
	for _, migration := range []struct{ column, sql string }{
		{"icon_name", "ALTER TABLE control_nodes ADD COLUMN icon_name TEXT NOT NULL DEFAULT ''"},
		{"icon_url", "ALTER TABLE control_nodes ADD COLUMN icon_url TEXT NOT NULL DEFAULT ''"},
		{"cache_clear_generation", "ALTER TABLE control_nodes ADD COLUMN cache_clear_generation BIGINT NOT NULL DEFAULT 0"},
		{"cache_clear_applied_generation", "ALTER TABLE control_nodes ADD COLUMN cache_clear_applied_generation BIGINT NOT NULL DEFAULT 0"},
		{"entry_mode", "ALTER TABLE control_nodes ADD COLUMN entry_mode TEXT NOT NULL DEFAULT 'direct'"},
		{"http_port", "ALTER TABLE control_nodes ADD COLUMN http_port INTEGER NOT NULL DEFAULT 0"},
		{"https_port", "ALTER TABLE control_nodes ADD COLUMN https_port INTEGER NOT NULL DEFAULT 443"},
		{"desired_config_hash", "ALTER TABLE control_nodes ADD COLUMN desired_config_hash TEXT NOT NULL DEFAULT ''"},
		{"config_dirty", "ALTER TABLE control_nodes ADD COLUMN config_dirty INTEGER NOT NULL DEFAULT 0"},
		{"applied_config_hash", "ALTER TABLE control_nodes ADD COLUMN applied_config_hash TEXT NOT NULL DEFAULT ''"},
		{"config_revision", "ALTER TABLE control_nodes ADD COLUMN config_revision BIGINT NOT NULL DEFAULT 0"},
		{"desired_config_revision", "ALTER TABLE control_nodes ADD COLUMN desired_config_revision BIGINT NOT NULL DEFAULT 0"},
		{"applied_config_revision", "ALTER TABLE control_nodes ADD COLUMN applied_config_revision BIGINT NOT NULL DEFAULT 0"},
		{"agent_apply_error", "ALTER TABLE control_nodes ADD COLUMN agent_apply_error TEXT NOT NULL DEFAULT ''"},
		{"agent_apply_error_at_ms", "ALTER TABLE control_nodes ADD COLUMN agent_apply_error_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"agent_apply_failures", "ALTER TABLE control_nodes ADD COLUMN agent_apply_failures BIGINT NOT NULL DEFAULT 0"},
		{"agent_listener_error", "ALTER TABLE control_nodes ADD COLUMN agent_listener_error TEXT NOT NULL DEFAULT ''"},
		{"agent_lease_expires_at_ms", "ALTER TABLE control_nodes ADD COLUMN agent_lease_expires_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"address_v4", "ALTER TABLE control_nodes ADD COLUMN address_v4 TEXT NOT NULL DEFAULT ''"},
		{"address_v6", "ALTER TABLE control_nodes ADD COLUMN address_v6 TEXT NOT NULL DEFAULT ''"},
		{"address_v6_source", "ALTER TABLE control_nodes ADD COLUMN address_v6_source TEXT NOT NULL DEFAULT ''"},
		{"dns_publish", "ALTER TABLE control_nodes ADD COLUMN dns_publish TEXT NOT NULL DEFAULT 'auto'"},
		{"reported_net_addresses", "ALTER TABLE control_nodes ADD COLUMN reported_net_addresses TEXT NOT NULL DEFAULT '[]'"},
		{"reported_interfaces", "ALTER TABLE control_nodes ADD COLUMN reported_interfaces TEXT NOT NULL DEFAULT '[]'"},
		// Keep the schema-61 column for existing databases/backups; no runtime path reads it.
		{"listen_interface", "ALTER TABLE control_nodes ADD COLUMN listen_interface TEXT NOT NULL DEFAULT ''"},
		{"uninstall_request_id", "ALTER TABLE control_nodes ADD COLUMN uninstall_request_id TEXT NOT NULL DEFAULT ''"},
		{"uninstall_requested_at_ms", "ALTER TABLE control_nodes ADD COLUMN uninstall_requested_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"deletion_pending", "ALTER TABLE control_nodes ADD COLUMN deletion_pending INTEGER NOT NULL DEFAULT 0"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('control_nodes') WHERE name=?", migration.column).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_control_nodes_uninstall ON control_nodes(uninstall_request_id,uninstall_requested_at_ms)`); err != nil {
		return err
	}

	for _, migration := range []struct {
		column string
		sql    string
	}{
		{"icon_name", "ALTER TABLE sites ADD COLUMN icon_name TEXT NOT NULL DEFAULT ''"},
		{"icon_url", "ALTER TABLE sites ADD COLUMN icon_url TEXT NOT NULL DEFAULT ''"},
		{"playback_target_url", "ALTER TABLE sites ADD COLUMN playback_target_url TEXT NOT NULL DEFAULT ''"},
		{"playback_mode", "ALTER TABLE sites ADD COLUMN playback_mode TEXT NOT NULL DEFAULT 'direct'"},
		{"main_video_stream_mode", "ALTER TABLE sites ADD COLUMN main_video_stream_mode TEXT NOT NULL DEFAULT 'proxy'"},
		{"primary_line_name", "ALTER TABLE sites ADD COLUMN primary_line_name TEXT NOT NULL DEFAULT '主线路'"},
		{"failover_targets", "ALTER TABLE sites ADD COLUMN failover_targets TEXT NOT NULL DEFAULT '[]'"},
		{"failover_lines", "ALTER TABLE sites ADD COLUMN failover_lines TEXT NOT NULL DEFAULT '[]'"},
		{"stream_hosts", "ALTER TABLE sites ADD COLUMN stream_hosts TEXT NOT NULL DEFAULT '[]'"},
		{"custom_user_agent", "ALTER TABLE sites ADD COLUMN custom_user_agent TEXT NOT NULL DEFAULT ''"},
		{"custom_client", "ALTER TABLE sites ADD COLUMN custom_client TEXT NOT NULL DEFAULT ''"},
		{"custom_version", "ALTER TABLE sites ADD COLUMN custom_version TEXT NOT NULL DEFAULT ''"},
		{"client_ip_mode", "ALTER TABLE sites ADD COLUMN client_ip_mode TEXT NOT NULL DEFAULT 'both'"},
		{"public_host", "ALTER TABLE sites ADD COLUMN public_host TEXT NOT NULL DEFAULT ''"},
		{"path_prefix", "ALTER TABLE sites ADD COLUMN path_prefix TEXT NOT NULL DEFAULT ''"},
		{"ingress_mode", "ALTER TABLE sites ADD COLUMN ingress_mode TEXT NOT NULL DEFAULT 'port'"},
		{"upstream_headers", "ALTER TABLE sites ADD COLUMN upstream_headers TEXT NOT NULL DEFAULT '[]'"},
		{"dynamic_discovery_enabled", "ALTER TABLE sites ADD COLUMN dynamic_discovery_enabled INTEGER NOT NULL DEFAULT 0"},
		{"dynamic_profile", "ALTER TABLE sites ADD COLUMN dynamic_profile TEXT NOT NULL DEFAULT 'safe'"},
		{"dynamic_discovery_sources", "ALTER TABLE sites ADD COLUMN dynamic_discovery_sources TEXT NOT NULL DEFAULT '[\"redirect\"]'"},
		{"dynamic_domain_rules", "ALTER TABLE sites ADD COLUMN dynamic_domain_rules TEXT NOT NULL DEFAULT '[]'"},
		{"dynamic_allow_https_downgrade", "ALTER TABLE sites ADD COLUMN dynamic_allow_https_downgrade INTEGER NOT NULL DEFAULT 0"},
		{"dynamic_policy_revision", "ALTER TABLE sites ADD COLUMN dynamic_policy_revision INTEGER NOT NULL DEFAULT 1"},
		{"asset_cache_enabled", "ALTER TABLE sites ADD COLUMN asset_cache_enabled INTEGER NOT NULL DEFAULT 0"},
		{"asset_cache_ttl_sec", "ALTER TABLE sites ADD COLUMN asset_cache_ttl_sec INTEGER NOT NULL DEFAULT 86400"},
		{"asset_cache_max_bytes", "ALTER TABLE sites ADD COLUMN asset_cache_max_bytes BIGINT NOT NULL DEFAULT 536870912"},
		{"asset_cache_rules", "ALTER TABLE sites ADD COLUMN asset_cache_rules TEXT NOT NULL DEFAULT '*/file/*\n*/emby/Items/*/Images/*'"},
		{"watch_history_enabled", "ALTER TABLE sites ADD COLUMN watch_history_enabled INTEGER NOT NULL DEFAULT 0"},
		{"account_retention_days", "ALTER TABLE sites ADD COLUMN account_retention_days INTEGER NOT NULL DEFAULT 0"},
		{"account_retention_started_at_ms", "ALTER TABLE sites ADD COLUMN account_retention_started_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"account_retention_last_completed_at_ms", "ALTER TABLE sites ADD COLUMN account_retention_last_completed_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"media_movie_count", "ALTER TABLE sites ADD COLUMN media_movie_count INTEGER NOT NULL DEFAULT -1"},
		{"media_series_count", "ALTER TABLE sites ADD COLUMN media_series_count INTEGER NOT NULL DEFAULT -1"},
		{"media_episode_count", "ALTER TABLE sites ADD COLUMN media_episode_count INTEGER NOT NULL DEFAULT -1"},
		{"media_count_updated_at_ms", "ALTER TABLE sites ADD COLUMN media_count_updated_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"sort_order", "ALTER TABLE sites ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0"},
	} {
		exists, err := sqliteColumnExists(ctx, conn, migration.column)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
			if migration.column == "sort_order" {
				if _, err := conn.ExecContext(ctx, "UPDATE sites SET sort_order=id"); err != nil {
					return err
				}
			}
		}
	}
	if err := ensureSiteIconPacksSchema(ctx, conn); err != nil {
		return err
	}
	if previousSchemaVersion < 53 {
		if err := seedBuiltinSiteIconPacks(ctx, conn); err != nil {
			return err
		}
	}
	// Probe secrets were introduced after the original control node table. Keep
	// existing databases upgradeable without exposing the plaintext secret.
	var probeSecretColumnCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('control_nodes') WHERE name=?", "probe_secret_ciphertext").Scan(&probeSecretColumnCount); err != nil {
		return err
	}
	if probeSecretColumnCount == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE control_nodes ADD COLUMN probe_secret_ciphertext TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	for _, migration := range []struct {
		table, column, sql string
	}{
		{"media_items", "cast_json", "ALTER TABLE media_items ADD COLUMN cast_json TEXT NOT NULL DEFAULT '[]'"},
		{"tmdb_cache", "cast_json", "ALTER TABLE tmdb_cache ADD COLUMN cast_json TEXT NOT NULL DEFAULT '[]'"},
		{"media_items", "details_version", "ALTER TABLE media_items ADD COLUMN details_version INTEGER NOT NULL DEFAULT 0"},
		{"tmdb_cache", "details_version", "ALTER TABLE tmdb_cache ADD COLUMN details_version INTEGER NOT NULL DEFAULT 0"},
		{"media_items", "backdrop_path", "ALTER TABLE media_items ADD COLUMN backdrop_path TEXT NOT NULL DEFAULT ''"},
		{"media_items", "release_date", "ALTER TABLE media_items ADD COLUMN release_date TEXT NOT NULL DEFAULT ''"},
		{"media_items", "vote_average", "ALTER TABLE media_items ADD COLUMN vote_average REAL NOT NULL DEFAULT 0"},
		{"media_items", "genres_json", "ALTER TABLE media_items ADD COLUMN genres_json TEXT NOT NULL DEFAULT '[]'"},
		{"media_items", "status", "ALTER TABLE media_items ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"media_items", "last_air_date", "ALTER TABLE media_items ADD COLUMN last_air_date TEXT NOT NULL DEFAULT ''"},
		{"media_items", "next_air_date", "ALTER TABLE media_items ADD COLUMN next_air_date TEXT NOT NULL DEFAULT ''"},
		{"media_items", "next_season_number", "ALTER TABLE media_items ADD COLUMN next_season_number INTEGER NOT NULL DEFAULT -1"},
		{"media_items", "next_episode_number", "ALTER TABLE media_items ADD COLUMN next_episode_number INTEGER NOT NULL DEFAULT -1"},
		{"media_items", "next_episode_name", "ALTER TABLE media_items ADD COLUMN next_episode_name TEXT NOT NULL DEFAULT ''"},
		{"media_items", "season_count", "ALTER TABLE media_items ADD COLUMN season_count INTEGER NOT NULL DEFAULT 0"},
		{"media_items", "episode_count", "ALTER TABLE media_items ADD COLUMN episode_count INTEGER NOT NULL DEFAULT 0"},
		{"media_items", "stills_json", "ALTER TABLE media_items ADD COLUMN stills_json TEXT NOT NULL DEFAULT '[]'"},
		{"tmdb_cache", "backdrop_path", "ALTER TABLE tmdb_cache ADD COLUMN backdrop_path TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "release_date", "ALTER TABLE tmdb_cache ADD COLUMN release_date TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "vote_average", "ALTER TABLE tmdb_cache ADD COLUMN vote_average REAL NOT NULL DEFAULT 0"},
		{"tmdb_cache", "genres_json", "ALTER TABLE tmdb_cache ADD COLUMN genres_json TEXT NOT NULL DEFAULT '[]'"},
		{"tmdb_cache", "status", "ALTER TABLE tmdb_cache ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "last_air_date", "ALTER TABLE tmdb_cache ADD COLUMN last_air_date TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "next_air_date", "ALTER TABLE tmdb_cache ADD COLUMN next_air_date TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "next_season_number", "ALTER TABLE tmdb_cache ADD COLUMN next_season_number INTEGER NOT NULL DEFAULT -1"},
		{"tmdb_cache", "next_episode_number", "ALTER TABLE tmdb_cache ADD COLUMN next_episode_number INTEGER NOT NULL DEFAULT -1"},
		{"tmdb_cache", "next_episode_name", "ALTER TABLE tmdb_cache ADD COLUMN next_episode_name TEXT NOT NULL DEFAULT ''"},
		{"tmdb_cache", "season_count", "ALTER TABLE tmdb_cache ADD COLUMN season_count INTEGER NOT NULL DEFAULT 0"},
		{"tmdb_cache", "episode_count", "ALTER TABLE tmdb_cache ADD COLUMN episode_count INTEGER NOT NULL DEFAULT 0"},
		{"tmdb_cache", "stills_json", "ALTER TABLE tmdb_cache ADD COLUMN stills_json TEXT NOT NULL DEFAULT '[]'"},
		{"watch_sessions", "user_name", "ALTER TABLE watch_sessions ADD COLUMN user_name TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "user_id", "ALTER TABLE watch_sessions ADD COLUMN user_id TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "device_id", "ALTER TABLE watch_sessions ADD COLUMN device_id TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "device_name", "ALTER TABLE watch_sessions ADD COLUMN device_name TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "client_name", "ALTER TABLE watch_sessions ADD COLUMN client_name TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "play_session_id", "ALTER TABLE watch_sessions ADD COLUMN play_session_id TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "token_ciphertext", "ALTER TABLE watch_sessions ADD COLUMN token_ciphertext TEXT NOT NULL DEFAULT ''"},
		{"watch_sessions", "client_stop_requested_at_ms", "ALTER TABLE watch_sessions ADD COLUMN client_stop_requested_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"watch_sessions", "client_stop_outcome", "ALTER TABLE watch_sessions ADD COLUMN client_stop_outcome TEXT NOT NULL DEFAULT ''"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", migration.table, migration.column).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	// Detail payloads are copied into media_items for fast history rendering.
	// Keep a schema marker so a richer TMDB payload (cast avatars, stills, etc.)
	// can invalidate old copies exactly once instead of serving them forever.
	var tmdbDetailsSchemaVersion int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('tmdb_settings') WHERE name='details_schema_version'").Scan(&tmdbDetailsSchemaVersion); err != nil {
		return err
	}
	if tmdbDetailsSchemaVersion == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE tmdb_settings ADD COLUMN details_schema_version INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if err := conn.QueryRowContext(ctx, "SELECT details_schema_version FROM tmdb_settings WHERE id=1").Scan(&tmdbDetailsSchemaVersion); err != nil {
		return err
	}
	if tmdbDetailsSchemaVersion < tmdbDetailsSchemaResetVersion {
		if _, err := conn.ExecContext(ctx, `UPDATE media_items SET overview='', poster_path='', backdrop_path='', release_date='',
			vote_average=0, genres_json='[]', status='', last_air_date='', next_air_date='', next_season_number=-1,
			next_episode_number=-1, next_episode_name='', season_count=0, episode_count=0, stills_json='[]', cast_json='[]',
			details_version=0, match_status='pending', metadata_updated_at_ms=0,
			updated_at_ms=MAX(updated_at_ms,strftime('%s','now')*1000)`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO tmdb_jobs
			(media_item_id, state, attempts, next_attempt_at_ms, lease_until_ms, last_error_code, revision, updated_at_ms)
			SELECT id, 'pending', 0, 0, 0, '', 0, strftime('%s','now')*1000 FROM media_items`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE tmdb_jobs SET state='pending', attempts=0,
			next_attempt_at_ms=0, lease_until_ms=0, last_error_code='', revision=revision+1,
			updated_at_ms=strftime('%s','now')*1000`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM tmdb_cache"); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE tmdb_settings SET details_schema_version=? WHERE id=1", tmdbDetailsSchemaResetVersion); err != nil {
			return err
		}
	}
	// Existing records were enriched before the extended detail fields existed.
	// Queue them once for a fresh TMDB detail fetch while keeping the marker
	// stable across subsequent startups.
	if _, err := conn.ExecContext(ctx, `UPDATE tmdb_jobs SET state='pending', attempts=0,
		next_attempt_at_ms=0, lease_until_ms=0, last_error_code='', updated_at_ms=strftime('%s','now')*1000
		WHERE media_item_id IN (SELECT id FROM media_items WHERE metadata_updated_at_ms>0 AND details_version=0)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `UPDATE media_items SET details_version=1 WHERE metadata_updated_at_ms>0 AND details_version=0`); err != nil {
		return err
	}
	for _, migration := range []struct{ column, sql string }{
		{"client_access_enabled", "ALTER TABLE system_settings ADD COLUMN client_access_enabled INTEGER NOT NULL DEFAULT 0"},
		{"client_access_allowed_countries", "ALTER TABLE system_settings ADD COLUMN client_access_allowed_countries TEXT NOT NULL DEFAULT 'CN'"},
		{"client_access_allow_unknown", "ALTER TABLE system_settings ADD COLUMN client_access_allow_unknown INTEGER NOT NULL DEFAULT 0"},
		{"client_access_lookup_mode", "ALTER TABLE system_settings ADD COLUMN client_access_lookup_mode TEXT NOT NULL DEFAULT 'strict'"},
		{"client_access_relay_cidrs", "ALTER TABLE system_settings ADD COLUMN client_access_relay_cidrs TEXT NOT NULL DEFAULT ''"},
		{"client_access_revision", "ALTER TABLE system_settings ADD COLUMN client_access_revision INTEGER NOT NULL DEFAULT 1"},
		{"traffic_billing_mode", "ALTER TABLE system_settings ADD COLUMN traffic_billing_mode TEXT NOT NULL DEFAULT 'bidirectional'"},
		{"traffic_reset_day", "ALTER TABLE system_settings ADD COLUMN traffic_reset_day INTEGER NOT NULL DEFAULT 1"},
		{"log_write_playback", "ALTER TABLE system_settings ADD COLUMN log_write_playback INTEGER NOT NULL DEFAULT 1"},
		{"log_write_video", "ALTER TABLE system_settings ADD COLUMN log_write_video INTEGER NOT NULL DEFAULT 1"},
		{"log_write_api", "ALTER TABLE system_settings ADD COLUMN log_write_api INTEGER NOT NULL DEFAULT 1"},
		{"log_write_auth", "ALTER TABLE system_settings ADD COLUMN log_write_auth INTEGER NOT NULL DEFAULT 1"},
		{"log_write_subtitle", "ALTER TABLE system_settings ADD COLUMN log_write_subtitle INTEGER NOT NULL DEFAULT 1"},
		{"log_write_asset", "ALTER TABLE system_settings ADD COLUMN log_write_asset INTEGER NOT NULL DEFAULT 1"},
		{"log_write_websocket", "ALTER TABLE system_settings ADD COLUMN log_write_websocket INTEGER NOT NULL DEFAULT 1"},
		{"log_resource_taxonomy_version", "ALTER TABLE system_settings ADD COLUMN log_resource_taxonomy_version INTEGER NOT NULL DEFAULT 0"},
		{"log_write_node", "ALTER TABLE system_settings ADD COLUMN log_write_node INTEGER NOT NULL DEFAULT 1"},
		{"log_write_user", "ALTER TABLE system_settings ADD COLUMN log_write_user INTEGER NOT NULL DEFAULT 1"},
		{"log_write_category", "ALTER TABLE system_settings ADD COLUMN log_write_category INTEGER NOT NULL DEFAULT 1"},
		{"log_write_status", "ALTER TABLE system_settings ADD COLUMN log_write_status INTEGER NOT NULL DEFAULT 1"},
		{"log_write_timeline", "ALTER TABLE system_settings ADD COLUMN log_write_timeline INTEGER NOT NULL DEFAULT 1"},
		{"log_write_upstream_ua", "ALTER TABLE system_settings ADD COLUMN log_write_upstream_ua INTEGER NOT NULL DEFAULT 1"},
		{"log_write_backend_address", "ALTER TABLE system_settings ADD COLUMN log_write_backend_address INTEGER NOT NULL DEFAULT 1"},
		{"log_display_node", "ALTER TABLE system_settings ADD COLUMN log_display_node INTEGER NOT NULL DEFAULT 1"},
		{"log_display_user", "ALTER TABLE system_settings ADD COLUMN log_display_user INTEGER NOT NULL DEFAULT 1"},
		{"log_display_category", "ALTER TABLE system_settings ADD COLUMN log_display_category INTEGER NOT NULL DEFAULT 1"},
		{"log_display_status", "ALTER TABLE system_settings ADD COLUMN log_display_status INTEGER NOT NULL DEFAULT 1"},
		{"log_display_timeline", "ALTER TABLE system_settings ADD COLUMN log_display_timeline INTEGER NOT NULL DEFAULT 1"},
		{"log_display_upstream_ua", "ALTER TABLE system_settings ADD COLUMN log_display_upstream_ua INTEGER NOT NULL DEFAULT 1"},
		{"log_display_backend_address", "ALTER TABLE system_settings ADD COLUMN log_display_backend_address INTEGER NOT NULL DEFAULT 1"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('system_settings') WHERE name=?", migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	for _, migration := range []struct{ column, sql string }{
		{"upstream_mode", "ALTER TABLE sites ADD COLUMN upstream_mode TEXT NOT NULL DEFAULT 'fixed'"},
		{"traffic_used_in", "ALTER TABLE sites ADD COLUMN traffic_used_in BIGINT NOT NULL DEFAULT -1"},
		{"traffic_used_out", "ALTER TABLE sites ADD COLUMN traffic_used_out BIGINT NOT NULL DEFAULT -1"},
		{"traffic_used_cache_out", "ALTER TABLE sites ADD COLUMN traffic_used_cache_out BIGINT NOT NULL DEFAULT 0"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('sites') WHERE name=?", migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	for _, migration := range []struct{ table, column, sql string }{
		{"control_nodes", "traffic_manual_offset_bytes", "ALTER TABLE control_nodes ADD COLUMN traffic_manual_offset_bytes BIGINT NOT NULL DEFAULT 0"},
		// Every pre-existing row was entered by an operator, so the backfill
		// default 'manual' states the truth rather than an unknown value.
		{"control_nodes", "address_source", "ALTER TABLE control_nodes ADD COLUMN address_source TEXT NOT NULL DEFAULT 'manual'"},
		{"control_nodes", "last_report_session_id", "ALTER TABLE control_nodes ADD COLUMN last_report_session_id TEXT NOT NULL DEFAULT ''"},
		{"control_nodes", "active_agent_session_id", "ALTER TABLE control_nodes ADD COLUMN active_agent_session_id TEXT NOT NULL DEFAULT ''"},
		{"control_nodes", "agent_session_epoch", "ALTER TABLE control_nodes ADD COLUMN agent_session_epoch BIGINT NOT NULL DEFAULT 0"},
		{"control_nodes", "agent_lease_id", "ALTER TABLE control_nodes ADD COLUMN agent_lease_id TEXT NOT NULL DEFAULT ''"},
		{"control_nodes", "event_spool_error", "ALTER TABLE control_nodes ADD COLUMN event_spool_error TEXT NOT NULL DEFAULT ''"},
		{"control_nodes", "event_queue_depth", "ALTER TABLE control_nodes ADD COLUMN event_queue_depth INTEGER NOT NULL DEFAULT 0"},
		{"control_nodes", "event_dropped", "ALTER TABLE control_nodes ADD COLUMN event_dropped BIGINT NOT NULL DEFAULT 0"},
		{"site_node_schedules", "agent_boot_id", "ALTER TABLE site_node_schedules ADD COLUMN agent_boot_id TEXT NOT NULL DEFAULT ''"},
		{"site_node_schedules", "agent_request_count", "ALTER TABLE site_node_schedules ADD COLUMN agent_request_count BIGINT NOT NULL DEFAULT 0"},
		{"site_node_schedules", "agent_last_request_at_ms", "ALTER TABLE site_node_schedules ADD COLUMN agent_last_request_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"site_node_schedules", "agent_last_status", "ALTER TABLE site_node_schedules ADD COLUMN agent_last_status INTEGER NOT NULL DEFAULT 0"},
		{"site_node_schedules", "config_pending_since_ms", "ALTER TABLE site_node_schedules ADD COLUMN config_pending_since_ms INTEGER NOT NULL DEFAULT 0"},
		{"site_node_schedules", "schedule_revision", "ALTER TABLE site_node_schedules ADD COLUMN schedule_revision BIGINT NOT NULL DEFAULT 1"},
		{"site_node_schedules", "applied_node_port", "ALTER TABLE site_node_schedules ADD COLUMN applied_node_port INTEGER NOT NULL DEFAULT 0"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", migration.table, migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "UPDATE site_node_schedules SET schedule_revision=1 WHERE schedule_revision<=0"); err != nil {
		return err
	}
	if previousSchemaVersion < 60 {
		// A node's mutable configured port can be ahead of the listener still
		// serving traffic. Backfill an entry port only when the persisted config
		// acknowledgement proves which node-wide listener was applied; otherwise
		// leave it unknown until the next accepted ACK or DNS cutover.
		if _, err := conn.ExecContext(ctx, `UPDATE site_node_schedules
			SET applied_node_port=COALESCE((
				SELECT CASE WHEN n.config_dirty=0 AND n.desired_config_hash<>''
					AND n.desired_config_hash=n.applied_config_hash
					AND n.config_revision=n.desired_config_revision
					AND n.config_revision=n.applied_config_revision
					THEN n.https_port ELSE 0 END
				FROM control_nodes n WHERE n.id=site_node_schedules.applied_node_id
			),0) WHERE applied_node_id IS NOT NULL`); err != nil {
			return err
		}
	}
	if previousSchemaVersion < 34 {
		// A pre-34 database had no durable invalidation bit. Preserve ready
		// nodes, but force a config fetch for any node whose desired snapshot is
		// blank or not yet applied.
		if _, err := conn.ExecContext(ctx, `UPDATE control_nodes SET config_dirty=CASE
			WHEN desired_config_hash='' OR desired_config_hash<>applied_config_hash THEN 1
			ELSE config_dirty END`); err != nil {
			return err
		}
	}
	if previousSchemaVersion < 36 {
		// Revision zero is reserved for legacy Agents that do not send the
		// revision field. Give every already-invalidated node a non-zero
		// generation so the first modern config fetch cannot be acknowledged by
		// an old heartbeat from before this migration.
		if _, err := conn.ExecContext(ctx, `UPDATE control_nodes SET
			config_revision=CASE WHEN config_revision=0 AND (config_dirty=1 OR desired_config_hash='' OR desired_config_hash<>applied_config_hash) THEN 1 ELSE config_revision END,
			desired_config_revision=CASE WHEN desired_config_hash<>'' THEN CASE WHEN config_revision>0 THEN config_revision ELSE 1 END ELSE 0 END,
			applied_config_revision=CASE WHEN desired_config_hash<>'' AND desired_config_hash=applied_config_hash THEN CASE WHEN config_revision>0 THEN config_revision ELSE 1 END ELSE 0 END`); err != nil {
			return err
		}
	}
	// Schema 32 introduced the per-site configuration application deadline.
	// Older databases have no reliable timestamp for schedules that were
	// already waiting on an Agent, so start their cooldown during migration.
	// Schedules whose hashes already agree remain ready and keep the zero value.
	if previousSchemaVersion < 32 {
		if _, err := conn.ExecContext(ctx, `
			UPDATE site_node_schedules
			SET config_pending_since_ms=?
			WHERE enabled=1
			  AND desired_node_id IS NOT NULL
			  AND config_pending_since_ms=0
			  AND EXISTS (
				  SELECT 1
				  FROM control_nodes n
				  WHERE n.id=site_node_schedules.desired_node_id
				    AND (
					    site_node_schedules.config_hash=''
					    OR n.desired_config_hash=''
					    OR n.applied_config_hash<>n.desired_config_hash
					    OR site_node_schedules.config_hash<>n.desired_config_hash
				    )
			  )
		`, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS node_request_events (
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		agent_boot_id TEXT NOT NULL,
		event_id BIGINT NOT NULL,
		event_uid TEXT NOT NULL DEFAULT '',
		received_at_ms INTEGER NOT NULL,
		processed_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(node_id, agent_boot_id, event_id)
	) WITHOUT ROWID; CREATE INDEX IF NOT EXISTS idx_node_request_events_received ON node_request_events(received_at_ms);`); err != nil {
		return err
	}
	if err := ensureSiteNodeDrainsSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureAgentRouteRevocationsSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureSiteNodeHostAliasesSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureHostTrafficSchema(ctx, conn); err != nil {
		return err
	}
	// Schema 45 briefly treated legacy host aliases as acknowledged during
	// migration. That could expire an offline Agent's old-host authorization
	// before it delivered its final buffered events. Schema 46 repairs only the
	// values written by that migration; genuinely acknowledged aliases retain
	// their lifecycle, while repaired rows remain pending until a real config
	// acknowledgement is recorded.
	if previousSchemaVersion == 45 {
		if _, err := conn.ExecContext(ctx, `UPDATE site_node_host_aliases
			SET acked_at_ms=0,finalization_expires_at_ms=0
			WHERE acked_at_ms=created_at_ms
			  AND finalization_expires_at_ms=expires_at_ms`); err != nil {
			return err
		}
	}
	var eventUIDColumnCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('node_request_events') WHERE name=?", "event_uid").Scan(&eventUIDColumnCount); err != nil {
		return err
	} else if eventUIDColumnCount == 0 {
		// The table may have been created by an older release. Add the stable
		// event identity before creating the partial unique index.
		if _, err := conn.ExecContext(ctx, "ALTER TABLE node_request_events ADD COLUMN event_uid TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_node_request_events_uid ON node_request_events(node_id,event_uid) WHERE event_uid <> ''"); err != nil {
		return err
	}
	var processedEventColumnCount int
	processedEventColumnAdded := false
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('node_request_events') WHERE name='processed_at_ms'").Scan(&processedEventColumnCount); err != nil {
		return err
	}
	if processedEventColumnCount == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE node_request_events ADD COLUMN processed_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		processedEventColumnAdded = true
	}
	if processedEventColumnAdded {
		// Rows recorded by older Controllers already had their request-log side
		// effects applied before an ACK was emitted. Mark them complete so the
		// first post-upgrade duplicate delivery does not replay history/metadata.
		if _, err := conn.ExecContext(ctx, "UPDATE node_request_events SET processed_at_ms=received_at_ms WHERE processed_at_ms=0"); err != nil {
			return err
		}
	}
	// Completed Agent identities remain in the replay ledger for its retention
	// window. Pending-cap checks must not walk those acknowledged rows on every
	// local request-log batch, especially when there are no pending events.
	if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_node_request_events_pending
		ON node_request_events(received_at_ms DESC,node_id,agent_boot_id,event_id) WHERE processed_at_ms=0`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS node_site_counters (
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		boot_id TEXT NOT NULL,
		last_bytes_in BIGINT NOT NULL DEFAULT 0,
		last_bytes_out BIGINT NOT NULL DEFAULT 0,
		last_request_count BIGINT NOT NULL DEFAULT 0,
		updated_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(node_id, site_id)
	) WITHOUT ROWID;
	CREATE TABLE IF NOT EXISTS node_site_traffic_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		bytes_in BIGINT NOT NULL DEFAULT 0,
		bytes_out BIGINT NOT NULL DEFAULT 0,
		requests BIGINT NOT NULL DEFAULT 0,
		recorded_at_ms INTEGER NOT NULL,
		UNIQUE(node_id, site_id, recorded_at_ms)
	);
	CREATE INDEX IF NOT EXISTS idx_node_site_traffic_site_time ON node_site_traffic_logs(site_id, recorded_at_ms);
	CREATE INDEX IF NOT EXISTS idx_node_site_traffic_node_time ON node_site_traffic_logs(node_id, recorded_at_ms);`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS installation_meta (
		id INTEGER PRIMARY KEY CHECK (id=1),
		install_uuid TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS watch_history_inbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		site_id INTEGER NOT NULL DEFAULT 0,
		session_hash TEXT NOT NULL DEFAULT '',
		observed_at_ms INTEGER NOT NULL DEFAULT 0,
		payload_json TEXT NOT NULL,
		created_at_ms INTEGER NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_watch_history_inbox_due ON watch_history_inbox(next_attempt_at_ms, id);`); err != nil {
		return err
	}
	for _, migration := range []struct{ column, sql string }{
		{"site_id", "ALTER TABLE watch_history_inbox ADD COLUMN site_id INTEGER NOT NULL DEFAULT 0"},
		{"session_hash", "ALTER TABLE watch_history_inbox ADD COLUMN session_hash TEXT NOT NULL DEFAULT ''"},
		{"observed_at_ms", "ALTER TABLE watch_history_inbox ADD COLUMN observed_at_ms INTEGER NOT NULL DEFAULT 0"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('watch_history_inbox') WHERE name=?", migration.column).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	// Recover metadata for inbox rows created before the columns existed. Rows
	// that are malformed remain marked with site_id=0 and will be discarded by
	// the normal inbox validator rather than being assigned to an arbitrary site.
	rows, err := conn.QueryContext(ctx, "SELECT id,payload_json FROM watch_history_inbox WHERE site_id=0 OR session_hash='' OR observed_at_ms=0")
	if err != nil {
		return err
	}
	type inboxMetadata struct {
		id    int64
		event watchHistoryEvent
	}
	metadata := make([]inboxMetadata, 0)
	for rows.Next() {
		var item inboxMetadata
		var payload string
		if err := rows.Scan(&item.id, &payload); err != nil {
			_ = rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(payload), &item.event); err == nil && item.event.SiteID > 0 && item.event.SessionHash != "" && item.event.ObservedAtMS > 0 {
			metadata = append(metadata, item)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range metadata {
		if _, err := conn.ExecContext(ctx, "UPDATE watch_history_inbox SET site_id=?,session_hash=?,observed_at_ms=? WHERE id=?", item.event.SiteID, item.event.SessionHash, item.event.ObservedAtMS, item.id); err != nil {
			return err
		}
	}
	var cacheSizeColumn int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('node_site_counters') WHERE name='cache_size_bytes'").Scan(&cacheSizeColumn); err != nil {
		return err
	}
	if cacheSizeColumn == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE node_site_counters ADD COLUMN cache_size_bytes BIGINT NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	for _, migration := range []struct{ column, sql string }{
		{"report_session_id", "ALTER TABLE node_site_counters ADD COLUMN report_session_id TEXT NOT NULL DEFAULT ''"},
		{"report_sequence", "ALTER TABLE node_site_counters ADD COLUMN report_sequence BIGINT NOT NULL DEFAULT 0"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('node_site_counters') WHERE name=?", migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS node_site_counter_epochs (
		node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		boot_id TEXT NOT NULL,
		last_bytes_in BIGINT NOT NULL DEFAULT 0,
		last_bytes_out BIGINT NOT NULL DEFAULT 0,
		last_request_count BIGINT NOT NULL DEFAULT 0,
		cache_size_bytes BIGINT NOT NULL DEFAULT 0,
		report_session_id TEXT NOT NULL DEFAULT '',
		report_sequence BIGINT NOT NULL DEFAULT 0,
		updated_at_ms INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(node_id,site_id,boot_id)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS idx_node_site_counter_epochs_session ON node_site_counter_epochs(node_id,report_session_id);`); err != nil {
		return err
	}
	if previousSchemaVersion < 51 {
		// Older rows are already represented in traffic history. Copy their
		// watermark instead of recounting the first report after an upgrade.
		// The node-wide sequence is not a site's captured sequence: another
		// site's page may have advanced it, so leave unknown values at zero.
		if _, err := conn.ExecContext(ctx, `UPDATE node_site_counters
			SET report_session_id=COALESCE((
				SELECT n.last_report_session_id FROM control_nodes n
				WHERE n.id=node_site_counters.node_id AND n.last_report_session_id<>''
				  AND (node_site_counters.boot_id=n.last_report_session_id
				    OR substr(node_site_counters.boot_id,1,length(n.last_report_session_id)+1)=n.last_report_session_id||':')
			),'') WHERE report_session_id=''`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO node_site_counter_epochs
			(node_id,site_id,boot_id,last_bytes_in,last_bytes_out,last_request_count,cache_size_bytes,report_session_id,report_sequence,updated_at_ms)
			SELECT node_id,site_id,boot_id,last_bytes_in,last_bytes_out,last_request_count,cache_size_bytes,report_session_id,report_sequence,updated_at_ms
			FROM node_site_counters`); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "UPDATE sites SET traffic_used_in=traffic_used/2, traffic_used_out=traffic_used-(traffic_used/2) WHERE traffic_used_in<0 OR traffic_used_out<0"); err != nil {
		return err
	}
	var logResourceTaxonomyVersion int
	if err := conn.QueryRowContext(ctx, "SELECT log_resource_taxonomy_version FROM system_settings WHERE id=1").Scan(&logResourceTaxonomyVersion); err != nil {
		return err
	}
	if logResourceTaxonomyVersion < 1 {
		if _, err := conn.ExecContext(ctx, `UPDATE system_settings SET
			log_write_playback=log_write_metadata,
			log_write_metadata=0,
			log_resource_taxonomy_version=1
			WHERE id=1`); err != nil {
			return err
		}
	}
	if err := ensurePanelSettingsListenPortSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureTelegramReportSettingsSchema(ctx, conn); err != nil {
		return err
	}
	for _, migration := range []struct{ column, sql string }{
		{"inbound_colo", "ALTER TABLE request_logs ADD COLUMN inbound_colo TEXT NOT NULL DEFAULT ''"},
		{"outbound_colo", "ALTER TABLE request_logs ADD COLUMN outbound_colo TEXT NOT NULL DEFAULT ''"},
		{"upstream_user_agent", "ALTER TABLE request_logs ADD COLUMN upstream_user_agent TEXT NOT NULL DEFAULT ''"},
		{"backend_address", "ALTER TABLE request_logs ADD COLUMN backend_address TEXT NOT NULL DEFAULT ''"},
		{"final_node", "ALTER TABLE request_logs ADD COLUMN final_node TEXT NOT NULL DEFAULT ''"},
		{"diagnostics_json", "ALTER TABLE request_logs ADD COLUMN diagnostics_json TEXT NOT NULL DEFAULT ''"},
		{"user_name", "ALTER TABLE request_logs ADD COLUMN user_name TEXT NOT NULL DEFAULT ''"},
		{"user_id", "ALTER TABLE request_logs ADD COLUMN user_id TEXT NOT NULL DEFAULT ''"},
		{"source_key", "ALTER TABLE request_logs ADD COLUMN source_key TEXT NOT NULL DEFAULT ''"},
		{"source_name", "ALTER TABLE request_logs ADD COLUMN source_name TEXT NOT NULL DEFAULT ''"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('request_logs') WHERE name=?", migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	var hasTimelineColumn int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('request_logs') WHERE name='timeline_at_ms'").Scan(&hasTimelineColumn); err != nil {
		return err
	}
	var hasWatchHistorySourceName int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('watch_history_sources') WHERE name='source_name'").Scan(&hasWatchHistorySourceName); err != nil {
		return err
	}
	if hasWatchHistorySourceName == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE watch_history_sources ADD COLUMN source_name TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if hasTimelineColumn == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE request_logs ADD COLUMN timeline_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE request_logs SET timeline_at_ms=recorded_at_ms"); err != nil {
			return err
		}
	}
	// public_host was introduced before ingress_mode on the unreleased Issue #28
	// branch. Migrate those rows to the secure host-only behavior instead of
	// silently retaining a public high-port listener.
	if _, err := conn.ExecContext(ctx, "UPDATE sites SET ingress_mode='host' WHERE public_host <> '' AND ingress_mode='port'"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_sites_public_host ON sites(public_host COLLATE NOCASE) WHERE public_host <> ''"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_sites_path_prefix ON sites(path_prefix COLLATE NOCASE) WHERE path_prefix <> ''"); err != nil {
		return err
	}

	var hasRequestsColumn int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('traffic_logs') WHERE name='requests'").Scan(&hasRequestsColumn); err != nil {
		return err
	}
	if hasRequestsColumn == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE traffic_logs ADD COLUMN requests BIGINT NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}

	// idx_traffic_site_hour and idx_traffic_site_minute enforce the same
	// physical uniqueness (site_id, recorded_at); only the bucket timestamp
	// written by addTrafficWithRequests changes from HH:00 to HH:MM. Preserve
	// every legacy hourly row, and only collapse exact duplicate timestamps on
	// very old databases that predate the unique index.
	var hasTrafficBucketIndex int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_traffic_site_hour','idx_traffic_site_minute')").Scan(&hasTrafficBucketIndex); err != nil {
		return err
	}
	if hasTrafficBucketIndex == 0 {
		if _, err := conn.ExecContext(ctx, `
			CREATE TABLE traffic_logs_dedup (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
				bytes_in BIGINT DEFAULT 0,
				bytes_out BIGINT DEFAULT 0,
				requests BIGINT NOT NULL DEFAULT 0,
				recorded_at DATETIME NOT NULL
			);
			INSERT INTO traffic_logs_dedup (site_id, bytes_in, bytes_out, requests, recorded_at)
			SELECT site_id, SUM(bytes_in), SUM(bytes_out), SUM(requests), recorded_at
			FROM traffic_logs
			GROUP BY site_id, recorded_at;
			DELETE FROM traffic_logs;
			INSERT INTO traffic_logs (site_id, bytes_in, bytes_out, requests, recorded_at)
			SELECT site_id, bytes_in, bytes_out, requests, recorded_at
			FROM traffic_logs_dedup;
			DROP TABLE traffic_logs_dedup;
		`); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_traffic_site_minute ON traffic_logs(site_id, recorded_at)"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DROP INDEX IF EXISTS idx_traffic_site_hour"); err != nil {
		return err
	}
	var hasTrafficRecordedMS int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('traffic_logs') WHERE name='recorded_at_ms'").Scan(&hasTrafficRecordedMS); err != nil {
		return err
	}
	if hasTrafficRecordedMS == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE traffic_logs ADD COLUMN recorded_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	var legacyTrafficCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM traffic_logs WHERE recorded_at_ms=0").Scan(&legacyTrafficCount); err != nil {
		return err
	}
	if legacyTrafficCount > 0 {
		rows, err := conn.QueryContext(ctx, "SELECT id, recorded_at FROM traffic_logs WHERE recorded_at_ms=0")
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var recordedAt string
			if err := rows.Scan(&id, &recordedAt); err != nil {
				rows.Close()
				return err
			}
			if recordedAtMS := trafficWallClockMillis(recordedAt); recordedAtMS > 0 {
				if _, err := conn.ExecContext(ctx, "UPDATE traffic_logs SET recorded_at_ms=? WHERE id=?", recordedAtMS, id); err != nil {
					rows.Close()
					return err
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	if _, err := conn.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_traffic_site_time_ms ON traffic_logs(site_id, recorded_at_ms)"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_traffic_time_ms ON traffic_logs(recorded_at_ms)"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_node_site_traffic_time ON node_site_traffic_logs(recorded_at_ms)"); err != nil {
		return err
	}
	// Agent traffic was historically kept only in node_site_traffic_logs. Once
	// lifetime directional columns are available, fold that history into the
	// site totals exactly once during the schema 30 migration.
	if previousSchemaVersion < 30 {
		if _, err := conn.ExecContext(ctx, `
			UPDATE sites
			SET traffic_used_in=traffic_used_in+COALESCE((SELECT SUM(bytes_in) FROM node_site_traffic_logs n WHERE n.site_id=sites.id),0),
				traffic_used_out=traffic_used_out+COALESCE((SELECT SUM(bytes_out) FROM node_site_traffic_logs n WHERE n.site_id=sites.id),0),
				traffic_used=traffic_used+COALESCE((SELECT SUM(bytes_in+bytes_out) FROM node_site_traffic_logs n WHERE n.site_id=sites.id),0)
		`); err != nil {
			return err
		}
	}
	if previousSchemaVersion < 58 {
		if err := backfillWatchHistorySourceAddresses(ctx, conn); err != nil {
			return err
		}
	}
	if err := ensureTelegramTrafficAlertStateSchema(ctx, conn, previousSchemaVersion); err != nil {
		return err
	}
	if err := ensureClientAccessPolicySyncSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureWatchBanSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureScheduleDNSGraceSchema(ctx, conn); err != nil {
		return err
	}
	if err := repairLegacyTMDBCredentialState(ctx, conn, previousSchemaVersion); err != nil {
		return err
	}
	for _, migration := range []struct{ table, column, sql string }{
		{"traffic_logs", "cache_bytes_out", "ALTER TABLE traffic_logs ADD COLUMN cache_bytes_out BIGINT NOT NULL DEFAULT 0"},
		{"node_site_traffic_logs", "cache_bytes_out", "ALTER TABLE node_site_traffic_logs ADD COLUMN cache_bytes_out BIGINT NOT NULL DEFAULT 0"},
		{"node_site_counters", "last_cache_bytes_out", "ALTER TABLE node_site_counters ADD COLUMN last_cache_bytes_out BIGINT NOT NULL DEFAULT 0"},
		{"node_site_counter_epochs", "last_cache_bytes_out", "ALTER TABLE node_site_counter_epochs ADD COLUMN last_cache_bytes_out BIGINT NOT NULL DEFAULT 0"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", migration.table, migration.column).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
		}
	}
	if err := ensureMachineAttributionSchema(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", databaseSchemaVersion)); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// Only earlier releases wrote temporary connection/test errors as permanent
// credential invalidation. Repair that singleton once during schema upgrade;
// conclusive auth/decrypt errors and unrecognized invalid states stay closed.
func repairLegacyTMDBCredentialState(ctx context.Context, conn *sql.Conn, previousVersion int) error {
	if previousVersion >= 59 {
		return nil
	}
	_, err := conn.ExecContext(ctx, `UPDATE tmdb_settings SET credential_state='unknown'
		WHERE id=1 AND token_ciphertext<>'' AND credential_state='invalid' AND last_error_code IN (
			'network','rate_limited','server','read','http_error','client_error','redirect',
			'response_too_large','invalid_json','invalid_content_type','invalid_configuration',
			'client_unavailable','invalid_endpoint','invalid_request')`)
	return err
}

// An authority is intentionally absent from the original source digest. Recover
// it only when a successful API request reproduces an existing namespaced item
// key exactly. Stream backends and time proximity cannot identify a frontend.
// All candidate queries are limited so retained request logs do not turn startup
// into an unbounded URL/hash scan; later playback fills any remaining sources.
func backfillWatchHistorySourceAddresses(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT mi.site_id,substr(mi.upstream_item_id,7,64)
		FROM media_items mi
		WHERE substr(mi.upstream_item_id,1,6)=char(31)||'whs1:'
			AND substr(mi.upstream_item_id,71,1)=':' AND length(mi.upstream_item_id)>71
			AND NOT EXISTS (SELECT 1 FROM watch_history_sources whs
				WHERE whs.site_id=mi.site_id AND whs.source_key=substr(mi.upstream_item_id,7,64))
		GROUP BY mi.site_id,substr(mi.upstream_item_id,7,64)
		ORDER BY MAX(mi.updated_at_ms) DESC LIMIT ?`, watchHistorySourceBackfillSourceLimit)
	if err != nil {
		return err
	}
	missing := make(map[int64]map[string]bool)
	var siteIDs []int64
	for rows.Next() {
		var siteID int64
		var sourceKey string
		if err := rows.Scan(&siteID, &sourceKey); err != nil {
			rows.Close()
			return err
		}
		if len(sourceKey) != 64 || !isHexString(sourceKey) {
			continue
		}
		if missing[siteID] == nil {
			if len(siteIDs) == watchHistorySourceBackfillSiteLimit {
				continue
			}
			siteIDs = append(siteIDs, siteID)
			missing[siteID] = make(map[string]bool)
		}
		missing[siteID][sourceKey] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	remaining := watchHistorySourceBackfillCandidateLimit
	for _, siteID := range siteIDs {
		// Playback sync has the strongest frontend evidence. Metadata is a
		// fallback only for still-unresolved digests at the same site.
		for _, category := range []string{requestLogCategoryPlaybackSync, requestLogCategoryMetadata} {
			if remaining == 0 || len(missing[siteID]) == 0 {
				break
			}
			limit := watchHistorySourceBackfillPerCategoryLimit
			if limit > remaining {
				limit = remaining
			}
			rows, err := conn.QueryContext(ctx, `SELECT backend_address,path FROM request_logs
				WHERE site_id=? AND resource_category=? AND status_code>=200 AND status_code<300
					AND backend_address<>''
				ORDER BY recorded_at_ms DESC,id DESC LIMIT ?`, siteID, category, limit)
			if err != nil {
				return err
			}
			recovered := make(map[string]string)
			for rows.Next() {
				var backendAddress, path string
				if err := rows.Scan(&backendAddress, &path); err != nil {
					rows.Close()
					return err
				}
				remaining--
				sourceKey, sourceAddress := watchHistorySourceFromRequestLog(backendAddress, path, category)
				if missing[siteID][sourceKey] && sourceAddress != "" {
					recovered[sourceKey] = sourceAddress
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for sourceKey, sourceAddress := range recovered {
				if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO watch_history_sources
					(site_id,source_key,source_address) VALUES (?,?,?)`, siteID, sourceKey, sourceAddress); err != nil {
					return err
				}
				delete(missing[siteID], sourceKey)
			}
		}
		if remaining == 0 {
			break
		}
	}
	return nil
}

func watchHistorySourceFromRequestLog(backendAddress, path, category string) (string, string) {
	if len(backendAddress) > watchHistoryMaxSourceAddressBytes || len(path) > requestLogMaxPathBytes {
		return "", ""
	}
	target, err := url.Parse(backendAddress)
	if err != nil {
		return "", ""
	}
	requestURL, err := url.Parse(path)
	if err != nil || requestURL.IsAbs() || requestURL.Host != "" || !strings.HasPrefix(requestURL.Path, "/") {
		return "", ""
	}
	mount, route, matched := watchHistorySourceRoute(requestURL.Path)
	if !matched {
		return "", ""
	}
	switch category {
	case requestLogCategoryPlaybackSync:
		if !isRequestLogPlaybackActivityPath(route) {
			return "", ""
		}
	case requestLogCategoryMetadata:
		if !isWatchHistoryMetadataPath(route) && !isWatchHistoryMetadataCollectionPath(route) {
			return "", ""
		}
	default:
		return "", ""
	}
	address := watchHistorySourceAddress(target, mount)
	if address == "" {
		return "", ""
	}
	return watchHistorySourceDigest(watchHistorySourceAuthority(target), mount), address
}

func ensurePanelSettingsListenPortSchema(ctx context.Context, conn *sql.Conn) error {
	for _, migration := range []struct{ column, sql string }{
		{"listen_port", "ALTER TABLE panel_settings ADD COLUMN listen_port INTEGER NOT NULL DEFAULT 0"},
		{"acme_email", "ALTER TABLE panel_settings ADD COLUMN acme_email TEXT NOT NULL DEFAULT ''"},
		{"acme_dns_provider", "ALTER TABLE panel_settings ADD COLUMN acme_dns_provider TEXT NOT NULL DEFAULT 'cloudflare'"},
		{"acme_token_ciphertext", "ALTER TABLE panel_settings ADD COLUMN acme_token_ciphertext TEXT NOT NULL DEFAULT ''"},
		{"acme_staging", "ALTER TABLE panel_settings ADD COLUMN acme_staging INTEGER NOT NULL DEFAULT 0"},
		{"tls_disabled_reason", "ALTER TABLE panel_settings ADD COLUMN tls_disabled_reason TEXT NOT NULL DEFAULT ''"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('panel_settings') WHERE name=?", migration.column).Scan(&found); err != nil {
			return err
		}
		if found != 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
			return err
		}
	}
	return nil
}

// ensureTelegramReportSettingsSchema adds the traffic proximity warning
// threshold to databases created before the column existed. The DEFAULT is the
// product default (80%), so an existing row is backfilled to a working warning
// line rather than to the 0 sentinel that means "warnings disabled". That
// distinction matters because 0 is the operator's explicit opt-out value.
func ensureTelegramReportSettingsSchema(ctx context.Context, conn *sql.Conn) error {
	var found int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('telegram_report_settings') WHERE name='traffic_warning_percent'").Scan(&found); err != nil {
		return err
	}
	if found != 0 {
		return nil
	}
	_, err := conn.ExecContext(ctx, "ALTER TABLE telegram_report_settings ADD COLUMN traffic_warning_percent INTEGER NOT NULL DEFAULT 80")
	return err
}

// ensureSiteNodeDrainsSchema upgrades the original site_id-only drain table to
// a per-site/per-node ledger. A fast A→B→C sequence must retain both A and B
// until their admitted streams have delivered a final snapshot. The migration
// also captures the former public host for late request events.
func ensureSiteNodeDrainsSchema(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA table_info('site_node_drains')")
	if err != nil {
		return err
	}
	defer rows.Close()
	var sitePK, nodePK int
	hasPublicHost := false
	hasAckedAt := false
	hasFinalizationExpiry := false
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		switch name {
		case "site_id":
			sitePK = pk
		case "node_id":
			nodePK = pk
		case "public_host":
			hasPublicHost = true
		case "acked_at_ms":
			hasAckedAt = true
		case "finalization_expires_at_ms":
			hasFinalizationExpiry = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if sitePK == 1 && nodePK == 2 && hasPublicHost {
		if !hasAckedAt {
			if _, err := conn.ExecContext(ctx, "ALTER TABLE site_node_drains ADD COLUMN acked_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		if !hasFinalizationExpiry {
			if _, err := conn.ExecContext(ctx, "ALTER TABLE site_node_drains ADD COLUMN finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE site_node_drains_new (
			site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
			node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
			public_host TEXT NOT NULL DEFAULT '',
			expires_at_ms INTEGER NOT NULL,
			created_at_ms INTEGER NOT NULL,
			acked_at_ms INTEGER NOT NULL DEFAULT 0,
			finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(site_id,node_id)
		);
		INSERT OR REPLACE INTO site_node_drains_new(site_id,node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms)
			SELECT d.site_id,d.node_id,LOWER(TRIM(COALESCE(s.public_host,''))),d.expires_at_ms,d.created_at_ms,0,0
			FROM site_node_drains d LEFT JOIN sites s ON s.id=d.site_id;
		DROP TABLE site_node_drains;
		ALTER TABLE site_node_drains_new RENAME TO site_node_drains;
		CREATE INDEX IF NOT EXISTS idx_site_node_drains_node_expiry ON site_node_drains(node_id,expires_at_ms);
	`); err != nil {
		return fmt.Errorf("migrate site node drain ledger: %w", err)
	}
	return nil
}

// ensureSiteNodeHostAliasesSchema upgrades host-rename aliases to the same
// acknowledgement-safe lifecycle used by node drains. Existing aliases stay
// pending until an Agent confirms the configuration that contains the new
// host; only then does their finalization window begin.
func ensureSiteNodeHostAliasesSchema(ctx context.Context, conn *sql.Conn) error {
	for _, migration := range []struct {
		column string
		sql    string
	}{
		{"acked_at_ms", "ALTER TABLE site_node_host_aliases ADD COLUMN acked_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"finalization_expires_at_ms", "ALTER TABLE site_node_host_aliases ADD COLUMN finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('site_node_host_aliases') WHERE name=?", migration.column).Scan(&found); err != nil {
			return err
		}
		if found != 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, migration.sql); err != nil {
			return err
		}
	}
	return nil
}

// ensureAgentRouteRevocationsSchema keeps force-stop tombstones independent
// from the sites table. Deleting a site must not cascade away the marker before
// the next Agent config fetch can stop an old generation.
func ensureAgentRouteRevocationsSchema(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA table_info('agent_route_revocations')")
	if err != nil {
		return err
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !columns["node_id"] || !columns["site_id"] {
		return errors.New("agent_route_revocations table has an invalid schema")
	}
	if !columns["public_host"] {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE agent_route_revocations ADD COLUMN public_host TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if !columns["acked_at_ms"] {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE agent_route_revocations ADD COLUMN acked_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if !columns["finalization_expires_at_ms"] {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE agent_route_revocations ADD COLUMN finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	// Existing releases declared a sites foreign key. Rebuild the table when
	// that legacy definition is present; SQLite has no ALTER TABLE DROP FK.
	fkRows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_list('agent_route_revocations')")
	if err != nil {
		return err
	}
	hasSitesFK := false
	for fkRows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		if err := fkRows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			fkRows.Close()
			return err
		}
		if strings.EqualFold(table, "sites") {
			hasSitesFK = true
		}
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return err
	}
	if err := fkRows.Close(); err != nil {
		return err
	}
	if !hasSitesFK {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE agent_route_revocations_new (
			node_id INTEGER NOT NULL REFERENCES control_nodes(id) ON DELETE CASCADE,
			site_id INTEGER NOT NULL,
			public_host TEXT NOT NULL DEFAULT '',
			created_at_ms INTEGER NOT NULL,
			acked_at_ms INTEGER NOT NULL DEFAULT 0,
			finalization_expires_at_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(node_id,site_id)
		) WITHOUT ROWID;
		INSERT OR REPLACE INTO agent_route_revocations_new(node_id,site_id,public_host,created_at_ms,acked_at_ms,finalization_expires_at_ms)
			SELECT r.node_id,r.site_id,LOWER(TRIM(COALESCE(NULLIF(TRIM(r.public_host),''), NULLIF(TRIM(s.public_host),''), ''))),r.created_at_ms,0,0
			FROM agent_route_revocations r LEFT JOIN sites s ON s.id=r.site_id;
		DROP TABLE agent_route_revocations;
		ALTER TABLE agent_route_revocations_new RENAME TO agent_route_revocations;
	`); err != nil {
		return fmt.Errorf("migrate agent route revocations: %w", err)
	}
	return nil
}

func sqliteColumnExists(ctx context.Context, conn *sql.Conn, column string) (bool, error) {
	var count int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('sites') WHERE name=?", column).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

const dynamicObservationTableDDL = `
CREATE TABLE dynamic_observations (
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	canonical_authority TEXT NOT NULL,
	source TEXT NOT NULL CHECK(source IN ('redirect', 'playback_info', 'hls', 'dash')),
	decision TEXT NOT NULL CHECK(decision IN ('allowed', 'denied')),
	reason_code TEXT NOT NULL CHECK(reason_code IN (
		'redirect_allowed',
		'candidate_allowed',
		'invalid_location',
		'unsupported_status',
		'redirect_loop',
		'hop_limit',
		'scheme_denied',
		'port_denied',
		'domain_denied',
		'https_downgrade_denied',
		'self_target',
		'dns_failure',
		'address_denied',
		'dial_failure',
		'tls_failure',
		'capacity_limit',
		'rate_limit',
		'parse_failure',
		'request_unclassified',
		'structured_body_limit',
		'playback_info_denied',
		'hls_feature_denied',
		'dash_feature_denied',
		'redirect_body_replay_denied',
		'capability_invalid',
		'capability_expired',
		'response_failure',
		'runtime_unavailable'
	)),
	first_seen_ms INTEGER NOT NULL CHECK(first_seen_ms >= 0),
	last_seen_ms INTEGER NOT NULL CHECK(last_seen_ms >= first_seen_ms),
	count INTEGER NOT NULL CHECK(count > 0),
	PRIMARY KEY(site_id, canonical_authority, source, decision, reason_code)
) WITHOUT ROWID;`

const dynamicObservationIndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_dynamic_observations_site_last_seen
	ON dynamic_observations(site_id, last_seen_ms DESC);
CREATE INDEX IF NOT EXISTS idx_dynamic_observations_last_seen
	ON dynamic_observations(last_seen_ms);`

const (
	dynamicObservationSchemaCurrent  = "current"
	dynamicObservationSchemaPrevious = "previous"
	dynamicObservationSchemaLegacy   = "legacy"
	dynamicObservationSchemaInvalid  = "invalid"
)

func compactSQLiteDDL(value string) string {
	var compact strings.Builder
	compact.Grow(len(value))
	for _, character := range strings.ToLower(value) {
		if !unicode.IsSpace(character) {
			compact.WriteRune(character)
		}
	}
	return compact.String()
}

func dynamicObservationSchemaState(tableSQL string) string {
	compact := compactSQLiteDDL(tableSQL)
	common := []string{
		"check(decisionin('allowed','denied'))",
		"check(first_seen_ms>=0)",
		"check(last_seen_ms>=first_seen_ms)",
		"check(count>0)",
		"site_idintegernotnullreferencessites(id)ondeletecascade",
		")withoutrowid",
	}
	for _, fragment := range common {
		if !strings.Contains(compact, fragment) {
			return dynamicObservationSchemaInvalid
		}
	}
	currentSource := "check(sourcein('redirect','playback_info','hls','dash'))"
	currentReasons := "check(reason_codein('redirect_allowed','candidate_allowed','invalid_location','unsupported_status','redirect_loop','hop_limit','scheme_denied','port_denied','domain_denied','https_downgrade_denied','self_target','dns_failure','address_denied','dial_failure','tls_failure','capacity_limit','rate_limit','parse_failure','request_unclassified','structured_body_limit','playback_info_denied','hls_feature_denied','dash_feature_denied','redirect_body_replay_denied','capability_invalid','capability_expired','response_failure','runtime_unavailable'))"
	if strings.Contains(compact, currentSource) && strings.Contains(compact, currentReasons) {
		return dynamicObservationSchemaCurrent
	}
	previousReasons := "check(reason_codein('redirect_allowed','candidate_allowed','invalid_location','unsupported_status','redirect_loop','hop_limit','scheme_denied','port_denied','domain_denied','https_downgrade_denied','self_target','dns_failure','address_denied','dial_failure','tls_failure','capacity_limit','rate_limit','parse_failure','capability_invalid','capability_expired','response_failure','runtime_unavailable'))"
	if strings.Contains(compact, currentSource) && strings.Contains(compact, previousReasons) {
		return dynamicObservationSchemaPrevious
	}
	legacySource := "check(source='redirect')"
	legacyReasons := "check(reason_codein('redirect_allowed','invalid_location','unsupported_status','redirect_loop','hop_limit','scheme_denied','port_denied','domain_denied','https_downgrade_denied','self_target','dns_failure','address_denied','dial_failure','tls_failure','capacity_limit','rate_limit','response_failure','runtime_unavailable'))"
	if strings.Contains(compact, legacySource) && strings.Contains(compact, legacyReasons) {
		return dynamicObservationSchemaLegacy
	}
	return dynamicObservationSchemaInvalid
}

func ensureSiteIconPacksSchema(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS site_icon_packs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pack_name TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		source_url TEXT NOT NULL DEFAULT '',
		icons_json TEXT NOT NULL DEFAULT '[]',
		is_active INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_site_icon_packs_single_active ON site_icon_packs(is_active) WHERE is_active=1;`); err != nil {
		return err
	}
	var legacyTableCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='site_icon_pack'").Scan(&legacyTableCount); err != nil {
		return err
	}
	if legacyTableCount == 0 {
		return nil
	}
	var packName, description, sourceURL, iconsJSON, updatedAt string
	err := conn.QueryRowContext(ctx, "SELECT pack_name, description, source_url, icons_json, updated_at FROM site_icon_pack WHERE id=1").Scan(&packName, &description, &sourceURL, &iconsJSON, &updatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		trimmedIcons := strings.TrimSpace(iconsJSON)
		nonEmpty := strings.TrimSpace(packName) != "" || strings.TrimSpace(description) != "" || strings.TrimSpace(sourceURL) != "" || (trimmedIcons != "" && trimmedIcons != "[]")
		if nonEmpty {
			var activeCount int
			if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM site_icon_packs WHERE is_active=1").Scan(&activeCount); err != nil {
				return err
			}
			isActive := 0
			if activeCount == 0 {
				isActive = 1
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO site_icon_packs (pack_name, description, source_url, icons_json, is_active, updated_at) VALUES (?,?,?,?,?,?)", packName, description, sourceURL, iconsJSON, isActive, updatedAt); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "DROP TABLE site_icon_pack"); err != nil {
		return err
	}
	return nil
}

func ensureDynamicObservationSchema(ctx context.Context, conn *sql.Conn) error {
	var tableSQL string
	err := conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='dynamic_observations'").Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := conn.ExecContext(ctx, dynamicObservationTableDDL+dynamicObservationIndexesDDL); err != nil {
			return fmt.Errorf("create dynamic_observations schema: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect dynamic_observations table SQL: %w", err)
	}
	switch dynamicObservationSchemaState(tableSQL) {
	case dynamicObservationSchemaCurrent:
		if _, err := conn.ExecContext(ctx, dynamicObservationIndexesDDL); err != nil {
			return fmt.Errorf("create dynamic observation indexes: %w", err)
		}
		return nil
	case dynamicObservationSchemaPrevious, dynamicObservationSchemaLegacy:
		var staleTable int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='dynamic_observations_legacy'").Scan(&staleTable); err != nil {
			return fmt.Errorf("inspect legacy dynamic observation table: %w", err)
		}
		if staleTable != 0 {
			return fmt.Errorf("dynamic_observations_legacy already exists")
		}
		migrationSQL := `
ALTER TABLE dynamic_observations RENAME TO dynamic_observations_legacy;
` + dynamicObservationTableDDL + `
INSERT INTO dynamic_observations
	(site_id, canonical_authority, source, decision, reason_code, first_seen_ms, last_seen_ms, count)
SELECT site_id, canonical_authority, source, decision, reason_code, first_seen_ms, last_seen_ms, count
FROM dynamic_observations_legacy;
DROP TABLE dynamic_observations_legacy;
` + dynamicObservationIndexesDDL
		if _, err := conn.ExecContext(ctx, migrationSQL); err != nil {
			return fmt.Errorf("migrate dynamic_observations enum constraints: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("dynamic_observations contains unrecognized or unsafe constraints")
	}
}

func validateDynamicObservationSchema(ctx context.Context, conn *sql.Conn) error {
	type columnSpec struct {
		name               string
		typeName           string
		primaryKeyPosition int
	}
	expected := []columnSpec{
		{name: "site_id", typeName: "INTEGER", primaryKeyPosition: 1},
		{name: "canonical_authority", typeName: "TEXT", primaryKeyPosition: 2},
		{name: "source", typeName: "TEXT", primaryKeyPosition: 3},
		{name: "decision", typeName: "TEXT", primaryKeyPosition: 4},
		{name: "reason_code", typeName: "TEXT", primaryKeyPosition: 5},
		{name: "first_seen_ms", typeName: "INTEGER"},
		{name: "last_seen_ms", typeName: "INTEGER"},
		{name: "count", typeName: "INTEGER"},
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT name, upper(type), "notnull", dflt_value, pk
		FROM pragma_table_info('dynamic_observations')
		ORDER BY cid`)
	if err != nil {
		return fmt.Errorf("inspect dynamic_observations schema: %w", err)
	}
	position := 0
	for rows.Next() {
		if position >= len(expected) {
			_ = rows.Close()
			return fmt.Errorf("dynamic_observations contains unexpected columns")
		}
		var name, typeName string
		var notNull, primaryKeyPosition int
		var defaultValue sql.NullString
		if err := rows.Scan(&name, &typeName, &notNull, &defaultValue, &primaryKeyPosition); err != nil {
			_ = rows.Close()
			return fmt.Errorf("inspect dynamic_observations column: %w", err)
		}
		want := expected[position]
		if name != want.name || typeName != want.typeName || notNull != 1 || defaultValue.Valid || primaryKeyPosition != want.primaryKeyPosition {
			_ = rows.Close()
			return fmt.Errorf("dynamic_observations column %d has an invalid definition", position)
		}
		position++
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("inspect dynamic_observations schema: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close dynamic_observations schema rows: %w", err)
	}
	if position != len(expected) {
		return fmt.Errorf("dynamic_observations is missing required columns")
	}

	var tableSQL string
	if err := conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='dynamic_observations'").Scan(&tableSQL); err != nil {
		return fmt.Errorf("inspect dynamic_observations table SQL: %w", err)
	}
	if dynamicObservationSchemaState(tableSQL) != dynamicObservationSchemaCurrent {
		return fmt.Errorf("dynamic_observations enum constraints are invalid")
	}

	for _, index := range []struct {
		name    string
		columns []string
	}{
		{name: "idx_dynamic_observations_site_last_seen", columns: []string{"site_id", "last_seen_ms"}},
		{name: "idx_dynamic_observations_last_seen", columns: []string{"last_seen_ms"}},
	} {
		indexRows, err := conn.QueryContext(ctx, "SELECT name FROM pragma_index_info(?) ORDER BY seqno", index.name)
		if err != nil {
			return fmt.Errorf("inspect dynamic observation index %s: %w", index.name, err)
		}
		columns := make([]string, 0, len(index.columns))
		for indexRows.Next() {
			var column string
			if err := indexRows.Scan(&column); err != nil {
				_ = indexRows.Close()
				return fmt.Errorf("inspect dynamic observation index %s: %w", index.name, err)
			}
			columns = append(columns, column)
		}
		if err := indexRows.Err(); err != nil {
			_ = indexRows.Close()
			return fmt.Errorf("inspect dynamic observation index %s: %w", index.name, err)
		}
		if err := indexRows.Close(); err != nil {
			return fmt.Errorf("close dynamic observation index %s rows: %w", index.name, err)
		}
		if len(columns) != len(index.columns) {
			return fmt.Errorf("dynamic observation index %s has an invalid definition", index.name)
		}
		for i := range columns {
			if columns[i] != index.columns[i] {
				return fmt.Errorf("dynamic observation index %s has an invalid definition", index.name)
			}
		}
	}
	return nil
}
