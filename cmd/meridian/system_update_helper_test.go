package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNativeSystemUpdateRequiresInstalledHelper(t *testing.T) {
	previousDetect := detectSystemUpdateDeployment
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentBinary }
	t.Cleanup(func() { detectSystemUpdateDeployment = previousDetect })
	for _, helper := range []string{"", "meridian-update-helper", filepath.Join(t.TempDir(), systemUpdateHelperName)} {
		t.Run(helper, func(t *testing.T) {
			t.Setenv("MERIDIAN_UPDATE_HELPER", helper)
			if nativeSystemUpdateSupported() {
				t.Fatal("unsupported helper reported as configured")
			}
			status := buildSystemUpdateStatus("v1.11.21")
			if status.UpdateSupported || !strings.Contains(status.ManualCommand, "install.sh update") {
				t.Fatalf("missing helper should require installer migration: %+v", status)
			}
			app := newTestApp(t)
			response := httptest.NewRecorder()
			app.handleSystemUpdate(response, httptest.NewRequest(http.MethodPost, "/api/system/update", nil))
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "helper is unavailable") {
				t.Fatalf("unconfigured update should reject before fetching: HTTP %d %s", response.Code, response.Body.String())
			}
		})
	}
}

type systemUpdateRoundTripper func(*http.Request) (*http.Response, error)

func (f systemUpdateRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestApplyControllerUpdateStagesVerifiedRelease(t *testing.T) {
	asset, err := controllerReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip("native updater is Linux-only")
	}
	for _, test := range []struct {
		name         string
		corrupt      bool
		markerFailed bool
	}{
		{name: "verified"},
		{name: "corrupt", corrupt: true},
		{name: "marker-failure", markerFailed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("MERIDIAN_DATA_DIR", dataDir)
			markerPath := filepath.Join(dataDir, systemUpdateStagingDir, systemUpdateMarkerFile)
			if test.markerFailed {
				if err := os.MkdirAll(markerPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			body := "synthetic verified release binary"
			digestBytes := sha256.Sum256([]byte(body))
			digest := hex.EncodeToString(digestBytes[:])
			oldTransport := http.DefaultTransport
			agentReleaseChecksums.Lock()
			oldVersion, oldValues := agentReleaseChecksums.version, agentReleaseChecksums.values
			agentReleaseChecksums.version = ""
			agentReleaseChecksums.values = make(map[string]string)
			agentReleaseChecksums.Unlock()
			t.Cleanup(func() {
				http.DefaultTransport = oldTransport
				agentReleaseChecksums.Lock()
				agentReleaseChecksums.version, agentReleaseChecksums.values = oldVersion, oldValues
				agentReleaseChecksums.Unlock()
			})
			http.DefaultTransport = systemUpdateRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme != "https" || r.URL.Host != "github.com" {
					return nil, fmt.Errorf("unexpected endpoint: %s", r.URL)
				}
				var content string
				switch r.URL.String() {
				case agentReleaseDownloadURL("v1.11.21", "SHA256SUMS"):
					content = fmt.Sprintf("%s  %s\n%s  meridian-agent-linux-amd64\n%s  meridian-agent-linux-arm64\n", digest, asset, digest, digest)
				case agentReleaseDownloadURL("v1.11.21", asset):
					content = body
					if test.corrupt {
						content += "-modified"
					}
				default:
					return nil, fmt.Errorf("unexpected endpoint: %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(content)), Header: make(http.Header)}, nil
			})
			err := applyControllerUpdate(context.Background(), "v1.11.21")
			stagedPath := filepath.Join(dataDir, systemUpdateStagingDir, systemUpdateStagedBinary)
			if test.markerFailed {
				if err == nil {
					t.Fatal("unpublishable marker should reject the update")
				}
				if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
					t.Fatalf("marker failure left a staged update: %v", err)
				}
				return
			}
			if test.corrupt {
				if err == nil || !strings.Contains(err.Error(), "SHA-256") {
					t.Fatalf("modified release should fail verification: %v", err)
				}
				if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
					t.Fatalf("rejected binary published an update marker: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(markerPath)
			if err != nil {
				t.Fatal(err)
			}
			var marker systemUpdateMarker
			if err := json.Unmarshal(data, &marker); err != nil {
				t.Fatal(err)
			}
			if marker.Version != "v1.11.21" || marker.Asset != asset || marker.SHA256 != digest {
				t.Fatalf("unexpected marker: %+v", marker)
			}
			staged, err := os.ReadFile(stagedPath)
			if err != nil || string(staged) != body {
				t.Fatalf("staged binary mismatch: %v", err)
			}
			entries, err := os.ReadDir(filepath.Dir(markerPath))
			if err != nil || len(entries) != 2 {
				t.Fatalf("staging left temporary artifacts: %v, %v", entries, err)
			}
		})
	}
}
