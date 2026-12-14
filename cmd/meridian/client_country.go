package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	clientCountryLookupTimeout = 2 * time.Second
	clientCountryCacheLimit    = 4096
	clientCountryWorkers       = 8
	clientCountryResponseLimit = 16 << 10
)

// Country codes are an admission contract, not translated region labels.
const isoCountryCodes = " AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW "

func validClientCountry(value string) bool {
	return len(value) == 2 && strings.Contains(isoCountryCodes, " "+value+" ")
}

func clientAccessAgentUpgradeMessage() string {
	return "country admission requires Agent v1.11.21-pre1 or newer; upgrade enabled and assigned Agents before enabling"
}

func agentSupportsClientAccess(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	return ok && (major > 1 || major == 1 && (minor > 11 || minor == 11 && patch >= 21))
}

func requireClientAccessAgentSupport(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT agent_version FROM control_nodes n WHERE `+clientAccessAffectedNodesSQL, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return err
		}
		if !agentSupportsClientAccess(version) {
			return fmt.Errorf("%s", clientAccessAgentUpgradeMessage())
		}
	}
	return rows.Err()
}

func normalizeClientCountries(value string) (string, error) {
	if len(value) > 2048 {
		return "", fmt.Errorf("client_access_allowed_countries is too long")
	}
	seen := make(map[string]bool)
	var countries []string
	for _, part := range strings.Split(strings.ToUpper(strings.TrimSpace(value)), ",") {
		country := strings.TrimSpace(part)
		if !validClientCountry(country) {
			return "", fmt.Errorf("client_access_allowed_countries must contain ISO country codes separated by commas")
		}
		if !seen[country] {
			seen[country] = true
			countries = append(countries, country)
		}
	}
	return strings.Join(countries, ","), nil
}

// AgentClientAccessPolicy is mutable admission state, excluded from route
// hashes so a setting change does not interrupt already admitted playback.
type AgentClientAccessPolicy struct {
	Version          int    `json:"version"`
	Enabled          bool   `json:"enabled"`
	AllowedCountries string `json:"allowed_countries"`
	AllowUnknown     bool   `json:"allow_unknown"`
	Revision         int64  `json:"revision,omitempty"`
	Hash             string `json:"hash,omitempty"`
	LookupMode       string `json:"lookup_mode,omitempty"`
	RelayCIDRs       string `json:"relay_cidrs,omitempty"`
}

func newAgentClientAccessPolicy(settings SystemSettings) *AgentClientAccessPolicy {
	policy := &AgentClientAccessPolicy{Version: 1, Enabled: settings.ClientAccessEnabled, AllowedCountries: settings.ClientAccessAllowedCountries, AllowUnknown: settings.ClientAccessAllowUnknown, Revision: settings.ClientAccessRevision, LookupMode: settings.ClientAccessLookupMode, RelayCIDRs: settings.ClientAccessRelayCIDRs}
	if policy.Revision < 1 {
		policy.Revision = 1
	}
	if policy.LookupMode == "" {
		policy.LookupMode = "strict"
	}
	policy.Hash = clientAccessPolicyHash(policy)
	return policy
}

func validateAgentClientAccessPolicy(policy *AgentClientAccessPolicy) error {
	if policy == nil {
		return nil
	}
	countries, countriesErr := normalizeClientCountries(policy.AllowedCountries)
	mode, modeErr := normalizeClientAccessLookupMode(policy.LookupMode)
	relays, relayErr := normalizeClientAccessRelayCIDRs(policy.RelayCIDRs)
	if policy.Version != 1 || countriesErr != nil || modeErr != nil || relayErr != nil || policy.Revision < 0 {
		return fmt.Errorf("invalid Agent client access policy")
	}
	if policy.Revision > 0 && (policy.Hash == "" || policy.Hash != clientAccessPolicyHash(policy) || countries != policy.AllowedCountries || mode != policy.LookupMode || relays != policy.RelayCIDRs) {
		return fmt.Errorf("invalid Agent client access policy checksum")
	}
	return nil
}

func applyAgentClientAccessPolicy(database *DB, policy *AgentClientAccessPolicy) error {
	if database == nil {
		return nil
	}
	if err := validateAgentClientAccessPolicy(policy); err != nil {
		return err
	}
	settings := database.currentSystemSettings()
	settings.ClientAccessEnabled, settings.ClientAccessAllowedCountries, settings.ClientAccessAllowUnknown = false, "CN", false
	settings.ClientAccessLookupMode, settings.ClientAccessRelayCIDRs, settings.ClientAccessRevision = "strict", "", 0
	if policy != nil {
		countries, _ := normalizeClientCountries(policy.AllowedCountries)
		mode, _ := normalizeClientAccessLookupMode(policy.LookupMode)
		relays, _ := normalizeClientAccessRelayCIDRs(policy.RelayCIDRs)
		settings.ClientAccessEnabled, settings.ClientAccessAllowedCountries, settings.ClientAccessAllowUnknown = policy.Enabled, countries, policy.AllowUnknown
		settings.ClientAccessLookupMode, settings.ClientAccessRelayCIDRs, settings.ClientAccessRevision = mode, relays, policy.Revision
	}
	database.systemSettings.Store(&settings)
	return nil
}

type clientCountryEntry struct {
	country    string
	expires    time.Time
	staleUntil time.Time
	refreshAt  time.Time
	retryAt    time.Time
	failures   int
}

type clientCountryLookup struct {
	done    chan struct{}
	country string
}

type clientCountryResolver struct {
	endpoint string
	scheme   string
	host     string
	client   *http.Client
	mu       sync.Mutex
	cache    map[string]clientCountryEntry
	inflight map[string]*clientCountryLookup
	workers  chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	closed   bool
	pending  sync.WaitGroup
	store    *clientCountryStore
	now      func() time.Time
}

func newClientCountryResolver(endpoint string, client *http.Client) (*clientCountryResolver, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		endpoint = defaultClientIPRegionEndpoint
	}
	if strings.EqualFold(endpoint, "off") || strings.EqualFold(endpoint, "disabled") {
		return nil, nil
	}
	if strings.Count(endpoint, "{ip}") != 1 {
		return nil, fmt.Errorf("CLIENT_COUNTRY_ENDPOINT must contain one {ip}")
	}
	const marker = "meridian-country-ip-template"
	probe, err := url.Parse(strings.Replace(endpoint, "{ip}", marker, 1))
	if err != nil || probe.Hostname() == "" || probe.User != nil || probe.Fragment != "" || probe.Scheme != "https" && !(probe.Scheme == "http" && dynamicIPIsLoopbackHost(probe.Hostname())) {
		return nil, fmt.Errorf("CLIENT_COUNTRY_ENDPOINT must be a valid HTTPS URL")
	}
	if strings.Contains(probe.Host, marker) || strings.Contains(probe.Scheme, marker) || !strings.Contains(probe.Path+probe.RawQuery, marker) {
		return nil, fmt.Errorf("CLIENT_COUNTRY_ENDPOINT must put {ip} in its path or query, never its authority")
	}
	if client == nil {
		client = &http.Client{Timeout: clientCountryLookupTimeout}
	}
	// The endpoint is a local administrator setting with a fixed authority.
	// A provider cannot redirect a client-derived lookup to another destination.
	boundedClient := *client
	boundedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithCancel(context.Background())
	return &clientCountryResolver{endpoint: endpoint, scheme: probe.Scheme, host: probe.Host, client: &boundedClient, cache: make(map[string]clientCountryEntry), inflight: make(map[string]*clientCountryLookup), workers: make(chan struct{}, clientCountryWorkers), ctx: ctx, cancel: cancel, now: time.Now}, nil
}

func (resolver *clientCountryResolver) lookup(ctx context.Context, ip string) string {
	return resolver.lookupWithMode(ctx, ip, clientCountryLookupStrict)
}

// lookupWithMode serves a bounded-age known country immediately. Traffic in the
// refresh-ahead window starts a shared asynchronous refresh; only a first or
// hard-expired lookup waits in strict mode. Async mode follows the configured
// unknown-country policy until the bounded worker obtains a result.
func (resolver *clientCountryResolver) lookupWithMode(ctx context.Context, ip, mode string) string {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if resolver == nil || err != nil || address.Zone() != "" || !dynamicIPIsPublic(address.Unmap()) || ctx.Err() != nil {
		return ""
	}
	ip = address.Unmap().String()
	resolver.mu.Lock()
	if resolver.closed {
		resolver.mu.Unlock()
		return ""
	}
	now := resolver.now()
	entry, exists := resolver.cache[ip]
	known := exists && entry.country != "" && entry.staleUntil.After(now)
	if known && entry.expires.After(now) && (entry.refreshAt.After(now) || entry.retryAt.After(now)) {
		resolver.mu.Unlock()
		return entry.country
	}
	if exists && entry.retryAt.After(now) {
		resolver.mu.Unlock()
		if known {
			return entry.country
		}
		return ""
	}
	lookup := resolver.inflight[ip]
	if lookup == nil {
		select {
		case resolver.workers <- struct{}{}:
		default:
			resolver.mu.Unlock()
			if known {
				return entry.country
			}
			return ""
		}
		lookup = &clientCountryLookup{done: make(chan struct{})}
		resolver.inflight[ip] = lookup
		resolver.pending.Add(1)
		go resolver.resolve(ip, lookup)
	}
	resolver.mu.Unlock()
	if known {
		return entry.country
	}
	if mode == clientCountryLookupAsync || mode == "availability" {
		return ""
	}
	select {
	case <-ctx.Done():
		return ""
	case <-lookup.done:
		return lookup.country
	}
}

func (resolver *clientCountryResolver) resolve(ip string, lookup *clientCountryLookup) {
	defer resolver.pending.Done()
	defer func() { <-resolver.workers }()
	ctx, cancel := context.WithTimeout(resolver.ctx, clientCountryLookupTimeout)
	country := resolver.fetch(ctx, ip)
	cancel()
	resolver.mu.Lock()
	now := resolver.now()
	entry := resolver.cache[ip]
	if !resolver.closed {
		entry = nextClientCountryEntry(entry, country, now)
		for key, cached := range resolver.cache {
			if !cached.staleUntil.After(now) && !cached.retryAt.After(now) && resolver.inflight[key] == nil {
				delete(resolver.cache, key)
			}
		}
		if _, exists := resolver.cache[ip]; !exists && len(resolver.cache) >= clientCountryCacheLimit {
			for key := range resolver.cache {
				delete(resolver.cache, key)
				break
			}
		}
		resolver.cache[ip] = entry
		if entry.country != "" && entry.staleUntil.After(now) {
			lookup.country = entry.country
		}
	}
	store := resolver.store
	closed := resolver.closed
	close(lookup.done)
	resolver.mu.Unlock()
	// Persistence is part of the bounded background work, never a cache-hit
	// request. A failed write leaves the in-memory decision usable; it must not
	// turn a successful provider lookup into unknown.
	if store != nil && !closed {
		store.save(ip, entry, now)
	}
	resolver.mu.Lock()
	delete(resolver.inflight, ip)
	resolver.mu.Unlock()
}
func (resolver *clientCountryResolver) fetch(ctx context.Context, ip string) string {
	target := formatClientIPLookupURL(resolver.endpoint, ip)
	// #nosec G704 -- Canonical public IP only replaces path/query data in a locally configured, fixed-authority endpoint; redirects are disabled.
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ""
	}
	if request.URL.Scheme != resolver.scheme || request.URL.Host != resolver.host || request.URL.User != nil {
		return ""
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Meridian-Country-Admission/1")
	// #nosec G704 -- The request authority is verified above against the fixed administrator setting; no redirects are followed.
	response, err := resolver.client.Do(request)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, clientCountryResponseLimit+1))
	if err != nil || len(body) > clientCountryResponseLimit {
		return ""
	}
	var payload struct {
		Success     bool   `json:"success"`
		IP          string `json:"ip"`
		CountryCode string `json:"country_code"`
		Ret         int    `json:"ret"`
		Data        *struct {
			IP          string `json:"ip"`
			CountryCode string `json:"country_code"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	var rawIP, rawCountry string
	switch {
	case payload.Ret == 200 && payload.Data != nil:
		rawIP = payload.Data.IP
		rawCountry = payload.Data.CountryCode
	case payload.Success:
		rawIP = payload.IP
		rawCountry = payload.CountryCode
	default:
		return ""
	}
	address, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil || address.Unmap().String() != ip {
		return ""
	}
	country := strings.ToUpper(strings.TrimSpace(rawCountry))
	if !validClientCountry(country) {
		return ""
	}
	return country
}

// clientCountryRequestIP retains the normal trusted-edge boundary but never
// mistakes an edge with missing client identity for the client itself. Login
// rate limiting deliberately falls back to the peer in requestClientKey; a
// country decision must instead preserve this ambiguity as unknown.
func clientCountryRequestIP(r *http.Request, trustedProxies []*net.IPNet) string {
	if r == nil {
		return ""
	}
	peer := remoteAddressIP(r.RemoteAddr)
	if peer == nil {
		return ""
	}
	if !isTrustedProxy(peer, trustedProxies) {
		return peer.String()
	}
	value, ok := singleForwardedHeaderValue(r.Header, "X-Real-IP")
	if !ok {
		return ""
	}
	address, err := netip.ParseAddr(value)
	if err != nil || address.Zone() != "" {
		return ""
	}
	return address.Unmap().String()
}

func (pm *ProxyManager) clientCountryAdmission(r *http.Request) string {
	settings := pm.database.currentSystemSettings()
	if !settings.ClientAccessEnabled {
		return ""
	}
	if clientRelayPeerAllowed(r, settings) {
		return ""
	}
	pm.mu.RLock()
	resolver := pm.clientCountries
	trusted := pm.trustedProxies
	pm.mu.RUnlock()
	country := resolver.lookupWithMode(r.Context(), clientCountryRequestIP(r, trusted), settings.ClientAccessLookupMode)
	if country == "" {
		if settings.ClientAccessAllowUnknown {
			return ""
		}
		return "client_country_unknown"
	}
	if strings.Contains(","+settings.ClientAccessAllowedCountries+",", ","+country+",") {
		return ""
	}
	return "client_country_denied"
}
