package main

import (
	"errors"
	"fmt"
	"log"
	"time"
)

var errDynamicObservationWriterClosed = errors.New("dynamic observation writer is closed")

type queuedDynamicObservation struct {
	event        dynamicObservationEvent
	observedAtMS int64
}

type dynamicObservationCommandKind uint8

const (
	dynamicObservationCommandWrite dynamicObservationCommandKind = iota
	dynamicObservationCommandRequestLogWrite
	dynamicObservationCommandWatchHistoryWrite
	dynamicObservationCommandAccountRetentionComplete
	dynamicObservationCommandMediaCountsUpdate
	dynamicObservationCommandUserIdentityUpsert
	dynamicObservationCommandSourceNameUpsert
	dynamicObservationCommandFlush
	dynamicObservationCommandClear
	dynamicObservationCommandRequestLogClear
	dynamicObservationCommandWatchHistoryClear
	dynamicObservationCommandWatchHistoryDelete
	dynamicObservationCommandStop
)

type dynamicObservationCommand struct {
	kind         dynamicObservationCommandKind
	event        queuedDynamicObservation
	requestLog   queuedRequestLog
	watchHistory watchHistoryEvent
	retention    accountRetentionCompletionEvent
	mediaCounts  mediaLibraryCountEvent
	userIdentity siteUserIdentityEvent
	sourceName   pathTargetSourceNameEvent
	siteID       int64
	historyID    int64
	result       chan error
}

func (d *DB) sendDynamicObservationControl(kind dynamicObservationCommandKind, siteID int64) error {
	if d == nil {
		return errDynamicObservationWriterClosed
	}
	result := make(chan error, 1)
	command := dynamicObservationCommand{kind: kind, siteID: siteID, result: result}
	d.dynamicObservationGate.RLock()
	if d.dynamicObservationClosed.Load() || d.dynamicObservationQueue == nil {
		d.dynamicObservationGate.RUnlock()
		return errDynamicObservationWriterClosed
	}
	d.dynamicObservationQueue <- command
	d.dynamicObservationGate.RUnlock()
	return <-result
}

func (d *DB) sendDynamicObservationHistoryDelete(historyID int64) error {
	if d == nil {
		return errDynamicObservationWriterClosed
	}
	result := make(chan error, 1)
	command := dynamicObservationCommand{kind: dynamicObservationCommandWatchHistoryDelete, historyID: historyID, result: result}
	d.dynamicObservationGate.RLock()
	if d.dynamicObservationClosed.Load() || d.dynamicObservationQueue == nil {
		d.dynamicObservationGate.RUnlock()
		return errDynamicObservationWriterClosed
	}
	d.dynamicObservationQueue <- command
	d.dynamicObservationGate.RUnlock()
	return <-result
}

func (d *DB) flushDynamicObservations() error {
	return d.sendDynamicObservationControl(dynamicObservationCommandFlush, 0)
}

// flushDynamicObservationsIfSmall keeps interactive reads fresh when only a
// handful of events are pending, while avoiding a synchronous database drain
// during normal playback bursts.
func (d *DB) flushDynamicObservationsIfSmall() error {
	if d == nil || d.dynamicObservationQueue == nil || len(d.dynamicObservationQueue) > 32 {
		return nil
	}
	return d.flushDynamicObservations()
}

func (d *DB) runDynamicObservationWriter() {
	defer close(d.dynamicObservationDone)
	ticker := time.NewTicker(dynamicObservationMaintenanceInterval)
	defer ticker.Stop()
	inboxTicker := time.NewTicker(5 * time.Second)
	defer inboxTicker.Stop()

	batch := make([]queuedDynamicObservation, 0, dynamicObservationBatchSize)
	requestBatch := make([]queuedRequestLog, 0, requestLogBatchSize)
	watchHistoryBatch := make([]watchHistoryEvent, 0, watchHistoryBatchSize)
	var pending dynamicObservationCommand
	hasPending := false
	for {
		var command dynamicObservationCommand
		if hasPending {
			command = pending
			hasPending = false
		} else {
			select {
			case command = <-d.dynamicObservationQueue:
			case <-ticker.C:
				d.drainWatchHistoryInbox(time.Now())
				if err := d.pruneDynamicObservations(); err != nil {
					d.droppedDynamicObservations.Add(1)
					log.Printf("[dynamic-observations] optional retention write failed: %v", err)
				}
				if err := d.pruneRequestLogs(); err != nil {
					d.droppedRequestLogs.Add(1)
					log.Printf("[request-logs] optional retention write failed: %v", err)
				}
				if err := d.pruneWatchHistory(); err != nil {
					log.Printf("[watch-history] optional retention write failed: %v", err)
				} else {
					d.reloadPathTargetSourceNameCache(0)
				}
				if err := d.pruneTrafficLogs(time.Now()); err != nil {
					log.Printf("[traffic] optional retention write failed: %v", err)
				}
				continue
			case <-inboxTicker.C:
				d.drainWatchHistoryInbox(time.Now())
				continue
			case <-d.watchHistoryInboxWake:
				d.drainWatchHistoryInbox(time.Now())
				continue
			}
		}

		if command.kind == dynamicObservationCommandWrite {
			batch = batch[:0]
			batch = append(batch, command.event)
		drainBatch:
			for len(batch) < dynamicObservationBatchSize {
				select {
				case next := <-d.dynamicObservationQueue:
					if next.kind != dynamicObservationCommandWrite {
						pending = next
						hasPending = true
						break drainBatch
					}
					batch = append(batch, next.event)
				default:
					break drainBatch
				}
			}
			skipped, err := d.writeDynamicObservationBatch(batch)
			if err != nil {
				d.droppedDynamicObservations.Add(uint64(len(batch)))
				log.Printf("[dynamic-observations] optional batch write failed: %v", err)
			} else if skipped > 0 {
				d.droppedDynamicObservations.Add(uint64(skipped))
			}
			continue
		}
		if command.kind == dynamicObservationCommandRequestLogWrite {
			requestSettings := d.currentSystemSettings()
			requestBatchLimit := requestSettings.LogBatchSize
			if requestBatchLimit < 1 || requestBatchLimit > requestLogBatchSize {
				requestBatchLimit = requestLogBatchSize
			}
			requestBatch = requestBatch[:0]
			requestBatch = append(requestBatch, command.requestLog)
		drainRequestBatch:
			for len(requestBatch) < requestBatchLimit {
				select {
				case next := <-d.dynamicObservationQueue:
					if next.kind != dynamicObservationCommandRequestLogWrite {
						pending = next
						hasPending = true
						break drainRequestBatch
					}
					requestBatch = append(requestBatch, next.requestLog)
				default:
					break drainRequestBatch
				}
			}
			skipped, err := d.writeRequestLogBatch(requestBatch)
			for attempt := 0; err != nil && attempt < requestSettings.LogRetryCount; attempt++ {
				time.Sleep(time.Duration(requestSettings.LogRetryBackoffMS) * time.Millisecond)
				skipped, err = d.writeRequestLogBatch(requestBatch)
			}
			if err != nil {
				d.droppedRequestLogs.Add(uint64(len(requestBatch)))
				log.Printf("[request-logs] optional batch write failed: %v", err)
			} else if skipped > 0 {
				d.droppedRequestLogs.Add(uint64(skipped))
			}
			continue
		}
		if command.kind == dynamicObservationCommandWatchHistoryWrite {
			watchHistoryBatch = watchHistoryBatch[:0]
			watchHistoryBatch = append(watchHistoryBatch, command.watchHistory)
		drainWatchHistoryBatch:
			for len(watchHistoryBatch) < watchHistoryBatchSize {
				select {
				case next := <-d.dynamicObservationQueue:
					if next.kind != dynamicObservationCommandWatchHistoryWrite {
						pending = next
						hasPending = true
						break drainWatchHistoryBatch
					}
					watchHistoryBatch = append(watchHistoryBatch, next.watchHistory)
				default:
					break drainWatchHistoryBatch
				}
			}
			skipped, err := d.writeWatchHistoryBatch(watchHistoryBatch)
			if err != nil {
				// A transient SQLite failure must not silently discard completed
				// playback sessions. Move valid events to the durable inbox so the
				// maintenance pass can retry them after the database recovers.
				queued, inboxErr := d.persistWatchHistoryInboxBatch(watchHistoryBatch)
				validCount := len(watchHistoryBatch) - skipped
				if validCount < 0 {
					validCount = 0
				}
				if lost := validCount - queued; lost > 0 {
					d.droppedWatchHistory.Add(uint64(lost))
				}
				if inboxErr != nil {
					log.Printf("[watch-history] durable inbox write failed: %v", inboxErr)
				}
				log.Printf("[watch-history] optional batch write failed: %v", err)
			} else if skipped > 0 {
				d.droppedWatchHistory.Add(uint64(skipped))
			}
			continue
		}
		if command.kind == dynamicObservationCommandAccountRetentionComplete {
			updated := false
			result, err := d.db.Exec(`UPDATE sites SET
				account_retention_started_at_ms=?,
				account_retention_last_completed_at_ms=?
				WHERE id=? AND account_retention_days>0 AND account_retention_started_at_ms=?`,
				command.retention.CompletedAtMS,
				command.retention.CompletedAtMS,
				command.retention.SiteID,
				command.retention.ExpectedStartedAtMS,
			)
			if err == nil {
				if rows, rowsErr := result.RowsAffected(); rowsErr == nil {
					updated = rows == 1
				} else {
					err = rowsErr
				}
			}
			if command.retention.Done != nil {
				command.retention.Done(updated && err == nil)
			}
			if err != nil {
				log.Printf("[account-retention] completion write failed: %v", err)
			}
			continue
		}
		if command.kind == dynamicObservationCommandMediaCountsUpdate {
			_, err := d.db.Exec(`UPDATE sites SET
				media_movie_count=?, media_series_count=?, media_episode_count=?, media_count_updated_at_ms=?
				WHERE id=? AND (media_movie_count<>? OR media_series_count<>? OR media_episode_count<>?)`,
				command.mediaCounts.MovieCount,
				command.mediaCounts.SeriesCount,
				command.mediaCounts.EpisodeCount,
				command.mediaCounts.ObservedAtMS,
				command.mediaCounts.SiteID,
				command.mediaCounts.MovieCount,
				command.mediaCounts.SeriesCount,
				command.mediaCounts.EpisodeCount,
			)
			if err != nil {
				log.Printf("[media-library] count update failed: %v", err)
			}
			continue
		}
		if command.kind == dynamicObservationCommandUserIdentityUpsert {
			if err := d.upsertSiteUserIdentity(command.userIdentity); err != nil {
				log.Printf("[user-identity] upsert failed: %v", err)
			}
			continue
		}
		if command.kind == dynamicObservationCommandSourceNameUpsert {
			if err := d.upsertPathTargetSourceName(command.sourceName); err != nil {
				log.Printf("[path-target-source] upsert failed: %v", err)
			}
			continue
		}

		switch command.kind {
		case dynamicObservationCommandFlush:
			d.drainWatchHistoryInbox(time.Now())
			command.result <- nil
		case dynamicObservationCommandClear:
			_, err := d.db.Exec("DELETE FROM dynamic_observations WHERE site_id=?", command.siteID)
			command.result <- err
		case dynamicObservationCommandRequestLogClear:
			_, err := d.db.Exec("DELETE FROM request_logs")
			if err == nil {
				if pruneTx, txErr := d.db.Begin(); txErr == nil {
					if pruneErr := pruneWatchHistorySourcesTx(pruneTx); pruneErr == nil {
						_ = pruneOrphanedSiteUserIdentitiesTx(pruneTx, 0)
						_ = pruneTx.Commit()
					} else {
						_ = pruneTx.Rollback()
					}
				}
				d.reloadPathTargetSourceNameCache(0)
			}
			command.result <- err
		case dynamicObservationCommandWatchHistoryClear:
			clearErr := d.clearWatchHistoryRows(command.siteID)
			if clearErr == nil {
				d.reloadPathTargetSourceNameCache(command.siteID)
			}
			command.result <- clearErr
		case dynamicObservationCommandWatchHistoryDelete:
			deleteErr := d.deleteWatchHistoryRow(command.historyID)
			if deleteErr == nil {
				d.reloadPathTargetSourceNameCache(0)
			}
			command.result <- deleteErr
		case dynamicObservationCommandStop:
			command.result <- nil
			return
		default:
			if command.result != nil {
				command.result <- fmt.Errorf("unknown dynamic observation command")
			}
		}
	}
}
