package main

import (
	"crypto/rand"
	"crypto/sha256"
	"time"
)

// The signed URL carries the full, individually verified segment target. Its
// playlist ID identifies the activity clock, not a substitute target. It is
// random for each new registration so an expired link cannot be revived by
// re-fetching a playlist with the same URL and bytes.
type staticHLSPlaylist struct {
	id           string
	resources    [][sha256.Size]byte
	reservations []*dynamicAuthorityReservation
}

func (s *dynamicSiteState) reuseVODCapability(cacheKey string, now time.Time, minRemaining time.Duration) (string, bool) {
	if s == nil || s.runtime == nil || cacheKey == "" {
		return "", false
	}
	runtime := s.runtime
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.pruneCapabilitiesLocked(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || s.capabilities == nil || s.capabilityByTarget == nil {
		return "", false
	}
	token := s.capabilityByTarget[cacheKey]
	key := sha256.Sum256([]byte(token))
	entry, exists := s.capabilities[key]
	idleExpiry := time.Duration(s.limits.IdleExpirySeconds) * time.Second
	if !exists || entry.token != token || entry.cacheKey != cacheKey || !dynamicCapabilityEntryValid(entry, now, idleExpiry) {
		delete(s.capabilityByTarget, cacheKey)
		if exists && entry.token == token && entry.pendingUses == 0 {
			s.deleteCapabilityLocked(key, entry)
		}
		return "", false
	}
	if minRemaining > 0 && entry.expiresAt.Sub(now) < minRemaining {
		// Leave the near-expiry entry alive for ongoing playback, but allocate
		// a fresh playlist registration so newly sealed segments get a full clock.
		return "", false
	}
	entry.pendingUses++
	s.capabilities[key] = entry
	return token, true
}

func (s *dynamicRewriteSession) beginVOD(scope string) error {
	state := s.issuer.state
	now := time.Now()
	minRemaining := time.Duration(s.issuer.policy.limits.AbsoluteLifetimeSeconds/2) * time.Second
	if idle := time.Duration(s.issuer.policy.limits.IdleExpirySeconds) * time.Second; idle > minRemaining {
		minRemaining = idle
	}
	id, ok := state.reuseVODCapability(scope, now, minRemaining)
	if !ok {
		expires := time.Unix(now.Unix()+s.issuer.policy.limits.AbsoluteLifetimeSeconds, 0)
		id, ok = state.registerCapability(rand.Text(), scope, expires, now, nil)
		if !ok {
			return newDynamicPolicyDenialError(newDynamicProxyError(dynamicObservationReasonCapacityLimit))
		}
	}
	s.vod = &staticHLSPlaylist{id: id}
	s.minted = append(s.minted, id)
	return nil
}

func (p *staticHLSPlaylist) track(cacheKey string, reservation *dynamicAuthorityReservation) {
	p.resources = append(p.resources, sha256.Sum256([]byte(cacheKey)))
	if reservation != nil {
		p.reservations = append(p.reservations, reservation)
	}
}

func (p *staticHLSPlaylist) finish(publish bool) {
	if p == nil {
		return
	}
	for _, reservation := range p.reservations {
		reservation.finish(publish)
	}
	p.reservations = nil
}

// Account for both the per-playlist reference slice and the site's shared
// map entries. This uses the existing site/global slot and byte budgets.
const vodDescriptorBytes = sha256.Size + 128

func (s *dynamicSiteState) publishVODResourcesLocked(p *staticHLSPlaylist, now time.Time) bool {
	key := sha256.Sum256([]byte(p.id))
	entry, ok := s.capabilities[key]
	if !ok || entry.token != p.id || entry.pendingUses == 0 {
		return false
	}
	if !entry.published {
		unique := make(map[[sha256.Size]byte]struct{}, len(p.resources))
		additional := 0
		for _, digest := range p.resources {
			if _, exists := unique[digest]; exists {
				continue
			}
			unique[digest] = struct{}{}
			if s.vodReferences[digest] == 0 {
				additional++
			}
		}
		memory := int64(len(unique)*sha256.Size + additional*vodDescriptorBytes)
		if len(s.capabilities)+len(s.vodReferences)+additional > s.limits.MaxActiveCapabilities ||
			s.runtime.activeCapabilities+additional > globalDynamicMaxActiveCapabilities ||
			s.capabilityMemory+memory > globalDynamicMaxSiteCapabilityMemoryBytes ||
			s.runtime.capabilityMemory+memory > globalDynamicMaxCapabilityMemoryBytes {
			return false
		}
		if s.vodReferences == nil {
			s.vodReferences = make(map[[sha256.Size]byte]int)
		}
		entry.vodResources = make([][sha256.Size]byte, 0, len(unique))
		for digest := range unique {
			s.vodReferences[digest]++
			entry.vodResources = append(entry.vodResources, digest)
		}
		s.runtime.activeCapabilities += additional
		s.capabilityMemory += memory
		s.runtime.capabilityMemory += memory
	}
	if now.After(entry.lastUsed) {
		entry.lastUsed = now
	}
	s.capabilities[key] = entry
	return true
}

func (s *dynamicSiteState) releaseVODResourcesLocked(resources [][sha256.Size]byte) int64 {
	memory := int64(len(resources) * sha256.Size)
	for _, digest := range resources {
		if s.vodReferences[digest] > 1 {
			s.vodReferences[digest]--
		} else {
			delete(s.vodReferences, digest)
			s.runtime.activeCapabilities--
			memory += vodDescriptorBytes
		}
	}
	return memory
}

func (claims dynamicCapabilityClaims) registrationToken(token string) string {
	if claims.Playlist == "" {
		return token
	}
	if claims.Source != dynamicDiscoverySourceHLS || claims.Kind != dynamicCapabilityKindResource {
		return ""
	}
	return claims.Playlist
}
