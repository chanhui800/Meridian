package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hostNICLiveSampleInterval = 2 * time.Second
	hostNICPersistInterval    = 5 * time.Second
	hostNICRateStaleWindow    = 20 * time.Second
	nodeNICLogRetentionDays   = 366
	maxAgentNICRateBPS        = 1e15 // ~8 Pbps ceiling prevents float64 +Inf aggregation overflow
)

type HostTrafficState struct {
	alertCycleID             int64
	Enabled                  bool                   `json:"enabled"`
	BillingInterfaces        []string               `json:"billing_interfaces"`
	BillingMode              string                 `json:"billing_mode"`
	ResetDay                 int                    `json:"reset_day"`
	TrafficQuota             int64                  `json:"traffic_quota"`
	TrafficManualOffsetBytes int64                  `json:"traffic_manual_offset_bytes"`
	CycleStartedAtMS         int64                  `json:"cycle_started_at_ms"`
	PeriodRXBytes            int64                  `json:"period_rx_bytes"`
	PeriodTXBytes            int64                  `json:"period_tx_bytes"`
	LifetimeRXBytes          int64                  `json:"lifetime_rx_bytes"`
	LifetimeTXBytes          int64                  `json:"lifetime_tx_bytes"`
	InterfaceName            string                 `json:"interface_name"`
	IconName                 string                 `json:"icon_name"`
	IconURL                  string                 `json:"icon_url"`
	NetworkScope             string                 `json:"network_scope"`
	AvailableInterfaces      []NodeNetworkInterface `json:"available_interfaces"`
	LastSeenAtMS             int64                  `json:"last_seen_at_ms"`
	UpdatedAtMS              int64                  `json:"updated_at_ms"`
	TrafficUsed              int64                  `json:"traffic_used"`
	TrafficRemaining         int64                  `json:"traffic_remaining"`
	Depleted                 bool                   `json:"depleted"`
	MeridianTrafficBytes     int64                  `json:"meridian_traffic_bytes"`
	OtherTrafficBytes        int64                  `json:"other_traffic_bytes"`
	MeridianSharePercent     float64                `json:"meridian_share_percent"`
	OtherSharePercent        float64                `json:"other_share_percent"`
	CurrentDownloadBPS       float64                `json:"current_download_bps"`
	CurrentUploadBPS         float64                `json:"current_upload_bps"`
	RateValid                bool                   `json:"rate_valid"`
}

type HostTrafficUpdateInput struct {
	BillingInterfaces        []string `json:"billing_interfaces"`
	BillingMode              string   `json:"billing_mode"`
	ResetDay                 int      `json:"reset_day"`
	TrafficQuota             int64    `json:"traffic_quota"`
	TrafficManualOffsetBytes int64    `json:"traffic_manual_offset_bytes"`
	CalibratedUsedBytes      *int64   `json:"calibrated_used_bytes,omitempty"`
	ExpectedCycleStartMS     *int64   `json:"expected_cycle_start_ms,omitempty"`
}

var errStaleBillingCycle = hostTrafficValidationError{message:"计费周期已变更，请刷新后重新保存"}

type nodeLiveNICState struct {
	Counters          []nicDeviceCounter
	NodeID            int64
	SessionID         string
	CounterEpoch      string
	TelemetrySequence int64
	InterfaceName     string
	RXBytes           int64
	TXBytes           int64
	DownloadBPS       float64
	UploadBPS         float64
	RateValid         bool
	SampledAtMS       int64
	ReceivedAtMS      int64
}

type hostTrafficValidationError struct {
	message string
}

func (e hostTrafficValidationError) Error() string { return e.message }

type hostNICSamplerState struct {
	// Serialize configuration, device reads and persistence. Wall-clock
	// timestamps are for billing boundaries, not for ordering kernel reads.
	mu          sync.Mutex
	lastCapture time.Time
}

type nicTrafficBucket struct {
	RXBytes        int64
	TXBytes        int64
	BillableBytes  int64
	CoveredSeconds float64
	PeakRXBPS      float64
	PeakTXBPS      float64
}

type nicMeridianBucket struct {
	PayloadBytes  int64
	BillableBytes int64
}

type ClusterNICMachineSummary struct {
	nicSample            nodeLiveNICState
	Target               string   `json:"target"` // "host" or "node:<id>"
	NodeID               int64    `json:"node_id"`
	Name                 string   `json:"name"`
	IconName             string   `json:"icon_name"`
	IconURL              string   `json:"icon_url"`
	Kind                 string   `json:"kind"` // "host" or "node"
	Online               bool     `json:"online"`
	InterfaceName        string   `json:"interface_name"`
	BillingInterfaces    []string `json:"billing_interfaces"`
	BillingMode          string   `json:"billing_mode"`
	NetworkScope         string   `json:"network_scope,omitempty"`
	ResetDay             int      `json:"reset_day"`
	TrafficQuota         int64    `json:"traffic_quota"`
	TrafficUsed          int64    `json:"traffic_used"`
	PeriodRXBytes        int64    `json:"period_rx_bytes"`
	PeriodTXBytes        int64    `json:"period_tx_bytes"`
	MeridianTrafficBytes int64    `json:"meridian_traffic_bytes"`
	OtherTrafficBytes    int64    `json:"other_traffic_bytes"`
	MeridianSharePercent float64  `json:"meridian_share_percent"`
	OtherSharePercent    float64  `json:"other_share_percent"`
	CurrentDownloadBPS   float64  `json:"current_download_bps"`
	CurrentUploadBPS     float64  `json:"current_upload_bps"`
	RateValid            bool     `json:"rate_valid"`
	Depleted             bool     `json:"depleted"`
}

type ClusterNICSummary struct {
	// History includes pending removals until their underlying logs are
	// deleted. Their modes must survive exclusion from the visible fleet.
	historyModes         map[int64]string
	TotalUsedBytes       int64                      `json:"total_used_bytes"`
	TotalMeridianBytes   int64                      `json:"total_meridian_bytes"`
	TotalOtherBytes      int64                      `json:"total_other_bytes"`
	MeridianSharePercent float64                    `json:"meridian_share_percent"`
	OtherSharePercent    float64                    `json:"other_share_percent"`
	CurrentDownloadBPS   float64                    `json:"current_download_bps"`
	CurrentUploadBPS     float64                    `json:"current_upload_bps"`
	RateAvailable        bool                       `json:"rate_available"`
	Machines             []ClusterNICMachineSummary `json:"machines"`
}

func ensureHostTrafficSchema(ctx context.Context, conn *sql.Conn) error {
	var billingIfacesExists int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('control_nodes') WHERE name='billing_interfaces'").Scan(&billingIfacesExists); err != nil {
		return err
	}
	if billingIfacesExists == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE control_nodes ADD COLUMN billing_interfaces TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if err := upgradeControlNodesBillingModeConstraint(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS host_traffic_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 1,
		billing_interfaces TEXT NOT NULL DEFAULT '',
		billing_mode TEXT NOT NULL DEFAULT 'bidirectional',
		reset_day INTEGER NOT NULL DEFAULT 1,
		traffic_quota BIGINT NOT NULL DEFAULT 0,
		traffic_manual_offset_bytes BIGINT NOT NULL DEFAULT 0,
		cycle_started_at_ms INTEGER NOT NULL DEFAULT 0,
		period_rx_bytes BIGINT NOT NULL DEFAULT 0,
		period_tx_bytes BIGINT NOT NULL DEFAULT 0,
		lifetime_rx_bytes BIGINT NOT NULL DEFAULT 0,
		lifetime_tx_bytes BIGINT NOT NULL DEFAULT 0,
		last_raw_rx_bytes BIGINT NOT NULL DEFAULT 0,
		last_raw_tx_bytes BIGINT NOT NULL DEFAULT 0,
		last_boot_id TEXT NOT NULL DEFAULT '',
		interface_name TEXT NOT NULL DEFAULT '',
		icon_name TEXT NOT NULL DEFAULT '',
		icon_url TEXT NOT NULL DEFAULT '',
		network_scope TEXT NOT NULL DEFAULT 'unknown',
		reported_interfaces TEXT NOT NULL DEFAULT '[]',
		last_seen_at_ms INTEGER NOT NULL DEFAULT 0,
		updated_at_ms INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return err
	}
	// Preserve the original alert identity through timezone-only rebases;
	// reset it only when the counters actually enter a new billing cycle.
	for _, col := range []struct{ table, name, ddl string }{
		{"host_traffic_state", "icon_name", "ALTER TABLE host_traffic_state ADD COLUMN icon_name TEXT NOT NULL DEFAULT ''"},
		{"host_traffic_state", "icon_url", "ALTER TABLE host_traffic_state ADD COLUMN icon_url TEXT NOT NULL DEFAULT ''"},
		{"host_traffic_state", "last_nic_counters", "ALTER TABLE host_traffic_state ADD COLUMN last_nic_counters TEXT NOT NULL DEFAULT ''"},
		{"control_nodes", "last_nic_counters", "ALTER TABLE control_nodes ADD COLUMN last_nic_counters TEXT NOT NULL DEFAULT ''"},
		{"host_traffic_state", "alert_cycle_id", "ALTER TABLE host_traffic_state ADD COLUMN alert_cycle_id INTEGER"},
		{"control_nodes", "alert_cycle_id", "ALTER TABLE control_nodes ADD COLUMN alert_cycle_id INTEGER"},
		{"system_settings", "site_alert_boundary_ms", "ALTER TABLE system_settings ADD COLUMN site_alert_boundary_ms INTEGER"},
		{"system_settings", "site_alert_cycle_id", "ALTER TABLE system_settings ADD COLUMN site_alert_cycle_id INTEGER"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", col.table, col.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	nowMS := time.Now().UnixMilli()
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO host_traffic_state
		(id, enabled, billing_interfaces, billing_mode, reset_day, traffic_quota, traffic_manual_offset_bytes, cycle_started_at_ms, updated_at_ms)
		VALUES(1, 1, '', 'bidirectional', 1, 0, 0, 0, ?)`, nowMS); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS node_nic_traffic_logs (
		node_id INTEGER NOT NULL,
		rx_bytes BIGINT NOT NULL DEFAULT 0,
		tx_bytes BIGINT NOT NULL DEFAULT 0,
		recorded_at_ms INTEGER NOT NULL,
		PRIMARY KEY (node_id, recorded_at_ms)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS idx_node_nic_traffic_logs_time ON node_nic_traffic_logs(recorded_at_ms);
	CREATE TABLE IF NOT EXISTS node_nic_traffic_spans (
		node_id INTEGER NOT NULL,
		start_ms INTEGER NOT NULL,
		end_ms INTEGER NOT NULL CHECK(end_ms>start_ms),
		rx_bytes INTEGER NOT NULL,
		tx_bytes INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_node_nic_spans_end ON node_nic_traffic_spans(end_ms);
	CREATE INDEX IF NOT EXISTS idx_node_nic_spans_node_end ON node_nic_traffic_spans(node_id,end_ms);`); err != nil {
		return err
	}
	return nil
}

func upgradeControlNodesBillingModeConstraint(ctx context.Context, conn *sql.Conn) error {
	var createSQL string
	if err := conn.QueryRowContext(ctx, "SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='control_nodes'").Scan(&createSQL); err != nil {
		return err
	}
	const oldConstraint = "CHECK(billing_mode IN ('outbound','bidirectional'))"
	const newConstraint = "CHECK(billing_mode IN ('outbound','inbound','bidirectional','max'))"
	if !strings.Contains(createSQL, oldConstraint) {
		return nil
	}

	colRows, err := conn.QueryContext(ctx, "PRAGMA table_info('control_nodes')")
	if err != nil {
		return err
	}
	var cols []string
	for colRows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if scanErr := colRows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr != nil {
			colRows.Close()
			return scanErr
		}
		cols = append(cols, `"`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	}
	if err := colRows.Err(); err != nil {
		colRows.Close()
		return err
	}
	colRows.Close()
	if len(cols) == 0 {
		return errors.New("control_nodes has no columns during billing_mode migration")
	}

	idxRows, err := conn.QueryContext(ctx, "SELECT sql FROM sqlite_master WHERE type IN ('index', 'trigger') AND tbl_name='control_nodes' AND sql IS NOT NULL")
	if err != nil {
		return err
	}
	var indexes []string
	for idxRows.Next() {
		var idxSQL string
		if scanErr := idxRows.Scan(&idxSQL); scanErr != nil {
			idxRows.Close()
			return scanErr
		}
		if strings.TrimSpace(idxSQL) != "" {
			indexes = append(indexes, idxSQL)
		}
	}
	if err := idxRows.Err(); err != nil {
		idxRows.Close()
		return err
	}
	idxRows.Close()

	replaced := strings.Replace(createSQL, oldConstraint, newConstraint, 1)
	if strings.Contains(replaced, `CREATE TABLE "control_nodes"`) {
		replaced = strings.Replace(replaced, `CREATE TABLE "control_nodes"`, `CREATE TABLE "control_nodes_billing_v2"`, 1)
	} else {
		replaced = strings.Replace(replaced, "CREATE TABLE control_nodes", "CREATE TABLE control_nodes_billing_v2", 1)
	}
	if !strings.Contains(replaced, "control_nodes_billing_v2") {
		return errors.New("failed to construct control_nodes_billing_v2 DDL")
	}
	colList := strings.Join(cols, ", ")

	var beforeCount int64
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM control_nodes").Scan(&beforeCount); err != nil {
		return fmt.Errorf("count legacy control_nodes: %w", err)
	}
	// Copying only live rows would release the IDs of the most recently
	// deleted nodes, even all previous IDs when the table is empty.
	var lastAssignedID int64
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM sqlite_sequence WHERE name='control_nodes'`).Scan(&lastAssignedID); err != nil {
		return fmt.Errorf("read control node ID sequence: %w", err)
	}
	if _, err := conn.ExecContext(ctx, replaced); err != nil {
		return fmt.Errorf("create control_nodes_billing_v2: %w", err)
	}
	// #nosec G201 -- column names come exclusively from SQLite PRAGMA table_info('control_nodes') and are double-quote escaped.
	copySQL := fmt.Sprintf("INSERT INTO control_nodes_billing_v2 (%s) SELECT %s FROM control_nodes", colList, colList)
	if _, err := conn.ExecContext(ctx, copySQL); err != nil {
		return fmt.Errorf("copy control_nodes rows: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "DROP TABLE control_nodes"); err != nil {
		return fmt.Errorf("drop legacy control_nodes: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE control_nodes_billing_v2 RENAME TO control_nodes"); err != nil {
		return fmt.Errorf("rename control_nodes_billing_v2: %w", err)
	}
	if lastAssignedID > 0 {
		if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_sequence(name,seq)
			SELECT 'control_nodes',? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name='control_nodes')`, lastAssignedID); err != nil {
			return fmt.Errorf("restore empty control node ID sequence: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=MAX(seq,?) WHERE name='control_nodes'`, lastAssignedID); err != nil {
			return fmt.Errorf("restore control node ID sequence: %w", err)
		}
	}
	for _, idxSQL := range indexes {
		if _, err := conn.ExecContext(ctx, idxSQL); err != nil {
			return fmt.Errorf("recreate control_nodes index: %w", err)
		}
	}
	var afterCount int64
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM control_nodes").Scan(&afterCount); err != nil {
		return fmt.Errorf("verify migrated control_nodes count: %w", err)
	}
	if afterCount != beforeCount {
		return fmt.Errorf("control_nodes row count changed during billing_mode migration: before=%d after=%d", beforeCount, afterCount)
	}
	return nil
}

func computeTrafficShares(totalUsed, meridianBytes int64) (clampedMeridian, otherBytes int64, meridianPct, otherPct float64) {
	if totalUsed < 0 {
		totalUsed = 0
	}
	if meridianBytes < 0 {
		meridianBytes = 0
	}
	clampedMeridian = meridianBytes
	if clampedMeridian > totalUsed {
		clampedMeridian = totalUsed
	}
	otherBytes = totalUsed - clampedMeridian
	if totalUsed > 0 {
		meridianPct = float64(clampedMeridian) * 100.0 / float64(totalUsed)
		otherPct = 100.0 - meridianPct
		if otherPct < 0 {
			otherPct = 0
		}
	}
	return clampedMeridian, otherBytes, meridianPct, otherPct
}

const nicMinuteMS int64 = 60_000

// Normal samples touch at most two minutes. An outage or a long restart is a
// single interval on disk, avoiding an unbounded write transaction on recovery.
func recordNICIntervalTx(tx *sql.Tx, nodeID, rx, sent, previousMS, nowMS int64) error {
	if rx <= 0 && sent <= 0 {
		return nil
	}
	if previousMS <= 0 || nowMS <= previousMS {
		return recordNodeNICMinuteDeltaTx(tx, nodeID, rx, sent, nowMS)
	}
	if nowMS-previousMS > nicMinuteMS {
		_, err := tx.Exec(`INSERT INTO node_nic_traffic_spans(node_id,start_ms,end_ms,rx_bytes,tx_bytes) VALUES(?,?,?,?,?)`,
			nodeID, previousMS, nowMS, rx, sent)
		return err
	}
	cut := ((nowMS - 1) / nicMinuteMS) * nicMinuteMS
	if cut <= previousMS {
		return recordNodeNICMinuteDeltaTx(tx, nodeID, rx, sent, previousMS)
	}
	tailRX := prorateCrossCycleBytes(rx, previousMS, cut, nowMS)
	tailTX := prorateCrossCycleBytes(sent, previousMS, cut, nowMS)
	if err := recordNodeNICMinuteDeltaTx(tx, nodeID, rx-tailRX, sent-tailTX, previousMS); err != nil {
		return err
	}
	return recordNodeNICMinuteDeltaTx(tx, nodeID, tailRX, tailTX, cut)
}

func recordNodeNICMinuteDeltaTx(tx *sql.Tx, nodeID, deltaRX, deltaTX, nowMS int64) error {
	if tx == nil || (deltaRX <= 0 && deltaTX <= 0) {
		return nil
	}
	if deltaRX < 0 {
		deltaRX = 0
	}
	if deltaTX < 0 {
		deltaTX = 0
	}
	bucket := (nowMS / nicMinuteMS) * nicMinuteMS
	_, err := tx.Exec(`INSERT INTO node_nic_traffic_logs(node_id, rx_bytes, tx_bytes, recorded_at_ms)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(node_id, recorded_at_ms) DO UPDATE SET
			rx_bytes = CASE WHEN node_nic_traffic_logs.rx_bytes > 9223372036854775807 - excluded.rx_bytes THEN 9223372036854775807 ELSE node_nic_traffic_logs.rx_bytes + excluded.rx_bytes END,
			tx_bytes = CASE WHEN node_nic_traffic_logs.tx_bytes > 9223372036854775807 - excluded.tx_bytes THEN 9223372036854775807 ELSE node_nic_traffic_logs.tx_bytes + excluded.tx_bytes END`,
		nodeID, deltaRX, deltaTX, bucket)
	return err
}

func sanitizeNICRateBPS(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > maxAgentNICRateBPS {
		return maxAgentNICRateBPS
	}
	return v
}

func (d *DB) RecordLiveNICTelemetry(nodeID int64, iface string, rx, tx int64, rxBPS, txBPS float64, valid bool, sampledAtMS int64, now time.Time, epoch ...string) {
	d.RecordLiveNICTelemetryOrdered(nodeID, "", 0, iface, rx, tx, rxBPS, txBPS, valid, sampledAtMS, now, epoch...)
}

func (d *DB) RecordLiveNICTelemetryOrdered(nodeID int64, sessionID string, telemetrySeq int64, iface string, rx, tx int64, rxBPS, txBPS float64, valid bool, sampledAtMS int64, now time.Time, epoch ...string) {
	reading := nicReading{rx: rx, tx: tx}
	if len(epoch) > 0 {
		reading.epoch = epoch[0]
	}
	d.recordLiveNICReading(nodeID, sessionID, telemetrySeq, iface, reading, rxBPS, txBPS, valid, sampledAtMS, now)
}

func (d *DB) recordLiveNICReading(nodeID int64, sessionID string, telemetrySeq int64, iface string, reading nicReading, rxBPS, txBPS float64, valid bool, sampledAtMS int64, now time.Time) {
	if d == nil {
		return
	}
	rxBPS = sanitizeNICRateBPS(rxBPS)
	txBPS = sanitizeNICRateBPS(txBPS)
	if sampledAtMS <= 0 {
		sampledAtMS = now.UnixMilli()
	}
	iface = strings.TrimSpace(iface)
	if len(iface) > 160 {
		iface = iface[:160]
	}
	sessionID = strings.TrimSpace(sessionID)
	d.agentLiveNICMu.Lock()
	defer d.agentLiveNICMu.Unlock()
	if d.agentLiveNIC == nil {
		d.agentLiveNIC = make(map[int64]nodeLiveNICState)
	}
	if prev, ok := d.agentLiveNIC[nodeID]; ok && prev.SessionID == sessionID {
		if telemetrySeq > 0 && prev.TelemetrySequence > 0 && telemetrySeq <= prev.TelemetrySequence {
			return
		}
		if telemetrySeq == 0 && sampledAtMS < prev.SampledAtMS {
			return
		}
	}
	d.agentLiveNIC[nodeID] = nodeLiveNICState{
		CounterEpoch:      reading.epoch,
		Counters:          append([]nicDeviceCounter(nil), reading.devices...),
		NodeID:            nodeID,
		SessionID:         sessionID,
		TelemetrySequence: telemetrySeq,
		InterfaceName:     iface,
		RXBytes:           max(0, reading.rx),
		TXBytes:           max(0, reading.tx),
		DownloadBPS:       rxBPS,
		UploadBPS:         txBPS,
		RateValid:         valid,
		SampledAtMS:       sampledAtMS,
		ReceivedAtMS:      now.UnixMilli(),
	}
}

func (d *DB) ClearLiveNICTelemetry(nodeID int64) {
	if d == nil {
		return
	}
	d.agentLiveNICMu.Lock()
	delete(d.agentLiveNIC, nodeID)
	d.agentLiveNICMu.Unlock()
}

func (d *DB) LiveNICTelemetrySnapshot(now time.Time) map[int64]nodeLiveNICState {
	out := make(map[int64]nodeLiveNICState)
	if d == nil {
		return out
	}
	cutoffMS := now.Add(-hostNICRateStaleWindow).UnixMilli()
	d.agentLiveNICMu.RLock()
	for id, state := range d.agentLiveNIC {
		if state.ReceivedAtMS >= cutoffMS {
			out[id] = state
		}
	}
	d.agentLiveNICMu.RUnlock()
	return out
}

func (d *DB) resetDueHostTrafficCycle(now time.Time) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := resetHostTrafficCycleTx(tx, now, d.currentSystemSettings().ScheduleTimezone); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) collectConfiguredHostNIC() (hostNICSample, error) {
	var csv string
	if err := d.db.QueryRow(`SELECT billing_interfaces FROM host_traffic_state WHERE id=1`).Scan(&csv); err != nil {
		return hostNICSample{}, err
	}
	return collectHostNICSample(parseBillingInterfacesCSV(csv))
}

// Already captured samples supply their original capture instant. Keep the
// monotonic component (rather than the millisecond timestamp stored in SQL)
// so a genuine later counter reset still establishes the new baseline.
func (d *DB) RecordHostNICSample(sample hostNICSample, now time.Time) error {
	if d == nil {
		return nil
	}
	d.hostNICSampler.mu.Lock()
	defer d.hostNICSampler.mu.Unlock()
	if now.Before(d.hostNICSampler.lastCapture) {
		return nil
	}
	return d.recordHostNICSampleLocked(sample, now)
}

func (d *DB) recordHostNICSampleLocked(sample hostNICSample, now time.Time) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := resetHostTrafficCycleTx(tx, now, d.currentSystemSettings().ScheduleTimezone); err != nil {
		return err
	}
	if err := recordHostNICSampleTx(tx, sample, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.hostNICSampler.lastCapture = now
	return nil
}

func recordHostNICSampleTx(tx *sql.Tx, sample hostNICSample, now time.Time) error {
	nowMS := now.UnixMilli()
	var lastRX, lastTX, cycleStartedAtMS, lastSeenAtMS int64
	var lastBootID, selected, lastCounters string
	err := tx.QueryRow(`SELECT last_raw_rx_bytes, last_raw_tx_bytes, last_boot_id, cycle_started_at_ms, last_seen_at_ms, billing_interfaces, last_nic_counters
		FROM host_traffic_state WHERE id=1`).Scan(&lastRX, &lastTX, &lastBootID, &cycleStartedAtMS, &lastSeenAtMS, &selected, &lastCounters)
	if err != nil {
		return err
	}
	reading, label, _ := sample.reading().selected(sample.InterfaceName,parseBillingInterfacesCSV(selected))
	sample.InterfaceName, sample.CounterEpoch, sample.RXBytes, sample.TXBytes, sample.Counters = label, reading.epoch, reading.rx, reading.tx, reading.devices
	deltaRX, deltaTX, _ := reading.delta(storedNICReading(lastBootID, lastRX, lastTX, lastCounters))
	periodDeltaRX, periodDeltaTX := deltaRX, deltaTX
	if cycleStartedAtMS > 0 && lastSeenAtMS > 0 && lastSeenAtMS < cycleStartedAtMS {
		periodDeltaRX = prorateCrossCycleBytes(deltaRX, lastSeenAtMS, cycleStartedAtMS, nowMS)
		periodDeltaTX = prorateCrossCycleBytes(deltaTX, lastSeenAtMS, cycleStartedAtMS, nowMS)
	}

	interfacesJSON, _ := json.Marshal(normalizeReportedNetworkInterfaces(sample.AvailableInterfaces))
	if _, err := tx.Exec(`UPDATE host_traffic_state SET
		period_rx_bytes = CASE WHEN period_rx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE period_rx_bytes + ? END,
		period_tx_bytes = CASE WHEN period_tx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE period_tx_bytes + ? END,
		lifetime_rx_bytes = CASE WHEN lifetime_rx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE lifetime_rx_bytes + ? END,
		lifetime_tx_bytes = CASE WHEN lifetime_tx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE lifetime_tx_bytes + ? END,
		last_raw_rx_bytes = ?, last_raw_tx_bytes = ?, last_boot_id = ?, last_nic_counters = ?,
		interface_name = ?, network_scope = ?, reported_interfaces = ?,
		last_seen_at_ms = ?, updated_at_ms = ?
		WHERE id=1`,
		periodDeltaRX, periodDeltaRX, periodDeltaTX, periodDeltaTX,
		deltaRX, deltaRX, deltaTX, deltaTX,
		sample.RXBytes, sample.TXBytes, sample.CounterEpoch, encodeNICCounters(sample.Counters),
		strings.TrimSpace(sample.InterfaceName), strings.TrimSpace(sample.NetworkScope), string(interfacesJSON),
		nowMS, nowMS); err != nil {
		return err
	}
	return recordNICIntervalTx(tx, 0, deltaRX, deltaTX, lastSeenAtMS, nowMS)
}

func (d *DB) GetHostTrafficState(now time.Time) (HostTrafficState, error) {
	return d.hostTrafficState(now, d.LiveNICTelemetrySnapshot(now))
}

func (d *DB) hostTrafficState(now time.Time, liveMap map[int64]nodeLiveNICState) (HostTrafficState, error) {
	if d == nil {
		return HostTrafficState{}, errors.New("database unavailable")
	}
	if err := d.resetDueHostTrafficCycle(now); err != nil {
		return HostTrafficState{}, err
	}
	var state HostTrafficState
	var enabled int
	var proxyRX, proxyTX int64
	var billingCSV, interfacesJSON string
	err := d.db.QueryRow(`SELECT enabled, billing_interfaces, billing_mode, reset_day, traffic_quota,
		traffic_manual_offset_bytes, cycle_started_at_ms, period_rx_bytes, period_tx_bytes,
		lifetime_rx_bytes, lifetime_tx_bytes, interface_name, icon_name, icon_url, network_scope, reported_interfaces,
		last_seen_at_ms, updated_at_ms, period_proxy_rx, period_proxy_tx, COALESCE(alert_cycle_id,cycle_started_at_ms)
		FROM host_traffic_state WHERE id=1`).Scan(
		&enabled, &billingCSV, &state.BillingMode, &state.ResetDay, &state.TrafficQuota,
		&state.TrafficManualOffsetBytes, &state.CycleStartedAtMS, &state.PeriodRXBytes, &state.PeriodTXBytes,
		&state.LifetimeRXBytes, &state.LifetimeTXBytes, &state.InterfaceName, &state.IconName, &state.IconURL, &state.NetworkScope, &interfacesJSON,
		&state.LastSeenAtMS, &state.UpdatedAtMS, &proxyRX, &proxyTX, &state.alertCycleID)
	if err != nil {
		return HostTrafficState{}, err
	}
	state.Enabled = enabled != 0
	state.BillingInterfaces = parseBillingInterfacesCSV(billingCSV)
	if state.BillingInterfaces == nil {
		state.BillingInterfaces = []string{}
	}
	_ = json.Unmarshal([]byte(interfacesJSON), &state.AvailableInterfaces)
	state.AvailableInterfaces = normalizeReportedNetworkInterfaces(state.AvailableInterfaces)
	if len(state.AvailableInterfaces) == 0 {
		state.AvailableInterfaces = edgeCollectNetworkInterfaces()
	}
	if state.NetworkScope == "" {
		state.NetworkScope = "unknown"
	}

	rawUsed := nicBillableBytes(state.BillingMode, state.PeriodRXBytes, state.PeriodTXBytes)
	state.TrafficUsed = saturatingAddInt64(rawUsed, state.TrafficManualOffsetBytes)
	if state.TrafficUsed < 0 {
		state.TrafficUsed = 0
	}
	if state.TrafficQuota > 0 {
		state.TrafficRemaining = state.TrafficQuota - state.TrafficUsed
		if state.TrafficRemaining < 0 {
			state.TrafficRemaining = 0
		}
		state.Depleted = state.TrafficUsed >= state.TrafficQuota
	}

	state.MeridianTrafficBytes, state.OtherTrafficBytes, state.MeridianSharePercent, state.OtherSharePercent =
		computeTrafficShares(state.TrafficUsed, nicBillableBytes(state.BillingMode, proxyRX, proxyTX))
	if live, ok := hostLiveNIC(state, liveMap); ok && live.RateValid {
		state.CurrentDownloadBPS = live.DownloadBPS
		state.CurrentUploadBPS = live.UploadBPS
		state.RateValid = live.RateValid
		if state.InterfaceName == "" && live.InterfaceName != "" {
			state.InterfaceName = live.InterfaceName
		}
	}
	return state, nil
}

func (d *DB) UpdateHostTrafficSettings(input HostTrafficUpdateInput, now time.Time) (HostTrafficState, error) {
	if d == nil {
		return HostTrafficState{}, errors.New("database unavailable")
	}
	mode, err := normalizeNICBillingMode(input.BillingMode, nicBillingModeBidirectional)
	if err != nil {
		return HostTrafficState{}, hostTrafficValidationError{message: err.Error()}
	}
	if input.ResetDay < 0 || input.ResetDay > 31 {
		return HostTrafficState{}, hostTrafficValidationError{message: "reset_day must be between 0 and 31"}
	}
	if input.TrafficQuota < 0 {
		return HostTrafficState{}, hostTrafficValidationError{message: "traffic_quota cannot be negative"}
	}
	if input.CalibratedUsedBytes != nil && *input.CalibratedUsedBytes < 0 {
		return HostTrafficState{}, hostTrafficValidationError{message: "calibrated_used_bytes cannot be negative"}
	}
	ifaces, err := normalizeBillingInterfacesList(input.BillingInterfaces)
	if err != nil {
		return HostTrafficState{}, hostTrafficValidationError{message: err.Error()}
	}
	ifacesCSV := encodeBillingInterfacesCSV(ifaces)
	d.hostNICSampler.mu.Lock()
	defer d.hostNICSampler.mu.Unlock()
	// The request may have been waiting behind a newer periodic capture.
	// Its reading is collected below, so never move the time watermark back.
	if now.Before(d.hostNICSampler.lastCapture) {
		now = d.hostNICSampler.lastCapture
	}
	// Read before opening the sole SQLite connection. The periodic collector
	// holds the same lock from interface selection through its commit.
	sample, sampleErr := collectHostNICSample(ifaces)
	if sampleErr != nil {
		sample = hostNICSample{InterfaceName: nicUnavailable, NetworkScope: "unknown"}
	}
	scheduleTimezone := d.currentSystemSettings().ScheduleTimezone

	tx, err := d.db.Begin()
	if err != nil {
		return HostTrafficState{}, err
	}
	defer tx.Rollback()
	if err := resetHostTrafficCycleTx(tx, now, scheduleTimezone); err != nil {
		return HostTrafficState{}, err
	}
	if input.ExpectedCycleStartMS != nil {
		var currentCycleMS int64
		if err := tx.QueryRow(`SELECT cycle_started_at_ms FROM host_traffic_state WHERE id=1`).Scan(&currentCycleMS); err != nil {
			return HostTrafficState{}, err
		}
		if *input.ExpectedCycleStartMS != currentCycleMS {
			// Commit only the due rollover; no values from the stale form
			// (in particular the previous offset) have been applied yet.
			if err := tx.Commit(); err != nil {
				return HostTrafficState{}, err
			}
			return HostTrafficState{}, errStaleBillingCycle
		}
	}
	// Capture any outstanding delta before deriving the vendor offset. A
	// different interface epoch starts at zero, preserving prior cycle bytes.
	if _, err := tx.Exec(`UPDATE host_traffic_state SET billing_interfaces=? WHERE id=1`, ifacesCSV); err != nil {
		return HostTrafficState{}, err
	}
	if err := recordHostNICSampleTx(tx, sample, now); err != nil {
		return HostTrafficState{}, err
	}
	var currentResetDay int
	var currentPeriodRX, currentPeriodTX int64
	if err := tx.QueryRow(`SELECT reset_day, period_rx_bytes, period_tx_bytes FROM host_traffic_state WHERE id=1`).Scan(
		&currentResetDay, &currentPeriodRX, &currentPeriodTX); err != nil {
		return HostTrafficState{}, err
	}

	resetChanged := currentResetDay != input.ResetDay
	if resetChanged {
		currentPeriodRX, currentPeriodTX = 0, 0
	}
	manualOffset := input.TrafficManualOffsetBytes
	if input.CalibratedUsedBytes != nil {
		rawUsed := nicBillableBytes(mode, currentPeriodRX, currentPeriodTX)
		manualOffset = *input.CalibratedUsedBytes - rawUsed
	}

	nowMS := now.UnixMilli()
	if resetChanged {
		cycleStart := nodeCycleStart(now, input.ResetDay, scheduleTimezone)
		_, err = tx.Exec(`UPDATE host_traffic_state SET
			billing_mode=?, reset_day=?, traffic_quota=?, traffic_manual_offset_bytes=?,
			cycle_started_at_ms=?, alert_cycle_id=NULL, period_rx_bytes=0, period_tx_bytes=0, period_proxy_rx=0, period_proxy_tx=0, updated_at_ms=? WHERE id=1`,
			mode, input.ResetDay, input.TrafficQuota, manualOffset, cycleStart, nowMS)
	} else {
		_, err = tx.Exec(`UPDATE host_traffic_state SET
			billing_mode=?, traffic_quota=?, traffic_manual_offset_bytes=?, updated_at_ms=? WHERE id=1`,
			mode, input.TrafficQuota, manualOffset, nowMS)
	}
	if err != nil {
		return HostTrafficState{}, err
	}
	if err := tx.Commit(); err != nil {
		return HostTrafficState{}, err
	}
	d.hostNICSampler.lastCapture = now
	return d.GetHostTrafficState(now)
}

// A first valid counter sample establishes a baseline even though it cannot
// yet supply a rate. Keep availability of the rate independent of the sample.
func hostLiveNIC(state HostTrafficState, live map[int64]nodeLiveNICState) (nodeLiveNICState, bool) {
	sample, ok := live[0]
	if !ok {
		return nodeLiveNICState{}, false
	}
	return sample.selected(state.BillingInterfaces)
}

func nodeLiveNIC(node ControlNode, live map[int64]nodeLiveNICState) (nodeLiveNICState, bool) {
	sample, ok := live[node.ID]
	if !ok || node.Status != "online" ||
		(sample.SessionID != "" && node.activeAgentSessionID != "" && sample.SessionID != node.activeAgentSessionID) {
		return nodeLiveNICState{}, false
	}
	return sample.selected(node.BillingInterfaces)
}

func (d *DB) ClusterNICSummary(now time.Time) (ClusterNICSummary, error) {
	summary := ClusterNICSummary{Machines: make([]ClusterNICMachineSummary, 0), historyModes: make(map[int64]string)}
	if d == nil {
		return summary, nil
	}
	live := d.LiveNICTelemetrySnapshot(now)
	hostState, err := d.hostTrafficState(now, live)
	if err == nil {
		summary.historyModes[0] = hostState.BillingMode
		sample, _ := hostLiveNIC(hostState, live)
		summary.Machines = append(summary.Machines, ClusterNICMachineSummary{
			nicSample:            sample,
			Target:               "host",
			NodeID:               0,
			Name:                 "主控本机",
			IconName:             hostState.IconName,
			IconURL:              hostState.IconURL,
			Kind:                 "host",
			Online:               true,
			InterfaceName:        hostState.InterfaceName,
			BillingInterfaces:    hostState.BillingInterfaces,
			BillingMode:          hostState.BillingMode,
			NetworkScope:         hostState.NetworkScope,
			ResetDay:             hostState.ResetDay,
			TrafficQuota:         hostState.TrafficQuota,
			TrafficUsed:          hostState.TrafficUsed,
			PeriodRXBytes:        hostState.PeriodRXBytes,
			PeriodTXBytes:        hostState.PeriodTXBytes,
			MeridianTrafficBytes: hostState.MeridianTrafficBytes,
			OtherTrafficBytes:    hostState.OtherTrafficBytes,
			MeridianSharePercent: hostState.MeridianSharePercent,
			OtherSharePercent:    hostState.OtherSharePercent,
			CurrentDownloadBPS:   hostState.CurrentDownloadBPS,
			CurrentUploadBPS:     hostState.CurrentUploadBPS,
			RateValid:            hostState.RateValid,
			Depleted:             hostState.Depleted,
		})
		summary.TotalUsedBytes = saturatingAddInt64(summary.TotalUsedBytes, hostState.TrafficUsed)
		summary.TotalMeridianBytes = saturatingAddInt64(summary.TotalMeridianBytes, hostState.MeridianTrafficBytes)
		if hostState.RateValid {
			summary.CurrentDownloadBPS += hostState.CurrentDownloadBPS
			summary.CurrentUploadBPS += hostState.CurrentUploadBPS
			summary.RateAvailable = true
		}
	}

	nodes, nodeErr := d.listControlNodes(now)
	if nodeErr == nil {
		for _, node := range nodes {
			summary.historyModes[node.ID] = node.BillingMode
			if node.DeletionPending || node.UninstallPending {
				continue
			}
			online := node.Status == "online"
			sample, _ := nodeLiveNIC(node, live)
			summary.Machines = append(summary.Machines, ClusterNICMachineSummary{
				nicSample:            sample,
				Target:               fmt.Sprintf("node:%d", node.ID),
				NodeID:               node.ID,
				Name:                 node.Name,
				IconName:             node.IconName,
				IconURL:              node.IconURL,
				Kind:                 "node",
				Online:               online,
				InterfaceName:        node.InterfaceName,
				BillingInterfaces:    node.BillingInterfaces,
				BillingMode:          node.BillingMode,
				ResetDay:             node.ResetDay,
				TrafficQuota:         node.TrafficQuota,
				TrafficUsed:          node.TrafficUsed,
				PeriodRXBytes:        node.PeriodRXBytes,
				PeriodTXBytes:        node.PeriodTXBytes,
				MeridianTrafficBytes: node.MeridianTrafficBytes,
				OtherTrafficBytes:    node.OtherTrafficBytes,
				MeridianSharePercent: node.MeridianSharePercent,
				OtherSharePercent:    node.OtherSharePercent,
				CurrentDownloadBPS:   sample.DownloadBPS,
				CurrentUploadBPS:     sample.UploadBPS,
				RateValid:            sample.RateValid,
				Depleted:             node.Depleted,
			})
			summary.TotalUsedBytes = saturatingAddInt64(summary.TotalUsedBytes, node.TrafficUsed)
			summary.TotalMeridianBytes = saturatingAddInt64(summary.TotalMeridianBytes, node.MeridianTrafficBytes)
			if sample.RateValid {
				summary.CurrentDownloadBPS += sample.DownloadBPS
				summary.CurrentUploadBPS += sample.UploadBPS
				summary.RateAvailable = true
			}
		}
	}
	summary.TotalMeridianBytes, summary.TotalOtherBytes, summary.MeridianSharePercent, summary.OtherSharePercent = computeTrafficShares(summary.TotalUsedBytes, summary.TotalMeridianBytes)
	return summary, nil
}

// QueryNICTrafficBuckets aggregates minute-level NIC RX/TX deltas from
// node_nic_traffic_logs into the caller's trend bucket grid.
// target accepts: "" / "all", "host", or "node:<id>".
func (d *DB) QueryNICTrafficBuckets(target string, startMS, endMS, bucketSeconds int64) (map[int64]nicTrafficBucket, error) {
	buckets, _, err := d.QueryNICTrafficBucketsByMode(target, startMS, endMS, bucketSeconds, nil)
	return buckets, err
}

// QueryNICTrafficBucketsByMode aggregates minute-level NIC RX/TX deltas into
// the trend bucket grid while computing each machine's billable bytes using
// that machine's own configured billing mode (outbound/inbound/bidirectional/max).
// It also returns per-machine cumulative RX/TX across the full query window so
// max(RX, TX) summaries can evaluate max(sum(RX), sum(TX)) accurately.
func (d *DB) QueryNICTrafficBucketsByMode(target string, startMS, endMS, bucketSeconds int64, machineModes map[int64]string) (map[int64]nicTrafficBucket, map[int64]nicTrafficBucket, error) {
	buckets := make(map[int64]nicTrafficBucket)
	machineTotals := make(map[int64]nicTrafficBucket)
	if d == nil || bucketSeconds <= 0 || endMS <= startMS {
		return buckets, machineTotals, nil
	}
	bucketMS := bucketSeconds * 1000
	target = strings.TrimSpace(strings.ToLower(target))

	const allMachines = `SELECT node_id,recorded_at_ms,0,rx_bytes,tx_bytes FROM node_nic_traffic_logs WHERE recorded_at_ms>=? AND recorded_at_ms<?
		UNION ALL SELECT node_id,start_ms,end_ms,rx_bytes,tx_bytes FROM node_nic_traffic_spans WHERE end_ms>? AND start_ms<?`
	const oneMachine = `SELECT node_id,recorded_at_ms,0,rx_bytes,tx_bytes FROM node_nic_traffic_logs WHERE node_id=? AND recorded_at_ms>=? AND recorded_at_ms<?
		UNION ALL SELECT node_id,start_ms,end_ms,rx_bytes,tx_bytes FROM node_nic_traffic_spans WHERE node_id=? AND end_ms>? AND start_ms<?`
	var rows *sql.Rows
	var err error
	switch {
	case target == "" || target == "all":
		rows, err = d.db.Query(allMachines, startMS, endMS, startMS, endMS)
	case target == "host":
		rows, err = d.db.Query(oneMachine, 0, startMS, endMS, 0, startMS, endMS)
	case strings.HasPrefix(target, "node:"):
		nodeID, parseErr := strconv.ParseInt(strings.TrimPrefix(target, "node:"), 10, 64)
		if parseErr != nil || nodeID <= 0 {
			return nil, nil, errors.New("invalid nic target")
		}
		rows, err = d.db.Query(oneMachine, nodeID, startMS, endMS, nodeID, startMS, endMS)
	default:
		return nil, nil, errors.New("invalid nic target")
	}
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	type bucketNodeKey struct {
		bucket int64
		nodeID int64
	}
	perNodeBucket := make(map[bucketNodeKey]nicTrafficBucket)
	perMinuteTotals := make(map[int64][2]int64) // minuteTS -> [rx, tx] across selected machines
	bucketMinTS := make(map[int64]int64)
	bucketMaxTS := make(map[int64]int64)
	bucketMinuteCount := make(map[int64]map[int64]struct{})
	addMinute := func(nodeID, ts, rx, tx int64) {
		if ts < startMS || ts >= endMS {
			return
		}
		offset := ((ts - startMS) / bucketMS) * bucketMS
		key := startMS + offset
		bk := bucketNodeKey{bucket: key, nodeID: nodeID}
		cur := perNodeBucket[bk]
		cur.RXBytes = saturatingAddInt64(cur.RXBytes, rx)
		cur.TXBytes = saturatingAddInt64(cur.TXBytes, tx)
		perNodeBucket[bk] = cur

		tot := machineTotals[nodeID]
		tot.RXBytes = saturatingAddInt64(tot.RXBytes, rx)
		tot.TXBytes = saturatingAddInt64(tot.TXBytes, tx)
		machineTotals[nodeID] = tot

		mt := perMinuteTotals[ts]
		mt[0] = saturatingAddInt64(mt[0], rx)
		mt[1] = saturatingAddInt64(mt[1], tx)
		perMinuteTotals[ts] = mt

		if prev, ok := bucketMinTS[key]; !ok || ts < prev {
			bucketMinTS[key] = ts
		}
		if prev, ok := bucketMaxTS[key]; !ok || ts > prev {
			bucketMaxTS[key] = ts
		}
		if bucketMinuteCount[key] == nil {
			bucketMinuteCount[key] = make(map[int64]struct{})
		}
		bucketMinuteCount[key][ts] = struct{}{}
	}
	for rows.Next() {
		var nodeID, ts, until, rx, tx int64
		if scanErr := rows.Scan(&nodeID, &ts, &until, &rx, &tx); scanErr != nil {
			return nil, nil, scanErr
		}
		if until == 0 {
			addMinute(nodeID, ts, rx, tx)
			continue
		}
		// Subtract consecutive remaining amounts, rounded at the absolute
		// time boundary. Adjacent queries thus conserve every byte, including
		// integer remainders and the reset-day cut made by the billing ledger.
		first := max(ts, startMS)
		last := min(until, endMS)
		tailRX := prorateCrossCycleBytes(rx, ts, first, until)
		tailTX := prorateCrossCycleBytes(tx, ts, first, until)
		for minute := first / nicMinuteMS * nicMinuteMS; minute < last; minute += nicMinuteMS {
			cut := min(minute+nicMinuteMS, last)
			nextRX := prorateCrossCycleBytes(rx, ts, cut, until)
			nextTX := prorateCrossCycleBytes(tx, ts, cut, until)
			addMinute(nodeID, max(startMS, minute), tailRX-nextRX, tailTX-nextTX)
			tailRX, tailTX = nextRX, nextTX
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	modeFor := func(nodeID int64) string {
		if m, ok := machineModes[nodeID]; ok && strings.TrimSpace(m) != "" {
			return m
		}
		return nicBillingModeBidirectional
	}
	for bk, val := range perNodeBucket {
		cur := buckets[bk.bucket]
		cur.RXBytes = saturatingAddInt64(cur.RXBytes, val.RXBytes)
		cur.TXBytes = saturatingAddInt64(cur.TXBytes, val.TXBytes)
		cur.BillableBytes = saturatingAddInt64(cur.BillableBytes, nicBillableBytes(modeFor(bk.nodeID), val.RXBytes, val.TXBytes))
		buckets[bk.bucket] = cur
	}
	// Populate true 1-minute peak speeds per bucket and actual covered seconds
	// so partial buckets (e.g. first hour of recording or truncated end bucket)
	// are not smeared across an empty full hour/day denominator.
	for ts, pair := range perMinuteTotals {
		offset := ((ts - startMS) / bucketMS) * bucketMS
		key := startMS + offset
		cur := buckets[key]
		rxBPS := float64(pair[0]) / 60.0
		txBPS := float64(pair[1]) / 60.0
		if rxBPS > cur.PeakRXBPS {
			cur.PeakRXBPS = rxBPS
		}
		if txBPS > cur.PeakTXBPS {
			cur.PeakTXBPS = txBPS
		}
		buckets[key] = cur
	}
	for key, cur := range buckets {
		covered := float64(len(bucketMinuteCount[key])) * 60.0
		if minT, ok := bucketMinTS[key]; ok {
			if span := float64(bucketMaxTS[key]-minT)/1000.0 + 60.0; span > covered {
				covered = span
			}
		}
		if covered < 60.0 {
			covered = 60.0
		}
		if covered > float64(bucketSeconds) {
			covered = float64(bucketSeconds)
		}
		cur.CoveredSeconds = covered
		buckets[key] = cur
	}
	for nodeID, tot := range machineTotals {
		tot.BillableBytes = nicBillableBytes(modeFor(nodeID), tot.RXBytes, tot.TXBytes)
		machineTotals[nodeID] = tot
	}
	return buckets, machineTotals, nil
}

// QueryNICMeridianProxyBuckets aggregates Meridian proxy traffic scoped to the
// exact selected machine ("all", "host", or "node:<id>") into the same bucket
// grid so the dashed Meridian comparison line matches the selected host/node.
func (d *DB) QueryNICMeridianProxyBuckets(target string, startMS, endMS, bucketSeconds int64, machineModes map[int64]string) (map[int64]nicMeridianBucket, error) {
	buckets := make(map[int64]nicMeridianBucket)
	if d == nil || bucketSeconds <= 0 || endMS <= startMS {
		return buckets, nil
	}
	bucketMS := bucketSeconds * 1000
	target = strings.TrimSpace(strings.ToLower(target))

	type proxyAccum struct {
		bytesIn  int64
		bytesOut int64
		cacheOut int64
	}
	type bucketNodeKey struct {
		bucket int64
		nodeID int64
	}
	perNodeBucket := make(map[bucketNodeKey]proxyAccum)
	addSample := func(nodeID, ts, bIn, bOut, cOut int64) {
		if ts < startMS || ts >= endMS {
			return
		}
		offset := ((ts - startMS) / bucketMS) * bucketMS
		bk := bucketNodeKey{bucket: startMS + offset, nodeID: nodeID}
		cur := perNodeBucket[bk]
		cur.bytesIn = saturatingAddInt64(cur.bytesIn, bIn)
		cur.bytesOut = saturatingAddInt64(cur.bytesOut, bOut)
		cur.cacheOut = saturatingAddInt64(cur.cacheOut, cOut)
		perNodeBucket[bk] = cur
	}

	includeHost := target == "" || target == "all" || target == "host"
	var filterNodeID int64
	includeNodes := target == "" || target == "all"
	if strings.HasPrefix(target, "node:") {
		nodeID, parseErr := strconv.ParseInt(strings.TrimPrefix(target, "node:"), 10, 64)
		if parseErr != nil || nodeID <= 0 {
			return nil, errors.New("invalid nic target")
		}
		filterNodeID = nodeID
		includeNodes = true
	} else if !includeHost {
		return nil, errors.New("invalid nic target")
	}

	if includeHost {
		startLocalText := time.UnixMilli(startMS).In(time.Local).Format("2006-01-02 15:04:05")
		endLocalText := time.UnixMilli(endMS).In(time.Local).Format("2006-01-02 15:04:05")
		rows, err := d.db.Query(`SELECT CAST(recorded_at AS TEXT), recorded_at_ms, COALESCE(local_bytes_in,bytes_in),
			COALESCE(local_bytes_out,bytes_out), COALESCE(local_cache_out,cache_bytes_out)
			FROM traffic_logs
			WHERE (recorded_at_ms > 0 AND recorded_at_ms >= ? AND recorded_at_ms < ?)
			   OR (recorded_at_ms = 0 AND recorded_at >= ? AND recorded_at < ?)`,
			startMS, endMS, startLocalText, endLocalText)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var recAt string
			var ts, bIn, bOut, cOut int64
			if scanErr := rows.Scan(&recAt, &ts, &bIn, &bOut, &cOut); scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			if ts <= 0 && recAt != "" {
				if parsedMS := trafficWallClockMillis(recAt); parsedMS > 0 {
					ts = parsedMS
				}
			}
			addSample(0, ts, bIn, bOut, cOut)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	if includeNodes {
		var rows *sql.Rows
		var err error
		if filterNodeID > 0 {
			rows, err = d.db.Query(`SELECT node_id, recorded_at_ms, bytes_in, bytes_out, cache_bytes_out
				FROM node_site_traffic_logs WHERE node_id = ? AND recorded_at_ms >= ? AND recorded_at_ms < ?`,
				filterNodeID, startMS, endMS)
		} else {
			rows, err = d.db.Query(`SELECT node_id, recorded_at_ms, bytes_in, bytes_out, cache_bytes_out
				FROM node_site_traffic_logs WHERE recorded_at_ms >= ? AND recorded_at_ms < ?`,
				startMS, endMS)
		}
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var nodeID, ts, bIn, bOut, cOut int64
			if scanErr := rows.Scan(&nodeID, &ts, &bIn, &bOut, &cOut); scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			addSample(nodeID, ts, bIn, bOut, cOut)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	modeFor := func(nodeID int64) string {
		if m, ok := machineModes[nodeID]; ok && strings.TrimSpace(m) != "" {
			return m
		}
		return nicBillingModeBidirectional
	}
	for bk, acc := range perNodeBucket {
		cur := buckets[bk.bucket]
		cur.PayloadBytes = saturatingAddInt64(cur.PayloadBytes, saturatingAddInt64(acc.bytesIn, acc.bytesOut))
		cur.BillableBytes = saturatingAddInt64(cur.BillableBytes, proxyToNICBillingEquivalent(modeFor(bk.nodeID), acc.bytesIn, acc.bytesOut, acc.cacheOut))
		buckets[bk.bucket] = cur
	}
	return buckets, nil
}

func (d *DB) startHostNICCollector(ctx context.Context) {
	if d == nil || ctx == nil {
		return
	}
	go func() {
		var rates nicRateSampler
		var lastPersist time.Time
		var lastPrune time.Time

		sampleOnce := func(forcePersist bool) {
			d.hostNICSampler.mu.Lock()
			defer d.hostNICSampler.mu.Unlock()
			now := time.Now()
			nowMS := now.UnixMilli()
			sample, err := d.collectConfiguredHostNIC()
			if err != nil {
				return
			}
			rxBPS, txBPS, rateValid := rates.observe(sample, nowMS)
			d.recordLiveNICReading(0, "", 0, sample.InterfaceName, sample.reading(), rxBPS, txBPS, rateValid, nowMS, now)

			if forcePersist || lastPersist.IsZero() || now.Sub(lastPersist) >= hostNICPersistInterval {
				if err := d.recordHostNICSampleLocked(sample, now); err != nil {
					log.Printf("[host-nic] record sample failed: %v", err)
				} else {
					lastPersist = now
				}
			}
			if lastPrune.IsZero() || now.Sub(lastPrune) >= 6*time.Hour {
				cutoffMS := now.AddDate(0, 0, -nodeNICLogRetentionDays).UnixMilli()
				_, _ = d.db.Exec(`DELETE FROM node_nic_traffic_logs WHERE recorded_at_ms < ?`, cutoffMS)
				_, _ = d.db.Exec(`DELETE FROM node_nic_traffic_spans WHERE end_ms <= ?`, cutoffMS)
				lastPrune = now
			}
		}

		sampleOnce(true)
		ticker := time.NewTicker(hostNICLiveSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sampleOnce(false)
			case <-ctx.Done():
				sampleOnce(true)
				return
			}
		}
	}()
}

func (a *App) handleHostTraffic(w http.ResponseWriter, r *http.Request) {
	a.handleHostTrafficAt(w, r, time.Now())
}

func (a *App) handleHostTrafficAt(w http.ResponseWriter, r *http.Request, now time.Time) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Cache-Control", "no-store")
		state, err := a.db.GetHostTrafficState(now)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "host traffic unavailable")
			return
		}
		a.jsonOK(w, state)
	case http.MethodPut:
		var input HostTrafficUpdateInput
		if err := decodeJSONBody(w, r, &input); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "invalid request")
			return
		}
		state, err := a.db.UpdateHostTrafficSettings(input, now)
		if err != nil {
			var validationErr hostTrafficValidationError
			if errors.As(err, &validationErr) {
				a.jsonErr(w, http.StatusBadRequest, validationErr.Error())
				return
			}
			a.jsonErr(w, http.StatusInternalServerError, "failed to update host traffic settings")
			return
		}
		a.jsonOK(w, state)
	default:
		w.Header().Set("Allow", "GET, PUT")
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (d *DB) UpdateHostTrafficIcon(iconName, iconURL string, now time.Time) (HostTrafficState, error) {
	if d == nil {
		return HostTrafficState{}, errors.New("database unavailable")
	}
	name, normalizedURL, err := normalizeNodeIconSelection(iconName, iconURL)
	if err != nil {
		return HostTrafficState{}, hostTrafficValidationError{message: err.Error()}
	}
	release, err := d.lockNodeIconReference(normalizedURL)
	if err != nil {
		return HostTrafficState{}, hostTrafficValidationError{message: err.Error()}
	}
	defer release()
	if _, err := d.db.Exec(`UPDATE host_traffic_state SET icon_name=?, icon_url=?, updated_at_ms=? WHERE id=1`, name, normalizedURL, now.UnixMilli()); err != nil {
		return HostTrafficState{}, err
	}
	return d.GetHostTrafficState(now)
}

func (a *App) handleHostTrafficIcon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var input struct {
		IconName string `json:"icon_name"`
		IconURL  string `json:"icon_url"`
	}
	if err := decodeJSONBody(w, r, &input); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	state, err := a.db.UpdateHostTrafficIcon(input.IconName, input.IconURL, time.Now())
	if err != nil {
		var validationErr hostTrafficValidationError
		if errors.As(err, &validationErr) {
			a.jsonErr(w, http.StatusBadRequest, validationErr.Error())
			return
		}
		a.jsonErr(w, http.StatusInternalServerError, "failed to update host icon")
		return
	}
	a.db.pruneUnusedNodeIcons()
	a.jsonOK(w, state)
}
