package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Scheduling eligibility is not the same as serving traffic: disabled nodes
// can still own applied routes during cleanup or serve an old DNS entry. Keep
// policy capability checks and application status on the same affected set.
// The placeholder is the current absolute time in milliseconds.
const clientAccessAffectedNodesSQL = `(n.enabled=1 OR EXISTS (
    SELECT 1 FROM site_node_schedules s JOIN sites site ON site.id=s.site_id
    WHERE site.enabled=1 AND (s.applied_node_id=n.id OR (s.enabled=1 AND s.desired_node_id=n.id)))
    OR EXISTS (SELECT 1 FROM site_node_dns_graces g JOIN sites site ON site.id=g.site_id
    WHERE site.enabled=1 AND g.node_id=n.id AND g.expires_at_ms>?))`

func normalizeClientAccessLookupMode(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		value = "strict"
	}
	if value != "strict" && value != "availability" {
		return "", errors.New("client_access_lookup_mode must be strict or availability")
	}
	return value, nil
}

// Relay exceptions use transport peers only. They do not recover end-user IPs.
func normalizeClientAccessRelayCIDRs(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > 4096 {
		return "", errors.New("client_access_relay_cidrs is too long")
	}
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
	if len(fields) > 32 {
		return "", errors.New("client_access_relay_cidrs supports at most 32 relay networks")
	}
	seen := make(map[string]bool)
	networks := make([]string, 0, len(fields))
	for _, field := range fields {
		value := strings.TrimSpace(field)
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			if address, addressErr := netip.ParseAddr(value); addressErr == nil {
				prefix = netip.PrefixFrom(address, address.BitLen())
				err = nil
			}
		}
		if err != nil || prefix.Bits() <= 0 || !validClientRelayAddress(prefix.Addr()) || !validClientRelayAddress(prefix.Masked().Addr()) {
			return "", errors.New("client_access_relay_cidrs must contain relay IP addresses or CIDR networks; default routes, mapped and special addresses are not allowed")
		}
		network := prefix.Masked().String()
		if !seen[network] {
			seen[network] = true
			networks = append(networks, network)
		}
	}
	if len(networks) == 0 {
		return "", errors.New("client_access_relay_cidrs must contain relay CIDRs")
	}
	sort.Strings(networks)
	return strings.Join(networks, ","), nil
}

func validClientRelayAddress(address netip.Addr) bool {
	return address.IsValid() && address.Zone() == "" && !address.Is4In6() && !address.IsUnspecified() && !address.IsMulticast() && !address.IsLoopback() && !address.IsLinkLocalUnicast() && !address.IsLinkLocalMulticast()
}

func clientAccessRequiresWideRelayRanges(settings SystemSettings) bool {
	for _, value := range strings.Split(settings.ClientAccessRelayCIDRs, ",") {
		prefix, err := netip.ParsePrefix(value)
		if err == nil && (prefix.Addr().Is4() && prefix.Bits() < 24 || prefix.Addr().Is6() && prefix.Bits() < 64) {
			return true
		}
	}
	return false
}

// Earlier policy-sync Agents reject these networks while validating the policy.
func agentSupportsClientAccessRelayRanges(version string) bool {
	if !agentSupportsClientAccessPolicySync(version) {
		return false
	}
	version = strings.SplitN(strings.TrimSpace(version), "+", 2)[0]
	major, minor, patch, _ := parseAgentVersion(version)
	if major != 1 || minor != 11 || patch != 21 {
		return true
	}
	_, pre, prerelease := strings.Cut(version, "-")
	if !prerelease {
		return true
	}
	build, err := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(pre, "pre"), "."))
	return err == nil && build >= 4
}

func clientAccessSettingsUpgradeMessage(settings SystemSettings) string {
	if clientAccessRequiresWideRelayRanges(settings) {
		return "configured relay networks require Agent v1.11.21-pre4 or newer; upgrade before saving or assigning routes"
	}
	return "configured country policy requires Agent v1.11.21-pre2 or newer; upgrade before saving or assigning routes"
}

func clientAccessPolicyHash(policy *AgentClientAccessPolicy) string {
	if policy == nil {
		return ""
	}
	canonical := *policy
	canonical.Hash = ""
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func agentSupportsClientAccessPolicySync(version string) bool {
	// Both capabilities shipped in the same Agent build. Share its parser so
	// deployed pre2 and pre.2+metadata spellings cannot disagree at assignment.
	return agentSupportsDNSGrace(version)
}

// Old Agents may apply the original strict policy but cannot enforce additions.
// Keep this predicate at assignment/config boundaries as well as settings save.
func agentSupportsClientAccessSettings(version string, settings SystemSettings) bool {
	// Policy-sync Agents validate all fields even when enforcement is disabled.
	if clientAccessRequiresWideRelayRanges(settings) && !agentSupportsClientAccessRelayRanges(version) {
		return false
	}
	if !settings.ClientAccessEnabled {
		return true
	}
	if !agentSupportsClientAccess(version) {
		return false
	}
	return (settings.ClientAccessLookupMode != "availability" && settings.ClientAccessRelayCIDRs == "") || agentSupportsClientAccessPolicySync(version)
}

func requireClientAccessPolicySettingsTx(tx *sql.Tx, version string) error {
	var settings SystemSettings
	if err := tx.QueryRow(`SELECT client_access_enabled,client_access_lookup_mode,client_access_relay_cidrs FROM system_settings WHERE id=1`).Scan(&settings.ClientAccessEnabled, &settings.ClientAccessLookupMode, &settings.ClientAccessRelayCIDRs); err != nil {
		return err
	}
	if settings.ClientAccessEnabled && !agentSupportsClientAccess(version) {
		return errors.New(clientAccessAgentUpgradeMessage())
	}
	if !agentSupportsClientAccessSettings(version, settings) {
		return errors.New(clientAccessSettingsUpgradeMessage(settings))
	}
	return nil
}

// The caller persists settings and publishes the snapshot while serializing the
// complete save. The revision is server assigned and never taken from the UI.
func prepareClientAccessPolicySaveTx(tx *sql.Tx, settings *SystemSettings) error {
	var enabled, allowUnknown bool
	var countries, lookupMode, relayCIDRs string
	var revision int64
	if err := tx.QueryRow(`SELECT client_access_enabled,client_access_allowed_countries,client_access_allow_unknown,client_access_lookup_mode,client_access_relay_cidrs,client_access_revision FROM system_settings WHERE id=1`).Scan(&enabled, &countries, &allowUnknown, &lookupMode, &relayCIDRs, &revision); err != nil {
		return err
	}
	if revision < 1 {
		revision = 1
	}
	changed := enabled != settings.ClientAccessEnabled || countries != settings.ClientAccessAllowedCountries || allowUnknown != settings.ClientAccessAllowUnknown || lookupMode != settings.ClientAccessLookupMode || relayCIDRs != settings.ClientAccessRelayCIDRs
	if changed {
		if revision == math.MaxInt64 {
			return errors.New("country policy revision exhausted")
		}
		revision++
	}
	settings.ClientAccessRevision = revision
	if clientAccessRequiresWideRelayRanges(*settings) || settings.ClientAccessEnabled && (settings.ClientAccessLookupMode == "availability" || settings.ClientAccessRelayCIDRs != "") {
		rows, err := tx.Query(`SELECT agent_version FROM control_nodes n WHERE `+clientAccessAffectedNodesSQL, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var version string
			if err := rows.Scan(&version); err != nil {
				return err
			}
			if !agentSupportsClientAccessSettings(version, *settings) {
				return errors.New(clientAccessSettingsUpgradeMessage(*settings))
			}
		}
		return rows.Err()
	}
	return nil
}

func ensureClientAccessPolicySyncSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS client_access_agent_state (
        node_id INTEGER PRIMARY KEY REFERENCES control_nodes(id) ON DELETE CASCADE,
        applied_revision BIGINT NOT NULL DEFAULT 0,
        applied_hash TEXT NOT NULL DEFAULT '',
        attempted_revision BIGINT NOT NULL DEFAULT 0,
        apply_error TEXT NOT NULL DEFAULT '',
        reported_at_ms BIGINT NOT NULL DEFAULT 0,
        report_session_id TEXT NOT NULL DEFAULT ''
    )`)
	return err
}

// Called inside the authenticated, fenced report transaction. Delayed reports
// cannot regress state; stale revisions never acknowledge a newer policy.
func recordClientAccessPolicyAckTx(tx *sql.Tx, nodeID int64, report NodeReport, now time.Time, delayed bool) error {
	if delayed || !agentSupportsClientAccessPolicySync(report.AgentVersion) {
		return nil
	}
	if report.ClientAccessRevision < 0 || report.ClientAccessAttemptedRevision < 0 || len(report.ClientAccessHash) > 64 || len(report.ClientAccessError) > maxAgentStatusErrorLength {
		return errors.New("invalid country policy acknowledgement")
	}
	if report.ClientAccessRevision > 0 && (len(report.ClientAccessHash) != 64 || !isHexString(report.ClientAccessHash)) {
		return errors.New("invalid country policy acknowledgement hash")
	}
	_, err := tx.Exec(`INSERT INTO client_access_agent_state(node_id,applied_revision,applied_hash,attempted_revision,apply_error,reported_at_ms,report_session_id) VALUES(?,?,?,?,?,?,?)
        ON CONFLICT(node_id) DO UPDATE SET applied_revision=excluded.applied_revision,applied_hash=excluded.applied_hash,attempted_revision=excluded.attempted_revision,apply_error=excluded.apply_error,reported_at_ms=excluded.reported_at_ms,report_session_id=excluded.report_session_id
        WHERE excluded.report_session_id<>client_access_agent_state.report_session_id OR (excluded.applied_revision>=client_access_agent_state.applied_revision AND excluded.attempted_revision>=client_access_agent_state.attempted_revision)`,
		nodeID, report.ClientAccessRevision, report.ClientAccessHash, report.ClientAccessAttemptedRevision, strings.TrimSpace(report.ClientAccessError), now.UnixMilli(), strings.TrimSpace(report.ReportSessionID))
	return err
}

func (d *DB) clientAccessPolicyNeedsRefresh(report NodeReport) bool {
	if d == nil || !agentSupportsClientAccessPolicySync(report.AgentVersion) {
		return false
	}
	policy := newAgentClientAccessPolicy(d.currentSystemSettings())
	return report.ClientAccessRevision != policy.Revision || report.ClientAccessHash != policy.Hash || report.ClientAccessError != ""
}

type clientAccessNodeStatus struct {
	NodeID          int64  `json:"node_id"`
	Name            string `json:"name"`
	Status          string `json:"status"`
	AppliedRevision int64  `json:"applied_revision"`
	AppliedHash     string `json:"applied_hash"`
	Error           string `json:"error,omitempty"`
	ReportedAtMS    int64  `json:"reported_at_ms"`
}

type clientAccessStatus struct {
	Revision     int64                    `json:"revision"`
	Hash         string                   `json:"hash"`
	Nodes        []clientAccessNodeStatus `json:"nodes"`
	PendingCount int                      `json:"pending_count"`
	AppliedCount int                      `json:"applied_count"`
}

func (d *DB) clientAccessStatus(now time.Time) (clientAccessStatus, error) {
	policy := newAgentClientAccessPolicy(d.currentSystemSettings())
	result := clientAccessStatus{Revision: policy.Revision, Hash: policy.Hash, Nodes: []clientAccessNodeStatus{}}
	rows, err := d.db.Query(`SELECT n.id,n.name,n.agent_version,n.last_seen_at_ms,n.active_agent_session_id,COALESCE(p.applied_revision,0),COALESCE(p.applied_hash,''),COALESCE(p.attempted_revision,0),COALESCE(p.apply_error,''),COALESCE(p.reported_at_ms,0),COALESCE(p.report_session_id,'')
        FROM control_nodes n LEFT JOIN client_access_agent_state p ON p.node_id=n.id WHERE `+clientAccessAffectedNodesSQL+` ORDER BY n.id`, now.UnixMilli())
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item clientAccessNodeStatus
		var version, activeSession, ackSession string
		var seenAt, attempted int64
		if err := rows.Scan(&item.NodeID, &item.Name, &version, &seenAt, &activeSession, &item.AppliedRevision, &item.AppliedHash, &attempted, &item.Error, &item.ReportedAtMS, &ackSession); err != nil {
			return result, err
		}
		item.Status = "pending"
		switch {
		case seenAt <= 0 || now.UnixMilli()-seenAt > nodeOnlineWindow.Milliseconds():
			item.Status = "offline"
		case !agentSupportsClientAccessPolicySync(version):
			item.Status = "unsupported"
		case activeSession != "" && activeSession != ackSession:
			item.Status = "pending"
		case attempted == policy.Revision && item.Error != "":
			item.Status = "error"
		case item.AppliedRevision == policy.Revision && item.AppliedHash == policy.Hash:
			item.Status = "applied"
			result.AppliedCount++
		}
		if item.Status != "applied" {
			result.PendingCount++
		}
		if item.Status != "error" {
			item.Error = ""
		}
		result.Nodes = append(result.Nodes, item)
	}
	return result, rows.Err()
}

func (a *App) handleClientAccessStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	status, err := a.db.clientAccessStatus(time.Now())
	if err != nil {
		a.jsonErr(w, http.StatusServiceUnavailable, "country policy status temporarily unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.jsonOK(w, status)
}

func (runtime *edgeAgentRuntime) recordClientAccessAppliedLocked(policy *AgentClientAccessPolicy) {
	runtime.clientAccessRevision, runtime.clientAccessAttemptedRevision, runtime.clientAccessHash, runtime.clientAccessError = 0, 0, "", ""
	if policy != nil {
		runtime.clientAccessRevision, runtime.clientAccessAttemptedRevision, runtime.clientAccessHash = policy.Revision, policy.Revision, policy.Hash
	}
}

func clientAccessPolicyTransitionError(currentRevision int64, currentHash string, policy *AgentClientAccessPolicy) error {
	if policy == nil || policy.Revision <= 0 {
		if currentRevision > 0 {
			return errors.New("missing Agent client access policy revision")
		}
		return nil
	}
	if currentRevision > policy.Revision {
		return errors.New("stale Agent client access policy")
	}
	if currentRevision == policy.Revision && currentHash != "" && currentHash != policy.Hash {
		return errors.New("conflicting Agent client access policy")
	}
	return nil
}

func (runtime *edgeAgentRuntime) syncClientAccessPolicy(policy *AgentClientAccessPolicy) {
	if runtime == nil {
		return
	}
	runtime.lifecycleMu.Lock()
	defer runtime.lifecycleMu.Unlock()
	runtime.mu.RLock()
	bundle := runtime.bundle
	currentRevision, currentHash := runtime.clientAccessRevision, runtime.clientAccessHash
	runtime.mu.RUnlock()
	if bundle == nil || bundle.database == nil {
		return
	}
	err := clientAccessPolicyTransitionError(currentRevision, currentHash, policy)
	if err == nil {
		err = applyAgentClientAccessPolicy(bundle.database, policy)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if err != nil {
		runtime.clientAccessError = agentStatusError(err)
		if policy != nil {
			runtime.clientAccessAttemptedRevision = policy.Revision
		}
		return
	}
	runtime.recordClientAccessAppliedLocked(policy)
}

// A notification channel is shared by all authenticated waiters. Closing it
// wakes every online Agent without one goroutine or queue per saved revision.
type clientPolicyWatchHub struct {
	mu      sync.Mutex
	changed chan struct{}
	active  map[int64]bool
}

func (a *App) notifyClientAccessPolicyChanged() {
	a.clientPolicyWatch.mu.Lock()
	defer a.clientPolicyWatch.mu.Unlock()
	if a.clientPolicyWatch.changed != nil {
		close(a.clientPolicyWatch.changed)
	}
	a.clientPolicyWatch.changed = make(chan struct{})
}

func (a *App) handleAgentClientAccessWatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	identity, err := agentNodeIdentityForRequest(a, r)
	if err != nil {
		writeAgentAuthenticationError(a, w, r, err)
		return
	}
	session, err := requestedAgentSession(r)
	if err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid agent session")
		return
	}
	node := identity.Node
	if session.ID == "" || session.ID != node.activeAgentSessionID || session.Epoch != node.agentSessionEpoch {
		w.Header().Set("X-Meridian-Agent-State", "stale")
		a.jsonErr(w, http.StatusConflict, "stale agent session")
		return
	}
	revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
	if err != nil || revision < 0 {
		a.jsonErr(w, http.StatusBadRequest, "invalid country policy revision")
		return
	}
	hub := &a.clientPolicyWatch
	hub.mu.Lock()
	if hub.active == nil {
		hub.active = make(map[int64]bool)
	}
	if hub.active[node.ID] {
		hub.mu.Unlock()
		a.jsonErr(w, http.StatusTooManyRequests, "country policy watcher already connected")
		return
	}
	hub.active[node.ID] = true
	if hub.changed == nil {
		hub.changed = make(chan struct{})
	}
	changed := hub.changed
	hub.mu.Unlock()
	defer func() { hub.mu.Lock(); delete(hub.active, node.ID); hub.mu.Unlock() }()
	current := newAgentClientAccessPolicy(a.db.currentSystemSettings())
	if current.Revision == revision {
		timer := time.NewTimer(25 * time.Second)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-timer.C:
		}
	}
	// Authenticate again after the wait: replacing/revoking an Agent while a
	// request is pending must not disclose the newly saved policy identity.
	fresh, freshErr := a.db.nodeByAgentToken(identity.Token, time.Now())
	if freshErr != nil {
		writeAgentAuthenticationError(a, w, r, freshErr)
		return
	}
	if fresh.activeAgentSessionID != session.ID || fresh.agentSessionEpoch != session.Epoch {
		w.Header().Set("X-Meridian-Agent-State", "stale")
		a.jsonErr(w, http.StatusConflict, "stale agent session")
		return
	}
	current = newAgentClientAccessPolicy(a.db.currentSystemSettings())
	w.Header().Set("Cache-Control", "no-store")
	a.jsonOK(w, map[string]any{"revision": current.Revision, "hash": current.Hash, "changed": current.Revision != revision})
}

// Long polling is only a wake-up signal. The Agent still fetches and validates
// the full authenticated configuration, then independently ACKs application.
func edgeClientAccessWatchLoop(ctx context.Context, client *http.Client, controller, token, sessionID string, epoch int64, runtime *edgeAgentRuntime, wake chan<- struct{}) {
	headers := http.Header{agentSessionHeader: []string{sessionID}, agentEpochHeader: []string{strconv.FormatInt(epoch, 10)}, agentVersionHeader: []string{appVersion}}
	errBackoff := time.Duration(0)
	lastWatchRevision := int64(-1)
	notifiedRevision := int64(0)
	sleepCtx := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}
	for ctx.Err() == nil {
		if runtime.isQuiesced() {
			if !sleepCtx(2 * time.Second) {
				return
			}
			continue
		}
		runtime.mu.RLock()
		revision := runtime.clientAccessRevision
		attempted := runtime.clientAccessAttemptedRevision
		applyErr := runtime.clientAccessError
		runtime.mu.RUnlock()
		watchRevision := revision
		if attempted > watchRevision && applyErr != "" {
			// When a revision already failed to apply, watch for a newer
			// revision rather than triggering a 1s tight-loop wake storm; the
			// 15s/60s config refresh path handles retrying the failed revision.
			watchRevision = attempted
		}
		if watchRevision != lastWatchRevision {
			lastWatchRevision = watchRevision
			if watchRevision > notifiedRevision {
				notifiedRevision = watchRevision
			}
		}
		queryRevision := watchRevision
		if notifiedRevision > queryRevision {
			// Once we already woke the config loop for a pending revision,
			// long-poll for revisions newer than it so a failing runtime.apply()
			// does not turn into a 1/sec config-fetch & full-report storm.
			queryRevision = notifiedRevision
		}
		var response struct {
			Revision int64 `json:"revision"`
			Changed  bool  `json:"changed"`
		}
		requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := edgeAPIRequestWithHeaders(requestCtx, client, http.MethodGet, controller+"/api/agent/client-access/watch?revision="+strconv.FormatInt(queryRevision, 10), token, nil, &response, headers)
		cancel()
		if err != nil {
			if isEdgeAgentRevoked(err) {
				return
			}
			if errBackoff < 2*time.Second {
				errBackoff = 2 * time.Second
			} else {
				errBackoff = min(errBackoff*2, 30*time.Second)
			}
			if !sleepCtx(errBackoff) {
				return
			}
			continue
		}
		errBackoff = 0
		if response.Changed || response.Revision != queryRevision {
			if response.Revision > notifiedRevision {
				notifiedRevision = response.Revision
			}
			select {
			case wake <- struct{}{}:
			default:
			}
			if !sleepCtx(time.Second) {
				return
			}
		}
	}
}
