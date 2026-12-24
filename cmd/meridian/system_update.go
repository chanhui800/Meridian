package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// System update supports systemd installations with the installer-managed
// apply helper and Docker deployments with an explicitly mounted local socket.
type systemUpdateDeployment string

const (
	systemUpdateDeploymentDocker  systemUpdateDeployment = "docker"
	systemUpdateDeploymentBinary  systemUpdateDeployment = "binary"
	systemUpdateDeploymentUnknown systemUpdateDeployment = "unknown"
)

const systemUpdateRepository = "chanhui800/Meridian"

// A systemd-installed binary cannot replace its own executable from inside the
// hardened unit (the service user cannot write /usr/local/bin). The panel
// instead stages a verified binary and a marker under the data directory, and a
// separate installer-managed root helper applies it on restart. That
// helper independently verifies release checksums before installing anything.
const (
	systemUpdateStagingDir   = "update"
	systemUpdateMarkerFile   = "pending.json"
	systemUpdateStagedBinary = "meridian.new"
	systemUpdateHelperName   = "meridian-update-helper"
)

type systemUpdateMarker struct {
	Version string `json:"version"`
	Asset   string `json:"asset"`
	SHA256  string `json:"sha256"`
}

// detectSystemUpdateDeployment reports how this Controller process is hosted.
// It is a variable so tests can pin a deterministic deployment shape.
var detectSystemUpdateDeployment = func() systemUpdateDeployment {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return systemUpdateDeploymentDocker
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return systemUpdateDeploymentBinary
	}
	return systemUpdateDeploymentUnknown
}

func nativeSystemUpdateSupported() bool {
	helper := strings.TrimSpace(os.Getenv("MERIDIAN_UPDATE_HELPER"))
	if !filepath.IsAbs(helper) || filepath.Clean(helper) != helper {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || helper != filepath.Join(filepath.Dir(executable), systemUpdateHelperName) {
		return false
	}
	return nativeSystemUpdateHelperSecure(helper)
}

func parseReleaseVersionParts(version string) ([3]int, bool) {
	var out [3]int
	if !strings.HasPrefix(version, "v") {
		return out, false
	}
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		if part == "" {
			return out, false
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return out, false
		}
		out[i] = value
	}
	return out, true
}

type parsedVersion struct {
	major      int
	minor      int
	patch      int
	prerelease string
}

// parseVersion parses a version tag with an optional pre-release suffix such as
// v1.11.19-pre1. A stable release of the same base sorts after every
// pre-release, so a test build can update in place to the formal release.
func parseVersion(version string) (parsedVersion, bool) {
	var out parsedVersion
	version = strings.TrimSpace(version)
	if !strings.HasPrefix(version, "v") {
		return out, false
	}
	rest := strings.TrimPrefix(version, "v")
	base := rest
	if idx := strings.Index(rest, "-"); idx >= 0 {
		base = rest[:idx]
		out.prerelease = rest[idx+1:]
		if out.prerelease == "" {
			return out, false
		}
	}
	parts := strings.Split(base, ".")
	if len(parts) != 3 {
		return out, false
	}
	var nums [3]int
	for i, part := range parts {
		if part == "" {
			return out, false
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return out, false
		}
		nums[i] = value
	}
	out.major, out.minor, out.patch = nums[0], nums[1], nums[2]
	return out, true
}

func versionLess(a, b string) bool {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	if pa.major != pb.major {
		return pa.major < pb.major
	}
	if pa.minor != pb.minor {
		return pa.minor < pb.minor
	}
	if pa.patch != pb.patch {
		return pa.patch < pb.patch
	}
	return prereleaseLess(pa.prerelease, pb.prerelease)
}

func prereleaseLess(a, b string) bool {
	if a == b {
		return false
	}
	if a == "" {
		return false
	}
	if b == "" {
		return true
	}
	an, aok := prereleaseNumber(a)
	bn, bok := prereleaseNumber(b)
	if aok && bok {
		if an != bn {
			return an < bn
		}
	}
	return a < b
}

func prereleaseNumber(s string) (int, bool) {
	if !strings.HasPrefix(s, "pre") {
		return 0, false
	}
	value, err := strconv.Atoi(strings.TrimPrefix(s, "pre"))
	if err != nil || value < 0 {
		return 0, false
	}
	return value, true
}

func controllerReleaseAssetName(goos, goarch string) (string, error) {
	switch {
	case goos == "linux" && goarch == "amd64":
		return "meridian-linux-amd64", nil
	case goos == "linux" && goarch == "arm64":
		return "meridian-linux-arm64", nil
	default:
		return "", fmt.Errorf("unsupported controller update platform %s/%s", goos, goarch)
	}
}

var systemUpdateLatestCache = struct {
	sync.Mutex
	version   string
	notes     string
	fetchedAt time.Time
}{}

const systemUpdateLatestCacheTTL = 5 * time.Minute

type systemUpdateRelease struct {
	Version string
	Notes   string
}

func isTruthyQueryParam(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// Keep the version and release notes in one snapshot so cached status cannot
// accidentally describe a different update from the one offered for install.
func fetchSystemUpdateLatestRelease(ctx context.Context) (systemUpdateRelease, error) {
	return fetchSystemUpdateLatestReleaseWithOptions(ctx, false)
}

func fetchSystemUpdateLatestReleaseWithOptions(ctx context.Context, forceRefresh bool) (systemUpdateRelease, error) {
	if !forceRefresh {
		systemUpdateLatestCache.Lock()
		if systemUpdateLatestCache.version != "" && time.Since(systemUpdateLatestCache.fetchedAt) < systemUpdateLatestCacheTTL {
			release := systemUpdateRelease{Version: systemUpdateLatestCache.version, Notes: systemUpdateLatestCache.notes}
			systemUpdateLatestCache.Unlock()
			return release, nil
		}
		systemUpdateLatestCache.Unlock()
	}

	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	endpoint := "https://api.github.com/repos/" + systemUpdateRepository + "/releases/latest"
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return systemUpdateRelease{}, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "Meridian/"+strings.TrimPrefix(appVersion, "v"))
	if forceRefresh {
		request.Header.Set("Cache-Control", "no-cache")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return systemUpdateRelease{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return systemUpdateRelease{}, fmt.Errorf("GitHub releases returned %s", response.Status)
	}
	var payload struct {
		TagName    string `json:"tag_name"`
		Body       string `json:"body"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return systemUpdateRelease{}, err
	}
	version := strings.TrimSpace(payload.TagName)
	if _, ok := parseReleaseVersionParts(version); !ok || payload.Draft || payload.Prerelease {
		return systemUpdateRelease{}, errors.New("GitHub latest release is not a stable version")
	}
	systemUpdateLatestCache.Lock()
	systemUpdateLatestCache.version = version
	systemUpdateLatestCache.notes = strings.TrimSpace(payload.Body)
	systemUpdateLatestCache.fetchedAt = time.Now()
	systemUpdateLatestCache.Unlock()
	return systemUpdateRelease{Version: version, Notes: strings.TrimSpace(payload.Body)}, nil
}

// Installation code uses the same stable-release snapshot as the status page.
func fetchSystemUpdateLatestVersion(ctx context.Context) (string, error) {
	release, err := fetchSystemUpdateLatestRelease(ctx)
	return release.Version, err
}

type systemUpdateStatus struct {
	CurrentVersion  string                 `json:"current_version"`
	LatestVersion   string                 `json:"latest_version"`
	ReleaseNotes    string                 `json:"release_notes"`
	UpdateAvailable bool                   `json:"update_available"`
	Deployment      systemUpdateDeployment `json:"deployment"`
	UpdateSupported bool                   `json:"update_supported"`
	ManualCommand   string                 `json:"manual_command,omitempty"`
}

func buildSystemUpdateStatus(latestVersion string) systemUpdateStatus {
	current := strings.TrimSpace(appVersion)
	deployment := detectSystemUpdateDeployment()
	_, currentValid := parseVersion(current)
	updateAvailable := currentValid && versionLess(current, latestVersion)
	status := systemUpdateStatus{
		CurrentVersion:  current,
		LatestVersion:   latestVersion,
		UpdateAvailable: updateAvailable,
		Deployment:      deployment,
	}
	switch deployment {
	case systemUpdateDeploymentBinary:
		status.UpdateSupported = nativeSystemUpdateSupported()
		if !status.UpdateSupported {
			status.ManualCommand = "Run install.sh update once to install or migrate the native online-update helper."
		}
	case systemUpdateDeploymentDocker:
		if dockerSelfUpdateSupported() {
			status.UpdateSupported = true
		} else {
			status.ManualCommand = "docker pull ghcr.io/chanhui800/meridian:" + latestVersion
		}
	default:
		status.ManualCommand = "Run install.sh update to upgrade this installation."
	}
	return status
}

func (a *App) handleSystemUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	forceRefresh := isTruthyQueryParam(query.Get("refresh")) || isTruthyQueryParam(query.Get("force"))
	release, err := fetchSystemUpdateLatestReleaseWithOptions(r.Context(), forceRefresh)
	if err != nil {
		a.jsonErr(w, http.StatusBadGateway, "failed to check for updates")
		return
	}
	status := buildSystemUpdateStatus(release.Version)
	status.ReleaseNotes = release.Notes
	a.jsonOK(w, status)
}

func (a *App) handleSystemUpdate(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.handleSystemUpdateStatus(w, r)
	case http.MethodPost:
		a.handleSystemUpdateApply(w, r)
	default:
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *App) handleSystemUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !a.systemUpdateInProgress.CompareAndSwap(false, true) {
		a.jsonErr(w, http.StatusConflict, "a system update is already in progress")
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			a.systemUpdateInProgress.Store(false)
		}
	}()
	if a.dbPath != "" {
		a.backupMu.Lock()
		trial, trialErr := schemaTrialVersion(a.dbPath)
		_, pendingErr := os.Stat(a.dbPath + backupPendingSuffix)
		a.backupMu.Unlock()
		if trialErr != nil || trial != 0 || !errors.Is(pendingErr, os.ErrNotExist) {
			a.jsonErr(w, http.StatusConflict, "正在验证上一次升级或恢复，请稍后再试")
			return
		}
	}
	deployment := detectSystemUpdateDeployment()
	if deployment == systemUpdateDeploymentDocker && dockerSelfUpdateSupported() {
		handedOff = a.handleSystemUpdateApplyDocker(w, r)
		return
	}
	if deployment != systemUpdateDeploymentBinary {
		a.jsonErr(w, http.StatusConflict, "online update is only available for a systemd binary installation")
		return
	}
	if !nativeSystemUpdateSupported() {
		a.jsonErr(w, http.StatusConflict, "native online-update helper is unavailable; run install.sh update once to migrate this installation")
		return
	}
	latest, err := fetchSystemUpdateLatestVersion(r.Context())
	if err != nil {
		a.jsonErr(w, http.StatusBadGateway, "failed to check for updates")
		return
	}
	current := strings.TrimSpace(appVersion)
	if _, ok := parseVersion(current); !ok {
		a.jsonErr(w, http.StatusConflict, "this build cannot update itself")
		return
	}
	if !versionLess(current, latest) {
		a.jsonErr(w, http.StatusConflict, "already on the latest version")
		return
	}
	if err := applyControllerUpdate(r.Context(), latest); err != nil {
		a.jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	handedOff = true
	a.requestRestart()
	a.jsonOK(w, map[string]interface{}{
		"updating":       true,
		"target_version": latest,
	})
}

func (a *App) handleSystemUpdateApplyDocker(w http.ResponseWriter, r *http.Request) bool {
	latest, err := fetchSystemUpdateLatestVersion(r.Context())
	if err != nil {
		a.jsonErr(w, http.StatusBadGateway, "failed to check for updates")
		return false
	}
	current := strings.TrimSpace(appVersion)
	if _, ok := parseVersion(current); !ok {
		a.jsonErr(w, http.StatusConflict, "this build cannot update itself")
		return false
	}
	if !versionLess(current, latest) {
		a.jsonErr(w, http.StatusConflict, "already on the latest version")
		return false
	}
	a.jsonOK(w, map[string]interface{}{
		"updating":       true,
		"target_version": latest,
	})
	// Recreating the container destroys this process, so the pull + recreate
	// must run detached after the response has been delivered.
	// #nosec G118 -- the request context is gone by the time the detached pull runs.
	go func() {
		time.Sleep(1500 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		defer a.systemUpdateInProgress.Store(false)
		if err := applyDockerUpdate(ctx, latest); err != nil {
			log.Printf("docker self-update to %s failed: %v", latest, err)
		}
	}()
	return true
}

func applyControllerUpdate(ctx context.Context, version string) error {
	asset, err := controllerReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	checksums, err := fetchAgentReleaseChecksums(ctx, version)
	if err != nil {
		return err
	}
	expected := strings.ToLower(checksums[asset])
	if len(expected) != 64 {
		return errors.New("controller release checksum is unavailable")
	}

	stagingDir := filepath.Join(systemUpdateDataDir(), systemUpdateStagingDir)
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(stagingDir, ".meridian-new-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := downloadControllerReleaseBinary(ctx, version, asset, tmpPath); err != nil {
		return err
	}
	actual, err := fileSHA256(tmpPath)
	if err != nil {
		return err
	}
	if actual != expected {
		return errors.New("downloaded controller binary failed SHA-256 verification")
	}
	// #nosec G302 -- the staged controller binary must be executable.
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}

	staged := filepath.Join(stagingDir, systemUpdateStagedBinary)
	_ = os.Remove(staged)
	if err := os.Rename(tmpPath, staged); err != nil {
		return err
	}

	marker := systemUpdateMarker{Version: version, Asset: asset, SHA256: actual}
	if err := writeSystemUpdateMarker(filepath.Join(stagingDir, systemUpdateMarkerFile), marker); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return nil
}

// systemUpdateDataDir returns the installation data directory. The generated
// systemd unit pins it via MERIDIAN_DATA_DIR; a manual run falls back to the
// working directory and finally the default install path.
func systemUpdateDataDir() string {
	if dir := strings.TrimSpace(os.Getenv("MERIDIAN_DATA_DIR")); dir != "" {
		return dir
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	return "/opt/meridian"
}

func writeSystemUpdateMarker(path string, marker systemUpdateMarker) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func downloadControllerReleaseBinary(ctx context.Context, version, asset, destination string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	endpoint := agentReleaseDownloadURL(version, asset)
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing non-HTTPS GitHub redirect")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("controller release download returned %s", response.Status)
	}
	// #nosec G304 -- destination is a process-owned temporary path from os.CreateTemp.
	out, err := os.Create(destination)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, io.LimitReader(response.Body, 512<<20)); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

func fileSHA256(path string) (string, error) {
	// #nosec G304 G703 -- path is an administrator-controlled local file.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
