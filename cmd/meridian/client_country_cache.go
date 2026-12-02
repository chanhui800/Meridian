package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	clientCountryLookupStrict = "strict"
	clientCountryLookupAsync  = "async"
	clientCountryFreshTTL     = 24 * time.Hour
	clientCountryRefreshAhead = time.Hour
	// Stale results are deliberately finite: an unavailable provider may not
	// pin an obsolete country indefinitely. Age is measured from last success.
	clientCountryMaxAge      = 7 * 24 * time.Hour
	clientCountryFailureBase = 30 * time.Second
	clientCountryFailureCap  = 5 * time.Minute
)

func nextClientCountryEntry(previous clientCountryEntry, country string, now time.Time) clientCountryEntry {
	if country != "" {
		return clientCountryEntry{country: country, expires: now.Add(clientCountryFreshTTL), staleUntil: now.Add(clientCountryMaxAge), refreshAt: now.Add(clientCountryFreshTTL - clientCountryRefreshAhead)}
	}
	previous.failures = min(previous.failures+1, 8)
	backoff := min(clientCountryFailureBase*time.Duration(1<<uint(previous.failures-1)), clientCountryFailureCap)
	previous.retryAt = now.Add(backoff)
	if !previous.staleUntil.After(now) {
		previous.country = ""
	}
	return previous
}

// A separate bounded cache database survives Controller/Agent restart without
// mixing derived provider data with customer configuration or route revisions.
// Provider namespaces prevent reusing results after an administrator changes
// the configured endpoint. No persistent write runs on a cache-hit request.
type clientCountryStore struct {
	db        *sql.DB
	path      string
	namespace string
	warned    atomic.Bool
}

func openClientCountryStore(dir, endpoint string, now time.Time) (*clientCountryStore, map[string]clientCountryEntry, error) {
	if err := os.MkdirAll(dir, 0700); err != nil { // #nosec G703 -- dir is the operator-controlled database/state directory, never request input.
		return nil, nil, fmt.Errorf("create country cache directory: %w", err)
	}
	path := filepath.Join(dir, "country-cache.db")
	if info, err := os.Lstat(path); err == nil { // #nosec G703 -- fixed cache filename under the operator-controlled state directory.
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("country cache is not a regular file")
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("stat country cache: %w", err)
	} else {
		file, createErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600) // #nosec G304 G703 -- fixed local cache filename, exclusive creation; no HTTP-derived path.
		if createErr != nil {
			return nil, nil, fmt.Errorf("create country cache: %w", createErr)
		}
		if err := file.Close(); err != nil {
			return nil, nil, err
		}
	}
	if err := os.Chmod(path, 0600); err != nil { // #nosec G703 -- harden the fixed local cache file in the configured state directory.
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(250)")
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*clientCountryStore, map[string]clientCountryEntry, error) {
		_ = db.Close()
		return nil, nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS country_cache (
		ip TEXT PRIMARY KEY, namespace TEXT NOT NULL, country TEXT NOT NULL,
		fresh_until_ms INTEGER NOT NULL, stale_until_ms INTEGER NOT NULL,
		refresh_at_ms INTEGER NOT NULL, retry_at_ms INTEGER NOT NULL,
		failures INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL)`); err != nil {
		return fail(err)
	}
	digest := sha256.Sum256([]byte(endpoint))
	store := &clientCountryStore{db: db, path: path, namespace: hex.EncodeToString(digest[:])}
	if _, err := db.Exec(`DELETE FROM country_cache WHERE namespace<>? OR (stale_until_ms<=? AND retry_at_ms<=?)`, store.namespace, now.UnixMilli(), now.UnixMilli()); err != nil {
		return fail(err)
	}
	if _, err := db.Exec(`DELETE FROM country_cache WHERE ip NOT IN (SELECT ip FROM country_cache ORDER BY updated_at_ms DESC,ip LIMIT ?)`, clientCountryCacheLimit); err != nil {
		return fail(err)
	}
	rows, err := db.Query(`SELECT ip,country,fresh_until_ms,stale_until_ms,refresh_at_ms,retry_at_ms,failures FROM country_cache ORDER BY updated_at_ms DESC LIMIT ?`, clientCountryCacheLimit)
	if err != nil {
		return fail(err)
	}
	cache := make(map[string]clientCountryEntry)
	for rows.Next() {
		var ip, country string
		var freshMS, staleMS, refreshMS, retryMS int64
		var failures int
		if err := rows.Scan(&ip, &country, &freshMS, &staleMS, &refreshMS, &retryMS, &failures); err != nil {
			_ = rows.Close()
			return fail(err)
		}
		address, parseErr := netip.ParseAddr(ip)
		// Treat the derived cache as untrusted input. Bounds also reject a
		// future timestamp or malformed on-disk record that could allow forever.
		if parseErr != nil || address.Unmap().String() != ip || !dynamicIPIsPublic(address) || country != "" && !validClientCountry(country) || failures < 0 || failures > 8 || freshMS > now.Add(clientCountryFreshTTL).UnixMilli() || staleMS > now.Add(clientCountryMaxAge).UnixMilli() || retryMS > now.Add(clientCountryFailureCap).UnixMilli() || refreshMS > freshMS {
			continue
		}
		cache[ip] = clientCountryEntry{country: country, expires: time.UnixMilli(freshMS), staleUntil: time.UnixMilli(staleMS), refreshAt: time.UnixMilli(refreshMS), retryAt: time.UnixMilli(retryMS), failures: failures}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fail(err)
	}
	_ = rows.Close()
	for _, candidate := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(candidate, 0600); err != nil && !os.IsNotExist(err) { // #nosec G703 -- candidate is the fixed cache filename or its SQLite WAL/SHM sibling.
			return fail(err)
		}
	}
	return store, cache, nil
}

func (store *clientCountryStore) save(ip string, entry clientCountryEntry, now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	db := store.db
	if db == nil {
		var err error
		db, err = sql.Open("sqlite", store.path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(250)")
		if err != nil {
			return
		}
		db.SetMaxOpenConns(1)
		defer db.Close()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `INSERT INTO country_cache(ip,namespace,country,fresh_until_ms,stale_until_ms,refresh_at_ms,retry_at_ms,failures,updated_at_ms) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(ip) DO UPDATE SET namespace=excluded.namespace,country=excluded.country,fresh_until_ms=excluded.fresh_until_ms,stale_until_ms=excluded.stale_until_ms,refresh_at_ms=excluded.refresh_at_ms,retry_at_ms=excluded.retry_at_ms,failures=excluded.failures,updated_at_ms=excluded.updated_at_ms`, ip, store.namespace, entry.country, entry.expires.UnixMilli(), entry.staleUntil.UnixMilli(), entry.refreshAt.UnixMilli(), entry.retryAt.UnixMilli(), entry.failures, now.UnixMilli())
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM country_cache WHERE ip NOT IN (SELECT ip FROM country_cache ORDER BY updated_at_ms DESC,ip LIMIT ?)`, clientCountryCacheLimit)
		}
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil && store.warned.CompareAndSwap(false, true) {
		log.Printf("country cache persistence unavailable; using bounded memory cache")
	}
}

func (resolver *clientCountryResolver) enablePersistence(dir string) error {
	if resolver == nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if resolver.closed || resolver.store != nil {
		return nil
	}
	store, entries, err := openClientCountryStore(dir, resolver.endpoint, resolver.now())
	if err != nil {
		return err
	}
	// Keep no idle SQLite handles: short-lived route bundles and tests may
	// relinquish their directory before the process-level resolver closes.
	// Bounded workers open a connection only while persisting a cache miss.
	_ = store.db.Close()
	store.db = nil
	resolver.store = store
	for ip, entry := range entries {
		if len(resolver.cache) >= clientCountryCacheLimit {
			break
		}
		if _, exists := resolver.cache[ip]; !exists {
			resolver.cache[ip] = entry
		}
	}
	return nil
}

func (resolver *clientCountryResolver) close() {
	if resolver == nil {
		return
	}
	resolver.mu.Lock()
	if resolver.closed {
		resolver.mu.Unlock()
		return
	}
	resolver.closed = true
	resolver.cancel()
	resolver.mu.Unlock()
	resolver.pending.Wait()
	if resolver.store != nil && resolver.store.db != nil {
		_ = resolver.store.db.Close()
	}
}

func (d *DB) managerCountryResolver() *clientCountryResolver {
	if d == nil {
		return nil
	}
	d.countryResolverMu.Lock()
	defer d.countryResolverMu.Unlock()
	if d.countryResolver != nil {
		return d.countryResolver
	}
	resolver, err := newClientCountryResolver(os.Getenv("CLIENT_COUNTRY_ENDPOINT"), nil)
	if err != nil {
		log.Printf("country resolver disabled: invalid endpoint configuration")
		return nil
	}
	if !d.edgeEphemeral && d.dbPath != ":memory:" && !strings.HasPrefix(d.dbPath, "file:") {
		if err := resolver.enablePersistence(filepath.Dir(d.dbPath)); err != nil {
			log.Printf("country cache persistence unavailable; using bounded memory cache")
		}
	}
	d.countryResolver = resolver
	return resolver
}

func (d *DB) closeClientCountryResolver() {
	if d == nil {
		return
	}
	d.countryResolverMu.Lock()
	resolver := d.countryResolver
	d.countryResolver = nil
	d.countryResolverMu.Unlock()
	resolver.close()
}

func (runtime *edgeAgentRuntime) countryResolver() *clientCountryResolver {
	runtime.countryResolverMu.Lock()
	defer runtime.countryResolverMu.Unlock()
	if runtime.clientCountries != nil {
		return runtime.clientCountries
	}
	resolver, err := newClientCountryResolver(os.Getenv("CLIENT_COUNTRY_ENDPOINT"), nil)
	if err != nil {
		log.Printf("country resolver disabled: invalid endpoint configuration")
		return nil
	}
	if err := resolver.enablePersistence(runtime.stateDir); err != nil {
		log.Printf("country cache persistence unavailable; using bounded memory cache")
	}
	runtime.clientCountries = resolver
	return resolver
}
