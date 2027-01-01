package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/websocket"
)

const (
	edgeEventBodyLimit     = 8 << 10
	edgeEventResponseLimit = maxNodeRequestEventResponseBodyBytes
	edgeReportEventLimit   = maxNodeRequestEventsPerReport
	edgeEventQueueLimit    = 8192
)

var errEdgeAgentUpdated = errors.New("Agent binary updated; restarting")

type edgeAgentState struct {
	NodeGUID     string `json:"node_guid"`
	Token        string `json:"agent_token"`
	SessionEpoch int64  `json:"session_epoch,omitempty"`
}

type edgeSiteIdentity struct {
	centralID        int64
	host             string
	playbackRevision string
}

// Best-effort journal writes are coalesced; critical acceptance and ACKs
// always wait for the single writer's durable barrier.
const edgeEventPersistInterval = 2 * time.Second

func decryptEventSpoolEnvelope(version int, nonceText, ciphertextText string, key []byte) ([]byte, error) {
	if version != 1 || len(key) == 0 {
		return nil, errors.New("invalid encrypted spool")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.RawStdEncoding.DecodeString(nonceText)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return nil, errors.New("invalid nonce")
	}
	ciphertext, err := base64.RawStdEncoding.DecodeString(ciphertextText)
	if err != nil {
		return nil, errors.New("invalid ciphertext")
	}
	return gcm.Open(nil, nonce, ciphertext, nil)
}

func newEdgeEventUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func loadOrCreateSpoolKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is the administrator-selected local Agent state directory.
	if err == nil {
		if len(data) != 32 {
			return nil, errors.New("event spool key has an invalid size")
		}
		return append([]byte(nil), data...), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := writePrivateFileAtomic(path, key); err != nil {
		return nil, err
	}
	return key, nil
}

func quarantineEventSpool(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	quarantine := fmt.Sprintf("%s.corrupt.%d", path, time.Now().UnixNano())
	if err := os.Rename(path, quarantine); err != nil {
		return err
	}
	return nil
}

func nodeEventPriority(event NodeRequestEvent) string {
	if event.Priority == nodeEventPriorityCritical || event.Priority == nodeEventPriorityBestEffort {
		return event.Priority
	}
	switch event.ResourceCategory {
	case requestLogCategoryPlayback, requestLogCategoryPlaybackSync, requestLogCategoryMetadata:
		return nodeEventPriorityCritical
	default:
		return nodeEventPriorityBestEffort
	}
}

type edgeSiteStats struct {
	mu    sync.Mutex
	items map[string]NodeSiteStat
}

func (s *edgeSiteStats) record(host string, status int, bytesIn, bytesOut, cumulativeIn, cumulativeOut, requests int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[string]NodeSiteStat)
	}
	value := s.items[host]
	value.Host = host
	value.RequestCount++
	value.LastRequestAtMS = time.Now().UnixMilli()
	value.LastStatus = status
	value.BytesIn += bytesIn
	value.BytesOut += bytesOut
	value.CumulativeBytesIn = cumulativeIn
	value.CumulativeBytesOut = cumulativeOut
	if requests > value.RequestCount {
		value.RequestCount = requests
	}
	s.items[host] = value
}

func (s *edgeSiteStats) snapshot() []NodeSiteStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make([]NodeSiteStat, 0, len(s.items))
	for _, value := range s.items {
		values = append(values, value)
	}
	return values
}

type edgeStatusWriter struct {
	http.ResponseWriter
	status       int
	capture      *bytes.Buffer
	captureLimit int
}

func (w *edgeStatusWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= http.StatusOK || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *edgeStatusWriter) Write(payload []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.capture != nil && w.capture.Len() < w.captureLimit {
		remaining := w.captureLimit - w.capture.Len()
		if remaining > len(payload) {
			remaining = len(payload)
		}
		_, _ = w.capture.Write(payload[:remaining])
	}
	return w.ResponseWriter.Write(payload)
}

func (w *edgeStatusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		flusher.Flush()
	}
}

func (w *edgeStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking is not supported")
	}
	return hijacker.Hijack()
}

func (w *edgeStatusWriter) setHijackedResponseStatus(statusCode int) {
	if statusCode < 100 || statusCode > 599 {
		return
	}
	w.status = statusCode
}

func (w *edgeStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type edgeProxyBundle struct {
	database        *DB
	manager         *ProxyManager
	handler         http.Handler
	localSites      map[int64]edgeSiteIdentity
	cacheNamespaces map[string]string
	// centralSites is keyed by the stable Controller SiteID. localSites is
	// intentionally keyed by the ephemeral in-memory SQLite ID and must never
	// be used for lifecycle checks against Controller IDs.
	centralSites map[int64]struct{}
}

func (b *edgeProxyBundle) localSiteIDForCentral(centralSiteID int64) (int64, bool) {
	if b == nil || centralSiteID <= 0 {
		return 0, false
	}
	for localID, identity := range b.localSites {
		if identity.centralID == centralSiteID {
			return localID, true
		}
	}
	return 0, false
}

func copyWatchHistoryStopsBetweenBundles(fromBundle, toBundle *edgeProxyBundle) {
	if fromBundle == nil || toBundle == nil || fromBundle == toBundle {
		return
	}
	if fromBundle.database == nil || toBundle.database == nil ||
		fromBundle.database.watchHistoryStops == nil || toBundle.database.watchHistoryStops == nil {
		return
	}
	for toLocalID, toIdentity := range toBundle.localSites {
		if toIdentity.centralID <= 0 {
			continue
		}
		if fromLocalID, ok := fromBundle.localSiteIDForCentral(toIdentity.centralID); ok {
			fromBundle.database.watchHistoryStops.copySiteSessions(fromLocalID, toLocalID, toBundle.database.watchHistoryStops)
		}
	}
}

func (r *edgeAgentRuntime) syncWatchHistoryStopProof(centralSiteID int64, sourceBundle *edgeProxyBundle, event watchHistoryEvent) {
	if r == nil || centralSiteID <= 0 {
		return
	}
	r.mu.Lock()
	activeBundle := r.bundle
	r.mu.Unlock()
	if activeBundle == nil || activeBundle == sourceBundle || activeBundle.database == nil || activeBundle.database.watchHistoryStops == nil {
		return
	}
	targetLocalID, ok := activeBundle.localSiteIDForCentral(centralSiteID)
	if !ok {
		return
	}
	remapped := event
	remapped.SiteID = targetLocalID
	activeBundle.database.watchHistoryStops.rememberPlayback(remapped)
}

func (b *edgeProxyBundle) close() {
	if b == nil {
		return
	}
	if b.manager != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		b.manager.GracefulShutdown(ctx)
		cancel()
	}
	if b.database != nil {
		b.database.Close()
	}
}

func (b *edgeProxyBundle) drain(ctx context.Context) {
	if b == nil {
		return
	}
	if b.manager != nil {
		b.manager.DrainShutdown(ctx)
	}
	if b.database != nil {
		b.database.Close()
	}
}

type edgeAgentRuntime struct {
	countryResolverMu             sync.Mutex
	clientCountries               *clientCountryResolver
	assetCache                    *assetCache
	mu                            sync.RWMutex
	lifecycleMu                   sync.Mutex
	drainWG                       sync.WaitGroup
	stateDir                      string
	nodeGUID                      string
	sessionID                     string
	sessionEpoch                  int64
	leaseID                       string
	quiesced                      atomic.Bool
	closing                       atomic.Bool
	revoked                       atomic.Bool
	onQuiescedFlush               func()
	finalFlushOnce                sync.Once
	port                          int
	listenFamily                  string
	handler                       http.Handler
	certificate                   *tls.Certificate
	server                        *http.Server
	bundle                        *edgeProxyBundle
	drainContext                  context.Context
	drainCancel                   context.CancelFunc
	drainingBundles               map[*edgeProxyBundle]struct{}
	appliedHash                   string
	appliedRevision               int64
	clientAccessRevision          int64
	clientAccessHash              string
	clientAccessAttemptedRevision int64
	clientAccessError             string
	telemetrySequence             int64
	siteCounterEpoch              uint64
	siteCounterEpochs             map[int64]uint64
	siteStatsCursor               int64
	liveStatsCursor               int64
	mediaCursor                   int64
	retentionCursor               int64
	cacheClearGeneration          int64
	listenerError                 string
	applyError                    string
	applyErrorAtMS                int64
	applyFailures                 int64
	eventSpoolError               string
	events                        edgeEventStore
	watchHistorySecret            []byte
	// structuredPlaybackEvents is enabled for the production Agent proxy. Its
	// ephemeral database parses playback-sync requests and forwards the
	// resulting WatchHistory event directly, so observe must not enqueue the
	// same request body a second time as a replay event.
	structuredPlaybackEvents atomic.Bool
	stats                    edgeSiteStats
	// telemetrySampleMu serializes the complete snapshot operation shared by
	// the full and lightweight report loops. TelemetrySequence is allocated
	// only after the snapshot is captured while this lock is held, so a larger
	// sequence can never refer to an older counter snapshot.
	telemetrySampleMu   sync.Mutex
	liveRatePrevious    map[int64]edgeLiveRateSample
	billingInterfaces   []string
	supportsNICCounters atomic.Bool
	liveNICMu           sync.Mutex
	liveNICSampler      nicRateSampler
	telemetryMu         sync.Mutex
	mediaCounts         map[int64]NodeMediaCount
	retention           map[int64]NodeRetentionStatus
	observations        []NodeDynamicObservation
	userIdentities      map[userIdentityLookupKey]NodeUserIdentity
	siteReported        map[int64]ProxyRuntimeStat
	trafficCounters     map[int64]*edgeSiteTrafficCounter
	// trafficHosts keeps the Controller host alongside the process-stable
	// counter. A route can disappear from the current bundle while an admitted
	// stream is still draining; its counter must remain reportable.
	trafficHosts     map[int64]string
	resolver         dynamicIPResolver
	transport        dynamicTransportFactory
	pathTargetDialer dynamicDialContextFunc
	listen           func(string, string) (net.Listener, error)
}

// beginBundleDrain rejects new work on an old generation but gives streams
// admitted before a hot apply time to finish. Runtime shutdown/revoke cancels
// this context and therefore remains an immediate security boundary.
func (runtime *edgeAgentRuntime) beginBundleDrain(bundle *edgeProxyBundle) {
	if runtime == nil || bundle == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.drainContext == nil || runtime.drainCancel == nil {
		runtime.drainContext, runtime.drainCancel = context.WithCancel(context.Background())
	}
	if runtime.drainingBundles == nil {
		runtime.drainingBundles = make(map[*edgeProxyBundle]struct{})
	}
	runtime.drainingBundles[bundle] = struct{}{}
	runtime.drainWG.Add(1)
	parent := runtime.drainContext
	runtime.mu.Unlock()
	// Normal drains finish when admitted handlers and final counters are
	// acknowledged. Keep an emergency bound so a wedged handler cannot pin a
	// complete old generation forever or outlive the Controller drain window.
	ctx, cancel := context.WithTimeout(parent, siteNodeDrainWindow)
	go func() {
		defer runtime.drainWG.Done()
		defer cancel()
		bundle.drain(ctx)
		runtime.mu.Lock()
		delete(runtime.drainingBundles, bundle)
		runtime.mu.Unlock()
	}()
}

// forceStopCentralSites applies an explicit revocation to the current bundle
// and every generation that is still draining. A route can be absent from the
// current config while an older generation continues to own live streams.
func (runtime *edgeAgentRuntime) forceStopCentralSites(ctx context.Context, siteIDs []int64, extraBundles ...*edgeProxyBundle) {
	if runtime == nil || len(siteIDs) == 0 {
		return
	}
	wanted := make(map[int64]struct{}, len(siteIDs))
	for _, siteID := range siteIDs {
		if siteID > 0 {
			wanted[siteID] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return
	}
	runtime.mu.RLock()
	bundles := make(map[*edgeProxyBundle]struct{}, len(runtime.drainingBundles)+1)
	if runtime.bundle != nil {
		bundles[runtime.bundle] = struct{}{}
	}
	for bundle := range runtime.drainingBundles {
		bundles[bundle] = struct{}{}
	}
	for _, bundle := range extraBundles {
		if bundle != nil {
			bundles[bundle] = struct{}{}
		}
	}
	runtime.mu.RUnlock()
	for bundle := range bundles {
		if bundle == nil || bundle.manager == nil {
			continue
		}
		localIDs := make(map[int64]struct{})
		for localID, identity := range bundle.localSites {
			if _, ok := wanted[identity.centralID]; ok {
				localIDs[localID] = struct{}{}
			}
		}
		if len(localIDs) > 0 {
			bundle.manager.ForceStopSites(ctx, localIDs)
		}
	}
}

type edgeAgentRuntimeState struct {
	port                 int
	listenFamily         string
	server               *http.Server
	bundle               *edgeProxyBundle
	nodeGUID             string
	appliedHash          string
	appliedRevision      int64
	certificate          *tls.Certificate
	handler              http.Handler
	cacheClearGeneration int64
	siteCounterEpoch     uint64
	siteReported         map[int64]ProxyRuntimeStat
	listenerError        string
}

func (runtime *edgeAgentRuntime) trafficCounterFor(siteID int64, hosts ...string) *edgeSiteTrafficCounter {
	if runtime == nil || siteID <= 0 {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.trafficCounters == nil {
		runtime.trafficCounters = make(map[int64]*edgeSiteTrafficCounter)
	}
	if len(hosts) > 0 && strings.TrimSpace(hosts[0]) != "" {
		if runtime.trafficHosts == nil {
			runtime.trafficHosts = make(map[int64]string)
		}
		runtime.trafficHosts[siteID] = requestPublicHost(hosts[0])
	}
	if counter := runtime.trafficCounters[siteID]; counter != nil {
		return counter
	}
	if runtime.siteCounterEpochs == nil {
		runtime.siteCounterEpochs = make(map[int64]uint64)
	}
	epoch := runtime.siteCounterEpochs[siteID] + 1
	if epoch == 0 {
		epoch = 1
	}
	runtime.siteCounterEpochs[siteID] = epoch
	counter := &edgeSiteTrafficCounter{
		epoch:        epoch,
		requestSlots: make(chan struct{}, maxSiteProxyRequests),
	}
	runtime.trafficCounters[siteID] = counter
	return counter
}

func (runtime *edgeAgentRuntime) queueEvent(event NodeRequestEvent) bool {
	if runtime == nil {
		return false
	}
	if err := runtime.events.add(event); err != nil {
		runtime.mu.Lock()
		runtime.eventSpoolError = err.Error()
		runtime.mu.Unlock()
		return false
	} else {
		runtime.mu.Lock()
		runtime.eventSpoolError = ""
		runtime.mu.Unlock()
		return true
	}
}

func (runtime *edgeAgentRuntime) eventSpoolStatus() (string, int) {
	runtime.mu.RLock()
	errText := runtime.eventSpoolError
	runtime.mu.RUnlock()
	if persistErr := runtime.events.persistenceError(); persistErr != nil {
		errText = persistErr.Error()
	}
	return errText, runtime.events.depth()
}

type edgeTelemetryEvent struct {
	Kind         string
	Media        mediaLibraryCountEvent
	Retention    accountRetentionCompletionEvent
	Observation  dynamicObservationEvent
	UserIdentity siteUserIdentityEvent
}

// edgeTelemetryEventSiteID converts the ephemeral site ID used by the
// Agent's in-memory proxy database back to the stable Controller site ID.
// Runtime routes are rebuilt from every config apply, so their local
// auto-increment IDs must never cross the Agent report boundary.
func edgeTelemetryEventSiteID(event edgeTelemetryEvent, localSites map[int64]edgeSiteIdentity) (edgeTelemetryEvent, bool) {
	var localID int64
	switch event.Kind {
	case "media_counts":
		localID = event.Media.SiteID
	case "retention":
		localID = event.Retention.SiteID
	case "observation":
		localID = event.Observation.SiteID
	case "user_identity":
		localID = event.UserIdentity.SiteID
	default:
		return event, false
	}
	identity, ok := localSites[localID]
	if !ok || identity.centralID <= 0 {
		return event, false
	}
	switch event.Kind {
	case "media_counts":
		event.Media.SiteID = identity.centralID
	case "retention":
		event.Retention.SiteID = identity.centralID
	case "observation":
		event.Observation.SiteID = identity.centralID
	case "user_identity":
		event.UserIdentity.SiteID = identity.centralID
	}
	return event, true
}

func (runtime *edgeAgentRuntime) recordTelemetry(event edgeTelemetryEvent) {
	if runtime == nil {
		return
	}
	runtime.telemetryMu.Lock()
	defer runtime.telemetryMu.Unlock()
	switch event.Kind {
	case "media_counts":
		if runtime.mediaCounts == nil {
			runtime.mediaCounts = make(map[int64]NodeMediaCount)
		}
		current := runtime.mediaCounts[event.Media.SiteID]
		if event.Media.ObservedAtMS >= current.ObservedAtMS {
			runtime.mediaCounts[event.Media.SiteID] = NodeMediaCount{SiteID: event.Media.SiteID, MovieCount: event.Media.MovieCount, SeriesCount: event.Media.SeriesCount, EpisodeCount: event.Media.EpisodeCount, ObservedAtMS: event.Media.ObservedAtMS}
		}
	case "retention":
		if runtime.retention == nil {
			runtime.retention = make(map[int64]NodeRetentionStatus)
		}
		value := NodeRetentionStatus{SiteID: event.Retention.SiteID, ExpectedStartedAtMS: event.Retention.ExpectedStartedAtMS, CompletedAtMS: event.Retention.CompletedAtMS, Done: true}
		if previous, ok := runtime.retention[value.SiteID]; !ok || value.CompletedAtMS >= previous.CompletedAtMS {
			runtime.retention[value.SiteID] = value
		}
	case "observation":
		observation := NodeDynamicObservation{SiteID: event.Observation.SiteID, CanonicalAuthority: event.Observation.CanonicalAuthority, Source: event.Observation.Source, Decision: event.Observation.Decision, ReasonCode: event.Observation.ReasonCode, ObservedAtMS: time.Now().UnixMilli()}
		runtime.observations = append(runtime.observations, observation)
		if len(runtime.observations) > maxNodeTelemetryItemsPerReport*4 {
			runtime.observations = append([]NodeDynamicObservation(nil), runtime.observations[len(runtime.observations)-maxNodeTelemetryItemsPerReport*4:]...)
		}
	case "user_identity":
		if !validSiteUserIdentityEvent(event.UserIdentity) {
			return
		}
		if runtime.userIdentities == nil {
			runtime.userIdentities = make(map[userIdentityLookupKey]NodeUserIdentity)
		}
		key := userIdentityLookupKey{
			siteID:    event.UserIdentity.SiteID,
			sourceKey: event.UserIdentity.SourceKey,
			id:        normalizeEmbyUserID(event.UserIdentity.UserID),
		}
		value := NodeUserIdentity{
			SiteID:       event.UserIdentity.SiteID,
			SourceKey:    event.UserIdentity.SourceKey,
			UserID:       key.id,
			UserName:     sanitizeEmbyUserName(event.UserIdentity.UserName),
			ObservedAtMS: event.UserIdentity.ObservedAtMS,
		}
		if existing, ok := runtime.userIdentities[key]; ok {
			if value.ObservedAtMS >= existing.ObservedAtMS {
				runtime.userIdentities[key] = value
			}
			return
		}
		if len(runtime.userIdentities) >= maxNodeTelemetryItemsPerReport*4 {
			var oldestKey userIdentityLookupKey
			var oldestMS int64
			found := false
			for candidateKey, candidate := range runtime.userIdentities {
				if !found || candidate.ObservedAtMS < oldestMS {
					oldestKey, oldestMS, found = candidateKey, candidate.ObservedAtMS, true
				}
			}
			if found {
				delete(runtime.userIdentities, oldestKey)
			}
		}
		runtime.userIdentities[key] = value
	}
}

type edgeTelemetryPending struct {
	media          []NodeMediaCount
	retention      []NodeRetentionStatus
	observations   []NodeDynamicObservation
	userIdentities []NodeUserIdentity
	mediaOrder     []int64
	retentionOrder []int64
}

func (runtime *edgeAgentRuntime) prepareTelemetry() edgeTelemetryPending {
	if runtime == nil {
		return edgeTelemetryPending{}
	}
	runtime.telemetryMu.Lock()
	defer runtime.telemetryMu.Unlock()
	pending := edgeTelemetryPending{}
	mediaIDs := make([]int64, 0, len(runtime.mediaCounts))
	for siteID := range runtime.mediaCounts {
		mediaIDs = append(mediaIDs, siteID)
	}
	sort.Slice(mediaIDs, func(i, j int) bool { return mediaIDs[i] < mediaIDs[j] })
	mediaStart := telemetryCursorStart(mediaIDs, runtime.mediaCursor)
	for offset := 0; offset < len(mediaIDs) && len(pending.media) < maxNodeTelemetryItemsPerReport; offset++ {
		index := (mediaStart + offset) % len(mediaIDs)
		siteID := mediaIDs[index]
		pending.mediaOrder = append(pending.mediaOrder, siteID)
		pending.media = append(pending.media, runtime.mediaCounts[siteID])
	}
	retentionIDs := make([]int64, 0, len(runtime.retention))
	for siteID := range runtime.retention {
		retentionIDs = append(retentionIDs, siteID)
	}
	sort.Slice(retentionIDs, func(i, j int) bool { return retentionIDs[i] < retentionIDs[j] })
	retentionStart := telemetryCursorStart(retentionIDs, runtime.retentionCursor)
	for offset := 0; offset < len(retentionIDs) && len(pending.retention) < maxNodeTelemetryItemsPerReport; offset++ {
		index := (retentionStart + offset) % len(retentionIDs)
		siteID := retentionIDs[index]
		pending.retentionOrder = append(pending.retentionOrder, siteID)
		pending.retention = append(pending.retention, runtime.retention[siteID])
	}
	end := len(runtime.observations)
	if end > maxNodeTelemetryItemsPerReport {
		end = maxNodeTelemetryItemsPerReport
	}
	pending.observations = append([]NodeDynamicObservation(nil), runtime.observations[:end]...)
	if len(runtime.userIdentities) > 0 {
		identities := make([]NodeUserIdentity, 0, len(runtime.userIdentities))
		for _, value := range runtime.userIdentities {
			identities = append(identities, value)
		}
		sort.Slice(identities, func(i, j int) bool {
			if identities[i].ObservedAtMS != identities[j].ObservedAtMS {
				return identities[i].ObservedAtMS < identities[j].ObservedAtMS
			}
			if identities[i].SiteID != identities[j].SiteID {
				return identities[i].SiteID < identities[j].SiteID
			}
			if identities[i].SourceKey != identities[j].SourceKey {
				return identities[i].SourceKey < identities[j].SourceKey
			}
			return identities[i].UserID < identities[j].UserID
		})
		if len(identities) > maxNodeTelemetryItemsPerReport {
			identities = identities[:maxNodeTelemetryItemsPerReport]
		}
		pending.userIdentities = identities
	}
	return pending
}

func telemetryCursorStart(ids []int64, cursor int64) int {
	if len(ids) == 0 || cursor <= 0 {
		return 0
	}
	for index, siteID := range ids {
		if siteID >= cursor {
			return index
		}
	}
	return 0
}

func acknowledgedSiteIDs(accepted, discarded []int64) map[int64]bool {
	result := make(map[int64]bool, len(accepted)+len(discarded))
	for _, siteID := range accepted {
		if siteID > 0 {
			result[siteID] = true
		}
	}
	for _, siteID := range discarded {
		if siteID > 0 {
			// A discarded item is an explicit, final Controller disposition. It
			// is safe to remove locally; an HTTP success without this field is not.
			result[siteID] = true
		}
	}
	return result
}

func (runtime *edgeAgentRuntime) commitTelemetryWithACK(pending edgeTelemetryPending, mediaACK, retentionACK, observationACK map[int64]bool, userIdentityACK ...map[int64]bool) {
	if runtime == nil {
		return
	}
	runtime.telemetryMu.Lock()
	defer runtime.telemetryMu.Unlock()
	advanceCursor := func(order []int64, acknowledged map[int64]bool) int64 {
		var next int64
		for _, siteID := range order {
			if acknowledged[siteID] {
				next = siteID + 1
			}
		}
		return next
	}
	if next := advanceCursor(pending.mediaOrder, mediaACK); next > 0 {
		runtime.mediaCursor = next
	}
	if next := advanceCursor(pending.retentionOrder, retentionACK); next > 0 {
		runtime.retentionCursor = next
	}
	for _, sent := range pending.media {
		if mediaACK[sent.SiteID] {
			if current, ok := runtime.mediaCounts[sent.SiteID]; ok && current == sent {
				delete(runtime.mediaCounts, sent.SiteID)
			}
		}
	}
	for _, sent := range pending.retention {
		if retentionACK[sent.SiteID] {
			if current, ok := runtime.retention[sent.SiteID]; ok && current == sent {
				delete(runtime.retention, sent.SiteID)
			}
		}
	}
	if len(pending.observations) > 0 && len(runtime.observations) >= len(pending.observations) {
		remaining := runtime.observations[:0]
		for index, current := range runtime.observations {
			if index < len(pending.observations) && current == pending.observations[index] && observationACK[current.SiteID] {
				continue
			}
			remaining = append(remaining, current)
		}
		runtime.observations = append([]NodeDynamicObservation(nil), remaining...)
	}
	if len(pending.userIdentities) > 0 && len(userIdentityACK) > 0 && userIdentityACK[0] != nil {
		ackMap := userIdentityACK[0]
		for _, sent := range pending.userIdentities {
			if !ackMap[sent.SiteID] {
				continue
			}
			key := userIdentityLookupKey{siteID: sent.SiteID, sourceKey: sent.SourceKey, id: sent.UserID}
			if current, ok := runtime.userIdentities[key]; ok && current == sent {
				delete(runtime.userIdentities, key)
			}
		}
	}
}

// commitTelemetry is retained for local diagnostic snapshots and tests. A
// network report must use commitTelemetryWithACK so it cannot silently lose a
// category the Controller did not accept.
func (runtime *edgeAgentRuntime) commitTelemetry(pending edgeTelemetryPending) {
	media := make(map[int64]bool, len(pending.media))
	retention := make(map[int64]bool, len(pending.retention))
	observations := make(map[int64]bool, len(pending.observations))
	userIdentities := make(map[int64]bool, len(pending.userIdentities))
	for _, value := range pending.media {
		media[value.SiteID] = true
	}
	for _, value := range pending.retention {
		retention[value.SiteID] = true
	}
	for _, value := range pending.observations {
		observations[value.SiteID] = true
	}
	for _, value := range pending.userIdentities {
		userIdentities[value.SiteID] = true
	}
	runtime.commitTelemetryWithACK(pending, media, retention, observations, userIdentities)
}

func (runtime *edgeAgentRuntime) telemetrySnapshot() (media []NodeMediaCount, retention []NodeRetentionStatus, observations []NodeDynamicObservation) {
	pending := runtime.prepareTelemetry()
	runtime.commitTelemetry(pending)
	return pending.media, pending.retention, pending.observations
}

type edgeSiteStatsPending struct {
	stats      []NodeSiteStat
	current    map[int64]ProxyRuntimeStat
	final      map[int64]bool
	order      []int64
	nextCursor int64
}

type edgeLiveRateSample struct {
	stat      NodeLiveSiteTraffic
	sampledAt time.Time
}

var errAssetCacheUnavailable = errors.New("asset cache unavailable")

func (runtime *edgeAgentRuntime) collectAssetCacheSizes() (map[int64]int64, error) {
	if runtime == nil {
		return nil, errAssetCacheUnavailable
	}
	runtime.mu.RLock()
	bundle := runtime.bundle
	runtime.mu.RUnlock()
	if bundle == nil || bundle.manager == nil {
		return nil, errAssetCacheUnavailable
	}
	cacheSizes, _, cacheErr := bundle.manager.AssetCacheSizes()
	if cacheErr != nil {
		log.Printf("[agent] read asset cache sizes: %v", cacheErr)
		return nil, cacheErr
	}
	return cacheSizes, nil
}

func (runtime *edgeAgentRuntime) prepareSiteStats() edgeSiteStatsPending {
	cacheSizes, cacheErr := runtime.collectAssetCacheSizes()
	return runtime.prepareSiteStatsWithCacheSizes(cacheSizes, cacheErr)
}

func (runtime *edgeAgentRuntime) prepareSiteStatsWithCacheSizes(cacheSizes map[int64]int64, cacheErr error) edgeSiteStatsPending {
	var pending edgeSiteStatsPending
	if runtime == nil {
		return pending
	}
	runtime.mu.RLock()
	bundle := runtime.bundle
	statsCursor := runtime.siteStatsCursor
	previous := make(map[int64]ProxyRuntimeStat, len(runtime.siteReported))
	for siteID, value := range runtime.siteReported {
		previous[siteID] = value
	}
	counters := make(map[int64]*edgeSiteTrafficCounter, len(runtime.trafficCounters))
	hosts := make(map[int64]string, len(runtime.trafficHosts))
	for siteID, counter := range runtime.trafficCounters {
		counters[siteID] = counter
		hosts[siteID] = runtime.trafficHosts[siteID]
	}
	runtime.mu.RUnlock()

	// Request metadata and cache size belong to the current bundle, but byte
	// counters deliberately do not. The latter are process-stable so a route
	// removed during a draining connection still gets a final report.
	requestStats := runtime.stats.snapshot()
	byHost := make(map[string]NodeSiteStat, len(requestStats))
	for _, value := range requestStats {
		byHost[requestPublicHost(value.Host)] = value
	}
	pending.current = make(map[int64]ProxyRuntimeStat, len(counters))
	pending.final = make(map[int64]bool)
	pending.stats = make([]NodeSiteStat, 0, len(counters))
	centralIDs := make([]int64, 0, len(counters))
	for centralID := range counters {
		centralIDs = append(centralIDs, centralID)
	}
	sort.Slice(centralIDs, func(i, j int) bool { return centralIDs[i] < centralIDs[j] })
	start := telemetryCursorStart(centralIDs, statsCursor)
	for offset := 0; offset < len(centralIDs); offset++ {
		centralID := centralIDs[(start+offset)%len(centralIDs)]
		counter := counters[centralID]
		if len(pending.stats) >= maxNodeSiteStatsPerReport {
			break
		}
		if centralID <= 0 || counter == nil {
			continue
		}
		host := requestPublicHost(hosts[centralID])
		if host == "" {
			continue
		}
		cumulativeCacheOut := counter.cumulativeCacheOut.Load()
		totalCumulativeOut := saturatingAddInt64(counter.cumulativeOut.Load(), cumulativeCacheOut)
		value := ProxyRuntimeStat{
			SiteID:                  centralID,
			Requests:                counter.requests.Load(),
			CumulativeBytesIn:       counter.cumulativeIn.Load(),
			CumulativeBytesOut:      totalCumulativeOut,
			CumulativeCacheBytesOut: cumulativeCacheOut,
		}
		pending.current[centralID] = value
		prior := previous[centralID]
		inDelta, outDelta := value.CumulativeBytesIn-prior.CumulativeBytesIn, value.CumulativeBytesOut-prior.CumulativeBytesOut
		cacheOutDelta := value.CumulativeCacheBytesOut - prior.CumulativeCacheBytesOut
		if inDelta < 0 {
			inDelta = value.CumulativeBytesIn
		}
		if outDelta < 0 {
			outDelta = value.CumulativeBytesOut
		}
		if cacheOutDelta < 0 {
			cacheOutDelta = value.CumulativeCacheBytesOut
		}
		if cacheOutDelta > outDelta {
			cacheOutDelta = outDelta
		}
		observed := byHost[host]
		observed.SiteID = centralID
		observed.Host = host
		observed.RequestCount = value.Requests
		observed.BytesIn, observed.BytesOut, observed.CacheBytesOut = inDelta, outDelta, cacheOutDelta
		observed.CumulativeBytesIn, observed.CumulativeBytesOut, observed.CumulativeCacheBytesOut = value.CumulativeBytesIn, value.CumulativeBytesOut, value.CumulativeCacheBytesOut
		// A removed route is final only after all requests admitted by the old
		// bundle have finished. The Controller uses this marker to retire the
		// corresponding drain generation and ACK the counter before GC.
		if bundle != nil && bundle.centralSites != nil {
			_, stillRouted := bundle.centralSites[centralID]
			observed.Final = !stillRouted && counter.activeRequests.Load() == 0
		}
		observed.CounterEpoch = counter.epoch
		if observed.Final {
			pending.final[centralID] = true
		}
		if cacheErr == nil {
			observed.CacheSizeBytes = cacheSizes[centralID]
			observed.CacheSizeValid = true
		}
		pending.stats = append(pending.stats, observed)
		pending.order = append(pending.order, centralID)
	}
	if len(pending.order) > 0 {
		pending.nextCursor = pending.order[len(pending.order)-1] + 1
	}
	return pending
}

// liveSiteTrafficSnapshot copies only the counters needed by the dashboard.
// It avoids cache sizing, request metadata, telemetry queues, and event
// spooling so a 2-second sample remains cheap and never consumes full-report
// state.
func (runtime *edgeAgentRuntime) liveSiteTrafficSnapshot() []NodeLiveSiteTraffic {
	if runtime == nil {
		return nil
	}
	runtime.mu.RLock()
	ids := make([]int64, 0, len(runtime.trafficCounters))
	for siteID := range runtime.trafficCounters {
		if runtime.bundle != nil && runtime.bundle.centralSites != nil {
			if _, ok := runtime.bundle.centralSites[siteID]; !ok {
				continue
			}
		}
		ids = append(ids, siteID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	cursor := runtime.liveStatsCursor
	var selected []int64
	if len(ids) > maxNodeLiveSitesPerReport {
		start := telemetryCursorStart(ids, cursor)
		selected = make([]int64, 0, maxNodeLiveSitesPerReport)
		for offset := 0; offset < maxNodeLiveSitesPerReport; offset++ {
			selected = append(selected, ids[(start+offset)%len(ids)])
		}
		ids = selected
	}
	result := make([]NodeLiveSiteTraffic, 0, len(ids))
	for _, siteID := range ids {
		counter := runtime.trafficCounters[siteID]
		host := requestPublicHost(runtime.trafficHosts[siteID])
		if counter == nil || host == "" {
			continue
		}
		cumulativeCacheOut := counter.cumulativeCacheOut.Load()
		totalCumulativeOut := saturatingAddInt64(counter.cumulativeOut.Load(), cumulativeCacheOut)
		result = append(result, NodeLiveSiteTraffic{
			SiteID: siteID, Host: host,
			CumulativeBytesIn:       counter.cumulativeIn.Load(),
			CumulativeBytesOut:      totalCumulativeOut,
			CumulativeCacheBytesOut: cumulativeCacheOut,
			Requests:                counter.requests.Load(),
			CounterEpoch:            counter.epoch,
		})
	}
	runtime.mu.RUnlock()
	if len(selected) > 0 {
		runtime.mu.Lock()
		runtime.liveStatsCursor = selected[len(selected)-1] + 1
		runtime.mu.Unlock()
	}
	return result
}

// captureLiveTelemetry keeps rate calculation on the Agent's monotonic clock.
// Network delivery can be delayed or retried without changing the interval
// represented by the sample. Timestamp is captured after acquiring
// telemetrySampleMu so lock wait never skews elapsed time or emits out-of-order
// SampledAtMS values.
func (runtime *edgeAgentRuntime) captureLiveTelemetry() (sequence, sampledAtMS int64, stats []NodeLiveSiteTraffic) {
	if runtime == nil {
		return 0, 0, nil
	}
	runtime.telemetrySampleMu.Lock()
	defer runtime.telemetrySampleMu.Unlock()
	return runtime.captureLiveTelemetryLocked(time.Now())
}

func (runtime *edgeAgentRuntime) captureLiveTelemetryAt(sampledAt time.Time) (sequence, sampledAtMS int64, stats []NodeLiveSiteTraffic) {
	if runtime == nil {
		return 0, 0, nil
	}
	runtime.telemetrySampleMu.Lock()
	defer runtime.telemetrySampleMu.Unlock()
	return runtime.captureLiveTelemetryLocked(sampledAt)
}

func (runtime *edgeAgentRuntime) captureLiveTelemetryLocked(sampledAt time.Time) (sequence, sampledAtMS int64, stats []NodeLiveSiteTraffic) {
	stats = runtime.liveSiteTrafficSnapshot()
	if runtime.liveRatePrevious == nil {
		runtime.liveRatePrevious = make(map[int64]edgeLiveRateSample, len(stats))
	}
	for index := range stats {
		previous, ok := runtime.liveRatePrevious[stats[index].SiteID]
		if !ok {
			continue
		}
		elapsed := sampledAt.Sub(previous.sampledAt).Seconds()
		if elapsed <= 0 || stats[index].CounterEpoch != previous.stat.CounterEpoch || stats[index].CumulativeBytesIn < previous.stat.CumulativeBytesIn || stats[index].CumulativeBytesOut < previous.stat.CumulativeBytesOut {
			continue
		}
		stats[index].UploadBPS = float64(stats[index].CumulativeBytesIn-previous.stat.CumulativeBytesIn) / elapsed
		stats[index].DownloadBPS = float64(stats[index].CumulativeBytesOut-previous.stat.CumulativeBytesOut) / elapsed
		stats[index].RateValid = true
	}
	for _, stat := range stats {
		runtime.liveRatePrevious[stat.SiteID] = edgeLiveRateSample{
			stat:      stat,
			sampledAt: sampledAt,
		}
	}
	runtime.mu.RLock()
	for siteID := range runtime.liveRatePrevious {
		if _, exists := runtime.trafficCounters[siteID]; !exists {
			delete(runtime.liveRatePrevious, siteID)
			continue
		}
		if runtime.bundle != nil && runtime.bundle.centralSites != nil {
			if _, routed := runtime.bundle.centralSites[siteID]; !routed {
				delete(runtime.liveRatePrevious, siteID)
			}
		}
	}
	runtime.mu.RUnlock()
	sequence = runtime.nextTelemetrySequence()
	return sequence, sampledAt.UnixMilli(), stats
}

// sampleTelemetry runs one complete telemetry capture under the shared
// sampler lock and allocates the ordering sequence afterwards. The callback
// must capture all data represented by the sequence before returning.
func (runtime *edgeAgentRuntime) sampleTelemetry(capture func()) (sequence, sampledAtMS int64) {
	if runtime == nil {
		return 0, 0
	}
	runtime.telemetrySampleMu.Lock()
	defer runtime.telemetrySampleMu.Unlock()
	if capture != nil {
		capture()
	}
	sequence = runtime.nextTelemetrySequence()
	sampledAtMS = time.Now().UnixMilli()
	return sequence, sampledAtMS
}

func (runtime *edgeAgentRuntime) setBillingInterfaces(ifaces []string) {
	if runtime == nil {
		return
	}
	normalized, err := normalizeBillingInterfacesList(ifaces)
	if err != nil {
		return
	}
	runtime.mu.Lock()
	runtime.billingInterfaces = normalized
	runtime.mu.Unlock()
}

func (runtime *edgeAgentRuntime) billingInterfacesSnapshot() []string {
	if runtime == nil {
		return nil
	}
	runtime.mu.RLock()
	out := append([]string(nil), runtime.billingInterfaces...)
	runtime.mu.RUnlock()
	return out
}

func (runtime *edgeAgentRuntime) captureLiveNICTelemetry(report *NodeLiveReport) {
	if runtime == nil {
		return
	}
	sample, err := collectHostNICSample(runtime.billingInterfacesSnapshot())
	if err != nil {
		report.CounterEpoch = edgeCounterEpoch(edgeDefaultInterface())
		return
	}
	runtime.fillLiveNICReport(report, sample)
}

func (runtime *edgeAgentRuntime) fillLiveNICReport(report *NodeLiveReport, sample hostNICSample) {
	report.InterfaceName, report.CounterEpoch = sample.InterfaceName, sample.CounterEpoch
	report.RXBytes, report.TXBytes = sample.RXBytes, sample.TXBytes
	if runtime.supportsNICCounters.Load() {
		report.NICCounters = sample.Counters
	}
	runtime.liveNICMu.Lock()
	report.NICDownloadBPS, report.NICUploadBPS, report.NICRateValid = runtime.liveNICSampler.observe(sample, report.SampledAtMS)
	runtime.liveNICMu.Unlock()
}

func (runtime *edgeAgentRuntime) captureFullTelemetry(bootID string, sequence int64) (NodeReport, edgeSiteStatsPending, edgeTelemetryPending, error) {
	if runtime == nil {
		return NodeReport{}, edgeSiteStatsPending{}, edgeTelemetryPending{}, errors.New("nil Agent runtime")
	}
	// Collect host NIC counters, network interfaces (which may wait on IMDS
	// metadata probes), and asset cache sizes outside telemetrySampleMu so
	// 2-second live rate sampling is never stalled behind blocking I/O.
	report, err := edgeCollectWithInterfaces(bootID, sequence, runtime.billingInterfacesSnapshot())
	if err != nil {
		return NodeReport{}, edgeSiteStatsPending{}, edgeTelemetryPending{}, err
	}
	if !runtime.supportsNICCounters.Load() {
		report.NICCounters = nil
	}
	cacheSizes, cacheErr := runtime.collectAssetCacheSizes()
	pendingTelemetry := runtime.prepareTelemetry()

	runtime.telemetrySampleMu.Lock()
	pendingStats := runtime.prepareSiteStatsWithCacheSizes(cacheSizes, cacheErr)
	report.TelemetrySequence = runtime.nextTelemetrySequence()
	report.SampledAtMS = time.Now().UnixMilli()
	runtime.telemetrySampleMu.Unlock()

	report.SiteStats = pendingStats.stats
	report.MediaCounts = pendingTelemetry.media
	report.Retention = pendingTelemetry.retention
	report.Observations = pendingTelemetry.observations
	report.UserIdentities = pendingTelemetry.userIdentities
	return report, pendingStats, pendingTelemetry, nil
}

func (runtime *edgeAgentRuntime) commitSiteStatsWithACK(pending edgeSiteStatsPending, acknowledged map[int64]bool) {
	if runtime == nil || len(pending.current) == 0 {
		return
	}
	runtime.mu.Lock()
	if runtime.siteReported == nil {
		runtime.siteReported = make(map[int64]ProxyRuntimeStat)
	}
	deltas := make(map[int64]ProxyRuntimeStat, len(pending.current))
	for index, siteID := range pending.order {
		if acknowledged[siteID] {
			runtime.siteStatsCursor = pending.order[index] + 1
		}
	}
	for siteID, sent := range pending.current {
		if !acknowledged[siteID] {
			continue
		}
		current := runtime.siteReported[siteID]
		delta := ProxyRuntimeStat{SiteID: siteID}
		if sent.CumulativeBytesIn >= current.CumulativeBytesIn {
			delta.CumulativeBytesIn = sent.CumulativeBytesIn - current.CumulativeBytesIn
		} else {
			delta.CumulativeBytesIn = sent.CumulativeBytesIn
		}
		if sent.CumulativeBytesOut >= current.CumulativeBytesOut {
			delta.CumulativeBytesOut = sent.CumulativeBytesOut - current.CumulativeBytesOut
		} else {
			delta.CumulativeBytesOut = sent.CumulativeBytesOut
		}
		if sent.CumulativeCacheBytesOut >= current.CumulativeCacheBytesOut {
			delta.CumulativeCacheBytesOut = sent.CumulativeCacheBytesOut - current.CumulativeCacheBytesOut
		} else {
			delta.CumulativeCacheBytesOut = sent.CumulativeCacheBytesOut
		}
		if sent.Requests >= current.Requests {
			delta.Requests = sent.Requests - current.Requests
		} else {
			delta.Requests = sent.Requests
		}
		deltas[siteID] = delta
		runtime.siteReported[siteID] = sent
	}
	bundle := runtime.bundle
	reported := make(map[int64]ProxyRuntimeStat, len(deltas))
	for siteID := range deltas {
		reported[siteID] = runtime.siteReported[siteID]
	}
	runtime.mu.Unlock()
	finalAcked := make(map[int64]bool)
	for siteID := range pending.final {
		if acknowledged[siteID] {
			finalAcked[siteID] = true
		}
	}
	if len(finalAcked) > 0 {
		runtime.gcRetiredTrafficCounters(finalAcked)
	}
	// Move the ACK watermark into the live instances immediately. Otherwise a
	// successful report would remain part of the local delta until the next
	// config refresh and could be charged twice against a quota.
	if bundle == nil || bundle.manager == nil {
		return
	}
	bundle.manager.mu.RLock()
	defer bundle.manager.mu.RUnlock()
	for localID, identity := range bundle.localSites {
		stat, ok := reported[identity.centralID]
		if !ok {
			continue
		}
		if inst := bundle.manager.proxies[localID]; inst != nil {
			inst.trafficMu.Lock()
			if inst.trafficCycleAuthoritative {
				delta := deltas[identity.centralID]
				// Rebase the Controller baseline and ACK watermark together.
				// The just-committed report must remain billable immediately;
				// it must not disappear until the next config refresh.
				inst.trafficCycleUsage = saturatingAddInt64(inst.trafficCycleUsage, trafficBillableBytesWithCache(inst.trafficCycleMode, delta.CumulativeBytesIn, delta.CumulativeBytesOut, delta.CumulativeCacheBytesOut))
			}
			inst.trafficAckedCumulativeIn = stat.CumulativeBytesIn
			inst.trafficAckedCumulativeOut = stat.CumulativeBytesOut
			inst.trafficAckedCumulativeCacheOut = stat.CumulativeCacheBytesOut
			inst.trafficMu.Unlock()
		}
	}
}

// gcRetiredTrafficCounters releases process-stable counters only after the
// Controller ACKed their final snapshot and no request remains admitted.
func (runtime *edgeAgentRuntime) gcRetiredTrafficCounters(finalAcked map[int64]bool) {
	if runtime == nil || len(finalAcked) == 0 {
		return
	}
	// apply holds the same lifecycle lock while building and installing a new
	// bundle. This keeps trafficCounterFor from handing a retiring counter to a
	// generation after GC has decided to remove it.
	runtime.lifecycleMu.Lock()
	defer runtime.lifecycleMu.Unlock()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for siteID, counter := range runtime.trafficCounters {
		if !finalAcked[siteID] {
			continue
		}
		if counter == nil {
			continue
		}
		counter.admissionMu.Lock()
		if counter.retired || counter.activeRequests.Load() != 0 || len(counter.requestSlots) != 0 {
			counter.admissionMu.Unlock()
			continue
		}
		if runtime.bundle != nil {
			if _, ok := runtime.bundle.centralSites[siteID]; ok {
				counter.admissionMu.Unlock()
				continue
			}
		}
		reported, ok := runtime.siteReported[siteID]
		cumulativeCacheOut := counter.cumulativeCacheOut.Load()
		totalCumulativeOut := saturatingAddInt64(counter.cumulativeOut.Load(), cumulativeCacheOut)
		if !ok || reported.CumulativeBytesIn != counter.cumulativeIn.Load() || reported.CumulativeBytesOut != totalCumulativeOut || reported.CumulativeCacheBytesOut != cumulativeCacheOut || reported.Requests != counter.requests.Load() {
			counter.admissionMu.Unlock()
			continue
		}
		counter.retired = true
		delete(runtime.trafficCounters, siteID)
		delete(runtime.trafficHosts, siteID)
		delete(runtime.siteReported, siteID)
		counter.admissionMu.Unlock()
	}
}

func (runtime *edgeAgentRuntime) commitSiteStats(pending edgeSiteStatsPending) {
	acknowledged := make(map[int64]bool, len(pending.current))
	for siteID := range pending.current {
		acknowledged[siteID] = true
	}
	runtime.commitSiteStatsWithACK(pending, acknowledged)
}

// syncSiteTrafficLimits updates the live quota baseline without rebuilding
// the proxy bundle. TrafficCycleUsage is Controller-authoritative usage for
// the current billing cycle; keeping it outside the config hash lets normal
// telemetry refresh the quota state without restarting every site.
func (runtime *edgeAgentRuntime) reconcileControllerAckedSiteTraffic(route AgentSiteRoute, currentEpoch uint64, fallback ProxyRuntimeStat) ProxyRuntimeStat {
	acked := fallback
	if runtime == nil || route.SiteID <= 0 || route.TrafficAckedSessionID == "" {
		return acked
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if route.TrafficAckedSessionID != runtime.sessionID {
		return acked
	}
	if route.TrafficAckedCounterEpoch != 0 && currentEpoch != 0 && route.TrafficAckedCounterEpoch != currentEpoch {
		return acked
	}
	if route.TrafficAckedBytesIn > acked.CumulativeBytesIn {
		acked.CumulativeBytesIn = route.TrafficAckedBytesIn
	}
	if route.TrafficAckedBytesOut > acked.CumulativeBytesOut {
		acked.CumulativeBytesOut = route.TrafficAckedBytesOut
	}
	if route.TrafficAckedCacheOut > acked.CumulativeCacheBytesOut {
		acked.CumulativeCacheBytesOut = route.TrafficAckedCacheOut
	}
	if runtime.siteReported == nil {
		runtime.siteReported = make(map[int64]ProxyRuntimeStat)
	}
	existing := runtime.siteReported[route.SiteID]
	if acked.CumulativeBytesIn > existing.CumulativeBytesIn {
		existing.CumulativeBytesIn = acked.CumulativeBytesIn
	}
	if acked.CumulativeBytesOut > existing.CumulativeBytesOut {
		existing.CumulativeBytesOut = acked.CumulativeBytesOut
	}
	if acked.CumulativeCacheBytesOut > existing.CumulativeCacheBytesOut {
		existing.CumulativeCacheBytesOut = acked.CumulativeCacheBytesOut
	}
	existing.SiteID = route.SiteID
	runtime.siteReported[route.SiteID] = existing
	return acked
}

func (runtime *edgeAgentRuntime) syncSiteTrafficLimits(config AgentRuntimeConfig) {
	if runtime == nil {
		return
	}
	runtime.mu.RLock()
	bundle := runtime.bundle
	runtime.mu.RUnlock()
	if bundle == nil || bundle.manager == nil || bundle.database == nil {
		return
	}
	applyAgentRequestLogPolicy(bundle.database, config.RequestLogPolicy)
	applyAgentWatchBanPolicy(bundle.database, config.WatchBanPolicy)
	applyAgentDNSGraces(bundle.database, bundle.localSites, config)
	// The policy has a separate identity and ACK; applying it never changes
	// route revisions or listener generations.
	runtime.syncClientAccessPolicy(config.ClientAccessPolicy)
	runtime.mu.RLock()
	ackedReports := make(map[int64]ProxyRuntimeStat, len(runtime.siteReported))
	for siteID, stat := range runtime.siteReported {
		ackedReports[siteID] = stat
	}
	runtime.mu.RUnlock()
	bundle.manager.mu.RLock()
	defer bundle.manager.mu.RUnlock()
	for _, route := range config.Routes {
		cycleMode := route.TrafficBillingMode
		controllerCycle := cycleMode == trafficBillingModeOutbound || cycleMode == trafficBillingModeBidirectional || route.TrafficCycleStartMS != 0
		if !controllerCycle {
			settings := bundle.database.currentSystemSettings()
			cycleMode = trafficBillingModeLabel(settings.TrafficBillingMode)
		}
		cycleStart := time.Time{}
		if route.TrafficCycleStartMS > 0 {
			cycleStart = time.UnixMilli(route.TrafficCycleStartMS)
		} else if route.TrafficBillingMode == "" {
			// A legacy Controller did not send a cycle marker. Reconstruct the
			// local default only for that wire contract; an empty marker from a
			// current Controller means the configured cycle intentionally has no
			// reset boundary.
			settings := bundle.database.currentSystemSettings()
			cycleStart = trafficCycleStart(time.Now(), settings.TrafficResetDay, timezoneLocation(settings.ScheduleTimezone))
		}
		cycleUsage := route.TrafficCycleUsage
		// Older Controllers did not send a cycle baseline. Preserve their
		// previous behavior as a compatibility fallback; current Controllers
		// always send TrafficCycleStartMS and therefore use the authoritative
		// cycle value above (which may legitimately be zero).
		if route.TrafficCycleStartMS == 0 && route.TrafficBillingMode == "" {
			cycleUsage = route.Site.TrafficUsed
		}
		for localID, identity := range bundle.localSites {
			if identity.centralID != route.SiteID {
				continue
			}
			inst := bundle.manager.proxies[localID]
			if inst == nil {
				continue
			}
			inst.trafficMu.Lock()
			inst.Site.TrafficQuota = route.Site.TrafficQuota
			inst.Site.TrafficUsed = route.Site.TrafficUsed
			inst.Site.TrafficUsedIn = route.Site.TrafficUsedIn
			inst.Site.TrafficUsedOut = route.Site.TrafficUsedOut
			inst.trafficCycleStart = cycleStart
			inst.trafficCycleMode = cycleMode
			inst.trafficCycleUsage = cycleUsage
			inst.trafficCycleAuthoritative = controllerCycle
			var currentEpoch uint64
			if inst.trafficCounter != nil {
				currentEpoch = inst.trafficCounter.epoch
			}
			acked := runtime.reconcileControllerAckedSiteTraffic(route, currentEpoch, ackedReports[route.SiteID])
			inst.trafficAckedCumulativeIn = acked.CumulativeBytesIn
			inst.trafficAckedCumulativeOut = acked.CumulativeBytesOut
			inst.trafficAckedCumulativeCacheOut = acked.CumulativeCacheBytesOut
			inst.trafficMu.Unlock()
			if bundle.manager.accountRetention != nil {
				bundle.manager.accountRetention.SyncSiteCycle(localID, route.Site.AccountRetentionStartedMS, route.Site.AccountRetentionCompletedMS)
			}
		}
	}
}

func (runtime *edgeAgentRuntime) siteStatsSnapshot() []NodeSiteStat {
	pending := runtime.prepareSiteStats()
	runtime.commitSiteStats(pending)
	return pending.stats
}

func edgeDecodeKey(value string) ([]byte, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(decoded) != sha256.Size {
		return nil, errors.New("runtime key is invalid")
	}
	return decoded, nil
}

func edgeMetadataPath(method, path string) bool {
	if method != http.MethodGet {
		return false
	}
	request, err := http.NewRequest(method, "https://edge.invalid"+path, nil) // #nosec G704 -- fixed non-routable host is used only for local path classification.
	return err == nil && isWatchHistoryMetadataRequest(request)
}

func edgePlaybackSyncPath(path string) bool {
	return strings.Contains(strings.ToLower(path), "/sessions/playing")
}

func edgeClientIP(remote string) string {
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}
	return remote
}

func (runtime *edgeAgentRuntime) observe(siteIDs map[string]int64, next http.Handler, probeSecret ...[]byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The scheduler probes this endpoint before a site has been assigned to
		// the node. It still requires the per-node runtime key so the endpoint
		// cannot be used as an unauthenticated public liveness oracle.
		if r.Method == http.MethodGet && r.URL.Path == "/.well-known/meridian-agent-health" {
			if len(probeSecret) == 0 || !hmac.Equal([]byte(strings.TrimSpace(r.Header.Get("X-Meridian-Probe"))), []byte(encodeRuntimeKey(probeSecret[0]))) {
				// Return not-found for unauthenticated probes so the endpoint does
				// not disclose that an Agent is present or reveal its identity.
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		host := requestPublicHost(r.Host)
		siteID := siteIDs[host]
		if siteID == 0 {
			http.Error(w, "site not assigned", http.StatusMisdirectedRequest)
			return
		}
		playbackSync := edgePlaybackSyncPath(r.URL.Path)
		structuredPlayback := playbackSync && runtime.structuredPlaybackEvents.Load()
		var responseCapture bytes.Buffer
		writer := &edgeStatusWriter{ResponseWriter: w}
		if edgeMetadataPath(r.Method, r.URL.Path) {
			r.Header.Set("Accept-Encoding", "identity")
			writer.capture = &responseCapture
			writer.captureLimit = edgeEventResponseLimit
		}
		var requestBody string
		if playbackSync && !structuredPlayback && r.Body != nil && (r.ContentLength < 0 || r.ContentLength <= edgeEventBodyLimit) {
			originalBody := r.Body
			body, err := io.ReadAll(io.LimitReader(originalBody, edgeEventBodyLimit+1))
			// Sampling must never consume bytes that the upstream proxy needs. If
			// the body is too large (or a read fails), put the sampled prefix and
			// unread remainder back before the handler. Oversized bodies simply
			// skip telemetry.
			r.Body = &edgeReplayBody{Reader: io.MultiReader(bytes.NewReader(body), originalBody), Closer: originalBody}
			if err == nil && len(body) <= edgeEventBodyLimit {
				requestBody = string(body)
			}
		}
		next.ServeHTTP(writer, r)
		status := writer.status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		runtime.stats.record(host, status, 0, 0, 0, 0, 0)
		responseBody := ""
		if status >= http.StatusOK && status < http.StatusMultipleChoices && strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "json") {
			responseBody = responseCapture.String()
		}
		if structuredPlayback {
			// The in-process proxy already forwarded one canonical, parsed
			// WatchHistory event through edgeWatchHistorySink. Replaying the raw
			// body here would create a second event with a different fallback
			// identity (the replay has no original RemoteAddr/X-Emby headers),
			// which can result in duplicate active sessions in the Controller.
			return
		}
		authorization := ""
		if playbackSync {
			authorization = r.Header.Get("Authorization")
		}
		if requestBody == "" && responseBody == "" {
			return
		}
		runtime.queueEvent(NodeRequestEvent{
			SiteID: siteID, Host: host, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
			StatusCode: status, ClientIP: edgeClientIP(r.RemoteAddr), UserAgent: r.UserAgent(),
			Authorization: authorization, Body: requestBody, ContentType: r.Header.Get("Content-Type"),
			ContentEncoding: r.Header.Get("Content-Encoding"), ResponseBody: responseBody,
			ResponseContentType: w.Header().Get("Content-Type"), ResponseContentEncoding: w.Header().Get("Content-Encoding"),
			RecordedAtMS: time.Now().UnixMilli(), Priority: nodeEventPriorityCritical, SkipRequestLog: true,
		})
	})
}

type edgeReplayBody struct {
	io.Reader
	io.Closer
}

// Asset storage has its own namespace. Rotating or disabling that cache must
// not invalidate an in-flight playlist. The node, key, route and playback
// policy remain part of the identity even if a local row ID is reused.
func edgePlaybackRevision(config AgentRuntimeConfig, route AgentSiteRoute) (string, error) {
	route.Site.SortOrder = 0
	route.Site.AssetCacheEnabled = false
	route.Site.AssetCacheTTLSec = 0
	route.Site.AssetCacheMaxBytes = 0
	route.Site.AssetCacheRules = ""
	return agentConfigHash(AgentRuntimeConfig{
		NodeGUID: config.NodeGUID, DynamicKey: config.DynamicKey,
		Routes: []AgentSiteRoute{route},
	})
}

func (b *edgeProxyBundle) previousPlaybackState(localID int64, revision string, site Site) (*dynamicSiteState, *upstreamFailoverState) {
	if b == nil || b.manager == nil || localID <= 0 || revision == "" {
		return nil, nil
	}
	b.manager.mu.RLock()
	defer b.manager.mu.RUnlock()
	inst := b.manager.proxies[localID]
	if inst == nil || !inst.isAccepting() {
		return nil, nil
	}
	if b.localSites[localID].playbackRevision == revision {
		return inst.dynamicState, inst.failoverState
	}
	// A display or quota edit can invalidate playback state without
	// changing which origin can accept the next non-replayable write. Compare
	// only immutable route fields; usage counters are updated concurrently.
	old := &inst.Site
	if old.PublicHost == site.PublicHost && old.UpstreamMode == site.UpstreamMode &&
		old.TargetURL == site.TargetURL && old.FailoverTargets == site.FailoverTargets &&
		old.PlaybackTargetURL == site.PlaybackTargetURL && old.PlaybackMode == site.PlaybackMode &&
		old.StreamHosts == site.StreamHosts && old.StoredUpstreamHeaders == site.StoredUpstreamHeaders {
		return nil, inst.failoverState
	}
	return nil, nil
}

func (s *edgeEventStore) rawKeyCopy() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == 0 {
		return nil
	}
	return append([]byte(nil), s.key...)
}

func deriveEdgeWatchHistorySecret(seed []byte) []byte {
	mac := hmac.New(sha256.New, seed)
	_, _ = mac.Write([]byte("meridian-edge-watch-history-key-v1"))
	return mac.Sum(nil)
}

// resolveWatchHistorySecret returns a process-stable (and across-restart
// persistent whenever the Agent has a spool key or stateDir) 32-byte HMAC
// secret dedicated to Agent watch-history digests. It is deliberately derived
// separately from the Controller's JWT_SECRET so Agent client-identity proofs
// stay isolated even in single-process tests.
func (runtime *edgeAgentRuntime) resolveWatchHistorySecret() []byte {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	if len(runtime.watchHistorySecret) > 0 {
		secret := append([]byte(nil), runtime.watchHistorySecret...)
		runtime.mu.Unlock()
		return secret
	}
	runtime.mu.Unlock()

	var seed []byte
	if key := runtime.events.rawKeyCopy(); len(key) > 0 {
		seed = key
	} else if runtime.stateDir != "" {
		if key, err := loadOrCreateSpoolKey(filepath.Join(runtime.stateDir, "spool.key")); err == nil && len(key) > 0 {
			seed = key
		}
	}
	if len(seed) == 0 {
		seed = make([]byte, 32)
		_, _ = rand.Read(seed)
	}
	derived := deriveEdgeWatchHistorySecret(seed)
	runtime.mu.Lock()
	if len(runtime.watchHistorySecret) == 0 {
		runtime.watchHistorySecret = derived
	}
	secret := append([]byte(nil), runtime.watchHistorySecret...)
	runtime.mu.Unlock()
	return secret
}

func buildEdgeProxy(config AgentRuntimeConfig, runtime *edgeAgentRuntime) (*edgeProxyBundle, error) {
	dynamicKey, err := edgeDecodeKey(config.DynamicKey)
	if err != nil {
		return nil, err
	}
	probeSecret, err := edgeDecodeKey(config.ProbeSecret)
	if err != nil {
		return nil, err
	}
	database, err := openDB(":memory:")
	if err != nil {
		return nil, err
	}
	database.edgeEphemeral = true
	applyAgentRequestLogPolicy(database, config.RequestLogPolicy)
	applyAgentWatchBanPolicy(database, config.WatchBanPolicy)
	if err := applyAgentClientAccessPolicy(database, config.ClientAccessPolicy); err != nil {
		if runtime != nil && config.ClientAccessPolicy != nil {
			runtime.mu.Lock()
			runtime.clientAccessAttemptedRevision = config.ClientAccessPolicy.Revision
			runtime.clientAccessError = err.Error()
			runtime.mu.Unlock()
		}
		database.Close()
		return nil, err
	}
	bundle := &edgeProxyBundle{database: database, localSites: make(map[int64]edgeSiteIdentity), centralSites: make(map[int64]struct{})}
	database.edgeTelemetrySink = func(event edgeTelemetryEvent) {
		mapped, ok := edgeTelemetryEventSiteID(event, bundle.localSites)
		if !ok {
			return
		}
		runtime.recordTelemetry(mapped)
	}
	fail := func(err error) (*edgeProxyBundle, error) {
		bundle.close()
		return nil, err
	}
	siteIDs := make(map[string]int64, len(config.Routes))
	localSites := make(map[int64]edgeSiteIdentity, len(config.Routes))
	runtimeSites := make(map[string]Site, len(config.Routes))
	runtime.mu.RLock()
	previousBundle := runtime.bundle
	ackedReports := make(map[int64]ProxyRuntimeStat, len(runtime.siteReported))
	for siteID, stat := range runtime.siteReported {
		ackedReports[siteID] = stat
	}
	runtime.mu.RUnlock()
	previousLocalByCentral := make(map[int64]int64)
	if previousBundle != nil && previousBundle.database != nil {
		for localID, identity := range previousBundle.localSites {
			if identity.centralID > 0 {
				previousLocalByCentral[identity.centralID] = localID
			}
		}
	}
	watchHistorySecret := runtime.resolveWatchHistorySecret()
	for _, route := range config.Routes {
		site := route.Site
		// UpstreamMode is carried by Site instead of a second route flag. Keep
		// that mode when TargetURL is empty so the shared proxy core can choose
		// the HTTP(S) upstream from each request path.
		if siteUsesPathTarget(site) && (strings.TrimSpace(route.TargetURL) != "" || strings.TrimSpace(route.PlaybackTargetURL) != "" || len(route.StreamHosts) != 0 || len(route.Headers) != 0) {
			return fail(fmt.Errorf("site %d generic runtime config contains fixed upstream settings", route.SiteID))
		}
		site.ID = 0
		site.runtimeTrafficCounter = runtime.trafficCounterFor(route.SiteID, route.Host)
		// Site icons are Controller/UI metadata. The Agent's ephemeral site
		// database has no uploaded icon pack, so carrying these fields into
		// CreateSiteRecord would make an otherwise valid runtime config fail
		// with “selected icon does not exist in the current icon pack”.
		site.IconName = ""
		site.IconURL = ""
		site.PublicHost = strings.ToLower(strings.TrimSpace(route.Host))
		site.IngressMode = ingressModeHost
		site.PathPrefix = ""
		site.TargetURL = route.TargetURL
		site.PlaybackTargetURL = route.PlaybackTargetURL
		site.PlaybackMode = route.PlaybackMode
		site.FailoverTargets = route.FailoverTargets
		site.StoredFailoverLines = route.FailoverLines
		site.StreamHosts = route.StreamHostsRaw
		site.StoredUpstreamHeaders = route.UpstreamHeaders
		site.Enabled = true
		if route.TrafficBillingMode == trafficBillingModeOutbound || route.TrafficBillingMode == trafficBillingModeBidirectional || route.TrafficCycleStartMS != 0 {
			site.runtimeTrafficCycleConfigured = true
			site.runtimeTrafficCycleUsage = route.TrafficCycleUsage
			site.runtimeTrafficCycleStartMS = route.TrafficCycleStartMS
			site.runtimeTrafficBillingMode = route.TrafficBillingMode
			var currentEpoch uint64
			if site.runtimeTrafficCounter != nil {
				currentEpoch = site.runtimeTrafficCounter.epoch
			}
			acked := runtime.reconcileControllerAckedSiteTraffic(route, currentEpoch, ackedReports[route.SiteID])
			site.runtimeTrafficAckedCumulativeIn = acked.CumulativeBytesIn
			site.runtimeTrafficAckedCumulativeOut = acked.CumulativeBytesOut
			site.runtimeTrafficAckedCumulativeCacheOut = acked.CumulativeCacheBytesOut
		}
		created, createErr := database.CreateSiteRecord(site)
		if createErr != nil {
			return fail(fmt.Errorf("site %d runtime config: %w", route.SiteID, createErr))
		}
		if _, updateErr := database.db.Exec("UPDATE sites SET enabled=1 WHERE id=?", created.ID); updateErr != nil {
			return fail(updateErr)
		}
		created.RuntimeUpstreamHeaders = route.Headers
		if route.SiteID > 0 {
			// Use the same effective settings as the Controller, after hydration
			// has resolved the ordered list of enabled backup targets.
			cacheSite := *created
			cacheSite.ID = route.SiteID
			created.AssetCacheNamespace = assetCacheNamespace(cacheSite)
		}
		// CreateSiteRecord hydrates the persisted fields from the ephemeral
		// database, so copy the controller-authoritative quota snapshot back onto
		// the runtime-only fields before StartSite installs the proxy instance.
		created.runtimeTrafficCycleUsage = site.runtimeTrafficCycleUsage
		created.runtimeTrafficCycleStartMS = site.runtimeTrafficCycleStartMS
		created.runtimeTrafficBillingMode = site.runtimeTrafficBillingMode
		created.runtimeTrafficCycleConfigured = site.runtimeTrafficCycleConfigured
		created.runtimeTrafficAckedCumulativeIn = site.runtimeTrafficAckedCumulativeIn
		created.runtimeTrafficAckedCumulativeOut = site.runtimeTrafficAckedCumulativeOut
		created.runtimeTrafficAckedCumulativeCacheOut = site.runtimeTrafficAckedCumulativeCacheOut
		created.runtimeTrafficCounter = site.runtimeTrafficCounter
		created.MediaMovieCount = route.Site.MediaMovieCount
		created.MediaSeriesCount = route.Site.MediaSeriesCount
		created.MediaEpisodeCount = route.Site.MediaEpisodeCount
		if route.SiteID > 0 {
			created.runtimeWatchHistorySiteID = route.SiteID
		}
		if len(watchHistorySecret) > 0 {
			created.runtimeWatchHistorySecret = append([]byte(nil), watchHistorySecret...)
		}
		siteIDs[site.PublicHost] = route.SiteID
		revision, err := edgePlaybackRevision(config, route)
		if err != nil {
			return fail(fmt.Errorf("site %d playback revision: %w", route.SiteID, err))
		}
		localSites[created.ID] = edgeSiteIdentity{centralID: route.SiteID, host: site.PublicHost, playbackRevision: revision}
		bundle.localSites[created.ID] = localSites[created.ID]
		if route.SiteID > 0 {
			if database.edgeCentralSiteIDs == nil {
				database.edgeCentralSiteIDs = make(map[int64]int64)
			}
			database.edgeCentralSiteIDs[created.ID] = route.SiteID
			bundle.centralSites[route.SiteID] = struct{}{}
			if prevLocalID, ok := previousLocalByCentral[route.SiteID]; ok && previousBundle != nil && previousBundle.database != nil {
				if previousBundle.database.sourceNames != nil {
					if database.sourceNames == nil {
						database.sourceNames = newPathTargetSourceNameCache()
					}
					previousBundle.database.sourceNames.copyEntriesForSite(prevLocalID, created.ID, database.sourceNames)
				}
				if previousBundle.database.watchHistoryStops != nil && database.watchHistoryStops != nil {
					previousBundle.database.watchHistoryStops.copySiteSessions(prevLocalID, created.ID, database.watchHistoryStops)
				}
				if previousBundle.database.userIdentities != nil {
					if database.userIdentities == nil {
						database.userIdentities = newUserIdentityCache()
					}
					previousBundle.database.userIdentities.copySiteEntries(prevLocalID, created.ID, database.userIdentities, time.Now())
				}
				if previousBundle.database.mediaCountsFallback != nil {
					if database.mediaCountsFallback == nil {
						database.mediaCountsFallback = newMediaCountsFallbackState()
					}
					previousBundle.database.mediaCountsFallback.copySiteState(prevLocalID, created.ID, database.mediaCountsFallback)
				}
			}
		}
		runtimeSites[site.PublicHost] = *created
	}
	database.edgeRequestLogSink = func(event requestLogEvent) {
		identity, ok := localSites[event.SiteID]
		if !ok {
			return
		}
		recordedAtMS := event.startedAtMS
		if recordedAtMS <= 0 {
			recordedAtMS = time.Now().UnixMilli()
		}
		runtime.queueEvent(NodeRequestEvent{
			RequestDiagnostics: event.RequestDiagnostics,
			SiteID:             identity.centralID, Host: identity.host, Method: event.Method, Path: event.Path,
			StatusCode: event.StatusCode, ClientIP: event.ClientIP, UserAgent: event.UserAgent,
			UserName: event.UserName, UserID: event.UserID, SourceKey: event.SourceKey, SourceName: event.SourceName,
			RecordedAtMS: recordedAtMS, TimelineAtMS: event.timelineAtMS, ResourceCategory: event.ResourceCategory,
			UpstreamUserAgent: event.UpstreamUserAgent, BackendAddress: event.BackendAddress,
			InboundColo: event.InboundColo, OutboundColo: event.OutboundColo,
		})
	}
	database.edgeWatchHistorySink = func(event watchHistoryEvent) bool {
		identity, ok := localSites[event.SiteID]
		if !ok || identity.centralID <= 0 {
			return false
		}
		sourceName := ""
		if event.SourceKey != "" || event.SourceAddress != "" {
			sourceName = database.resolvePathTargetSourceName(event.SiteID, event.SourceKey, event.SourceAddress)
		}
		// The Agent's JWT secret is intentionally process-local and is not the
		// Controller secret. Do not forward an unusable token ciphertext; the
		// parsed playback identity and media fields are sufficient for history.
		mapped := event
		mapped.SiteID = identity.centralID
		mapped.TokenCiphertext = ""
		path := "/Sessions/Playing/Progress"
		if mapped.EventType == "stopped" {
			path = "/Sessions/Playing/Stopped"
		} else if mapped.EventType == "started" {
			path = "/Sessions/Playing"
		}
		statusCode := mapped.ResponseStatusCode
		if statusCode == 0 && mapped.ClientStopOutcome == "" {
			statusCode = http.StatusNoContent
		}
		if !event.MetadataOnly && event.ClientStopOutcome == "" {
			runtime.syncWatchHistoryStopProof(identity.centralID, bundle, event)
		}
		return runtime.queueEvent(NodeRequestEvent{
			SiteID: identity.centralID, Host: identity.host, Method: http.MethodPost,
			Path: path, StatusCode: statusCode,
			SourceKey: mapped.SourceKey, SourceName: sourceName,
			RecordedAtMS: mapped.ObservedAtMS, ResourceCategory: requestLogCategoryPlaybackSync,
			Priority: nodeEventPriorityCritical, SkipRequestLog: true, WatchHistory: &mapped,
		})
	}
	// Playback sync is parsed by the ephemeral proxy database above and sent
	// through the structured sink. Mark the runtime before exposing the bundle
	// so observe never emits a second raw-body event for the same request.
	runtime.structuredPlaybackEvents.Store(true)
	manager := NewProxyManager(database, nil)
	manager.clientCountries = runtime.countryResolver()
	bundle.manager = manager
	if previousBundle != nil && previousBundle.manager != nil && previousBundle.manager.dynamicRuntime != nil {
		manager.dynamicRuntime.dynamicRuntimeBudget = previousBundle.manager.dynamicRuntime.dynamicRuntimeBudget
	}
	if runtime.resolver != nil {
		manager.dynamicRuntime.resolver = runtime.resolver
	}
	manager.pathTargetDialer = runtime.pathTargetDialer
	manager.dynamicTransportFactory = runtime.transport
	manager.SetHostOnlyIngressSafe(true)
	// The disk directory outlives a route bundle. Its publication lock and
	// invalidation epoch must outlive it too, including slow upstream misses.
	runtime.mu.Lock()
	if runtime.assetCache == nil {
		runtime.assetCache = newAssetCache(filepath.Join(runtime.stateDir, "asset-cache"))
	}
	cache := runtime.assetCache
	runtime.mu.Unlock()
	manager.SetAssetCache(cache)
	bundle.cacheNamespaces = make(map[string]string, len(runtimeSites))
	for _, site := range runtimeSites {
		if site.AssetCacheNamespace == "" {
			continue
		}
		bundle.cacheNamespaces[assetCacheNamespacePrefix(site.AssetCacheNamespace)] = site.AssetCacheNamespace
	}
	if err := manager.ConfigureDynamicDiscovery(dynamicKey, "", config.HTTPSPort, nil); err != nil {
		return fail(err)
	}
	forceStop := make(map[int64]bool, len(config.ForceStopSiteIDs))
	for _, id := range config.ForceStopSiteIDs {
		forceStop[id] = true
	}
	for _, route := range config.Routes {
		created := runtimeSites[strings.ToLower(strings.TrimSpace(route.Host))]
		var previous *dynamicSiteState
		var failover *upstreamFailoverState
		if !forceStop[route.SiteID] {
			previous, failover = previousBundle.previousPlaybackState(previousLocalByCentral[route.SiteID], localSites[created.ID].playbackRevision, created)
		}
		if err := manager.startSiteWithPlayback(created, previous, failover); err != nil {
			return fail(err)
		}
	}
	router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/meridian-agent-health" {
			w.Header().Set("X-Meridian-Node", config.NodeGUID)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		host := requestPublicHost(r.Host)
		handler, configured := manager.PublicHostHandler(host)
		if !configured || handler == nil {
			http.Error(w, "site not assigned", http.StatusMisdirectedRequest)
			return
		}
		ctx := context.WithValue(r.Context(), publicHostIngressContextKey{}, true)
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	bundle.handler = runtime.observe(siteIDs, router, probeSecret)
	applyAgentDNSGraces(database, bundle.localSites, config)
	return bundle, nil
}

func (runtime *edgeAgentRuntime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	runtime.mu.RLock()
	handler := runtime.handler
	runtime.mu.RUnlock()
	if handler == nil {
		http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
		return
	}
	handler.ServeHTTP(w, r)
}

func (runtime *edgeAgentRuntime) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	runtime.mu.RLock()
	certificate := runtime.certificate
	runtime.mu.RUnlock()
	if certificate == nil {
		return nil, errors.New("TLS certificate is unavailable")
	}
	return certificate, nil
}

func (runtime *edgeAgentRuntime) stopServer(force ...bool) {
	runtime.mu.Lock()
	server := runtime.server
	runtime.server = nil
	runtime.mu.Unlock()
	if server != nil {
		forceClose := true
		if len(force) > 0 {
			forceClose = force[0]
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		shutdownErr := server.Shutdown(ctx)
		cancel()
		// Shutdown closes the listener promptly, but may leave active handlers
		// alive until the grace period expires. Close is idempotent and ensures a
		// failed config transaction can never leave a listener bound to a port.
		if shutdownErr != nil && forceClose {
			_ = server.Close()
		}
	}
}

type agentServeStartListener struct {
	net.Listener
	started chan struct{}
	once    sync.Once
}

func (listener *agentServeStartListener) Accept() (net.Conn, error) {
	listener.once.Do(func() { close(listener.started) })
	return listener.Listener.Accept()
}

type agentListenerSpec struct {
	network string
	address string
}

func agentListenerSpecs(family string, port int) ([]agentListenerSpec, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("Agent port is invalid")
	}
	family = strings.ToLower(strings.TrimSpace(family))
	if family == "" {
		family = "auto"
	}
	portText := strconv.Itoa(port)
	switch family {
	case "auto":
		// Bind both families explicitly. The generic tcp wildcard relies on
		// OS-specific dual-stack defaults and can claim IPv4 even when only an
		// IPv6 DNS record is published.
		return []agentListenerSpec{
			{network: "tcp4", address: net.JoinHostPort("0.0.0.0", portText)},
			{network: "tcp6", address: net.JoinHostPort("::", portText)},
		}, nil
	case "v4":
		return []agentListenerSpec{{network: "tcp4", address: net.JoinHostPort("0.0.0.0", portText)}}, nil
	case "v6":
		return []agentListenerSpec{{network: "tcp6", address: net.JoinHostPort("::", portText)}}, nil
	default:
		return nil, errors.New("Agent listener family must be auto, v4, or v6")
	}
}

func (runtime *edgeAgentRuntime) startServer(port int, family string) error {
	specs, err := agentListenerSpecs(family, port)
	if err != nil {
		return err
	}
	listen := runtime.listen
	if listen == nil {
		listen = listenAgent
	}
	listeners := make([]net.Listener, 0, len(specs))
	for _, spec := range specs {
		listener, listenErr := listen(spec.network, spec.address)
		if listenErr != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return fmt.Errorf("listen on %s %s: %w", spec.network, spec.address, listenErr)
		}
		listeners = append(listeners, listener)
	}
	listeners = limitListeners(listeners, maxIngressConnections)
	server := &http.Server{
		Handler: runtime, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10,
		HTTP2: http2ServerConfig(),
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"h2", "http/1.1"},
			GetCertificate: runtime.getCertificate,
		},
	}
	runtime.mu.Lock()
	runtime.server = server
	runtime.port = port
	runtime.listenFamily = family
	runtime.mu.Unlock()
	ready := make([]chan struct{}, len(listeners))
	serveResults := make([]chan error, len(listeners))
	for index, listener := range listeners {
		listener := listener
		ready[index] = make(chan struct{})
		serveResults[index] = make(chan error, 1)
		serveListener := &agentServeStartListener{
			Listener: tls.NewListener(listener, server.TLSConfig),
			started:  ready[index],
		}
		result := serveResults[index]
		go func() {
			err := server.Serve(serveListener)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				reportFailure := false
				runtime.mu.Lock()
				if runtime.server == server {
					runtime.listenerError = agentStatusError(err)
					runtime.server = nil
					reportFailure = true
				}
				runtime.mu.Unlock()
				if reportFailure {
					// This server owns the complete family set. Do not leave only one
					// address family accepting after its sibling listener fails.
					_ = server.Close()
					fmt.Fprintf(os.Stderr, "Meridian Agent listener failed: %v\n", err)
				}
			}
			result <- err
		}()
	}
	var startupErr error
	for index := range ready {
		select {
		case <-ready[index]:
		case serveErr := <-serveResults[index]:
			if serveErr == nil && startupErr == nil {
				serveErr = errors.New("listener stopped before accepting connections")
			}
			if startupErr == nil {
				startupErr = serveErr
			}
		}
	}
	runtime.mu.RLock()
	serverStarted := runtime.server == server
	listenerError := runtime.listenerError
	runtime.mu.RUnlock()
	if startupErr != nil || !serverStarted {
		_ = server.Close()
		for _, listener := range listeners {
			_ = listener.Close()
		}
		runtime.mu.Lock()
		if runtime.server == server {
			runtime.server = nil
			if runtime.listenerError == "" {
				runtime.listenerError = agentStatusError(startupErr)
			}
		}
		runtime.mu.Unlock()
		if startupErr != nil {
			return fmt.Errorf("start Agent HTTPS listener: %w", startupErr)
		}
		if listenerError == "" {
			listenerError = "Agent HTTPS listeners stopped during startup"
		}
		return errors.New(listenerError)
	}
	return nil
}

// rollbackApply restores the in-memory candidate state and, when the old
// listener was stopped for the attempted transition, puts that listener back.
// A failed listener restore is part of the returned error; silently reporting
// the old state as healthy would leave the Agent unreachable while its status
// claims that the rollback succeeded.
func (runtime *edgeAgentRuntime) rollbackApply(old edgeAgentRuntimeState, listenerWasStopped, newServerStarted bool, cause error) error {
	if newServerStarted {
		runtime.stopServer()
	}
	runtime.mu.Lock()
	runtime.nodeGUID = old.nodeGUID
	runtime.appliedHash = old.appliedHash
	runtime.appliedRevision = old.appliedRevision
	runtime.port = old.port
	runtime.listenFamily = old.listenFamily
	runtime.certificate = old.certificate
	runtime.handler = old.handler
	runtime.bundle = old.bundle
	runtime.cacheClearGeneration = old.cacheClearGeneration
	runtime.siteCounterEpoch = old.siteCounterEpoch
	runtime.siteReported = old.siteReported
	runtime.listenerError = old.listenerError
	if listenerWasStopped {
		runtime.server = nil
	} else {
		runtime.server = old.server
	}
	runtime.mu.Unlock()
	if listenerWasStopped && old.server != nil {
		if err := runtime.startServer(old.port, old.listenFamily); err != nil {
			restoreErr := fmt.Errorf("restore old listener on port %d: %w", old.port, err)
			runtime.mu.Lock()
			runtime.listenerError = restoreErr.Error()
			runtime.server = nil
			runtime.mu.Unlock()
			return errors.Join(cause, restoreErr)
		}
	}
	return cause
}

func (runtime *edgeAgentRuntime) apply(config AgentRuntimeConfig) (retErr error) {
	runtime.lifecycleMu.Lock()
	defer runtime.lifecycleMu.Unlock()
	if runtime.closing.Load() {
		return errEdgeEventStoreClosed
	}
	runtime.events.mu.Lock()
	closed := runtime.events.closed
	runtime.events.mu.Unlock()
	if closed {
		return errEdgeEventStoreClosed
	}
	defer func() {
		runtime.mu.Lock()
		if retErr != nil {
			runtime.applyError = agentStatusError(retErr)
			runtime.applyErrorAtMS = time.Now().UnixMilli()
			runtime.applyFailures++
		} else {
			runtime.applyError = ""
			runtime.applyErrorAtMS = 0
			runtime.applyFailures = 0
		}
		runtime.mu.Unlock()
	}()
	if err := validateAgentConfigEnvelope(config); err != nil {
		return err
	}
	runtime.mu.Lock()
	policyErr := clientAccessPolicyTransitionError(runtime.clientAccessRevision, runtime.clientAccessHash, config.ClientAccessPolicy)
	if policyErr != nil && config.ClientAccessPolicy != nil {
		runtime.clientAccessAttemptedRevision = config.ClientAccessPolicy.Revision
		runtime.clientAccessError = policyErr.Error()
	}
	runtime.mu.Unlock()
	if policyErr != nil {
		return policyErr
	}
	listenFamily := strings.ToLower(strings.TrimSpace(config.ListenFamily))
	if listenFamily == "" {
		listenFamily = "auto"
	}
	if len(config.Routes) > 0 && (config.HTTPSPort < 1 || config.HTTPSPort > 65535) {
		return errors.New("Agent port is invalid")
	}
	var certificate *tls.Certificate
	if len(config.Routes) > 0 {
		parsed, err := tls.X509KeyPair([]byte(config.CertificatePEM), []byte(config.PrivateKeyPEM))
		if err != nil {
			return err
		}
		certificate = &parsed
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		return err
	}
	runtime.mu.RLock()
	oldState := edgeAgentRuntimeState{
		port: runtime.port, listenFamily: runtime.listenFamily,
		server: runtime.server, bundle: runtime.bundle,
		nodeGUID: runtime.nodeGUID, appliedHash: runtime.appliedHash, appliedRevision: runtime.appliedRevision, certificate: runtime.certificate, handler: runtime.handler,
		cacheClearGeneration: runtime.cacheClearGeneration, siteCounterEpoch: runtime.siteCounterEpoch,
		listenerError: runtime.listenerError,
	}
	oldSiteReported := make(map[int64]ProxyRuntimeStat, len(runtime.siteReported))
	for siteID, value := range runtime.siteReported {
		oldSiteReported[siteID] = value
	}
	runtime.mu.RUnlock()
	oldState.siteReported = oldSiteReported
	needsListener := len(config.Routes) > 0 && listenFamily != "none"
	listenerChanged := oldState.port != config.HTTPSPort || oldState.listenFamily != listenFamily || (oldState.server == nil) != !needsListener
	if listenerChanged {
		// Closing the listener stops new connections, while a non-forcing
		// shutdown leaves already admitted playback/WebSocket handlers alive.
		runtime.stopServer(false)
	}
	runtime.mu.Lock()
	runtime.nodeGUID = config.NodeGUID
	runtime.port = config.HTTPSPort
	runtime.listenFamily = listenFamily
	runtime.certificate = certificate
	runtime.handler = bundle.handler
	runtime.bundle = bundle
	// siteReported is a Controller ACK watermark. Stable per-site counters are
	// shared by old and new bundles, so this watermark remains valid across a
	// routing-only hot apply.
	runtime.siteReported = oldState.siteReported
	runtime.mu.Unlock()
	copyWatchHistoryStopsBetweenBundles(oldState.bundle, bundle)
	newServerStarted := false
	if listenerChanged && needsListener {
		if err := runtime.startServer(config.HTTPSPort, listenFamily); err != nil {
			rollbackErr := runtime.rollbackApply(oldState, listenerChanged, false, err)
			bundle.close()
			return rollbackErr
		}
		newServerStarted = true
	}
	if config.CacheClearGeneration > oldState.cacheClearGeneration {
		err = bundle.manager.ClearAssetCache()
	}
	if err == nil {
		err = bundle.manager.assetCache.activateAgentNamespaces(bundle.cacheNamespaces, config.ForceStopSiteIDs...)
	}
	if err != nil {
		// Restore the old handler before draining an exposed candidate.
		if newServerStarted {
			runtime.stopServer()
		}
		rollbackErr := runtime.rollbackApply(oldState, listenerChanged, false, err)
		runtime.beginBundleDrain(bundle)
		return rollbackErr
	}
	runtime.mu.Lock()
	runtime.appliedHash = config.ConfigHash
	runtime.appliedRevision = config.ConfigRevision
	runtime.recordClientAccessAppliedLocked(config.ClientAccessPolicy)
	// A counter epoch identifies the Agent process, not a routing bundle. Keep
	// it stable across hot applies so draining requests remain in one stream.
	if runtime.siteCounterEpoch == 0 {
		runtime.siteCounterEpoch = 1
	}
	if config.CacheClearGeneration > runtime.cacheClearGeneration {
		runtime.cacheClearGeneration = config.CacheClearGeneration
	}
	runtime.listenerError = ""
	runtime.mu.Unlock()
	runtime.quiesced.Store(false)
	if len(config.ForceStopSiteIDs) > 0 {
		forceCtx, forceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		runtime.forceStopCentralSites(forceCtx, config.ForceStopSiteIDs, oldState.bundle)
		forceCancel()
	}
	if oldState.bundle != nil {
		// Hot config changes are not a security revocation. Existing playback and
		// WebSocket streams finish naturally; close() cancels them on shutdown.
		runtime.beginBundleDrain(oldState.bundle)
	}
	return nil
}

func validateAgentConfigEnvelope(config AgentRuntimeConfig) error {
	if err := validateAgentDNSGraces(config); err != nil {
		return err
	}
	if err := validateAgentClientAccessPolicy(config.ClientAccessPolicy); err != nil {
		return err
	}
	if config.SchemaVersion != agentConfigSchemaVersion || config.ConfigHash == "" || config.NodeGUID == "" {
		return errors.New("Agent configuration is invalid")
	}
	expectedHash, err := agentConfigHash(config)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(expectedHash), []byte(config.ConfigHash)) {
		// During rolling upgrades an older Controller may still include
		// volatile telemetry fields (pre-v1.11.23) or the v1.9.29 hash for an
		// Agent that has not advertised its version yet.
		compatHash, compatErr := hashAgentConfigPayloadForContract(config, false, true, false)
		legacyHash, legacyErr := agentConfigLegacyHash(config)
		if (compatErr != nil || !hmac.Equal([]byte(compatHash), []byte(config.ConfigHash))) &&
			(legacyErr != nil || !hmac.Equal([]byte(legacyHash), []byte(config.ConfigHash))) {
			return errors.New("Agent configuration checksum mismatch")
		}
	}
	if len(config.Routes) > 0 && (config.HTTPSPort < 1 || config.HTTPSPort > 65535) {
		return errors.New("Agent port is invalid")
	}
	if config.ListenFamily != "" && config.ListenFamily != "auto" && config.ListenFamily != "v4" && config.ListenFamily != "v6" && config.ListenFamily != "none" {
		return errors.New("Agent listener family is invalid")
	}
	return nil
}

const maxAgentStatusErrorLength = 1024

func agentStatusError(err error) string {
	if err == nil {
		return ""
	}
	value := strings.TrimSpace(err.Error())
	if len(value) <= maxAgentStatusErrorLength {
		return value
	}
	return value[:maxAgentStatusErrorLength]
}

func (runtime *edgeAgentRuntime) status() (string, int64, string, string, int64, int64) {
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return runtime.appliedHash, runtime.appliedRevision, runtime.listenerError, runtime.applyError, runtime.applyErrorAtMS, runtime.applyFailures
}

func (runtime *edgeAgentRuntime) reportIdentity() (string, int64) {
	if runtime == nil {
		return "", 0
	}
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return strings.TrimSpace(runtime.leaseID), runtime.sessionEpoch
}

func (runtime *edgeAgentRuntime) setLeaseID(leaseID string) {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	runtime.leaseID = strings.TrimSpace(leaseID)
	runtime.mu.Unlock()
}

// nextTelemetrySequence is shared by the full and lightweight report loops.
// Their channel-local sequences intentionally remain independent, while this
// monotonic value provides the Controller with one ordering boundary.
func (runtime *edgeAgentRuntime) nextTelemetrySequence() int64 {
	if runtime == nil {
		return 0
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.telemetrySequence++
	if runtime.telemetrySequence <= 0 {
		runtime.telemetrySequence = 1
	}
	return runtime.telemetrySequence
}

// edgeEventSpoolFlushError reports that the final, shutdown-time spool
// persistence failed. It is a named error so callers can distinguish "the
// process is stopping but up to two seconds of unacknowledged events could not
// be written" from an ordinary runtime failure.
var edgeEventSpoolFlushError = errors.New("event spool persistence failed during shutdown")

// close tears the runtime down. The returned error reports a failed final
// spool flush; the caller decides whether an unusable queue warrants a failed
// exit. Closing itself is always complete: the data plane is stopped and the
// bundle released before the flush is attempted.
func (runtime *edgeAgentRuntime) close() error {
	return runtime.quiesce(true)
}

func (runtime *edgeAgentRuntime) quiesce(closeWriter bool) error {
	if runtime == nil {
		return nil
	}
	runtime.lifecycleMu.Lock()
	runtime.quiesced.Store(true)
	if closeWriter {
		runtime.closing.Store(true)
	}
	runtime.stopServer()
	runtime.mu.Lock()
	bundle := runtime.bundle
	runtime.bundle = nil
	runtime.handler = nil
	runtime.certificate = nil
	if !closeWriter {
		// Reversible quiesce (e.g. stale lease): clear appliedHash/appliedRevision
		// so a subsequent failed stale-recovery apply() cannot report stale
		// applied state back to the Controller and falsely ACK config_dirty.
		runtime.appliedHash = ""
		runtime.appliedRevision = 0
	}
	cancel := runtime.drainCancel
	runtime.drainCancel = nil
	runtime.drainContext = nil
	runtime.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if bundle != nil {
		bundle.close()
	}
	// Old hot-apply generations can still emit final critical events while
	// cancellation drains them. Join those owners before exporting/stopping the
	// runtime's one spool writer.
	runtime.drainWG.Wait()
	if closeWriter {
		runtime.countryResolverMu.Lock()
		resolver := runtime.clientCountries
		runtime.countryResolverMu.Unlock()
		resolver.close()
	}
	var flushFn func()
	if closeWriter && !runtime.revoked.Load() {
		runtime.mu.RLock()
		flushFn = runtime.onQuiescedFlush
		runtime.mu.RUnlock()
	}
	// Release lifecycleMu before invoking onQuiescedFlush so the final report
	// callback can safely commit ACKs (including gcRetiredTrafficCounters,
	// which acquires lifecycleMu) without self-deadlocking shutdown.
	runtime.lifecycleMu.Unlock()

	if flushFn != nil {
		runtime.finalFlushOnce.Do(flushFn)
	}

	runtime.lifecycleMu.Lock()
	defer runtime.lifecycleMu.Unlock()
	if closeWriter {
		runtime.mu.Lock()
		runtime.appliedHash = ""
		runtime.appliedRevision = 0
		runtime.mu.Unlock()
	}
	// The debounced spool may still hold <2s of unpersisted events; a
	// graceful stop (self-update, systemd) must not lose them. Retry briefly
	// because the usual cause is a transient write error. Each attempt is a
	// synchronous fsync with no deadline, so a device that never returns will
	// still block shutdown; the bounded retry limits the number of attempts,
	// not the time a single attempt may take.
	if err := flushEdgeEventStoreOnShutdown(&runtime.events); err != nil {
		if closeWriter {
			_ = runtime.events.close()
		}
		return err
	}
	if closeWriter {
		return runtime.events.close()
	}
	return nil
}

// flushEdgeEventStoreOnShutdown persists the event spool with a bounded retry
// so a transient I/O error does not silently drop the last debounce window.
func flushEdgeEventStoreOnShutdown(store *edgeEventStore) error {
	if store == nil {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if lastErr = store.flush(); lastErr == nil {
			return nil
		}
		if attempt < 2 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	return fmt.Errorf("%w: %v", edgeEventSpoolFlushError, lastErr)
}

func (runtime *edgeAgentRuntime) setSessionEpoch(epoch int64) {
	if runtime == nil || epoch <= 0 {
		return
	}
	runtime.mu.Lock()
	runtime.sessionEpoch = epoch
	runtime.mu.Unlock()
}

func (runtime *edgeAgentRuntime) isQuiesced() bool {
	return runtime == nil || runtime.quiesced.Load()
}

func edgeNormalizeController(value string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("controller must be an absolute HTTPS URL")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

func edgeLoadState(path string) (edgeAgentState, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- administrator-selected local Agent state path.
	if errors.Is(err, os.ErrNotExist) {
		return edgeAgentState{}, nil
	}
	if err != nil {
		return edgeAgentState{}, err
	}
	var state edgeAgentState
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	return state, nil
}

func edgeSaveState(path string, state edgeAgentState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	_ = temporary.Chmod(0o600)
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

type edgeAPIError struct {
	StatusCode             int
	AgentState             string
	Message                string
	RequestProtocolVersion int
}

func (e *edgeAPIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func isEdgeAgentRevoked(err error) bool {
	var apiErr *edgeAPIError
	return errors.As(err, &apiErr) && strings.EqualFold(strings.TrimSpace(apiErr.AgentState), "revoked")
}

func isEdgeAgentStale(err error) bool {
	var apiErr *edgeAPIError
	return errors.As(err, &apiErr) && strings.EqualFold(strings.TrimSpace(apiErr.AgentState), "stale")
}

// edgeQuiesceRevoked closes the data plane before recording the durable
// marker. If the disk is unavailable, returning would let systemd restart the
// same revoked credential forever; stay inert until an operator stops or
// repairs the service instead.
func edgeQuiesceRevoked(ctx context.Context, runtime *edgeAgentRuntime, marker string) error {
	if runtime != nil {
		runtime.revoked.Store(true)
		if err := runtime.close(); err != nil {
			fmt.Fprintf(os.Stderr, "Meridian Agent is revoked; %v\n", err)
		}
	}
	if err := os.WriteFile(marker, []byte("revoked\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "Meridian Agent is revoked but cannot persist revoked state: %v; remaining offline until stopped\n", err)
		<-ctx.Done()
		return nil
	}
	return nil
}

func nextEdgeSessionEpoch(saved int64) (int64, error) {
	now := time.Now().UnixNano()
	if now <= 0 {
		now = 1
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if saved > 0 && saved >= now {
		if saved == maxInt64 {
			return 0, errors.New("Agent session epoch exhausted")
		}
		return saved + 1, nil
	}
	return now, nil
}

// edgeQuiesceStale removes the data-plane ownership of a session that lost its
// Controller lease. A stale process must not keep serving old routes or spin on
// immediate config/report retries. Its fixed process epoch is retained so a
// cloned loser cannot repeatedly outbid the active Agent.
func edgeQuiesceStale(runtime *edgeAgentRuntime) {
	if runtime == nil {
		return
	}
	if err := runtime.quiesce(false); err != nil {
		fmt.Fprintf(os.Stderr, "Meridian Agent lost its Controller lease; %v\n", err)
	}
	runtime.setLeaseID("")
}

func edgeEnrollmentTokenAvailable(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	data, err := os.ReadFile(path) // #nosec G304 -- the enrollment path is supplied by the service configuration.
	return err == nil && strings.TrimSpace(string(data)) != ""
}

func edgeAPIRequest(ctx context.Context, client *http.Client, method, endpoint, token string, body, output any) error {
	return edgeAPIRequestWithHeaders(ctx, client, method, endpoint, token, body, output, nil)
}

func edgeAPIRequestWithHeaders(ctx context.Context, client *http.Client, method, endpoint, token string, body, output any, headers http.Header) error {
	var reader io.Reader
	var payload []byte
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = data
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
		if len(payload) >= 1024 {
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := writer.Write(payload); err != nil {
				_ = writer.Close()
				return err
			}
			if err := writer.Close(); err != nil {
				return err
			}
			request.Body = io.NopCloser(bytes.NewReader(compressed.Bytes()))
			request.ContentLength = int64(compressed.Len())
			request.Header.Set("Content-Encoding", "gzip")
		}
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure struct {
			Error      string `json:"error"`
			AgentState string `json:"agent_state"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&failure)
		if failure.Error == "" {
			failure.Error = response.Status
		}
		state := strings.TrimSpace(response.Header.Get("X-Meridian-Agent-State"))
		if state == "" {
			state = failure.AgentState
		}
		protocolVersion, _ := strconv.Atoi(response.Header.Get(agentRequestProtocolHeader))
		return &edgeAPIError{StatusCode: response.StatusCode, AgentState: state, Message: failure.Error, RequestProtocolVersion: protocolVersion}
	}
	if output == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		return err
	}
	return json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(output)
}

type edgeReportAck struct {
	omitNICCounters              bool
	Accepted                     bool      `json:"accepted"`
	AgentState                   string    `json:"agent_state,omitempty"`
	Error                        string    `json:"error,omitempty"`
	AcceptedSiteIDs              []int64   `json:"accepted_site_ids"`
	DiscardedSiteIDs             []int64   `json:"discarded_site_ids"`
	AcceptedMediaSiteIDs         []int64   `json:"accepted_media_site_ids"`
	DiscardedMediaSiteIDs        []int64   `json:"discarded_media_site_ids"`
	AcceptedRetentionSiteIDs     []int64   `json:"accepted_retention_site_ids"`
	DiscardedRetentionSiteIDs    []int64   `json:"discarded_retention_site_ids"`
	AcceptedObservationSiteIDs   []int64   `json:"accepted_observation_site_ids"`
	DiscardedObservationSiteIDs  []int64   `json:"discarded_observation_site_ids"`
	AcceptedUserIdentitySiteIDs  []int64   `json:"accepted_user_identity_site_ids"`
	DiscardedUserIdentitySiteIDs []int64   `json:"discarded_user_identity_site_ids"`
	AcceptedEventIDs             []int64   `json:"accepted_event_ids"`
	AcceptedEventUIDs            []string  `json:"accepted_event_uids"`
	DiscardedEventIDs            []int64   `json:"discarded_event_ids"`
	DiscardedEventUIDs           []string  `json:"discarded_event_uids"`
	ConfigHash                   string    `json:"config_hash"`
	ConfigChanged                bool      `json:"config_changed"`
	PolicyChanged                bool      `json:"policy_changed,omitempty"`
	BillingInterfaces            *[]string `json:"billing_interfaces,omitempty"`
}

const (
	agentPolicyRefreshRetryInterval = 15 * time.Second
	agentConfigAckImmediateCooldown = 5 * time.Second
)

// edgeShouldApplyConfigAckRefresh prevents a tight 0ms config/report storm when
// the Controller keeps acknowledging config_changed=true while the Agent is in
// apply-retry backoff for the same hash or repeatedly rejecting an envelope.
func edgeShouldApplyConfigAckRefresh(ack edgeReportAck, pending *AgentRuntimeConfig, now, nextApplyAttempt time.Time, lastConfigAckAt *time.Time, cooldown time.Duration) (triggerConfigFetch, refreshImmediately bool) {
	ackHash := strings.TrimSpace(ack.ConfigHash)
	if pending != nil && !nextApplyAttempt.IsZero() && now.Before(nextApplyAttempt) {
		pendingHash := strings.TrimSpace(pending.ConfigHash)
		if ackHash == "" || (pendingHash != "" && ackHash == pendingHash) {
			return false, false
		}
	}
	if lastConfigAckAt == nil || lastConfigAckAt.IsZero() || now.Sub(*lastConfigAckAt) >= cooldown {
		if lastConfigAckAt != nil {
			*lastConfigAckAt = now
		}
		return true, true
	}
	return false, false
}

// edgeApplyReportAckRefresh translates a report ACK into supervisor refresh
// actions. Route config changes invalidate in-flight binary updates and force
// an immediate fetch, whereas policy-only changes (watch bans / country access)
// refresh without cancelling an in-flight binary self-update and throttle
// repeated immediate retries so an unapplicable future policy schema cannot
// starve self-upgrades or trigger report rate-limit storms.
func edgeApplyReportAckRefresh(ack edgeReportAck, now time.Time, lastPolicyRefreshAt *time.Time, retryInterval time.Duration) (invalidateUpdates, triggerConfigFetch, refreshImmediately bool) {
	if ack.ConfigChanged {
		if lastPolicyRefreshAt != nil {
			*lastPolicyRefreshAt = time.Time{}
		}
		return true, true, true
	}
	if !ack.PolicyChanged {
		if lastPolicyRefreshAt != nil {
			*lastPolicyRefreshAt = time.Time{}
		}
		return false, false, false
	}
	if lastPolicyRefreshAt == nil || lastPolicyRefreshAt.IsZero() || now.Sub(*lastPolicyRefreshAt) >= retryInterval {
		if lastPolicyRefreshAt != nil {
			*lastPolicyRefreshAt = now
		}
		return false, true, true
	}
	return false, false, false
}

type edgeWSReportClient struct {
	mu         sync.Mutex
	controller string
	token      string
	rootCAs    *x509.CertPool
	conn       *websocket.Conn
	nextTry    time.Time
}

func newEdgeWSReportClient(controller, token string) *edgeWSReportClient {
	return &edgeWSReportClient{controller: controller, token: token}
}

func (c *edgeWSReportClient) closeLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

func (c *edgeWSReportClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

func (c *edgeWSReportClient) connectLocked(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	if !c.nextTry.IsZero() && time.Now().Before(c.nextTry) {
		return errors.New("websocket retry backoff")
	}
	parsed, err := url.Parse(c.controller + "/api/agent/ws")
	if err != nil {
		return err
	}
	if parsed.Scheme == "https" {
		parsed.Scheme = "wss"
	} else {
		parsed.Scheme = "ws"
	}
	origin := *parsed
	origin.Path = "/"
	if origin.Scheme == "wss" {
		origin.Scheme = "https"
	} else {
		origin.Scheme = "http"
	}
	config, err := websocket.NewConfig(parsed.String(), origin.String())
	if err != nil {
		return err
	}
	config.Header.Set("Authorization", "Bearer "+c.token)
	config.TlsConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		RootCAs:    c.rootCAs,
	}
	conn, err := config.DialContext(ctx)
	if err != nil {
		c.nextTry = time.Now().Add(30 * time.Second)
		return err
	}
	conn.MaxPayloadBytes = maxAgentReportBodyBytes
	c.conn = conn
	c.nextTry = time.Time{}
	return nil
}

func (c *edgeWSReportClient) report(ctx context.Context, payload NodeReport) (edgeReportAck, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := c.connectLocked(dialCtx); err != nil {
		return edgeReportAck{}, err
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		c.closeLocked()
		return edgeReportAck{}, err
	}
	if err := websocket.JSON.Send(c.conn, payload); err != nil {
		c.closeLocked()
		c.nextTry = time.Now().Add(30 * time.Second)
		return edgeReportAck{}, err
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(45 * time.Second)); err != nil {
		c.closeLocked()
		return edgeReportAck{}, err
	}
	var ack edgeReportAck
	if err := websocket.JSON.Receive(c.conn, &ack); err != nil {
		c.closeLocked()
		c.nextTry = time.Now().Add(30 * time.Second)
		return edgeReportAck{}, err
	}
	if !ack.Accepted {
		c.closeLocked()
		c.nextTry = time.Now().Add(30 * time.Second)
		if strings.EqualFold(strings.TrimSpace(ack.AgentState), "stale") {
			return edgeReportAck{}, &edgeAPIError{StatusCode: http.StatusConflict, AgentState: "stale", Message: ack.Error}
		}
		statusCode := http.StatusBadRequest
		if strings.Contains(strings.ToLower(ack.Error), "rate") || strings.Contains(strings.ToLower(ack.Error), "limit") {
			statusCode = http.StatusTooManyRequests
		}
		message := strings.TrimSpace(ack.Error)
		if message == "" {
			message = "agent websocket report rejected"
		}
		return edgeReportAck{}, &edgeAPIError{StatusCode: statusCode, AgentState: strings.TrimSpace(ack.AgentState), Message: message}
	}
	return ack, nil
}

func edgeHTTPTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 8
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	return transport
}

func edgeEnroll(ctx context.Context, client *http.Client, controller, tokenFile, statePath string) (edgeAgentState, error) {
	data, err := os.ReadFile(tokenFile) // #nosec G304 -- administrator-selected enrollment file.
	if err != nil {
		return edgeAgentState{}, err
	}
	var response struct {
		NodeGUID string `json:"node_guid"`
		Token    string `json:"agent_token"`
	}
	if err := edgeAPIRequestWithHeaders(ctx, client, http.MethodPost, controller+"/api/agent/enroll", strings.TrimSpace(string(data)), nil, &response, http.Header{
		agentPlatformHeader: []string{goruntime.GOOS + "/" + goruntime.GOARCH},
	}); err != nil {
		return edgeAgentState{}, err
	}
	state := edgeAgentState{NodeGUID: response.NodeGUID, Token: response.Token}
	if err := edgeSaveState(statePath, state); err != nil {
		return edgeAgentState{}, err
	}
	_ = os.Remove(tokenFile)
	return state, nil
}

// edgeDefaultInterface, edgeCounter and edgeCounterEpoch are platform-specific
// and live in edge_agent_counters_unix.go / edge_agent_counters_windows.go.

func edgeBootID() string {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	prefix := ""
	if data, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		prefix = strings.TrimSpace(string(data)) + ":"
	}
	return prefix + hex.EncodeToString(random)
}

func edgeCollect(sessionID string, sequence int64) (NodeReport, error) {
	return edgeCollectWithInterfaces(sessionID, sequence, nil)
}

func edgeCollectWithInterfaces(sessionID string, sequence int64, selected []string) (NodeReport, error) {
	sample, err := collectHostNICSample(selected)
	if err != nil {
		return NodeReport{}, err
	}
	primaryIface := edgeDefaultInterface()
	if len(sample.Interfaces) > 0 && primaryIface == "" {
		primaryIface = sample.Interfaces[0]
	}
	return NodeReport{
		BootID:            sessionID,
		ReportSessionID:   sessionID,
		CounterEpoch:      sample.CounterEpoch,
		Sequence:          sequence,
		InterfaceName:     sample.InterfaceName,
		NICCounters:       sample.Counters,
		RXBytes:           sample.RXBytes,
		TXBytes:           sample.TXBytes,
		AgentVersion:      appVersion,
		NetAddresses:      edgeCollectNetAddresses(primaryIface),
		NetworkInterfaces: sample.AvailableInterfaces,
	}, nil
}

var edgeAWSMetadataMu sync.Mutex
var edgeAWSMetadataIPv4 string
var edgeAWSMetadataCheckedAt time.Time

const edgeAWSMetadataCacheDuration = 5 * time.Minute

func edgeMetadataIPv4FromResponse(value string) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil || ip.To4() == nil || !nodeAddressIsGlobalUnicast(ip) {
		return ""
	}
	return ip.To4().String()
}

// edgeAWSMetadataPublicIPv4 handles the AWS address model where the public
// IPv4 is an instance mapping and therefore does not appear in net.Interfaces.
// IMDSv2 is queried only at fixed link-local endpoints and the result is cached
// so a non-AWS Agent does not pay a metadata timeout on every full report.
func edgeAWSMetadataPublicIPv4() string {
	now := time.Now()
	edgeAWSMetadataMu.Lock()
	if !edgeAWSMetadataCheckedAt.IsZero() && now.Sub(edgeAWSMetadataCheckedAt) < edgeAWSMetadataCacheDuration {
		value := edgeAWSMetadataIPv4
		edgeAWSMetadataMu.Unlock()
		return value
	}
	edgeAWSMetadataCheckedAt = now
	edgeAWSMetadataMu.Unlock()

	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   750 * time.Millisecond,
	}
	defer client.CloseIdleConnections()
	for _, endpoint := range []string{"http://169.254.169.254", "http://[fd00:ec2::254]"} {
		tokenRequest, err := http.NewRequest(http.MethodPut, endpoint+"/latest/api/token", nil)
		if err != nil {
			continue
		}
		tokenRequest.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
		// #nosec G107 -- endpoint is one of the fixed AWS EC2 metadata addresses.
		tokenResponse, err := client.Do(tokenRequest)
		if err != nil {
			continue
		}
		token, readErr := io.ReadAll(io.LimitReader(tokenResponse.Body, 256))
		_ = tokenResponse.Body.Close()
		if readErr != nil || tokenResponse.StatusCode < 200 || tokenResponse.StatusCode >= 300 || strings.TrimSpace(string(token)) == "" {
			continue
		}
		addressRequest, err := http.NewRequest(http.MethodGet, endpoint+"/latest/meta-data/public-ipv4", nil)
		if err != nil {
			continue
		}
		addressRequest.Header.Set("X-aws-ec2-metadata-token", strings.TrimSpace(string(token)))
		// #nosec G107 -- endpoint is one of the fixed AWS EC2 metadata addresses.
		addressResponse, err := client.Do(addressRequest)
		if err != nil {
			continue
		}
		address, readErr := io.ReadAll(io.LimitReader(addressResponse.Body, 128))
		_ = addressResponse.Body.Close()
		if readErr != nil || addressResponse.StatusCode < 200 || addressResponse.StatusCode >= 300 {
			continue
		}
		if value := edgeMetadataIPv4FromResponse(string(address)); value != "" {
			edgeAWSMetadataMu.Lock()
			edgeAWSMetadataIPv4 = value
			edgeAWSMetadataMu.Unlock()
			return value
		}
	}
	edgeAWSMetadataMu.Lock()
	edgeAWSMetadataIPv4 = ""
	edgeAWSMetadataMu.Unlock()
	return ""
}

func edgeCollectNetAddresses(preferred string) []NodeNetAddress {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	result := make([]NodeNetAddress, 0, 8)
	seen := map[string]bool{}
	for _, iface := range interfaces {
		if !edgeNetworkInterfaceEligible(iface) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, raw := range addrs {
			if len(result) >= 16 {
				break
			}
			text := strings.TrimSpace(raw.String())
			if slash := strings.IndexByte(text, '/'); slash >= 0 {
				text = text[:slash]
			}
			ip := net.ParseIP(text)
			if ip == nil || !nodeAddressIsGlobalUnicast(ip) {
				continue
			}
			family := "v6"
			normalized := ip.String()
			if ip.To4() != nil {
				family = "v4"
				normalized = ip.To4().String()
			}
			key := family + ":" + normalized
			if seen[key] {
				continue
			}
			seen[key] = true
			result = append(result, NodeNetAddress{Family: family, Address: normalized, Interface: iface.Name})
		}
	}
	if !hasNetworkAddressFamily(result, "v4") {
		if address := edgeAWSMetadataPublicIPv4(); address != "" {
			result = append(result, NodeNetAddress{Family: "v4", Address: address, Interface: "metadata"})
		}
	}
	// Keep the interface used for counters first, which improves adoption
	// determinism when multiple public addresses are present.
	for i := range result {
		if result[i].Interface == preferred {
			result[0], result[i] = result[i], result[0]
			break
		}
	}
	return result
}

const edgeControllerAddressCacheDuration = 5 * time.Minute

type edgeControllerAddressCacheEntry struct {
	checkedAt time.Time
	address   string
}

var edgeControllerAddressCache struct {
	sync.Mutex
	entries map[string]edgeControllerAddressCacheEntry
}

func edgeControllerAddressProbeNetwork(family string) (string, bool) {
	switch family {
	case "v4":
		return "tcp4", true
	case "v6":
		return "tcp6", true
	default:
		return "", false
	}
}

func edgeControllerAddressCacheKey(controller, token, family string) string {
	tokenDigest := sha256.Sum256([]byte(token))
	return strings.TrimRight(controller, "/") + "|" + hex.EncodeToString(tokenDigest[:]) + "|" + family
}

func edgeFetchControllerObservedAddress(ctx context.Context, client *http.Client, controller, token, family string) (NodeNetAddress, bool) {
	if client == nil || (family != "v4" && family != "v6") {
		return NodeNetAddress{}, false
	}
	var response struct {
		Family  string `json:"family"`
		Address string `json:"address"`
	}
	endpoint := strings.TrimRight(controller, "/") + "/api/agent/observed-address"
	if err := edgeAPIRequest(ctx, client, http.MethodPost, endpoint, token, map[string]string{"family": family}, &response); err != nil {
		return NodeNetAddress{}, false
	}
	if response.Family != family {
		return NodeNetAddress{}, false
	}
	v4, v6 := publicNodeAddressFamilies(response.Address)
	address := v4
	if family == "v6" {
		address = v6
	}
	if address == "" {
		return NodeNetAddress{}, false
	}
	return NodeNetAddress{Family: family, Address: address, Interface: "controller"}, true
}

func edgeProbeControllerObservedAddress(ctx context.Context, controller, token, family string) string {
	network, ok := edgeControllerAddressProbeNetwork(family)
	if !ok {
		return ""
	}
	dialer := &net.Dialer{Timeout: 900 * time.Millisecond, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   900 * time.Millisecond,
		ResponseHeaderTimeout: 900 * time.Millisecond,
		DialContext: func(dialContext context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(dialContext, network, address)
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	address, ok := edgeFetchControllerObservedAddress(probeCtx, client, controller, token, family)
	if !ok {
		return ""
	}
	return address.Address
}

func edgeCachedControllerObservedAddress(ctx context.Context, controller, token, family string) (NodeNetAddress, bool) {
	key := edgeControllerAddressCacheKey(controller, token, family)
	now := time.Now()
	edgeControllerAddressCache.Lock()
	if edgeControllerAddressCache.entries == nil {
		edgeControllerAddressCache.entries = make(map[string]edgeControllerAddressCacheEntry)
	}
	if cached, ok := edgeControllerAddressCache.entries[key]; ok && now.Sub(cached.checkedAt) < edgeControllerAddressCacheDuration {
		edgeControllerAddressCache.Unlock()
		if cached.address == "" {
			return NodeNetAddress{}, false
		}
		return NodeNetAddress{Family: family, Address: cached.address, Interface: "controller"}, true
	}
	edgeControllerAddressCache.Unlock()
	address := edgeProbeControllerObservedAddress(ctx, controller, token, family)
	edgeControllerAddressCache.Lock()
	edgeControllerAddressCache.entries[key] = edgeControllerAddressCacheEntry{checkedAt: time.Now(), address: address}
	edgeControllerAddressCache.Unlock()
	if address == "" {
		return NodeNetAddress{}, false
	}
	return NodeNetAddress{Family: family, Address: address, Interface: "controller"}, true
}

func edgeDiscoverControllerObservedAddresses(ctx context.Context, controller, token string, existing []NodeNetAddress, interfaces []NodeNetworkInterface) {
	var probes sync.WaitGroup
	for _, family := range []string{"v4", "v6"} {
		if hasNetworkAddressFamily(existing, family) {
			continue
		}
		if family == "v6" && nodeReportsNoIPv6(appVersion, interfaces, existing) {
			continue
		}
		probes.Add(1)
		go func(family string) {
			defer probes.Done()
			_, _ = edgeCachedControllerObservedAddress(ctx, controller, token, family)
		}(family)
	}
	probes.Wait()
}

func edgeNetworkInterfaceReportsIPv6(ip net.IP) bool {
	return ip != nil && ip.To4() == nil && ip.IsGlobalUnicast()
}

// trafficOctetsToBytes converts an unsigned interface octet counter into the
// signed byte accounting used by reports, clamping at the int64 maximum. A
// 64-bit NIC counter only reaches that bound after 8 exabytes, far past any
// reset window, but the conversion must not be allowed to wrap negative.
func trafficOctetsToBytes(value uint64) int64 {
	if value > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(value)
}

func edgeNetworkInterfaceNameEligible(name string) bool {
	return !nicInterfaceNameIsVirtual(name)
}

func edgeNetworkInterfaceEligible(iface net.Interface) bool {
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return false
	}
	return edgeNetworkInterfaceNameEligible(iface.Name)
}

func edgeCollectNetworkInterfaces() []NodeNetworkInterface {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	result := make([]NodeNetworkInterface, 0, len(interfaces))
	for _, iface := range interfaces {
		if !edgeNetworkInterfaceEligible(iface) || len(iface.Name) > 15 || strings.EqualFold(iface.Name, "metadata") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		reported := NodeNetworkInterface{Name: iface.Name}
		for _, raw := range addrs {
			text := strings.TrimSpace(raw.String())
			if slash := strings.IndexByte(text, '/'); slash >= 0 {
				text = text[:slash]
			}
			ip := net.ParseIP(text)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
				continue
			}
			if ip.To4() != nil {
				reported.IPv4 = true
				continue
			}
			if edgeNetworkInterfaceReportsIPv6(ip) {
				reported.IPv6 = true
			}
		}
		if reported.IPv4 || reported.IPv6 {
			result = append(result, reported)
		}
	}
	return normalizeReportedNetworkInterfaces(result)
}

func hasNetworkAddressFamily(addresses []NodeNetAddress, family string) bool {
	for _, address := range addresses {
		if address.Family == family {
			return true
		}
	}
	return false
}

func edgeLiveReportLoop(ctx context.Context, client *http.Client, controller, token, sessionID string, _ int64, runtime *edgeAgentRuntime) error {
	if runtime == nil {
		return nil
	}
	loopCtx, stop := context.WithCancel(ctx)
	defer stop()

	// Sampling must keep its fixed cadence even while the Controller is slow.
	// A small bounded queue absorbs transient latency; when it fills, discard
	// the oldest sample so the sender converges on current state. Cumulative
	// counters let the Controller reconcile the skipped interval without losing
	// accounted bytes.
	const liveReportQueueSize = 8
	reports := make(chan NodeLiveReport, liveReportQueueSize)
	go func() {
		defer close(reports)
		sequence := int64(0)
		capture := func() {
			if runtime.isQuiesced() {
				return
			}
			sequence++
			telemetrySequence, sampledAtMS, stats := runtime.captureLiveTelemetry()
			leaseID, currentEpoch := runtime.reportIdentity()
			report := NodeLiveReport{
				ReportSessionID: sessionID, SessionEpoch: currentEpoch, AgentLeaseID: leaseID,
				Sequence:          sequence,
				TelemetrySequence: telemetrySequence, SampledAtMS: sampledAtMS, SiteStats: stats,
			}
			runtime.captureLiveNICTelemetry(&report)
			select {
			case reports <- report:
				return
			default:
			}
			select {
			case <-reports:
			default:
			}
			select {
			case reports <- report:
			case <-loopCtx.Done():
			}
		}
		capture()
		ticker := time.NewTicker(agentLiveReportInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				capture()
			}
		}
	}()

	send := func(report NodeLiveReport) error {
		var ack struct{}
		// A live sample must never inherit the two-minute general API timeout:
		// one stalled Controller request would otherwise pause this loop and make
		// the dashboard appear to stop for the whole outage. Bound each attempt
		// to one reporting interval and retry once with a short backoff.
		requestCtx, cancel := context.WithTimeout(loopCtx, 1500*time.Millisecond)
		err := edgeAPIRequest(requestCtx, client, http.MethodPost, controller+"/api/agent/live", token, report, &ack)
		cancel()
		if err == nil {
			return nil
		}
		omitCounters := len(report.NICCounters) != 0 && edgeReportSchemaRejected(err)
		if omitCounters {
			report.NICCounters = nil
		}
		select {
		case <-loopCtx.Done():
			return loopCtx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		requestCtx, cancel = context.WithTimeout(loopCtx, 1500*time.Millisecond)
		err = edgeAPIRequest(requestCtx, client, http.MethodPost, controller+"/api/agent/live", token, report, &ack)
		cancel()
		if err == nil && omitCounters {
			runtime.supportsNICCounters.Store(false)
		}
		return err
	}
	var lastLog time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case report, ok := <-reports:
			if !ok {
				return nil
			}
			// Coalesce any buffered older samples to the newest queued sample
			// before sending. Every live report carries cumulative counters and
			// the latest rate, so draining stale snapshots FIFO after an outage
			// only consumes the Controller's burst limit and drops fresh data.
		coalesce:
			for {
				select {
				case newer, more := <-reports:
					if !more {
						break coalesce
					}
					report = newer
				default:
					break coalesce
				}
			}
			if err := send(report); err != nil {
				if errors.Is(err, context.Canceled) && ctx.Err() != nil {
					return nil
				}
				if isEdgeAgentRevoked(err) || isEdgeAgentStale(err) {
					return err
				}
				if lastLog.IsZero() || time.Since(lastLog) >= 30*time.Second {
					fmt.Fprintf(os.Stderr, "Meridian Agent live report failed: %v\n", err)
					lastLog = time.Now()
				}
			}
		}
	}
}

// edgeReportEventsByBudget takes both the protocol item limit and the encoded
// JSON budget into account. Without the byte budget a queue containing large
// metadata responses can exceed the Controller limit forever: the same head
// events are retried on every heartbeat and no ACK is ever possible.
func edgeReportEventsByBudget(report NodeReport, events []NodeRequestEvent) []NodeRequestEvent {
	if len(events) == 0 {
		return nil
	}
	if len(events) > maxNodeRequestEventsPerReport {
		events = events[:maxNodeRequestEventsPerReport]
	}
	// Events is omitted for both nil and empty slices. Adding the first event
	// therefore replaces the envelope's closing brace with ,"events":[...]}.
	// Marshal each value once: strings' escapes and optional/null fields then
	// have exactly the same byte cost as the eventual whole-report encoding.
	report.Events = nil
	envelope, err := json.Marshal(report)
	if err != nil {
		return nil
	}
	size := len(envelope) + len(`,"events":[]`)
	selected := 0
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			break
		}
		extra := len(encoded)
		if selected > 0 {
			extra++ // comma between array elements
		}
		if size+extra > targetAgentReportBytes {
			break
		}
		size += extra
		selected++
	}
	if selected == 0 {
		return nil
	}
	return events[:selected]
}

func edgeExecutableDigest() (string, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", "", err
	}
	file, err := os.Open(executable) // #nosec G304 -- current executable path supplied by the kernel.
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	digest := sha256.New()
	_, err = io.Copy(digest, file)
	return executable, hex.EncodeToString(digest.Sum(nil)), err
}

func edgeFetchAgentManifest(ctx context.Context, client *http.Client, controller, token string) (AgentBinaryManifest, error) {
	var manifest AgentBinaryManifest
	if err := edgeAPIRequestWithHeaders(ctx, client, http.MethodGet, controller+"/api/agent/manifest", token, nil, &manifest, http.Header{
		agentPlatformHeader: []string{goruntime.GOOS + "/" + goruntime.GOARCH},
	}); err != nil {
		return AgentBinaryManifest{}, err
	}
	asset, err := agentReleaseAssetName(manifest.Platform)
	if err != nil {
		return AgentBinaryManifest{}, err
	}
	if !strings.EqualFold(manifest.Platform, goruntime.GOOS+"/"+goruntime.GOARCH) || len(manifest.SHA256) != sha256.Size*2 {
		return AgentBinaryManifest{}, errors.New("controller returned an invalid Agent release manifest")
	}
	if manifest.DownloadURL == "/api/agent/binary" {
		binaryURL, err := edgeControllerBinaryURL(controller)
		if err != nil {
			return AgentBinaryManifest{}, err
		}
		manifest.DownloadURL = binaryURL.String()
	} else if err := validateAgentReleaseDownloadURL(manifest.DownloadURL, manifest.Version, asset); err != nil {
		return AgentBinaryManifest{}, err
	}
	return manifest, nil
}

func runEdgeAgent() (runErr error) {
	flags := flag.NewFlagSet("meridian-agent", flag.ContinueOnError)
	controllerValue := flags.String("controller", "", "controller URL")
	statePath := flags.String("state", "/var/lib/meridian-agent/state.json", "state path")
	tokenFile := flags.String("enroll-token-file", "", "one-time enrollment token file")
	once := flags.Bool("once", false, "report once and exit")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	controller, err := edgeNormalizeController(*controllerValue)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Minute, Transport: edgeHTTPTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	instanceUnlock, err := acquireAgentInstanceLock(*statePath + ".lock")
	if err != nil {
		return err
	}
	defer instanceUnlock()
	revokedMarker := *statePath + ".revoked"
	uninstallMarker := *statePath + agentUninstallMarkerSuffix
	// #nosec G304 -- statePath is an administrator-controlled Agent service option; the destructive uninstall helper separately requires the fixed managed state path.
	if markerData, markerErr := os.ReadFile(uninstallMarker); markerErr == nil {
		requestID := strings.TrimSpace(string(markerData))
		state, stateErr := edgeLoadState(*statePath)
		if filepath.Clean(*statePath) == agentManagedStatePath && stateErr == nil && state.Token != "" && state.NodeGUID != "" && agentUninstallRequestIDPattern.MatchString(requestID) {
			for ctx.Err() == nil {
				if launchErr := launchAgentUninstallHelper(controller, state.NodeGUID, requestID); launchErr != nil {
					fmt.Fprintf(os.Stderr, "Meridian Agent uninstall helper retry failed: %v\n", launchErr)
				}
				timer := time.NewTimer(30 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
				case <-timer.C:
				}
			}
			return nil
		}
		if stateErr == nil {
			stateErr = errors.New("Agent self-uninstall requires the managed state path")
		}
		fmt.Fprintf(os.Stderr, "Meridian Agent uninstall marker is invalid; keeping the service inert: %v\n", stateErr)
		<-ctx.Done()
		return nil
	} else if !errors.Is(markerErr, os.ErrNotExist) {
		return fmt.Errorf("read Agent uninstall marker: %w", markerErr)
	}
	if _, statErr := os.Stat(revokedMarker); statErr == nil {
		if !edgeEnrollmentTokenAvailable(*tokenFile) {
			fmt.Fprintln(os.Stderr, "Meridian Agent token was revoked; run the generated re-enrollment script to start it again.")
			// Keep the service quiescent instead of returning into a
			// Restart=always loop. The process has no listener or runtime at this
			// point; an operator-provided enrollment token causes the service to be
			// stopped and started again, at which point enrollment can proceed.
			<-ctx.Done()
			return nil
		}
		// The current state contains the credential that the Controller revoked.
		// Remove it before loading state so a manually supplied enrollment token
		// (or an interrupted --reenroll install) cannot accidentally keep using
		// the stale token instead of completing enrollment.
		if err := os.Remove(*statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove revoked Agent state: %w", err)
		}
		_ = os.Remove(revokedMarker)
	}
	state, err := edgeLoadState(*statePath)
	if err != nil {
		return err
	}
	if state.Token == "" {
		if strings.TrimSpace(*tokenFile) == "" {
			return errors.New("Agent is not enrolled")
		}
		state, err = edgeEnroll(ctx, client, controller, *tokenFile, *statePath)
		if err != nil {
			return err
		}
	}
	sessionEpoch, err := nextEdgeSessionEpoch(state.SessionEpoch)
	if err != nil {
		return err
	}
	state.SessionEpoch = sessionEpoch
	// A lease is issued for this process session by the first successful config
	// request. Never reuse the lease persisted by a previous process: doing so
	// lets the live reporter race that claim with a new session/epoch pair.
	if err := edgeSaveState(*statePath, state); err != nil {
		return fmt.Errorf("persist Agent session state: %w", err)
	}
	runtime := &edgeAgentRuntime{stateDir: filepath.Dir(*statePath), nodeGUID: state.NodeGUID, sessionEpoch: sessionEpoch, leaseID: ""}
	// No data-plane or live telemetry is exposed until this process has claimed
	// a fresh Controller lease and successfully applied its first config.
	runtime.quiesced.Store(true)
	spoolDir := filepath.Join(runtime.stateDir, "events")
	spoolKey, spoolKeyErr := loadOrCreateSpoolKey(filepath.Join(runtime.stateDir, "spool.key"))
	if spoolKeyErr != nil {
		_ = quarantineEventSpool(filepath.Join(runtime.stateDir, "spool.key"))
		spoolKey, spoolKeyErr = loadOrCreateSpoolKey(filepath.Join(runtime.stateDir, "spool.key"))
	}
	if spoolKeyErr != nil {
		return fmt.Errorf("initialize event spool key: %w", spoolKeyErr)
	}
	legacyDigest := sha256.Sum256([]byte(state.Token))
	if err := runtime.events.initWithRawKey(spoolDir, spoolKey, legacyDigest[:]); err != nil {
		// A bounded-read or journal integrity failure must preserve the queue.
		// Silently replacing it would lose previously accepted critical events.
		return fmt.Errorf("load event spool (original files preserved): %w", err)
	}
	defer func() {
		// Surface a failed final spool flush as a failed exit instead of
		// silently dropping the last debounce window. Never mask an existing
		// error from the main loop.
		if closeErr := runtime.close(); closeErr != nil && runErr == nil {
			runErr = closeErr
		}
	}()
	wsReporter := newEdgeWSReportClient(controller, state.Token)
	defer wsReporter.close()
	bootID := edgeBootID()
	runtime.mu.Lock()
	runtime.sessionID = bootID
	runtime.mu.Unlock()
	var fullReportSequence atomic.Int64
	var reportProtoVersion atomic.Int64
	if !*once {
		flushFinalReport := func() {
			leaseID, sessionEpochSnapshot := runtime.reportIdentity()
			if strings.TrimSpace(leaseID) == "" || sessionEpochSnapshot <= 0 {
				return
			}
			flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelFlush()
			report, pendingStats, pendingTelemetry, collectErr := runtime.captureFullTelemetry(bootID, fullReportSequence.Add(1))
			if collectErr != nil {
				return
			}
			report.AppliedConfigHash, report.AppliedConfigRevision, report.ListenerError, report.ApplyError, report.ApplyErrorAtMS, report.ApplyFailures = runtime.status()
			report.AgentLeaseID, report.SessionEpoch = leaseID, sessionEpochSnapshot
			runtime.mu.RLock()
			report.CacheClearGeneration = runtime.cacheClearGeneration
			report.ClientAccessRevision = runtime.clientAccessRevision
			report.ClientAccessHash = runtime.clientAccessHash
			report.ClientAccessAttemptedRevision = runtime.clientAccessAttemptedRevision
			report.ClientAccessError = runtime.clientAccessError
			report.SiteCounterEpoch = strconv.FormatUint(runtime.siteCounterEpoch, 10)
			runtime.mu.RUnlock()
			report.EventSpoolError, report.EventQueueDepth = runtime.eventSpoolStatus()
			report.EventDropped = runtime.events.droppedCount()
			report.Events = edgeReportEventsByBudget(report, runtime.events.snapshot())
			ack, _, flushErr := edgeReportToController(flushCtx, client, nil, controller, state.Token, report, int(reportProtoVersion.Load()))
			if flushErr != nil {
				return
			}
			runtime.commitSiteStatsWithACK(pendingStats, acknowledgedSiteIDs(ack.AcceptedSiteIDs, ack.DiscardedSiteIDs))
			runtime.commitTelemetryWithACK(
				pendingTelemetry,
				acknowledgedSiteIDs(ack.AcceptedMediaSiteIDs, ack.DiscardedMediaSiteIDs),
				acknowledgedSiteIDs(ack.AcceptedRetentionSiteIDs, ack.DiscardedRetentionSiteIDs),
				acknowledgedSiteIDs(ack.AcceptedObservationSiteIDs, ack.DiscardedObservationSiteIDs),
				acknowledgedSiteIDs(ack.AcceptedUserIdentitySiteIDs, ack.DiscardedUserIdentitySiteIDs),
			)
			accepted := make(map[int64]bool, len(ack.AcceptedEventIDs))
			for _, id := range ack.AcceptedEventIDs {
				accepted[id] = true
			}
			acceptedUIDs := make(map[string]bool, len(ack.AcceptedEventUIDs))
			for _, uid := range ack.AcceptedEventUIDs {
				acceptedUIDs[uid] = true
			}
			discarded := make(map[int64]bool, len(ack.DiscardedEventIDs))
			for _, id := range ack.DiscardedEventIDs {
				discarded[id] = true
			}
			discardedUIDs := make(map[string]bool, len(ack.DiscardedEventUIDs))
			for _, uid := range ack.DiscardedEventUIDs {
				discardedUIDs[uid] = true
			}
			ackEvents := make([]NodeRequestEvent, 0, len(report.Events))
			for _, event := range report.Events {
				if accepted[event.EventID] || discarded[event.EventID] || (event.EventUID != "" && (acceptedUIDs[event.EventUID] || discardedUIDs[event.EventUID])) {
					ackEvents = append(ackEvents, event)
				}
			}
			_ = runtime.events.ack(ackEvents)
		}
		runtime.mu.Lock()
		runtime.onQuiescedFlush = flushFinalReport
		runtime.mu.Unlock()
	}
	liveErrCh := make(chan error, 1)
	policyWake := make(chan struct{}, 1)
	policyWatchCtx, cancelPolicyWatch := context.WithCancel(ctx)
	policyWatchDone := make(chan struct{})
	go func() {
		defer close(policyWatchDone)
		edgeClientAccessWatchLoop(policyWatchCtx, client, controller, state.Token, bootID, sessionEpoch, runtime, policyWake)
	}()
	defer func() { cancelPolicyWatch(); <-policyWatchDone }()
	var liveMu sync.Mutex
	var liveCancel context.CancelFunc
	var liveDone chan struct{}
	startLiveReporter := func() {
		if *once {
			return
		}
		liveMu.Lock()
		defer liveMu.Unlock()
		if liveCancel != nil {
			return
		}
		liveCtx, cancelLive := context.WithCancel(ctx) // #nosec G118 -- the supervisor invokes cancelLive in stopLiveReporter.
		done := make(chan struct{})
		liveCancel = cancelLive
		liveDone = done
		go func() {
			defer close(done)
			if err := edgeLiveReportLoop(liveCtx, client, controller, state.Token, bootID, sessionEpoch, runtime); err != nil {
				select {
				case liveErrCh <- err:
				default:
				}
			}
		}()
	}
	stopLiveReporter := func() {
		liveMu.Lock()
		cancelLive, done := liveCancel, liveDone
		liveCancel, liveDone = nil, nil
		liveMu.Unlock()
		if cancelLive != nil {
			cancelLive()
			<-done
		}
	}
	defer stopLiveReporter()
	updates := newEdgeAgentUpdateWorker(ctx, func(updateCtx context.Context, config AgentRuntimeConfig) (*edgeAgentUpdate, error) {
		return edgePrepareAgentUpdate(updateCtx, client, controller, state.Token, config)
	})
	defer updates.close()
	reportProtocolVersion := 0
	const configRefreshInterval = 60 * time.Second
	const agentApplyRetryBase = 5 * time.Second
	const agentApplyRetryMax = 60 * time.Second
	const agentStaleRecoveryBase = 30 * time.Second
	const agentStaleRecoveryMax = 5 * time.Minute
	// agentQuiescedPollInterval bounds the supervisor loop's sleep while the
	// runtime is quiesced, keeping the CPU idle between retry attempts.
	const agentQuiescedPollInterval = 2 * time.Second
	lastConfigAt := time.Time{}
	lastPolicyRefreshAt := time.Time{}
	lastConfigAckAt := time.Time{}
	nextApplyAttempt := time.Time{}
	applyFailures := 0
	var pendingConfig *AgentRuntimeConfig
	var approvedUpdateTarget edgeAgentUpdateTarget
	updateConfigValid := false
	staleRecoveryAt := time.Time{}
	staleRecoveryDelay := agentStaleRecoveryBase
	handleStale := func() {
		updateConfigValid = false
		updates.invalidate()
		stopLiveReporter()
		edgeQuiesceStale(runtime)
		pendingConfig = nil
		applyFailures = 0
		nextApplyAttempt = time.Time{}
		if saveErr := edgeSaveState(*statePath, state); saveErr != nil {
			fmt.Fprintf(os.Stderr, "Meridian Agent stale-session state save failed: %v\n", saveErr)
		}
		lastConfigAt = time.Now()
		staleRecoveryAt = time.Now().Add(staleRecoveryDelay)
		staleRecoveryDelay *= 2
		if staleRecoveryDelay > agentStaleRecoveryMax {
			staleRecoveryDelay = agentStaleRecoveryMax
		}
	}
	handleUpdateResult := func(result edgeAgentUpdateResult) error {
		update, updateErr := updates.finish(result)
		if update != nil {
			// A revoked/stale live response may have arrived while the worker
			// finished. Process it before committing any executable replacement.
			select {
			case liveErr := <-liveErrCh:
				if isEdgeAgentRevoked(liveErr) {
					updates.invalidate()
					update.discard()
					return liveErr
				}
				if isEdgeAgentStale(liveErr) {
					handleStale()
				}
			default:
			}
			applied, revision, _, _, _, _ := runtime.status()
			leaseID, epoch := runtime.reportIdentity()
			if runtime.isQuiesced() || !updateConfigValid || !updates.allowed || updates.target.configHash != applied || updates.target.configRevision != revision || updates.target.nodeGUID != strings.TrimSpace(state.NodeGUID) || updates.target.leaseID != leaseID || updates.target.sessionEpoch != epoch {
				update.discard()
				return nil
			}
			updateErr = commitEdgeAgentRuntimeUpdate(ctx, runtime, update)
			if !errors.Is(updateErr, errEdgeAgentUpdated) {
				return updateErr
			}
		}
		if isEdgeAgentRevoked(updateErr) {
			updates.invalidate()
			return updateErr
		}
		if isEdgeAgentStale(updateErr) {
			handleStale()
			return nil
		}
		if errors.Is(updateErr, errEdgeAgentUpdated) {
			return updateErr
		}
		if updateErr != nil && !errors.Is(updateErr, context.Canceled) {
			fmt.Fprintf(os.Stderr, "Meridian Agent update failed: %v\n", updateErr)
		}
		return nil
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case liveErr := <-liveErrCh:
			if isEdgeAgentRevoked(liveErr) {
				updates.invalidate()
				return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
			}
			if isEdgeAgentStale(liveErr) {
				handleStale()
			}
		default:
		}
		select {
		case result := <-updates.results:
			if updateErr := handleUpdateResult(result); updateErr != nil {
				if isEdgeAgentRevoked(updateErr) {
					return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
				}
				return updateErr
			}
		default:
		}
		select {
		case <-policyWake:
			lastConfigAt = time.Time{}
		default:
		}
		now := time.Now()
		if !staleRecoveryAt.IsZero() {
			if now.Before(staleRecoveryAt) {
				timer := time.NewTimer(time.Until(staleRecoveryAt))
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case result := <-updates.results:
					timer.Stop()
					if updateErr := handleUpdateResult(result); updateErr != nil {
						if isEdgeAgentRevoked(updateErr) {
							return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
						}
						return updateErr
					}
				case <-timer.C:
				}
				continue
			}
			staleRecoveryAt = time.Time{}
			lastConfigAt = time.Time{}
		}
		if lastConfigAt.IsZero() || now.Sub(lastConfigAt) >= configRefreshInterval {
			// Record the attempt even when the Controller is temporarily
			// unavailable, otherwise a network outage would create a tight fetch
			// loop while the normal report loop is still running.
			lastConfigAt = now
			var config AgentRuntimeConfig
			headers := http.Header{
				agentPlatformHeader: []string{goruntime.GOOS + "/" + goruntime.GOARCH},
				agentVersionHeader:  []string{appVersion},
				agentSessionHeader:  []string{bootID},
				agentEpochHeader:    []string{strconv.FormatInt(sessionEpoch, 10)},
			}
			if goruntime.GOOS == "linux" && filepath.Clean(*statePath) == agentManagedStatePath {
				headers.Set(agentCapabilitiesHeader, agentSelfUninstallCapability)
			}
			if err := edgeAPIRequestWithHeaders(ctx, client, http.MethodGet, controller+"/api/agent/config", state.Token, nil, &config, headers); err != nil {
				updateConfigValid = false
				updates.invalidate()
				if isEdgeAgentRevoked(err) {
					return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
				}
				if isEdgeAgentStale(err) {
					handleStale()
					continue
				}
				fmt.Fprintf(os.Stderr, "Meridian Agent config fetch failed: %v\n", err)
			} else if config.UninstallRequestID != "" {
				if !agentSelfUninstallRequestMatches(config, state.NodeGUID) {
					updateConfigValid = false
					updates.invalidate()
					fmt.Fprintln(os.Stderr, "Meridian Agent rejected an uninstall command with a mismatched node identity")
				} else {
					// A valid uninstall request must stop serving immediately, even
					// while the detached helper is starting or waiting for network
					// access. Keep the process alive only to retry helper launch; the
					// durable marker makes the next service start inert as well.
					updateConfigValid = false
					updates.invalidate()
					pendingConfig = nil
					stopLiveReporter()
					if quiesceErr := runtime.quiesce(false); quiesceErr != nil {
						fmt.Fprintf(os.Stderr, "Meridian Agent stopped serving for uninstall; event spool flush failed: %v\n", quiesceErr)
					}
					for ctx.Err() == nil {
						if uninstallErr := edgeScheduleAgentUninstall(controller, state.NodeGUID, config.UninstallRequestID); uninstallErr == nil {
							break
						} else {
							fmt.Fprintf(os.Stderr, "Meridian Agent could not start the self-uninstall helper; retrying while offline: %v\n", uninstallErr)
						}
						timer := time.NewTimer(30 * time.Second)
						select {
						case <-ctx.Done():
							timer.Stop()
						case <-timer.C:
						}
					}
					return nil
				}
			} else if configErr := validateAgentConfigEnvelope(config); configErr != nil {
				updateConfigValid = false
				updates.invalidate()
				fmt.Fprintf(os.Stderr, "Meridian Agent rejected config: %v\n", configErr)
			} else {
				reportProtocolVersion = edgeReportProtocolVersion(config)
				approvedUpdateTarget = agentUpdateTarget(config, sessionEpoch)
				updateConfigValid = true
				if !updates.matches(config, sessionEpoch) {
					updates.invalidate()
				}
				runtime.setLeaseID(config.AgentLeaseID)
				runtime.supportsNICCounters.Store(config.SupportsNICCounters)
				runtime.setBillingInterfaces(config.BillingInterfaces)
				// A new identity must be applied atomically. Updating the old
				// bundle before apply would leak a failed candidate's quota into
				// the still-serving configuration. Hash-stable refreshes are the
				// only path allowed to mutate the live baseline in place.
				appliedHash, appliedRevision, _, _, _, _ := runtime.status()
				if !runtime.isQuiesced() && agentConfigIdentityEqual(config, AgentRuntimeConfig{ConfigHash: appliedHash, ConfigRevision: appliedRevision}) {
					runtime.syncSiteTrafficLimits(config)
				}
				// Refresh the pending payload when the Controller sends a newer
				// hash, but do not reset an in-progress retry backoff when the
				// same failing configuration is fetched again after a report ACK.
				if pendingConfig == nil || !agentConfigIdentityEqual(*pendingConfig, config) {
					pendingConfig = &config
					nextApplyAttempt = now
					applyFailures = 0
				} else {
					pendingConfig = &config
				}
			}
		}
		if pendingConfig != nil && (nextApplyAttempt.IsZero() || !now.Before(nextApplyAttempt)) {
			candidate := *pendingConfig
			applied, appliedRevision, _, _, _, _ := runtime.status()
			if !runtime.isQuiesced() && agentConfigIdentityEqual(*pendingConfig, AgentRuntimeConfig{ConfigHash: applied, ConfigRevision: appliedRevision}) {
				if updateConfigValid && approvedUpdateTarget == agentUpdateTarget(candidate, sessionEpoch) {
					updates.allow(candidate, sessionEpoch)
				}
				pendingConfig = nil
				applyFailures = 0
				nextApplyAttempt = time.Time{}
			} else if err := runtime.apply(*pendingConfig); err != nil {
				updates.invalidate()
				fmt.Fprintf(os.Stderr, "Meridian Agent config apply failed: %v\n", err)
				applyFailures++
				delay := agentApplyRetryBase
				for attempt := 1; attempt < applyFailures && delay < agentApplyRetryMax; attempt++ {
					delay *= 2
					if delay >= agentApplyRetryMax {
						delay = agentApplyRetryMax
						break
					}
				}
				nextApplyAttempt = now.Add(delay)
			} else {
				if updateConfigValid && approvedUpdateTarget == agentUpdateTarget(candidate, sessionEpoch) {
					updates.allow(candidate, sessionEpoch)
				}
				pendingConfig = nil
				applyFailures = 0
				nextApplyAttempt = time.Time{}
				staleRecoveryDelay = agentStaleRecoveryBase
				startLiveReporter()
			}
		}
		if runtime.isQuiesced() {
			if *once {
				return nil
			}
			leaseID, _ := runtime.reportIdentity()
			_, _, quiescedListenerErr, quiescedApplyErr, _, _ := runtime.status()
			canReportStartupFailure := leaseID != "" && staleRecoveryAt.IsZero() && (quiescedApplyErr != "" || quiescedListenerErr != "")
			if !canReportStartupFailure {
				// A quiesced runtime has nothing to report or apply. Sleep instead
				// of spinning: the next fetch/apply attempt is gated by
				// lastConfigAt/nextApplyAttempt and stale recovery waits on
				// staleRecoveryAt, so a failing controller or a failing apply must
				// not burn a CPU core while those timers run out.
				timer := time.NewTimer(agentQuiescedPollInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case result := <-updates.results:
					timer.Stop()
					if updateErr := handleUpdateResult(result); updateErr != nil {
						if isEdgeAgentRevoked(updateErr) {
							return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
						}
						return updateErr
					}
				case <-timer.C:
				}
				continue
			}
		}
		// The optional release service never gates configuration application or
		// complete reporting. It only prepares one cancellable download.
		if !*once && !runtime.isQuiesced() {
			updates.start(time.Now())
		}
		refreshImmediately := false
		report, pendingStats, pendingTelemetry, collectErr := runtime.captureFullTelemetry(bootID, fullReportSequence.Add(1))
		if collectErr != nil {
			fmt.Fprintf(os.Stderr, "Meridian Agent traffic collection failed: %v\n", collectErr)
		} else {
			edgeDiscoverControllerObservedAddresses(ctx, controller, state.Token, report.NetAddresses, report.NetworkInterfaces)
			report.AppliedConfigHash, report.AppliedConfigRevision, report.ListenerError, report.ApplyError, report.ApplyErrorAtMS, report.ApplyFailures = runtime.status()
			report.AgentLeaseID, report.SessionEpoch = runtime.reportIdentity()
			runtime.mu.RLock()
			report.CacheClearGeneration = runtime.cacheClearGeneration
			report.ClientAccessRevision = runtime.clientAccessRevision
			report.ClientAccessHash = runtime.clientAccessHash
			report.ClientAccessAttemptedRevision = runtime.clientAccessAttemptedRevision
			report.ClientAccessError = runtime.clientAccessError
			if runtime.bundle != nil && runtime.bundle.database != nil {
				if banSnap := runtime.bundle.database.watchBans.Load(); banSnap != nil {
					report.WatchBanRevision = banSnap.revision
					report.WatchBanHash = banSnap.hash
				}
			}
			report.SiteCounterEpoch = strconv.FormatUint(runtime.siteCounterEpoch, 10)
			runtime.mu.RUnlock()
			report.EventSpoolError, report.EventQueueDepth = runtime.eventSpoolStatus()
			report.EventDropped = runtime.events.droppedCount()
			report.Events = edgeReportEventsByBudget(report, runtime.events.snapshot())
			ack, reportVersion, wsErr := edgeReportToController(ctx, client, wsReporter, controller, state.Token, report, reportProtocolVersion)
			reportProtocolVersion = reportVersion
			reportProtoVersion.Store(int64(reportVersion))
			if wsErr != nil {
				if isEdgeAgentRevoked(wsErr) {
					updates.invalidate()
					return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
				}
				if isEdgeAgentStale(wsErr) {
					handleStale()
					continue
				}
				fmt.Fprintf(os.Stderr, "Meridian Agent report failed: %v\n", wsErr)
			} else {
				runtime.commitSiteStatsWithACK(pendingStats, acknowledgedSiteIDs(ack.AcceptedSiteIDs, ack.DiscardedSiteIDs))
				userIdentityACK := acknowledgedSiteIDs(ack.AcceptedUserIdentitySiteIDs, ack.DiscardedUserIdentitySiteIDs)
				if reportVersion < agentRequestProtocolVersion && len(pendingTelemetry.userIdentities) > 0 {
					// Legacy v0 Controllers strip UserIdentities before sending and never
					// return accepted_user_identity_site_ids; drain them so the Agent map
					// does not stay wedged until restart.
					for _, identity := range pendingTelemetry.userIdentities {
						if identity.SiteID > 0 {
							userIdentityACK[identity.SiteID] = true
						}
					}
				}
				runtime.commitTelemetryWithACK(
					pendingTelemetry,
					acknowledgedSiteIDs(ack.AcceptedMediaSiteIDs, ack.DiscardedMediaSiteIDs),
					acknowledgedSiteIDs(ack.AcceptedRetentionSiteIDs, ack.DiscardedRetentionSiteIDs),
					acknowledgedSiteIDs(ack.AcceptedObservationSiteIDs, ack.DiscardedObservationSiteIDs),
					userIdentityACK,
				)
				accepted := make(map[int64]bool, len(ack.AcceptedEventIDs))
				for _, id := range ack.AcceptedEventIDs {
					accepted[id] = true
				}
				acceptedUIDs := make(map[string]bool, len(ack.AcceptedEventUIDs))
				for _, uid := range ack.AcceptedEventUIDs {
					acceptedUIDs[uid] = true
				}
				discarded := make(map[int64]bool, len(ack.DiscardedEventIDs))
				for _, id := range ack.DiscardedEventIDs {
					discarded[id] = true
				}
				discardedUIDs := make(map[string]bool, len(ack.DiscardedEventUIDs))
				for _, uid := range ack.DiscardedEventUIDs {
					discardedUIDs[uid] = true
				}
				ackEvents := make([]NodeRequestEvent, 0, len(report.Events))
				for _, event := range report.Events {
					if accepted[event.EventID] || discarded[event.EventID] || (event.EventUID != "" && (acceptedUIDs[event.EventUID] || discardedUIDs[event.EventUID])) {
						ackEvents = append(ackEvents, event)
					}
				}
				if err := runtime.events.ack(ackEvents); err != nil {
					runtime.mu.Lock()
					runtime.eventSpoolError = err.Error()
					runtime.mu.Unlock()
				} else if len(ackEvents) > 0 {
					runtime.mu.Lock()
					runtime.eventSpoolError = ""
					runtime.mu.Unlock()
				}
				if ack.omitNICCounters {
					runtime.supportsNICCounters.Store(false)
				}
				if ack.BillingInterfaces != nil {
					runtime.setBillingInterfaces(*ack.BillingInterfaces)
				}
				ackNow := time.Now()
				invalidateUpdates, triggerConfigFetch, immediate := edgeApplyReportAckRefresh(ack, ackNow, &lastPolicyRefreshAt, agentPolicyRefreshRetryInterval)
				if ack.ConfigChanged {
					triggerConfigFetch, immediate = edgeShouldApplyConfigAckRefresh(ack, pendingConfig, ackNow, nextApplyAttempt, &lastConfigAckAt, agentConfigAckImmediateCooldown)
				} else {
					lastConfigAckAt = time.Time{}
				}
				if invalidateUpdates {
					updateConfigValid = false
					updates.invalidate()
				}
				if triggerConfigFetch {
					lastConfigAt = time.Time{}
				}
				if immediate {
					refreshImmediately = true
				}
			}
		}
		if *once {
			return nil
		}
		if refreshImmediately {
			// The controller has explicitly invalidated this Agent's runtime
			// snapshot. Skip the normal full-report sleep and fetch the
			// replacement configuration immediately.
			continue
		}
		select {
		case <-policyWake:
			lastConfigAt = time.Time{}
		case <-ctx.Done():
			return nil
		case result := <-updates.results:
			if updateErr := handleUpdateResult(result); updateErr != nil {
				if isEdgeAgentRevoked(updateErr) {
					return edgeQuiesceRevoked(ctx, runtime, revokedMarker)
				}
				return updateErr
			}
		case <-time.After(func() time.Duration {
			wait := agentFullReportInterval
			if pendingConfig != nil && !nextApplyAttempt.IsZero() {
				if until := time.Until(nextApplyAttempt); until < wait {
					wait = until
				}
			}
			if runtime.events.depth() > 0 {
				if wait > time.Second {
					return time.Second
				}
			}
			if wait < 0 {
				return 0
			}
			return wait
		}()):
		}
	}
}

// agentConfigIdentityEqual includes the monotonic revision alongside the
// content hash. A revision can change while the serialized runtime content
// returns to an earlier value (for example an edit is reverted); treating the
// hash alone as an acknowledgement would leave the Controller's CAS revision
// permanently pending.
func agentConfigIdentityEqual(left, right AgentRuntimeConfig) bool {
	return strings.TrimSpace(left.ConfigHash) == strings.TrimSpace(right.ConfigHash) &&
		left.ConfigRevision == right.ConfigRevision
}
