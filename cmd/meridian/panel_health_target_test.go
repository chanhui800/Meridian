package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestPanelHealthUsesPublishedNonLoopbackHostAndSNI(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var ip net.IP
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			ip = n.IP
			break
		}
	}
	if ip == nil {
		t.Skip("no non-loopback IPv4 interface")
	}
	const domain = "panel.example.test"
	dbPath := filepath.Join(t.TempDir(), "panel.db")
	t.Setenv("PANEL_DOMAIN", "stale.example.test")
	t.Setenv("PANEL_BIND_ADDR", "")
	for _, secure := range []bool{true, false} {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
		if err != nil {
			t.Fatal(err)
		}
		app := newTestApp(t)
		app.panelTLSEnabled = secure
		app.panelHost = domain
		s := httptest.NewUnstartedServer(app.publicHostRouter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/auth/check" || requestPublicHost(r.Host) != domain || (secure && (r.TLS == nil || r.TLS.ServerName != domain)) {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
		})))
		_ = s.Listener.Close()
		s.Listener = listener
		if secure {
			s.StartTLS()
		} else {
			s.Start()
		}
		defer s.Close()
		if err := writePanelHealthMarkers(dbPath, ip.String(), domain, listener.Addr().(*net.TCPAddr).Port); err != nil {
			t.Fatal(err)
		}
		if err := runHealthcheckForDatabase(dbPath); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPanelListenAddressAndHealthMarkersCanonicalizeIPv6AndWhitespace(t *testing.T) {
	addr, err := panelListenAddress("2001:0DB8::0004", 9090)
	if err != nil || addr != "[2001:db8::4]:9090" {
		t.Fatalf("panelListenAddress canonical IPv6 = (%q, %v), want ([2001:db8::4]:9090, nil)", addr, err)
	}
	dbPath := filepath.Join(t.TempDir(), "panel.db")
	if err := writePanelHealthMarkers(dbPath, "0:0:0:0:0:0:0:1", "panel.example.test", 9090); err != nil {
		t.Fatal(err)
	}
	hosts, domain, err := panelHealthTargets(dbPath)
	if err != nil || len(hosts) != 1 || hosts[0] != "::1" || domain != "" {
		t.Fatalf("canonical loopback marker = (%v, %q, %v)", hosts, domain, err)
	}
	t.Setenv("PANEL_BIND_ADDR", "   ")
	t.Setenv("PANEL_DOMAIN", "")
	hosts, domain, err = panelHealthTargets(filepath.Join(t.TempDir(), "missing.db"))
	if err != nil || len(hosts) != 2 || hosts[0] != "127.0.0.1" || hosts[1] != "::1" || domain != "" {
		t.Fatalf("whitespace PANEL_BIND_ADDR = (%v, %q, %v)", hosts, domain, err)
	}
}
