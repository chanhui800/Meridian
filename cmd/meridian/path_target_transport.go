package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errPathTargetBlocked = errors.New("path-target destination is not publicly reachable")

type pathTargetResolvedAddressesContextKey struct{}

type pathTargetResolvedAddresses struct {
	authority  string
	addresses  []net.IP
	policy     *dynamicSelfTargetPolicy
	generation uint64
}

// pathTargetTransport validates every request target and pins the complete
// validated DNS result into the request context. Its DialContext uses only
// those numeric addresses, so the default resolver or environment proxies
// cannot turn a checked public hostname into a private destination.
type pathTargetTransport struct {
	transport *http.Transport
	resolver  dynamicIPResolver
	policies  *dynamicSelfTargetPolicyState
	dial      dynamicDialContextFunc
}

func dialPathTargetWebSocket(ctx context.Context, target *url.URL, manager *ProxyManager) (net.Conn, error) {
	if manager == nil || manager.dynamicRuntime == nil || target == nil {
		return nil, errPathTargetBlocked
	}
	guardedTarget := *target
	switch strings.ToLower(guardedTarget.Scheme) {
	case "http", "ws":
		guardedTarget.Scheme = "http"
	case "https", "wss":
		guardedTarget.Scheme = "https"
	default:
		return nil, errPathTargetBlocked
	}
	resolver := manager.dynamicRuntime.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dial := manager.pathTargetDialer
	if dial == nil {
		dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}
		dial = dialer.DialContext
	}
	guard := &pathTargetTransport{
		resolver: resolver,
		policies: &manager.dynamicRuntime.selfTargets,
		dial:     dial,
	}
	return guard.dialTarget(ctx, &guardedTarget, "tcp")
}

func newPathTargetTransport(base *http.Transport, resolver dynamicIPResolver, policies *dynamicSelfTargetPolicyState, dial dynamicDialContextFunc) (*pathTargetTransport, error) {
	if base == nil || policies == nil {
		return nil, errors.New("path-target transport requires an HTTP transport and destination policy")
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if dial == nil {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: -1}
		dial = dialer.DialContext
	}
	transport := base.Clone()
	// Do not inherit HTTP_PROXY / HTTPS_PROXY: an environment proxy would make
	// the proxy hop the network enforcement point and could reach private
	// destinations even after this process validates the target.
	transport.Proxy = nil
	guard := &pathTargetTransport{transport: transport, resolver: resolver, policies: policies, dial: dial}
	transport.DialContext = guard.dialContext
	return guard, nil
}

func normalizedPathTargetAuthority(target *url.URL) (host, port string, ipLiteral bool, err error) {
	if target == nil || target.Opaque != "" || target.Host == "" || target.Hostname() == "" || target.User != nil || target.Fragment != "" || target.RawFragment != "" {
		return "", "", false, errPathTargetBlocked
	}
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", false, errPathTargetBlocked
	}
	host, ipLiteral, err = normalizeDynamicHostSyntax(target.Hostname())
	if err != nil || strings.Contains(target.Host, "%") {
		return "", "", false, errPathTargetBlocked
	}
	port = target.Port()
	if port == "" {
		if strings.HasSuffix(target.Host, ":") {
			return "", "", false, errPathTargetBlocked
		}
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	} else {
		value, parseErr := strconv.Atoi(port)
		if parseErr != nil || value < 1 || value > 65535 {
			return "", "", false, errPathTargetBlocked
		}
		port = strconv.Itoa(value)
	}
	return host, port, ipLiteral, nil
}

func pathTargetHostnameIsLocal(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || host == "local" || host == "internal" || host == "home" || host == "lan" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home", ".home.arpa", ".lan"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (t *pathTargetTransport) resolveTarget(ctx context.Context, target *url.URL) (pathTargetResolvedAddresses, error) {
	if t == nil || t.policies == nil || t.resolver == nil || target == nil {
		return pathTargetResolvedAddresses{}, errPathTargetBlocked
	}
	host, port, ipLiteral, err := normalizedPathTargetAuthority(target)
	if err != nil || pathTargetHostnameIsLocal(host) {
		return pathTargetResolvedAddresses{}, errPathTargetBlocked
	}
	policy, generation := t.policies.snapshot()
	if policy == nil {
		return pathTargetResolvedAddresses{}, errPathTargetBlocked
	}
	if _, denied := policy.deniedHosts[host]; denied {
		return pathTargetResolvedAddresses{}, errPathTargetBlocked
	}
	var addresses []net.IP
	if ipLiteral {
		addresses = []net.IP{net.ParseIP(host)}
	} else {
		answers, lookupErr := t.resolver.LookupIPAddr(ctx, host)
		if lookupErr != nil || len(answers) == 0 || len(answers) > maxDynamicResolvedIPCount {
			return pathTargetResolvedAddresses{}, errPathTargetBlocked
		}
		addresses = make([]net.IP, 0, len(answers))
		for _, answer := range answers {
			if answer.Zone != "" {
				return pathTargetResolvedAddresses{}, errPathTargetBlocked
			}
			addresses = append(addresses, answer.IP)
		}
	}
	validated, err := validateDynamicResolvedIPsWithPolicy(addresses, policy)
	if err != nil {
		return pathTargetResolvedAddresses{}, errPathTargetBlocked
	}
	current, currentGeneration := t.policies.snapshot()
	if current != policy || currentGeneration != generation {
		return pathTargetResolvedAddresses{}, errDynamicTransportPolicyChanged
	}
	return pathTargetResolvedAddresses{
		authority:  net.JoinHostPort(host, port),
		addresses:  validated,
		policy:     policy,
		generation: generation,
	}, nil
}

func (t *pathTargetTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t == nil || t.transport == nil || request == nil || request.URL == nil {
		return nil, errPathTargetBlocked
	}
	ctx, cancel := context.WithTimeout(request.Context(), dynamicDNSResolutionTimeout)
	resolved, err := t.resolveTarget(ctx, request.URL)
	cancel()
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(request.Context(), pathTargetResolvedAddressesContextKey{}, resolved)
	return t.transport.RoundTrip(request.Clone(ctx))
}

func (t *pathTargetTransport) dialTarget(ctx context.Context, target *url.URL, network string) (net.Conn, error) {
	resolveCtx, cancelResolve := context.WithTimeout(ctx, dynamicDNSResolutionTimeout)
	resolved, err := t.resolveTarget(resolveCtx, target)
	cancelResolve()
	if err != nil {
		return nil, err
	}
	host, port, _, err := normalizedPathTargetAuthority(target)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, pathTargetResolvedAddressesContextKey{}, resolved)
	return t.dialContext(ctx, network, net.JoinHostPort(host, port))
}

func (t *pathTargetTransport) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if t == nil || t.dial == nil || t.policies == nil {
		return nil, errPathTargetBlocked
	}
	resolved, ok := ctx.Value(pathTargetResolvedAddressesContextKey{}).(pathTargetResolvedAddresses)
	if !ok || resolved.policy == nil || len(resolved.addresses) == 0 {
		return nil, errPathTargetBlocked
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errPathTargetBlocked
	}
	normalizedHost, _, err := normalizeDynamicHostSyntax(host)
	if err != nil || net.JoinHostPort(normalizedHost, port) != resolved.authority {
		return nil, errPathTargetBlocked
	}
	current, generation := t.policies.snapshot()
	if current != resolved.policy || generation != resolved.generation {
		return nil, errDynamicTransportPolicyChanged
	}
	validated, err := validateDynamicResolvedIPsWithPolicy(resolved.addresses, resolved.policy)
	if err != nil {
		return nil, errPathTargetBlocked
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, dynamicPinnedDialTimeout)
	defer cancelDial()
	var lastErr error
	for index, ip := range validated {
		if err := dialCtx.Err(); err != nil {
			lastErr = err
			break
		}
		if err := resolved.policy.validateIP(ip); err != nil {
			return nil, errPathTargetBlocked
		}
		deadline, ok := dialCtx.Deadline()
		if !ok {
			return nil, errPathTargetBlocked
		}
		attemptTimeout := time.Until(deadline) / time.Duration(len(validated)-index)
		if index+1 < len(validated) {
			attemptTimeout = min(attemptTimeout, dynamicPinnedFallbackAttemptTimeout)
		}
		if attemptTimeout <= 0 {
			lastErr = context.DeadlineExceeded
			break
		}
		attemptCtx, stopAttempt := context.WithTimeout(dialCtx, attemptTimeout)
		connection, dialErr := t.dial(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		attemptErr := attemptCtx.Err()
		stopAttempt()
		if dialErr == nil && attemptErr == nil && dialCtx.Err() == nil {
			return connection, nil
		}
		if connection != nil {
			_ = connection.Close()
		}
		if dialErr == nil {
			dialErr = attemptErr
			if dialErr == nil {
				dialErr = dialCtx.Err()
			}
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = errPathTargetBlocked
	}
	return nil, fmt.Errorf("path-target public destination could not be reached: %w", lastErr)
}

func (t *pathTargetTransport) CloseIdleConnections() {
	if t != nil && t.transport != nil {
		t.transport.CloseIdleConnections()
	}
}

var _ http.RoundTripper = (*pathTargetTransport)(nil)
var _ interface{ CloseIdleConnections() } = (*pathTargetTransport)(nil)
