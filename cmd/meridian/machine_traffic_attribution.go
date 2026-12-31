package main

import (
	"context"
	"database/sql"
	"time"
)

// Machine attribution follows the same lifetime as the NIC billing period,
// independent of retention or deletion of the per-site minute ledgers. Keep
// both directions so changing billing mode does not require a history scan.
func ensureMachineAttributionSchema(ctx context.Context, conn *sql.Conn) error {
	backfillNodes := false
	for _, column := range []struct{ table, name, ddl string }{
		{"host_traffic_state", "period_proxy_rx", "ALTER TABLE host_traffic_state ADD COLUMN period_proxy_rx INTEGER NOT NULL DEFAULT 0"},
		{"host_traffic_state", "period_proxy_tx", "ALTER TABLE host_traffic_state ADD COLUMN period_proxy_tx INTEGER NOT NULL DEFAULT 0"},
		{"control_nodes", "period_proxy_rx", "ALTER TABLE control_nodes ADD COLUMN period_proxy_rx INTEGER NOT NULL DEFAULT 0"},
		{"control_nodes", "period_proxy_tx", "ALTER TABLE control_nodes ADD COLUMN period_proxy_tx INTEGER NOT NULL DEFAULT 0"},
		// NULL means the minute has never had retired-node bytes folded into
		// it. Store a separate local subtotal only on mixed/transferred rows.
		{"traffic_logs", "local_bytes_in", "ALTER TABLE traffic_logs ADD COLUMN local_bytes_in INTEGER"},
		{"traffic_logs", "local_bytes_out", "ALTER TABLE traffic_logs ADD COLUMN local_bytes_out INTEGER"},
		{"traffic_logs", "local_cache_out", "ALTER TABLE traffic_logs ADD COLUMN local_cache_out INTEGER"},
	} {
		var found int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, column.table, column.name).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			if _, err := conn.ExecContext(ctx, column.ddl); err != nil {
				return err
			}
			if column.table == "control_nodes" {
				backfillNodes = true
			}
		}
	}
	// Old controller history may include transfers without provenance. Start
	// local period attribution at installation, never infer it from those rows.
	if !backfillNodes {
		return nil
	}
	var haveNodeLedger int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('node_site_traffic_logs') WHERE name='cache_bytes_out'`).Scan(&haveNodeLedger); err != nil || haveNodeLedger == 0 {
		// On a fresh database the node ledger is created later in migration.
		return err
	}
	// Existing nodes can recover only the retained, individually sourced
	// portion of their current cycle. Read once on upgrade, saturating sums
	// in Go rather than risking SQLite integer overflow at startup.
	rows, err := conn.QueryContext(ctx, `SELECT l.node_id,l.bytes_in,l.bytes_out,l.cache_bytes_out
		FROM control_nodes n JOIN node_site_traffic_logs l ON l.node_id=n.id
		WHERE l.recorded_at_ms >= n.cycle_started_at_ms`)
	if err != nil {
		return err
	}
	type counters struct{ rx, tx int64 }
	byNode := make(map[int64]counters)
	for rows.Next() {
		var id, in, out, cached int64
		if err := rows.Scan(&id, &in, &out, &cached); err != nil {
			_ = rows.Close()
			return err
		}
		rx, tx := proxyNICCounters(in, out, cached)
		prev := byNode[id]
		byNode[id] = counters{saturatingAddInt64(prev.rx, rx), saturatingAddInt64(prev.tx, tx)}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for id, value := range byNode {
		if _, err := conn.ExecContext(ctx, `UPDATE control_nodes SET period_proxy_rx=?,period_proxy_tx=? WHERE id=?`, value.rx, value.tx, id); err != nil {
			return err
		}
	}
	return nil
}

// Only call this for actual proxy deltas, in the transaction that accepted
// them. Moving historical minutes between ledgers is not new local traffic.
func addMachineProxyTrafficTx(tx *sql.Tx, nodeID, in, out, cached, atMS int64) error {
	rx, txBytes := proxyNICCounters(in, out, cached)
	if rx == 0 && txBytes == 0 {
		return nil
	}
	const increment = ` SET
		period_proxy_rx=CASE WHEN period_proxy_rx > 9223372036854775807-? THEN 9223372036854775807 ELSE period_proxy_rx+? END,
		period_proxy_tx=CASE WHEN period_proxy_tx > 9223372036854775807-? THEN 9223372036854775807 ELSE period_proxy_tx+? END
		WHERE id=? AND cycle_started_at_ms<=?`
	query, id := `UPDATE control_nodes`+increment, nodeID
	if nodeID == 0 {
		query, id = `UPDATE host_traffic_state`+increment, 1
	}
	_, err := tx.Exec(query, rx, rx, txBytes, txBytes, id, atMS)
	return err
}

// The first writer after midnight may be a local site checkpoint rather than
// a NIC sample. Reset both counters atomically before crediting its delta.
func resetHostTrafficCycleTx(tx *sql.Tx, now time.Time, scheduleTimezone int) error {
	var day int
	var start int64
	if err := tx.QueryRow(`SELECT reset_day,cycle_started_at_ms FROM host_traffic_state WHERE id=1`).Scan(&day, &start); err != nil {
		return err
	}
	if day <= 0 {
		return nil
	}
	due := nodeCycleStart(now, day, scheduleTimezone)
	if start >= due {
		return nil
	}
	_, err := tx.Exec(`UPDATE host_traffic_state SET cycle_started_at_ms=?,alert_cycle_id=NULL,period_rx_bytes=0,period_tx_bytes=0,
		period_proxy_rx=0,period_proxy_tx=0,traffic_manual_offset_bytes=0,updated_at_ms=? WHERE id=1`, due, now.UnixMilli())
	return err
}
