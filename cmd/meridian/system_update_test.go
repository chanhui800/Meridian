package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mockSystemUpdateRelease(t *testing.T, response string, code int) *int {
	t.Helper()
	systemUpdateLatestCache.Lock()
	oldVersion, oldNotes, oldFetched := systemUpdateLatestCache.version, systemUpdateLatestCache.notes, systemUpdateLatestCache.fetchedAt
	systemUpdateLatestCache.version, systemUpdateLatestCache.notes, systemUpdateLatestCache.fetchedAt = "", "", time.Time{}
	systemUpdateLatestCache.Unlock()
	oldTransport := http.DefaultTransport
	calls := 0
	http.DefaultTransport = systemUpdateRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "api.github.com" || !strings.HasSuffix(r.URL.Path, "/releases/latest") {
			t.Fatalf("unexpected release request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() {
		http.DefaultTransport = oldTransport
		systemUpdateLatestCache.Lock()
		systemUpdateLatestCache.version, systemUpdateLatestCache.notes, systemUpdateLatestCache.fetchedAt = oldVersion, oldNotes, oldFetched
		systemUpdateLatestCache.Unlock()
	})
	return &calls
}

func TestSystemUpdateReleaseNotesSnapshot(t *testing.T) {
	calls := mockSystemUpdateRelease(t, `{"tag_name":"v1.11.22","body":"  ## Fixes\n- Online update\n  "}`, http.StatusOK)
	release, err := fetchSystemUpdateLatestRelease(context.Background())
	if err != nil || release.Version != "v1.11.22" || release.Notes != "## Fixes\n- Online update" {
		t.Fatalf("unexpected release snapshot: %+v, %v", release, err)
	}
	version, err := fetchSystemUpdateLatestVersion(context.Background())
	if err != nil || version != release.Version || *calls != 1 {
		t.Fatalf("version wrapper did not share snapshot: version=%s calls=%d err=%v", version, *calls, err)
	}
	app := &App{}
	w := httptest.NewRecorder()
	app.handleSystemUpdateStatus(w, httptest.NewRequest(http.MethodGet, "/api/system/update", nil))
	var payload systemUpdateStatus
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status response: code=%d err=%v", w.Code, err)
	}
	if payload.LatestVersion != release.Version || payload.ReleaseNotes != release.Notes {
		t.Fatalf("status notes/version mismatch: %+v", payload)
	}
}

func TestSystemUpdateReleaseNotesEmptyAndRefresh(t *testing.T) {
	calls := mockSystemUpdateRelease(t, `{"tag_name":"v1.11.22","body":null}`, http.StatusOK)
	systemUpdateLatestCache.Lock()
	systemUpdateLatestCache.version, systemUpdateLatestCache.notes = "v1.11.21", "old release notes"
	systemUpdateLatestCache.fetchedAt = time.Now().Add(-2 * systemUpdateLatestCacheTTL)
	systemUpdateLatestCache.Unlock()
	release, err := fetchSystemUpdateLatestRelease(context.Background())
	if err != nil || release.Version != "v1.11.22" || release.Notes != "" || *calls != 1 {
		t.Fatalf("expired notes did not refresh atomically: %+v calls=%d err=%v", release, *calls, err)
	}
}

func TestSystemUpdateReleaseRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"tag_name":"v1.11.22-pre1","body":"unsafe"}`, http.StatusOK},
		{`{"tag_name":"v1.11.22","draft":true}`, http.StatusOK},
		{`{"tag_name":"v1.11.22","prerelease":true}`, http.StatusOK},
		{`{`, http.StatusOK},
		{`{}`, http.StatusTooManyRequests},
	} {
		t.Run(tc.body, func(t *testing.T) {
			mockSystemUpdateRelease(t, tc.body, tc.code)
			if _, err := fetchSystemUpdateLatestRelease(context.Background()); err == nil {
				t.Fatal("invalid release unexpectedly accepted")
			}
			systemUpdateLatestCache.Lock()
			defer systemUpdateLatestCache.Unlock()
			if systemUpdateLatestCache.version != "" || systemUpdateLatestCache.notes != "" {
				t.Fatal("invalid release cached")
			}
		})
	}
}

func TestReleaseVersionComparison(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v1.11.17", "v1.11.18", true},
		{"v1.11.18", "v1.11.18", false},
		{"v1.11.19", "v1.11.18", false},
		{"v1.10.9", "v1.11.0", true},
		{"v2.0.0", "v1.99.99", false},
		{"dev", "v1.11.18", false},
		{"v1.11.18-pre.1", "v1.11.18", true},
		{"v1.11.19-pre1", "v1.11.19", true},
		{"v1.11.19", "v1.11.19-pre1", false},
		{"v1.11.19-pre1", "v1.11.19-pre2", true},
		{"v1.11.19-pre10", "v1.11.19-pre2", false},
		{"", "v1.11.18", false},
	}
	for _, tc := range cases {
		if got := versionLess(tc.a, tc.b); got != tc.want {
			t.Errorf("versionLess(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseVersionPreRelease(t *testing.T) {
	cases := []struct {
		in       string
		wantBase [3]int
		wantPre  string
		valid    bool
	}{
		{"v1.11.19-pre1", [3]int{1, 11, 19}, "pre1", true},
		{"v1.11.19", [3]int{1, 11, 19}, "", true},
		{"v1.11.19-pre10", [3]int{1, 11, 19}, "pre10", true},
		{"v1.11.19-", [3]int{}, "", false},
		{"v1.11.19-alpha", [3]int{1, 11, 19}, "alpha", true},
		{"v1.11.18-pre", [3]int{1, 11, 18}, "pre", true},
	}
	for _, tc := range cases {
		got, ok := parseVersion(tc.in)
		if ok != tc.valid {
			t.Errorf("parseVersion(%q) valid=%v want %v", tc.in, ok, tc.valid)
			continue
		}
		if !ok {
			continue
		}
		if got.major != tc.wantBase[0] || got.minor != tc.wantBase[1] || got.patch != tc.wantBase[2] || got.prerelease != tc.wantPre {
			t.Errorf("parseVersion(%q) = %+v want base=%v pre=%q", tc.in, got, tc.wantBase, tc.wantPre)
		}
	}
}

func TestBuildSystemUpdateStatusPreReleaseToStable(t *testing.T) {
	previous := appVersion
	previousDetect := detectSystemUpdateDeployment
	appVersion = "v1.11.19-pre1"
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentUnknown }
	t.Cleanup(func() {
		appVersion = previous
		detectSystemUpdateDeployment = previousDetect
	})

	status := buildSystemUpdateStatus("v1.11.19")
	if !status.UpdateAvailable {
		t.Fatalf("UpdateAvailable = false for pre-release -> stable, want true: %+v", status)
	}
}

func TestParseReleaseVersionParts(t *testing.T) {
	valid := []string{"v0.0.1", "v1.11.18", "v123.456.789"}
	for _, version := range valid {
		if _, ok := parseReleaseVersionParts(version); !ok {
			t.Errorf("parseReleaseVersionParts(%q) should be valid", version)
		}
	}
	invalid := []string{"", "v1.11", "v1.11.18.1", "1.11.18", "v1.x.18", "v1.11.-1", "v1.11.18-pre"}
	for _, version := range invalid {
		if _, ok := parseReleaseVersionParts(version); ok {
			t.Errorf("parseReleaseVersionParts(%q) should be invalid", version)
		}
	}
}

func TestBuildSystemUpdateStatus(t *testing.T) {
	previous := appVersion
	previousDetect := detectSystemUpdateDeployment
	appVersion = "v1.11.18"
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentUnknown }
	t.Cleanup(func() {
		appVersion = previous
		detectSystemUpdateDeployment = previousDetect
	})

	status := buildSystemUpdateStatus("v1.11.19")
	if status.CurrentVersion != "v1.11.18" {
		t.Errorf("CurrentVersion = %q, want v1.11.18", status.CurrentVersion)
	}
	if status.LatestVersion != "v1.11.19" {
		t.Errorf("LatestVersion = %q, want v1.11.19", status.LatestVersion)
	}
	if !status.UpdateAvailable {
		t.Errorf("UpdateAvailable = false, want true")
	}
	if status.UpdateSupported {
		t.Errorf("UpdateSupported = true outside a systemd binary install, want false")
	}
	if status.ManualCommand == "" {
		t.Errorf("ManualCommand should be populated for a non-docker unknown deployment")
	}

	upToDate := buildSystemUpdateStatus("v1.11.18")
	if upToDate.UpdateAvailable {
		t.Errorf("UpdateAvailable = true when versions match, want false")
	}
}

func TestSystemUpdateApplyRejectedOutsideSystemd(t *testing.T) {
	previousDetect := detectSystemUpdateDeployment
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentUnknown }
	t.Cleanup(func() { detectSystemUpdateDeployment = previousDetect })

	app := newTestApp(t)
	request := httptest.NewRequest(http.MethodPost, "/api/system/update", nil)
	response := httptest.NewRecorder()
	app.handleSystemUpdate(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("POST /api/system/update status = %d, want %d", response.Code, http.StatusConflict)
	}
}

func TestSystemUpdateMethodDispatch(t *testing.T) {
	app := newTestApp(t)
	request := httptest.NewRequest(http.MethodPut, "/api/system/update", nil)
	response := httptest.NewRecorder()
	app.handleSystemUpdate(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /api/system/update status = %d, want %d", response.Code, http.StatusMethodNotAllowed)
	}
}

func TestDockerSelfContainerReferenceFromEnvironment(t *testing.T) {
	t.Setenv("MERIDIAN_SELF_CONTAINER", "meridian")
	if got := dockerSelfContainerReference(); got != "meridian" {
		t.Fatalf("dockerSelfContainerReference() = %q, want %q", got, "meridian")
	}
}

func TestDockerSelfContainerReferenceEmptyWithoutEnvironment(t *testing.T) {
	t.Setenv("MERIDIAN_SELF_CONTAINER", "")
	// On a non-Docker host there is no /proc/self/mountinfo Docker entry, so the
	// reference should stay empty rather than fabricate a container.
	if got := dockerSelfContainerReference(); got != "" {
		t.Fatalf("dockerSelfContainerReference() = %q, want empty", got)
	}
}

func TestDockerJSONObject(t *testing.T) {
	object, err := dockerJSONObject(json.RawMessage(`{"Image":"x","Env":["a=b"]}`))
	if err != nil {
		t.Fatalf("dockerJSONObject(valid) error: %v", err)
	}
	if object["Image"] != "x" {
		t.Fatalf("dockerJSONObject(valid) Image = %v, want x", object["Image"])
	}

	if _, err := dockerJSONObject(json.RawMessage(``)); err == nil {
		t.Fatalf("dockerJSONObject(empty) should fail")
	}
	if _, err := dockerJSONObject(json.RawMessage(`{`)); err == nil {
		t.Fatalf("dockerJSONObject(invalid) should fail")
	}
}

func TestDockerSelfUpdateUnavailableWithoutSocket(t *testing.T) {
	// The local Unix socket does not exist in the test environment, and no
	// container reference can be discovered. The capability must therefore be
	// reported as unavailable rather than half-configured.
	if dockerSelfUpdateSupported() {
		t.Fatalf("dockerSelfUpdateSupported() = true without a Docker socket")
	}
}

func TestDockerUpdateTakeoverRequiresEnvironment(t *testing.T) {
	t.Setenv("MERIDIAN_TAKEOVER_OLD", "")
	t.Setenv("MERIDIAN_TAKEOVER_NEW", "")
	t.Setenv("MERIDIAN_TAKEOVER_NAME", "")
	if err := runDockerUpdateTakeoverCommand(); err == nil {
		t.Fatalf("runDockerUpdateTakeoverCommand() with empty environment should fail")
	}
}
