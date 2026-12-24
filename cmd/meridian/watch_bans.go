package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	watchBanMaxUserNameBytes = 128
	watchBanMaxHostBytes     = 255
	watchBanMaxReasonBytes   = 256
	watchBanMaxLinkedIDs     = 128
	watchBanMaxRules         = 2048
	watchBanAuthPeekLimit    = 64 << 10
)

var watchBanLinkSem = make(chan struct{}, 2)

type WatchBanEntry struct {
	ID                int64    `json:"id"`
	UserName          string   `json:"user_name"`
	BackendHost       string   `json:"backend_host"`
	SiteID            int64    `json:"site_id,omitempty"`
	SiteName          string   `json:"site_name,omitempty"`
	Reason            string   `json:"reason"`
	DeviceIDs         []string `json:"device_ids"`
	LinkedDeviceCount int      `json:"linked_device_count"`
	LinkedTokenCount  int      `json:"linked_token_count"`
	LinkedUserIDCount int      `json:"linked_user_id_count"`
	CreatedAtMS       int64    `json:"created_at_ms"`
	UpdatedAtMS       int64    `json:"updated_at_ms"`
}

type WatchBanCreateRequest struct {
	SessionID   int64  `json:"session_id,omitempty"`
	UserName    string `json:"user_name,omitempty"`
	BackendHost string `json:"backend_host,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type AgentWatchBanRule struct {
	UserNameNorm string   `json:"user_name_norm"`
	BackendHost  string   `json:"backend_host"`
	UserIDs      []string `json:"user_ids,omitempty"`
	DeviceIDs    []string `json:"device_ids,omitempty"`
	TokenHashes  []string `json:"token_hashes,omitempty"`
}

type AgentWatchBanPolicy struct {
	Version  int                 `json:"version"`
	Revision int64               `json:"revision"`
	TokenKey string              `json:"token_key,omitempty"`
	Hash     string              `json:"hash,omitempty"`
	Rules    []AgentWatchBanRule `json:"rules,omitempty"`
}

type watchBanRuleIndex struct {
	banID        int64
	userNameNorm string
	backendHost  string
	userIDs      map[string]struct{}
	deviceIDs    map[string]struct{}
	tokenHashes  map[string]struct{}
}

type watchBanHostBucket struct {
	byUserName  map[string]*watchBanRuleIndex
	byUserID    map[string]*watchBanRuleIndex
	byDeviceID  map[string]*watchBanRuleIndex
	byTokenHash map[string]*watchBanRuleIndex
}

type watchBanSnapshot struct {
	revision    int64
	tokenKey    []byte
	tokenKeyHex string
	hash        string
	byHost      map[string]*watchBanHostBucket
	rules       []AgentWatchBanRule
}

type WatchHistoryStatsFilter struct {
	Period string
	SiteID int64
	Query  string
}

type WatchHistoryStatsSummary struct {
	TotalUsers          int   `json:"total_users"`
	TotalPlays          int   `json:"total_plays"`
	TotalWatchedSeconds int64 `json:"total_watched_seconds"`
	ActiveSessions      int   `json:"active_sessions"`
	ActiveBans          int   `json:"active_bans"`
}

type WatchHistoryUserStat struct {
	UserName         string   `json:"user_name"`
	CanBan           bool     `json:"can_ban"`
	PlayCount        int      `json:"play_count"`
	UniqueMediaCount int      `json:"unique_media_count"`
	WatchedSeconds   int64    `json:"watched_seconds"`
	ActiveCount      int      `json:"active_count"`
	DeviceCount      int      `json:"device_count"`
	LastSeenAtMS     int64    `json:"last_seen_at_ms"`
	BackendHosts     []string `json:"backend_hosts"`
	BannedHosts      []string `json:"banned_hosts"`
	SiteNames        []string `json:"site_names"`
}

type WatchHistoryStatsResponse struct {
	Period  string                   `json:"period"`
	FromMS  int64                    `json:"from_ms"`
	Summary WatchHistoryStatsSummary `json:"summary"`
	Users   []WatchHistoryUserStat   `json:"users"`
}

type WatchBanUserCandidate struct {
	UserName     string   `json:"user_name"`
	BackendHosts []string `json:"backend_hosts"`
	LastSeenAtMS int64    `json:"last_seen_at_ms"`
}

type WatchBanHostCandidate struct {
	Host      string   `json:"host"`
	SiteNames []string `json:"site_names"`
}

type WatchBanCandidates struct {
	Users        []WatchBanUserCandidate `json:"users"`
	BackendHosts []WatchBanHostCandidate `json:"backend_hosts"`
}

func ensureWatchBanSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
	CREATE TABLE IF NOT EXISTS watch_bans (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name TEXT NOT NULL,
		user_name_norm TEXT NOT NULL,
		backend_host TEXT NOT NULL,
		user_ids_json TEXT NOT NULL DEFAULT '[]',
		device_ids_json TEXT NOT NULL DEFAULT '[]',
		token_hashes_json TEXT NOT NULL DEFAULT '[]',
		site_id INTEGER NOT NULL DEFAULT 0,
		site_name TEXT NOT NULL DEFAULT '',
		reason TEXT NOT NULL DEFAULT '',
		created_at_ms INTEGER NOT NULL,
		updated_at_ms INTEGER NOT NULL,
		UNIQUE(user_name_norm, backend_host)
	);
	CREATE INDEX IF NOT EXISTS idx_watch_bans_host ON watch_bans(backend_host);
	CREATE TABLE IF NOT EXISTS watch_ban_secrets (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		token_key_ciphertext TEXT NOT NULL DEFAULT ''
	);
	`)
	if err != nil {
		return err
	}
	return ensureWatchSessionWatchedMSColumn(ctx, conn)
}

func ensureWatchSessionWatchedMSColumn(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(watch_sessions)`)
	if err != nil {
		return err
	}
	hasWatchedMS := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr == nil && name == "watched_ms" {
			hasWatchedMS = true
		}
	}
	_ = rows.Close()
	if hasWatchedMS {
		return nil
	}
	_, err = conn.ExecContext(ctx, `ALTER TABLE watch_sessions ADD COLUMN watched_ms INTEGER NOT NULL DEFAULT 0`)
	return err
}

func normalizeWatchBanUserName(value string) (display string, norm string) {
	cleaned := sanitizeEmbyUserName(value)
	if cleaned == "" {
		return "", ""
	}
	if len(cleaned) > watchBanMaxUserNameBytes {
		cleaned = strings.TrimSpace(cleaned[:watchBanMaxUserNameBytes])
	}
	return cleaned, strings.ToLower(cleaned)
}

func normalizeWatchBanBackendHost(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 2048 || strings.ContainsAny(value, "\r\n\t ") {
		return ""
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}
		value = parsed.Hostname()
	} else {
		if idx := strings.IndexAny(value, "/?#"); idx >= 0 {
			value = value[:idx]
		}
		if host, _, err := net.SplitHostPort(value); err == nil {
			value = host
		} else {
			value = strings.TrimPrefix(strings.TrimSuffix(value, "]"), "[")
		}
	}
	value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	if value == "" || len(value) > watchBanMaxHostBytes {
		return ""
	}
	if strings.ContainsAny(value, "/\\?#@\"'<> \t\r\n") {
		return ""
	}
	if addr, err := netip.ParseAddr(value); err == nil {
		if addr.Zone() != "" {
			return ""
		}
		value = addr.Unmap().String()
	} else if strings.Contains(value, "%") {
		return ""
	}
	return value
}

func watchBanHostFromURL(target *url.URL) string {
	if target == nil {
		return ""
	}
	return normalizeWatchBanBackendHost(target.Hostname())
}

// controllerWatchBanTokenKey derives the default 32-byte HMAC key from the
// Controller's jwtSecret so watch-ban token digests are keyed without ever
// sharing jwtSecret directly with Edge Agents.
func controllerWatchBanTokenKey() []byte {
	mac := hmac.New(sha256.New, jwtSecret)
	_, _ = mac.Write([]byte("meridian-watch-ban-token-key-v1"))
	return mac.Sum(nil)
}

// watchBanTokenKey returns the persistent 32-byte HMAC key for watch-ban token
// digests. It loads and decrypts the persisted key from watch_ban_secrets (if
// present), or initializes and stores controllerWatchBanTokenKey() encrypted
// under jwtSecret so future JWT_SECRET rotations on backup restore preserve
// 100% of watch_bans.token_hashes_json even after watch_sessions are pruned.
func (d *DB) watchBanTokenKey() []byte {
	if d == nil || d.db == nil || d.edgeEphemeral {
		return controllerWatchBanTokenKey()
	}
	if snap := d.watchBans.Load(); snap != nil && len(snap.tokenKey) == sha256.Size {
		keyCopy := make([]byte, len(snap.tokenKey))
		copy(keyCopy, snap.tokenKey)
		return keyCopy
	}
	return d.loadOrInitWatchBanTokenKey()
}

func (d *DB) loadOrInitWatchBanTokenKey() []byte {
	return d.loadWatchBanTokenKey(false)
}

func (d *DB) loadWatchBanTokenKey(persistIfMissing bool) []byte {
	if d == nil || d.db == nil || d.edgeEphemeral {
		return controllerWatchBanTokenKey()
	}
	var ciphertext string
	err := d.db.QueryRow(`SELECT token_key_ciphertext FROM watch_ban_secrets WHERE id=1`).Scan(&ciphertext)
	trimmedCipher := strings.TrimSpace(ciphertext)
	if err == nil && trimmedCipher != "" {
		if plainHex, decErr := decryptWatchHistoryToken(trimmedCipher); decErr == nil {
			if decoded, _ := decodeWatchBanTokenKey(plainHex); len(decoded) == sha256.Size {
				return decoded
			}
		}
		// If no watch_bans carry token hashes and the stored ciphertext cannot
		// be decrypted under the current JWT secret (e.g. stale residue from an
		// earlier ephemeral secret), clear it so backups/restores remain clean.
		if !persistIfMissing {
			_, _ = d.db.Exec(`DELETE FROM watch_ban_secrets WHERE id=1`)
		}
	}
	derived := controllerWatchBanTokenKey()
	if persistIfMissing && !jwtSecretEphemeral {
		d.persistWatchBanTokenKey(d.db, derived)
	}
	return derived
}

func (d *DB) persistWatchBanTokenKey(execer interface {
	Exec(string, ...any) (sql.Result, error)
}, key []byte) {
	if execer == nil || jwtSecretEphemeral || len(key) != sha256.Size {
		return
	}
	if ct, encErr := encryptWatchHistoryToken(hex.EncodeToString(key)); encErr == nil && ct != "" {
		_, _ = execer.Exec(`INSERT INTO watch_ban_secrets (id, token_key_ciphertext) VALUES (1, ?)
			ON CONFLICT(id) DO UPDATE SET token_key_ciphertext=excluded.token_key_ciphertext
			WHERE TRIM(watch_ban_secrets.token_key_ciphertext)=''`, ct)
	}
}

func decodeWatchBanTokenKey(raw string) ([]byte, string) {
	normalized := normalizeWatchBanTokenHash(raw)
	if normalized == "" {
		return nil, ""
	}
	decoded, err := hex.DecodeString(normalized)
	if err != nil || len(decoded) != sha256.Size {
		return nil, ""
	}
	return decoded, normalized
}

// watchBanTokenHashWithKey computes a keyed HMAC-SHA256 digest of an
// Emby/Jellyfin access token so Controller and Edge Agents produce identical
// digests without storing raw tokens or exposing the Controller's JWT secret.
func watchBanTokenHashWithKey(key []byte, token string) string {
	token = strings.TrimSpace(token)
	if len(key) == 0 || token == "" || len(token) > watchHistoryMaxTokenBytes || strings.ContainsAny(token, "\r\n") {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("meridian-watch-ban-token-v1\x00"))
	_, _ = mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

func normalizeWatchBanStringList(values []string, maxBytes int, normalize func(string) string) []string {
	if len(values) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		item := strings.TrimSpace(raw)
		if normalize != nil {
			item = normalize(item)
		}
		if item == "" || (maxBytes > 0 && len(item) > maxBytes) {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
		if len(out) >= watchBanMaxLinkedIDs {
			break
		}
	}
	sort.Strings(out)
	return out
}

func decodeWatchBanStringJSON(raw string, maxBytes int, normalize func(string) string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return []string{}
	}
	return normalizeWatchBanStringList(items, maxBytes, normalize)
}

func encodeWatchBanStringJSON(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func normalizeWatchBanDeviceID(value string) string {
	return requestLogSafeText(value, watchHistoryMaxIdentityBytes)
}

func normalizeWatchBanTokenHash(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 64 || !isHexString(value) {
		return ""
	}
	return value
}

func computeWatchBanPolicyHash(policy *AgentWatchBanPolicy) string {
	if policy == nil {
		return ""
	}
	canonical := AgentWatchBanPolicy{
		Version:  policy.Version,
		Revision: policy.Revision,
		TokenKey: policy.TokenKey,
		Rules:    policy.Rules,
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func buildWatchBanSnapshot(revision int64, tokenKey []byte, rules []AgentWatchBanRule, banIDs []int64) *watchBanSnapshot {
	if revision < 0 {
		revision = 0
	}
	var keyCopy []byte
	var keyHex string
	if len(tokenKey) == sha256.Size {
		keyCopy = append([]byte(nil), tokenKey...)
		keyHex = hex.EncodeToString(keyCopy)
	}
	cleanRules := make([]AgentWatchBanRule, 0, len(rules))
	byHost := make(map[string]*watchBanHostBucket)
	for i, raw := range rules {
		_, userNorm := normalizeWatchBanUserName(raw.UserNameNorm)
		host := normalizeWatchBanBackendHost(raw.BackendHost)
		if userNorm == "" || host == "" {
			continue
		}
		userIDs := normalizeWatchBanStringList(raw.UserIDs, watchHistoryMaxIdentityBytes, normalizeEmbyUserID)
		deviceIDs := normalizeWatchBanStringList(raw.DeviceIDs, watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID)
		tokenHashes := normalizeWatchBanStringList(raw.TokenHashes, 64, normalizeWatchBanTokenHash)
		rule := AgentWatchBanRule{
			UserNameNorm: userNorm,
			BackendHost:  host,
			UserIDs:      userIDs,
			DeviceIDs:    deviceIDs,
			TokenHashes:  tokenHashes,
		}
		cleanRules = append(cleanRules, rule)

		bucket := byHost[host]
		if bucket == nil {
			bucket = &watchBanHostBucket{
				byUserName:  make(map[string]*watchBanRuleIndex),
				byUserID:    make(map[string]*watchBanRuleIndex),
				byDeviceID:  make(map[string]*watchBanRuleIndex),
				byTokenHash: make(map[string]*watchBanRuleIndex),
			}
			byHost[host] = bucket
		}
		var banID int64
		if i < len(banIDs) {
			banID = banIDs[i]
		}
		idx := &watchBanRuleIndex{
			banID:        banID,
			userNameNorm: userNorm,
			backendHost:  host,
			userIDs:      make(map[string]struct{}, len(userIDs)),
			deviceIDs:    make(map[string]struct{}, len(deviceIDs)),
			tokenHashes:  make(map[string]struct{}, len(tokenHashes)),
		}
		bucket.byUserName[userNorm] = idx
		for _, id := range userIDs {
			idx.userIDs[id] = struct{}{}
			bucket.byUserID[id] = idx
		}
		for _, dev := range deviceIDs {
			idx.deviceIDs[dev] = struct{}{}
			bucket.byDeviceID[dev] = idx
		}
		for _, tok := range tokenHashes {
			idx.tokenHashes[tok] = struct{}{}
			bucket.byTokenHash[tok] = idx
		}
		if len(cleanRules) >= watchBanMaxRules {
			break
		}
	}
	sort.Slice(cleanRules, func(i, j int) bool {
		if cleanRules[i].BackendHost != cleanRules[j].BackendHost {
			return cleanRules[i].BackendHost < cleanRules[j].BackendHost
		}
		return cleanRules[i].UserNameNorm < cleanRules[j].UserNameNorm
	})
	policy := &AgentWatchBanPolicy{
		Version:  1,
		Revision: revision,
		TokenKey: keyHex,
		Rules:    cleanRules,
	}
	return &watchBanSnapshot{
		revision:    revision,
		tokenKey:    keyCopy,
		tokenKeyHex: keyHex,
		hash:        computeWatchBanPolicyHash(policy),
		byHost:      byHost,
		rules:       cleanRules,
	}
}

func (d *DB) loadWatchBanCache() error {
	if d == nil || d.db == nil || d.edgeEphemeral {
		return nil
	}
	d.watchBanMu.Lock()
	defer d.watchBanMu.Unlock()
	return d.reloadWatchBanSnapshotLocked(false)
}

func (d *DB) reloadWatchBanSnapshotLocked(bumpRevision bool) error {
	if d == nil || d.db == nil {
		return nil
	}
	rows, err := d.db.Query(`SELECT id, user_name_norm, backend_host, user_ids_json, device_ids_json, token_hashes_json
		FROM watch_bans ORDER BY backend_host ASC, user_name_norm ASC LIMIT ?`, watchBanMaxRules)
	if err != nil {
		return err
	}
	defer rows.Close()
	rules := make([]AgentWatchBanRule, 0)
	banIDs := make([]int64, 0)
	hasAnyTokenHashes := false
	for rows.Next() {
		var id int64
		var userNorm, host, userIDsJSON, deviceIDsJSON, tokenHashesJSON string
		if err := rows.Scan(&id, &userNorm, &host, &userIDsJSON, &deviceIDsJSON, &tokenHashesJSON); err != nil {
			return err
		}
		tokenHashes := decodeWatchBanStringJSON(tokenHashesJSON, 64, normalizeWatchBanTokenHash)
		if len(tokenHashes) > 0 {
			hasAnyTokenHashes = true
		}
		rules = append(rules, AgentWatchBanRule{
			UserNameNorm: userNorm,
			BackendHost:  host,
			UserIDs:      decodeWatchBanStringJSON(userIDsJSON, watchHistoryMaxIdentityBytes, normalizeEmbyUserID),
			DeviceIDs:    decodeWatchBanStringJSON(deviceIDsJSON, watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID),
			TokenHashes:  tokenHashes,
		})
		banIDs = append(banIDs, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Close the rows cursor before querying/initializing watch_ban_secrets on
	// SQLite's single-connection pool.
	_ = rows.Close()
	rev := d.watchBanRevision.Load()
	if rev <= 0 {
		rev = 1
	}
	if bumpRevision {
		rev++
	}
	d.watchBanRevision.Store(rev)
	d.watchBans.Store(buildWatchBanSnapshot(rev, d.loadWatchBanTokenKey(hasAnyTokenHashes), rules, banIDs))
	return nil
}

func (d *DB) currentAgentWatchBanPolicy() *AgentWatchBanPolicy {
	if d == nil {
		return nil
	}
	snap := d.watchBans.Load()
	if snap == nil {
		var keyHex string
		if !d.edgeEphemeral {
			// Stay strictly DB-free when called without a loaded snapshot so
			// callers holding a SQLite transaction can never deadlock the
			// single-connection pool.
			keyHex = hex.EncodeToString(controllerWatchBanTokenKey())
		}
		policy := &AgentWatchBanPolicy{Version: 1, Revision: 1, TokenKey: keyHex}
		policy.Hash = computeWatchBanPolicyHash(policy)
		return policy
	}
	rulesCopy := make([]AgentWatchBanRule, len(snap.rules))
	copy(rulesCopy, snap.rules)
	return &AgentWatchBanPolicy{
		Version:  1,
		Revision: snap.revision,
		TokenKey: snap.tokenKeyHex,
		Hash:     snap.hash,
		Rules:    rulesCopy,
	}
}

// agentSupportsWatchBanTokenKey reports whether the Agent understands the
// keyed HMAC-SHA256 TokenKey field added to AgentWatchBanPolicy in v1.11.24.
// Earlier watch-ban test builds (v1.11.23-pre1..pre4) compute the policy hash
// without TokenKey and silently reject policies whose hash includes it.
func agentSupportsWatchBanTokenKey(version string) bool {
	trimmed := strings.SplitN(strings.TrimSpace(version), "+", 2)[0]
	if trimmed == "" || strings.EqualFold(trimmed, "dev") {
		return true
	}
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
	return patch >= 24
}

func (d *DB) currentAgentWatchBanPolicyForVersion(agentVersion string) *AgentWatchBanPolicy {
	policy := d.currentAgentWatchBanPolicy()
	if policy == nil || agentSupportsWatchBanTokenKey(agentVersion) {
		return policy
	}
	// Pre-v1.11.24 watch-ban test builds verify the policy hash without
	// TokenKey and cannot verify keyed HMAC token digests. Serve a compatible
	// payload with username/user-ID/device-ID rules so those Agents accept it
	// cleanly instead of rejecting it and deadlocking binary self-updates.
	legacyRules := make([]AgentWatchBanRule, len(policy.Rules))
	for i, rule := range policy.Rules {
		rule.TokenHashes = nil
		legacyRules[i] = rule
	}
	legacy := &AgentWatchBanPolicy{
		Version:  policy.Version,
		Revision: policy.Revision,
		Rules:    legacyRules,
	}
	legacy.Hash = computeWatchBanPolicyHash(legacy)
	return legacy
}

func applyAgentWatchBanPolicy(database *DB, policy *AgentWatchBanPolicy) {
	if database == nil || policy == nil {
		return
	}
	if policy.Version != 1 || policy.Revision < 0 {
		return
	}
	if policy.Hash != "" && policy.Hash != computeWatchBanPolicyHash(policy) {
		return
	}
	current := database.watchBans.Load()
	if current != nil && current.revision == policy.Revision && current.hash == policy.Hash {
		return
	}
	tokenKey, _ := decodeWatchBanTokenKey(policy.TokenKey)
	database.watchBanRevision.Store(policy.Revision)
	database.watchBans.Store(buildWatchBanSnapshot(policy.Revision, tokenKey, policy.Rules, nil))
}

func (d *DB) watchBanPolicyNeedsRefresh(report NodeReport) bool {
	if d == nil {
		return false
	}
	snap := d.watchBans.Load()
	if snap == nil || len(snap.rules) == 0 && report.WatchBanRevision == 0 && report.WatchBanHash == "" {
		return false
	}
	// Only prompt refresh when the Agent reports watch-ban support or has drifted.
	if report.WatchBanRevision == 0 && report.WatchBanHash == "" {
		return false
	}
	expected := d.currentAgentWatchBanPolicyForVersion(report.AgentVersion)
	if expected == nil {
		return false
	}
	return report.WatchBanRevision != expected.Revision || report.WatchBanHash != expected.Hash
}

func (d *DB) isUserHostBanned(userName, backendHost string) bool {
	if d == nil {
		return false
	}
	snap := d.watchBans.Load()
	if snap == nil || len(snap.byHost) == 0 {
		return false
	}
	_, userNorm := normalizeWatchBanUserName(userName)
	host := normalizeWatchBanBackendHost(backendHost)
	if userNorm == "" || host == "" {
		return false
	}
	bucket := snap.byHost[host]
	if bucket == nil {
		return false
	}
	_, exists := bucket.byUserName[userNorm]
	return exists
}

func (d *DB) ListWatchBans() ([]WatchBanEntry, error) {
	if d == nil || d.db == nil {
		return []WatchBanEntry{}, nil
	}
	rows, err := d.db.Query(`SELECT id, user_name, backend_host, user_ids_json, device_ids_json, token_hashes_json,
		site_id, site_name, reason, created_at_ms, updated_at_ms
		FROM watch_bans ORDER BY updated_at_ms DESC, id DESC LIMIT ?`, watchBanMaxRules)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]WatchBanEntry, 0)
	for rows.Next() {
		var entry WatchBanEntry
		var userIDsJSON, deviceIDsJSON, tokenHashesJSON string
		if err := rows.Scan(&entry.ID, &entry.UserName, &entry.BackendHost, &userIDsJSON, &deviceIDsJSON, &tokenHashesJSON,
			&entry.SiteID, &entry.SiteName, &entry.Reason, &entry.CreatedAtMS, &entry.UpdatedAtMS); err != nil {
			return nil, err
		}
		userIDs := decodeWatchBanStringJSON(userIDsJSON, watchHistoryMaxIdentityBytes, normalizeEmbyUserID)
		deviceIDs := decodeWatchBanStringJSON(deviceIDsJSON, watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID)
		tokenHashes := decodeWatchBanStringJSON(tokenHashesJSON, 64, normalizeWatchBanTokenHash)
		entry.DeviceIDs = deviceIDs
		entry.LinkedDeviceCount = len(deviceIDs)
		entry.LinkedTokenCount = len(tokenHashes)
		entry.LinkedUserIDCount = len(userIDs)
		items = append(items, entry)
	}
	return items, rows.Err()
}

func (d *DB) CreateWatchBan(req WatchBanCreateRequest) (WatchBanEntry, error) {
	if d == nil || d.db == nil {
		return WatchBanEntry{}, errors.New("database unavailable")
	}
	d.watchBanMu.Lock()
	defer d.watchBanMu.Unlock()

	userNameDisplay, userNameNorm := normalizeWatchBanUserName(req.UserName)
	backendHost := normalizeWatchBanBackendHost(req.BackendHost)
	reason := requestLogSafeText(req.Reason, watchBanMaxReasonBytes)
	var siteID int64
	var siteName string
	seedUserIDs := make([]string, 0, 4)
	seedDeviceIDs := make([]string, 0, 4)
	seedTokenHashes := make([]string, 0, 4)
	if dev := normalizeWatchBanDeviceID(req.DeviceID); dev != "" {
		seedDeviceIDs = append(seedDeviceIDs, dev)
	}

	// If created from a live/history session, resolve its authoritative username,
	// backend host, device ID, user ID, and encrypted token.
	banTokenKey := d.watchBanTokenKey()
	if req.SessionID > 0 {
		var sSiteID int64
		var sSiteName, sTargetURL, sSourceAddr, sUserName, sUserID, sDeviceID, sTokenCipher string
		err := d.db.QueryRow(`SELECT ws.site_id, s.name, s.target_url, COALESCE(whs.source_address,''),
			COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''), ws.user_id, ws.device_id, ws.token_ciphertext
			FROM watch_sessions ws
			JOIN media_items mi ON mi.id=ws.media_item_id
			JOIN sites s ON s.id=ws.site_id
			LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
				CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
				CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
				AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
			WHERE ws.id=?`, req.SessionID).Scan(
			&sSiteID, &sSiteName, &sTargetURL, &sSourceAddr, &sUserName, &sUserID, &sDeviceID, &sTokenCipher,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WatchBanEntry{}, errors.New("观看会话不存在")
			}
			return WatchBanEntry{}, err
		}
		siteID = sSiteID
		siteName = sSiteName
		if userNameNorm == "" {
			userNameDisplay, userNameNorm = normalizeWatchBanUserName(sUserName)
		}
		if backendHost == "" {
			if sSourceAddr != "" {
				backendHost = normalizeWatchBanBackendHost(sSourceAddr)
			} else {
				backendHost = normalizeWatchBanBackendHost(sTargetURL)
			}
		}
		if uid := normalizeEmbyUserID(sUserID); uid != "" {
			seedUserIDs = append(seedUserIDs, uid)
		}
		if dev := normalizeWatchBanDeviceID(sDeviceID); dev != "" {
			seedDeviceIDs = append(seedDeviceIDs, dev)
		}
		if sTokenCipher != "" {
			if plain, decErr := decryptWatchHistoryToken(sTokenCipher); decErr == nil {
				if h := watchBanTokenHashWithKey(banTokenKey, plain); h != "" {
					seedTokenHashes = append(seedTokenHashes, h)
				}
			}
		}
	}

	if userNameNorm == "" {
		return WatchBanEntry{}, errors.New("用户名不能为空")
	}
	if backendHost == "" {
		return WatchBanEntry{}, errors.New("后端域名无效")
	}

	// Harvest all observed user_ids, device_ids, and tokens from watch_sessions
	// matching this (user_name, backend_host) across fixed and path-target sites.
	nowMS := time.Now().UnixMilli()
	activeSessionIDsToStop := make([]int64, 0)
	rows, err := d.db.Query(`SELECT ws.id, ws.site_id, s.name, s.target_url, COALESCE(whs.source_address,''),
		COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''), ws.user_id, ws.device_id, ws.token_ciphertext, ws.stopped_at_ms
		FROM watch_sessions ws
		JOIN media_items mi ON mi.id=ws.media_item_id
		JOIN sites s ON s.id=ws.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
		WHERE lower(COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''))=?
		ORDER BY ws.last_seen_at_ms DESC LIMIT 500`, userNameNorm)
	if err == nil {
		for rows.Next() {
			var wsID, rowSiteID, stoppedAtMS int64
			var rowSiteName, rowTargetURL, rowSourceAddr, rowUserName, rowUserID, rowDeviceID, rowTokenCipher string
			if scanErr := rows.Scan(&wsID, &rowSiteID, &rowSiteName, &rowTargetURL, &rowSourceAddr,
				&rowUserName, &rowUserID, &rowDeviceID, &rowTokenCipher, &stoppedAtMS); scanErr != nil {
				break
			}
			rowHost := normalizeWatchBanBackendHost(rowSourceAddr)
			if rowHost == "" {
				rowHost = normalizeWatchBanBackendHost(rowTargetURL)
			}
			if rowHost != backendHost {
				continue
			}
			if siteID == 0 {
				siteID = rowSiteID
				siteName = rowSiteName
			}
			if uid := normalizeEmbyUserID(rowUserID); uid != "" {
				seedUserIDs = append(seedUserIDs, uid)
			}
			if dev := normalizeWatchBanDeviceID(rowDeviceID); dev != "" {
				seedDeviceIDs = append(seedDeviceIDs, dev)
			}
			if rowTokenCipher != "" {
				if plain, decErr := decryptWatchHistoryToken(rowTokenCipher); decErr == nil {
					if h := watchBanTokenHashWithKey(banTokenKey, plain); h != "" {
						seedTokenHashes = append(seedTokenHashes, h)
					}
				}
			}
			if stoppedAtMS == 0 {
				activeSessionIDsToStop = append(activeSessionIDsToStop, wsID)
			}
		}
		_ = rows.Close()
	}

	// Also harvest persisted site_user_identities matching this username on sites
	// with the same backend_host.
	idRows, err := d.db.Query(`SELECT su.user_id, s.target_url, COALESCE(whs.source_address,'')
		FROM site_user_identities su
		JOIN sites s ON s.id=su.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=su.site_id AND whs.source_key=su.source_key
		WHERE lower(su.user_name)=? LIMIT 200`, userNameNorm)
	if err == nil {
		for idRows.Next() {
			var uid, targetURL, sourceAddr string
			if scanErr := idRows.Scan(&uid, &targetURL, &sourceAddr); scanErr != nil {
				break
			}
			rowHost := normalizeWatchBanBackendHost(sourceAddr)
			if rowHost == "" {
				rowHost = normalizeWatchBanBackendHost(targetURL)
			}
			if rowHost != backendHost {
				continue
			}
			if normUID := normalizeEmbyUserID(uid); normUID != "" {
				seedUserIDs = append(seedUserIDs, normUID)
			}
		}
		_ = idRows.Close()
	}

	tx, err := d.db.Begin()
	if err != nil {
		return WatchBanEntry{}, err
	}
	defer tx.Rollback()

	var existingID, existingCreatedAt int64
	var existingUserIDsJSON, existingDeviceIDsJSON, existingTokenHashesJSON, existingReason, existingSiteName string
	var existingSiteID int64
	err = tx.QueryRow(`SELECT id, user_ids_json, device_ids_json, token_hashes_json, site_id, site_name, reason, created_at_ms
		FROM watch_bans WHERE user_name_norm=? AND backend_host=?`, userNameNorm, backendHost).Scan(
		&existingID, &existingUserIDsJSON, &existingDeviceIDsJSON, &existingTokenHashesJSON,
		&existingSiteID, &existingSiteName, &existingReason, &existingCreatedAt,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return WatchBanEntry{}, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		var count int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM watch_bans`).Scan(&count); err != nil {
			return WatchBanEntry{}, err
		}
		if count >= watchBanMaxRules {
			return WatchBanEntry{}, errors.New("封禁规则数量已达上限")
		}
	}

	mergedUserIDs := normalizeWatchBanStringList(
		append(decodeWatchBanStringJSON(existingUserIDsJSON, watchHistoryMaxIdentityBytes, normalizeEmbyUserID), seedUserIDs...),
		watchHistoryMaxIdentityBytes,
		normalizeEmbyUserID,
	)
	mergedDeviceIDs := normalizeWatchBanStringList(
		append(decodeWatchBanStringJSON(existingDeviceIDsJSON, watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID), seedDeviceIDs...),
		watchHistoryMaxIdentityBytes,
		normalizeWatchBanDeviceID,
	)
	mergedTokenHashes := normalizeWatchBanStringList(
		append(decodeWatchBanStringJSON(existingTokenHashesJSON, 64, normalizeWatchBanTokenHash), seedTokenHashes...),
		64,
		normalizeWatchBanTokenHash,
	)
	if siteID == 0 {
		siteID = existingSiteID
		siteName = existingSiteName
	}
	if reason == "" {
		reason = existingReason
	}

	var entryID int64
	createdAtMS := nowMS
	if existingID > 0 {
		entryID = existingID
		createdAtMS = existingCreatedAt
		if _, err := tx.Exec(`UPDATE watch_bans
			SET user_name=?, user_ids_json=?, device_ids_json=?, token_hashes_json=?, site_id=?, site_name=?, reason=?, updated_at_ms=?
			WHERE id=?`,
			userNameDisplay,
			encodeWatchBanStringJSON(mergedUserIDs),
			encodeWatchBanStringJSON(mergedDeviceIDs),
			encodeWatchBanStringJSON(mergedTokenHashes),
			siteID, siteName, reason, nowMS, entryID); err != nil {
			return WatchBanEntry{}, err
		}
	} else {
		res, err := tx.Exec(`INSERT INTO watch_bans
			(user_name, user_name_norm, backend_host, user_ids_json, device_ids_json, token_hashes_json, site_id, site_name, reason, created_at_ms, updated_at_ms)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			userNameDisplay, userNameNorm, backendHost,
			encodeWatchBanStringJSON(mergedUserIDs),
			encodeWatchBanStringJSON(mergedDeviceIDs),
			encodeWatchBanStringJSON(mergedTokenHashes),
			siteID, siteName, reason, createdAtMS, nowMS)
		if err != nil {
			return WatchBanEntry{}, err
		}
		entryID, _ = res.LastInsertId()
	}

	// Persist watch_ban_secrets lazily only when token hashes are actually stored.
	if len(mergedTokenHashes) > 0 && !jwtSecretEphemeral {
		d.persistWatchBanTokenKey(tx, banTokenKey)
	}

	// Mark currently active watch_sessions for this banned (user, backend_host)
	// as stopped so they immediately drop from the "正在观看" list.
	for _, wsID := range activeSessionIDsToStop {
		_, _ = tx.Exec(`UPDATE watch_sessions SET stopped_at_ms=? WHERE id=? AND stopped_at_ms=0`, nowMS, wsID)
	}

	if err := tx.Commit(); err != nil {
		return WatchBanEntry{}, err
	}

	if err := d.reloadWatchBanSnapshotLocked(true); err != nil {
		return WatchBanEntry{}, err
	}
	return WatchBanEntry{
		ID:                entryID,
		UserName:          userNameDisplay,
		BackendHost:       backendHost,
		SiteID:            siteID,
		SiteName:          siteName,
		Reason:            reason,
		DeviceIDs:         mergedDeviceIDs,
		LinkedDeviceCount: len(mergedDeviceIDs),
		LinkedTokenCount:  len(mergedTokenHashes),
		LinkedUserIDCount: len(mergedUserIDs),
		CreatedAtMS:       createdAtMS,
		UpdatedAtMS:       nowMS,
	}, nil
}

func (d *DB) DeleteWatchBan(id int64) error {
	if d == nil || d.db == nil || id <= 0 {
		return sql.ErrNoRows
	}
	d.watchBanMu.Lock()
	defer d.watchBanMu.Unlock()
	res, err := d.db.Exec(`DELETE FROM watch_bans WHERE id=?`, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return d.reloadWatchBanSnapshotLocked(true)
}

func decodeBoundedWatchBanAuthBody(raw []byte, contentEncoding string) ([]byte, bool) {
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch enc {
	case "", "identity":
		return raw, true
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
		defer gr.Close()
		out, err := io.ReadAll(io.LimitReader(gr, watchBanAuthPeekLimit+1))
		if err != nil || len(out) > watchBanAuthPeekLimit {
			return nil, false
		}
		return out, true
	case "deflate":
		fr := flate.NewReader(bytes.NewReader(raw))
		defer fr.Close()
		out, err := io.ReadAll(io.LimitReader(fr, watchBanAuthPeekLimit+1))
		if err != nil || len(out) > watchBanAuthPeekLimit {
			return nil, false
		}
		return out, true
	default:
		return nil, false
	}
}

type watchBanBodyRestoreCloser struct {
	io.Reader
	io.Closer
}

func extractJSONTopLevelUserNames(trimmed []byte) ([]string, bool) {
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false
	}
	var names []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		var val any
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		if strings.EqualFold(key, "username") {
			if str, isStr := val.(string); isStr {
				if cleaned := sanitizeEmbyUserName(str); cleaned != "" {
					names = append(names, cleaned)
				}
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	// Reject trailing garbage after the closing brace.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return names, true
}

func isEmbyAuthenticateByNamePath(rawPath string) bool {
	checkSegments := func(p string) bool {
		parts := splitNonEmptyPathSegments(strings.ToLower(p))
		for i := 0; i < len(parts); i++ {
			if parts[i] == "authenticateuserbyname" || strings.HasPrefix(parts[i], "authenticateuserbyname.") {
				return true
			}
			if i+1 < len(parts) && parts[i] == "users" &&
				(parts[i+1] == "authenticatebyname" || strings.HasPrefix(parts[i+1], "authenticatebyname.")) {
				return true
			}
		}
		return false
	}
	if checkSegments(rawPath) {
		return true
	}
	cleaned := cleanUpstreamDotSegments(rawPath)
	return cleaned != rawPath && checkSegments(cleaned)
}

func peekAuthenticateByNameUserNames(r *http.Request) ([]string, bool) {
	if r == nil || r.URL == nil {
		return nil, false
	}
	if r.Method == http.MethodOptions || r.Method == http.MethodHead {
		return nil, false
	}
	if !isEmbyAuthenticateByNamePath(r.URL.Path) {
		return nil, false
	}
	// Emby ServiceStack accepts X-Http-Method-Override and non-POST verbs on
	// AuthenticateByName / AuthenticateUserByName DTO routes; fail closed when
	// a non-POST request targets a login path on a host with active bans.
	if r.Method != http.MethodPost {
		return nil, true
	}
	var candidates []string
	seen := make(map[string]struct{})
	addCandidate := func(raw string) {
		cleaned := sanitizeEmbyUserName(raw)
		if cleaned == "" {
			return
		}
		norm := strings.ToLower(cleaned)
		if _, exists := seen[norm]; exists {
			return
		}
		seen[norm] = struct{}{}
		candidates = append(candidates, cleaned)
	}
	// Emby ServiceStack DTO binding also accepts query parameters on POST.
	// Fail closed on malformed query strings (e.g. ';' separators or invalid
	// escapes) so they cannot bypass query username inspection.
	if r.URL.RawQuery != "" {
		qValues, qErr := url.ParseQuery(r.URL.RawQuery)
		for k, vals := range qValues {
			if strings.EqualFold(k, "username") {
				for _, v := range vals {
					addCandidate(v)
				}
			}
		}
		if qErr != nil {
			return candidates, true
		}
	}
	if r.Body == nil || r.Body == http.NoBody {
		return candidates, false
	}
	origBody := r.Body
	limited := io.LimitReader(origBody, watchBanAuthPeekLimit+1)
	buf, err := io.ReadAll(limited)
	r.Body = &watchBanBodyRestoreCloser{
		Reader: io.MultiReader(bytes.NewReader(buf), origBody),
		Closer: origBody,
	}
	if err != nil {
		return candidates, true
	}
	if len(buf) == 0 {
		return candidates, false
	}
	if len(buf) > watchBanAuthPeekLimit {
		// Reject oversized login payloads when active watch bans exist on this
		// backend host so padded JSON cannot fail-open past the login check.
		return candidates, true
	}
	encodings := r.Header.Values("Content-Encoding")
	if len(encodings) > 1 {
		return candidates, true
	}
	encoding := ""
	if len(encodings) == 1 {
		encoding = encodings[0]
	}
	decoded, ok := decodeBoundedWatchBanAuthBody(buf, encoding)
	if !ok {
		return candidates, true
	}
	// Strip UTF-8 BOM before trimming so BOM-prefixed JSON cannot fail-open.
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return candidates, false
	}
	contentTypes := r.Header.Values("Content-Type")
	if len(contentTypes) > 1 {
		return candidates, true
	}
	contentType := ""
	if len(contentTypes) == 1 {
		contentType = strings.ToLower(strings.TrimSpace(contentTypes[0]))
	}
	mediaType := contentType
	if semi := strings.IndexByte(mediaType, ';'); semi >= 0 {
		mediaType = strings.TrimSpace(mediaType[:semi])
	}
	isForm := trimmed[0] != '{' && (mediaType == "application/x-www-form-urlencoded" ||
		((mediaType == "" || mediaType == "text/plain") && trimmed[0] != '<' && !bytes.HasPrefix(trimmed, []byte("--")) && bytes.Contains(trimmed, []byte("="))))
	if isForm {
		values, parseErr := url.ParseQuery(string(trimmed))
		if parseErr != nil {
			return candidates, true
		}
		for k, vals := range values {
			if strings.EqualFold(k, "username") {
				for _, v := range vals {
					addCandidate(v)
				}
			}
		}
		if len(candidates) == 0 {
			return candidates, true
		}
		return candidates, false
	}
	isJSONType := mediaType == "" || mediaType == "application/json" || mediaType == "text/json" || mediaType == "text/plain" || strings.HasSuffix(mediaType, "+json")
	if !isJSONType || trimmed[0] != '{' {
		// Fail closed on XML, multipart/form-data, JSV, or other alternate
		// ServiceStack body encodings when active bans exist on this host.
		return candidates, true
	}
	jsonNames, jsonOK := extractJSONTopLevelUserNames(trimmed)
	if !jsonOK {
		return candidates, true
	}
	for _, n := range jsonNames {
		addCandidate(n)
	}
	if len(candidates) == 0 {
		return candidates, true
	}
	return candidates, false
}

// linkWatchBanObservedIdentity persists newly observed, server-verified
// identities onto an already-matched ban rule so follow-up video stream
// requests that omit Username remain blocked across restarts and Agent syncs.
// Execution is strictly bounded by watchBanLinkSem to prevent goroutine storms.
func (d *DB) linkWatchBanObservedIdentity(banID int64, userID, deviceID, tokenHash string) {
	if d == nil || d.db == nil || d.edgeEphemeral || banID <= 0 {
		return
	}
	userID = normalizeEmbyUserID(userID)
	deviceID = normalizeWatchBanDeviceID(deviceID)
	tokenHash = normalizeWatchBanTokenHash(tokenHash)
	if userID == "" && deviceID == "" && tokenHash == "" {
		return
	}
	select {
	case watchBanLinkSem <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-watchBanLinkSem }()
		d.watchBanMu.Lock()
		defer d.watchBanMu.Unlock()
		var userIDsJSON, deviceIDsJSON, tokenHashesJSON string
		if err := d.db.QueryRow(`SELECT user_ids_json, device_ids_json, token_hashes_json FROM watch_bans WHERE id=?`, banID).Scan(
			&userIDsJSON, &deviceIDsJSON, &tokenHashesJSON,
		); err != nil {
			return
		}
		userIDs := decodeWatchBanStringJSON(userIDsJSON, watchHistoryMaxIdentityBytes, normalizeEmbyUserID)
		deviceIDs := decodeWatchBanStringJSON(deviceIDsJSON, watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID)
		tokenHashes := decodeWatchBanStringJSON(tokenHashesJSON, 64, normalizeWatchBanTokenHash)

		nextUserIDs := normalizeWatchBanStringList(append(userIDs, userID), watchHistoryMaxIdentityBytes, normalizeEmbyUserID)
		nextDeviceIDs := normalizeWatchBanStringList(append(deviceIDs, deviceID), watchHistoryMaxIdentityBytes, normalizeWatchBanDeviceID)
		nextTokenHashes := normalizeWatchBanStringList(append(tokenHashes, tokenHash), 64, normalizeWatchBanTokenHash)

		if len(nextUserIDs) == len(userIDs) && len(nextDeviceIDs) == len(deviceIDs) && len(nextTokenHashes) == len(tokenHashes) {
			return
		}
		_, err := d.db.Exec(`UPDATE watch_bans SET user_ids_json=?, device_ids_json=?, token_hashes_json=?, updated_at_ms=? WHERE id=?`,
			encodeWatchBanStringJSON(nextUserIDs),
			encodeWatchBanStringJSON(nextDeviceIDs),
			encodeWatchBanStringJSON(nextTokenHashes),
			time.Now().UnixMilli(),
			banID,
		)
		if err == nil {
			if len(nextTokenHashes) > 0 && !jwtSecretEphemeral {
				d.persistWatchBanTokenKey(d.db, d.watchBanTokenKey())
			}
			_ = d.reloadWatchBanSnapshotLocked(true)
		}
	}()
}

// matchWatchBanRequest evaluates whether an inbound proxy request matches any
// active (user_name + backend_host) ban directly or via linked user_id,
// device_id, or token digest. It checks both server-resolved and client-supplied
// identities so untrusted headers can neither shadow a banned session nor
// inject victim identities into ban rules pre-auth.
func (d *DB) matchWatchBanRequest(siteID int64, sourceKey string, backendHosts []string, r *http.Request) bool {
	if d == nil || r == nil || len(backendHosts) == 0 {
		return false
	}
	snap := d.watchBans.Load()
	if snap == nil || len(snap.byHost) == 0 {
		return false
	}

	buckets := make([]*watchBanHostBucket, 0, len(backendHosts))
	for _, rawHost := range backendHosts {
		host := normalizeWatchBanBackendHost(rawHost)
		if host == "" {
			continue
		}
		if bucket := snap.byHost[host]; bucket != nil {
			buckets = append(buckets, bucket)
		}
	}
	if len(buckets) == 0 {
		return false
	}

	allCreds := extractAllEmbyRequestCredentials(r)
	if len(allCreds.tokens) > 1 || allCreds.truncated || allCreds.malformedQuery || allCreds.malformedAuth {
		// Conflicting distinct bearer tokens, overflowed multi-credential lists,
		// malformed query strings (e.g. ';' separators), or malformed auth
		// quotes on a host with active watch bans cannot be unambiguously
		// verified; fail closed.
		return true
	}
	resolvedUserID, resolvedUserName := d.resolveRequestUserIdentity(siteID, sourceKey, r)
	altKey := userIdentityAlternateSourceKeyFromRequest(r)

	authLoginNames, authFailClosed := peekAuthenticateByNameUserNames(r)
	if authFailClosed {
		return true
	}

	type verifiedTokenCandidate struct {
		tokenHash     string
		tokenUID      string
		tokenUserNorm string
		verified      bool
	}
	tokenCandidates := make([]verifiedTokenCandidate, 0, len(allCreds.tokens))
	appendTokenCandidate := func(tok string) {
		th := watchBanTokenHashWithKey(snap.tokenKey, tok)
		tUID, tName, ok := d.resolveTrustedTokenUserIdentity(siteID, sourceKey, tok)
		if !ok && altKey != "" && altKey != sourceKey {
			tUID, tName, ok = d.resolveTrustedTokenUserIdentity(siteID, altKey, tok)
		}
		_, tNorm := normalizeWatchBanUserName(tName)
		tokenCandidates = append(tokenCandidates, verifiedTokenCandidate{
			tokenHash:     th,
			tokenUID:      normalizeEmbyUserID(tUID),
			tokenUserNorm: tNorm,
			verified:      ok,
		})
	}
	for _, rawTok := range allCreds.tokens {
		appendTokenCandidate(rawTok)
		// Jellyfin calls WebUtility.UrlDecode on parsed Authorization header
		// values; also evaluate the URL-unescaped form without inflating
		// len(allCreds.tokens) (so base64 tokens with '+' stay valid).
		if strings.ContainsAny(rawTok, "%+") {
			if decoded, err := url.QueryUnescape(rawTok); err == nil && decoded != "" && decoded != rawTok {
				appendTokenCandidate(decoded)
			}
		}
	}

	_, resolvedUserNorm := normalizeWatchBanUserName(resolvedUserName)
	resolvedUID := normalizeEmbyUserID(resolvedUserID)

	userNameNorms := make([]string, 0, len(allCreds.userNames)+len(authLoginNames)+1)
	if resolvedUserNorm != "" {
		userNameNorms = append(userNameNorms, resolvedUserNorm)
	}
	for _, u := range allCreds.userNames {
		if _, norm := normalizeWatchBanUserName(u); norm != "" {
			userNameNorms = append(userNameNorms, norm)
		}
	}
	for _, u := range authLoginNames {
		if _, norm := normalizeWatchBanUserName(u); norm != "" {
			userNameNorms = append(userNameNorms, norm)
		}
	}

	userIDs := make([]string, 0, len(allCreds.userIDs)+1)
	if resolvedUID != "" {
		userIDs = append(userIDs, resolvedUID)
	}
	for _, uid := range allCreds.userIDs {
		if norm := normalizeEmbyUserID(uid); norm != "" {
			userIDs = append(userIDs, norm)
		}
	}

	deviceIDs := make([]string, 0, len(allCreds.deviceIDs))
	for _, dev := range allCreds.deviceIDs {
		if norm := normalizeWatchBanDeviceID(dev); norm != "" {
			deviceIDs = append(deviceIDs, norm)
		}
	}

	// Server-verified match means the request carried a token already proven to
	// belong to the banned user via watch_bans.token_hashes_json or a verified
	// (AuthenticateByName AccessToken / GET /Users/Me) token->user cache entry.
	// Never auto-link untrusted client headers (UserId/DeviceId/UserName)
	// pre-auth so an attacker cannot poison a ban rule with another user's IDs.
	for _, bucket := range buckets {
		var matched *watchBanRuleIndex
		var matchedVerified *verifiedTokenCandidate
		for i := range tokenCandidates {
			tc := &tokenCandidates[i]
			if tc.tokenHash != "" {
				if m := bucket.byTokenHash[tc.tokenHash]; m != nil {
					matched = m
					matchedVerified = tc
					break
				}
			}
			if tc.verified && tc.tokenUserNorm != "" {
				if m := bucket.byUserName[tc.tokenUserNorm]; m != nil {
					matched = m
					matchedVerified = tc
					break
				}
			}
			if tc.verified && tc.tokenUID != "" {
				if m := bucket.byUserID[tc.tokenUID]; m != nil {
					matched = m
					matchedVerified = tc
					break
				}
			}
		}
		if matched == nil {
			for _, uNorm := range userNameNorms {
				if m := bucket.byUserName[uNorm]; m != nil {
					matched = m
					break
				}
			}
		}
		if matched == nil {
			for _, uid := range userIDs {
				if m := bucket.byUserID[uid]; m != nil {
					matched = m
					break
				}
			}
		}
		if matched == nil {
			for _, dev := range deviceIDs {
				if m := bucket.byDeviceID[dev]; m != nil {
					matched = m
					break
				}
			}
		}
		if matched != nil {
			if matchedVerified != nil && matched.banID > 0 {
				var linkUID, linkTok string
				if matchedVerified.verified && matchedVerified.tokenUID != "" && len(matched.userIDs) < watchBanMaxLinkedIDs {
					if _, ok := matched.userIDs[matchedVerified.tokenUID]; !ok {
						linkUID = matchedVerified.tokenUID
					}
				}
				if matchedVerified.tokenHash != "" && len(matched.tokenHashes) < watchBanMaxLinkedIDs {
					if _, ok := matched.tokenHashes[matchedVerified.tokenHash]; !ok {
						linkTok = matchedVerified.tokenHash
					}
				}
				if linkUID != "" || linkTok != "" {
					d.linkWatchBanObservedIdentity(matched.banID, linkUID, "", linkTok)
				}
			}
			return true
		}
	}
	return false
}

func (pm *ProxyManager) watchBanAdmission(site Site, primaryTarget *url.URL, pathTarget *url.URL, routed *url.URL, r *http.Request) bool {
	if pm == nil || pm.database == nil || r == nil {
		return false
	}
	hosts := make([]string, 0, 3)
	sourceKey := userIdentitySourceKeyFromRequest(r)
	if pathTarget != nil {
		if h := watchBanHostFromURL(pathTarget); h != "" {
			hosts = append(hosts, h)
		}
	} else {
		if h := watchBanHostFromURL(primaryTarget); h != "" {
			hosts = append(hosts, h)
		}
		if h := watchBanHostFromURL(routed); h != "" && (len(hosts) == 0 || hosts[0] != h) {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return false
	}
	return pm.database.matchWatchBanRequest(site.ID, sourceKey, hosts, r)
}

func normalizeWatchHistoryStatsPeriod(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all", true
	case "day", "today", "daily":
		return "day", true
	case "week", "weekly":
		return "week", true
	case "month", "monthly":
		return "month", true
	default:
		return "", false
	}
}

func watchHistoryStatsPeriodStart(period string, now time.Time, loc *time.Location) int64 {
	if loc == nil {
		loc = time.UTC
	}
	localNow := now.In(loc)
	switch period {
	case "day":
		start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
		return start.UnixMilli()
	case "week":
		weekday := int(localNow.Weekday())
		// Shift so Monday is day 0 of the week.
		daysSinceMonday := (weekday + 6) % 7
		start := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-daysSinceMonday, 0, 0, 0, 0, loc)
		return start.UnixMilli()
	case "month":
		start := time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, loc)
		return start.UnixMilli()
	default:
		return 0
	}
}

func (d *DB) GetWatchHistoryStats(filter WatchHistoryStatsFilter) (WatchHistoryStatsResponse, error) {
	return d.getWatchHistoryStatsAt(filter, time.Now())
}

func (d *DB) getWatchHistoryStatsAt(filter WatchHistoryStatsFilter, now time.Time) (WatchHistoryStatsResponse, error) {
	period, ok := normalizeWatchHistoryStatsPeriod(filter.Period)
	if !ok {
		return WatchHistoryStatsResponse{}, fmt.Errorf("统计周期无效")
	}
	if filter.SiteID < 0 {
		return WatchHistoryStatsResponse{}, fmt.Errorf("站点筛选无效")
	}
	settings := d.currentSystemSettings()
	loc := timezoneLocation(settings.ScheduleTimezone)
	fromMS := watchHistoryStatsPeriodStart(period, now, loc)
	queryText := strings.ToLower(requestLogSafeText(filter.Query, watchHistoryMaxTitleBytes))
	activeCutoffMS := now.Add(-watchHistoryActiveWindow).UnixMilli()

	conditions := []string{"1=1"}
	args := []any{fromMS, fromMS}
	if fromMS > 0 {
		conditions = append(conditions, "ws.last_seen_at_ms>=?")
		args = append(args, fromMS)
	}
	if filter.SiteID > 0 {
		conditions = append(conditions, "ws.site_id=?")
		args = append(args, filter.SiteID)
	}

	d.flushDynamicObservationsIfSmall()
	d.watchHistoryWriteMu.RLock()
	// #nosec G202 -- conditions contains only fixed SQL fragments; all values are bound parameters.
	rows, err := d.db.Query(`SELECT ws.site_id, ws.session_hash, s.name, s.target_url, COALESCE(whs.source_address,''),
		ws.media_item_id, ws.started_at_ms, ws.last_seen_at_ms, ws.stopped_at_ms, ws.client_stop_requested_at_ms, ws.client_stop_outcome, ws.completed, ws.position_ticks, ws.runtime_ticks, ws.watched_ms,
		COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''), ws.device_id,
		CASE WHEN ? > ws.started_at_ms THEN (SELECT c.watched_before_ms FROM watch_session_cutoffs c
			WHERE c.session_id=ws.id AND c.day_start_ms>=? ORDER BY c.day_start_ms LIMIT 1) END
		FROM watch_sessions ws
		JOIN media_items mi ON mi.id=ws.media_item_id
		JOIN sites s ON s.id=ws.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY ws.last_seen_at_ms DESC LIMIT ?`, append(args, watchHistoryGlobalRowLimit)...)
	d.watchHistoryWriteMu.RUnlock()
	if err != nil {
		return WatchHistoryStatsResponse{}, err
	}
	defer rows.Close()

	type userAgg struct {
		displayName    string
		canBan         bool
		playCount      int
		mediaItems     map[int64]struct{}
		devices        map[string]struct{}
		hosts          map[string]struct{}
		sites          map[string]struct{}
		watchedSeconds int64
		activeCount    int
		lastSeenAtMS   int64
	}

	byUser := make(map[string]*userAgg)
	for rows.Next() {
		var siteID, mediaItemID, startedAtMS, lastSeenAtMS, stoppedAtMS, clientStopRequestedAtMS, positionTicks, runtimeTicks, watchedMS int64
		var completed int
		var sessionHash, siteName, targetURL, sourceAddr, clientStopOutcome, userName, deviceID string
		var beforePeriod sql.NullInt64
		if err := rows.Scan(&siteID, &sessionHash, &siteName, &targetURL, &sourceAddr,
			&mediaItemID, &startedAtMS, &lastSeenAtMS, &stoppedAtMS, &clientStopRequestedAtMS, &clientStopOutcome, &completed, &positionTicks, &runtimeTicks, &watchedMS,
			&userName, &deviceID, &beforePeriod); err != nil {
			return WatchHistoryStatsResponse{}, err
		}
		entry := WatchHistoryEntry{
			SiteID:                  siteID,
			sessionHash:             sessionHash,
			LastSeenAtMS:            lastSeenAtMS,
			StoppedAtMS:             stoppedAtMS,
			ClientStopRequestedAtMS: clientStopRequestedAtMS,
			ClientStopOutcome:       clientStopOutcome,
		}
		if d.watchHistoryStops != nil {
			d.watchHistoryStops.overlay(&entry)
		}
		display, norm := normalizeWatchBanUserName(userName)
		canBan := true
		if norm == "" {
			display = "未识别账号"
			norm = "\x00anonymous"
			canBan = false
		}
		agg := byUser[norm]
		if agg == nil {
			agg = &userAgg{
				displayName: display,
				canBan:      canBan,
				mediaItems:  make(map[int64]struct{}),
				devices:     make(map[string]struct{}),
				hosts:       make(map[string]struct{}),
				sites:       make(map[string]struct{}),
			}
			byUser[norm] = agg
		}
		agg.playCount++
		if mediaItemID > 0 {
			agg.mediaItems[mediaItemID] = struct{}{}
		}
		if dev := normalizeWatchBanDeviceID(deviceID); dev != "" {
			agg.devices[dev] = struct{}{}
		}
		host := normalizeWatchBanBackendHost(sourceAddr)
		if host == "" {
			host = normalizeWatchBanBackendHost(targetURL)
		}
		if host != "" {
			agg.hosts[host] = struct{}{}
		}
		if sName := strings.TrimSpace(siteName); sName != "" {
			agg.sites[sName] = struct{}{}
		}
		if lastSeenAtMS > agg.lastSeenAtMS {
			agg.lastSeenAtMS = lastSeenAtMS
		}
		seconds := watchSessionWatchedSeconds(watchedMS, startedAtMS, lastSeenAtMS, positionTicks, runtimeTicks, completed == 1)
		if fromMS > 0 && startedAtMS < fromMS {
			if beforePeriod.Valid {
				seconds = max(int64(0), watchedMS-beforePeriod.Int64) / 1000
			}
			// Legacy sessions have no precise cutoffs. Their contribution can
			// never exceed the wall-clock time inside the selected period.
			seconds = min(seconds, max(int64(0), lastSeenAtMS-fromMS)/1000)
		}
		agg.watchedSeconds += seconds
		if entry.StoppedAtMS == 0 && completed == 0 && entry.LastSeenAtMS >= activeCutoffMS && !watchHistoryEntryHasStopIntent(entry) {
			agg.activeCount++
		}
	}
	if err := rows.Err(); err != nil {
		return WatchHistoryStatsResponse{}, err
	}

	users := make([]WatchHistoryUserStat, 0, len(byUser))
	summary := WatchHistoryStatsSummary{}
	if snap := d.watchBans.Load(); snap != nil {
		summary.ActiveBans = len(snap.rules)
	}
	for _, agg := range byUser {
		hosts := make([]string, 0, len(agg.hosts))
		bannedHosts := make([]string, 0)
		for host := range agg.hosts {
			hosts = append(hosts, host)
			if agg.canBan && d.isUserHostBanned(agg.displayName, host) {
				bannedHosts = append(bannedHosts, host)
			}
		}
		sort.Strings(hosts)
		sort.Strings(bannedHosts)

		sites := make([]string, 0, len(agg.sites))
		for sName := range agg.sites {
			sites = append(sites, sName)
		}
		sort.Strings(sites)

		if queryText != "" {
			matched := strings.Contains(strings.ToLower(agg.displayName), queryText)
			if !matched {
				for _, h := range hosts {
					if strings.Contains(h, queryText) {
						matched = true
						break
					}
				}
			}
			if !matched {
				for _, sName := range sites {
					if strings.Contains(strings.ToLower(sName), queryText) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}

		stat := WatchHistoryUserStat{
			UserName:         agg.displayName,
			CanBan:           agg.canBan,
			PlayCount:        agg.playCount,
			UniqueMediaCount: len(agg.mediaItems),
			WatchedSeconds:   agg.watchedSeconds,
			ActiveCount:      agg.activeCount,
			DeviceCount:      len(agg.devices),
			LastSeenAtMS:     agg.lastSeenAtMS,
			BackendHosts:     hosts,
			BannedHosts:      bannedHosts,
			SiteNames:        sites,
		}
		users = append(users, stat)
		summary.TotalUsers++
		summary.TotalPlays += stat.PlayCount
		summary.TotalWatchedSeconds += stat.WatchedSeconds
		summary.ActiveSessions += stat.ActiveCount
	}

	sort.Slice(users, func(i, j int) bool {
		if users[i].PlayCount != users[j].PlayCount {
			return users[i].PlayCount > users[j].PlayCount
		}
		if users[i].WatchedSeconds != users[j].WatchedSeconds {
			return users[i].WatchedSeconds > users[j].WatchedSeconds
		}
		if users[i].LastSeenAtMS != users[j].LastSeenAtMS {
			return users[i].LastSeenAtMS > users[j].LastSeenAtMS
		}
		return strings.ToLower(users[i].UserName) < strings.ToLower(users[j].UserName)
	})

	return WatchHistoryStatsResponse{
		Period:  period,
		FromMS:  fromMS,
		Summary: summary,
		Users:   users,
	}, nil
}

func watchSessionWatchedSeconds(watchedMS, startedAtMS, lastSeenAtMS, positionTicks, runtimeTicks int64, completed bool) int64 {
	if watchedMS < 0 {
		// Explicitly tracked session with zero active playback duration (for
		// example opened/resumed and left paused); never fall back to wall span.
		return 0
	}
	if watchedMS > 0 {
		return watchedMS / 1000
	}
	// Fallback for legacy rows recorded before incremental watched_ms existed:
	// cap by the smaller of playback position and wall-clock session span when
	// both exist so resumed/seeked legacy sessions do not inflate wildly.
	var posSec int64
	if positionTicks > 0 {
		ticks := positionTicks
		if runtimeTicks > 0 && ticks > runtimeTicks {
			ticks = runtimeTicks
		}
		posSec = ticks / 10000000
	} else if completed && runtimeTicks > 0 {
		posSec = runtimeTicks / 10000000
	}
	wallSec := int64(0)
	if startedAtMS > 0 && lastSeenAtMS > startedAtMS {
		wallSec = (lastSeenAtMS - startedAtMS) / 1000
	}
	if posSec > 0 && wallSec > 0 && wallSec < posSec {
		return wallSec
	}
	if posSec > 0 {
		return posSec
	}
	if wallSec > 0 {
		return wallSec
	}
	return 0
}

func (d *DB) ListWatchBanCandidates() (WatchBanCandidates, error) {
	result := WatchBanCandidates{
		Users:        make([]WatchBanUserCandidate, 0),
		BackendHosts: make([]WatchBanHostCandidate, 0),
	}

	type userCand struct {
		display      string
		hosts        map[string]struct{}
		lastSeenAtMS int64
	}
	usersByNorm := make(map[string]*userCand)
	hostsByName := make(map[string]map[string]struct{})

	addHost := func(rawHost, label string) string {
		host := normalizeWatchBanBackendHost(rawHost)
		if host == "" {
			return ""
		}
		if hostsByName[host] == nil {
			hostsByName[host] = make(map[string]struct{})
		}
		if trimmed := strings.TrimSpace(label); trimmed != "" {
			hostsByName[host][trimmed] = struct{}{}
		}
		return host
	}
	addUser := func(rawUser, rawHost, hostLabel string, seenAtMS int64) {
		host := addHost(rawHost, hostLabel)
		display, norm := normalizeWatchBanUserName(rawUser)
		if norm == "" {
			return
		}
		cand := usersByNorm[norm]
		if cand == nil {
			cand = &userCand{
				display:      display,
				hosts:        make(map[string]struct{}),
				lastSeenAtMS: seenAtMS,
			}
			usersByNorm[norm] = cand
		} else if seenAtMS > cand.lastSeenAtMS {
			cand.lastSeenAtMS = seenAtMS
			cand.display = display
		}
		if host != "" {
			cand.hosts[host] = struct{}{}
		}
	}

	// 1. All configured sites (including fixed backends without watch sessions yet).
	if rows, err := d.db.Query(`SELECT name, target_url FROM sites ORDER BY id ASC`); err == nil {
		for rows.Next() {
			var name, targetURL string
			if rows.Scan(&name, &targetURL) == nil {
				addHost(targetURL, name)
			}
		}
		_ = rows.Close()
	}

	// 2. All discovered path-target / generic watch history sources.
	if rows, err := d.db.Query(`SELECT source_address, source_name FROM watch_history_sources`); err == nil {
		for rows.Next() {
			var addr, name string
			if rows.Scan(&addr, &name) == nil {
				addHost(addr, name)
			}
		}
		_ = rows.Close()
	}

	// 3. Observed users and hosts from watch_sessions.
	d.watchHistoryWriteMu.RLock()
	sessionRows, sessionErr := d.db.Query(`SELECT COALESCE(NULLIF(ws.user_name, ''), su.user_name, ''),
		s.name, s.target_url, COALESCE(whs.source_address,''), COALESCE(whs.source_name,''),
		MAX(ws.last_seen_at_ms)
		FROM watch_sessions ws
		JOIN media_items mi ON mi.id=ws.media_item_id
		JOIN sites s ON s.id=ws.site_id
		LEFT JOIN watch_history_sources whs ON whs.site_id=ws.site_id AND whs.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
		LEFT JOIN site_user_identities su ON su.site_id=ws.site_id AND su.source_key=
			CASE WHEN substr(mi.upstream_item_id,1,6)=char(31)||'whs1:' THEN substr(mi.upstream_item_id,7,64) ELSE '' END
			AND su.user_id=CASE WHEN length(ws.user_id) IN (32, 36) AND length(replace(ws.user_id,'-',''))=32 THEN lower(replace(ws.user_id,'-','')) ELSE ws.user_id END AND ws.user_id<>''
		GROUP BY 1, 2, 3, 4, 5
		ORDER BY 6 DESC LIMIT 500`)
	d.watchHistoryWriteMu.RUnlock()
	if sessionErr == nil {
		for sessionRows.Next() {
			var userName, siteName, targetURL, sourceAddr, sourceName string
			var lastSeenMS int64
			if sessionRows.Scan(&userName, &siteName, &targetURL, &sourceAddr, &sourceName, &lastSeenMS) == nil {
				rawHost := sourceAddr
				label := sourceName
				if strings.TrimSpace(rawHost) == "" {
					rawHost = targetURL
					label = siteName
				} else if label == "" {
					label = siteName
				}
				addUser(userName, rawHost, label, lastSeenMS)
			}
		}
		_ = sessionRows.Close()
	}

	// 4. Existing watch bans (so active ban rules remain easy to inspect/update).
	// Intentionally do NOT pull stale usernames from site_user_identities: once
	// the user clears watch history and request logs, cleared accounts should
	// not reappear in the ban picker.
	if rows, err := d.db.Query(`SELECT user_name, backend_host, site_name, updated_at_ms FROM watch_bans ORDER BY updated_at_ms DESC LIMIT 500`); err == nil {
		for rows.Next() {
			var userName, host, siteName string
			var updatedMS int64
			if rows.Scan(&userName, &host, &siteName, &updatedMS) == nil {
				addUser(userName, host, siteName, updatedMS)
			}
		}
		_ = rows.Close()
	}

	for _, cand := range usersByNorm {
		hosts := make([]string, 0, len(cand.hosts))
		for h := range cand.hosts {
			hosts = append(hosts, h)
		}
		sort.Strings(hosts)
		result.Users = append(result.Users, WatchBanUserCandidate{
			UserName:     cand.display,
			BackendHosts: hosts,
			LastSeenAtMS: cand.lastSeenAtMS,
		})
	}
	sort.Slice(result.Users, func(i, j int) bool {
		if result.Users[i].LastSeenAtMS != result.Users[j].LastSeenAtMS {
			return result.Users[i].LastSeenAtMS > result.Users[j].LastSeenAtMS
		}
		return strings.ToLower(result.Users[i].UserName) < strings.ToLower(result.Users[j].UserName)
	})

	for host, names := range hostsByName {
		labels := make([]string, 0, len(names))
		for label := range names {
			labels = append(labels, label)
		}
		sort.Strings(labels)
		result.BackendHosts = append(result.BackendHosts, WatchBanHostCandidate{
			Host:      host,
			SiteNames: labels,
		})
	}
	sort.Slice(result.BackendHosts, func(i, j int) bool {
		return result.BackendHosts[i].Host < result.BackendHosts[j].Host
	})

	return result, nil
}
