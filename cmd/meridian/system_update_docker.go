package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Docker-deployed Controller can update itself only when it is given access
// to the host Docker daemon. Meridian never tries to reach a remote Docker
// socket or a TCP daemon: it only talks to the well-known local Unix socket,
// and only when the deployment explicitly mounted it.
const dockerSocketPath = "/var/run/docker.sock"

// systemUpdateContainerImage is the published Controller container image.
const systemUpdateContainerImage = "ghcr.io/chanhui800/meridian"

// dockerContainerIDRe extracts a container ID from /proc/self/mountinfo. It is
// the most reliable in-container way to discover the current container on a
// cgroup v2 host, where /proc/self/cgroup no longer exposes the ID and a
// host-network container inherits the host's hostname.
var dockerContainerIDRe = regexp.MustCompile(`/containers/([a-f0-9]{64})/`)

var dockerEngineState = struct {
	sync.Mutex
	apiPrefix string
	checkedAt time.Time
	supported *bool
}{}

const dockerEngineStateTTL = 5 * time.Minute

// dockerHTTPClient returns a client that talks to the local Docker socket.
func dockerHTTPClient() *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialer := &net.Dialer{Timeout: 5 * time.Second}
			return dialer.DialContext(ctx, "unix", dockerSocketPath)
		},
	}
	return &http.Client{Transport: transport}
}

// dockerAPIPrefix negotiates the Docker Engine API version once and caches it.
func dockerAPIPrefix(ctx context.Context) (string, error) {
	dockerEngineState.Lock()
	if dockerEngineState.apiPrefix != "" {
		prefix := dockerEngineState.apiPrefix
		dockerEngineState.Unlock()
		return prefix, nil
	}
	dockerEngineState.Unlock()

	requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://docker/version", nil)
	if err != nil {
		return "", err
	}
	response, err := dockerHTTPClient().Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Docker Engine version endpoint returned %s", response.Status)
	}
	var payload struct {
		APIVersion string `json:"ApiVersion"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	version := strings.TrimSpace(payload.APIVersion)
	if version == "" {
		return "", errors.New("Docker Engine returned an empty API version")
	}
	prefix := "/v" + version
	dockerEngineState.Lock()
	dockerEngineState.apiPrefix = prefix
	dockerEngineState.Unlock()
	return prefix, nil
}

// dockerAPIRequest performs a request against the local Docker daemon.
func dockerAPIRequest(ctx context.Context, method, path string, body io.Reader, registryAuth string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, body) // #nosec G704 -- every request targets the fixed Docker socket pseudo-host; path components are escaped or come from this module's own constants.
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if registryAuth != "" {
		request.Header.Set("X-Registry-Auth", registryAuth)
	}
	response, err := dockerHTTPClient().Do(request) // #nosec G704 -- the transport dials the local Unix Docker socket only.
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		message, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		return nil, fmt.Errorf("Docker Engine returned %s: %s", response.Status, strings.TrimSpace(string(message)))
	}
	return response, nil
}

// dockerSelfUpdateSupported reports whether the panel can update this Docker
// deployment. It requires both a mounted socket and a discoverable container
// reference. The result is cached because the check runs on every status poll.
func dockerSelfUpdateSupported() bool {
	dockerEngineState.Lock()
	if dockerEngineState.supported != nil && time.Since(dockerEngineState.checkedAt) < dockerEngineStateTTL {
		supported := *dockerEngineState.supported
		dockerEngineState.Unlock()
		return supported
	}
	dockerEngineState.Unlock()

	supported := dockerSelfUpdateSupportedUncached()
	dockerEngineState.Lock()
	dockerEngineState.supported = &supported
	dockerEngineState.checkedAt = time.Now()
	dockerEngineState.Unlock()
	return supported
}

func dockerSelfUpdateSupportedUncached() bool {
	if _, err := os.Stat(dockerSocketPath); err != nil {
		return false
	}
	if dockerSelfContainerReference() == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := dockerAPIPrefix(ctx); err != nil {
		return false
	}
	return true
}

// dockerSelfContainerReference returns a container name or ID that identifies
// the current container to the Docker API. Operators can pin it explicitly with
// MERIDIAN_SELF_CONTAINER; otherwise Meridian parses it from mountinfo.
func dockerSelfContainerReference() string {
	if reference := strings.TrimSpace(os.Getenv("MERIDIAN_SELF_CONTAINER")); reference != "" {
		return reference
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	match := dockerContainerIDRe.FindStringSubmatch(string(data))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

// dockerRegistryAuth returns the optional base64 registry auth payload for a
// private image, or empty for an anonymous pull of a public image.
func dockerRegistryAuth() string {
	return strings.TrimSpace(os.Getenv("MERIDIAN_REGISTRY_AUTH"))
}

type dockerContainerInspect struct {
	ID         string          `json:"Id"`
	Name       string          `json:"Name"`
	Config     json.RawMessage `json:"Config"`
	HostConfig json.RawMessage `json:"HostConfig"`
}

// applyDockerUpdate pulls the requested Controller image and recreates this
// container from its current configuration. The running process disappears when
// the container is replaced, so callers must schedule this after the HTTP
// response has been delivered.
func applyDockerUpdate(ctx context.Context, version string) error {
	reference := dockerSelfContainerReference()
	if reference == "" {
		return errors.New("cannot identify this Docker container for self-update")
	}
	apiPrefix, err := dockerAPIPrefix(ctx)
	if err != nil {
		return err
	}
	imageRef := systemUpdateContainerImage + ":" + version
	if err := dockerPullImage(ctx, apiPrefix, imageRef); err != nil {
		return err
	}

	inspected, err := dockerInspectContainer(ctx, apiPrefix, reference)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(inspected.Name, "/")
	if name == "" {
		return errors.New("Docker container has no name")
	}

	config, err := dockerJSONObject(inspected.Config)
	if err != nil {
		return fmt.Errorf("parse Docker container config: %w", err)
	}
	hostConfig, err := dockerJSONObject(inspected.HostConfig)
	if err != nil {
		return fmt.Errorf("parse Docker container host config: %w", err)
	}
	config["Image"] = imageRef
	// Links reference peer containers by generated names and are not reusable
	// when recreating a standalone container; drop them so the create call
	// cannot fail on stale references.
	delete(hostConfig, "Links")

	createBody := make(map[string]interface{}, len(config)+1)
	for key, value := range config {
		createBody[key] = value
	}
	createBody["HostConfig"] = hostConfig

	// Create the replacement under a temporary name first so a failed create
	// leaves the running container untouched. The replacement must not be
	// started from inside this process: this process lives in the old container,
	// so removing or stopping the old container would kill the orchestrator
	// before it can rename and start the replacement. Instead, a short-lived
	// helper container performs the stop/remove/rename/start sequence through
	// the same Docker socket, detached from the old container's lifecycle.
	tempName := name + "-update-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	created, err := dockerCreateContainer(ctx, apiPrefix, tempName, createBody)
	if err != nil {
		return err
	}

	helperName := tempName + "-helper"
	helperBody := map[string]interface{}{
		"Image": imageRef,
		"Env": []string{
			"MERIDIAN_TAKEOVER_OLD=" + inspected.ID,
			"MERIDIAN_TAKEOVER_NEW=" + created,
			"MERIDIAN_TAKEOVER_NAME=" + name,
		},
		"Cmd": []string{"./meridian", "--docker-update-takeover"},
		"HostConfig": map[string]interface{}{
			"Binds":      []string{dockerSocketPath + ":" + dockerSocketPath + ":rw"},
			"AutoRemove": true,
		},
	}
	helper, err := dockerCreateContainer(ctx, apiPrefix, helperName, helperBody)
	if err != nil {
		return err
	}
	return dockerStartContainer(ctx, apiPrefix, helper)
}

// runDockerUpdateTakeoverCommand is the hidden helper entrypoint used during a
// Docker self-update. It runs in a detached helper container so the operations
// below survive the removal of the container that requested the update.
func runDockerUpdateTakeoverCommand() error {
	oldReference := strings.TrimSpace(os.Getenv("MERIDIAN_TAKEOVER_OLD"))
	newReference := strings.TrimSpace(os.Getenv("MERIDIAN_TAKEOVER_NEW"))
	finalName := strings.TrimSpace(os.Getenv("MERIDIAN_TAKEOVER_NAME"))
	if oldReference == "" || newReference == "" || finalName == "" {
		return errors.New("docker update takeover requires MERIDIAN_TAKEOVER_OLD, MERIDIAN_TAKEOVER_NEW and MERIDIAN_TAKEOVER_NAME")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	apiPrefix, err := dockerAPIPrefix(ctx)
	if err != nil {
		return err
	}
	if err := dockerStopContainer(ctx, apiPrefix, oldReference, 10); err != nil {
		return err
	}
	if err := dockerRemoveContainer(ctx, apiPrefix, oldReference); err != nil {
		return err
	}
	if err := dockerRenameContainer(ctx, apiPrefix, newReference, finalName); err != nil {
		return err
	}
	return dockerStartContainer(ctx, apiPrefix, newReference)
}

func dockerJSONObject(raw json.RawMessage) (map[string]interface{}, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty JSON document")
	}
	object := make(map[string]interface{})
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	return object, nil
}

func dockerPullImage(ctx context.Context, apiPrefix, imageRef string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodPost, apiPrefix+"/images/create?fromImage="+url.QueryEscape(imageRef), nil, dockerRegistryAuth())
	if err != nil {
		return err
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	for scanner.Scan() {
		var message struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			continue
		}
		if message.Error != "" {
			return errors.New(message.Error)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

func dockerInspectContainer(ctx context.Context, apiPrefix, reference string) (dockerContainerInspect, error) {
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodGet, apiPrefix+"/containers/"+url.PathEscape(reference)+"/json", nil, "")
	if err != nil {
		return dockerContainerInspect{}, err
	}
	defer response.Body.Close()
	var inspected dockerContainerInspect
	if err := json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&inspected); err != nil {
		return dockerContainerInspect{}, err
	}
	return inspected, nil
}

func dockerCreateContainer(ctx context.Context, apiPrefix, name string, body map[string]interface{}) (string, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodPost, apiPrefix+"/containers/create?name="+url.QueryEscape(name), strings.NewReader(string(payload)), "")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("Docker Engine returned an empty container ID")
	}
	return created.ID, nil
}

func dockerRemoveContainer(ctx context.Context, apiPrefix, reference string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodDelete, apiPrefix+"/containers/"+url.PathEscape(reference)+"?force=true", nil, "")
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func dockerStartContainer(ctx context.Context, apiPrefix, reference string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodPost, apiPrefix+"/containers/"+url.PathEscape(reference)+"/start", nil, "")
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func dockerStopContainer(ctx context.Context, apiPrefix, reference string, timeoutSeconds int) error {
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	path := apiPrefix + "/containers/" + url.PathEscape(reference) + "/stop"
	if timeoutSeconds > 0 {
		path += fmt.Sprintf("?t=%d", timeoutSeconds)
	}
	response, err := dockerAPIRequest(requestCtx, http.MethodPost, path, nil, "")
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func dockerRenameContainer(ctx context.Context, apiPrefix, reference, name string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := dockerAPIRequest(requestCtx, http.MethodPost, apiPrefix+"/containers/"+url.PathEscape(reference)+"/rename?name="+url.QueryEscape(name), nil, "")
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}
