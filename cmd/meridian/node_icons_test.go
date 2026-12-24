package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProviderLogoCatalogAndSearch(t *testing.T) {
	items, allow, err := loadProviderLogoCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 422 || len(allow) != 422 {
		t.Fatalf("catalog = %d/%d, want 422", len(items), len(allow))
	}
	if _, ok := allow[items[0].File]; !ok {
		t.Fatalf("first catalog logo is not allowlisted")
	}
	needle := strings.ToLower(items[0].Name)
	found := false
	for _, item := range items {
		if strings.Contains(strings.ToLower(item.Name), needle) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("catalog search did not find %q", needle)
	}
}

func TestNormalizeNodeIconSelectionStrict(t *testing.T) {
	items, _, err := loadProviderLogoCatalog()
	if err != nil {
		t.Fatal(err)
	}
	name, url, err := normalizeNodeIconSelection("", "/api/provider-logos/"+items[0].File)
	if err != nil || name != items[0].Name || url == "" {
		t.Fatalf("built-in selection = %q, %q, %v", name, url, err)
	}
	for _, value := range []string{"http://example.com/logo.png", "data:image/png;base64,abc", "javascript:alert(1)", "/api/provider-logos/../secret.png", "/tmp/logo.svg", "/api/node-icons/not-a-hash.png"} {
		if _, _, err := normalizeNodeIconSelection("", value); err == nil {
			t.Fatalf("accepted unsafe icon URL %q", value)
		}
	}
	if _, _, err := normalizeNodeIconSelection("", "https://example.com/logo.svg#x"); err == nil {
		t.Fatal("accepted fragmented external icon")
	}
	if _, got, err := normalizeNodeIconSelection("", "/api/node-icons/0123456789abcdef0123456789abcdef.webp"); err != nil || got == "" {
		t.Fatalf("accepted upload icon = %q, %v", got, err)
	}
}

func TestNodeIconUploadTypesAndPruning(t *testing.T) {
	app := newTestApp(t)
	for _, sample := range []struct {
		name, contentType string
		data              []byte
	}{
		{"logo.png", "image/png", []byte("\x89PNG\r\n\x1a\n")},
		{"logo.jpg", "image/jpeg", []byte("\xff\xd8\xff\xe0")},
		{"logo.webp", "image/webp", []byte("RIFF\x10\x00\x00\x00WEBPVP8 \x00\x00\x00\x00")},
	} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", sample.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(sample.data)
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/node-icons/upload", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		rec := httptest.NewRecorder()
		app.handleNodeIcons(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s status=%d body=%s", sample.name, rec.Code, rec.Body.String())
		}
	}
	for _, sample := range []struct {
		name string
		data []byte
	}{{"bad.svg", []byte("<svg></svg>")}, {"bad.html", []byte("<html>")}} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, _ := writer.CreateFormFile("file", sample.name)
		_, _ = part.Write(sample.data)
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/node-icons/upload", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		rec := httptest.NewRecorder()
		app.handleNodeIcons(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("accepted %s", sample.name)
		}
	}
	dir := filepath.Join(filepath.Dir(app.db.dbPath), "node-icons")
	_ = os.MkdirAll(dir, 0700)
	unused := filepath.Join(dir, "0123456789abcdef0123456789abcdef.png")
	if err := os.WriteFile(unused, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * nodeIconUploadGrace)
	if err := os.Chtimes(unused, old, old); err != nil {
		t.Fatal(err)
	}
	app.db.pruneUnusedNodeIcons()
	if _, err := os.Stat(unused); !os.IsNotExist(err) {
		t.Fatalf("unused icon was not pruned: %v", err)
	}
}

func TestNodeIconSchemaPersistenceAndAgentHashIsolation(t *testing.T) {
	app := newTestApp(t)
	var version int
	if err := app.db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != databaseSchemaVersion {
		t.Fatalf("schema version = %d", version)
	}
	for _, column := range []string{"icon_name", "icon_url"} {
		var count int
		if err := app.db.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('control_nodes') WHERE name=?", column).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("missing control_nodes.%s", column)
		}
	}
	now := time.Now()
	first := uploadTestNodeIcon(t, app, "one")
	second := uploadTestNodeIcon(t, app, "two")
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "icon-persistence", IconName: "Example", IconURL: first}, now)
	if err != nil {
		t.Fatal(err)
	}
	if node.IconName != "Example" || node.IconURL == "" {
		t.Fatalf("icon metadata was not persisted: %#v", node)
	}
	beforeDirty := node.ConfigDirty
	updated, err := app.db.UpdateControlNode(node.ID, NodeCreateInput{Name: node.Name, Address: node.Address, AddressV4: node.AddressV4, AddressV6: node.AddressV6, DNSPublish: node.DNSPublish, Port: node.Port, Priority: node.Priority, TrafficQuota: node.TrafficQuota, BillingMode: node.BillingMode, BillingInterfaces: node.BillingInterfaces, ResetDay: node.ResetDay, IconName: "Changed", IconURL: second}, true, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.IconName != "Changed" || updated.IconURL == node.IconURL {
		t.Fatalf("icon update was not persisted: %#v", updated)
	}
	if updated.ConfigDirty != beforeDirty {
		t.Fatalf("icon update changed Agent dirty state")
	}
	var dirty int
	if err := app.db.db.QueryRow("SELECT config_dirty FROM control_nodes WHERE id=?", node.ID).Scan(&dirty); err != nil {
		t.Fatal(err)
	}
	if dirty != 0 {
		t.Fatalf("icon update marked Agent config dirty: %d", dirty)
	}
}

func TestNodeIconQuickEndpoint(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "quick-icon-node", Address: "203.0.113.55"}, now)
	if err != nil {
		t.Fatal(err)
	}
	items, _, err := loadProviderLogoCatalog()
	if err != nil || len(items) == 0 {
		t.Fatalf("catalog unavailable: %v", err)
	}
	logoURL := "/api/provider-logos/" + items[0].File

	// PUT /api/nodes/{id}/icon sets built-in provider logo without marking Agent dirty.
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/nodes/%d/icon", node.ID), strings.NewReader(fmt.Sprintf(`{"icon_name":%q,"icon_url":%q}`, items[0].Name, logoURL)))
	rec := httptest.NewRecorder()
	app.handleNodeByID(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT icon status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated ControlNode
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.IconName != items[0].Name || updated.IconURL != logoURL {
		t.Fatalf("unexpected updated icon: %#v", updated)
	}
	var dirty int
	if err := app.db.db.QueryRow("SELECT config_dirty FROM control_nodes WHERE id=?", node.ID).Scan(&dirty); err != nil {
		t.Fatal(err)
	}
	if dirty != 0 {
		t.Fatalf("quick icon update marked Agent config dirty: %d", dirty)
	}

	// Clearing icon returns to default cleanly.
	clearReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/nodes/%d/icon", node.ID), strings.NewReader(`{"icon_name":"","icon_url":""}`))
	clearRec := httptest.NewRecorder()
	app.handleNodeByID(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear icon status = %d, body = %s", clearRec.Code, clearRec.Body.String())
	}
	if err := json.Unmarshal(clearRec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.IconName != "" || updated.IconURL != "" {
		t.Fatalf("expected cleared icon, got %#v", updated)
	}

	// Method check and invalid icon rejection.
	badMethod := httptest.NewRecorder()
	app.handleNodeByID(badMethod, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/nodes/%d/icon", node.ID), nil))
	if badMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET icon status = %d, want 405", badMethod.Code)
	}
	badIcon := httptest.NewRecorder()
	app.handleNodeByID(badIcon, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/nodes/%d/icon", node.ID), strings.NewReader(`{"icon_name":"x","icon_url":"javascript:alert(1)"}`)))
	if badIcon.Code != http.StatusBadRequest {
		t.Fatalf("invalid icon status = %d, want 400", badIcon.Code)
	}
}

func TestHostTrafficIconEndpointAndOverview(t *testing.T) {
	app := newTestApp(t)
	items, _, err := loadProviderLogoCatalog()
	if err != nil || len(items) == 0 {
		t.Fatalf("catalog unavailable: %v", err)
	}
	logoURL := "/api/provider-logos/" + items[0].File

	req := httptest.NewRequest(http.MethodPut, "/api/host-traffic/icon", strings.NewReader(fmt.Sprintf(`{"icon_name":%q,"icon_url":%q}`, items[0].Name, logoURL)))
	rec := httptest.NewRecorder()
	app.handleHostTrafficIcon(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT host icon status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var state HostTrafficState
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.IconName != items[0].Name || state.IconURL != logoURL {
		t.Fatalf("unexpected host icon state: %#v", state)
	}
	overview, err := app.db.ClusterNICSummary(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.Machines) == 0 || overview.Machines[0].Kind != "host" || overview.Machines[0].IconURL != logoURL {
		t.Fatalf("expected host overview to carry icon_url %q, got %#v", logoURL, overview.Machines)
	}

	// Clearing host icon works cleanly.
	clearRec := httptest.NewRecorder()
	app.handleHostTrafficIcon(clearRec, httptest.NewRequest(http.MethodPut, "/api/host-traffic/icon", strings.NewReader(`{"icon_name":"","icon_url":""}`)))
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear host icon status = %d, body = %s", clearRec.Code, clearRec.Body.String())
	}
	if err := json.Unmarshal(clearRec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.IconName != "" || state.IconURL != "" {
		t.Fatalf("expected cleared host icon, got %#v", state)
	}
}

func TestSiteNodeScheduleIncludesSiteIcon(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSite("Cinema One", 0, "https://origin.example.test", "cinema.example.test", "", "", "", 0, 1)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if err := app.db.SaveSiteIconPack(SiteIconPack{
		Name:  "Test Pack",
		Icons: []SiteIcon{{Name: "Cinema", URL: "https://icons.example.test/cinema.png"}},
	}); err != nil {
		t.Fatalf("SaveSiteIconPack: %v", err)
	}
	if _, err := app.db.UpdateSiteIcon(site.ID, "Cinema", "https://icons.example.test/cinema.png"); err != nil {
		t.Fatalf("UpdateSiteIcon: %v", err)
	}
	schedules, err := app.db.ListSiteNodeSchedules()
	if err != nil {
		t.Fatalf("ListSiteNodeSchedules: %v", err)
	}
	var found bool
	for _, s := range schedules {
		if s.SiteID == site.ID {
			found = true
			if s.SiteIconName != "Cinema" || s.SiteIconURL != "https://icons.example.test/cinema.png" {
				t.Fatalf("unexpected site icon on schedule: %#v", s)
			}
		}
	}
	if !found {
		t.Fatalf("site %d not found in ListSiteNodeSchedules", site.ID)
	}
}
