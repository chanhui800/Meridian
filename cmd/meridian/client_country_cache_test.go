package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func countryCacheResolver(t *testing.T, server *httptest.Server) *clientCountryResolver {
	t.Helper()
	resolver, err := newClientCountryResolver(server.URL+"/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resolver.close)
	return resolver
}

func TestClientCountryCacheFailureBackoffRetainsFiniteKnownResult(t *testing.T) {
	now := time.Now()
	entry := nextClientCountryEntry(clientCountryEntry{}, "CN", now)
	if entry.expires.Sub(now) != 24*time.Hour || entry.staleUntil.Sub(now) != 7*24*time.Hour {
		t.Fatal("wrong cache ages")
	}
	originalExpiry := entry.expires
	for index, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		current := now.Add(time.Duration(index+1) * time.Hour)
		entry = nextClientCountryEntry(entry, "", current)
		if entry.country != "CN" || !entry.expires.Equal(originalExpiry) || entry.retryAt.Sub(current) != want {
			t.Fatalf("attempt%d: %+v", index, entry)
		}
	}
	entry = nextClientCountryEntry(entry, "", now.Add(clientCountryMaxAge))
	if entry.country != "" {
		t.Fatal("failed refresh extended last-good maximum age")
	}
}

func TestClientCountryCacheAsyncFirstLookupAndCoalescing(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "ip": strings.TrimPrefix(r.URL.Path, "/"), "country_code": "CN"})
	}))
	defer server.Close()
	resolver := countryCacheResolver(t, server)
	start := time.Now()
	for range 50 {
		if got := resolver.lookupWithMode(context.Background(), "8.8.8.8", clientCountryLookupAsync); got != "" {
			t.Fatal(got)
		}
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("async lookup blocked")
	}
	<-started
	resolver.mu.Lock()
	lookup := resolver.inflight["8.8.8.8"]
	resolver.mu.Unlock()
	close(release)
	<-lookup.done
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "CN" {
		t.Fatal(got)
	}
	if len(started) != 0 {
		t.Fatal("same-IP async lookup duplicated")
	}
}

func TestClientCountryCacheRefreshAheadDoesNotBlockAndRetainsOnFailure(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	resolver := countryCacheResolver(t, server)
	now := time.Now()
	resolver.cache["8.8.8.8"] = nextClientCountryEntry(clientCountryEntry{}, "CN", now.Add(-clientCountryFreshTTL+30*time.Minute))
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "CN" {
		t.Fatal(got)
	}
	<-started
	resolver.mu.Lock()
	lookup := resolver.inflight["8.8.8.8"]
	resolver.mu.Unlock()
	close(release)
	<-lookup.done
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "CN" {
		t.Fatal("failure erased good cache")
	}
	resolver.mu.Lock()
	entry := resolver.cache["8.8.8.8"]
	resolver.mu.Unlock()
	if entry.failures != 1 || !entry.retryAt.After(now) {
		t.Fatal("missing refresh backoff")
	}
}

func TestClientCountryCacheHardExpiryFollowsUnknownAndRetries(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { count.Add(1); http.Error(w, "unavailable", 503) }))
	defer server.Close()
	resolver := countryCacheResolver(t, server)
	resolver.cache["8.8.8.8"] = nextClientCountryEntry(clientCountryEntry{}, "CN", time.Now().Add(-clientCountryMaxAge-time.Second))
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "" {
		t.Fatal("hard expiry used obsolete country")
	}
	for range 10 {
		resolver.lookup(context.Background(), "8.8.8.8")
	}
	if count.Load() != 1 {
		t.Fatalf("negative cache hits=%d", count.Load())
	}
}

func TestClientCountryCachePersistsAcrossRestartAndEndpointIsolation(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "ip": strings.TrimPrefix(r.URL.Path, "/"), "country_code": "CN"})
	}))
	defer server.Close()
	dir := t.TempDir()
	resolver := countryCacheResolver(t, server)
	if err := resolver.enablePersistence(dir); err != nil {
		t.Fatal(err)
	}
	if got := resolver.lookup(context.Background(), "8.8.8.8"); got != "CN" {
		t.Fatal(got)
	}
	resolver.close()
	second := countryCacheResolver(t, server)
	if err := second.enablePersistence(dir); err != nil {
		t.Fatal(err)
	}
	if got := second.lookup(context.Background(), "8.8.8.8"); got != "CN" || count.Load() != 1 {
		t.Fatalf("warm=%s hits=%d", got, count.Load())
	}
	second.close()
	third, err := newClientCountryResolver(server.URL+"/another/{ip}", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer third.close()
	if err := third.enablePersistence(dir); err != nil {
		t.Fatal(err)
	}
	if len(third.cache) != 0 {
		t.Fatal("reused different-provider country cache")
	}
}

func TestClientCountryCacheStoreBoundsAndRejectsTampering(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	store, _, err := openClientCountryStore(dir, "https://example.test/{ip}", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []struct {
		ip, country  string
		fresh, stale int64
	}{
		{"10.0.0.2", "CN", now.Add(time.Hour).UnixMilli(), now.Add(24 * time.Hour).UnixMilli()},
		{"8.8.8.8", "ZZ", now.Add(time.Hour).UnixMilli(), now.Add(24 * time.Hour).UnixMilli()},
		{"1.1.1.1", "CN", now.Add(time.Hour).UnixMilli(), now.Add(clientCountryMaxAge + time.Hour).UnixMilli()},
	} {
		_, err = store.db.Exec(`INSERT INTO country_cache VALUES(?,?,?,?,?,?,?,?,?)`, record.ip, store.namespace, record.country, record.fresh, record.stale, now.UnixMilli(), int64(0), 0, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = store.db.Close()
	store, entries, err := openClientCountryStore(dir, "https://example.test/{ip}", now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	if len(entries) != 0 {
		t.Fatalf("trusted malformed cache=%+v", entries)
	}
	// Inject many valid records in a single transaction to check restart pruning.
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for index := range clientCountryCacheLimit + 30 {
		ip := fmt.Sprintf("11.%d.%d.%d", index>>16, (index>>8)&255, index&255)
		_, err = tx.Exec(`INSERT OR REPLACE INTO country_cache VALUES(?,?,?,?,?,?,?,?,?)`, ip, store.namespace, "CN", now.Add(time.Hour).UnixMilli(), now.Add(24*time.Hour).UnixMilli(), now.UnixMilli(), int64(0), 0, now.Add(time.Second).UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = store.db.Close()
	store, entries, err = openClientCountryStore(dir, "https://example.test/{ip}", now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	var rows int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM country_cache").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows > clientCountryCacheLimit || len(entries) > clientCountryCacheLimit {
		t.Fatal("unbounded persistent cache")
	}
}

func TestClientCountryCacheShutdownCancelsInflightAndStopsNewWork(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	resolver := countryCacheResolver(t, server)
	done := make(chan string, 1)
	go func() { done <- resolver.lookup(context.Background(), "8.8.8.8") }()
	<-started
	resolver.close()
	select {
	case got := <-done:
		if got != "" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("close left waiter blocked")
	}
	if got := resolver.lookup(context.Background(), "1.1.1.1"); got != "" {
		t.Fatal("closed resolver admitted")
	}
}
