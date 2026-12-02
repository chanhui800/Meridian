package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const siteNodeDNSGraceWindow = 15 * time.Minute

// Hook after ensureSiteNodeDrainsSchema and before the admission snapshot is
// loaded. node_id=0 denotes the Controller, so it is intentionally not a node
// foreign key; site deletion still cascades the complete transition ledger.
func ensureScheduleDNSGraceSchema(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS site_node_dns_graces (
		site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
		node_id INTEGER NOT NULL CHECK(node_id>=0),
		expires_at_ms INTEGER NOT NULL,
		created_at_ms INTEGER NOT NULL,
		PRIMARY KEY(site_id,node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_site_node_dns_graces_expiry ON site_node_dns_graces(expires_at_ms);
	CREATE INDEX IF NOT EXISTS idx_site_node_dns_graces_node ON site_node_dns_graces(node_id,expires_at_ms);`)
	return err
}

// The controller persists one deadline per former entry. Only an actual
// ownership transition calls this helper: config pulls/maintenance cannot renew
// it. Returning to an entry and leaving it again starts a new transition.
func startSiteNodeDNSGraceTx(tx *sql.Tx, siteID, nodeID int64, host string, now time.Time) error {
	if siteID <= 0 || nodeID < 0 {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO site_node_dns_graces(site_id,node_id,expires_at_ms,created_at_ms)
		VALUES(?,?,?,?) ON CONFLICT(site_id,node_id) DO UPDATE SET expires_at_ms=excluded.expires_at_ms,created_at_ms=excluded.created_at_ms`,
		siteID, nodeID, now.Add(siteNodeDNSGraceWindow).UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	if nodeID > 0 {
		return upsertSiteNodeDrainTx(tx, siteID, nodeID, host, now)
	}
	return nil
}

func agentSupportsDNSGrace(version string) bool {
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
	if patch != 21 {
		return patch > 21
	}
	_, pre, prerelease := strings.Cut(version, "-")
	if !prerelease {
		return true
	}
	// pre1 did not implement local expiry. Unknown prerelease names are not
	// evidence that a node can enforce the deadline.
	if !strings.HasPrefix(pre, "pre") {
		return false
	}
	pre = strings.TrimPrefix(pre, "pre")
	pre = strings.TrimPrefix(pre, ".")
	if pre == "" {
		return false
	}
	build := 0
	for _, digit := range pre {
		if digit < '0' || digit > '9' || build > 1000000 {
			return false
		}
		build = build*10 + int(digit-'0')
	}
	return build >= 2
}

func siteNodeDNSGraceDeadlinesTx(tx *sql.Tx, nodeID int64, now time.Time) (map[int64]int64, error) {
	rows, err := tx.Query(`SELECT g.site_id,g.expires_at_ms FROM site_node_dns_graces g
		JOIN sites s ON s.id=g.site_id JOIN site_node_schedules n ON n.site_id=g.site_id
		WHERE g.node_id=? AND g.expires_at_ms>? AND s.enabled=1
		AND NOT (COALESCE(n.applied_node_id,0)=? OR (n.enabled=1 AND COALESCE(n.desired_node_id,0)=?))`, nodeID, now.UnixMilli(), nodeID, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deadlines := make(map[int64]int64)
	for rows.Next() {
		var siteID, deadline int64
		if err := rows.Scan(&siteID, &deadline); err != nil {
			return nil, err
		}
		deadlines[siteID] = deadline
	}
	return deadlines, rows.Err()
}

func validateAgentDNSGraces(config AgentRuntimeConfig) error {
	if len(config.DNSGraceDeadlines) > len(config.Routes) {
		return errors.New("Agent DNS grace references an unassigned site")
	}
	assigned := make(map[int64]struct{}, len(config.Routes))
	for _, route := range config.Routes {
		assigned[route.SiteID] = struct{}{}
	}
	for siteID, deadline := range config.DNSGraceDeadlines {
		if siteID <= 0 || deadline <= 0 {
			return errors.New("Agent DNS grace deadline is invalid")
		}
		if _, ok := assigned[siteID]; !ok {
			return errors.New("Agent DNS grace references an unassigned site")
		}
	}
	return nil
}

// The Agent uses the same per-request gate as the Controller. A deadline travels
// with a grace-only route and is never recomputed from receipt time, so a lost
// control connection or process restart cannot extend old-entry admission.
func applyAgentDNSGraces(database *DB, identities map[int64]edgeSiteIdentity, config AgentRuntimeConfig) {
	if database == nil || !database.edgeEphemeral {
		return
	}
	next := &controllerNodeAdmissionSnapshot{edgeGrace: make(map[int64]int64)}
	for localID, identity := range identities {
		if deadline := config.DNSGraceDeadlines[identity.centralID]; deadline > 0 {
			next.edgeGrace[localID] = deadline
		}
	}
	database.controllerNodeAdmission.Store(next)
}

func (d *DB) expireSiteNodeDNSGraces(now time.Time) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT DISTINCT node_id FROM site_node_dns_graces WHERE expires_at_ms<=? AND node_id>0", now.UnixMilli())
	if err != nil {
		return err
	}
	var nodeIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		nodeIDs = append(nodeIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE expires_at_ms<=?", now.UnixMilli()); err != nil {
		return err
	}
	if err := markAgentConfigsDirtyForNodeIDsTx(tx, nodeIDs...); err != nil {
		return err
	}
	return d.commitControllerNodeAdmission(tx)
}
