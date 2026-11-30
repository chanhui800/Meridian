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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// System update supports two deployment shapes. A systemd-installed binary
// can self-update in place; a containerised Controller cannot reach the Docker
// daemon and only reports the available version plus a manual command.
type systemUpdateDeployment string

const (
	systemUpdateDeploymentDocker  systemUpdateDeployment = "docker"
	systemUpdateDeploymentBinary  systemUpdateDeployment = "binary"
	systemUpdateDeploymentUnknown systemUpdateDeployment = "unknown"
)

const systemUpdateRepository = "chanhui800/Meridian"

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
	fetchedAt time.Time
}{}

const systemUpdateLatestCacheTTL = 5 * time.Minute

// fetchSystemUpdateLatestVersion reads the newest published release tag. It
// only returns a strict vMAJOR.MINOR.PATCH tag and never follows pre-releases.
func fetchSystemUpdateLatestVersion(ctx context.Context) (string, error) {
	systemUpdateLatestCache.Lock()
	if systemUpdateLatestCache.version != "" && time.Since(systemUpdateLatestCache.fetchedAt) < systemUpdateLatestCacheTTL {
		version := systemUpdateLatestCache.version
		systemUpdateLatestCache.Unlock()
		return version, nil
	}
	systemUpdateLatestCache.Unlock()

	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	endpoint := "https://api.github.com/repos/" + systemUpdateRepository + "/releases/latest"
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "Meridian/"+strings.TrimPrefix(appVersion, "v"))
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub releases returned %s", response.Status)
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	version := strings.TrimSpace(payload.TagName)
	if _, ok := parseReleaseVersionParts(version); !ok {
		return "", errors.New("GitHub latest release is not a stable version")
	}
	systemUpdateLatestCache.Lock()
	systemUpdateLatestCache.version = version
	systemUpdateLatestCache.fetchedAt = time.Now()
	systemUpdateLatestCache.Unlock()
	return version, nil
}

type systemUpdateStatus struct {
	CurrentVersion  string                 `json:"current_version"`
	LatestVersion   string                 `json:"latest_version"`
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
		status.UpdateSupported = true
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
	latest, err := fetchSystemUpdateLatestVersion(r.Context())
	if err != nil {
		a.jsonErr(w, http.StatusBadGateway, "failed to check for updates")
		return
	}
	a.jsonOK(w, buildSystemUpdateStatus(latest))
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
	deployment := detectSystemUpdateDeployment()
	if deployment == systemUpdateDeploymentDocker && dockerSelfUpdateSupported() {
		a.handleSystemUpdateApplyDocker(w, r)
		return
	}
	if deployment != systemUpdateDeploymentBinary {
		a.jsonErr(w, http.StatusConflict, "online update is only available for a systemd binary installation")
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
	a.requestRestart()
	a.jsonOK(w, map[string]interface{}{
		"updating":       true,
		"target_version": latest,
	})
}

func (a *App) handleSystemUpdateApplyDocker(w http.ResponseWriter, r *http.Request) {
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
		if err := applyDockerUpdate(ctx, latest); err != nil {
			log.Printf("docker self-update to %s failed: %v", latest, err)
		}
	}()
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
	tmp, err := os.CreateTemp("", "meridian-update-*")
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
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	// #nosec G302 -- the staged controller binary must be executable.
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}
	staged := executable + ".new"
	previous := executable + ".previous"
	_ = os.Remove(staged)
	if err := copyFile(tmpPath, staged); err != nil {
		return err
	}
	if err := os.Rename(executable, previous); err != nil {
		_ = os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, executable); err != nil {
		_ = os.Rename(previous, executable)
		return err
	}
	return nil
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
	_, err = io.Copy(out, io.LimitReader(response.Body, 512<<20))
	return err
}

func fileSHA256(path string) (string, error) {
	// #nosec G304 -- path is a process-owned temporary file.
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

func copyFile(source, destination string) error {
	// #nosec G304 -- source is a process-owned temporary file.
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	// #nosec G304 G302 -- destination is the staged executable path and needs the exec bit.
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	if closeErr := output.Close(); err == nil {
		err = closeErr
	}
	return err
}
