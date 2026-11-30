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
		{"v1.11.18-pre.1", "v1.11.18", false},
		{"", "v1.11.18", false},
	}
	for _, tc := range cases {
		if got := versionLess(tc.a, tc.b); got != tc.want {
			t.Errorf("versionLess(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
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
