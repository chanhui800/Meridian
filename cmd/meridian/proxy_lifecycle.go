package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

func (pm *ProxyManager) StopSite(id int64) error {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	pm.mu.RLock()
	inst, ok := pm.proxies[id]
	pm.mu.RUnlock()
	if !ok {
		return nil
	}
	// Check persistence before closing any listener or request context. A DB
	// failure therefore leaves a fully usable instance that can be retried.
	// lifecycleMu pins inst, and trafficMu protects its counters without blocking
	// shared-host routing on pm.mu.
	ingressAlreadyClosed := !inst.isAccepting()
	if err := pm.flushProxyTraffic(inst); err != nil {
		if ingressAlreadyClosed {
			return &siteIngressClosedError{siteID: id, flushErr: err}
		}
		return err
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	shutdownErr := inst.shutdown(shutdownCtx)
	shutdownCancel()
	finalFlushErr := pm.flushProxyTraffic(inst)
	if shutdownErr != nil || finalFlushErr != nil {
		// Keep the stopped instance and its pending counters addressable so a
		// subsequent StopSite/GracefulShutdown can retry the final persistence.
		return &siteIngressClosedError{siteID: id, drainErr: shutdownErr, flushErr: finalFlushErr}
	}
	nextSelfTargets, snapshotErr := pm.buildDynamicSelfTargetPolicy()
	pm.mu.Lock()
	if pm.proxies[id] == inst {
		delete(pm.proxies, id)
	}
	if snapshotErr != nil {
		pm.dynamicRuntime.selfTargets.Store(nil)
	} else {
		pm.dynamicRuntime.selfTargets.Store(nextSelfTargets)
	}
	pm.mu.Unlock()
	if snapshotErr != nil {
		log.Printf("dynamic discovery disabled until the next lifecycle refresh: %v", snapshotErr)
	}
	return nil
}

// ForceStopSites closes only the explicitly revoked controller sites. It is
// used for administrative disable/delete and credential revocation; ordinary
// config migration uses DrainShutdown so admitted playback can finish.
func (pm *ProxyManager) ForceStopSites(ctx context.Context, siteIDs map[int64]struct{}) {
	if pm == nil || len(siteIDs) == 0 {
		return
	}
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	pm.mu.RLock()
	targets := make(map[int64]*ProxyInstance)
	for localID, inst := range pm.proxies {
		if inst != nil {
			if _, ok := siteIDs[inst.Site.ID]; ok {
				targets[localID] = inst
			}
		}
	}
	pm.mu.RUnlock()
	for localID, inst := range targets {
		if err := inst.shutdown(ctx); err != nil {
			log.Printf("[%s] forced stop failed: %v", inst.Site.Name, err)
			continue
		}
		pm.mu.Lock()
		if pm.proxies[localID] == inst {
			delete(pm.proxies, localID)
		}
		pm.mu.Unlock()
	}
}

func (pm *ProxyManager) IsRunning(id int64) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	inst, ok := pm.proxies[id]
	return ok && inst.isOperational()
}

func (pm *ProxyManager) StartAllEnabled() (int, error) {
	sites, err := pm.database.ListSites()
	if err != nil {
		return 0, err
	}
	for _, site := range sites {
		if err := pm.RegisterSiteHost(site); err != nil {
			return 0, err
		}
	}
	for _, s := range sites {
		if s.Enabled {
			if err := pm.StartSite(s); err != nil {
				if errors.Is(err, errUnsafeHostOnlyIngress) {
					return len(sites), fmt.Errorf("site %q: %w", s.Name, err)
				}
				log.Printf("[%s] failed to start: %v", s.Name, err)
			}
		}
	}
	return len(sites), nil
}

// FlushTraffic flushes every running instance's pending traffic and request
// count to the DB. It is driven by the periodic ticker: a failed flush restores
// the pending counters and is logged here, so the next tick retries the same
// values.
func (pm *ProxyManager) FlushTraffic() {
	_ = pm.FlushTrafficStrict()
}

// FlushTrafficStrict is used by operations that require a durable snapshot.
// Unlike the periodic best-effort flusher it returns every persistence error
// so callers can abort before taking a backup of incomplete traffic state.
func (pm *ProxyManager) FlushTrafficStrict() error {
	if pm == nil {
		return nil
	}
	pm.mu.RLock()
	instances := make([]*ProxyInstance, 0, len(pm.proxies))
	for _, inst := range pm.proxies {
		instances = append(instances, inst)
	}
	pm.mu.RUnlock()
	var failures []error
	for _, inst := range instances {
		if err := pm.flushProxyTraffic(inst); err != nil {
			log.Printf("[%s] failed to flush traffic: %v", inst.Site.Name, err)
			failures = append(failures, fmt.Errorf("%s: %w", inst.Site.Name, err))
		}
	}
	return errors.Join(failures...)
}

// flushProxyTraffic persists inst's pending bytes and requests into the DB and
// moves the bytes into the persisted baseline. The caller must pin inst through
// lifecycleMu, a pm.mu snapshot, or another stable reference; inst.trafficMu is
// acquired here. On failure the pending counters are fully restored so the next
// flush retries the same values. Never call this while already holding
// inst.trafficMu.
func (pm *ProxyManager) flushProxyTraffic(inst *ProxyInstance) error {
	inst.trafficMu.Lock()
	defer inst.trafficMu.Unlock()
	return pm.flushProxyTrafficLocked(inst)
}

// flushProxyTrafficLocked is the body of flushProxyTraffic and assumes
// inst.trafficMu is held. Order is swap -> DB -> persisted baseline: the
// pending counters are zeroed first, the baseline moves only after the DB
// transaction commits, and all counters are restored verbatim on any error.
func (pm *ProxyManager) flushProxyTrafficLocked(inst *ProxyInstance) error {
	in := inst.trafficBytesIn().Swap(0)
	proxiedOut := inst.trafficBytesOut().Swap(0)
	cacheOut := inst.trafficCacheBytesOut().Swap(0)
	requests := inst.trafficPendingRequests().Swap(0)
	if in == 0 && proxiedOut == 0 && cacheOut == 0 && requests == 0 {
		return nil
	}
	out := saturatingAddInt64(proxiedOut, cacheOut)
	if err := pm.database.addTrafficWithRequestsAndCache(inst.Site.ID, in, out, cacheOut, requests); err != nil {
		inst.trafficBytesIn().Add(in)
		inst.trafficBytesOut().Add(proxiedOut)
		inst.trafficCacheBytesOut().Add(cacheOut)
		inst.trafficPendingRequests().Add(requests)
		return err
	}
	// Saturating arithmetic throughout: these counters are quota inputs, and a
	// wrapped value would read as a small positive number (or a negative one)
	// and silently stop enforcing the limit instead of reporting overflow.
	delta := saturatingAddInt64(in, out)
	inst.persistedTraffic.Store(saturatingAddInt64(inst.persistedTraffic.Load(), delta))
	inst.persistedBytesIn.Store(saturatingAddInt64(inst.persistedBytesIn.Load(), in))
	inst.persistedBytesOut.Store(saturatingAddInt64(inst.persistedBytesOut.Load(), out))
	inst.persistedCacheBytesOut.Store(saturatingAddInt64(inst.persistedCacheBytesOut.Load(), cacheOut))
	inst.Site.TrafficUsed = saturatingAddInt64(inst.Site.TrafficUsed, delta)
	inst.Site.TrafficUsedIn = saturatingAddInt64(inst.Site.TrafficUsedIn, in)
	inst.Site.TrafficUsedOut = saturatingAddInt64(inst.Site.TrafficUsedOut, out)
	inst.Site.TrafficUsedCacheOut = saturatingAddInt64(inst.Site.TrafficUsedCacheOut, cacheOut)
	settings := pm.database.currentSystemSettings()
	cycleStart := trafficCycleStart(time.Now(), settings.TrafficResetDay, timezoneLocation(settings.ScheduleTimezone))
	cycleMode := trafficBillingModeLabel(settings.TrafficBillingMode)
	if !inst.trafficCycleAuthoritative && inst.trafficCycleMode == cycleMode && inst.trafficCycleStart.Equal(cycleStart) {
		inst.trafficCycleUsage = saturatingAddInt64(inst.trafficCycleUsage, trafficBillableBytesWithCache(cycleMode, in, out, cacheOut))
	}
	if generation := inst.trafficFlushGeneration(); generation != nil {
		generation.Add(1)
	}
	return nil
}

// currentTrafficCycleUsage returns one consistent view of the persisted and
// pending usage for the active billing cycle. The persisted portion is loaded
// once per reset boundary, billing-mode change, or remote Agent traffic commit,
// then advanced by successful traffic flushes while trafficMu prevents a
// swap/query race.
func (pm *ProxyManager) currentTrafficCycleUsage(inst *ProxyInstance, now time.Time) (int64, error) {
	inst.trafficMu.Lock()
	defer inst.trafficMu.Unlock()
	// An Agent route carries the Controller's authoritative cycle boundary,
	// billing mode, and persisted baseline. Never replace those values with the
	// Agent's local in-memory database defaults.
	if inst.trafficCycleAuthoritative && (inst.trafficCycleMode == trafficBillingModeOutbound || inst.trafficCycleMode == trafficBillingModeBidirectional) {
		totalCumOut, cumCacheOut := inst.totalCumulativeOut()
		localIn := inst.trafficCumulativeIn().Load() - inst.trafficAckedCumulativeIn
		localOut := totalCumOut - inst.trafficAckedCumulativeOut
		localCacheOut := cumCacheOut - inst.trafficAckedCumulativeCacheOut
		if localIn < 0 {
			localIn = inst.trafficCumulativeIn().Load()
		}
		if localOut < 0 {
			localOut = totalCumOut
		}
		if localCacheOut < 0 {
			localCacheOut = cumCacheOut
		}
		return saturatingAddInt64(inst.trafficCycleUsage, trafficBillableBytesWithCache(inst.trafficCycleMode, localIn, localOut, localCacheOut)), nil
	}
	settings := pm.database.currentSystemSettings()
	cycleStart := trafficCycleStart(now, settings.TrafficResetDay, timezoneLocation(settings.ScheduleTimezone))
	cycleMode := trafficBillingModeLabel(settings.TrafficBillingMode)
	nodeGen := pm.database.nodeTrafficCommitGeneration()
	if inst.trafficCycleMode != cycleMode || !inst.trafficCycleStart.Equal(cycleStart) || inst.trafficCycleNodeGen != nodeGen {
		persisted, err := pm.database.SumTrafficSinceForSite(inst.Site.ID, cycleStart, cycleMode)
		if err != nil {
			return 0, err
		}
		inst.trafficCycleStart = cycleStart
		inst.trafficCycleMode = cycleMode
		inst.trafficCycleUsage = persisted
		inst.trafficCycleNodeGen = nodeGen
		totalCumOut, cumCacheOut := inst.totalCumulativeOut()
		inst.trafficAckedCumulativeIn = inst.trafficCumulativeIn().Load()
		inst.trafficAckedCumulativeOut = totalCumOut
		inst.trafficAckedCumulativeCacheOut = cumCacheOut
	}
	pendingOut, pendingCacheOut := inst.totalPendingBytesOut()
	return saturatingAddInt64(inst.trafficCycleUsage, trafficBillableBytesWithCache(cycleMode, inst.trafficBytesIn().Load(), pendingOut, pendingCacheOut)), nil
}

func (inst *ProxyInstance) persistedDirections() (int64, int64) {
	in, out := inst.persistedBytesIn.Load(), inst.persistedBytesOut.Load()
	if in == 0 && out == 0 && inst.persistedTraffic.Load() > 0 {
		return legacyTrafficDirections(inst.persistedTraffic.Load())
	}
	return in, out
}

func (inst *ProxyInstance) mergedPersistedDirectionsWithCache(site Site) (int64, int64, int64) {
	instIn, instOut := inst.persistedDirections()
	instCacheOut := inst.persistedCacheBytesOut.Load()
	dbIn, dbOut := siteTrafficDirections(site)
	dbCacheOut := site.TrafficUsedCacheOut
	instTotal := saturatingAddInt64(instIn, instOut)
	dbTotal := saturatingAddInt64(dbIn, dbOut)
	if dbTotal > instTotal || (dbTotal == instTotal && (site.TrafficUsedIn > 0 || site.TrafficUsedOut > 0) && inst.persistedBytesIn.Load() == 0 && inst.persistedBytesOut.Load() == 0) {
		// DB has newer persisted traffic (for example committed by an Edge Agent)
		// or exact directional columns where inst only held a legacy total.
		// Catch inst up under trafficMu so subsequent local flushes build on it.
		inst.persistedTraffic.Store(dbTotal)
		inst.persistedBytesIn.Store(dbIn)
		inst.persistedBytesOut.Store(dbOut)
		inst.persistedCacheBytesOut.Store(dbCacheOut)
		return dbIn, dbOut, dbCacheOut
	}
	return instIn, instOut, instCacheOut
}

// sameTrafficMinute reports whether a persisted recorded_at value falls in the
// same wall-clock minute as now. Stored rows are wall-clock values: legacy
// "2006-01-02 15:04:05" rows carry the writer's local time, and the modernc
// SQLite driver re-serializes DATETIME columns as RFC3339 with the stored
// wall clock in UTC (it attaches Z to whatever text was written). The
// year/month/day/hour/minute components of the stored value are therefore compared
// against the current local wall clock, never the instants: an instant-based
// comparison would shift the bucket by the zone offset in non-UTC
// deployments. Values that parse as neither format never match, so a corrupt
// or foreign string cannot swallow pending bytes.
func sameTrafficMinute(recordedAt string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, recordedAt)
	if err != nil {
		if t, err = time.ParseInLocation("2006-01-02 15:04:05", recordedAt, time.Local); err != nil {
			return false
		}
	}
	nowLocal := now.In(time.Local)
	y, m, d := t.Date()
	ny, nm, nd := nowLocal.Date()
	return y == ny && m == nm && d == nd && t.Hour() == nowLocal.Hour() && t.Minute() == nowLocal.Minute()
}

// mergePendingIntoLogs merges live pending bytes and requests into the current-
// minute bucket of the returned log copy: it adds to the existing bucket when
// present, or appends a synthetic bucket with ID 0 when the minute has no bucket
// yet and any pending value is non-zero. All-zero pending values are a no-op.
// The input slice must be a private copy (GetTrafficLogs always returns one).
// The current minute is matched by wall-clock semantics via sameTrafficMinute, so rows
// persisted in either the RFC3339 form the SQLite driver returns or the
// legacy SQL layout merge correctly. The synthetic bucket is built from the
// current local wall minute stamped as UTC, exactly the representation the next
// addTraffic row will carry after the driver re-serializes it, with ID 0.
func mergePendingIntoLogs(logs []TrafficLog, siteID, pendingIn, pendingOut, pendingRequests int64) []TrafficLog {
	return mergePendingIntoLogsWithCacheAt(logs, siteID, pendingIn, pendingOut, 0, pendingRequests, time.Now())
}

func mergePendingIntoLogsWithCache(logs []TrafficLog, siteID, pendingIn, pendingOut, pendingCacheOut, pendingRequests int64) []TrafficLog {
	return mergePendingIntoLogsWithCacheAt(logs, siteID, pendingIn, pendingOut, pendingCacheOut, pendingRequests, time.Now())
}

func mergePendingIntoLogsAt(logs []TrafficLog, siteID, pendingIn, pendingOut, pendingRequests int64, now time.Time) []TrafficLog {
	return mergePendingIntoLogsWithCacheAt(logs, siteID, pendingIn, pendingOut, 0, pendingRequests, now)
}

func mergePendingIntoLogsWithCacheAt(logs []TrafficLog, siteID, pendingIn, pendingOut, pendingCacheOut, pendingRequests int64, now time.Time) []TrafficLog {
	if pendingIn == 0 && pendingOut == 0 && pendingCacheOut == 0 && pendingRequests == 0 {
		return logs
	}
	for i := range logs {
		if sameTrafficMinute(logs[i].RecordedAt, now) {
			logs[i].BytesIn += pendingIn
			logs[i].BytesOut += pendingOut
			logs[i].CacheBytesOut += pendingCacheOut
			logs[i].Requests += pendingRequests
			if logs[i].RecordedAtMS <= 0 {
				logs[i].RecordedAtMS = trafficWallClockMillis(logs[i].RecordedAt)
			}
			return logs
		}
	}
	nowLocal := now.In(time.Local)
	return append(logs, TrafficLog{
		ID:            0,
		SiteID:        siteID,
		BytesIn:       pendingIn,
		BytesOut:      pendingOut,
		CacheBytesOut: pendingCacheOut,
		Requests:      pendingRequests,
		RecordedAt:    time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), nowLocal.Hour(), nowLocal.Minute(), 0, 0, time.UTC).Format(time.RFC3339),
		RecordedAtMS:  time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), nowLocal.Hour(), nowLocal.Minute(), 0, 0, time.Local).UnixMilli(),
	})
}

// SiteTrafficHistory captures a single site's traffic history as a consistent
// point-in-time view: the DB log window plus live pending bytes and requests
// merged into the returned copy's current-minute bucket, alongside the authoritative live
// state. For a running site the DB read and the live counters happen under
// inst.trafficMu (with pm.mu held read-only to pin the instance), so the view
// never interleaves with a concurrent flush.
func (pm *ProxyManager) SiteTrafficHistory(site Site, hours int) (*TrafficHistory, error) {
	billingMode := pm.database.currentSystemSettings().TrafficBillingMode
	persistedIn, persistedOut := siteTrafficDirections(site)
	snap := SiteTraffic{
		ID:               site.ID,
		Name:             site.Name,
		TrafficQuota:     site.TrafficQuota,
		PersistedTraffic: trafficBillableBytesWithCache(billingMode, persistedIn, persistedOut, site.TrafficUsedCacheOut),
		TrafficUsed:      trafficBillableBytesWithCache(billingMode, persistedIn, persistedOut, site.TrafficUsedCacheOut),
	}
	// An applied Agent is the runtime authority for the site. Keep the
	// per-site history endpoint on the same model as dashboard/overview instead
	// of falling back to a stale controller-local proxy instance.
	nodeLive, err := pm.database.NodeSiteLiveTrafficSnapshot(time.Now())
	if err != nil {
		return nil, err
	}
	if remote, ok := nodeLive[site.ID]; ok {
		logs, err := pm.database.GetTrafficLogs(site.ID, hours)
		if err != nil {
			return nil, err
		}
		snap.Running = remote.Running
		snap.CumulativeBytesIn = remote.CumulativeBytesIn
		snap.CumulativeBytesOut = remote.CumulativeBytesOut
		snap.CumulativeCacheBytesOut = remote.CumulativeCacheBytesOut
		snap.Requests = remote.Requests
		snap.SampledAtMS = remote.SampledAtMS
		snap.CacheSizeBytes = remote.CacheSizeBytes
		snap.AgentRuntime = true
		return &TrafficHistory{Snapshot: snap, Logs: logs, BillingMode: billingMode}, nil
	}

	pm.mu.RLock()
	inst, present := pm.proxies[site.ID]
	if !present {
		pm.mu.RUnlock()
		logs, err := pm.database.GetTrafficLogs(site.ID, hours)
		if err != nil {
			return nil, err
		}
		return &TrafficHistory{Snapshot: snap, Logs: logs, BillingMode: billingMode}, nil
	}
	// pm.mu -> trafficMu lock order. trafficMu stays held across the DB read
	// so the logs and the live counters describe the same instant.
	inst.trafficMu.Lock()
	defer inst.trafficMu.Unlock()
	defer pm.mu.RUnlock()

	logs, err := pm.database.GetTrafficLogs(site.ID, hours)
	if err != nil {
		return nil, err
	}
	snap.Running = inst.isOperational()
	mergedIn, mergedOut, mergedCacheOut := inst.mergedPersistedDirectionsWithCache(site)
	snap.PersistedTraffic = trafficBillableBytesWithCache(billingMode, mergedIn, mergedOut, mergedCacheOut)
	pendingOut, pendingCacheOut := inst.totalPendingBytesOut()
	cumOut, cumCacheOut := inst.totalCumulativeOut()
	snap.BytesIn = inst.trafficBytesIn().Load()
	snap.BytesOut = pendingOut
	snap.CacheBytesOut = pendingCacheOut
	snap.CumulativeBytesIn = inst.trafficCumulativeIn().Load()
	snap.CumulativeBytesOut = cumOut
	snap.CumulativeCacheBytesOut = cumCacheOut
	snap.TrafficUsed = snap.PersistedTraffic + trafficBillableBytesWithCache(billingMode, snap.BytesIn, snap.BytesOut, snap.CacheBytesOut)
	snap.Requests = inst.trafficRequests().Load()
	logs = mergePendingIntoLogsWithCache(logs, site.ID, snap.BytesIn, snap.BytesOut, snap.CacheBytesOut, inst.trafficPendingRequests().Load())
	return &TrafficHistory{Snapshot: snap, Logs: logs, BillingMode: billingMode}, nil
}

// overlaySiteTrafficLocked fills st with the authoritative live per-instance
// state for a running site: persistedTraffic + pending bytes, exactly the same
// merge every traffic view renders. The caller must hold pm.mu (read or
// write); inst.trafficMu is acquired here following the pm.mu -> trafficMu
// lock order, so the overlay never interleaves with a concurrent flush. This
// is the single per-site merge algorithm for all live traffic payloads.
func (pm *ProxyManager) overlaySiteTrafficLocked(s Site, st *SiteTraffic) {
	if inst, ok := pm.proxies[s.ID]; ok {
		inst.trafficMu.Lock()
		st.Running = inst.isOperational()
		persistedIn, persistedOut, persistedCacheOut := inst.mergedPersistedDirectionsWithCache(s)
		billingMode := pm.database.currentSystemSettings().TrafficBillingMode
		st.PersistedTraffic = trafficBillableBytesWithCache(billingMode, persistedIn, persistedOut, persistedCacheOut)
		pendingOut, pendingCacheOut := inst.totalPendingBytesOut()
		cumOut, cumCacheOut := inst.totalCumulativeOut()
		st.BytesIn = inst.trafficBytesIn().Load()
		st.BytesOut = pendingOut
		st.CacheBytesOut = pendingCacheOut
		st.CumulativeBytesIn = inst.trafficCumulativeIn().Load()
		st.CumulativeBytesOut = cumOut
		st.CumulativeCacheBytesOut = cumCacheOut
		st.TrafficUsed = st.PersistedTraffic + trafficBillableBytesWithCache(billingMode, st.BytesIn, st.BytesOut, st.CacheBytesOut)
		st.Requests = inst.trafficRequests().Load()
		inst.trafficMu.Unlock()
	}
}

// LiveSiteTraffic overlays the authoritative live traffic state (persisted
// baseline plus pending bytes, under each instance's trafficMu) onto the given
// DB sites and returns it as a map keyed by site ID. One pm.mu read lock is
// taken for the whole map, so the view is consistent and there is no N+1 lock
// churn; the lock order is pm.mu -> trafficMu.
func (pm *ProxyManager) LiveSiteTraffic(sites []Site) map[int64]SiteTraffic {
	settings := pm.database.currentSystemSettings()
	snapshot, err := pm.dashboardSnapshotWithSites(sites, settings, time.Now())
	if err != nil {
		log.Printf("[traffic] failed to load live site totals: %v", err)
		return make(map[int64]SiteTraffic, len(sites))
	}
	live := make(map[int64]SiteTraffic, len(snapshot.LiveSites))
	for _, site := range snapshot.LiveSites {
		live[site.ID] = site
	}
	return live
}

// dashboardSnapshotFromSites builds the live dashboard payload from one
// already captured site list, grouped persisted totals, and the last Agent
// samples for sites whose applied node is serving them. Keeping the inputs
// explicit lets all dashboard-facing endpoints share one data model.
func (pm *ProxyManager) dashboardSnapshotFromSites(sites []Site, monthlyBySite map[int64]int64, nodeLiveBySite map[int64]NodeSiteLiveTraffic, settings SystemSettings, now time.Time) *TrafficSnapshot {
	billingMode := settings.TrafficBillingMode
	snap := &TrafficSnapshot{
		TotalSites:      len(sites),
		LiveSites:       make([]SiteTraffic, 0, len(sites)),
		BillingMode:     trafficBillingModeLabel(billingMode),
		TrafficResetDay: settings.TrafficResetDay,
		GeneratedAtMS:   now.UnixMilli(),
	}
	for _, value := range monthlyBySite {
		snap.MonthlyTraffic += value
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, s := range sites {
		persistedIn, persistedOut := siteTrafficDirections(s)
		persistedBillable := trafficBillableBytesWithCache(billingMode, persistedIn, persistedOut, s.TrafficUsedCacheOut)
		st := SiteTraffic{
			ID:               s.ID,
			Name:             s.Name,
			TrafficQuota:     s.TrafficQuota,
			MonthlyTraffic:   monthlyBySite[s.ID],
			PersistedTraffic: persistedBillable,
			TrafficUsed:      persistedBillable,
		}
		if s.Enabled {
			snap.OnlineSites++
		}
		if remote, ok := nodeLiveBySite[s.ID]; ok {
			// Once a site is applied to an Agent, that Agent is the authoritative
			// runtime source. Do not overwrite PersistedTraffic with a stale
			// boot-time Controller-local ProxyInstance; DB sites.traffic_used*
			// already reflects every committed Agent report.
			st.Running = remote.Running
			st.CumulativeBytesIn = remote.CumulativeBytesIn
			st.CumulativeBytesOut = remote.CumulativeBytesOut
			st.CumulativeCacheBytesOut = remote.CumulativeCacheBytesOut
			st.Requests = remote.Requests
			st.SampledAtMS = remote.SampledAtMS
			st.AgentSampledAtMS = remote.AgentSampledAtMS
			st.AgentReceivedAtMS = remote.ReceivedAtMS
			st.AgentDownloadBPS = remote.DownloadBPS
			st.AgentUploadBPS = remote.UploadBPS
			st.AgentRateValid = remote.RateValid
			st.AgentRateReceivedAtMS = remote.RateReceivedAtMS
			st.AgentCounterDomain = remote.CounterDomain
			st.AgentNodeID = remote.NodeID
			if remote.ReportSessionID != "" {
				st.AgentReportSessionID = remote.ReportSessionID
				st.AgentCounterEpoch = remote.CounterEpoch
			} else {
				st.AgentReportSessionID = remote.PersistedReportSessionID
				st.AgentCounterEpoch = remote.PersistedCounterEpoch
			}
			// Keep GeneratedAtMS at or ahead of any live Agent sample that
			// arrived concurrently while TrafficSnapshot ran DB queries, so
			// freshness checks never mistake a brand-new sample for future skew.
			if remote.ReceivedAtMS > snap.GeneratedAtMS {
				snap.GeneratedAtMS = remote.ReceivedAtMS
			}
			if remote.RateReceivedAtMS > snap.GeneratedAtMS {
				snap.GeneratedAtMS = remote.RateReceivedAtMS
			}
			st.CacheSizeBytes = remote.CacheSizeBytes
			st.AgentRuntime = true
			st.BytesIn = 0
			st.BytesOut = 0
			st.CacheBytesOut = 0
			st.TrafficUsed = st.PersistedTraffic
		} else {
			pm.overlaySiteTrafficLocked(s, &st)
			// Controller-local pending bytes are not in the monthly query yet;
			// merge them into the current snapshot exactly once.
			pendingBillable := trafficBillableBytesWithCache(billingMode, st.BytesIn, st.BytesOut, st.CacheBytesOut)
			st.MonthlyTraffic = saturatingAddInt64(st.MonthlyTraffic, pendingBillable)
			snap.MonthlyTraffic = saturatingAddInt64(snap.MonthlyTraffic, pendingBillable)
			st.SampledAtMS = now.UnixMilli()
		}
		if st.Running {
			snap.RunningSites++
		}
		snap.TotalTraffic = saturatingAddInt64(snap.TotalTraffic, st.TrafficUsed)
		snap.TotalRequests = saturatingAddInt64(snap.TotalRequests, st.Requests)
		snap.LiveSites = append(snap.LiveSites, st)
	}
	snap.UptimeSeconds = int64(now.Sub(startTime).Seconds())
	if snap.UptimeSeconds < 0 {
		snap.UptimeSeconds = 0
	}
	telemetry := &RealtimeTelemetryStatus{}
	for _, site := range snap.LiveSites {
		if !site.AgentRuntime {
			continue
		}
		telemetry.AgentSites++
		if !site.Running {
			telemetry.StaleSites++
		}
		if site.AgentReceivedAtMS > telemetry.LastReceivedAtMS {
			telemetry.LastReceivedAtMS = site.AgentReceivedAtMS
		}
		if site.AgentSampledAtMS > telemetry.LastSampledAtMS {
			telemetry.LastSampledAtMS = site.AgentSampledAtMS
		}
		if site.AgentReceivedAtMS > 0 {
			delay := now.UnixMilli() - site.AgentReceivedAtMS
			if delay > telemetry.MaxReceiveDelayMS {
				telemetry.MaxReceiveDelayMS = delay
			}
		}
	}
	if telemetry.AgentSites > 0 {
		snap.RealtimeTelemetry = telemetry
	}
	if packet := pm.dashboardRealtimePacketSnapshot(); packet != nil {
		snap.RealtimeTrend = packet.RealtimeTrend
		snap.RealtimeEpoch = packet.RealtimeEpoch
		snap.RealtimeRevision = packet.RealtimeRevision
		snap.RealtimeBaseRevision = packet.RealtimeBaseRevision
		snap.RealtimeUpdates = packet.RealtimeUpdates
	}
	return snap
}

// dashboardSnapshotWithSites captures the single authoritative dashboard
// snapshot. All endpoints pass one site list and timestamp through this
// helper, so Controller and Agent traffic use identical aggregation rules.
func (pm *ProxyManager) dashboardSnapshotWithSites(sites []Site, settings SystemSettings, now time.Time) (*TrafficSnapshot, error) {
	location := timezoneLocation(settings.ScheduleTimezone)
	cycleStart := trafficCycleStart(now, settings.TrafficResetDay, location)
	monthlyBySite, err := pm.database.SumTrafficSinceBySite(cycleStart, settings.TrafficBillingMode)
	if err != nil {
		return nil, err
	}
	_, monthStart, _, _, err := dashboardTrendWindowWithLocation("month", now, time.Time{}, time.Time{}, location)
	if err != nil {
		return nil, err
	}
	var monthlyRequests int64
	var pendingBySite map[int64]dashboardPendingTraffic
	var generations map[int64]uint64
	for attempt := 0; attempt < 3; attempt++ {
		pendingBySite, _, generations, _ = pm.lockLocalDashboardTrendSnapshot(nil, now)
		monthlyRequests, err = pm.database.SumRequestsSince(monthStart)
		if err != nil {
			return nil, err
		}
		if attempt == 2 || pm.dashboardTrendGenerationsMatch(nil, generations) {
			break
		}
	}
	for _, pending := range pendingBySite {
		monthlyRequests = saturatingAddInt64(monthlyRequests, pending.Requests)
	}
	nodeLiveBySite, err := pm.database.NodeSiteLiveTrafficSnapshot(now)
	if err != nil {
		return nil, err
	}
	for _, live := range nodeLiveBySite {
		if pendingRequests := nodeLivePendingRequests(live); pendingRequests > 0 {
			monthlyRequests = saturatingAddInt64(monthlyRequests, pendingRequests)
		}
	}
	snapshot := pm.dashboardSnapshotFromSites(sites, monthlyBySite, nodeLiveBySite, settings, now)
	snapshot.MonthlyRequests = monthlyRequests
	if clusterNIC, nicErr := pm.database.ClusterNICSummary(now); nicErr == nil {
		snapshot.ClusterNIC = &clusterNIC
	}
	return snapshot, nil
}

func nodeLivePendingRequests(live NodeSiteLiveTraffic) int64 {
	if !live.Running {
		return 0
	}
	pendingRequests := live.Requests - live.PersistedRequests
	counterEpochChanged := live.CounterEpoch != 0 && live.PersistedCounterEpoch != 0 && live.CounterEpoch != live.PersistedCounterEpoch
	if (live.ReportSessionID != "" && live.ReportSessionID != live.PersistedReportSessionID) || counterEpochChanged || live.Requests < live.PersistedRequests {
		// A new Agent session or per-site counter epoch restarts the
		// cumulative value. Its live count must be added in full; subtracting
		// the previous watermark would hide requests until the next report.
		pendingRequests = live.Requests
	}
	if pendingRequests < 0 {
		return 0
	}
	return pendingRequests
}

// TrafficSnapshot builds the authoritative global traffic payload: every DB
// site, overlaid with live per-instance state for running sites. Dashboard,
// traffic overview and SSE events all render this single payload.
func (pm *ProxyManager) TrafficSnapshot() (*TrafficSnapshot, error) {
	sites, err := pm.database.ListSites()
	if err != nil {
		return nil, err
	}
	settings := pm.database.currentSystemSettings()
	return pm.dashboardSnapshotWithSites(sites, settings, time.Now())
}

func (pm *ProxyManager) GetRunningCount() int {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	running := 0
	for _, inst := range pm.proxies {
		if inst.isOperational() {
			running++
		}
	}
	return running
}

func (pm *ProxyManager) GetSiteRuntime(id int64) (requests int64, startedAt time.Time, running, portListening bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	inst, ok := pm.proxies[id]
	if !ok {
		return 0, time.Time{}, false, false
	}
	return inst.trafficRequests().Load(), inst.startedAt, inst.isOperational(), inst.portServing.Load()
}

// GracefulShutdown stops all proxies gracefully
func (pm *ProxyManager) GracefulShutdown(ctx context.Context) {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	pm.shutdownStarted.Store(true)
	pm.mu.RLock()
	instances := make(map[int64]*ProxyInstance, len(pm.proxies))
	for id, inst := range pm.proxies {
		instances[id] = inst
	}
	pm.mu.RUnlock()

	type shutdownResult struct {
		id   int64
		inst *ProxyInstance
		err  error
	}
	results := make(chan shutdownResult, len(instances))
	for id, inst := range instances {
		log.Printf("[%s] shutting down...", inst.Site.Name)
		go func(id int64, inst *ProxyInstance) {
			// shutdown closes the request gate and every listener/connection before
			// waiting, so launching all instances in parallel stops every ingress
			// promptly instead of spending the shared deadline site by site.
			results <- shutdownResult{id: id, inst: inst, err: inst.shutdown(ctx)}
		}(id, inst)
	}

	// Capture an early best-effort checkpoint after all shutdowns have started.
	// The final pass below always runs, even when one or more drains time out.
	for _, inst := range instances {
		if err := pm.flushProxyTraffic(inst); err != nil {
			log.Printf("[%s] pre-shutdown traffic flush failed: %v", inst.Site.Name, err)
		}
	}

	drainErrors := make(map[int64]error, len(instances))
	for range instances {
		result := <-results
		drainErrors[result.id] = result.err
		if result.err != nil {
			log.Printf("[%s] shutdown drain failed: %v", result.inst.Site.Name, result.err)
		}
	}

	for id, inst := range instances {
		if err := pm.flushProxyTraffic(inst); err != nil {
			log.Printf("[%s] final shutdown traffic flush failed: %v", inst.Site.Name, err)
			continue
		}
		if drainErrors[id] != nil {
			// Keep a timed-out instance addressable: a caller that does not exit the
			// process may retry and persist counters produced by a late request.
			continue
		}
		pm.mu.Lock()
		if pm.proxies[id] == inst {
			delete(pm.proxies, id)
		}
		pm.mu.Unlock()
	}
}

// DrainShutdown is the hot-reload variant of GracefulShutdown. It closes the
// ingress gate but lets already admitted requests retain their instance context
// until the caller's grace period expires.
func (pm *ProxyManager) DrainShutdown(ctx context.Context) {
	pm.lifecycleMu.Lock()
	pm.shutdownStarted.Store(true)
	pm.mu.RLock()
	instances := make([]*ProxyInstance, 0, len(pm.proxies))
	for _, inst := range pm.proxies {
		instances = append(instances, inst)
	}
	pm.mu.RUnlock()
	pm.lifecycleMu.Unlock()

	results := make(chan error, len(instances))
	for _, inst := range instances {
		go func(value *ProxyInstance) { results <- value.drain(ctx) }(inst)
	}
	for range instances {
		<-results
	}
}
