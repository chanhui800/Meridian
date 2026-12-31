package main

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func pruneDynamicRateWindow(values []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-time.Minute)
	first := 0
	for first < len(values) && !values[first].After(cutoff) {
		first++
	}
	return values[first:]
}

type dynamicAuthorityReservation struct {
	state      *dynamicSiteState
	authority  string
	entry      *dynamicAuthorityEntry
	resolution *dynamicAuthorityResolution
	once       sync.Once
}

type dynamicAuthorityLease struct {
	mu           sync.Mutex
	retained     bool
	once         sync.Once
	reservations []*dynamicAuthorityReservation
}

func (l *dynamicAuthorityLease) add(reservation *dynamicAuthorityReservation) {
	if l != nil && reservation != nil {
		l.reservations = append(l.reservations, reservation)
	}
}

func (l *dynamicAuthorityLease) retainThroughRewrite() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.retained = true
	l.mu.Unlock()
}

func (l *dynamicAuthorityLease) rollbackOnBodyClose() {
	if l == nil {
		return
	}
	l.mu.Lock()
	retained := l.retained
	l.mu.Unlock()
	if !retained {
		l.rollback()
	}
}

func (l *dynamicAuthorityLease) finish(commit bool) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		for _, reservation := range l.reservations {
			if commit {
				reservation.commit()
			} else {
				reservation.rollback()
			}
		}
	})
}

func (l *dynamicAuthorityLease) commit() {
	l.finish(true)
}

func (l *dynamicAuthorityLease) rollback() {
	l.finish(false)
}

// dynamicAuthorityIdleTTL bounds how long a committed, fully idle authority
// entry stays in the per-site and global tables. Without eviction the tables
// only ever grow, and once they reach the configured capacity every NEW
// authority is permanently denied with capacity_limit while previously seen
// ones keep working.
const dynamicAuthorityIdleTTL = 15 * time.Minute

// evictIdleAuthoritiesLocked drops committed entries with no in-flight
// requests that have not been used within dynamicAuthorityIdleTTL. The caller
// must hold runtime.mu and s.mu.
func (s *dynamicSiteState) evictIdleAuthoritiesLocked(runtime *dynamicRuntime, now time.Time) {
	for authority, entry := range s.authorities {
		if !entry.committed || entry.inFlight != 0 || entry.resolution != nil {
			continue
		}
		if now.Sub(time.Unix(0, entry.lastUsed)) < dynamicAuthorityIdleTTL {
			continue
		}
		delete(s.authorities, authority)
		if runtime.authorities[authority] <= 1 {
			delete(runtime.authorities, authority)
		} else {
			runtime.authorities[authority]--
		}
	}
}

// evictIdleAuthoritiesGloballyLocked sweeps every site state for stale
// authority entries. The caller must hold runtime.mu and the calling state's
// mu, which must be passed as skip: state mu is not re-entrant, so the sweep
// must never try to lock the caller's own state again.
func (runtime *dynamicRuntime) evictIdleAuthoritiesGloballyLocked(now time.Time, skip *dynamicSiteState) {
	for state := range runtime.states {
		if state == nil || state == skip {
			continue
		}
		if skip != nil && state.dynamicPlaybackState == skip.dynamicPlaybackState {
			// A draining generation of the same route uses the caller's lock.
			state.evictIdleAuthoritiesLocked(runtime, now)
			continue
		}
		state.mu.Lock()
		state.evictIdleAuthoritiesLocked(runtime, now)
		state.mu.Unlock()
	}
}

func (s *dynamicSiteState) reserveAuthority(authority string, now time.Time) (*dynamicAuthorityReservation, string) {
	if s == nil || s.runtime == nil || authority == "" {
		return nil, dynamicObservationReasonRuntimeUnavailable
	}
	runtime := s.runtime
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return nil, dynamicObservationReasonRuntimeUnavailable
	}
	if entry := s.authorities[authority]; entry != nil {
		entry.inFlight++
		entry.lastUsed = now.UnixNano()
		// Only a lookup still in progress may be shared. A completed DNS
		// result must not remain authorized for the lifetime of a long stream.
		if entry.resolution != nil {
			select {
			case <-entry.resolution.done:
				entry.resolution = nil
			default:
			}
		}
		if entry.resolution == nil {
			entry.resolution = newDynamicAuthorityResolution()
		}
		return &dynamicAuthorityReservation{
			state:      s,
			authority:  authority,
			entry:      entry,
			resolution: entry.resolution,
		}, ""
	}

	// Bound the tables before admitting a new authority so stale entries
	// cannot permanently exhaust the capacity for new ones.
	s.evictIdleAuthoritiesLocked(runtime, now)
	if len(s.authorities) >= s.limits.MaxAuthorities || runtime.authorities[authority] == 0 && len(runtime.authorities) >= globalDynamicMaxAuthorities {
		// A full global table may be caused by stale entries on other sites;
		// sweep them once before refusing. The calling state is skipped: its
		// mu is already held here and is not re-entrant.
		runtime.evictIdleAuthoritiesGloballyLocked(now, s)
		if len(s.authorities) >= s.limits.MaxAuthorities || runtime.authorities[authority] == 0 && len(runtime.authorities) >= globalDynamicMaxAuthorities {
			return nil, dynamicObservationReasonCapacityLimit
		}
	}
	s.newAuthorities = pruneDynamicRateWindow(s.newAuthorities, now)
	runtime.newAuthorities = pruneDynamicRateWindow(runtime.newAuthorities, now)
	if len(s.newAuthorities) >= s.limits.MaxNewAuthoritiesPerMinute || runtime.authorities[authority] == 0 && len(runtime.newAuthorities) >= globalDynamicMaxNewAuthoritiesMinute {
		return nil, dynamicObservationReasonRateLimit
	}
	resolution := newDynamicAuthorityResolution()
	entry := &dynamicAuthorityEntry{inFlight: 1, resolution: resolution, lastUsed: now.UnixNano()}
	s.authorities[authority] = entry
	s.newAuthorities = append(s.newAuthorities, now)
	if runtime.authorities[authority] == 0 {
		runtime.newAuthorities = append(runtime.newAuthorities, now)
	}
	runtime.authorities[authority]++
	return &dynamicAuthorityReservation{
		state:      s,
		authority:  authority,
		entry:      entry,
		resolution: resolution,
	}, ""
}

type dynamicRewriteValidationContextKey struct{}

type dynamicRewriteAuthorityValidation struct {
	policy     *dynamicSelfTargetPolicy
	generation uint64
	ips        []net.IP
}

type dynamicRewriteValidation struct {
	state       *dynamicSiteState
	authorities map[string]dynamicRewriteAuthorityValidation
}

func (r *dynamicAuthorityReservation) resolve(ctx context.Context, target *url.URL, selfTargets *dynamicSelfTargetPolicy) ([]net.IP, string) {
	if r == nil || r.state == nil || r.resolution == nil || ctx == nil || target == nil || selfTargets == nil {
		return nil, dynamicObservationReasonRuntimeUnavailable
	}
	if ctx.Err() != nil {
		return nil, dynamicObservationReasonDNSFailure
	}
	validation, _ := ctx.Value(dynamicRewriteValidationContextKey{}).(*dynamicRewriteValidation)
	policy, generation := r.state.runtime.selfTargets.snapshot()
	if validation != nil && validation.state == r.state && policy == selfTargets {
		if previous, exists := validation.authorities[r.authority]; exists && previous.policy == policy && previous.generation == generation {
			// Local interfaces can change during a document rewrite. Check the
			// complete public pin set against the live policy on every URL.
			ips, err := validateDynamicResolvedIPsWithPolicy(previous.ips, selfTargets)
			if err != nil {
				r.state.transports.invalidateAuthority(r.authority)
				if errors.Is(err, errDynamicSelfTarget) {
					return nil, dynamicObservationReasonSelfTarget
				}
				return nil, dynamicObservationReasonAddressDenied
			}
			return ips, ""
		}
	}
	resolution := r.resolution
	resolution.start.Do(func() {
		go func() {
			ips, reasonCode, duration, observed := r.state.resolveWithDNSDuration(resolution.ctx, target, selfTargets)
			resolution.ips = ips
			resolution.reasonCode = reasonCode
			resolution.dnsDuration = duration
			resolution.dnsObserved = observed
			close(resolution.done)
			// This resolution may have been replaced while older stream leases
			// are still held. Cancel only its own timer after publishing results;
			// completed waiters use done/results rather than the DNS context.
			resolution.cancel()
		}()
	})
	select {
	case <-ctx.Done():
		return nil, dynamicObservationReasonDNSFailure
	case <-resolution.done:
	}
	if resolution.dnsObserved {
		observeDynamicDNSDuration(ctx, resolution.dnsDuration)
	}
	if resolution.reasonCode != "" {
		r.state.transports.invalidateAuthority(r.authority)
		return nil, resolution.reasonCode
	}
	validated, err := validateDynamicResolvedIPsWithPolicy(resolution.ips, selfTargets)
	if err != nil {
		r.state.transports.invalidateAuthority(r.authority)
		if errors.Is(err, errDynamicSelfTarget) {
			return nil, dynamicObservationReasonSelfTarget
		}
		return nil, dynamicObservationReasonAddressDenied
	}
	if validation != nil && validation.state == r.state && policy == selfTargets {
		current, currentGeneration := r.state.runtime.selfTargets.snapshot()
		if current == policy && currentGeneration == generation {
			validation.authorities[r.authority] = dynamicRewriteAuthorityValidation{policy: policy, generation: generation, ips: validated}
		}
	}
	return validated, ""
}

func (r *dynamicAuthorityReservation) finishLocked(commit bool) {
	if r == nil || r.state == nil || r.state.runtime == nil {
		return
	}
	r.once.Do(func() {
		s := r.state
		runtime := s.runtime
		entry := s.authorities[r.authority]
		if entry == nil || entry != r.entry {
			return
		}
		if commit {
			entry.committed = true
		}
		if entry.inFlight > 0 {
			entry.inFlight--
		}
		if entry.inFlight == 0 && entry.resolution != nil {
			entry.resolution.cancel()
			entry.resolution = nil
		}
		if entry.committed || entry.inFlight > 0 {
			return
		}
		delete(s.authorities, r.authority)
		if runtime.authorities[r.authority] <= 1 {
			delete(runtime.authorities, r.authority)
		} else {
			runtime.authorities[r.authority]--
		}
	})
}

func (r *dynamicAuthorityReservation) finish(commit bool) {
	if r == nil || r.state == nil || r.state.runtime == nil {
		return
	}
	runtime := r.state.runtime
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	r.finishLocked(commit)
}

func (r *dynamicAuthorityReservation) commit() {
	r.finish(true)
}

func (r *dynamicAuthorityReservation) rollback() {
	r.finish(false)
}

func (s *dynamicSiteState) acquireStream() (func(), bool) {
	if s == nil || s.runtime == nil || s.closed.Load() {
		return nil, false
	}
	select {
	case s.runtime.streams <- struct{}{}:
	default:
		return nil, false
	}
	select {
	case s.streams <- struct{}{}:
	default:
		<-s.runtime.streams
		return nil, false
	}
	if s.closed.Load() {
		<-s.streams
		<-s.runtime.streams
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-s.streams
			<-s.runtime.streams
		})
	}, true
}

func (s *dynamicSiteState) resolve(ctx context.Context, target *url.URL, selfTargets *dynamicSelfTargetPolicy) ([]net.IP, string) {
	ips, reason, duration, observed := s.resolveWithDNSDuration(ctx, target, selfTargets)
	if observed {
		observeDynamicDNSDuration(ctx, duration)
	}
	return ips, reason
}

func (s *dynamicSiteState) resolveWithDNSDuration(ctx context.Context, target *url.URL, selfTargets *dynamicSelfTargetPolicy) ([]net.IP, string, time.Duration, bool) {
	if s == nil || s.runtime == nil || selfTargets == nil || target == nil || ctx == nil || s.closed.Load() {
		return nil, dynamicObservationReasonRuntimeUnavailable, 0, false
	}
	if err := selfTargets.validateNormalizedTarget(target); err != nil {
		return nil, dynamicObservationReasonSelfTarget, 0, false
	}
	if ip := net.ParseIP(target.Hostname()); ip != nil {
		validated, err := validateDynamicResolvedIPsWithPolicy([]net.IP{ip}, selfTargets)
		if err != nil {
			if errors.Is(err, errDynamicSelfTarget) {
				return nil, dynamicObservationReasonSelfTarget, 0, false
			}
			return nil, dynamicObservationReasonAddressDenied, 0, false
		}
		return validated, "", 0, false
	}
	select {
	case s.runtime.dnsWorkers <- struct{}{}:
		defer func() { <-s.runtime.dnsWorkers }()
	default:
		return nil, dynamicObservationReasonCapacityLimit, 0, false
	}
	resolver := s.runtime.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	started := time.Now()
	answers, err := resolver.LookupIPAddr(ctx, target.Hostname())
	duration := time.Since(started)
	if err != nil {
		return nil, dynamicObservationReasonDNSFailure, duration, true
	}
	if len(answers) == 0 {
		return nil, dynamicObservationReasonDNSFailure, duration, true
	}
	if len(answers) > s.limits.MaxDNSIPs {
		return nil, dynamicObservationReasonCapacityLimit, duration, true
	}
	ips := make([]net.IP, 0, len(answers))
	for _, answer := range answers {
		if answer.Zone != "" {
			return nil, dynamicObservationReasonAddressDenied, duration, true
		}
		ips = append(ips, answer.IP)
	}
	validated, err := validateDynamicResolvedIPsWithPolicy(ips, selfTargets)
	if err != nil {
		if errors.Is(err, errDynamicSelfTarget) {
			return nil, dynamicObservationReasonSelfTarget, duration, true
		}
		return nil, dynamicObservationReasonAddressDenied, duration, true
	}
	return validated, "", duration, true
}

func (s *dynamicSiteState) close() {
	if s == nil || s.runtime == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.transports.close()
		runtime := s.runtime
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		delete(runtime.states, s)
		s.mu.Lock()
		defer s.mu.Unlock()
		for authority, entry := range s.authorities {
			if entry.resolution != nil {
				entry.resolution.cancel()
			}
			if runtime.authorities[authority] <= 1 {
				delete(runtime.authorities, authority)
			} else {
				runtime.authorities[authority]--
			}
		}
		s.authorities = nil
		s.owners--
		if s.owners > 0 {
			return
		}
		if count := len(s.capabilities) + len(s.vodReferences); count > 0 {
			runtime.activeCapabilities -= count
			if runtime.activeCapabilities < 0 {
				runtime.activeCapabilities = 0
			}
		}
		runtime.capabilityMemory -= s.capabilityMemory
		if runtime.capabilityMemory < 0 {
			runtime.capabilityMemory = 0
		}
		s.capabilityMemory = 0
		s.capabilities = nil
		s.vodReferences = nil
		s.capabilityByTarget = nil
		s.learnedPlaybackPaths = nil
	})
}

func dynamicCanonicalAuthority(target *url.URL) string {
	if target == nil {
		return ""
	}
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host, _, err := normalizeDynamicHost(target.Hostname())
	if err != nil {
		return ""
	}
	port := target.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return ""
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(parsedPort))
}
