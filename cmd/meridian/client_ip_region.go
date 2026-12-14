package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultClientIPRegionEndpoint         = "https://ip9.com.cn/get?ip={ip}"
	defaultClientIPRegionFallbackEndpoint = "http://ip-api.com/json/{ip}?fields=status,message,country,regionName,city,isp,as,org"
	clientIPRegionUnknown                 = "未知"
	clientIPRegionLocal                   = "内网/保留地址"
	clientIPRegionPending                 = "查询中"
	clientIPRegionCacheTTL       = 24 * time.Hour
	clientIPRegionFailureTTL     = 2 * time.Minute
	clientIPRegionCacheLimit     = 4096
	clientIPRegionResponseLimit  = 64 << 10
	clientIPRegionMaxWorkers     = 8
	clientIPRegionQueueCapacity  = 256
	clientIPRegionRequestTimeout = 2500 * time.Millisecond
)

type clientIPRegionCacheEntry struct {
	value     string
	expiresAt time.Time
}

type clientIPRegionEndpoint struct {
	template string
	scheme   string
	host     string
}

type clientIPRegionResolver struct {
	endpoints []clientIPRegionEndpoint
	client    *http.Client

	mu            sync.Mutex
	cache         map[string]clientIPRegionCacheEntry
	inflight      map[string]struct{}
	queue         []string
	activeWorkers int
}

func formatClientIPLookupURL(template, ip string) string {
	idx := strings.Index(template, "{ip}")
	if idx < 0 {
		return template
	}
	encoded := url.PathEscape(ip)
	if qIdx := strings.IndexByte(template, '?'); qIdx >= 0 && idx > qIdx {
		encoded = url.QueryEscape(ip)
	}
	return template[:idx] + encoded + template[idx+len("{ip}"):]
}

func parseClientIPRegionEndpoint(endpoint string, allowHTTPFallbackHost bool) (clientIPRegionEndpoint, error) {
	endpoint = strings.TrimSpace(endpoint)
	if strings.Count(endpoint, "{ip}") != 1 {
		return clientIPRegionEndpoint{}, fmt.Errorf("CLIENT_IP_REGION_ENDPOINT must contain {ip}")
	}
	const marker = "meridian-region-ip-template"
	probe, err := url.Parse(strings.Replace(endpoint, "{ip}", marker, 1))
	if err != nil || probe.Hostname() == "" || probe.User != nil || probe.Fragment != "" {
		return clientIPRegionEndpoint{}, fmt.Errorf("CLIENT_IP_REGION_ENDPOINT is invalid")
	}
	if strings.Contains(probe.Host, marker) || strings.Contains(probe.Scheme, marker) || !strings.Contains(probe.Path+probe.RawQuery, marker) {
		return clientIPRegionEndpoint{}, fmt.Errorf("CLIENT_IP_REGION_ENDPOINT must put {ip} in its path or query")
	}
	hostLower := strings.ToLower(probe.Hostname())
	httpAllowed := probe.Scheme == "http" && (hostLower == "localhost" || dynamicIPIsLoopbackHost(hostLower) || (allowHTTPFallbackHost && hostLower == "ip-api.com"))
	if probe.Scheme != "https" && !httpAllowed {
		return clientIPRegionEndpoint{}, fmt.Errorf("CLIENT_IP_REGION_ENDPOINT must use HTTPS")
	}
	return clientIPRegionEndpoint{
		template: endpoint,
		scheme:   probe.Scheme,
		host:     probe.Host,
	}, nil
}

func newClientIPRegionResolver(endpoint string, client *http.Client) (*clientIPRegionResolver, error) {
	endpoint = strings.TrimSpace(endpoint)
	if strings.EqualFold(endpoint, "off") || strings.EqualFold(endpoint, "disabled") {
		return nil, nil
	}
	var endpoints []clientIPRegionEndpoint
	if endpoint == "" {
		primary, err := parseClientIPRegionEndpoint(defaultClientIPRegionEndpoint, false)
		if err != nil {
			return nil, err
		}
		fallback, err := parseClientIPRegionEndpoint(defaultClientIPRegionFallbackEndpoint, true)
		if err != nil {
			return nil, err
		}
		endpoints = []clientIPRegionEndpoint{primary, fallback}
	} else {
		parsed, err := parseClientIPRegionEndpoint(endpoint, true)
		if err != nil {
			return nil, err
		}
		endpoints = []clientIPRegionEndpoint{parsed}
	}
	if client == nil {
		transport := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   2 * time.Second,
			ResponseHeaderTimeout: clientIPRegionRequestTimeout,
		}
		client = &http.Client{
			Timeout:   clientIPRegionRequestTimeout,
			Transport: transport,
		}
	}
	boundedClient := *client
	boundedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &clientIPRegionResolver{
		endpoints: endpoints,
		client:    &boundedClient,
		cache:     make(map[string]clientIPRegionCacheEntry),
		inflight:  make(map[string]struct{}),
	}, nil
}

func dynamicIPIsLoopbackHost(host string) bool {
	parsed, err := netip.ParseAddr(strings.TrimSpace(host))
	return err == nil && parsed.IsLoopback()
}

func clientIPRegionStatic(ip string) (string, string) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" {
		return "", clientIPRegionUnknown
	}
	addr = addr.Unmap()
	if !dynamicIPIsPublic(addr) {
		return addr.String(), clientIPRegionLocal
	}
	return addr.String(), ""
}

func (r *clientIPRegionResolver) lookup(ip string) string {
	normalized, static := clientIPRegionStatic(ip)
	if static != "" {
		return static
	}
	if r == nil {
		return clientIPRegionUnknown
	}
	now := time.Now()
	r.mu.Lock()
	if entry, ok := r.cache[normalized]; ok {
		if entry.expiresAt.After(now) {
			r.mu.Unlock()
			return entry.value
		}
		delete(r.cache, normalized)
	}
	if _, ok := r.inflight[normalized]; ok {
		r.mu.Unlock()
		return clientIPRegionPending
	}
	if len(r.queue) >= clientIPRegionQueueCapacity && r.activeWorkers >= clientIPRegionMaxWorkers {
		// Queue is saturated: leave uncached so the next poll retries instead of
		// poisoning the cache with "未知".
		r.mu.Unlock()
		return clientIPRegionPending
	}
	r.inflight[normalized] = struct{}{}
	r.queue = append(r.queue, normalized)
	spawnWorker := false
	if r.activeWorkers < clientIPRegionMaxWorkers {
		r.activeWorkers++
		spawnWorker = true
	}
	r.mu.Unlock()

	if spawnWorker {
		go r.workerLoop()
	}
	return clientIPRegionPending
}

func (r *clientIPRegionResolver) prefetch(ip string) {
	if r == nil || strings.TrimSpace(ip) == "" {
		return
	}
	_ = r.lookup(ip)
}

func (r *clientIPRegionResolver) workerLoop() {
	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.activeWorkers--
			r.mu.Unlock()
			return
		}
		ip := r.queue[0]
		r.queue[0] = ""
		r.queue = r.queue[1:]
		if len(r.queue) == 0 {
			r.queue = nil
		}
		r.mu.Unlock()

		r.resolve(ip)
	}
}

func (r *clientIPRegionResolver) resolve(ip string) {
	value, err := r.fetch(ip)
	if err != nil || value == "" {
		r.finish(ip, clientIPRegionUnknown, clientIPRegionFailureTTL)
		return
	}
	r.finish(ip, value, clientIPRegionCacheTTL)
}

func (r *clientIPRegionResolver) fetch(ip string) (string, error) {
	var lastErr error
	for _, endpoint := range r.endpoints {
		value, err := r.fetchFromEndpoint(endpoint, ip)
		if err == nil && value != "" {
			return value, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("IP region response is empty")
}

func (r *clientIPRegionResolver) fetchFromEndpoint(endpoint clientIPRegionEndpoint, ip string) (string, error) {
	target := formatClientIPLookupURL(endpoint.template, ip)
	ctx, cancel := context.WithTimeout(context.Background(), clientIPRegionRequestTimeout)
	defer cancel()
	// #nosec G704 -- Canonical public IP only replaces path/query data in a fixed-authority endpoint; redirects are disabled.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	if req.URL.Scheme != endpoint.scheme || req.URL.Host != endpoint.host || req.URL.User != nil {
		return "", fmt.Errorf("IP region request authority mismatch")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Meridian-IP-Region/1")
	// #nosec G704 -- The request authority is verified above against the configured endpoint; no redirects are followed.
	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("IP region service returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, clientIPRegionResponseLimit+1))
	if err != nil || len(body) > clientIPRegionResponseLimit {
		return "", fmt.Errorf("invalid IP region response")
	}
	return parseClientIPRegionResponse(body, ip)
}

func formatClientIPRegionParts(values ...string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		duplicate := false
		for _, existing := range parts {
			if strings.EqualFold(existing, value) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		parts = append(parts, value)
	}
	return strings.Join(parts, " · ")
}

func parseClientIPRegionResponse(body []byte, expectedIP string) (string, error) {
	var payload struct {
		// ip9.com.cn format
		Ret  int `json:"ret"`
		Data *struct {
			IP      string `json:"ip"`
			Country string `json:"country"`
			Prov    string `json:"prov"`
			City    string `json:"city"`
			Area    string `json:"area"`
			ISP     string `json:"isp"`
		} `json:"data"`
		// ip-api.com format
		Status     string `json:"status"`
		Message    string `json:"message"`
		RegionName string `json:"regionName"`
		ISP        string `json:"isp"`
		Org        string `json:"org"`
		AS         string `json:"as"`
		// Legacy ipwho.is / generic format
		Success bool   `json:"success"`
		Country string `json:"country"`
		Region  string `json:"region"`
		City    string `json:"city"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("invalid IP region response")
	}
	var label string
	switch {
	case payload.Ret == 200 && payload.Data != nil:
		if rawIP := strings.TrimSpace(payload.Data.IP); rawIP != "" && expectedIP != "" {
			if parsed, err := netip.ParseAddr(rawIP); err != nil || parsed.Unmap().String() != expectedIP {
				return "", fmt.Errorf("IP region response IP mismatch")
			}
		}
		label = formatClientIPRegionParts(payload.Data.Country, payload.Data.Prov, payload.Data.City, payload.Data.ISP)
	case strings.EqualFold(strings.TrimSpace(payload.Status), "success"):
		network := strings.TrimSpace(payload.ISP)
		if network == "" {
			network = strings.TrimSpace(payload.Org)
		}
		if network == "" {
			network = strings.TrimSpace(payload.AS)
		}
		label = formatClientIPRegionParts(payload.Country, payload.RegionName, payload.City, network)
	case payload.Success:
		label = formatClientIPRegionParts(payload.Country, payload.Region, payload.City)
	default:
		return "", fmt.Errorf("invalid IP region response")
	}
	if label == "" {
		return "", fmt.Errorf("IP region response is empty")
	}
	return label, nil
}

func (r *clientIPRegionResolver) finish(ip, value string, ttl time.Duration) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inflight, ip)
	for key, entry := range r.cache {
		if !entry.expiresAt.After(now) {
			delete(r.cache, key)
		}
	}
	if len(r.cache) >= clientIPRegionCacheLimit {
		for key := range r.cache {
			delete(r.cache, key)
			break
		}
	}
	r.cache[ip] = clientIPRegionCacheEntry{value: value, expiresAt: now.Add(ttl)}
}

func (r *clientIPRegionResolver) enrich(logs []RequestLog) {
	for index := range logs {
		logs[index].ClientRegion = r.lookup(logs[index].ClientIP)
	}
}
