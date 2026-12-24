package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"golang.org/x/sync/singleflight"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ProxyInstance struct {
	Site      Site
	handler   http.Handler
	server    *http.Server
	listener  net.Listener
	transport *http.Transport
	startedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	// lifecycleMu closes the gate before activeRequests.Wait begins, so no Add
	// can race a drain. Hijacked WebSocket connections are tracked separately
	// because net/http no longer owns them after Hijack.
	lifecycleMu     sync.Mutex
	closing         bool
	activeRequests  sync.WaitGroup
	backgroundWG    sync.WaitGroup
	activeHTTP      map[*http.ResponseController]struct{}
	requestSlots    chan struct{}
	hijackedConns   map[net.Conn]struct{}
	portServing     atomic.Bool
	portServeFailed atomic.Bool
	// trafficMu serializes this instance's traffic state transitions: flush,
	// single-site history snapshot and the live overlay in global snapshots.
	// Lock order is pm.mu -> trafficMu; helpers that take trafficMu (e.g.
	// flushProxyTraffic) must never be called from code that already holds it.
	trafficMu               sync.Mutex
	bytesIn                 atomic.Int64
	bytesOut                atomic.Int64
	cacheBytesOut           atomic.Int64
	cumulativeBytesIn       atomic.Int64
	cumulativeBytesOut      atomic.Int64
	cumulativeCacheBytesOut atomic.Int64
	persistedBytesIn        atomic.Int64
	persistedBytesOut       atomic.Int64
	persistedCacheBytesOut  atomic.Int64
	reqCount                atomic.Int64
	pendingRequests         atomic.Int64
	persistedTraffic        atomic.Int64
	// trafficGeneration backs the flush-generation fallback for controller
	// local instances (no Agent runtime counter). The dashboard trend snapshot
	// uses it to detect a flush that raced its SQLite history read.
	trafficGeneration atomic.Uint64
	// quotaCheckSince is the site-wide byte accumulator for mid-stream quota
	// probes: writers and readers across all concurrent streams share it, so
	// the first stream to push it past quotaCheckBytes performs one shared
	// check instead of each stream maintaining its own 16 MiB blind spot.
	quotaCheckSince                atomic.Int64
	trafficCycleStart              time.Time
	trafficCycleMode               string
	trafficCycleUsage              int64
	trafficCycleNodeGen            uint64
	trafficAckedCumulativeIn       int64
	trafficAckedCumulativeOut      int64
	trafficAckedCumulativeCacheOut int64
	trafficCycleAuthoritative      bool
	// trafficCounter is shared by every bundle that represents the same
	// controller site. Config hot-apply replaces routing bundles while active
	// requests from the old bundle drain; sharing these counters keeps that
	// traffic in one continuous accounting stream.
	trafficCounter *edgeSiteTrafficCounter
	trustedProxies []*net.IPNet
	dynamicState   *dynamicSiteState
	failoverState  *upstreamFailoverState
}

func (inst *ProxyInstance) acquireRequestSlot() bool {
	if inst == nil || inst.requestSlots == nil {
		return true
	}
	select {
	case inst.requestSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (inst *ProxyInstance) releaseRequestSlot() {
	if inst == nil || inst.requestSlots == nil {
		return
	}
	<-inst.requestSlots
}

// edgeSiteTrafficCounter is the stable, per-controller-site counter owned by
// an Agent runtime. It deliberately lives outside ProxyInstance so a routing
// bundle can be replaced without resetting counters or losing bytes from
// requests that are still draining on the previous bundle.
type edgeSiteTrafficCounter struct {
	bytesIn            atomic.Int64
	bytesOut           atomic.Int64
	cacheBytesOut      atomic.Int64
	cumulativeIn       atomic.Int64
	cumulativeOut      atomic.Int64
	cumulativeCacheOut atomic.Int64
	requests           atomic.Int64
	pendingRequest     atomic.Int64
	// flushGeneration advances after a successful persistence transaction. A
	// dashboard trend snapshot uses it to detect a flush that raced its SQLite
	// history read and retries without double-counting the same bytes.
	flushGeneration atomic.Uint64
	// activeRequests tracks handlers admitted across every routing generation
	// for this controller site. It is deliberately separate from pendingRequest,
	// which counts traffic waiting for persistence and may remain non-zero after
	// a request has completed. admissionMu makes slot acquisition/release atomic
	// with the active watermark used by retired-counter GC. retired prevents a
	// handler holding an old generation's pointer from reopening a removed gate.
	admissionMu    sync.Mutex
	retired        bool
	activeRequests atomic.Int64
	requestSlots   chan struct{}
	epoch          uint64
}

func (inst *ProxyInstance) trafficBytesIn() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.bytesIn
	}
	return &inst.bytesIn
}

func (inst *ProxyInstance) trafficBytesOut() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.bytesOut
	}
	return &inst.bytesOut
}

func (inst *ProxyInstance) trafficCumulativeIn() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.cumulativeIn
	}
	return &inst.cumulativeBytesIn
}

func (inst *ProxyInstance) trafficCumulativeOut() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.cumulativeOut
	}
	return &inst.cumulativeBytesOut
}

func (inst *ProxyInstance) trafficCacheBytesOut() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.cacheBytesOut
	}
	return &inst.cacheBytesOut
}

func (inst *ProxyInstance) trafficCumulativeCacheOut() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.cumulativeCacheOut
	}
	return &inst.cumulativeCacheBytesOut
}

// totalPendingBytesOut combines the disjoint proxied outbound counter and
// cache-hit outbound counter into a consistent (totalOut, cacheOut) pair where
// 0 <= cacheOut <= totalOut always holds even under concurrent writers.
func (inst *ProxyInstance) totalPendingBytesOut() (int64, int64) {
	cacheOut := inst.trafficCacheBytesOut().Load()
	return saturatingAddInt64(inst.trafficBytesOut().Load(), cacheOut), cacheOut
}

// totalCumulativeOut combines the disjoint cumulative proxied outbound counter
// and cumulative cache-hit outbound counter into a consistent pair.
func (inst *ProxyInstance) totalCumulativeOut() (int64, int64) {
	cacheOut := inst.trafficCumulativeCacheOut().Load()
	return saturatingAddInt64(inst.trafficCumulativeOut().Load(), cacheOut), cacheOut
}

func (inst *ProxyInstance) trafficRequests() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.requests
	}
	return &inst.reqCount
}

func (inst *ProxyInstance) trafficPendingRequests() *atomic.Int64 {
	if inst != nil && inst.trafficCounter != nil {
		return &inst.trafficCounter.pendingRequest
	}
	return &inst.pendingRequests
}

func (inst *ProxyInstance) trafficFlushGeneration() *atomic.Uint64 {
	if inst == nil {
		return nil
	}
	if inst.trafficCounter != nil {
		return &inst.trafficCounter.flushGeneration
	}
	// Controller-local instances track the flush generation inline so the
	// trend snapshot's retry logic also covers sites without an Agent
	// runtime counter.
	return &inst.trafficGeneration
}

type ProxyManager struct {
	mu                           sync.RWMutex
	lifecycleMu                  sync.Mutex
	proxies                      map[int64]*ProxyInstance
	publicHosts                  map[string]int64
	publicHostModes              map[string]string
	pathPrefixes                 map[string]int64
	upstreamHeaderKey            []byte
	trustedProxies               []*net.IPNet
	hostOnlyIngressSafe          bool
	clientCountries              *clientCountryResolver
	shutdownStarted              atomic.Bool
	database                     *DB
	dynamicRuntime               *dynamicRuntime
	dynamicRouteKey              []byte
	dynamicTransportFactory      dynamicTransportFactory
	pathTargetDialer             dynamicDialContextFunc
	dynamicAvailable             bool
	dynamicPanelHost             string
	dynamicPanelPort             int
	dynamicInterfaceAddrs        dynamicInterfaceAddrsFunc
	assetCache                   *assetCache
	siteTLSConfig                *tls.Config
	accountRetention             *accountRetentionTracker
	trendCacheMu                 sync.Mutex
	trendCache                   map[string]dashboardTrendCacheEntry
	dashboardTrendGroup          singleflight.Group
	dashboardRealtimeMu          sync.RWMutex
	dashboardRealtimePoints      []dashboardTrendPoint
	dashboardRealtimePrev        map[int64]dashboardRealtimeCounter
	dashboardRealtimeNICPrev     map[string]dashboardNICCursor
	dashboardRealtimeLastMS      int64
	dashboardRealtimeEpoch       string
	dashboardRealtimeRevision    uint64
	dashboardRealtimeBillingMode string
	dashboardRealtimeStarted     atomic.Bool
	// dashboardSnapshot is the last process-wide traffic snapshot captured by
	// the realtime sampler. SSE clients read this immutable copy instead of
	// rerunning the full SQLite-backed aggregation for every connection.
	dashboardSnapshotMu sync.RWMutex
	dashboardSnapshot   *TrafficSnapshot
}

// ProxyRuntimeStat is a non-persistent edge snapshot. Node scheduling quotas
// continue to use NIC totals; these per-site counters are telemetry only.
type ProxyRuntimeStat struct {
	SiteID                  int64
	CumulativeBytesIn       int64
	CumulativeBytesOut      int64
	CumulativeCacheBytesOut int64
	Requests                int64
}

func (pm *ProxyManager) ProxyRuntimeStats() []ProxyRuntimeStat {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	stats := make([]ProxyRuntimeStat, 0, len(pm.proxies))
	for _, inst := range pm.proxies {
		if inst == nil || inst.Site.ID <= 0 {
			continue
		}
		totalCumOut, cumCacheOut := inst.totalCumulativeOut()
		stats = append(stats, ProxyRuntimeStat{SiteID: inst.Site.ID, CumulativeBytesIn: inst.trafficCumulativeIn().Load(), CumulativeBytesOut: totalCumOut, CumulativeCacheBytesOut: cumCacheOut, Requests: inst.trafficRequests().Load()})
	}
	return stats
}

// siteIngressClosedError means StopSite passed the irreversible boundary: new
// requests are rejected and listeners are closed, but draining and/or the final
// traffic checkpoint did not finish. Callers must not leave the DB row enabled
// as if the proxy were still serving.
type siteIngressClosedError struct {
	siteID   int64
	drainErr error
	flushErr error
}

func (e *siteIngressClosedError) Error() string {
	switch {
	case e.drainErr != nil && e.flushErr != nil:
		return fmt.Sprintf("site %d ingress closed; drain failed: %v; final traffic flush failed: %v", e.siteID, e.drainErr, e.flushErr)
	case e.drainErr != nil:
		return fmt.Sprintf("site %d ingress closed; drain failed: %v", e.siteID, e.drainErr)
	default:
		return fmt.Sprintf("site %d ingress closed; final traffic flush failed: %v", e.siteID, e.flushErr)
	}
}

func isSiteIngressClosedError(err error) bool {
	var closedErr *siteIngressClosedError
	return errors.As(err, &closedErr)
}

func (inst *ProxyInstance) beginRequest() bool {
	counter := inst.trafficCounter
	if counter != nil {
		counter.admissionMu.Lock()
		if counter.retired {
			counter.admissionMu.Unlock()
			return false
		}
	}
	if !inst.acquireRequestSlot() {
		if counter != nil {
			counter.admissionMu.Unlock()
		}
		return false
	}
	inst.lifecycleMu.Lock()
	if inst.closing {
		inst.lifecycleMu.Unlock()
		inst.releaseRequestSlot()
		if counter != nil {
			counter.admissionMu.Unlock()
		}
		return false
	}
	inst.activeRequests.Add(1)
	if counter != nil {
		counter.activeRequests.Add(1)
	}
	inst.lifecycleMu.Unlock()
	if counter != nil {
		counter.admissionMu.Unlock()
	}
	return true
}

func (inst *ProxyInstance) endRequest() {
	counter := inst.trafficCounter
	if counter != nil {
		counter.admissionMu.Lock()
	}
	inst.releaseRequestSlot()
	if counter != nil {
		counter.activeRequests.Add(-1)
		counter.admissionMu.Unlock()
	}
	inst.activeRequests.Done()
}

func (inst *ProxyInstance) beginHTTPRequest(w http.ResponseWriter) (*http.ResponseController, bool) {
	controller := http.NewResponseController(w)
	counter := inst.trafficCounter
	if counter != nil {
		counter.admissionMu.Lock()
		if counter.retired {
			counter.admissionMu.Unlock()
			return nil, false
		}
	}
	if !inst.acquireRequestSlot() {
		if counter != nil {
			counter.admissionMu.Unlock()
		}
		return nil, false
	}
	inst.lifecycleMu.Lock()
	if inst.closing {
		inst.lifecycleMu.Unlock()
		inst.releaseRequestSlot()
		if counter != nil {
			counter.admissionMu.Unlock()
		}
		return nil, false
	}
	if inst.activeHTTP == nil {
		inst.activeHTTP = make(map[*http.ResponseController]struct{})
	}
	inst.activeHTTP[controller] = struct{}{}
	inst.activeRequests.Add(1)
	if counter != nil {
		counter.activeRequests.Add(1)
	}
	inst.lifecycleMu.Unlock()
	if counter != nil {
		counter.admissionMu.Unlock()
	}
	return controller, true
}

func (inst *ProxyInstance) endHTTPRequest(controller *http.ResponseController) {
	counter := inst.trafficCounter
	if counter != nil {
		counter.admissionMu.Lock()
	}
	inst.lifecycleMu.Lock()
	delete(inst.activeHTTP, controller)
	inst.lifecycleMu.Unlock()
	// Return capacity before lowering the stable counter watermark. Retired
	// counter GC holds admissionMu while checking both values, so it cannot
	// replace this semaphore in the middle of request completion.
	inst.releaseRequestSlot()
	if counter != nil {
		counter.activeRequests.Add(-1)
		counter.admissionMu.Unlock()
	}
	inst.activeRequests.Done()
}

func (inst *ProxyInstance) isAccepting() bool {
	inst.lifecycleMu.Lock()
	defer inst.lifecycleMu.Unlock()
	return !inst.closing
}

// isOperational distinguishes an open lifecycle gate from a usable ingress.
// Host-capable instances remain reachable through the shared panel listener;
// port-only instances are operational only while their dedicated Serve loop is
// actually alive.
func (inst *ProxyInstance) isOperational() bool {
	if !inst.isAccepting() {
		return false
	}
	return ingressUsesPanel(inst.Site.IngressMode) || !inst.portServeFailed.Load()
}

func (inst *ProxyInstance) trackHijackedConn(conn net.Conn) bool {
	inst.lifecycleMu.Lock()
	defer inst.lifecycleMu.Unlock()
	if inst.closing {
		return false
	}
	if inst.hijackedConns == nil {
		inst.hijackedConns = make(map[net.Conn]struct{})
	}
	inst.hijackedConns[conn] = struct{}{}
	return true
}

func (inst *ProxyInstance) untrackHijackedConn(conn net.Conn) {
	inst.lifecycleMu.Lock()
	delete(inst.hijackedConns, conn)
	inst.lifecycleMu.Unlock()
}

func (inst *ProxyInstance) shutdown(ctx context.Context) error {
	inst.lifecycleMu.Lock()
	if !inst.closing {
		inst.closing = true
		if inst.cancel != nil {
			inst.cancel()
		}
	}
	connections := make([]net.Conn, 0, len(inst.hijackedConns))
	for conn := range inst.hijackedConns {
		connections = append(connections, conn)
	}
	// Shared-host sites run on the panel server, so their listener/server cannot
	// be closed per site. Set deadlines while holding lifecycleMu: a handler
	// cannot unregister and let its connection be reused by another Host between
	// the active check and the deadline change.
	expired := time.Unix(1, 0)
	for controller := range inst.activeHTTP {
		_ = controller.SetReadDeadline(expired)
		_ = controller.SetWriteDeadline(expired)
	}
	inst.lifecycleMu.Unlock()

	if inst.listener != nil {
		_ = inst.listener.Close()
	}
	if inst.server != nil {
		_ = inst.server.Close()
	}
	if inst.transport != nil {
		inst.transport.CloseIdleConnections()
	}
	for _, conn := range connections {
		_ = conn.Close()
	}

	drained := make(chan struct{})
	go func() {
		inst.activeRequests.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		inst.backgroundWG.Wait()
		if inst.dynamicState != nil {
			inst.dynamicState.close()
		}
		return nil
	case <-ctx.Done():
		if inst.dynamicState != nil {
			inst.dynamicState.close()
		}
		return ctx.Err()
	}
}

// drain stops new requests while preserving the instance context for requests
// already in flight. Agent hot reloads use this path; shutdown remains the
// immediate cancellation path for explicit service stops.
func (inst *ProxyInstance) drain(ctx context.Context) error {
	inst.lifecycleMu.Lock()
	inst.closing = true
	connections := make([]net.Conn, 0, len(inst.hijackedConns))
	for conn := range inst.hijackedConns {
		connections = append(connections, conn)
	}
	inst.lifecycleMu.Unlock()

	if inst.listener != nil {
		_ = inst.listener.Close()
	}
	if inst.transport != nil {
		inst.transport.CloseIdleConnections()
	}

	drained := make(chan struct{})
	go func() {
		inst.activeRequests.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		if inst.server != nil {
			_ = inst.server.Close()
		}
		if inst.cancel != nil {
			inst.cancel()
		}
		inst.backgroundWG.Wait()
		if inst.dynamicState != nil {
			inst.dynamicState.close()
		}
		return nil
	case <-ctx.Done():
		// Force cancellation only after the grace period expires.
		inst.lifecycleMu.Lock()
		if inst.cancel != nil {
			inst.cancel()
		}
		expired := time.Unix(1, 0)
		for controller := range inst.activeHTTP {
			_ = controller.SetReadDeadline(expired)
			_ = controller.SetWriteDeadline(expired)
		}
		inst.lifecycleMu.Unlock()
		if inst.server != nil {
			_ = inst.server.Close()
		}
		for _, conn := range connections {
			_ = conn.Close()
		}
		// No new request can be added after closing is set. Wait for handlers to
		// observe the cancellation before the hot-reload caller closes the old
		// bundle's database.
		inst.activeRequests.Wait()
		inst.backgroundWG.Wait()
		if inst.dynamicState != nil {
			inst.dynamicState.close()
		}
		return ctx.Err()
	}
}

func NewProxyManager(db *DB, upstreamHeaderKey []byte) *ProxyManager {
	countries := db.managerCountryResolver()
	pm := &ProxyManager{
		proxies:         make(map[int64]*ProxyInstance),
		publicHosts:     make(map[string]int64),
		publicHostModes: make(map[string]string),
		pathPrefixes:    make(map[string]int64),
		dynamicRuntime:  newDynamicRuntime(),
		database:        db,
		clientCountries: countries,
	}
	pm.upstreamHeaderKey = append([]byte(nil), upstreamHeaderKey...)
	pm.accountRetention = newAccountRetentionTracker(db)
	return pm
}

func (pm *ProxyManager) SetAssetCache(cache *assetCache) {
	pm.mu.Lock()
	pm.assetCache = cache
	pm.mu.Unlock()
}

// SetSiteTLSConfig enables TLS on dedicated site listeners when the panel TLS
// certificate is active. Shared-host ingress already uses the panel listener;
// port/both ingress must wrap its own listener as well so
// https://panel.example:PORT works consistently.
func (pm *ProxyManager) SetSiteTLSConfig(config *tls.Config) {
	pm.mu.Lock()
	if config == nil {
		pm.siteTLSConfig = nil
	} else {
		pm.siteTLSConfig = config.Clone()
	}
	pm.mu.Unlock()
}

func (pm *ProxyManager) siteTLSConfigSnapshot() *tls.Config {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if pm.siteTLSConfig == nil {
		return nil
	}
	return pm.siteTLSConfig.Clone()
}

func (pm *ProxyManager) AssetCacheSizes() (map[int64]int64, int64, error) {
	pm.mu.RLock()
	cache := pm.assetCache
	pm.mu.RUnlock()
	if cache == nil {
		return map[int64]int64{}, 0, nil
	}
	return cache.sizeBySite()
}

func (pm *ProxyManager) ClearAssetCache() error {
	pm.mu.RLock()
	cache := pm.assetCache
	pm.mu.RUnlock()
	if cache == nil {
		return nil
	}
	return cache.clear()
}

func (pm *ProxyManager) DynamicDiscoveryAvailable() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.dynamicAvailable
}

func (pm *ProxyManager) buildDynamicSelfTargetPolicy() (*dynamicSelfTargetPolicy, error) {
	pm.mu.RLock()
	available := pm.dynamicAvailable
	panelHost := pm.dynamicPanelHost
	panelPort := pm.dynamicPanelPort
	interfaceAddrs := pm.dynamicInterfaceAddrs
	publicHosts := make([]string, 0, len(pm.publicHosts))
	for host := range pm.publicHosts {
		publicHosts = append(publicHosts, host)
	}
	pm.mu.RUnlock()
	// Generic path-target egress uses the same public-address and self-target
	// boundary as dynamic media capabilities, even when DYNAMIC_ROUTE_KEY is
	// unset and those capabilities are disabled.
	if panelPort < 1 || panelPort > 65535 {
		if available {
			return nil, fmt.Errorf("panel listener port must be between 1 and 65535")
		}
		panelPort = 1
	}
	var sites []Site
	if pm.database != nil {
		var err error
		sites, err = pm.database.ListSites()
		if err != nil {
			return nil, fmt.Errorf("snapshot configured sites for self-target policy: %w", err)
		}
	} else if available {
		return nil, fmt.Errorf("dynamic self-target policy requires proxy manager database state")
	}
	if pm.database == nil {
		for _, host := range publicHosts {
			sites = append(sites, Site{PublicHost: host})
		}
	}
	return newDynamicSelfTargetPolicy(panelHost, panelPort, sites, interfaceAddrs)
}

func (pm *ProxyManager) ConfigureDynamicDiscovery(dynamicKey []byte, panelHost string, panelPort int, interfaceAddrs dynamicInterfaceAddrsFunc) error {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	if len(dynamicKey) != 0 && len(dynamicKey) != sha256.Size {
		return fmt.Errorf("resolved DYNAMIC_ROUTE_KEY has an invalid length")
	}
	pm.mu.Lock()
	pm.dynamicAvailable = len(dynamicKey) == sha256.Size
	pm.dynamicRouteKey = append(pm.dynamicRouteKey[:0], dynamicKey...)
	pm.dynamicPanelHost = panelHost
	pm.dynamicPanelPort = panelPort
	pm.dynamicInterfaceAddrs = interfaceAddrs
	pm.mu.Unlock()
	policy, err := pm.buildDynamicSelfTargetPolicy()
	if err != nil {
		pm.dynamicRuntime.selfTargets.Store(nil)
		pm.mu.Lock()
		pm.dynamicAvailable = false
		pm.mu.Unlock()
		return err
	}
	pm.dynamicRuntime.selfTargets.Store(policy)
	return nil
}

func (pm *ProxyManager) SetTrustedProxies(networks []*net.IPNet) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.trustedProxies = append([]*net.IPNet(nil), networks...)
}

func (pm *ProxyManager) SetHostOnlyIngressSafe(safe bool) {
	pm.mu.Lock()
	pm.hostOnlyIngressSafe = safe
	pm.mu.Unlock()
}

func (pm *ProxyManager) HostOnlyIngressSafe() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.hostOnlyIngressSafe
}

func (pm *ProxyManager) UpstreamHeadersAvailable() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return len(pm.upstreamHeaderKey) == 32
}

func (pm *ProxyManager) validateIngressSafety(mode string) error {
	if mode != ingressModeHost {
		return nil
	}
	pm.mu.RLock()
	safe := pm.hostOnlyIngressSafe
	pm.mu.RUnlock()
	if !safe {
		return errUnsafeHostOnlyIngress
	}
	return nil
}

func (pm *ProxyManager) registerSiteHostLocked(site Site) error {
	desiredHost := ""
	if ingressUsesHost(site.IngressMode) {
		desiredHost = site.PublicHost
		if existing, ok := pm.publicHosts[desiredHost]; ok && existing != site.ID {
			return fmt.Errorf("public_host %s is already assigned to another site", desiredHost)
		}
	}
	desiredPath := ""
	if ingressUsesPath(site.IngressMode) {
		desiredPath = site.PathPrefix
		if existing, ok := pm.pathPrefixes[desiredPath]; ok && existing != site.ID {
			return fmt.Errorf("path_prefix %s is already assigned to another site", desiredPath)
		}
	}
	for host, id := range pm.publicHosts {
		if id == site.ID && host != desiredHost {
			delete(pm.publicHosts, host)
			delete(pm.publicHostModes, host)
		}
	}
	if desiredHost != "" {
		pm.publicHosts[desiredHost] = site.ID
		pm.publicHostModes[desiredHost] = site.IngressMode
	}
	for pathPrefix, id := range pm.pathPrefixes {
		if id == site.ID && pathPrefix != desiredPath {
			delete(pm.pathPrefixes, pathPrefix)
		}
	}
	if desiredPath != "" {
		pm.pathPrefixes[desiredPath] = site.ID
	}
	return nil
}

func (pm *ProxyManager) RegisterSiteHost(site Site) error {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	if pm.shutdownStarted.Load() {
		return errProxyManagerShuttingDown
	}
	publicHost, err := normalizePublicHost(site.PublicHost)
	if err != nil {
		return err
	}
	site.PublicHost = publicHost
	site.PathPrefix, err = normalizePathPrefix(site.PathPrefix)
	if err != nil {
		return err
	}
	site.IngressMode, err = normalizeIngressMode(site.IngressMode, site.PublicHost)
	if err != nil {
		return err
	}
	if site.IngressMode == ingressModePath && site.PathPrefix == "" {
		return fmt.Errorf("path_prefix is required when ingress_mode is path")
	}
	nextSelfTargets, snapshotErr := pm.buildDynamicSelfTargetPolicy()
	pm.mu.Lock()
	err = pm.registerSiteHostLocked(site)
	if err == nil {
		if snapshotErr != nil {
			pm.dynamicRuntime.selfTargets.Store(nil)
		} else {
			pm.dynamicRuntime.selfTargets.Store(nextSelfTargets)
		}
	}
	pm.mu.Unlock()
	if err != nil {
		return err
	}
	if snapshotErr != nil {
		log.Printf("dynamic discovery disabled until the next lifecycle refresh: %v", snapshotErr)
	}
	return nil
}

func (pm *ProxyManager) UnregisterSiteHost(siteID int64) {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	nextSelfTargets, snapshotErr := pm.buildDynamicSelfTargetPolicy()
	pm.mu.Lock()
	for host, id := range pm.publicHosts {
		if id == siteID {
			delete(pm.publicHosts, host)
			delete(pm.publicHostModes, host)
		}
	}
	for pathPrefix, id := range pm.pathPrefixes {
		if id == siteID {
			delete(pm.pathPrefixes, pathPrefix)
		}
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
}

func (pm *ProxyManager) PublicHostHandler(host string) (http.Handler, bool) {
	handler, configured, _ := pm.PublicHostRoute(host)
	return handler, configured
}

func (pm *ProxyManager) PublicHostRoute(host string) (http.Handler, bool, string) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	id, configured := pm.publicHosts[host]
	if !configured {
		return nil, false, ""
	}
	mode := pm.publicHostModes[host]
	inst := pm.proxies[id]
	if inst == nil {
		return nil, true, mode
	}
	return inst.handler, true, mode
}

func (pm *ProxyManager) PublicHostSiteID(host string) (int64, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	id, ok := pm.publicHosts[host]
	return id, ok
}

func (pm *ProxyManager) PathRoute(requestPath string) (http.Handler, string, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	// Selection must be deterministic: Go randomizes map iteration, so with a
	// site registered under an app base (e.g. /emby) plus other path-ingress
	// sites, one request path can match several prefixes via the direct and
	// the /emby- or /jellyfin-embedded forms. The longest effective prefix
	// wins, with the site id as a stable tie-breaker.
	bestPrefix := ""
	bestID := int64(0)
	bestLength := -1
	for prefix, id := range pm.pathPrefixes {
		if ingressPathMatches(requestPath, prefix) {
			if length := len(prefix); length > bestLength || (length == bestLength && (bestID == 0 || id < bestID)) {
				bestPrefix, bestID, bestLength = prefix, id, length
			}
			continue
		}
		if !embeddedIngressPathMatches(requestPath, prefix) {
			continue
		}
		for _, appBase := range []string{"/emby", "/jellyfin"} {
			embedded := appBase + prefix
			if len(requestPath) >= len(embedded) && strings.EqualFold(requestPath[:len(embedded)], embedded) {
				if length := len(embedded); length > bestLength || (length == bestLength && (bestID == 0 || id < bestID)) {
					bestPrefix, bestID, bestLength = prefix, id, length
				}
				break
			}
		}
	}
	if bestLength < 0 {
		return nil, "", false
	}
	inst := pm.proxies[bestID]
	if inst == nil {
		return nil, bestPrefix, true
	}
	return inst.handler, bestPrefix, true
}

func embeddedIngressPathMatches(requestPath, prefix string) bool {
	for _, appBase := range []string{"/emby", "/jellyfin"} {
		embedded := appBase + prefix
		if len(requestPath) >= len(embedded) && strings.EqualFold(requestPath[:len(embedded)], embedded) &&
			(len(requestPath) == len(embedded) || requestPath[len(embedded)] == '/') {
			return true
		}
	}
	return false
}

func (pm *ProxyManager) PathPrefixSiteID(prefix string) (int64, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	id, ok := pm.pathPrefixes[prefix]
	return id, ok
}
