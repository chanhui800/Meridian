package main

import (
	"database/sql"
	"time"
)

type watchMergeRow struct {
	id, start, last, total int64
}

// During an Agent upgrade one upstream play session can be known under two
// session hashes. Only merge active rows for the same site and media item.
func activeWatchAliases(tx *sql.Tx, mediaID int64, event watchHistoryEvent) ([]watchMergeRow, error) {
	rows, err := tx.Query(`SELECT id,started_at_ms,last_seen_at_ms,MAX(0,watched_ms) FROM watch_sessions
		WHERE site_id=? AND media_item_id=? AND play_session_id=? AND session_hash<>?
		AND stopped_at_ms=0 AND completed=0 AND (client_stop_requested_at_ms=0 OR client_stop_requested_at_ms<?)
		AND last_seen_at_ms BETWEEN ? AND ?`, event.SiteID, mediaID, event.PlaySessionID, event.SessionHash,
		event.ObservedAtMS, max(int64(0), event.ObservedAtMS-watchHistoryActiveWindow.Milliseconds()), event.ObservedAtMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []watchMergeRow
	for rows.Next() {
		var row watchMergeRow
		if err := rows.Scan(&row.id, &row.start, &row.last, &row.total); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// Checkpoints store cumulative totals *before* midnight. Sum the checkpoint
// values, not the session totals, and retain the entire amount of any alias
// that ended the previous day. Delete source rows only after the new keys exist.
func mergeWatchAliases(tx *sql.Tx, dst watchMergeRow, aliases []watchMergeRow, loc *time.Location) error {
	byDay := make(map[int64]int64)
	rowCutoffs := make(map[int64]map[int64]int64, len(aliases)+1)
	for _, row := range append(aliases, dst) {
		rows, err := tx.Query(`SELECT day_start_ms,watched_before_ms FROM watch_session_cutoffs WHERE session_id=?`, row.id)
		if err != nil {
			return err
		}
		seen := make(map[int64]int64)
		for rows.Next() {
			var day, prior int64
			if err := rows.Scan(&day, &prior); err != nil {
				rows.Close()
				return err
			}
			seen[day] = prior
			byDay[day] = saturatingAddInt64(byDay[day], prior)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rowCutoffs[row.id] = seen
	}
	for _, alias := range aliases {
		if cut, ok := watchCutoff(alias.last, dst.last, 0, alias.total, loc); ok {
			if _, exists := byDay[cut.startMS]; !exists {
				byDay[cut.startMS] = 0
			}
		}
	}
	for day := range byDay {
		for _, alias := range aliases {
			if alias.last >= day {
				continue
			}
			if _, has := rowCutoffs[alias.id][day]; has {
				continue
			}
			byDay[day] = saturatingAddInt64(byDay[day], alias.total)
		}
	}
	for day, prior := range byDay {
		if _, err := tx.Exec(`INSERT INTO watch_session_cutoffs(session_id,day_start_ms,watched_before_ms) VALUES(?,?,?)
			ON CONFLICT(session_id,day_start_ms) DO UPDATE SET watched_before_ms=excluded.watched_before_ms`, dst.id, day, prior); err != nil {
			return err
		}
	}
	for _, row := range aliases {
		if _, err := tx.Exec(`DELETE FROM watch_sessions WHERE id=?`, row.id); err != nil {
			return err
		}
	}
	return nil
}
