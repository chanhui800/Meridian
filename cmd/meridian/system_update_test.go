package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
