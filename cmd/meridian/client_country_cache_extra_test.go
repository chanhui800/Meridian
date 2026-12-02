package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientCountryCacheAvailabilityModeDoesNotWait(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { started <- struct{}{}; <-r.Context().Done() }))
	defer server.Close()
	resolver := countryCacheResolver(t, server)
	done := make(chan string, 1)
	go func() { done <- resolver.lookupWithMode(context.Background(), "8.8.8.8", "availability") }()
	select {
	case got := <-done:
		if got != "" {
			t.Fatal(got)
		}
	case <-time.After(500 * time.Millisecond):
		resolver.close()
		t.Fatal("availability mode waited for provider")
	}
	<-started
	resolver.close()
}

func TestClientCountryCachePersistsFailureBackoff(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; http.Error(w, "provider unavailable", 503) }))
	defer server.Close()
	dir := t.TempDir()
	first := countryCacheResolver(t, server)
	if err := first.enablePersistence(dir); err != nil {
		t.Fatal(err)
	}
	if got := first.lookup(context.Background(), "8.8.8.8"); got != "" {
		t.Fatal(got)
	}
	first.close()
	second := countryCacheResolver(t, server)
	if err := second.enablePersistence(dir); err != nil {
		t.Fatal(err)
	}
	if got := second.lookup(context.Background(), "8.8.8.8"); got != "" {
		t.Fatal(got)
	}
	if hits != 1 {
		t.Fatal("restart bypassed provider retry backoff")
	}
}
