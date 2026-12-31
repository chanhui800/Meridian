package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	agentConfigSchemaVersion      = 1
	agentListenerFamilyMinVersion = "v1.11.12"
	// siteNodeDrainWindow is an emergency upper bound only. Normal drains are
	// retired by a final SiteStats snapshot (NodeSiteStat.Final) and its ACK;
	// the long TTL prevents a long-lived playback from losing billable traffic
	// while still bounding stale authorization after an Agent disappears.
	siteNodeDrainWindow = 24 * time.Hour
	// Legacy Agents do not understand ForceStopSiteIDs. Give an updated Agent
	// a bounded opportunity to self-upgrade; if it keeps reporting an old (or
	// unknown) version while a revocation is pending, the whole Agent
	// credential is revoked so the old data-plane listener cannot drain forever.
	legacyForceStopGrace          = 10 * time.Minute
	nodeSchedulerWorkers          = 4
	pathTargetAgentMinimumVersion = "v1.11.10"
)

// Health checks retain the scheduler's short cadence. Only successful DNS
// maintenance may be reused while its complete assignment generation matches.
const siteNodeDNSMaintenanceInterval = 5 * time.Minute

type nodeSchedulerMaintenanceState struct {
	fingerprint string
	checkedAt   time.Time
}

func (a *App) forgetSiteDNSMaintenance(siteID int64) {
	a.nodeSchedulerMaintenanceMu.Lock()
	delete(a.nodeSchedulerMaintenance, siteID)
	a.nodeSchedulerMaintenanceMu.Unlock()
}

func (a *App) siteDNSMaintenanceFingerprint(schedule SiteNodeSchedule, site Site, node ControlNode, addresses []nodeDNSAddress) (string, error) {
	settings, err := a.db.PanelSettings()
	if err != nil {
		return "", err
	}
	// Include local tracking and credentials, not just the destination IP. A
	// config/host/target/credential change must never reuse an older generation.
	rows, err := a.db.db.Query(`SELECT family,zone_id,record_id,record_type,address FROM site_node_dns_records WHERE site_id=? ORDER BY family`, schedule.SiteID)
	if err != nil {
		return "", err
	}
	var additional [][5]string
	for rows.Next() {
		var record [5]string
		if err := rows.Scan(&record[0], &record[1], &record[2], &record[3], &record[4]); err != nil {
			rows.Close()
			return "", err
		}
		additional = append(additional, record)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	addressValues := make([][3]string, 0, len(addresses))
	for _, address := range addresses {
		addressValues = append(addressValues, [3]string{address.family, address.recordType, address.address})
	}
	payload, err := json.Marshal([]any{
		schedule.SiteID, schedule.ScheduleRevision, schedule.PublicHost, schedule.DesiredNodeID, schedule.AppliedNodeID,
		schedule.ConfigHash, schedule.cfZoneID, schedule.cfRecordID, schedule.cfRecordType, schedule.AppliedAddress, schedule.DNSStatus,
		node.GUID, node.Port, node.Address, node.AddressV4, node.AddressV6, node.DNSPublish, node.ConfigRevision, node.DesiredConfigRevision, node.AppliedConfigRevision, node.DesiredConfigHash, node.AppliedConfigHash,
		site.UpstreamMode, site.TargetURL, site.PlaybackTargetURL, site.FailoverTargets, site.StoredFailoverLines, site.StoredUpstreamHeaders,
		settings.ACMEDNSProvider, settings.ACMETokenCiphertext, settings.RouteDomain, a.db.installUUID, addressValues, additional,
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

func (a *App) siteDNSMaintenanceCurrent(siteID int64, fingerprint string, now time.Time) bool {
	a.nodeSchedulerMaintenanceMu.Lock()
	defer a.nodeSchedulerMaintenanceMu.Unlock()
	state, ok := a.nodeSchedulerMaintenance[siteID]
	return ok && state.fingerprint == fingerprint && !now.Before(state.checkedAt) && now.Sub(state.checkedAt) < siteNodeDNSMaintenanceInterval
}

func (a *App) rememberSiteDNSMaintenance(siteID int64, fingerprint string, now time.Time) {
	a.nodeSchedulerMaintenanceMu.Lock()
	defer a.nodeSchedulerMaintenanceMu.Unlock()
	if a.nodeSchedulerMaintenance == nil {
		a.nodeSchedulerMaintenance = make(map[int64]nodeSchedulerMaintenanceState)
	}
	a.nodeSchedulerMaintenance[siteID] = nodeSchedulerMaintenanceState{fingerprint: fingerprint, checkedAt: now}
}

type nodeSchedulerJob struct {
	value   SiteNodeSchedule
	cleanup bool
	now     time.Time
}

// nodeSchedulerQueue keeps remote probes/DNS operations out of the 15-second
// scheduler tick. Each site has at most one in-flight job; a slow site cannot
// hold up discovery and enqueueing for every other site.
type nodeSchedulerQueue struct {
	jobs     chan nodeSchedulerJob
	mu       sync.Mutex
	inFlight map[int64]struct{}
}

func (a *App) ensureNodeSchedulerQueue(ctx context.Context) *nodeSchedulerQueue {
	if a == nil {
		return nil
	}
	a.nodeSchedulerQueueMu.Lock()
	defer a.nodeSchedulerQueueMu.Unlock()
	if a.nodeSchedulerQueue != nil {
		return a.nodeSchedulerQueue
	}
	queue := &nodeSchedulerQueue{
		jobs:     make(chan nodeSchedulerJob, 256),
		inFlight: make(map[int64]struct{}),
	}
	a.nodeSchedulerQueue = queue
	for i := 0; i < nodeSchedulerWorkers; i++ {
		go a.runNodeSchedulerWorker(ctx, queue)
	}
	return queue
}

func (a *App) runNodeSchedulerWorker(ctx context.Context, queue *nodeSchedulerQueue) {
	if a == nil || queue == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-queue.jobs:
			a.runNodeSchedulerJob(ctx, queue, job)
		}
	}
}

// runNodeSchedulerJob executes one dequeued job. The schedule is re-read under
// the site lock so a queued job can never act on a superseded generation: any
// Cloudflare side effect must be validated against the current revision before
// it happens. A panic in one job is contained to that job and reported as a
// failure outcome instead of taking down the whole controller.
func (a *App) runNodeSchedulerJob(ctx context.Context, queue *nodeSchedulerQueue, job nodeSchedulerJob) {
	workCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	err := func() (jobErr error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				jobErr = fmt.Errorf("scheduler job panicked: %v", recovered)
			}
		}()
		unlockSite := a.lockSiteSchedule(job.value.SiteID)
		defer unlockSite()
		current, loadErr := a.db.siteNodeSchedule(job.value.SiteID)
		if errors.Is(loadErr, errNodeNotFound) {
			// The site is gone; there is nothing left to reconcile or clean up.
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if current.ScheduleRevision != job.value.ScheduleRevision {
			// A newer generation replaced this queued job; the next tick
			// schedules work for the current revision.
			return nil
		}
		if job.cleanup {
			if current.Enabled || !siteNodeScheduleNeedsCleanup(current) {
				return nil
			}
			return a.deleteTrackedSiteDNSLocked(workCtx, current)
		}
		if !current.Enabled {
			return nil
		}
		return a.reconcileOneSiteScheduleLocked(workCtx, current, time.Now())
	}()
	cancel()
	a.processNodeSchedulerOutcome(job, err)
	queue.mu.Lock()
	delete(queue.inFlight, job.value.SiteID)
	queue.mu.Unlock()
}

func (a *App) enqueueNodeSchedulerJob(queue *nodeSchedulerQueue, job nodeSchedulerJob) bool {
	if queue == nil || job.value.SiteID <= 0 {
		return false
	}
	queue.mu.Lock()
	if _, exists := queue.inFlight[job.value.SiteID]; exists {
		queue.mu.Unlock()
		return false
	}
	queue.inFlight[job.value.SiteID] = struct{}{}
	queue.mu.Unlock()
	select {
	case queue.jobs <- job:
		return true
	default:
		queue.mu.Lock()
		delete(queue.inFlight, job.value.SiteID)
		queue.mu.Unlock()
		return false
	}
}

type SiteNodeSchedule struct {
	SiteID               int64  `json:"site_id"`
	SiteName             string `json:"site_name"`
	SiteIconName         string `json:"site_icon_name,omitempty"`
	SiteIconURL          string `json:"site_icon_url,omitempty"`
	PublicHost           string `json:"public_host"`
	UpstreamMode         string `json:"upstream_mode,omitempty"`
	Enabled              bool   `json:"enabled"`
	Mode                 string `json:"mode"`
	FixedNodeID          int64  `json:"fixed_node_id"`
	DesiredNodeID        int64  `json:"desired_node_id"`
	AppliedNodeID        int64  `json:"applied_node_id"`
	AppliedAddress       string `json:"applied_address"`
	AppliedNodePort      int    `json:"applied_node_port"`
	DNSStatus            string `json:"dns_status"`
	ConfigHash           string `json:"config_hash"`
	LastError            string `json:"last_error"`
	DesiredNodeName      string `json:"desired_node_name"`
	AppliedNodeName      string `json:"applied_node_name"`
	AgentBootID          string `json:"agent_boot_id,omitempty"`
	AgentRequestCount    int64  `json:"agent_request_count"`
	AgentLastRequestAtMS int64  `json:"agent_last_request_at_ms"`
	AgentLastStatus      int    `json:"agent_last_status"`
	ConfigPendingSinceMS int64  `json:"config_pending_since_ms"`
	ScheduleRevision     int64  `json:"schedule_revision"`
	SiteEnabled          bool   `json:"site_enabled"`
	UpdatedAtMS          int64  `json:"updated_at_ms"`
	cfZoneID             string
	cfRecordID           string
	cfRecordType         string
}

type AgentSiteRoute struct {
	SiteID            int64               `json:"site_id"`
	Host              string              `json:"host"`
	TargetURL         string              `json:"target_url"`
	PlaybackTargetURL string              `json:"playback_target_url,omitempty"`
	StreamHosts       []string            `json:"stream_hosts,omitempty"`
	PlaybackMode      string              `json:"playback_mode,omitempty"`
	Headers           map[string][]string `json:"headers,omitempty"`
	Site              Site                `json:"site"`
	FailoverTargets   string              `json:"failover_targets_raw,omitempty"`
	FailoverLines     string              `json:"failover_lines_raw,omitempty"`
	StreamHostsRaw    string              `json:"stream_hosts_raw,omitempty"`
	UpstreamHeaders   string              `json:"upstream_headers_raw,omitempty"`
	// TrafficCycleUsage is the Controller's authoritative usage for the
	// currently active billing cycle. It is intentionally excluded from the
	// runtime config hash because it changes with telemetry, while the quota
	// itself remains part of the route identity.
	TrafficCycleUsage        int64  `json:"traffic_cycle_usage,omitempty"`
	TrafficCycleStartMS      int64  `json:"traffic_cycle_start_ms,omitempty"`
	TrafficBillingMode       string `json:"traffic_billing_mode,omitempty"`
	TrafficAckedSessionID    string `json:"traffic_acked_session_id,omitempty"`
	TrafficAckedCounterEpoch uint64 `json:"traffic_acked_counter_epoch,omitempty"`
	TrafficAckedBytesIn      int64  `json:"traffic_acked_bytes_in,omitempty"`
	TrafficAckedBytesOut     int64  `json:"traffic_acked_bytes_out,omitempty"`
	TrafficAckedCacheOut     int64  `json:"traffic_acked_cache_out,omitempty"`
}

type AgentRuntimeConfig struct {
	SchemaVersion      int    `json:"schema_version"`
	ConfigHash         string `json:"config_hash"`
	ConfigRevision     int64  `json:"config_revision,omitempty"`
	NodeGUID           string `json:"node_guid"`
	UninstallRequestID string `json:"uninstall_request_id,omitempty"`
	EntryMode          string `json:"entry_mode"`
	HTTPPort           int    `json:"http_port"`
	HTTPSPort          int    `json:"https_port"`
	ListenFamily       string `json:"listen_family,omitempty"`
	// ListenInterface is accepted for compatibility with stale Agent config
	// payloads but is deprecated and never used for listener selection.
	ListenInterface      string          `json:"listen_interface,omitempty"`
	BillingInterfaces    []string        `json:"billing_interfaces,omitempty"`
	SupportsNICCounters  bool            `json:"supports_nic_counters,omitempty"`
	CertificatePEM       string          `json:"certificate_pem,omitempty"`
	PrivateKeyPEM        string          `json:"private_key_pem,omitempty"`
	DynamicKey           string          `json:"dynamic_key,omitempty"`
	ProbeSecret          string          `json:"probe_secret,omitempty"`
	AgentLeaseID         string          `json:"agent_lease_id,omitempty"`
	AgentVersion         string          `json:"agent_version,omitempty"`
	AgentSHA256          string          `json:"agent_sha256,omitempty"`
	AgentDownloadURL     string          `json:"agent_download_url,omitempty"`
	CacheClearGeneration int64           `json:"cache_clear_generation,omitempty"`
	ForceStopSiteIDs     []int64         `json:"force_stop_site_ids,omitempty"`
	DNSGraceDeadlines    map[int64]int64 `json:"dns_grace_deadlines,omitempty"`
	// Log settings are refreshed with every config response without rebuilding
	// routes or disrupting admitted playback. Older Agents ignore this field.
	RequestLogPolicy       *AgentRequestLogPolicy   `json:"request_log_policy,omitempty"`
	ClientAccessPolicy     *AgentClientAccessPolicy `json:"client_access_policy,omitempty"`
	WatchBanPolicy         *AgentWatchBanPolicy     `json:"watch_ban_policy,omitempty"`
	RequestProtocolVersion int                      `json:"request_protocol_version,omitempty"`
	Routes                 []AgentSiteRoute         `json:"routes"`
}

func deriveNodeRuntimeKey(master []byte, nodeGUID, purpose string) []byte {
	if len(master) == 0 || strings.TrimSpace(nodeGUID) == "" {
		return nil
	}
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte("meridian-node-runtime-v1\x00" + purpose + "\x00" + nodeGUID))
	return mac.Sum(nil)
}

func encodeRuntimeKey(value []byte) string {
	if len(value) == 0 {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func scanSiteNodeSchedule(scanner interface{ Scan(...any) error }) (SiteNodeSchedule, error) {
	var value SiteNodeSchedule
	var enabled, siteEnabled int
	var fixed, desired, applied sql.NullInt64
	var upstreamMode string
	err := scanner.Scan(&value.SiteID, &value.SiteName, &value.SiteIconName, &value.SiteIconURL, &value.PublicHost, &enabled, &value.Mode, &fixed, &desired, &applied,
		&value.cfZoneID, &value.cfRecordID, &value.cfRecordType, &value.AppliedAddress, &value.AppliedNodePort, &value.DNSStatus,
		&value.ConfigHash, &value.LastError, &value.DesiredNodeName, &value.AppliedNodeName,
		&value.AgentBootID, &value.AgentRequestCount, &value.AgentLastRequestAtMS, &value.AgentLastStatus, &value.ConfigPendingSinceMS, &value.ScheduleRevision, &value.UpdatedAtMS, &siteEnabled, &upstreamMode)
	if err != nil {
		return SiteNodeSchedule{}, err
	}
	mode, modeErr := normalizeUpstreamMode(upstreamMode)
	if modeErr != nil {
		return SiteNodeSchedule{}, modeErr
	}
	if mode == upstreamModePathTarget {
		value.UpstreamMode = mode
	}
	value.Enabled = enabled != 0
	value.SiteEnabled = siteEnabled != 0
	if fixed.Valid {
		value.FixedNodeID = fixed.Int64
	}
	if desired.Valid {
		value.DesiredNodeID = desired.Int64
	}
	if applied.Valid {
		value.AppliedNodeID = applied.Int64
	}
	return value, err
}

const siteNodeScheduleSelect = `SELECT s.id,s.name,COALESCE(s.icon_name,''),COALESCE(s.icon_url,''),s.public_host,COALESCE(n.enabled,0),COALESCE(n.mode,'global'),
	n.fixed_node_id,n.desired_node_id,n.applied_node_id,COALESCE(n.cf_zone_id,''),COALESCE(n.cf_record_id,''),
	COALESCE(n.cf_record_type,''),COALESCE(n.applied_address,''),COALESCE(n.applied_node_port,0),COALESCE(n.dns_status,'disabled'),
	COALESCE(n.config_hash,''),COALESCE(n.last_error,''),COALESCE(d.name,''),COALESCE(an.name,''),
	COALESCE(n.agent_boot_id,''),COALESCE(n.agent_request_count,0),COALESCE(n.agent_last_request_at_ms,0),COALESCE(n.agent_last_status,0),COALESCE(n.config_pending_since_ms,0),COALESCE(n.schedule_revision,1),COALESCE(n.updated_at_ms,0),COALESCE(s.enabled,1),COALESCE(s.upstream_mode,'fixed')
	FROM sites s LEFT JOIN site_node_schedules n ON n.site_id=s.id
	LEFT JOIN control_nodes d ON d.id=n.desired_node_id LEFT JOIN control_nodes an ON an.id=n.applied_node_id`

func (d *DB) ListSiteNodeSchedules() ([]SiteNodeSchedule, error) {
	rows, err := d.db.Query(siteNodeScheduleSelect + " ORDER BY s.sort_order,s.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]SiteNodeSchedule, 0)
	for rows.Next() {
		value, err := scanSiteNodeSchedule(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (d *DB) siteNodeSchedule(siteID int64) (SiteNodeSchedule, error) {
	value, err := scanSiteNodeSchedule(d.db.QueryRow(siteNodeScheduleSelect+" WHERE s.id=?", siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return SiteNodeSchedule{}, errNodeNotFound
	}
	return value, err
}

func normalizeSiteScheduleMode(mode string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "global"
	}
	if mode != "global" && mode != "fixed" {
		return "", errors.New("site schedule mode must be global or fixed")
	}
	return mode, nil
}

func (d *DB) SaveSiteNodeSchedule(siteID int64, enabled bool, mode string, fixedNodeID int64, now time.Time) (SiteNodeSchedule, error) {
	mode, err := normalizeSiteScheduleMode(mode)
	if err != nil {
		return SiteNodeSchedule{}, err
	}
	site, err := d.GetSite(siteID)
	if err != nil {
		return SiteNodeSchedule{}, err
	}
	if enabled && strings.TrimSpace(site.PublicHost) == "" {
		return SiteNodeSchedule{}, errors.New("site requires a public host before node scheduling can be enabled")
	}
	if enabled && mode == "fixed" {
		if fixedNodeID <= 0 {
			return SiteNodeSchedule{}, errors.New("fixed mode requires a node")
		}
		if _, err := d.controlNodeByID(fixedNodeID, now); err != nil {
			return SiteNodeSchedule{}, err
		}
	} else if mode != "fixed" {
		fixedNodeID = 0
	}
	tx, err := d.db.Begin()
	if err != nil {
		return SiteNodeSchedule{}, err
	}
	defer tx.Rollback()
	if enabled && mode == "fixed" {
		var agentVersion string
		if err := tx.QueryRow("SELECT agent_version FROM control_nodes WHERE id=?", fixedNodeID).Scan(&agentVersion); err != nil {
			return SiteNodeSchedule{}, err
		}
		if err := requireClientAccessPolicySettingsTx(tx, agentVersion); err != nil {
			return SiteNodeSchedule{}, err
		}
		var deletionPending int
		if err := tx.QueryRow("SELECT deletion_pending FROM control_nodes WHERE id=?", fixedNodeID).Scan(&deletionPending); errors.Is(err, sql.ErrNoRows) {
			return SiteNodeSchedule{}, errNodeNotFound
		} else if err != nil {
			return SiteNodeSchedule{}, err
		} else if deletionPending != 0 {
			return SiteNodeSchedule{}, errors.New("cannot assign a node while deletion cleanup is pending")
		}
	}
	var oldEnabled int
	var oldMode string
	var oldFixed, oldDesired, oldApplied sql.NullInt64
	var oldPendingSince int64
	lookupErr := tx.QueryRow("SELECT enabled,mode,fixed_node_id,desired_node_id,applied_node_id,config_pending_since_ms FROM site_node_schedules WHERE site_id=?", siteID).
		Scan(&oldEnabled, &oldMode, &oldFixed, &oldDesired, &oldApplied, &oldPendingSince)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return SiteNodeSchedule{}, lookupErr
	}
	oldFixedID := int64(0)
	if oldFixed.Valid {
		oldFixedID = oldFixed.Int64
	}
	unchanged := lookupErr == nil && oldEnabled == sqliteBool(enabled) && oldMode == mode && oldFixedID == fixedNodeID
	if unchanged {
		// Re-saving the same scheduler form is a no-op. In particular, do not
		// turn an already active DNS record back into pending or clear its
		// readiness fields.
		if err := tx.Commit(); err != nil {
			return SiteNodeSchedule{}, err
		}
		return d.siteNodeSchedule(siteID)
	}
	pendingSince := int64(0)
	if enabled {
		pendingSince = now.UnixMilli()
		if lookupErr == nil && oldEnabled != 0 && oldMode == mode && oldFixedID == fixedNodeID {
			// Saving an unchanged form must not restart the configuration
			// application deadline. Only a real assignment/config change starts it.
			pendingSince = oldPendingSince
		}
	}
	status := "disabled"
	if enabled {
		status = "pending"
	}
	_, err = tx.Exec(`INSERT INTO site_node_schedules
		(site_id,enabled,mode,fixed_node_id,dns_status,config_pending_since_ms,schedule_revision,created_at_ms,updated_at_ms)
		VALUES(?,?,?,?,?,?,1,?,?) ON CONFLICT(site_id) DO UPDATE SET enabled=excluded.enabled,mode=excluded.mode,
		fixed_node_id=excluded.fixed_node_id,dns_status=excluded.dns_status,config_pending_since_ms=excluded.config_pending_since_ms,
		last_error='',schedule_revision=site_node_schedules.schedule_revision+1,updated_at_ms=excluded.updated_at_ms`,
		siteID, sqliteBool(enabled), mode, nullableNodeID(fixedNodeID), status, pendingSince, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return SiteNodeSchedule{}, err
	}
	nodeIDs := []int64{fixedNodeID}
	if oldFixed.Valid {
		nodeIDs = append(nodeIDs, oldFixed.Int64)
	}
	if oldDesired.Valid {
		nodeIDs = append(nodeIDs, oldDesired.Int64)
	}
	if oldApplied.Valid {
		nodeIDs = append(nodeIDs, oldApplied.Int64)
	}
	if enabled {
		// Re-enabling scheduling puts the site back into rotation. Clear any
		// stale force-stop tombstones so a route that is (re)assigned to this
		// node is not immediately stopped by a leftover revocation. This mirrors
		// SetSiteEnabled, which already drops tombstones for a re-enabled site.
		// A disabled site's retained preference is editable, but its pending
		// force-stop and final-report authorization must survive that edit.
		if _, err := tx.Exec("DELETE FROM agent_route_revocations WHERE site_id=? AND EXISTS (SELECT 1 FROM sites WHERE id=? AND enabled=1)", siteID, siteID); err != nil {
			return SiteNodeSchedule{}, err
		}
	}
	if err := markAgentConfigsDirtyForNodeIDsTx(tx, nodeIDs...); err != nil {
		return SiteNodeSchedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return SiteNodeSchedule{}, err
	}
	return d.siteNodeSchedule(siteID)
}

const (
	siteNodeProbeCooldown           = 2 * time.Minute
	siteNodeProbeCooldownResetAfter = time.Hour
)

var siteNodeProbeCooldownSteps = []time.Duration{
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

func nextSiteNodeProbeCooldown(previousFailedUntilMS, previousUpdatedAtMS int64, now time.Time) time.Duration {
	if previousFailedUntilMS <= 0 || previousUpdatedAtMS <= 0 || previousFailedUntilMS <= previousUpdatedAtMS {
		return siteNodeProbeCooldownSteps[0]
	}
	if now.Sub(time.UnixMilli(previousFailedUntilMS)) > siteNodeProbeCooldownResetAfter {
		return siteNodeProbeCooldownSteps[0]
	}
	previousDuration := time.Duration(previousFailedUntilMS-previousUpdatedAtMS) * time.Millisecond
	for _, step := range siteNodeProbeCooldownSteps {
		if step > previousDuration {
			return step
		}
	}
	return siteNodeProbeCooldownSteps[len(siteNodeProbeCooldownSteps)-1]
}

const (
	readinessCertificate = "certificate"
	readinessConfig      = "config"
	readinessApply       = "apply"
	readinessListener    = "listener"
	readinessProbe       = "probe"
)

type nodeReadinessError struct {
	Kind string
	Err  error
}

func (e *nodeReadinessError) Error() string {
	if e == nil || e.Err == nil {
		return "node is not ready"
	}
	return e.Err.Error()
}

func (e *nodeReadinessError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func readinessError(kind string, err error) error {
	if err == nil {
		return nil
	}
	return &nodeReadinessError{Kind: kind, Err: err}
}

// siteScheduleConfigReady keeps DNS cutover tied to the route that is about
// to receive traffic. A node-level hash can still match while a newly moved
// site is waiting for the Agent to fetch and apply its next configuration.
func siteScheduleConfigReady(schedule SiteNodeSchedule, node ControlNode) bool {
	if !schedule.Enabled || !schedule.SiteEnabled {
		return false
	}
	if schedule.UpstreamMode == upstreamModePathTarget && !agentSupportsPathTargetUpstream(node.AgentVersion) {
		return false
	}
	if schedule.ConfigPendingSinceMS > 0 {
		return false
	}
	scheduleHash := strings.TrimSpace(schedule.ConfigHash)
	desiredHash := strings.TrimSpace(node.DesiredConfigHash)
	appliedHash := strings.TrimSpace(node.AppliedConfigHash)
	if scheduleHash == "" || desiredHash == "" || appliedHash == "" {
		return false
	}
	return scheduleHash == desiredHash && scheduleHash == appliedHash
}

func (d *DB) siteNodeProbeCooldowns(siteID int64, now time.Time) (map[int64]bool, error) {
	rows, err := d.db.Query("SELECT node_id FROM site_node_probe_failures WHERE site_id=? AND failed_until_ms>?", siteID, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make(map[int64]bool)
	for rows.Next() {
		var nodeID int64
		if err := rows.Scan(&nodeID); err != nil {
			return nil, err
		}
		values[nodeID] = true
	}
	return values, rows.Err()
}

func recordSiteNodeProbeFailureTx(tx *sql.Tx, siteID, nodeID int64, probeErr error, now time.Time) error {
	if tx == nil || siteID <= 0 || nodeID <= 0 || probeErr == nil {
		return nil
	}
	var prevUntilMS, prevUpdatedMS int64
	_ = tx.QueryRow(`SELECT failed_until_ms,updated_at_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?`, siteID, nodeID).
		Scan(&prevUntilMS, &prevUpdatedMS)
	cooldown := nextSiteNodeProbeCooldown(prevUntilMS, prevUpdatedMS, now)
	_, err := tx.Exec(`INSERT INTO site_node_probe_failures(site_id,node_id,failed_until_ms,last_error,updated_at_ms)
		VALUES(?,?,?,?,?) ON CONFLICT(site_id,node_id) DO UPDATE SET failed_until_ms=excluded.failed_until_ms,last_error=excluded.last_error,updated_at_ms=excluded.updated_at_ms`,
		siteID, nodeID, now.Add(cooldown).UnixMilli(), probeErr.Error(), now.UnixMilli())
	return err
}

func (d *DB) recordSiteNodeProbeFailure(siteID, nodeID int64, probeErr error, now time.Time) error {
	if siteID <= 0 || nodeID <= 0 || probeErr == nil {
		return nil
	}
	var prevUntilMS, prevUpdatedMS int64
	_ = d.db.QueryRow(`SELECT failed_until_ms,updated_at_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?`, siteID, nodeID).
		Scan(&prevUntilMS, &prevUpdatedMS)
	cooldown := nextSiteNodeProbeCooldown(prevUntilMS, prevUpdatedMS, now)
	_, err := d.db.Exec(`INSERT INTO site_node_probe_failures(site_id,node_id,failed_until_ms,last_error,updated_at_ms)
		VALUES(?,?,?,?,?) ON CONFLICT(site_id,node_id) DO UPDATE SET failed_until_ms=excluded.failed_until_ms,last_error=excluded.last_error,updated_at_ms=excluded.updated_at_ms`,
		siteID, nodeID, now.Add(cooldown).UnixMilli(), probeErr.Error(), now.UnixMilli())
	return err
}

func (d *DB) clearSiteNodeProbeFailure(siteID, nodeID int64) error {
	if siteID <= 0 || nodeID <= 0 {
		return nil
	}
	_, err := d.db.Exec("DELETE FROM site_node_probe_failures WHERE site_id=? AND node_id=?", siteID, nodeID)
	return err
}

func (d *DB) nodeByAgentToken(token string, now time.Time) (ControlNode, error) {
	if strings.TrimSpace(token) == "" {
		return ControlNode{}, errInvalidAgentToken
	}
	// Keep the currently running Agent authorized until a replacement enrollment
	// commits. A pending one-time enrollment token is allowed to expire without
	// revoking the old long-lived token; this makes regenerating a script safe
	// even when the operator does not run it immediately.
	node, err := scanControlNode(d.db.QueryRow(controlNodeSelect+" WHERE agent_token_hash=?", hashNodeToken(token)), now)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlNode{}, errInvalidAgentToken
	}
	return node, err
}

func (a *App) refreshSiteAssignments(now time.Time) error {
	snapshot, err := a.db.nodeSchedulingSnapshot(now)
	if err != nil {
		return err
	}
	eligible := make(map[int64]bool, len(snapshot.Nodes))
	nodesByID := make(map[int64]ControlNode, len(snapshot.Nodes))
	clientAccessSettings := a.db.currentSystemSettings()
	pathTargetEligible := make(map[int64]bool, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		nodesByID[node.ID] = node
		eligible[node.ID] = nodeAssignmentEligible(node) && agentSupportsClientAccessSettings(node.AgentVersion, clientAccessSettings)
		pathTargetEligible[node.ID] = eligible[node.ID] && agentSupportsPathTargetUpstream(node.AgentVersion)
	}
	values, err := a.db.ListSiteNodeSchedules()
	if err != nil {
		return err
	}
	type assignmentUpdate struct {
		siteID         int64
		revision       int64
		desired        int64
		status         string
		lastError      string
		pendingSince   int64
		desiredChange  bool
		cooldownNodeID int64
		cooldownErr    error
	}
	updates := make([]assignmentUpdate, 0)
	changedNodeIDs := make([]int64, 0)
	for _, value := range values {
		// Disabled sites are handled exclusively by the scheduler cleanup path;
		// running assignment selection against them would bump schedule_revision
		// and abort in-flight Cloudflare DNS deletion jobs.
		if !value.Enabled || !value.SiteEnabled {
			continue
		}
		desired := snapshot.Scheduler.ActiveNodeID
		requiresPathTarget := value.UpstreamMode == upstreamModePathTarget
		// Keep the last reconciliation error visible between UI refreshes. The
		// health/DNS pass clears it only after a successful commit; otherwise a
		// GET /api/node-scheduler/sites must not hide the reason for waiting.
		lastError := strings.TrimSpace(value.LastError)
		if value.Mode == "fixed" {
			desired = value.FixedNodeID
		} else if snapshot.Scheduler.Mode == "auto" {
			cooldowns, cooldownErr := a.db.siteNodeProbeCooldowns(value.SiteID, now)
			if cooldownErr != nil {
				return cooldownErr
			}
			currentID := value.DesiredNodeID
			if currentID <= 0 {
				currentID = value.AppliedNodeID
			}
			desired = selectAutoNode(snapshot.Nodes, currentID, func(candidate ControlNode) bool {
				return eligible[candidate.ID] && (!requiresPathTarget || pathTargetEligible[candidate.ID])
			}, func(candidate ControlNode) bool {
				return cooldowns[candidate.ID]
			})
		}
		if desired <= 0 || !eligible[desired] {
			desired = 0
			lastError = "no eligible node is available"
			if requiresPathTarget {
				for _, isEligible := range eligible {
					if isEligible {
						lastError = pathTargetAgentUpgradeMessage()
						break
					}
				}
			}
		} else if requiresPathTarget && !pathTargetEligible[desired] {
			lastError = pathTargetAgentUpgradeMessage()
		} else if desired != value.DesiredNodeID || value.LastError == pathTargetAgentUpgradeMessage() {
			lastError = ""
		}
		status := value.DNSStatus
		if status == "" || status == "disabled" {
			status = "pending"
		}
		if desired != value.DesiredNodeID {
			status = "pending"
		}
		if requiresPathTarget && !pathTargetEligible[desired] {
			status = "pending"
		}
		desiredChanged := desired != value.DesiredNodeID
		statusChanged := status != value.DNSStatus || lastError != value.LastError
		if desiredChanged || statusChanged {
			pendingSince := value.ConfigPendingSinceMS
			if desiredChanged {
				pendingSince = now.UnixMilli()
			}
			var cooldownNodeID int64
			var cooldownErr error
			if desiredChanged && snapshot.Scheduler.Mode == "auto" && value.Mode == "global" && value.DesiredNodeID > 0 && desired > 0 {
				if oldNode, ok := nodesByID[value.DesiredNodeID]; ok {
					if applyErr := strings.TrimSpace(oldNode.AgentApplyError); applyErr != "" {
						cooldownNodeID = oldNode.ID
						cooldownErr = fmt.Errorf("Agent configuration apply failed: %s", applyErr)
					} else if listenerErr := strings.TrimSpace(oldNode.AgentListenerError); listenerErr != "" {
						cooldownNodeID = oldNode.ID
						cooldownErr = errors.New(listenerErr)
					}
				}
			}
			updates = append(updates, assignmentUpdate{
				siteID:         value.SiteID,
				revision:       value.ScheduleRevision,
				desired:        desired,
				status:         status,
				lastError:      lastError,
				pendingSince:   pendingSince,
				desiredChange:  desiredChanged,
				cooldownNodeID: cooldownNodeID,
				cooldownErr:    cooldownErr,
			})
			if desiredChanged {
				changedNodeIDs = append(changedNodeIDs, value.DesiredNodeID, desired)
			}
		}
	}
	if len(updates) == 0 {
		return nil
	}
	// Hold each affected site's lock while publishing the assignment snapshot.
	// Acquire in stable order so a multi-site refresh cannot deadlock with
	// another caller that is updating a different subset of sites.
	sort.Slice(updates, func(i, j int) bool { return updates[i].siteID < updates[j].siteID })
	unlockSites := make([]func(), 0, len(updates))
	for _, update := range updates {
		unlockSites = append(unlockSites, a.lockSiteSchedule(update.siteID))
	}
	defer func() {
		for i := len(unlockSites) - 1; i >= 0; i-- {
			unlockSites[i]()
		}
	}()
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	assignmentsChanged := false
	for _, update := range updates {
		if update.desiredChange {
			result, err := tx.Exec(`UPDATE site_node_schedules SET desired_node_id=?,dns_status=?,last_error=?,config_pending_since_ms=?,schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=? AND enabled=1 AND schedule_revision=?
				AND (?=0 OR EXISTS(SELECT 1 FROM control_nodes WHERE id=? AND enabled=1 AND deletion_pending=0))`,
				nullableNodeID(update.desired), update.status, update.lastError, update.pendingSince, now.UnixMilli(), update.siteID, update.revision, update.desired, update.desired)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed > 0 {
				assignmentsChanged = true
				if update.cooldownNodeID > 0 && update.cooldownErr != nil {
					if err := recordSiteNodeProbeFailureTx(tx, update.siteID, update.cooldownNodeID, update.cooldownErr, now); err != nil {
						return err
					}
				}
			}
		} else {
			result, err := tx.Exec(`UPDATE site_node_schedules SET dns_status=?,last_error=?,updated_at_ms=? WHERE site_id=? AND enabled=1 AND schedule_revision=?`,
				update.status, update.lastError, now.UnixMilli(), update.siteID, update.revision)
			if err != nil {
				return err
			}
			if _, err := result.RowsAffected(); err != nil {
				return err
			}
		}
	}
	if assignmentsChanged {
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, changedNodeIDs...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// agentSiteHashBaseLegacy preserves the pre-v1.9.86 Site wire shape for the
// configuration hash. Agents at v1.9.85 and older still carry the per-site
// dynamic-policy fields in their Site struct and re-serialize them
// (zero-valued) when validating a config from a newer Controller, so the
// compatibility hash must emit the same keys in the same order.
type agentSiteHashBaseLegacy struct {
	ID                            int64                   `json:"id"`
	SortOrder                     int64                   `json:"sort_order"`
	Name                          string                  `json:"name"`
	IconName                      string                  `json:"icon_name"`
	IconURL                       string                  `json:"icon_url"`
	ListenPort                    int                     `json:"listen_port"`
	PublicHost                    string                  `json:"public_host"`
	PathPrefix                    string                  `json:"path_prefix"`
	IngressMode                   string                  `json:"ingress_mode"`
	TargetURL                     string                  `json:"target_url"`
	PrimaryLineName               string                  `json:"primary_line_name"`
	PlaybackTargetURL             string                  `json:"playback_target_url"`
	PlaybackMode                  string                  `json:"playback_mode"`
	MainVideoStreamMode           string                  `json:"main_video_stream_mode"`
	FailoverTargets               string                  `json:"-"`
	FailoverTargetList            []string                `json:"failover_targets"`
	StoredFailoverLines           string                  `json:"-"`
	FailoverLines                 []FailoverLine          `json:"failover_lines"`
	StreamHosts                   string                  `json:"-"`
	StreamHostList                []string                `json:"stream_hosts"`
	UAMode                        string                  `json:"ua_mode"`
	CustomUserAgent               string                  `json:"custom_user_agent"`
	CustomClient                  string                  `json:"custom_client"`
	CustomVersion                 string                  `json:"custom_version"`
	ClientIPMode                  string                  `json:"client_ip_mode"`
	StoredUpstreamHeaders         string                  `json:"-"`
	UpstreamHeaders               []UpstreamHeaderView    `json:"upstream_headers"`
	DynamicDiscoveryEnabled       bool                    `json:"dynamic_discovery_enabled"`
	DynamicProfile                string                  `json:"dynamic_profile"`
	StoredDynamicDiscoverySources string                  `json:"-"`
	DynamicDiscoverySources       []string                `json:"dynamic_discovery_sources"`
	StoredDynamicDomainRules      string                  `json:"-"`
	DynamicDomainRules            []legacyAgentDomainRule `json:"dynamic_domain_rules"`
	DynamicAllowHTTPSDowngrade    bool                    `json:"dynamic_allow_https_downgrade"`
	DynamicPolicyRevision         int64                   `json:"dynamic_policy_revision"`
	AssetCacheEnabled             bool                    `json:"asset_cache_enabled"`
	AssetCacheTTLSec              int                     `json:"asset_cache_ttl_sec"`
	AssetCacheMaxBytes            int64                   `json:"asset_cache_max_bytes"`
	AssetCacheRules               string                  `json:"asset_cache_rules"`
	WatchHistoryEnabled           bool                    `json:"watch_history_enabled"`
	AccountRetentionDays          int                     `json:"account_retention_days"`
	AccountRetentionStartedMS     int64                   `json:"account_retention_started_at_ms"`
	AccountRetentionCompletedMS   int64                   `json:"account_retention_last_completed_at_ms"`
	MediaMovieCount               int64                   `json:"media_movie_count"`
	MediaSeriesCount              int64                   `json:"media_series_count"`
	MediaEpisodeCount             int64                   `json:"media_episode_count"`
	MediaCountUpdatedMS           int64                   `json:"media_count_updated_at_ms"`
	Enabled                       bool                    `json:"enabled"`
	TrafficQuota                  int64                   `json:"traffic_quota"`
	TrafficUsed                   int64                   `json:"traffic_used"`
	TrafficUsedIn                 int64                   `json:"-"`
	TrafficUsedOut                int64                   `json:"-"`
	SpeedLimit                    int                     `json:"speed_limit"`
	CreatedAt                     string                  `json:"created_at"`
	UpdatedAt                     string                  `json:"updated_at"`
}

type legacyAgentDomainRule struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type agentSiteHashLegacy struct {
	agentSiteHashBaseLegacy
	IconName string `json:"icon_name,omitempty"`
	IconURL  string `json:"icon_url,omitempty"`
}

type agentSiteRouteHashLegacy struct {
	SiteID            int64               `json:"site_id"`
	Host              string              `json:"host"`
	TargetURL         string              `json:"target_url"`
	PlaybackTargetURL string              `json:"playback_target_url,omitempty"`
	StreamHosts       []string            `json:"stream_hosts,omitempty"`
	PlaybackMode      string              `json:"playback_mode,omitempty"`
	Headers           map[string][]string `json:"headers,omitempty"`
	Site              agentSiteHashLegacy `json:"site"`
	FailoverTargets   string              `json:"failover_targets_raw,omitempty"`
	FailoverLines     string              `json:"failover_lines_raw,omitempty"`
	StreamHostsRaw    string              `json:"stream_hosts_raw,omitempty"`
	UpstreamHeaders   string              `json:"upstream_headers_raw,omitempty"`
}

type agentRuntimeConfigHashLegacy struct {
	SchemaVersion        int                        `json:"schema_version"`
	ConfigHash           string                     `json:"config_hash"`
	NodeGUID             string                     `json:"node_guid"`
	EntryMode            string                     `json:"entry_mode"`
	HTTPPort             int                        `json:"http_port"`
	HTTPSPort            int                        `json:"https_port"`
	CertificatePEM       string                     `json:"certificate_pem,omitempty"`
	PrivateKeyPEM        string                     `json:"private_key_pem,omitempty"`
	DynamicKey           string                     `json:"dynamic_key,omitempty"`
	ProbeSecret          string                     `json:"probe_secret,omitempty"`
	AgentVersion         string                     `json:"agent_version,omitempty"`
	AgentSHA256          string                     `json:"agent_sha256,omitempty"`
	AgentDownloadURL     string                     `json:"agent_download_url,omitempty"`
	CacheClearGeneration int64                      `json:"cache_clear_generation,omitempty"`
	ForceStopSiteIDs     []int64                    `json:"force_stop_site_ids,omitempty"`
	Routes               []agentSiteRouteHashLegacy `json:"routes"`
}

// legacyAgentSiteHash converts the current Site wire shape into the v1.9.85
// shape via a JSON round trip: the controller no longer emits the dynamic
// policy fields, so the legacy fields deserialize to their zero values —
// exactly what an older Agent holds after parsing the same payload.
func legacyAgentSiteHash(site Site) (agentSiteHashLegacy, error) {
	data, err := json.Marshal(agentSiteHashBase(site))
	if err != nil {
		return agentSiteHashLegacy{}, err
	}
	var legacy agentSiteHashLegacy
	if err := json.Unmarshal(data, &legacy); err != nil {
		return agentSiteHashLegacy{}, err
	}
	return legacy, nil
}

// agentSupportsDynamicPolicyRemoval reports whether the Agent's Site wire
// contract already predates the removal of the per-site dynamic policy fields.
func agentSupportsDynamicPolicyRemoval(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 86
}

// agentSiteHashBase lets the runtime hash use the Site wire shape without
// making the UI-only icon fields part of the Agent contract. Older Agents
// ignore icon_name/icon_url while decoding a route, so including those fields
// in the Controller hash would make them reject otherwise valid configs.
type agentSiteHashBase Site

type agentSiteHash struct {
	agentSiteHashBase
	IconName string `json:"icon_name,omitempty"`
	IconURL  string `json:"icon_url,omitempty"`
}

type agentSiteRouteHash struct {
	SiteID            int64               `json:"site_id"`
	Host              string              `json:"host"`
	TargetURL         string              `json:"target_url"`
	PlaybackTargetURL string              `json:"playback_target_url,omitempty"`
	StreamHosts       []string            `json:"stream_hosts,omitempty"`
	PlaybackMode      string              `json:"playback_mode,omitempty"`
	Headers           map[string][]string `json:"headers,omitempty"`
	Site              agentSiteHash       `json:"site"`
	FailoverTargets   string              `json:"failover_targets_raw,omitempty"`
	FailoverLines     string              `json:"failover_lines_raw,omitempty"`
	StreamHostsRaw    string              `json:"stream_hosts_raw,omitempty"`
	UpstreamHeaders   string              `json:"upstream_headers_raw,omitempty"`
}

type agentRuntimeConfigHash struct {
	SchemaVersion int    `json:"schema_version"`
	ConfigHash    string `json:"config_hash"`
	// ConfigRevision is an ordering/acknowledgement field, not runtime
	// behavior, so deliberately keep it outside both legacy and modern hashes.
	NodeGUID             string               `json:"node_guid"`
	EntryMode            string               `json:"entry_mode"`
	HTTPPort             int                  `json:"http_port"`
	HTTPSPort            int                  `json:"https_port"`
	ListenFamily         string               `json:"listen_family,omitempty"`
	CertificatePEM       string               `json:"certificate_pem,omitempty"`
	PrivateKeyPEM        string               `json:"private_key_pem,omitempty"`
	DynamicKey           string               `json:"dynamic_key,omitempty"`
	ProbeSecret          string               `json:"probe_secret,omitempty"`
	AgentVersion         string               `json:"agent_version,omitempty"`
	AgentSHA256          string               `json:"agent_sha256,omitempty"`
	AgentDownloadURL     string               `json:"agent_download_url,omitempty"`
	CacheClearGeneration int64                `json:"cache_clear_generation,omitempty"`
	ForceStopSiteIDs     []int64              `json:"force_stop_site_ids,omitempty"`
	DNSGraceDeadlines    map[int64]int64      `json:"dns_grace_deadlines,omitempty"`
	Routes               []agentSiteRouteHash `json:"routes"`
}

func agentConfigHashPayload(config AgentRuntimeConfig, legacy bool) agentRuntimeConfigHash {
	return agentConfigHashPayloadForContract(config, legacy, true, !legacy)
}

// agentConfigHashPayloadForVersion preserves the wire/hash contract used by
// the requested Agent generation. Agents before v1.9.61 included the live
// traffic counters in their hash, while newer Agents receive those counters
// as mutable quota state and deliberately exclude them from the runtime
// identity. Keeping this distinction here lets an old Agent validate one
// config, reach edgeMaybeUpdate, and upgrade itself instead of rejecting the
// config before the update path runs.
func agentConfigHashPayloadForVersion(config AgentRuntimeConfig, legacy, zeroLiveTraffic bool) agentRuntimeConfigHash {
	return agentConfigHashPayloadForContract(config, legacy, zeroLiveTraffic, !legacy && zeroLiveTraffic)
}

func agentConfigHashPayloadForContract(config AgentRuntimeConfig, legacy, zeroLiveTraffic, zeroVolatileTelemetry bool) agentRuntimeConfigHash {
	config.ConfigHash = ""
	if !legacy {
		config.AgentVersion = ""
		config.AgentSHA256 = ""
	}
	config.AgentDownloadURL = ""
	// ForceStopSiteIDs is a one-shot command carried by a config revision, not
	// route runtime state. Excluding it from the hash means adding the command
	// still triggers one apply through ConfigRevision, while expiry of a
	// revocation tombstone does not cause a second full hot-apply when routes are
	// otherwise unchanged. It also keeps the hash identical for older Agents
	// that ignore this newer JSON field.
	config.ForceStopSiteIDs = nil
	if legacy {
		config.DNSGraceDeadlines = nil
		config.CacheClearGeneration = 0
		config.ForceStopSiteIDs = nil
		// Listener-family and interface fields were added after legacy Agent
		// hash contracts. Interface binding is now retired; clear both so old
		// hashes remain stable even for stale manually populated inputs.
		config.ListenFamily = ""
		config.ListenInterface = ""
		// ProbeSecret was added after the legacy Agent contract. Older Agents
		// ignore the field, so omit it from the compatibility hash while current
		// Agents use the runtime hash above and authenticate their health probes.
		config.ProbeSecret = ""
	}
	routes := make([]agentSiteRouteHash, len(config.Routes))
	for i, route := range config.Routes {
		hashSite := route.Site
		// Traffic usage is a live accounting value for modern Agents. Older
		// Agents (before v1.9.61) included the value in their hash because the
		// Controller did not yet separate quota state from route identity.
		if zeroLiveTraffic {
			hashSite.TrafficUsed = 0
			hashSite.TrafficUsedIn = 0
			hashSite.TrafficUsedOut = 0
		}
		if zeroVolatileTelemetry {
			// Retention timestamps, media library counts, and updated_at are
			// mutable telemetry/accounting metadata rather than proxy routing
			// behavior. Excluding them prevents background playback syncs and
			// /Items/Counts updates from changing desired_config_hash and
			// tearing down active Agent proxy instances and origin pools.
			hashSite.AccountRetentionStartedMS = 0
			hashSite.AccountRetentionCompletedMS = 0
			hashSite.MediaMovieCount = 0
			hashSite.MediaSeriesCount = 0
			hashSite.MediaEpisodeCount = 0
			hashSite.MediaCountUpdatedMS = 0
			hashSite.UpdatedAt = ""
		}
		routes[i] = agentSiteRouteHash{
			SiteID:            route.SiteID,
			Host:              route.Host,
			TargetURL:         route.TargetURL,
			PlaybackTargetURL: route.PlaybackTargetURL,
			StreamHosts:       route.StreamHosts,
			PlaybackMode:      route.PlaybackMode,
			Headers:           route.Headers,
			Site:              agentSiteHash{agentSiteHashBase: agentSiteHashBase(hashSite)},
			FailoverTargets:   route.FailoverTargets,
			FailoverLines:     route.FailoverLines,
			StreamHostsRaw:    route.StreamHostsRaw,
			UpstreamHeaders:   route.UpstreamHeaders,
		}
	}
	return agentRuntimeConfigHash{
		SchemaVersion:        config.SchemaVersion,
		ConfigHash:           config.ConfigHash,
		NodeGUID:             config.NodeGUID,
		EntryMode:            config.EntryMode,
		HTTPPort:             config.HTTPPort,
		HTTPSPort:            config.HTTPSPort,
		ListenFamily:         config.ListenFamily,
		CertificatePEM:       config.CertificatePEM,
		PrivateKeyPEM:        config.PrivateKeyPEM,
		DynamicKey:           config.DynamicKey,
		ProbeSecret:          config.ProbeSecret,
		AgentVersion:         config.AgentVersion,
		AgentSHA256:          config.AgentSHA256,
		AgentDownloadURL:     config.AgentDownloadURL,
		CacheClearGeneration: config.CacheClearGeneration,
		ForceStopSiteIDs:     config.ForceStopSiteIDs,
		DNSGraceDeadlines:    config.DNSGraceDeadlines,
		Routes:               routes,
	}
}

func hashAgentConfigPayload(config AgentRuntimeConfig, legacy bool) (string, error) {
	return hashAgentConfigPayloadForContract(config, legacy, true, !legacy)
}

func hashAgentConfigPayloadForVersion(config AgentRuntimeConfig, legacy, zeroLiveTraffic bool) (string, error) {
	return hashAgentConfigPayloadForContract(config, legacy, zeroLiveTraffic, !legacy && zeroLiveTraffic)
}

func hashAgentConfigPayloadForContract(config AgentRuntimeConfig, legacy, zeroLiveTraffic, zeroVolatileTelemetry bool) (string, error) {
	data, err := json.Marshal(agentConfigHashPayloadForContract(config, legacy, zeroLiveTraffic, zeroVolatileTelemetry))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// hashAgentConfigPayloadLegacyDynamic computes the hash with the pre-v1.9.86
// Site wire shape for Agents that still serialize the removed dynamic-policy
// fields from their zero values.
func hashAgentConfigPayloadLegacyDynamic(config AgentRuntimeConfig, legacy, zeroLiveTraffic bool) (string, error) {
	config.ConfigHash = ""
	if !legacy {
		config.AgentVersion = ""
		config.AgentSHA256 = ""
	}
	config.AgentDownloadURL = ""
	config.ForceStopSiteIDs = nil
	if legacy {
		config.CacheClearGeneration = 0
		config.ProbeSecret = ""
	}
	payload := agentRuntimeConfigHashLegacy{
		SchemaVersion:        config.SchemaVersion,
		ConfigHash:           config.ConfigHash,
		NodeGUID:             config.NodeGUID,
		EntryMode:            config.EntryMode,
		HTTPPort:             config.HTTPPort,
		HTTPSPort:            config.HTTPSPort,
		CertificatePEM:       config.CertificatePEM,
		PrivateKeyPEM:        config.PrivateKeyPEM,
		DynamicKey:           config.DynamicKey,
		ProbeSecret:          config.ProbeSecret,
		AgentVersion:         config.AgentVersion,
		AgentSHA256:          config.AgentSHA256,
		AgentDownloadURL:     config.AgentDownloadURL,
		CacheClearGeneration: config.CacheClearGeneration,
		ForceStopSiteIDs:     config.ForceStopSiteIDs,
	}
	payload.Routes = make([]agentSiteRouteHashLegacy, len(config.Routes))
	for i, route := range config.Routes {
		hashSite := route.Site
		if zeroLiveTraffic {
			hashSite.TrafficUsed = 0
			hashSite.TrafficUsedIn = 0
			hashSite.TrafficUsedOut = 0
		}
		legacySite, convErr := legacyAgentSiteHash(hashSite)
		if convErr != nil {
			return "", convErr
		}
		payload.Routes[i] = agentSiteRouteHashLegacy{
			SiteID:            route.SiteID,
			Host:              route.Host,
			TargetURL:         route.TargetURL,
			PlaybackTargetURL: route.PlaybackTargetURL,
			StreamHosts:       route.StreamHosts,
			PlaybackMode:      route.PlaybackMode,
			Headers:           route.Headers,
			Site: agentSiteHashLegacy{
				agentSiteHashBaseLegacy: legacySite.agentSiteHashBaseLegacy,
				IconName:                route.Site.IconName,
				IconURL:                 route.Site.IconURL,
			},
			FailoverTargets: route.FailoverTargets,
			FailoverLines:   route.FailoverLines,
			StreamHostsRaw:  route.StreamHostsRaw,
			UpstreamHeaders: route.UpstreamHeaders,
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// agentConfigHash covers only the runtime behavior applied by the Agent.
// Release metadata and UI-only site icon fields are intentionally excluded so
// a GitHub outage, a new checksum, or an icon change cannot cause a route
// config restart by itself.
func agentConfigHash(config AgentRuntimeConfig) (string, error) {
	return hashAgentConfigPayload(config, false)
}

// agentConfigLegacyHash preserves the v1.9.29 wire/hash contract for Agents
// that have not started sending their version header yet. v1.9.29 knew about
// AgentVersion and AgentSHA256, but not AgentDownloadURL, ProbeSecret, or
// CacheClearGeneration.
func agentConfigLegacyHash(config AgentRuntimeConfig) (string, error) {
	return hashAgentConfigPayload(config, true)
}

func agentUsesRuntimeConfigHash(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 30
}

// agentSupportsProbeSecret reports whether the Agent understands the
// probe_secret field that was added to the runtime configuration contract in
// v1.9.43. Older Agents ignore unknown JSON fields, but their configuration
// hash cannot include a field they never saw. Keep that field out of the hash
// during the rolling upgrade window so they can validate and apply the config
// before downloading the current Agent binary.
func agentSupportsProbeSecret(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 43
}

// agentSupportsCacheClear reports whether the Agent understands the
// cache_clear_generation field in the runtime config. This field was added in
// the next controller/Agent rollout after the v1.9.49 wire contract. Older
// Agents ignore the JSON field, so the controller must calculate the hash over
// the shape they actually know until they upgrade.
func agentSupportsCacheClear(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 50
}

// agentSupportsForceStop reports whether an Agent understands the
// force_stop_site_ids command added in v1.9.65. Older Agents ignore unknown
// JSON fields, so the Controller must omit this command from their hash until
// they have upgraded; otherwise they reject an otherwise valid configuration
// because their locally computed hash has no such field.
func agentSupportsForceStop(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 65
}

func pathTargetAgentUpgradeMessage() string {
	return "Agent update required: generic proxy scheduling needs " + pathTargetAgentMinimumVersion + " or newer"
}

// Generic routes reuse the Site wire shape, but the Agent must understand an
// empty fixed target and the credential-restricted redirect namespace before
// receiving one. The first compatible prerelease includes both protocols.
func agentSupportsPathTargetUpstream(version string) bool {
	version = strings.SplitN(strings.TrimSpace(version), "+", 2)[0]
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 11 {
		return minor > 11
	}
	if patch != 10 {
		return patch > 10
	}
	_, prerelease, hasPrerelease := strings.Cut(version, "-")
	if !hasPrerelease {
		return true
	}
	parts := strings.Split(prerelease, ".")
	if len(parts) != 3 || parts[0] != "pre" {
		return false
	}
	date, dateErr := strconv.Atoi(parts[1])
	build, buildErr := strconv.Atoi(parts[2])
	return dateErr == nil && buildErr == nil && build >= 0 && (date > 20261123 || date == 20261123 && build >= 3)
}

func agentConfigHashForVersion(config AgentRuntimeConfig, version string) (string, error) {
	if !agentSupportsDNSGrace(version) {
		config.DNSGraceDeadlines = nil
	}
	if !agentSupportsProbeSecret(version) {
		config.ProbeSecret = ""
	}
	if !agentSupportsCacheClear(version) {
		config.CacheClearGeneration = 0
	}
	if !agentSupportsListenerFamily(version) {
		// Older Agents do not implement DNS-family listener isolation. Keep
		// their checksum contract stable until the normal self-update installs
		// listener-family support.
		config.ListenFamily = ""
		config.ListenInterface = ""
	}
	legacy := !agentUsesRuntimeConfigHash(version)
	zeroLiveTraffic := agentSupportsTrafficBaseline(version)
	if !agentSupportsDynamicPolicyRemoval(version) {
		return hashAgentConfigPayloadLegacyDynamic(config, legacy, zeroLiveTraffic)
	}
	zeroVolatileTelemetry := agentSupportsStableTelemetryHash(version)
	return hashAgentConfigPayloadForContract(config, legacy, zeroLiveTraffic, zeroVolatileTelemetry)
}

// agentSupportsStableTelemetryHash reports whether the Agent excludes volatile
// site telemetry fields (account retention timestamps, media library counts,
// and updated_at) from its runtime config hash. Older Agents keep those fields
// in their compatibility hash during rolling upgrades so they can validate and
// self-update cleanly.
func agentSupportsStableTelemetryHash(version string) bool {
	trimmed := strings.SplitN(strings.TrimSpace(version), "+", 2)[0]
	major, minor, patch, ok := parseAgentVersion(trimmed)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 11 {
		return minor > 11
	}
	if patch != 23 {
		return patch > 23
	}
	_, prerelease, hasPrerelease := strings.Cut(trimmed, "-")
	if !hasPrerelease {
		return true
	}
	lowerPre := strings.ToLower(strings.TrimSpace(prerelease))
	return lowerPre != "pre1" && lowerPre != "pre2"
}

func agentSupportsListenerFamily(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	requiredMajor, requiredMinor, requiredPatch, requiredOK := parseAgentVersion(agentListenerFamilyMinVersion)
	if !requiredOK {
		return false
	}
	if major != requiredMajor {
		return major > requiredMajor
	}
	if minor != requiredMinor {
		return minor > requiredMinor
	}
	return patch >= requiredPatch
}

func agentSupportsNetworkInterfaceInventory(version string) bool {
	// Agents began including the bounded interface inventory in reports with
	// the same release that added explicit listener-family support.
	return agentSupportsListenerFamily(version)
}

// parseAgentVersion accepts the build metadata used by AWS test deployments
// (for example v1.9.74-pre.6) while comparing only the stable numeric release
// portion for wire compatibility decisions. Prerelease builds must not fall
// through to the legacy hash contract merely because of their suffix.
func parseAgentVersion(version string) (major, minor, patch int, ok bool) {
	version = strings.TrimSpace(strings.TrimPrefix(version, "v"))
	version = strings.SplitN(version, "-", 2)[0]
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	major, errMajor := strconv.Atoi(parts[0])
	minor, errMinor := strconv.Atoi(parts[1])
	patch, errPatch := strconv.Atoi(parts[2])
	if errMajor != nil || errMinor != nil || errPatch != nil || major < 0 || minor < 0 || patch < 0 {
		return 0, 0, 0, false
	}
	return major, minor, patch, true
}

// agentSupportsTrafficBaseline reports whether the Agent understands the
// Controller's separated traffic-cycle state introduced in v1.9.61. Before
// that release TrafficUsed was part of the route hash and must remain in the
// compatibility hash during a rolling upgrade.
func agentSupportsTrafficBaseline(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	if major != 1 {
		return major > 1
	}
	if minor != 9 {
		return minor > 9
	}
	return patch >= 61
}

func readBoundedPrivateFile(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("TLS file path is unavailable")
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is captured from administrator-controlled panel TLS configuration.
	if err != nil {
		return "", err
	}
	if len(data) == 0 || len(data) > 2<<20 {
		return "", errors.New("TLS file has an invalid size")
	}
	return string(data), nil
}

// readNodeEdgeCertificatePair snapshots one complete Edge certificate
// generation. The current directory is resolved once before either file is
// opened, so cert and key are read from the same immutable generation even if
// renewal atomically switches the current symlink immediately afterwards. The
// caller holds nodeTLSMutationMu while constructing a config transaction.
func (a *App) readNodeEdgeCertificatePair(nodeGUID string) (string, string, error) {
	if a == nil || a.db == nil || a.panelCertificates == nil {
		return "", "", errors.New("edge TLS certificate is unavailable")
	}
	certFile, keyFile, err := a.panelCertificates.nodeEdgeTLSPaths(nodeGUID)
	if err != nil {
		return "", "", err
	}
	if resolvedDir, resolveErr := filepath.EvalSymlinks(filepath.Dir(certFile)); resolveErr == nil {
		certFile = filepath.Join(resolvedDir, filepath.Base(certFile))
		keyFile = filepath.Join(resolvedDir, filepath.Base(keyFile))
	}
	certPEM, err := readBoundedPrivateFile(certFile)
	if err != nil {
		return "", "", fmt.Errorf("read edge TLS certificate: %w", err)
	}
	keyPEM, err := readBoundedPrivateFile(keyFile)
	if err != nil {
		return "", "", fmt.Errorf("read edge TLS private key: %w", err)
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		return "", "", fmt.Errorf("edge TLS certificate/key pair is invalid: %w", err)
	}
	return certPEM, keyPEM, nil
}

func (a *App) buildAgentConfig(token string, now time.Time) (AgentRuntimeConfig, error) {
	return a.buildAgentConfigForPlatform(token, now, "")
}

func (a *App) buildAgentConfigForPlatform(token string, now time.Time, platform string) (AgentRuntimeConfig, error) {
	return a.buildAgentConfigForRequest(context.Background(), token, now, platform, "")
}

type agentSessionRequest struct {
	ID           string
	Epoch        int64
	Capabilities string
}

func (a *App) buildAgentConfigForRequest(ctx context.Context, token string, now time.Time, platform, clientVersion string, requestedSession ...agentSessionRequest) (AgentRuntimeConfig, error) {
	var node ControlNode
	var err error
	if identity, ok := agentCredentialFromContext(ctx); ok && identity.HasNode && identity.Token == token {
		node = identity.Node
	} else {
		node, err = a.db.nodeByAgentToken(token, now)
		if err != nil {
			return AgentRuntimeConfig{}, err
		}
	}
	var session agentSessionRequest
	if len(requestedSession) > 0 {
		session = requestedSession[0]
	}
	if node.UninstallPending && session.Capabilities == agentSelfUninstallCapability {
		return AgentRuntimeConfig{SchemaVersion: agentConfigSchemaVersion, NodeGUID: node.GUID, UninstallRequestID: node.uninstallRequestID}, nil
	}
	if err := a.refreshSiteAssignments(now); err != nil {
		return AgentRuntimeConfig{}, err
	}
	settings := a.db.currentSystemSettings()
	cycleStart := trafficCycleStart(now, settings.TrafficResetDay, timezoneLocation(settings.ScheduleTimezone))
	cycleMode := trafficBillingModeLabel(settings.TrafficBillingMode)
	type pendingRoute struct {
		route                      AgentSiteRoute
		storedHeaders, streamHosts string
	}
	pending := make([]pendingRoute, 0)
	dynamicKey := deriveNodeRuntimeKey(a.dynamicRouteKey, node.GUID, "dynamic-routes")
	probeSecretText, probeErr := dNodeProbeSecret(a.db, node)
	if probeErr != nil {
		return AgentRuntimeConfig{}, probeErr
	}
	if _, probeErr := decodeNodeProbeSecret(probeSecretText); probeErr != nil {
		return AgentRuntimeConfig{}, probeErr
	}
	// Capture the watch-ban policy snapshot before opening the SQLite
	// transaction so buildAgentRuntimeConfig never touches DB state while
	// holding the sole pooled connection.
	watchBanPolicy := a.db.currentAgentWatchBanPolicyForVersion(clientVersion)
	// Keep lock ordering consistent with certificate renewal/cleanup: acquire
	// the TLS mutation lock before opening the SQLite snapshot transaction. This
	// prevents a renewal from holding the lock while waiting for the sole DB
	// connection as this function waits on the same lock.
	a.db.nodeTLSMutationMu.Lock()
	defer a.db.nodeTLSMutationMu.Unlock()
	// Hold one SQLite read/write transaction for the route snapshot and the
	// desired-hash publication below. This prevents a site edit from being
	// observed half-way through config construction.
	tx, err := a.db.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	defer tx.Rollback()
	node, err = scanControlNode(tx.QueryRow(controlNodeSelect+" WHERE id=?", node.ID), now)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	if node.UninstallPending && session.Capabilities == agentSelfUninstallCapability {
		return AgentRuntimeConfig{SchemaVersion: agentConfigSchemaVersion, NodeGUID: node.GUID, UninstallRequestID: node.uninstallRequestID}, nil
	}
	leaseID, err := claimAgentLeaseTx(tx, node.ID, session.ID, session.Epoch, now)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	rows, err := tx.Query(`SELECT s.id,s.public_host,s.target_url,s.playback_target_url,s.playback_mode,s.stream_hosts,s.upstream_headers
		FROM site_node_schedules n JOIN sites s ON s.id=n.site_id
		WHERE s.enabled=1 AND ((n.enabled=1 AND n.desired_node_id=?) OR n.applied_node_id=? OR
			(?=1 AND EXISTS (SELECT 1 FROM site_node_dns_graces g WHERE g.site_id=s.id AND g.node_id=? AND g.expires_at_ms>?)))
		ORDER BY s.id`, node.ID, node.ID, sqliteBool(agentSupportsDNSGrace(clientVersion)), node.ID, now.UnixMilli())
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	for rows.Next() {
		var value pendingRoute
		if err := rows.Scan(&value.route.SiteID, &value.route.Host, &value.route.TargetURL, &value.route.PlaybackTargetURL, &value.route.PlaybackMode, &value.streamHosts, &value.storedHeaders); err != nil {
			_ = rows.Close()
			return AgentRuntimeConfig{}, err
		}
		pending = append(pending, value)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return AgentRuntimeConfig{}, err
	}
	if err := rows.Close(); err != nil {
		return AgentRuntimeConfig{}, err
	}
	routes := make([]AgentSiteRoute, 0, len(pending))
	withheldSites := make([]int64, 0)
	for _, value := range pending {
		route := value.route
		storedHeaders, streamHosts := value.storedHeaders, value.streamHosts
		site, getErr := getSiteTx(tx, route.SiteID)
		if getErr != nil {
			return AgentRuntimeConfig{}, getErr
		}
		if siteUsesPathTarget(*site) {
			if !agentSupportsPathTargetUpstream(clientVersion) {
				// Let an older Agent validate and apply its compatible fixed/empty
				// configuration, then reach the existing binary update path. A hard
				// config error here would prevent that Agent from upgrading itself.
				withheldSites = append(withheldSites, route.SiteID)
				continue
			}
			route.TargetURL = ""
			route.PlaybackTargetURL = ""
			route.StreamHosts = []string{}
		} else {
			target, err := normalizeTargetURL(route.TargetURL)
			if err != nil {
				return AgentRuntimeConfig{}, fmt.Errorf("site %d target: %w", route.SiteID, err)
			}
			route.TargetURL = target.String()
			playbackTarget, _, err := resolvePlaybackConfiguration(route.PlaybackTargetURL, streamHosts)
			if err != nil {
				return AgentRuntimeConfig{}, fmt.Errorf("site %d playback target: %w", route.SiteID, err)
			}
			if playbackTarget != nil {
				route.PlaybackTargetURL = playbackTarget.String()
			}
			if strings.TrimSpace(streamHosts) != "" {
				if err := json.Unmarshal([]byte(streamHosts), &route.StreamHosts); err != nil {
					return AgentRuntimeConfig{}, fmt.Errorf("site %d stream hosts: %w", route.SiteID, err)
				}
			}
			if route.StreamHosts == nil {
				route.StreamHosts = []string{}
			}
			policy, err := resolveUpstreamHeaderPolicy(storedHeaders, a.pm.upstreamHeaderKey, target)
			if err != nil {
				return AgentRuntimeConfig{}, fmt.Errorf("site %d headers: %w", route.SiteID, err)
			}
			if len(policy.values) > 0 {
				route.Headers = map[string][]string(policy.values)
			}
		}
		route.Site = *site
		// Site icons are presentation-only metadata for the Controller UI. Do
		// not send them to Agents or let a later icon-pack change invalidate the
		// runtime route configuration.
		route.Site.IconName = ""
		route.Site.IconURL = ""
		route.Site.MediaMovieCount = 0
		route.Site.MediaSeriesCount = 0
		route.Site.MediaEpisodeCount = 0
		route.Site.MediaCountUpdatedMS = 0
		route.Site.CreatedAt = ""
		route.Site.UpdatedAt = ""
		route.Site.UpstreamHeaders = nil
		route.TrafficCycleUsage, err = sumTrafficSinceForSiteTx(tx, route.SiteID, cycleStart, cycleMode)
		if err != nil {
			return AgentRuntimeConfig{}, fmt.Errorf("site %d traffic usage: %w", route.SiteID, err)
		}
		if watermark, wmErr := loadNodeTrafficWatermarkTx(tx, node.ID, route.SiteID); wmErr == nil && watermark.exists {
			route.TrafficAckedSessionID = watermark.sessionID
			if sep := strings.LastIndexByte(watermark.epoch, ':'); sep >= 0 {
				if parsedEpoch, parseErr := strconv.ParseUint(watermark.epoch[sep+1:], 10, 64); parseErr == nil {
					route.TrafficAckedCounterEpoch = parsedEpoch
				}
			}
			route.TrafficAckedBytesIn = watermark.bytesIn
			route.TrafficAckedBytesOut = watermark.bytesOut
			route.TrafficAckedCacheOut = watermark.cacheBytesOut
		}
		if !cycleStart.IsZero() {
			route.TrafficCycleStartMS = cycleStart.UnixMilli()
		}
		route.TrafficBillingMode = cycleMode
		route.FailoverTargets = site.FailoverTargets
		route.FailoverLines = site.StoredFailoverLines
		route.StreamHostsRaw = site.StreamHosts
		route.Host = strings.ToLower(strings.TrimSpace(route.Host))
		routes = append(routes, route)
	}
	// Keep the legacy field names in the Agent wire contract during rolling
	// upgrades. Their values now describe one HTTPS-only listener.
	listenFamily, err := effectiveNodeListenFamily(node)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	config := AgentRuntimeConfig{SchemaVersion: agentConfigSchemaVersion, ConfigRevision: node.ConfigRevision, NodeGUID: node.GUID, EntryMode: "direct",
		HTTPPort: 0, HTTPSPort: node.Port, ListenFamily: listenFamily,
		DynamicKey: encodeRuntimeKey(dynamicKey), ProbeSecret: probeSecretText, AgentLeaseID: leaseID,
		RequestProtocolVersion: agentRequestProtocolVersion,
		CacheClearGeneration:   node.CacheClearGeneration, RequestLogPolicy: newAgentRequestLogPolicy(settings), ClientAccessPolicy: newAgentClientAccessPolicy(settings), WatchBanPolicy: watchBanPolicy, Routes: routes}
	if agentSupportsDNSGrace(clientVersion) {
		config.DNSGraceDeadlines, err = siteNodeDNSGraceDeadlinesTx(tx, node.ID, now)
		if err != nil {
			return AgentRuntimeConfig{}, err
		}
	}
	if !agentSupportsClientAccessSettings(clientVersion, settings) {
		// A rolling upgrade or later downgrade must not serve unprotected routes.
		// Preserve the legacy checksum contract and let normal self-update run.
		config.Routes = []AgentSiteRoute{}
	}
	if listenFamily == "none" {
		// With automatic DNS and no observed publishable address, an empty route
		// set keeps both new and legacy Agents from opening an unknown-family
		// wildcard listener while the node is still enrolling.
		config.Routes = []AgentSiteRoute{}
	}
	// Grace is route state: a withheld route must not leave a dangling deadline
	// that a modern Agent would correctly reject as an invalid envelope.
	if len(config.DNSGraceDeadlines) > 0 {
		assigned := make(map[int64]struct{}, len(config.Routes))
		for _, route := range config.Routes {
			assigned[route.SiteID] = struct{}{}
		}
		for siteID := range config.DNSGraceDeadlines {
			if _, ok := assigned[siteID]; !ok {
				delete(config.DNSGraceDeadlines, siteID)
			}
		}
	}
	if !agentSupportsListenerFamily(clientVersion) {
		// Older Agents ignore unknown listener fields and their checksum cannot
		// cover them. Keep the old contract until the Agent updates itself.
		config.ListenFamily = ""
		config.ListenInterface = ""
	}
	// ForceStopSiteIDs is a one-shot command: once the Agent acknowledges a
	// revocation it has already stopped the route, so do not re-send it. Keeping
	// acknowledged tombstones out of the command set also prevents a re-enabled
	// site that is back in Routes from being force-stopped right after apply.
	forceRows, forceErr := tx.Query("SELECT site_id FROM agent_route_revocations WHERE node_id=? AND acked_at_ms<=0 ORDER BY site_id", node.ID)
	if forceErr != nil {
		return AgentRuntimeConfig{}, forceErr
	}
	for forceRows.Next() {
		var siteID int64
		if err := forceRows.Scan(&siteID); err != nil {
			_ = forceRows.Close()
			return AgentRuntimeConfig{}, err
		}
		if siteID > 0 {
			config.ForceStopSiteIDs = append(config.ForceStopSiteIDs, siteID)
		}
	}
	if err := forceRows.Close(); err != nil {
		return AgentRuntimeConfig{}, err
	}
	if len(config.Routes) > 0 {
		config.CertificatePEM, config.PrivateKeyPEM, err = a.readNodeEdgeCertificatePair(node.GUID)
		if err != nil {
			return AgentRuntimeConfig{}, err
		}
	}
	config.ConfigHash, err = agentConfigHashForVersion(config, clientVersion)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	// Billing interface selection is a host telemetry preference and must not
	// perturb the proxy route ConfigHash or trigger listener/pool rebuilds.
	config.BillingInterfaces = append([]string(nil), node.BillingInterfaces...)
	config.SupportsNICCounters = true
	// Publish the snapshot with a compare-and-swap. If a site/node mutation
	// increments config_revision while this response was being assembled, do
	// not let the stale route set become the desired configuration.
	result, err := tx.Exec(`UPDATE control_nodes SET
		desired_config_hash=?, desired_config_revision=?,
		config_dirty=1, updated_at_ms=?
		WHERE id=? AND config_revision=?`, config.ConfigHash, config.ConfigRevision, now.UnixMilli(), node.ID, node.ConfigRevision)
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return AgentRuntimeConfig{}, err
	}
	if rowsAffected != 1 {
		return AgentRuntimeConfig{}, errors.New("agent configuration changed while it was being built; retry")
	}
	scheduleHashUpdate := `UPDATE site_node_schedules SET
		config_pending_since_ms=CASE WHEN config_hash<>? THEN ? ELSE config_pending_since_ms END,
		config_hash=?,updated_at_ms=? WHERE enabled=1 AND desired_node_id=?`
	if !agentSupportsPathTargetUpstream(clientVersion) {
		scheduleHashUpdate += " AND site_id NOT IN (SELECT id FROM sites WHERE upstream_mode='path_target')"
	}
	if _, err := tx.Exec(scheduleHashUpdate,
		config.ConfigHash, now.UnixMilli(), config.ConfigHash, now.UnixMilli(), node.ID); err != nil {
		return AgentRuntimeConfig{}, err
	}
	for _, siteID := range withheldSites {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET config_hash='',dns_status='pending',
			config_pending_since_ms=CASE WHEN config_pending_since_ms=0 THEN ? ELSE config_pending_since_ms END,
			last_error=?,updated_at_ms=? WHERE site_id=? AND enabled=1 AND desired_node_id=?`,
			now.UnixMilli(), pathTargetAgentUpgradeMessage(), now.UnixMilli(), siteID, node.ID); err != nil {
			return AgentRuntimeConfig{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AgentRuntimeConfig{}, err
	}
	// Release metadata is advisory and deliberately excluded from the runtime
	// hash. Fetch it after the SQLite transaction so a slow/unavailable GitHub
	// request never monopolizes the controller's single database connection.
	// Legacy Agents do not send a platform header and therefore receive no
	// update metadata, preserving cross-architecture rollout safety.
	if platform != "" {
		if manifest, manifestErr := agentReleaseManifestForPlatform(ctx, platform); manifestErr == nil {
			config.AgentVersion = manifest.Version
			config.AgentSHA256 = manifest.SHA256
		}
	}
	return config, nil
}

func (a *App) handleAgentConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	platform, platformErr := requestedAgentPlatform(r)
	if platformErr != nil {
		a.jsonErr(w, http.StatusBadRequest, platformErr.Error())
		return
	}
	session, sessionErr := requestedAgentSession(r)
	if sessionErr != nil {
		a.jsonErr(w, http.StatusBadRequest, sessionErr.Error())
		return
	}
	config, err := a.buildAgentConfigForRequest(r.Context(), requestBearerToken(r), time.Now(), platform, r.Header.Get(agentVersionHeader), session)
	if errors.Is(err, errInvalidAgentToken) {
		writeAgentAuthFailure(a, w, r)
		return
	}
	if errors.Is(err, errStaleAgentSession) {
		w.Header().Set("X-Meridian-Agent-State", "stale")
		a.jsonErr(w, http.StatusConflict, "stale agent session; retry configuration fetch")
		return
	}
	if err != nil {
		a.jsonErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.jsonOK(w, config)
}

func (a *App) handleSiteNodeSchedules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := a.refreshSiteAssignments(time.Now()); err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "site schedules unavailable")
		return
	}
	values, err := a.db.ListSiteNodeSchedules()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "site schedules unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.jsonOK(w, map[string]any{"sites": values})
}

func siteScheduleID(path string) (int64, error) {
	value := strings.Trim(strings.TrimPrefix(path, "/api/node-scheduler/sites/"), "/")
	if value == "" || strings.Contains(value, "/") {
		return 0, errNodeNotFound
	}
	id, err := parsePositiveInt64(value)
	if err != nil {
		return 0, errNodeNotFound
	}
	return id, nil
}

func parsePositiveInt64(value string) (int64, error) {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

func (a *App) handleSiteNodeScheduleByID(w http.ResponseWriter, r *http.Request) {
	id, err := siteScheduleID(r.URL.Path)
	if err != nil {
		a.jsonErr(w, http.StatusNotFound, "site not found")
		return
	}
	if r.Method != http.MethodPut {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var input struct {
		Enabled     bool   `json:"enabled"`
		Mode        string `json:"mode"`
		FixedNodeID int64  `json:"fixed_node_id"`
	}
	if err := decodeJSONBody(w, r, &input); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	if input.Enabled {
		if site, siteErr := a.db.GetSite(id); siteErr == nil {
			if settings, settingsErr := a.db.PanelSettings(); settingsErr == nil && strings.TrimSpace(settings.RouteDomain) != "" && !wildcardDomainCoversHost(settings.RouteDomain, site.PublicHost) {
				a.jsonErr(w, http.StatusBadRequest, fmt.Sprintf("edge wildcard certificate does not cover host %q", site.PublicHost))
				return
			}
			if input.Mode == "fixed" && input.FixedNodeID > 0 && a.panelCertificates != nil {
				if node, nodeErr := a.db.controlNodeByID(input.FixedNodeID, time.Now()); nodeErr == nil {
					if certFile, _, pathErr := a.panelCertificates.nodeEdgeTLSPaths(node.GUID); pathErr == nil {
						if _, statErr := os.Stat(certFile); statErr == nil {
							if certErr := certificateCoversHost(certFile, site.PublicHost); certErr != nil {
								a.jsonErr(w, http.StatusBadRequest, certErr.Error())
								return
							}
						}
					}
				}
			}
		}
	}
	// Serialize the complete local mutation and any Cloudflare cleanup with a
	// scheduler worker operating on this site.
	unlockSite := a.lockSiteSchedule(id)
	defer unlockSite()
	value, err := a.db.SaveSiteNodeSchedule(id, input.Enabled, input.Mode, input.FixedNodeID, time.Now())
	if err != nil {
		writeNodeAPIError(a, w, err)
		return
	}
	if !input.Enabled {
		// Read the post-save revision before remote cleanup. The cleanup CAS must
		// publish only the schedule mutation that disabled this exact generation;
		// using the pre-save snapshot allows a concurrent scheduler worker to
		// resurrect a just-created DNS record.
		current, currentErr := a.db.siteNodeSchedule(id)
		if currentErr != nil {
			writeNodeAPIError(a, w, currentErr)
			return
		}
		if err := a.deleteTrackedSiteDNSLocked(r.Context(), current); err != nil {
			// Keep the schedule disabled while the remote cleanup is retried by
			// the scheduler. Re-enabling it here can recreate DNS on the next
			// tick and is especially surprising when Cloudflare already removed
			// the record (or is temporarily unavailable).
			_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=? AND enabled=0 AND schedule_revision=?`, err.Error(), time.Now().UnixMilli(), id, current.ScheduleRevision)
			a.jsonErr(w, http.StatusBadGateway, "DNS cleanup failed: "+err.Error())
			return
		}
		value, _ = a.db.siteNodeSchedule(id)
	}
	a.jsonOK(w, value)
}

func (a *App) cloudflareForScheduling() (*cloudflareClient, error) {
	settings, err := a.db.PanelSettings()
	if err != nil {
		return nil, err
	}
	if settings.ACMEDNSProvider != "cloudflare" || settings.ACMETokenCiphertext == "" {
		return nil, errors.New("Cloudflare DNS credentials are not configured")
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return nil, err
	}
	return &cloudflareClient{token: token, httpClient: &http.Client{Timeout: 15 * time.Second}, apiBase: "https://api.cloudflare.com/client/v4", installUUID: a.db.installUUID}, nil
}

type cloudflareAddressRecord struct{ ID, Type, Name, Content, Comment string }

func (c *cloudflareClient) dnsRecordByID(ctx context.Context, zoneID, recordID string) (cloudflareAddressRecord, error) {
	result, err := c.request(ctx, http.MethodGet, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(recordID), nil)
	if err != nil {
		return cloudflareAddressRecord{}, err
	}
	var raw struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Name    string `json:"name"`
		Content string `json:"content"`
		Comment string `json:"comment"`
	}
	if err := json.Unmarshal(result, &raw); err != nil {
		return cloudflareAddressRecord{}, errors.New("Cloudflare DNS returned an invalid record")
	}
	return cloudflareAddressRecord{ID: raw.ID, Type: raw.Type, Name: raw.Name, Content: raw.Content, Comment: raw.Comment}, nil
}

// maxCloudflareRecordPages bounds pagination of same-name record listings at
// 20 pages x 100 records; beyond that the conflict scan degrades gracefully.
const maxCloudflareRecordPages = 20

func (c *cloudflareClient) exactAddressRecords(ctx context.Context, zoneID, name string) ([]cloudflareAddressRecord, error) {
	query := "/zones/" + url.PathEscape(zoneID) + "/dns_records?name=" + url.QueryEscape(name) + "&per_page=100"
	values := make([]cloudflareAddressRecord, 0, 8)
	for page := 1; page <= maxCloudflareRecordPages; page++ {
		result, info, err := c.requestWithInfo(ctx, http.MethodGet, query+"&page="+strconv.Itoa(page), nil)
		if err != nil {
			return nil, err
		}
		var raw []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Name    string `json:"name"`
			Content string `json:"content"`
			Comment string `json:"comment"`
		}
		if err := json.Unmarshal(result, &raw); err != nil {
			return nil, errors.New("Cloudflare DNS returned invalid records")
		}
		for _, item := range raw {
			if (item.Type == "A" || item.Type == "AAAA") && strings.EqualFold(item.Name, name) {
				values = append(values, cloudflareAddressRecord{ID: item.ID, Type: item.Type, Name: item.Name, Content: item.Content, Comment: item.Comment})
			}
		}
		if len(raw) == 0 || info.TotalPages <= page {
			break
		}
		if info.TotalPages > maxCloudflareRecordPages {
			// A truncated listing must never feed ownership or conflict
			// decisions: refuse the whole scan instead of judging a partial
			// set.
			return nil, fmt.Errorf("Cloudflare returned %d pages of DNS records; ownership scan supports at most %d", info.TotalPages, maxCloudflareRecordPages)
		}
	}
	return values, nil
}

func (c *cloudflareClient) writeAddressRecord(ctx context.Context, zoneID, recordID, recordType, name, address string, comments ...string) (string, error) {
	payload := map[string]any{"type": recordType, "name": name, "content": address, "ttl": 60, "proxied": false}
	if len(comments) > 0 && strings.TrimSpace(comments[0]) != "" {
		payload["comment"] = strings.TrimSpace(comments[0])
	}
	body, _ := json.Marshal(payload)
	method, path := http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records"
	if recordID != "" {
		method, path = http.MethodPut, path+"/"+url.PathEscape(recordID)
	}
	result, err := c.request(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	var record struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(result, &record); err != nil || record.ID == "" {
		return "", errors.New("Cloudflare DNS did not return a record ID")
	}
	return record.ID, nil
}

func ownedAddressRecord(records []cloudflareAddressRecord, recordType, name, address, marker string) (cloudflareAddressRecord, bool, bool) {
	var match cloudflareAddressRecord
	count := 0
	for _, record := range records {
		if record.Type == recordType && strings.EqualFold(record.Name, name) && record.Content == address && strings.TrimSpace(record.Comment) == marker {
			match = record
			count++
		}
	}
	return match, count == 1, count > 1
}

// classifyOwnedAddressRecords separates Meridian-owned records from every
// other exact A/AAAA record. Ownership is determined by the marker first;
// content may legitimately differ after a node move and is reconciled by the
// caller. Any unowned exact record is a hard conflict because Cloudflare would
// otherwise round-robin traffic between an operator record and Meridian's.
// siteDNSOwnershipMarker is the Cloudflare comment that marks an address
// record as owned by this Meridian installation for one site. The
// installation UUID keeps two controllers sharing one zone from treating
// each other's records as their own. Create, adopt, update and delete paths
// must all verify against this exact value.
func siteDNSOwnershipMarker(siteID int64, installUUID string) string {
	return fmt.Sprintf("Meridian controller=%s site=%d", installUUID, siteID)
}

// legacySiteDNSOwnershipMarker is the pre-installation-UUID marker. Records
// carrying it are still accepted as owned during the transition; the next
// reconcile PUT rewrites the comment to the scoped marker.
func legacySiteDNSOwnershipMarker(siteID int64) string {
	return fmt.Sprintf("Meridian site=%d", siteID)
}

// siteDNSMarkerOwned reports whether a record comment proves ownership by
// this installation for the given site.
func siteDNSMarkerOwned(comment string, siteID int64, installUUID string) bool {
	trimmed := strings.TrimSpace(comment)
	return trimmed == siteDNSOwnershipMarker(siteID, installUUID) || trimmed == legacySiteDNSOwnershipMarker(siteID)
}

func classifyOwnedAddressRecords(records []cloudflareAddressRecord, name string, marker func(string) bool) (cloudflareAddressRecord, bool, int, bool) {
	var owned cloudflareAddressRecord
	ownedCount := 0
	unownedCount := 0
	for _, record := range records {
		if (record.Type != "A" && record.Type != "AAAA") || !strings.EqualFold(record.Name, name) {
			continue
		}
		if marker(strings.TrimSpace(record.Comment)) {
			owned = record
			ownedCount++
		} else {
			unownedCount++
		}
	}
	return owned, ownedCount == 1, unownedCount, ownedCount > 1
}

func addressRecordsOfType(records []cloudflareAddressRecord, recordType string) []cloudflareAddressRecord {
	result := make([]cloudflareAddressRecord, 0, len(records))
	for _, record := range records {
		if strings.EqualFold(strings.TrimSpace(record.Type), recordType) {
			result = append(result, record)
		}
	}
	return result
}

func (a *App) deleteTrackedSiteDNS(ctx context.Context, schedule SiteNodeSchedule) error {
	unlockSite := a.lockSiteSchedule(schedule.SiteID)
	defer unlockSite()
	return a.deleteTrackedSiteDNSLocked(ctx, schedule)
}

func (a *App) deleteTrackedSiteDNSLocked(ctx context.Context, schedule SiteNodeSchedule) error {
	a.forgetSiteDNSMaintenance(schedule.SiteID)
	if schedule.cfRecordID != "" {
		cf, err := a.cloudflareForScheduling()
		if err != nil {
			return err
		}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, schedule); err != nil {
			return err
		}
	}
	if err := a.deleteAdditionalSiteDNS(ctx, schedule.SiteID); err != nil {
		return err
	}
	return a.finalizeDisabledSiteNodeSchedule(schedule)
}

// deleteTrackedSiteDNSForSiteDisable removes the active DNS/runtime
// assignment when the site itself is disabled, while preserving the
// operator's scheduling preference (enabled, mode and fixed_node_id). A site
// can therefore be re-enabled without silently losing its selected node.
func (a *App) deleteTrackedSiteDNSForSiteDisable(ctx context.Context, schedule SiteNodeSchedule, now time.Time) error {
	a.forgetSiteDNSMaintenance(schedule.SiteID)
	if schedule.cfRecordID != "" {
		cf, err := a.cloudflareForScheduling()
		if err != nil {
			return err
		}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, schedule); err != nil {
			return err
		}
	}
	if err := a.deleteAdditionalSiteDNS(ctx, schedule.SiteID); err != nil {
		return err
	}
	return a.finalizeDisabledSiteNodeRuntime(schedule, now)
}

// finalizeDisabledSiteNodeRuntime clears assignments and revokes old routes
// without changing the site's scheduling preference. This is intentionally
// separate from finalizeDisabledSiteNodeSchedule, which is used when an
// operator explicitly disables scheduling and must clear that preference.
func (a *App) finalizeDisabledSiteNodeRuntime(schedule SiteNodeSchedule, now time.Time) error {
	if a == nil || a.db == nil || schedule.SiteID <= 0 {
		return nil
	}
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := siteNodeRevocationIDsTx(tx, schedule.SiteID, schedule.FixedNodeID, schedule.DesiredNodeID, schedule.AppliedNodeID)
	if err != nil {
		return err
	}
	// Claim this exact disabled generation before publishing ForceStop
	// revocations or dirtying Agent configs. A zero-row CAS means an
	// administrator or newer scheduler generation already changed the site;
	// stale cleanup must become a no-op.
	result, err := tx.Exec(`UPDATE site_node_schedules SET desired_node_id=NULL,applied_node_id=NULL,applied_node_port=0,
		cf_zone_id='',cf_record_id='',cf_record_type='',applied_address='',dns_status='disabled',
		last_error='',config_hash='',config_pending_since_ms=0,schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=? AND enabled=1 AND schedule_revision=? AND EXISTS (SELECT 1 FROM sites WHERE sites.id=site_node_schedules.site_id AND sites.enabled=0)`, now.UnixMilli(), schedule.SiteID, schedule.ScheduleRevision)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=?", schedule.SiteID); err != nil {
		return err
	}
	for _, nodeID := range ids {
		if nodeID <= 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms)
			VALUES(?,?,?,?)`, nodeID, schedule.SiteID, strings.ToLower(strings.TrimSpace(schedule.PublicHost)), now.UnixMilli()); err != nil {
			return err
		}
	}
	if err := markAgentConfigsDirtyForNodeIDsTx(tx, ids...); err != nil {
		return err
	}
	return a.db.commitControllerNodeAdmission(tx)
}

// finalizeDisabledSiteNodeSchedule clears every assignment and remote DNS
// handle after the external delete has completed. It is deliberately safe to
// call for already-disabled rows left by older releases, so the scheduler can
// repair stale state without requiring an operator to toggle the site again.
func (a *App) finalizeDisabledSiteNodeSchedule(schedule SiteNodeSchedule) error {
	if a == nil || a.db == nil || schedule.SiteID <= 0 {
		return nil
	}
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := siteNodeRevocationIDsTx(tx, schedule.SiteID, schedule.FixedNodeID, schedule.DesiredNodeID, schedule.AppliedNodeID)
	if err != nil {
		return err
	}
	// Claim the disabled generation before creating revocations. If it has
	// already advanced, this stale cleanup must not affect the replacement
	// schedule.
	result, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,fixed_node_id=NULL,desired_node_id=NULL,
		applied_node_id=NULL,applied_node_port=0,cf_zone_id='',cf_record_id='',cf_record_type='',applied_address='',
		dns_status='disabled',last_error='',config_pending_since_ms=0,schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=? AND enabled=0 AND schedule_revision=?`, time.Now().UnixMilli(), schedule.SiteID, schedule.ScheduleRevision)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return nil
	}
	now := time.Now()
	var siteEnabled int
	if err := tx.QueryRow("SELECT enabled FROM sites WHERE id=?", schedule.SiteID).Scan(&siteEnabled); err != nil {
		return err
	}
	if siteEnabled != 0 && schedule.AppliedNodeID > 0 {
		// The old Agent remains an entry only after DNS cleanup commits. Merely
		// saving disabled must not start a deadline while DNS still points at it.
		if err := startSiteNodeDNSGraceTx(tx, schedule.SiteID, schedule.AppliedNodeID, schedule.PublicHost, now); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=? AND (node_id=0 OR ?=0)", schedule.SiteID, siteEnabled); err != nil {
		return err
	}
	for _, nodeID := range ids {
		if nodeID <= 0 {
			continue
		}
		var grace int
		if siteEnabled != 0 {
			if err := tx.QueryRow("SELECT COUNT(*) FROM site_node_dns_graces WHERE site_id=? AND node_id=? AND expires_at_ms>?", schedule.SiteID, nodeID, now.UnixMilli()).Scan(&grace); err != nil {
				return err
			}
		}
		if grace > 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms)
			VALUES(?,?,?,?)`, nodeID, schedule.SiteID, strings.ToLower(strings.TrimSpace(schedule.PublicHost)), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if err := markAgentConfigsDirtyForNodeIDsTx(tx, ids...); err != nil {
		return err
	}
	return a.db.commitControllerNodeAdmission(tx)
}

func siteNodeScheduleNeedsCleanup(value SiteNodeSchedule) bool {
	return !value.Enabled && (value.FixedNodeID > 0 || value.DesiredNodeID > 0 || value.AppliedNodeID > 0 ||
		strings.TrimSpace(value.cfZoneID) != "" || strings.TrimSpace(value.cfRecordID) != "" ||
		strings.TrimSpace(value.cfRecordType) != "" || strings.TrimSpace(value.AppliedAddress) != "" ||
		value.DNSStatus != "disabled" || strings.TrimSpace(value.LastError) != "" || value.ConfigPendingSinceMS != 0)
}

func deleteTrackedSiteDNSRemote(ctx context.Context, cf *cloudflareClient, schedule SiteNodeSchedule) error {
	if schedule.cfRecordID == "" {
		return nil
	}
	if cf == nil {
		return errors.New("Cloudflare DNS client is unavailable")
	}
	if schedule.cfZoneID == "" {
		return errors.New("tracked DNS zone is missing")
	}
	if err := verifyTrackedSiteDNSOwnership(ctx, cf, schedule); err != nil {
		return err
	}
	if err := cf.deleteRecord(ctx, schedule.cfZoneID, schedule.cfRecordID); err != nil && !isCloudflareRecordNotFoundError(err) {
		return err
	}
	return nil
}

// verifyTrackedSiteDNSOwnership re-reads the tracked record before the
// destructive delete. Only a record that still carries the exact Meridian
// ownership marker for this site may be removed; an operator edit (cleared
// comment, changed type or renamed host) is treated as a conflict and left in
// place for the operator to resolve. A record that no longer exists remains an
// idempotent success so the local cleanup can complete.
func verifyTrackedSiteDNSOwnership(ctx context.Context, cf *cloudflareClient, schedule SiteNodeSchedule) error {
	record, err := cf.dnsRecordByID(ctx, schedule.cfZoneID, schedule.cfRecordID)
	if err != nil {
		if isCloudflareRecordNotFoundError(err) {
			return nil
		}
		return err
	}
	return verifySiteDNSRecordOwnership(record, schedule.SiteID, cf.installUUID, "refusing to delete")
}

// readOwnedTrackedSiteDNSRecord re-reads a tracked record by ID and returns it
// only when its current state still proves Meridian ownership.
//
// Every destructive or mutating operation on a tracked record must pass
// through this guard, so an administrator who clears the marker comment,
// replaces the record, or rewrites it with another tool immediately takes
// ownership back. Without the guard a scheduled reconcile PUT would silently
// reassert Meridian's address and marker over an operator-managed record —
// DELETE already refused to do that, and UPDATE must not be the way around it.
//
// The hostname is deliberately not compared: renaming a site is a supported
// operation, so ownership is proven by the record ID plus the marker comment
// scoped to this installation and site. The returned record is also the exact
// preimage a compensating PUT must restore, which a name-scoped listing cannot
// provide once the operator has moved the record.
//
// A record that no longer exists returns (record{}, nil, false) so callers can
// fall through to the existing missing-record recovery path.
func readOwnedTrackedSiteDNSRecord(ctx context.Context, cf *cloudflareClient, schedule SiteNodeSchedule) (cloudflareAddressRecord, error, bool) {
	if cf == nil {
		return cloudflareAddressRecord{}, errors.New("Cloudflare DNS client is unavailable"), false
	}
	if strings.TrimSpace(schedule.cfZoneID) == "" {
		return cloudflareAddressRecord{}, errors.New("tracked DNS zone is missing"), false
	}
	if strings.TrimSpace(schedule.cfRecordID) == "" {
		return cloudflareAddressRecord{}, errors.New("tracked DNS record is missing"), false
	}
	record, err := cf.dnsRecordByID(ctx, schedule.cfZoneID, schedule.cfRecordID)
	if err != nil {
		if isCloudflareRecordNotFoundError(err) {
			return cloudflareAddressRecord{}, nil, false
		}
		return cloudflareAddressRecord{}, err, false
	}
	if err := verifySiteDNSRecordOwnership(record, schedule.SiteID, cf.installUUID, "refusing to overwrite it"); err != nil {
		return cloudflareAddressRecord{}, err, false
	}
	return record, nil, true
}

// verifySiteDNSRecordOwnership reports whether a Cloudflare record still
// proves ownership by this installation for one site. Ownership requires both
// an address record type and the site's ownership-marker comment: an operator
// who clears the comment, points the record elsewhere, or replaces it with a
// CNAME has taken it back, and Meridian must then refuse to touch it rather
// than silently reasserting its own marker and address.
//
// The hostname is deliberately not part of the decision. Renaming a site is
// supported, so requiring the stored hostname would wedge both the update and
// the cleanup of a record Meridian still legitimately owns.
func verifySiteDNSRecordOwnership(record cloudflareAddressRecord, siteID int64, installUUID, refusal string) error {
	if record.Type != "A" && record.Type != "AAAA" {
		return fmt.Errorf("tracked DNS record is no longer an A/AAAA record; %s", refusal)
	}
	if !siteDNSMarkerOwned(record.Comment, siteID, installUUID) {
		return fmt.Errorf("tracked DNS record no longer carries the Meridian ownership marker; %s", refusal)
	}
	return nil
}

func deleteDNSRecordBestEffort(ctx context.Context, cf *cloudflareClient, zoneID, recordID string) error {
	if strings.TrimSpace(recordID) == "" {
		return nil
	}
	if cf == nil {
		return errors.New("Cloudflare DNS client is unavailable")
	}
	if err := cf.deleteRecord(ctx, zoneID, recordID); err != nil && !isCloudflareRecordNotFoundError(err) {
		return err
	}
	return nil
}

// restoreDNSRecordBestEffort compensates an existing-record PUT when the
// local schedule CAS fails. The scheduler serializes normal writers per site,
// but the read-before-restore guard also avoids overwriting an unrelated
// operator change made while the Controller was committing its transaction.
func restoreDNSRecordBestEffort(ctx context.Context, cf *cloudflareClient, zoneID, name, expectedContent, marker string, previous *cloudflareAddressRecord) error {
	if cf == nil || previous == nil || strings.TrimSpace(previous.ID) == "" {
		return nil
	}
	records, err := cf.exactAddressRecords(ctx, zoneID, name)
	if err != nil {
		return err
	}
	for _, current := range records {
		if current.ID != previous.ID {
			continue
		}
		if current.Content != expectedContent || strings.TrimSpace(current.Comment) != marker {
			// Another writer changed the record after our PUT. Preserve that
			// newer value instead of blindly rolling it back.
			return nil
		}
		restoreName := strings.TrimSpace(previous.Name)
		if restoreName == "" {
			restoreName = name
		}
		_, err = cf.writeAddressRecord(ctx, zoneID, previous.ID, previous.Type, restoreName, previous.Content, previous.Comment)
		return err
	}
	return nil
}

// recreateReplacedDNSRecordBestEffort recreates a record that a family switch
// (A↔AAAA) deleted after its replacement create failed. Best effort: if the
// restore also fails, the next reconcile retries the complete switch.
func recreateReplacedDNSRecordWithIDBestEffort(ctx context.Context, cf *cloudflareClient, zoneID string, previous cloudflareAddressRecord) (string, error) {
	if cf == nil || strings.TrimSpace(previous.ID) == "" {
		return "", nil
	}
	return cf.writeAddressRecord(ctx, zoneID, "", previous.Type, previous.Name, previous.Content, previous.Comment)
}

func recreateReplacedDNSRecordBestEffort(ctx context.Context, cf *cloudflareClient, zoneID string, previous cloudflareAddressRecord) error {
	_, err := recreateReplacedDNSRecordWithIDBestEffort(ctx, cf, zoneID, previous)
	return err
}

func compensateDNSRecordBestEffort(ctx context.Context, cf *cloudflareClient, zoneID, name, expectedContent, marker, recordID string, created bool, previous *cloudflareAddressRecord) error {
	if created {
		deleteErr := deleteDNSRecordBestEffort(ctx, cf, zoneID, recordID)
		if previous == nil {
			return deleteErr
		}
		// A wrong-family Meridian record may have been replaced by a newly
		// created record. Recreate the original record after removing the
		// candidate so a failed generation does not erase operator-visible DNS.
		restoreName := strings.TrimSpace(previous.Name)
		if restoreName == "" {
			restoreName = name
		}
		if _, createErr := cf.writeAddressRecord(ctx, zoneID, "", previous.Type, restoreName, previous.Content, previous.Comment); createErr != nil {
			if deleteErr != nil {
				return errors.Join(deleteErr, createErr)
			}
			return createErr
		}
		return deleteErr
	}
	return restoreDNSRecordBestEffort(ctx, cf, zoneID, name, expectedContent, marker, previous)
}

func nodeDialAddress(address string, port int) (string, error) {
	host := strings.TrimSpace(address)
	if parsed := net.ParseIP(host); parsed == nil {
		return "", errors.New("node address must be an IPv4 or IPv6 address")
	}
	return net.JoinHostPort(host, fmt.Sprint(port)), nil
}

func scheduledNodeHealthAddresses(node ControlNode) ([]string, error) {
	mode := strings.ToLower(strings.TrimSpace(node.DNSPublish))
	if mode == "" {
		mode = "auto"
	}
	legacyV4, legacyV6 := publicNodeAddressFamilies(node.Address)
	fieldV4, _ := publicNodeAddressFamilies(node.AddressV4)
	_, fieldV6 := publicNodeAddressFamilies(node.AddressV6)
	switch mode {
	case "v4":
		if fieldV4 == "" {
			fieldV4 = legacyV4
		}
		if fieldV4 == "" {
			return nil, errors.New("node has no IPv4 address for its DNS publication mode")
		}
		return []string{fieldV4}, nil
	case "v6":
		if fieldV6 == "" {
			fieldV6 = legacyV6
		}
		if fieldV6 == "" {
			return nil, errors.New("node has no IPv6 address for its DNS publication mode")
		}
		return []string{fieldV6}, nil
	case "auto":
		if fieldV4 == "" {
			fieldV4 = legacyV4
		}
		if fieldV6 == "" {
			fieldV6 = legacyV6
		}
	default:
		return nil, errors.New("node DNS publication mode is invalid")
	}
	addresses := make([]string, 0, 2)
	if fieldV4 != "" {
		addresses = append(addresses, fieldV4)
	}
	if fieldV6 != "" {
		addresses = append(addresses, fieldV6)
	}
	if len(addresses) == 0 {
		return nil, errors.New("node has no public address for its DNS publication mode")
	}
	return addresses, nil
}

func scheduledNodeHealthAddress(node ControlNode) (string, error) {
	addresses, err := scheduledNodeHealthAddresses(node)
	if err != nil {
		return "", err
	}
	return addresses[0], nil
}

func nodeHTTPSProbePort(node ControlNode) int {
	return node.Port
}

func probeScheduledNode(ctx context.Context, node ControlNode, host string, probeSecret []byte) error {
	return probeScheduledNodeWithRoots(ctx, node, host, probeSecret, nil)
}

func probeScheduledNodeWithRoots(ctx context.Context, node ControlNode, host string, probeSecret []byte, roots *x509.CertPool) error {
	if len(probeSecret) == 0 {
		return errors.New("node health probe secret is unavailable")
	}
	addresses, err := scheduledNodeHealthAddresses(node)
	if err != nil {
		return err
	}
	var lastErr error
	for _, probeAddress := range addresses {
		if err := probeScheduledNodeAtAddress(ctx, node, host, probeSecret, roots, probeAddress); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return fmt.Errorf("node health check failed for all published address families: %w", lastErr)
}

func probeScheduledNodeAtAddress(ctx context.Context, node ControlNode, host string, probeSecret []byte, roots *x509.CertPool, probeAddress string) error {
	address, err := nodeDialAddress(probeAddress, nodeHTTPSProbePort(node))
	if err != nil {
		return err
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/.well-known/meridian-agent-health", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Meridian-Probe", encodeRuntimeKey(probeSecret))
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Meridian-Node") != node.GUID {
		return errors.New("node entry health check did not identify the selected Agent")
	}
	return nil
}

func (a *App) reconcileOneSiteSchedule(ctx context.Context, schedule SiteNodeSchedule, now time.Time) error {
	unlockSite := a.lockSiteSchedule(schedule.SiteID)
	defer unlockSite()
	return a.reconcileOneSiteScheduleLocked(ctx, schedule, now)
}

type nodeDNSAddress struct{ family, recordType, address string }

func nodePublishedAddressFamilies(node ControlNode) (ipv4, ipv6 bool, err error) {
	mode := strings.ToLower(strings.TrimSpace(node.DNSPublish))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto":
		ipv4, ipv6 = true, true
	case "v4":
		ipv4 = true
	case "v6":
		ipv6 = true
	default:
		return false, false, errors.New("node DNS publication mode is invalid")
	}
	return ipv4, ipv6, nil
}

func effectiveNodeListenFamily(node ControlNode) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(node.DNSPublish))
	if mode == "" {
		mode = "auto"
	}
	allowedIPv4, allowedIPv6, err := nodePublishedAddressFamilies(node)
	if err != nil {
		return "", err
	}
	addressV4, addressV6 := strings.TrimSpace(node.AddressV4), strings.TrimSpace(node.AddressV6)
	publicV4, _ := publicNodeAddressFamilies(addressV4)
	_, publicV6 := publicNodeAddressFamilies(addressV6)
	legacyV4, legacyV6 := publicNodeAddressFamilies(node.Address)
	if publicV4 == "" {
		publicV4 = legacyV4
	}
	if publicV6 == "" {
		publicV6 = legacyV6
	}
	ipv4 := allowedIPv4 && publicV4 != ""
	ipv6 := allowedIPv6 && publicV6 != ""
	switch {
	case ipv4 && ipv6:
		return "auto", nil
	case ipv4:
		return "v4", nil
	case ipv6:
		return "v6", nil
	}
	// Explicit publication modes determine their listener family even before
	// the Agent has reported the public address. Automatic mode waits for at
	// least one publishable address so it never opens an unknown dual-stack
	// listener while a new node is still enrolling.
	if mode == "v4" || mode == "v6" {
		return mode, nil
	}
	if mode == "auto" {
		return "none", nil
	}
	return "", errors.New("node DNS publication mode is invalid")
}

func desiredNodeDNSAddresses(node ControlNode) ([]nodeDNSAddress, error) {
	v4, _ := publicNodeAddressFamilies(node.AddressV4)
	_, v6 := publicNodeAddressFamilies(node.AddressV6)
	legacyV4, legacyV6 := publicNodeAddressFamilies(node.Address)
	if v4 == "" {
		v4 = legacyV4
	}
	if v6 == "" {
		v6 = legacyV6
	}
	ipv4, ipv6, err := nodePublishedAddressFamilies(node)
	if err != nil {
		return nil, err
	}
	result := make([]nodeDNSAddress, 0, 2)
	if ipv4 && v4 != "" {
		ip := net.ParseIP(v4)
		if ip == nil || ip.To4() == nil || !nodeAddressIsGlobalUnicast(ip) {
			return nil, errors.New("node IPv4 address is not publicly routable")
		}
		result = append(result, nodeDNSAddress{"v4", "A", v4})
	}
	if ipv6 && v6 != "" {
		ip := net.ParseIP(v6)
		if ip == nil || ip.To4() != nil || !nodeAddressIsGlobalUnicast(ip) {
			return nil, errors.New("node IPv6 address is not publicly routable")
		}
		result = append(result, nodeDNSAddress{"v6", "AAAA", v6})
	}
	if len(result) == 0 {
		return nil, errors.New("node has no address for the selected DNS family")
	}
	return result, nil
}

// A successful probe is only evidence for this node and these addresses. The
// site's revision does not change when a heartbeat spends the last quota byte,
// the operator recalibrates, or the node goes offline while DNS is in flight.
type siteDNSCandidate struct {
	db             *DB
	node           ControlNode
	now, startedAt time.Time
}

var errDNSCandidateUnavailable = errors.New("node is no longer eligible for DNS publication")

func (c *siteDNSCandidate) check(ctx context.Context, tx *sql.Tx) error {
	query := c.db.db.QueryRowContext
	if tx != nil {
		query = tx.QueryRowContext
	}
	current, err := scanControlNode(query(ctx, controlNodeSelect+" WHERE id=?", c.node.ID), c.now.Add(time.Since(c.startedAt)))
	if err != nil {
		return err
	}
	if !nodeRuntimeReady(current) || current.GUID != c.node.GUID || current.Port != c.node.Port ||
		current.Address != c.node.Address || current.AddressV4 != c.node.AddressV4 || current.AddressV6 != c.node.AddressV6 ||
		current.DNSPublish != c.node.DNSPublish || current.AppliedConfigHash != c.node.AppliedConfigHash {
		return errDNSCandidateUnavailable
	}
	if current.ConfigRevision != c.node.ConfigRevision || current.DesiredConfigHash != c.node.DesiredConfigHash {
		return errDNSCandidateUnavailable
	}
	return nil
}

func (c *siteDNSCandidate) write(ctx context.Context, cf *cloudflareClient, zoneID, id, recordType, host, address, marker string, previous *cloudflareAddressRecord) (string, error) {
	if err := c.check(ctx, nil); err != nil {
		return "", err
	}
	written,err:=cf.writeAddressRecord(ctx, zoneID, id, recordType, host, address, marker)
	if err!=nil && id!="" && previous!=nil && previous.ID==id && !isCloudflareDuplicateAddressError(err) && !isCloudflareRecordNotFoundError(err) {
		// A PUT can succeed at the provider even if the response was lost.
		// Only restore if a fresh read still matches exactly what we wrote.
		recovery,cancel:=context.WithTimeout(context.WithoutCancel(ctx),10*time.Second)
		defer cancel()
		if restoreErr:=restoreDNSRecordBestEffort(recovery,cf,zoneID,host,address,marker,previous);restoreErr!=nil{return "",errors.Join(err,restoreErr)}
	}
	return written,err
}

// Prepare both families before the first write. No network operation runs
// while holding the sole SQLite connection. The caller owns the commit and
// compensation of both records, including the previously-primary AAAA record.
type additionalDNSChange struct {
	target   nodeDNSAddress
	previous *cloudflareAddressRecord
	recordID string
	created  bool
	changed  bool
}

func (a *App) prepareAdditionalDNS(ctx context.Context, cf *cloudflareClient, schedule SiteNodeSchedule, zoneID string, change *additionalDNSChange) error {
	secondary := change.target
	var oldZone, oldID, oldType, oldAddress string
	err := a.db.db.QueryRow(`SELECT zone_id,record_id,record_type,address FROM site_node_dns_records WHERE site_id=? AND family=?`, schedule.SiteID, secondary.family).Scan(&oldZone, &oldID, &oldType, &oldAddress)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var previous *cloudflareAddressRecord
	if oldID != "" {
		if oldZone != zoneID {
			return errors.New("secondary DNS zone changed during handoff")
		}
		tracked := schedule
		tracked.cfZoneID, tracked.cfRecordID, tracked.cfRecordType = oldZone, oldID, oldType
		if record, readErr, owned := readOwnedTrackedSiteDNSRecord(ctx, cf, tracked); readErr != nil {
			return readErr
		} else if !owned {
			oldID = ""
		} else {
			previous = &record
		}
	}
	if oldID == "" {
		records, listErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
		if listErr != nil {
			return listErr
		}
		owned, ok, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, secondary.recordType), schedule.PublicHost, func(comment string) bool { return siteDNSMarkerOwned(comment, schedule.SiteID, a.db.installUUID) })
		if ambiguous {
			return errors.New("multiple Meridian DNS records match this address family; manual cleanup required")
		}
		if unowned > 0 {
			return fmt.Errorf("an untracked exact %s record already exists; Meridian will not overwrite it", secondary.recordType)
		}
		if ok {
			oldID = owned.ID
			previous = &owned
		}
	}
	change.recordID, change.previous = oldID, previous
	return nil
}

func (change *additionalDNSChange) publish(ctx context.Context, cf *cloudflareClient, schedule SiteNodeSchedule, zoneID, marker string, candidate *siteDNSCandidate) error {
	secondary, previous, oldID := change.target, change.previous, change.recordID
	var err error
	recordID := oldID
	created := false
	if !siteDNSRecordMatches(previous, secondary.recordType, schedule.PublicHost, secondary.address, marker) {
		recordID, err = candidate.write(ctx, cf, zoneID, oldID, secondary.recordType, schedule.PublicHost, secondary.address, marker,previous)
		if errors.Is(err, errDNSCandidateUnavailable) {
			return err
		}
		created = err == nil && oldID == ""
		if err != nil && oldID != "" && isCloudflareDuplicateAddressError(err) {
			adopted, ok, adoptErr := recoverOwnedDuplicateSiteDNSRecord(ctx, cf, schedule.SiteID, zoneID, oldID,
				schedule.PublicHost, secondary.recordType, secondary.address, candidate.db.installUUID)
			if adoptErr != nil {
				return adoptErr
			}
			if ok {
				recordID, previous, err = adopted.ID, &adopted, nil
			}
		}
		if err != nil && oldID == "" {
			// A concurrent reconcile or a previous POST with a lost response may
			// have created the secondary record after the preflight list. Recover
			// only by finding one exact-family record with this site's ownership
			// marker, then re-read it by ID before adopting or updating it.
			records, listErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
			if listErr != nil {
				return errors.Join(err, listErr)
			}
			owned, ok, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, secondary.recordType), schedule.PublicHost, func(comment string) bool {
				return siteDNSMarkerOwned(comment, schedule.SiteID, candidate.db.installUUID)
			})
			if ambiguous {
				return errors.New("multiple Meridian DNS records match this site; manual cleanup required")
			}
			if unowned > 0 {
				return fmt.Errorf("an untracked exact %s record already exists; Meridian will not overwrite it", secondary.recordType)
			}
			if ok {
				tracked := SiteNodeSchedule{SiteID: schedule.SiteID, cfZoneID: zoneID, cfRecordID: owned.ID, cfRecordType: owned.Type}
				latest, readErr, stillOwned := readOwnedTrackedSiteDNSRecord(ctx, cf, tracked)
				if readErr != nil {
					return readErr
				}
				if stillOwned && latest.Type == secondary.recordType && strings.EqualFold(latest.Name, schedule.PublicHost) {
					if siteDNSRecordMatches(&latest, secondary.recordType, schedule.PublicHost, secondary.address, marker) {
						// preflight confirmed oldID == "" under the reconcile lock, so
						// this matching record is our lost-response POST and must be
						// deleted if the subsequent DB commit rolls back.
						recordID, previous, created, err = latest.ID, nil, true, nil
					} else {
						previous = &latest
						recordID, err = candidate.write(ctx, cf, zoneID, latest.ID, secondary.recordType, schedule.PublicHost, secondary.address, marker, previous)
					}
				}
			}
		}
		if err != nil {
			return err
		}
	}
	change.recordID, change.previous, change.created = recordID, previous, created
	change.changed = created || !siteDNSRecordMatches(previous, secondary.recordType, schedule.PublicHost, secondary.address, marker)
	return nil
}

func (change *additionalDNSChange) store(tx *sql.Tx, siteID int64, zoneID string, now time.Time) error {
	_, err := tx.Exec(`INSERT INTO site_node_dns_records(site_id,family,zone_id,record_id,record_type,address,updated_at_ms)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(site_id,family) DO UPDATE SET zone_id=excluded.zone_id,record_id=excluded.record_id,
 record_type=excluded.record_type,address=excluded.address,updated_at_ms=excluded.updated_at_ms`,
		siteID, change.target.family, zoneID, change.recordID, change.target.recordType, change.target.address, now.UnixMilli())
	return err
}

// stageSiteDNSFamilySwitchCleanupTx promotes the target-family record into the
// primary schedule columns and temporarily tracks the old primary under its
// address family. The normal additional-record cleanup then deletes that old
// record with the same ownership checks used for any other secondary record.
// This keeps A↔AAAA switches resumable if Cloudflare deletion temporarily fails.
func stageSiteDNSFamilySwitchCleanupTx(tx *sql.Tx, schedule SiteNodeSchedule, zoneID string, oldPrimary cloudflareAddressRecord, primaryFamily, primaryRecordID string, now time.Time) error {
	oldFamily := ""
	switch oldPrimary.Type {
	case "A":
		oldFamily = "v4"
	case "AAAA":
		oldFamily = "v6"
	default:
		return errors.New("tracked primary DNS record has an unsupported type")
	}
	if oldFamily == primaryFamily || strings.TrimSpace(oldPrimary.ID) == "" || strings.TrimSpace(primaryRecordID) == "" {
		return errors.New("DNS family switch has invalid tracked record identities")
	}
	var oldZone, oldID string
	err := tx.QueryRow(`SELECT zone_id,record_id FROM site_node_dns_records WHERE site_id=? AND family=?`, schedule.SiteID, oldFamily).Scan(&oldZone, &oldID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && (oldID != oldPrimary.ID || oldZone != zoneID) {
		return fmt.Errorf("another Meridian %s DNS record is already tracked for this site", oldFamily)
	}
	if _, err := tx.Exec(`INSERT INTO site_node_dns_records(site_id,family,zone_id,record_id,record_type,address,updated_at_ms)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(site_id,family) DO UPDATE SET zone_id=excluded.zone_id,record_id=excluded.record_id,
			record_type=excluded.record_type,address=excluded.address,updated_at_ms=excluded.updated_at_ms`,
		schedule.SiteID, oldFamily, zoneID, oldPrimary.ID, oldPrimary.Type, oldPrimary.Content, now.UnixMilli()); err != nil {
		return err
	}
	_, err = tx.Exec(`DELETE FROM site_node_dns_records WHERE site_id=? AND family=? AND record_id=?`, schedule.SiteID, primaryFamily, primaryRecordID)
	return err
}

func (a *App) deleteAdditionalSiteDNSExcept(ctx context.Context, siteID int64, keepFamily string) error {
	var zoneID, recordID, recordType string
	err := a.db.db.QueryRow(`SELECT zone_id,record_id,record_type FROM site_node_dns_records WHERE site_id=? AND family<>? LIMIT 1`, siteID, keepFamily).Scan(&zoneID, &recordID, &recordType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		cf, cfErr := a.cloudflareForScheduling()
		if cfErr != nil {
			return cfErr
		}
		tracked := SiteNodeSchedule{SiteID: siteID, cfZoneID: zoneID, cfRecordID: recordID, cfRecordType: recordType}
		if delErr := deleteTrackedSiteDNSRemote(ctx, cf, tracked); delErr != nil {
			return delErr
		}
		if _, delErr := a.db.db.Exec(`DELETE FROM site_node_dns_records WHERE site_id=? AND family<>?`, siteID, keepFamily); delErr != nil {
			return delErr
		}
	}
	// Always clear any keepFamily row in site_node_dns_records after switching
	// to single-family: if it matches the promoted primary cf_record_id it stays
	// live remotely; if it points to a different (stale/renamed) record ID,
	// remove the stale remote record too so future switches never wedge.
	var keepZoneID, keepRecordID, keepRecordType string
	keepErr := a.db.db.QueryRow(`SELECT zone_id,record_id,record_type FROM site_node_dns_records WHERE site_id=? AND family=? LIMIT 1`, siteID, keepFamily).Scan(&keepZoneID, &keepRecordID, &keepRecordType)
	if errors.Is(keepErr, sql.ErrNoRows) {
		return nil
	}
	if keepErr != nil {
		return keepErr
	}
	var primaryRecordID string
	_ = a.db.db.QueryRow(`SELECT COALESCE(cf_record_id,'') FROM site_node_schedules WHERE site_id=?`, siteID).Scan(&primaryRecordID)
	if strings.TrimSpace(keepRecordID) != "" && strings.TrimSpace(keepRecordID) != strings.TrimSpace(primaryRecordID) {
		cf, cfErr := a.cloudflareForScheduling()
		if cfErr != nil {
			return cfErr
		}
		tracked := SiteNodeSchedule{SiteID: siteID, cfZoneID: keepZoneID, cfRecordID: keepRecordID, cfRecordType: keepRecordType}
		if delErr := deleteTrackedSiteDNSRemote(ctx, cf, tracked); delErr != nil {
			return delErr
		}
	}
	_, err = a.db.db.Exec(`DELETE FROM site_node_dns_records WHERE site_id=? AND family=?`, siteID, keepFamily)
	return err
}

func (a *App) deleteAdditionalSiteDNS(ctx context.Context, siteID int64) error {
	rows, err := a.db.db.Query(`SELECT family,zone_id,record_id,record_type FROM site_node_dns_records WHERE site_id=?`, siteID)
	if err != nil {
		return err
	}
	type tracked struct{ family, zone, id, typ string }
	var values []tracked
	for rows.Next() {
		var v tracked
		if err := rows.Scan(&v.family, &v.zone, &v.id, &v.typ); err != nil {
			rows.Close()
			return err
		}
		values = append(values, v)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(values) == 0 {
		return nil
	}
	cf, err := a.cloudflareForScheduling()
	if err != nil {
		return err
	}
	for _, v := range values {
		s := SiteNodeSchedule{SiteID: siteID, cfZoneID: v.zone, cfRecordID: v.id, cfRecordType: v.typ}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, s); err != nil {
			return err
		}
	}
	_, err = a.db.db.Exec(`DELETE FROM site_node_dns_records WHERE site_id=?`, siteID)
	return err
}

func (a *App) reconcileOneSiteScheduleLocked(ctx context.Context, schedule SiteNodeSchedule, now time.Time) error {
	return a.reconcileOneSiteScheduleWithProbeLocked(ctx, schedule, now, probeScheduledNode)
}

func siteDNSRecordMatches(record *cloudflareAddressRecord, recordType, host, address, marker string) bool {
	return record != nil && record.ID != "" && record.Type == recordType && strings.EqualFold(record.Name, host) && record.Content == address && record.Comment == marker
}

func isCloudflareDuplicateAddressError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "81058") || strings.Contains(message, "identical record already exists")
}

// recoverOwnedDuplicateSiteDNSRecord handles a same-family Cloudflare 81058
// only when the requested exact record is uniquely owned by this site. The
// currently tracked record is deleted through the normal ownership guard; an
// unmarked or ambiguous duplicate remains untouched and blocks reconciliation.
func recoverOwnedDuplicateSiteDNSRecord(ctx context.Context, cf *cloudflareClient, siteID int64, zoneID, currentRecordID, host, recordType, address, installUUID string) (cloudflareAddressRecord, bool, error) {
	records, err := cf.exactAddressRecords(ctx, zoneID, host)
	if err != nil {
		return cloudflareAddressRecord{}, false, err
	}
	wantIP := net.ParseIP(strings.TrimSpace(address))
	if wantIP == nil {
		return cloudflareAddressRecord{}, false, errors.New("requested DNS address is invalid")
	}
	var matching []cloudflareAddressRecord
	for _, record := range addressRecordsOfType(records, recordType) {
		if !strings.EqualFold(record.Name, host) {
			continue
		}
		contentIP := net.ParseIP(strings.TrimSpace(record.Content))
		if contentIP != nil && contentIP.Equal(wantIP) {
			matching = append(matching, record)
		}
	}
	owned, found, unowned, ambiguous := classifyOwnedAddressRecords(matching, host, func(comment string) bool {
		return siteDNSMarkerOwned(comment, siteID, installUUID)
	})
	if ambiguous {
		return cloudflareAddressRecord{}, false, errors.New("multiple Meridian DNS records contain the requested address; manual cleanup required")
	}
	if unowned > 0 {
		return cloudflareAddressRecord{}, false, fmt.Errorf("an untracked exact %s record already contains the requested address; Meridian will not overwrite or delete it", recordType)
	}
	if !found {
		return cloudflareAddressRecord{}, false, nil
	}
	if owned.ID == currentRecordID {
		return cloudflareAddressRecord{}, false, nil
	}
	trackedTarget := SiteNodeSchedule{SiteID: siteID, cfZoneID: zoneID, cfRecordID: owned.ID, cfRecordType: recordType}
	latest, readErr, stillOwned := readOwnedTrackedSiteDNSRecord(ctx, cf, trackedTarget)
	if readErr != nil {
		return cloudflareAddressRecord{}, false, readErr
	}
	latestIP := net.ParseIP(strings.TrimSpace(latest.Content))
	if !stillOwned || latest.Type != recordType || !strings.EqualFold(latest.Name, host) || latestIP == nil || !latestIP.Equal(wantIP) {
		return cloudflareAddressRecord{}, false, errors.New("owned DNS duplicate changed during recovery; refusing to adopt it")
	}
	if strings.TrimSpace(currentRecordID) != "" {
		tracked := SiteNodeSchedule{SiteID: siteID, cfZoneID: zoneID, cfRecordID: currentRecordID, cfRecordType: recordType}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, tracked); err != nil {
			return cloudflareAddressRecord{}, false, err
		}
	}
	return latest, true, nil
}

func (a *App) reconcileOneSiteScheduleWithProbeLocked(ctx context.Context, schedule SiteNodeSchedule, now time.Time, probe func(context.Context, ControlNode, string, []byte) error) (resultErr error) {
	startedAt := time.Now()
	defer func() {
		if resultErr != nil {
			a.forgetSiteDNSMaintenance(schedule.SiteID)
		}
	}()
	if !schedule.Enabled {
		a.forgetSiteDNSMaintenance(schedule.SiteID)
		return nil
	}
	site, err := a.db.GetSite(schedule.SiteID)
	if err != nil {
		return err
	}
	if !site.Enabled {
		if schedule.cfRecordID != "" {
			return a.deleteTrackedSiteDNSForSiteDisable(ctx, schedule, now)
		}
		return a.finalizeDisabledSiteNodeRuntime(schedule, now)
	}
	if schedule.DesiredNodeID <= 0 {
		return errors.New("no eligible node is available")
	}
	node, err := a.db.controlNodeByID(schedule.DesiredNodeID, now)
	if err != nil {
		return readinessError(readinessListener, err)
	}
	if !agentSupportsClientAccessSettings(node.AgentVersion, a.db.currentSystemSettings()) {
		return readinessError(readinessConfig, errors.New(clientAccessAgentUpgradeMessage()))
	}
	if siteUsesPathTarget(*site) && !agentSupportsPathTargetUpstream(node.AgentVersion) {
		return readinessError(readinessConfig, errors.New(pathTargetAgentUpgradeMessage()))
	}
	if applyErr := strings.TrimSpace(node.AgentApplyError); applyErr != "" {
		return readinessError(readinessApply, fmt.Errorf("Agent configuration apply failed: %s", applyErr))
	}
	if listenerErr := strings.TrimSpace(node.AgentListenerError); listenerErr != "" {
		return readinessError(readinessListener, errors.New(listenerErr))
	}
	if a.panelCertificates != nil {
		edgeCertFile, _, pathErr := a.panelCertificates.nodeEdgeTLSPaths(node.GUID)
		if pathErr != nil {
			return readinessError(readinessCertificate, pathErr)
		}
		if err := certificateCoversHost(edgeCertFile, schedule.PublicHost); err != nil {
			return readinessError(readinessCertificate, err)
		}
	}
	if !siteScheduleConfigReady(schedule, node) {
		return readinessError(readinessConfig, errors.New("Agent has not applied the site configuration"))
	}
	if !nodeRuntimeReady(node) {
		return errDNSCandidateUnavailable
	}
	publication := &siteDNSCandidate{db: a.db, node: node, now: now, startedAt: startedAt}
	desiredAddresses, err := desiredNodeDNSAddresses(node)
	if err != nil {
		return readinessError(readinessProbe, err)
	}
	if a.panelCertificates == nil {
		return readinessError(readinessCertificate, errors.New("edge TLS certificate is unavailable"))
	}
	probeSecretText, err := dNodeProbeSecret(a.db, node)
	if err != nil {
		return readinessError(readinessProbe, err)
	}
	probeSecret, err := decodeNodeProbeSecret(probeSecretText)
	if err != nil {
		return readinessError(readinessProbe, errors.New("node health probe secret is invalid"))
	}
	for _, candidate := range desiredAddresses {
		if err := publication.check(ctx, nil); err != nil {
			return err
		}
		probeNode := node
		probeNode.Address = candidate.address
		probeNode.AddressV4 = ""
		probeNode.AddressV6 = ""
		probeNode.DNSPublish = candidate.family
		if err := probe(ctx, probeNode, schedule.PublicHost, probeSecret); err != nil {
			return readinessError(readinessProbe, fmt.Errorf("%s entry health check: %w", candidate.recordType, err))
		}
	}
	if err := a.db.clearSiteNodeProbeFailure(schedule.SiteID, node.ID); err != nil {
		return fmt.Errorf("clear entry health cooldown: %w", err)
	}
	fingerprint, err := a.siteDNSMaintenanceFingerprint(schedule, *site, node, desiredAddresses)
	if err != nil {
		return err
	}
	if a.siteDNSMaintenanceCurrent(schedule.SiteID, fingerprint, now) {
		return nil
	}
	ip := net.ParseIP(strings.TrimSpace(desiredAddresses[0].address))
	if ip == nil {
		return errors.New("node address must be an IP address for DNS scheduling")
	}
	recordType := "A"
	if ip.To4() == nil {
		recordType = "AAAA"
	}
	cf, err := a.cloudflareForScheduling()
	if err != nil {
		return err
	}
	zoneID := schedule.cfZoneID
	if zoneID == "" {
		zoneID, err = cf.findZone(ctx, schedule.PublicHost)
		if err != nil {
			return err
		}
	}
	marker := siteDNSOwnershipMarker(schedule.SiteID, a.db.installUUID)
	isOwnedComment := func(comment string) bool {
		return siteDNSMarkerOwned(comment, schedule.SiteID, a.db.installUUID)
	}
	trackedRecordID := strings.TrimSpace(schedule.cfRecordID)
	recordID := trackedRecordID
	dnsRecordCreated := false
	var previousRecord *cloudflareAddressRecord
	var replacedRecord *cloudflareAddressRecord
	var familySwitchRecord *cloudflareAddressRecord
	if recordID != "" {
		// Re-read the tracked record by ID and require that it still proves
		// Meridian ownership before any PUT. A name-scoped listing is not
		// enough: it cannot prove the record we are about to overwrite is
		// still ours (an operator may have cleared the marker comment), and it
		// cannot find the record at all once the operator renames it, which
		// would leave us blind-writing a stale ID.
		//
		// The fetched record doubles as the compensation preimage: a PUT that
		// succeeds remotely while the local schedule CAS fails must restore
		// exactly this record, including its comment and hostname.
		record, readErr, owned := readOwnedTrackedSiteDNSRecord(ctx, cf, schedule)
		if readErr != nil {
			// Ownership can no longer be proven (cleared marker, foreign
			// controller, or a record type we must not overwrite). Refuse the
			// write instead of silently reclaiming the record; the operator
			// resolves the conflict by deleting the marker-free record or
			// re-tracking the correct one.
			return readErr
		}
		if owned {
			previousRecord = &record
			if record.Type != recordType {
				// A tracked A record cannot be PUT into an AAAA record (or vice
				// versa) when the target family already exists. Resolve that
				// family independently and adopt only a unique record carrying
				// this site's Meridian ownership marker.
				familySwitchRecord = &record
				records, listErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
				if listErr != nil {
					return listErr
				}
				owned, found, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, recordType), schedule.PublicHost, isOwnedComment)
				if ambiguous {
					return errors.New("multiple Meridian DNS records match this site; manual cleanup required")
				}
				if unowned > 0 {
					return fmt.Errorf("an untracked exact %s record already exists; Meridian will not overwrite it", recordType)
				}
				if found {
					recordID = owned.ID
					previousRecord = &owned
				} else {
					recordID = ""
					previousRecord = nil
				}
			}
		} else {
			recordID = ""
			previousRecord = nil
		}
	}
	if recordID == "" && familySwitchRecord == nil {
		// A missing or empty tracked ID does not prove the old family has no
		// record. Recover a unique marked record under its current ID so normal
		// ownership-checked cleanup can retire it after committing the new family.
		oldType := strings.ToUpper(strings.TrimSpace(schedule.cfRecordType))
		if oldType != recordType && (oldType == "A" || oldType == "AAAA") {
			records, listErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
			if listErr != nil {
				return listErr
			}
			old, found, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, oldType), schedule.PublicHost, isOwnedComment)
			if ambiguous {
				return fmt.Errorf("multiple Meridian %s DNS records match this site; manual cleanup required", oldType)
			}
			if unowned > 0 {
				return fmt.Errorf("an untracked exact %s record remains; Meridian will not remove it", oldType)
			}
			if found {
				familySwitchRecord = &old
			}
		}
	}
	if recordID == "" {
		records, err := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
		if err != nil {
			return err
		}
		if len(records) > 0 {
			if len(desiredAddresses) == 1 {
				oppositeType := "AAAA"
				if recordType == "AAAA" {
					oppositeType = "A"
				}
				oppOwned, oppFound, oppUnowned, oppAmbiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, oppositeType), schedule.PublicHost, isOwnedComment)
				if oppAmbiguous {
					return fmt.Errorf("multiple Meridian %s DNS records match this site; manual cleanup required", oppositeType)
				}
				if oppUnowned > 0 {
					return fmt.Errorf("an untracked exact %s record already exists; Meridian will not overwrite it", oppositeType)
				}
				if oppFound && familySwitchRecord == nil {
					oppCopy := oppOwned
					familySwitchRecord = &oppCopy
				}
			}
			owned, ok, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, recordType), schedule.PublicHost, isOwnedComment)
			if ambiguous {
				return errors.New("multiple Meridian DNS records match this site; manual cleanup required")
			}
			if unowned > 0 {
				return errors.New("an untracked exact A/AAAA record already exists; Meridian will not overwrite it")
			}
			if ok {
				// A previous POST may have succeeded while its response or local
				// transaction was lost. Adopt the uniquely marked record instead of
				// creating another record or reporting a permanent untracked error.
				if owned.Type != recordType {
					if err := cf.deleteRecord(ctx, zoneID, owned.ID); err != nil && !isCloudflareRecordNotFoundError(err) {
						return err
					}
					replaced := owned
					replacedRecord = &replaced
				} else {
					recordID = owned.ID
				}
				copy := owned
				previousRecord = &copy
			}
		}
	}
	var secondary *additionalDNSChange
	var obsoleteSingleFamily *cloudflareAddressRecord
	if len(desiredAddresses) > 1 {
		secondary = &additionalDNSChange{target: desiredAddresses[1]}
		if err := a.prepareAdditionalDNS(ctx, cf, schedule, zoneID, secondary); err != nil {
			return err
		}
	} else if schedule.AppliedNodeID != node.ID {
		// Preflight opposite-family lookup, zone match, and ownership BEFORE
		// mutating the primary DNS record so conflicts never flap live DNS.
		if familySwitchRecord != nil {
			obsoleteSingleFamily = familySwitchRecord
		} else {
			oppositeType := "AAAA"
			if desiredAddresses[0].recordType == "AAAA" {
				oppositeType = "A"
			}
			tracked := SiteNodeSchedule{SiteID: schedule.SiteID, PublicHost: schedule.PublicHost}
			e := a.db.db.QueryRow(`SELECT zone_id,record_id,record_type FROM site_node_dns_records WHERE site_id=? AND family<>?`, schedule.SiteID, desiredAddresses[0].family).Scan(&tracked.cfZoneID, &tracked.cfRecordID, &tracked.cfRecordType)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if e == nil {
				if tracked.cfZoneID != zoneID {
					return errors.New("secondary DNS zone changed during handoff")
				}
				prior, readErr, owned := readOwnedTrackedSiteDNSRecord(ctx, cf, tracked)
				if readErr != nil {
					return readErr
				}
				if owned {
					obsoleteSingleFamily = &prior
				}
			}
			if obsoleteSingleFamily == nil {
				// Fall back to exact-name listing so a record recreated under a
				// new Cloudflare ID during a prior rollback is never orphaned.
				records, listErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
				if listErr != nil {
					return listErr
				}
				owned, ok, _, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, oppositeType), schedule.PublicHost, isOwnedComment)
				if ambiguous {
					return errors.New("multiple Meridian DNS records match this address family; manual cleanup required")
				}
				if ok {
					check := SiteNodeSchedule{SiteID: schedule.SiteID, PublicHost: schedule.PublicHost, cfZoneID: zoneID, cfRecordID: owned.ID, cfRecordType: owned.Type}
					prior, readErr, stillOwned := readOwnedTrackedSiteDNSRecord(ctx, cf, check)
					if readErr != nil {
						return readErr
					}
					if stillOwned {
						obsoleteSingleFamily = &prior
					}
				}
			}
		}
	}
	creatingRecord := strings.TrimSpace(recordID) == ""
	if !siteDNSRecordMatches(previousRecord, recordType, schedule.PublicHost, ip.String(), marker) {
		recordID, err = publication.write(ctx, cf, zoneID, recordID, recordType, schedule.PublicHost, ip.String(), marker,previousRecord)
		if errors.Is(err, errDNSCandidateUnavailable) {
			return err
		}
		if err != nil && familySwitchRecord == nil && previousRecord != nil && previousRecord.Type == recordType && isCloudflareDuplicateAddressError(err) {
			adopted, ok, adoptErr := recoverOwnedDuplicateSiteDNSRecord(ctx, cf, schedule.SiteID, zoneID, previousRecord.ID,
				schedule.PublicHost, recordType, ip.String(), a.db.installUUID)
			if adoptErr != nil {
				return adoptErr
			}
			if ok {
				recordID, previousRecord, err = adopted.ID, &adopted, nil
			}
		}
	}
	if err == nil {
		dnsRecordCreated = creatingRecord
	}
	if err != nil && (trackedRecordID == "" || familySwitchRecord != nil) && creatingRecord {
		// POST is not safely retryable: the remote side may have created the
		// record even when the response was lost. Re-read exact records and
		// adopt only a uniquely matching Meridian marker.
		if records, getErr := cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost); getErr == nil {
			owned, ok, unowned, ambiguous := classifyOwnedAddressRecords(addressRecordsOfType(records, recordType), schedule.PublicHost, isOwnedComment)
			if ambiguous {
				return errors.New("multiple Meridian DNS records match this site; manual cleanup required")
			} else if unowned > 0 {
				return errors.New("an untracked exact A/AAAA record already exists; Meridian will not overwrite it")
			} else if ok && owned.Type == recordType {
				tracked := SiteNodeSchedule{SiteID: schedule.SiteID, cfZoneID: zoneID, cfRecordID: owned.ID, cfRecordType: owned.Type}
				latest, readErr, stillOwned := readOwnedTrackedSiteDNSRecord(ctx, cf, tracked)
				switch {
				case readErr != nil:
					err = readErr
				case !stillOwned || latest.Type != recordType || !strings.EqualFold(latest.Name, schedule.PublicHost):
					err = errors.New("tracked Meridian DNS record changed during recovery")
				default:
					recordID, previousRecord = latest.ID, &latest
					if siteDNSRecordMatches(&latest, recordType, schedule.PublicHost, ip.String(), marker) {
						err = nil
					} else {
						recordID, err = publication.write(ctx, cf, zoneID, latest.ID, recordType, schedule.PublicHost, ip.String(), marker,previousRecord)
					}
				}
				// A rejected POST followed by an owned exact record is ambiguous:
				// another reconcile may have created it, or our response may have
				// been lost after Cloudflare committed it. Track the preimage above
				// so a content correction can be restored if the local CAS fails.
				dnsRecordCreated = false
			}
		}
	}
	if err != nil && trackedRecordID != "" && isCloudflareRecordNotFoundError(err) {
		// A tracked record may have been removed outside Meridian. Re-resolve
		// the zone and recreate only when the exact name is still unoccupied;
		// never overwrite an operator-created untracked record.
		recoveredRecord := false
		zoneID, err = cf.findZone(ctx, schedule.PublicHost)
		if err == nil {
			var records []cloudflareAddressRecord
			records, err = cf.exactAddressRecords(ctx, zoneID, schedule.PublicHost)
			sameFamilyRecords := addressRecordsOfType(records, recordType)
			if err == nil && len(sameFamilyRecords) > 0 {
				owned, ok, unowned, ambiguous := classifyOwnedAddressRecords(sameFamilyRecords, schedule.PublicHost, isOwnedComment)
				switch {
				case ambiguous:
					err = errors.New("multiple Meridian DNS records match this site; manual cleanup required")
				case unowned > 0:
					err = errors.New("an untracked exact A/AAAA record already exists; Meridian will not overwrite it")
				case ok && owned.Type == recordType:
					// Re-read the candidate by ID before updating or adopting it.
					// The exact-name listing may have raced with an operator change.
					tracked := SiteNodeSchedule{SiteID: schedule.SiteID, cfZoneID: zoneID, cfRecordID: owned.ID, cfRecordType: owned.Type}
					latest, readErr, stillOwned := readOwnedTrackedSiteDNSRecord(ctx, cf, tracked)
					switch {
					case readErr != nil:
						err = readErr
					case !stillOwned || latest.Type != recordType || !strings.EqualFold(latest.Name, schedule.PublicHost):
						err = errors.New("tracked Meridian DNS record changed during recovery")
					default:
						recordID, previousRecord, recoveredRecord = latest.ID, &latest, true
						if siteDNSRecordMatches(&latest, recordType, schedule.PublicHost, ip.String(), marker) {
							err = nil
						} else {
							recordID, err = publication.write(ctx, cf, zoneID, latest.ID, recordType, schedule.PublicHost, ip.String(), marker,previousRecord)
						}
						// This is an existing owned record, not a new POST. Leave it
						// intact on a local CAS failure; if we updated it, the exact
						// preimage above lets compensation restore its prior content.
						dnsRecordCreated = false
					}
				case ok:
					if deleteErr := cf.deleteRecord(ctx, zoneID, owned.ID); deleteErr != nil && !isCloudflareRecordNotFoundError(deleteErr) {
						err = deleteErr
					} else {
						replaced := owned
						replacedRecord = &replaced
					}
				default:
					err = errors.New("tracked Meridian DNS record is missing")
				}
			}
		}
		if err == nil && !recoveredRecord {
			recordID, err = publication.write(ctx, cf, zoneID, "", recordType, schedule.PublicHost, ip.String(), marker,nil)
			if err == nil {
				dnsRecordCreated = true
			}
		}
	}
	if err != nil {
		if replacedRecord != nil {
			// A family switch (A↔AAAA) deleted the previous record before its
			// replacement create failed. Restore the old record so a transient
			// Cloudflare error cannot leave the hostname without any address.
			if restoreErr := recreateReplacedDNSRecordBestEffort(ctx, cf, zoneID, *replacedRecord); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	// Neither old-route grace nor local admission may change until every
	// advertised address is ready. Undo remote changes in reverse order.
	committed := false
	var retired *cloudflareAddressRecord
	defer func() {
		if committed {
			return
		}
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if retired != nil {
			newID, restoreErr := recreateReplacedDNSRecordWithIDBestEffort(recovery, cf, zoneID, *retired)
			if restoreErr != nil {
				resultErr = errors.Join(resultErr, restoreErr)
			} else if newID != "" && familySwitchRecord == nil {
				retiredFamily := "ipv4"
				if retired.Type == "AAAA" {
					retiredFamily = "ipv6"
				}
				_, _ = a.db.db.ExecContext(recovery, `UPDATE site_node_dns_records SET zone_id=?, record_id=?, record_type=?, address=?, updated_at_ms=? WHERE site_id=? AND family=?`,
					zoneID, newID, retired.Type, retired.Content, time.Now().UnixMilli(), schedule.SiteID, retiredFamily)
			}
		}
		if secondary != nil && secondary.changed {
			resultErr = errors.Join(resultErr, compensateDNSRecordBestEffort(recovery, cf, zoneID, schedule.PublicHost, secondary.target.address, marker, secondary.recordID, secondary.created, secondary.previous))
		}
		if dnsRecordCreated || !siteDNSRecordMatches(previousRecord, recordType, schedule.PublicHost, ip.String(), marker) {
			resultErr = errors.Join(resultErr, compensateDNSRecordBestEffort(recovery, cf, zoneID, schedule.PublicHost, ip.String(), marker, recordID, dnsRecordCreated, previousRecord))
		}
	}()
	if secondary != nil {
		if err := secondary.publish(ctx, cf, schedule, zoneID, marker, publication); err != nil {
			return err
		}
	} else if schedule.AppliedNodeID != node.ID && obsoleteSingleFamily != nil {
		// Single-family takeover: the other address must no longer send new
		// traffic to the previous owner before its grace period can begin.
		if err := publication.check(ctx, nil); err != nil {
			return err
		}
		if err := cf.deleteRecord(ctx, zoneID, obsoleteSingleFamily.ID); err != nil && !isCloudflareRecordNotFoundError(err) {
			checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, readErr := cf.dnsRecordByID(checkCtx, zoneID, obsoleteSingleFamily.ID)
			checkCancel()
			if isCloudflareRecordNotFoundError(readErr) {
				// Remote DELETE committed despite a lost response; mark retired so
				// deferred rollback recreates the record.
				retired = obsoleteSingleFamily
			}
			return err
		}
		retired = obsoleteSingleFamily
	}
	tx, err := a.db.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := publication.check(ctx, tx); err != nil {
		return err
	}
	if schedule.AppliedNodeID != node.ID {
		if schedule.AppliedNodeID > 0 {
			if err = startSiteNodeDNSGraceTx(tx, schedule.SiteID, schedule.AppliedNodeID, schedule.PublicHost, now); err != nil {
				return err
			}
		} else if err = startSiteNodeDNSGraceTx(tx, schedule.SiteID, 0, schedule.PublicHost, now); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=? AND node_id=?", schedule.SiteID, node.ID); err != nil {
			return err
		}
		if err = markAgentConfigsDirtyForNodeIDsTx(tx, schedule.AppliedNodeID, node.ID); err != nil {
			return err
		}
	}
	result, err := tx.Exec(`UPDATE site_node_schedules SET applied_node_id=?,applied_node_port=?,cf_zone_id=?,cf_record_id=?,cf_record_type=?,
		applied_address=?,dns_status='active',last_error='',updated_at_ms=? WHERE site_id=? AND enabled=1 AND desired_node_id=? AND schedule_revision=?`,
		node.ID, node.Port, zoneID, recordID, recordType, ip.String(), now.UnixMilli(), schedule.SiteID, node.ID, schedule.ScheduleRevision)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected != 1 {
		return errors.New("site schedule changed during DNS reconciliation")
	}
	if retired!=nil {
		if _,err:=tx.Exec(`DELETE FROM site_node_dns_records WHERE site_id=? AND record_id IN (?,?)`,schedule.SiteID,retired.ID,recordID);err!=nil{return err}
	} else if familySwitchRecord != nil {
		if err := stageSiteDNSFamilySwitchCleanupTx(tx, schedule, zoneID, *familySwitchRecord, desiredAddresses[0].family, recordID, now); err != nil {
			return err
		}
	}
	if secondary != nil {
		if err := secondary.store(tx, schedule.SiteID, zoneID, now); err != nil {
			return err
		}
	}
	if err = a.db.commitControllerNodeAdmission(tx); err != nil {
		return err
	}
	committed = true
	if secondary == nil {
		if err := a.deleteAdditionalSiteDNSExcept(ctx, schedule.SiteID, desiredAddresses[0].family); err != nil {
			return err
		}
	}
	current, err := a.db.siteNodeSchedule(schedule.SiteID)
	if err != nil {
		return err
	}
	fingerprint, err = a.siteDNSMaintenanceFingerprint(current, *site, node, desiredAddresses)
	if err != nil {
		return err
	}
	a.rememberSiteDNSMaintenance(schedule.SiteID, fingerprint, now)
	return nil
}

// upsertSiteNodeDrainTx starts a fresh lifecycle whenever a site returns to a
// node that has drained an earlier generation. ACK/finalization timestamps are
// generation state and must never be inherited through the (site,node) key.
func upsertSiteNodeDrainTx(tx *sql.Tx, siteID, nodeID int64, publicHost string, now time.Time) error {
	if tx == nil || siteID <= 0 || nodeID <= 0 {
		return nil
	}
	normalizedHost := strings.ToLower(strings.TrimSpace(publicHost))
	// The drain table keeps the latest generation for a (site,node) pair for
	// compatibility with existing databases. Before replacing that row, retain
	// its host and acknowledgement lifecycle as a site-scoped alias. This
	// preserves every older generation in the alias ledger during rapid
	// A→B→A→B transitions, so late events from any admitted bundle remain
	// authorized until the corresponding acknowledgement/finalization window.
	var previousHost string
	var previousExpires, previousCreated, previousAcked, previousFinalization int64
	lookupErr := tx.QueryRow(`SELECT public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms
		FROM site_node_drains WHERE site_id=? AND node_id=?`, siteID, nodeID).
		Scan(&previousHost, &previousExpires, &previousCreated, &previousAcked, &previousFinalization)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return lookupErr
	}
	if lookupErr == nil && strings.TrimSpace(previousHost) != "" && !strings.EqualFold(strings.TrimSpace(previousHost), normalizedHost) {
		if _, err := tx.Exec(`INSERT INTO site_node_host_aliases(site_id,node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(site_id,node_id,public_host) DO NOTHING`,
			siteID, nodeID, strings.ToLower(strings.TrimSpace(previousHost)), previousExpires, previousCreated, previousAcked, previousFinalization); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO site_node_drains(site_id,node_id,public_host,expires_at_ms,created_at_ms,acked_at_ms,finalization_expires_at_ms) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(site_id,node_id) DO UPDATE SET public_host=excluded.public_host,expires_at_ms=excluded.expires_at_ms,created_at_ms=excluded.created_at_ms,acked_at_ms=0,finalization_expires_at_ms=0`,
		siteID, nodeID, normalizedHost, now.Add(siteNodeDrainWindow).UnixMilli(), now.UnixMilli(), 0, 0)
	return err
}

func (a *App) processNodeSchedulerOutcome(job nodeSchedulerJob, err error) {
	if a == nil || err == nil {
		return
	}
	value := job.value
	now := time.Now()
	if job.cleanup {
		log.Printf("[node-scheduler] cleanup disabled site %d: %v", value.SiteID, err)
		_, _ = a.db.db.Exec("UPDATE site_node_schedules SET dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=? AND enabled=0 AND schedule_revision=?", err.Error(), now.UnixMilli(), value.SiteID, value.ScheduleRevision)
		return
	}
	log.Printf("[node-scheduler] site %d waiting: %v", value.SiteID, err)
	stampPending := false
	var readiness *nodeReadinessError
	if value.Mode == "global" && value.DesiredNodeID > 0 && errors.As(err, &readiness) {
		var schedulerMode string
		if modeErr := a.db.db.QueryRow("SELECT mode FROM node_scheduler_settings WHERE id=1").Scan(&schedulerMode); modeErr == nil && schedulerMode == "auto" {
			shouldCooldown := readiness.Kind == readinessCertificate || readiness.Kind == readinessListener || readiness.Kind == readinessProbe || readiness.Kind == readinessApply
			if readiness.Kind == readinessConfig {
				if value.ConfigPendingSinceMS > 0 {
					shouldCooldown = now.Sub(time.UnixMilli(value.ConfigPendingSinceMS)) >= 90*time.Second
				} else {
					// Start the 90s failover timer when config is dirty/unbuilt
					// and config_pending_since_ms has not yet been stamped.
					stampPending = true
				}
			}
			if shouldCooldown {
				if cooldownErr := a.recordSiteNodeProbeFailureForJob(value, err, now); cooldownErr != nil {
					log.Printf("[node-scheduler] record site %d node %d cooldown failed: %v", value.SiteID, value.DesiredNodeID, cooldownErr)
				}
			}
		}
	}
	if stampPending {
		_, _ = a.db.db.Exec("UPDATE site_node_schedules SET dns_status='waiting',last_error=?,config_pending_since_ms=CASE WHEN config_pending_since_ms=0 THEN ? ELSE config_pending_since_ms END,updated_at_ms=? WHERE site_id=? AND enabled=1 AND COALESCE(desired_node_id,0)=? AND schedule_revision=?", err.Error(), now.UnixMilli(), now.UnixMilli(), value.SiteID, value.DesiredNodeID, value.ScheduleRevision)
	} else {
		_, _ = a.db.db.Exec("UPDATE site_node_schedules SET dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=? AND enabled=1 AND COALESCE(desired_node_id,0)=? AND schedule_revision=?", err.Error(), now.UnixMilli(), value.SiteID, value.DesiredNodeID, value.ScheduleRevision)
	}
}

// recordSiteNodeProbeFailureForJob records the health-check cooldown only when
// the schedule generation that produced the failure is still current. The
// outcome runs after the job released the site lock, so a superseded job's
// failure must not penalize the node for the replacement generation.
func (a *App) recordSiteNodeProbeFailureForJob(value SiteNodeSchedule, jobErr error, now time.Time) error {
	unlockSite := a.lockSiteSchedule(value.SiteID)
	defer unlockSite()
	current, err := a.db.siteNodeSchedule(value.SiteID)
	if err != nil || current.ScheduleRevision != value.ScheduleRevision || current.DesiredNodeID != value.DesiredNodeID {
		return nil
	}
	return a.db.recordSiteNodeProbeFailure(value.SiteID, value.DesiredNodeID, jobErr, now)
}

func (a *App) reconcileSiteNodeScheduling(ctx context.Context) {
	if a == nil {
		return
	}
	now := time.Now()
	if err := a.db.expireSiteNodeDNSGraces(now); err != nil {
		log.Printf("[node-scheduler] expire DNS grace: %v", err)
	}
	if _, err := a.db.db.Exec("DELETE FROM site_node_drains WHERE acked_at_ms>0 AND finalization_expires_at_ms>0 AND finalization_expires_at_ms<=?", now.UnixMilli()); err != nil {
		log.Printf("[node-scheduler] expire node drains: %v", err)
	}
	// Revocation tombstones are retained until the Agent has acknowledged the
	// exact config revision carrying ForceStop. The finalization window starts
	// at that acknowledgement, so an offline Agent cannot lose the command just
	// because a wall-clock TTL elapsed while it was disconnected.
	if _, err := a.db.db.Exec("DELETE FROM agent_route_revocations WHERE acked_at_ms>0 AND finalization_expires_at_ms>0 AND finalization_expires_at_ms<=?", now.UnixMilli()); err != nil {
		log.Printf("[node-scheduler] expire Agent route revocations: %v", err)
	}
	if err := a.revokeLegacyAgentsWithPendingForceStops(now); err != nil {
		log.Printf("[node-scheduler] legacy Agent force-stop fallback failed: %v", err)
	}
	if _, err := a.db.db.Exec("DELETE FROM site_node_host_aliases WHERE acked_at_ms>0 AND finalization_expires_at_ms>0 AND finalization_expires_at_ms<=?", now.UnixMilli()); err != nil {
		log.Printf("[node-scheduler] expire site host aliases: %v", err)
	}
	if err := a.db.retryNodeTLSCleanup(""); err != nil {
		log.Printf("[node-scheduler] managed Edge TLS cleanup retry failed: %v", err)
	}
	if err := a.refreshSiteAssignments(now); err != nil {
		log.Printf("[node-scheduler] refresh assignments failed: %v", err)
		return
	}
	values, err := a.db.ListSiteNodeSchedules()
	if err != nil {
		log.Printf("[node-scheduler] list site schedules failed: %v", err)
		return
	}
	queue := a.ensureNodeSchedulerQueue(ctx)
	jobs := make([]nodeSchedulerJob, 0, len(values))
	for _, value := range values {
		if !value.Enabled && siteNodeScheduleNeedsCleanup(value) {
			jobs = append(jobs, nodeSchedulerJob{value: value, cleanup: true, now: now})
		} else if value.Enabled && (value.SiteEnabled || value.DNSStatus != "disabled") {
			// A site-disabled schedule needs exactly one finalize pass; after
			// it, re-enqueueing would only repeat the clear and re-dirty
			// agent configs on every tick.
			jobs = append(jobs, nodeSchedulerJob{value: value, now: now})
		}
	}
	for _, job := range jobs {
		if !a.enqueueNodeSchedulerJob(queue, job) {
			// A site already in-flight is expected; a full queue is surfaced so a
			// later tick can retry it after workers drain.
			queue.mu.Lock()
			_, inFlight := queue.inFlight[job.value.SiteID]
			queue.mu.Unlock()
			if !inFlight {
				log.Printf("[node-scheduler] scheduler queue full; site %d will retry", job.value.SiteID)
			}
		}
	}
}

// revokeLegacyAgentsWithPendingForceStops is the compatibility safety net for
// Agents older than v1.9.65. They ignore the site-level ForceStop command, so
// retaining the tombstone alone cannot close an already admitted stream. The
// Agent gets a bounded self-update grace period; if it still reports an old or
// unknown version, removing its long-lived credential causes the existing
// revoked-token path to quiesce the entire legacy listener on its next
// control-plane request.
func (a *App) revokeLegacyAgentsWithPendingForceStops(now time.Time) error {
	if a == nil || a.db == nil || a.db.db == nil {
		return nil
	}
	rows, err := a.db.db.Query(`SELECT DISTINCT n.id,n.agent_version
		FROM control_nodes n
		JOIN agent_route_revocations r ON r.node_id=n.id
		WHERE n.agent_token_hash<>''
		  AND r.acked_at_ms<=0
		  AND r.created_at_ms>0
		  AND r.created_at_ms+?<=?`, legacyForceStopGrace.Milliseconds(), now.UnixMilli())
	if err != nil {
		return err
	}
	type candidate struct {
		id      int64
		version string
	}
	candidates := make([]candidate, 0)
	for rows.Next() {
		var value candidate
		if err := rows.Scan(&value.id, &value.version); err != nil {
			_ = rows.Close()
			return err
		}
		if !agentSupportsForceStop(value.version) {
			candidates = append(candidates, value)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, value := range candidates {
		result, err := tx.Exec(`UPDATE control_nodes SET agent_token_hash='',
			desired_config_hash='',desired_config_revision=0,config_dirty=1,updated_at_ms=?
			WHERE id=? AND agent_token_hash<>''`, now.UnixMilli(), value.id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed > 0 {
			log.Printf("[node-scheduler] revoked legacy Agent credential for node %d pending site force-stop (version=%q)", value.id, strings.TrimSpace(value.version))
		}
	}
	return tx.Commit()
}

func runSiteNodeScheduler(ctx context.Context, app *App) {
	if app == nil {
		return
	}
	app.reconcileSiteNodeScheduling(ctx)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			app.reconcileSiteNodeScheduling(ctx)
		}
	}
}

func siteNodeRevocationIDsTx(tx *sql.Tx, siteID int64, nodeIDs ...int64) ([]int64, error) {
	seen := make(map[int64]struct{})
	result := make([]int64, 0, len(nodeIDs)+2)
	for _, nodeID := range nodeIDs {
		if nodeID > 0 {
			if _, ok := seen[nodeID]; !ok {
				seen[nodeID] = struct{}{}
				result = append(result, nodeID)
			}
		}
	}
	rows, err := tx.Query("SELECT node_id FROM site_node_drains WHERE site_id=? UNION SELECT node_id FROM site_node_dns_graces WHERE site_id=? AND node_id>0", siteID, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID int64
		if err := rows.Scan(&nodeID); err != nil {
			return nil, err
		}
		if nodeID > 0 {
			if _, ok := seen[nodeID]; !ok {
				seen[nodeID] = struct{}{}
				result = append(result, nodeID)
			}
		}
	}
	return result, rows.Err()
}

func (a *App) removeSiteNodeSchedule(ctx context.Context, siteID int64) error {
	unlockSite := a.lockSiteSchedule(siteID)
	defer unlockSite()
	var exists int
	if err := a.db.db.QueryRow("SELECT COUNT(*) FROM site_node_schedules WHERE site_id=?", siteID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	value, err := a.db.siteNodeSchedule(siteID)
	if err != nil && !errors.Is(err, errNodeNotFound) {
		return err
	}
	if err != nil {
		return nil
	}
	// Freeze the local schedule before touching Cloudflare. Invalidate every
	// Agent that currently owns the site before clearing its node references;
	// otherwise the old Agent would not learn that the route was removed until
	// its periodic config poll.
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	revocationIDs, err := siteNodeRevocationIDsTx(tx, siteID, value.FixedNodeID, value.DesiredNodeID, value.AppliedNodeID)
	if err != nil {
		return err
	}
	for _, nodeID := range revocationIDs {
		if nodeID > 0 {
			if _, err := tx.Exec("INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms) VALUES(?,?,?,?)", nodeID, siteID, strings.ToLower(strings.TrimSpace(value.PublicHost)), time.Now().UnixMilli()); err != nil {
				return err
			}
		}
	}
	if err := markAgentConfigsDirtyForNodeIDsTx(tx, revocationIDs...); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=?", siteID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,dns_status='waiting',last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, time.Now().UnixMilli(), siteID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if value.cfRecordID != "" {
		cf, err := a.cloudflareForScheduling()
		if err != nil {
			_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET last_error=?,updated_at_ms=? WHERE site_id=?`, err.Error(), time.Now().UnixMilli(), siteID)
			return err
		}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, value); err != nil {
			_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=?`, err.Error(), time.Now().UnixMilli(), siteID)
			return err
		}
	}
	if err := a.deleteAdditionalSiteDNS(ctx, siteID); err != nil {
		_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=?`, err.Error(), time.Now().UnixMilli(), siteID)
		return err
	}
	// Keep the child row as the durable deletion handle until DeleteSite's
	// database transaction commits. This avoids the partial-commit window where
	// Cloudflare has been cleaned but a later site-row deletion fails.
	cleanupTx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer cleanupTx.Rollback()
	_, err = cleanupTx.Exec(`UPDATE site_node_schedules SET enabled=0,fixed_node_id=NULL,desired_node_id=NULL,
			applied_node_id=NULL,applied_node_port=0,cf_zone_id='',cf_record_id='',cf_record_type='',applied_address='',dns_status='disabled',last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, time.Now().UnixMilli(), siteID)
	if err != nil {
		return err
	}
	return a.db.commitControllerNodeAdmission(cleanupTx)
}

func (a *App) prepareNodeDeletion(ctx context.Context, nodeID int64) error {
	values, err := a.db.ListSiteNodeSchedules()
	if err != nil {
		return err
	}
	candidates := make([]SiteNodeSchedule, 0)
	for _, value := range values {
		if value.FixedNodeID != nodeID && value.DesiredNodeID != nodeID && value.AppliedNodeID != nodeID {
			// A drain-only row represents a retired generation that no longer
			// owns the site's current schedule. Deleting that old node must not
			// disable the site, clear the active assignment, or delete current
			// DNS on the replacement node. The node row deletion/foreign-key
			// cleanup is sufficient for the stale drain record itself.
			continue
		}
		candidates = append(candidates, value)
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].SiteID < candidates[j].SiteID })
	unlockSites := make([]func(), 0, len(candidates))
	for _, value := range candidates {
		unlockSites = append(unlockSites, a.lockSiteSchedule(value.SiteID))
	}
	defer func() {
		for i := len(unlockSites) - 1; i >= 0; i-- {
			unlockSites[i]()
		}
	}()
	// The first list is only a lock-acquisition hint. A site may have completed
	// a move while deletion waited for its lock; re-read every candidate under
	// that lock so its new node and DNS record remain untouched.
	appliedAffected := make([]SiteNodeSchedule, 0, len(candidates))
	referenceOnly := make([]SiteNodeSchedule, 0, len(candidates))
	for _, candidate := range candidates {
		current, currentErr := a.db.siteNodeSchedule(candidate.SiteID)
		if errors.Is(currentErr, errNodeNotFound) {
			continue
		}
		if currentErr != nil {
			return currentErr
		}
		if current.AppliedNodeID == nodeID {
			appliedAffected = append(appliedAffected, current)
		} else if current.FixedNodeID == nodeID || current.DesiredNodeID == nodeID {
			referenceOnly = append(referenceOnly, current)
		}
	}
	if len(appliedAffected) == 0 && len(referenceOnly) == 0 {
		return nil
	}
	// Sites that are currently served by a different healthy AppliedNodeID (or
	// have no live DNS on nodeID) must never have their live DNS deleted or
	// their serving node force-stopped when a non-applied candidate node is
	// removed. Clear only the stale reference to nodeID locally.
	if len(referenceOnly) > 0 {
		tx, err := a.db.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		nowMS := time.Now().UnixMilli()
		dirtyIDs := make([]int64, 0, len(referenceOnly)+1)
		dirtyIDs = append(dirtyIDs, nodeID)
		for _, value := range referenceOnly {
			if _, err := tx.Exec("INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms) VALUES(?,?,?,?)",
				nodeID, value.SiteID, strings.ToLower(strings.TrimSpace(value.PublicHost)), nowMS); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=? AND node_id=?", value.SiteID, nodeID); err != nil {
				return err
			}
			if value.AppliedNodeID > 0 {
				if _, err := tx.Exec(`UPDATE site_node_schedules SET
					mode=CASE WHEN fixed_node_id=? THEN 'global' ELSE mode END,
					fixed_node_id=CASE WHEN fixed_node_id=? THEN NULL ELSE fixed_node_id END,
					desired_node_id=CASE WHEN desired_node_id=? THEN applied_node_id ELSE desired_node_id END,
					config_hash=CASE WHEN desired_node_id=? THEN '' ELSE config_hash END,
					config_pending_since_ms=CASE WHEN desired_node_id=? THEN 0 ELSE config_pending_since_ms END,
					last_error='',schedule_revision=schedule_revision+1,updated_at_ms=?
					WHERE site_id=?`, nodeID, nodeID, nodeID, nodeID, nodeID, nowMS, value.SiteID); err != nil {
					return err
				}
				dirtyIDs = append(dirtyIDs, value.AppliedNodeID)
			} else if value.FixedNodeID == nodeID {
				if _, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,fixed_node_id=NULL,desired_node_id=NULL,
					dns_status='disabled',config_hash='',config_pending_since_ms=0,last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, nowMS, value.SiteID); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(`UPDATE site_node_schedules SET desired_node_id=NULL,
					dns_status='pending',config_hash='',config_pending_since_ms=0,last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, nowMS, value.SiteID); err != nil {
					return err
				}
			}
		}
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, dirtyIDs...); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if len(appliedAffected) == 0 {
		return nil
	}
	needsCloudflare := false
	for _, value := range appliedAffected {
		if strings.TrimSpace(value.cfRecordID) != "" {
			needsCloudflare = true
			break
		}
	}
	var cf *cloudflareClient
	if needsCloudflare {
		cf, err = a.cloudflareForScheduling()
		if err != nil {
			return err
		}
	}
	// Freeze schedules locally (enabled=0, waiting) before the remote Cloudflare
	// deletion phase, without force-stopping the serving Agent until DNS is
	// removed so a transient Cloudflare error does not blackhole live traffic.
	tx, err := a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, value := range appliedAffected {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,dns_status='waiting',last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, time.Now().UnixMilli(), value.SiteID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, value := range appliedAffected {
		if strings.TrimSpace(value.cfRecordID) == "" {
			continue
		}
		if err := deleteTrackedSiteDNSRemote(ctx, cf, value); err != nil {
			// Keep every row disabled and retain tracked IDs so a later delete
			// request can resume the remote phase idempotently.
			_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET enabled=0,dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=?`, err.Error(), time.Now().UnixMilli(), value.SiteID)
			return err
		}
	}
	for _, value := range appliedAffected {
		if err := a.deleteAdditionalSiteDNS(ctx, value.SiteID); err != nil {
			_, _ = a.db.db.Exec(`UPDATE site_node_schedules SET enabled=0,dns_status='waiting',last_error=?,updated_at_ms=? WHERE site_id=?`, err.Error(), time.Now().UnixMilli(), value.SiteID)
			return err
		}
	}
	tx, err = a.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	nowMS := time.Now().UnixMilli()
	for _, value := range appliedAffected {
		revocationIDs, revocationErr := siteNodeRevocationIDsTx(tx, value.SiteID, value.FixedNodeID, value.DesiredNodeID, value.AppliedNodeID)
		if revocationErr != nil {
			return revocationErr
		}
		for _, revokeNodeID := range revocationIDs {
			if revokeNodeID > 0 {
				if _, err := tx.Exec("INSERT OR IGNORE INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms) VALUES(?,?,?,?)", revokeNodeID, value.SiteID, strings.ToLower(strings.TrimSpace(value.PublicHost)), nowMS); err != nil {
					return err
				}
			}
		}
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, revocationIDs...); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE site_id=?", value.SiteID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,fixed_node_id=NULL,desired_node_id=NULL,
			applied_node_id=NULL,applied_node_port=0,cf_zone_id='',cf_record_id='',cf_record_type='',applied_address='',dns_status='disabled',last_error='',schedule_revision=schedule_revision+1,updated_at_ms=? WHERE site_id=?`, nowMS, value.SiteID); err != nil {
			return err
		}
	}
	return a.db.commitControllerNodeAdmission(tx)
}
