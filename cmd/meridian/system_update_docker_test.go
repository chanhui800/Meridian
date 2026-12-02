package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Use the real Docker API client and orchestration with an isolated transport.
func installDockerAPIFixture(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	previous := dockerHTTPClient
	dockerHTTPClient = func() *http.Client {
		return &http.Client{Transport: systemUpdateRoundTripper(func(r *http.Request) (*http.Response, error) {
			copy := r.Clone(r.Context())
			u := *r.URL
			copy.URL = &u
			copy.URL.Scheme = "http"
			copy.URL.Host = strings.TrimPrefix(server.URL, "http://")
			return server.Client().Transport.RoundTrip(copy)
		})}
	}
	t.Cleanup(func() { dockerHTTPClient = previous })
}

func TestDockerTakeoverPreservesOriginalUntilHealthy(t *testing.T) {
	for _, fault := range []string{"", "stop", "rename-old", "rename-new", "start", "unhealthy", "exited", "no-healthcheck", "inspect", "cancel", "remove-failed-new"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var mu sync.Mutex
			var events []string
			originalRunning := true
			originalName := "panel"
			newName := "temporary"
			newRunning := false
			newExists := true
			healthy := false
			var violations []string
			installDockerAPIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path := strings.TrimPrefix(r.URL.Path, "/v1.51/containers/")
				event := r.Method + " " + path
				events = append(events, event)
				fail := func() { http.Error(w, "synthetic Docker failure", http.StatusInternalServerError) }
				switch event {
				case "POST old/stop":
					if fault == "stop" {
						fail()
						return
					}
					originalRunning = false
				case "POST old/rename":
					name := r.URL.Query().Get("name")
					if strings.HasPrefix(name, "panel-previous-") && fault == "rename-old" {
						fail()
						return
					}
					if originalName == name || newExists && newName == name {
						http.Error(w, "container name conflict", http.StatusConflict)
						return
					}
					originalName = name
				case "POST new/rename":
					if fault == "rename-new" {
						fail()
						return
					}
					name := r.URL.Query().Get("name")
					if name == originalName || name == newName {
						http.Error(w, "container name conflict", http.StatusConflict)
						return
					}
					newName = name
				case "POST new/start":
					if fault == "start" {
						fail()
						return
					}
					newRunning = true
					if fault == "cancel" {
						cancel()
					}
				case "GET new/json":
					if !newExists {
						http.NotFound(w, r)
						return
					}
					if fault == "inspect" {
						fail()
						return
					}
					if fault == "exited" {
						newRunning = false
						_ = json.NewEncoder(w).Encode(map[string]interface{}{"Name": "/" + newName, "State": map[string]interface{}{"Running": false}})
						return
					}
					if fault == "no-healthcheck" {
						_ = json.NewEncoder(w).Encode(map[string]interface{}{"Name": "/" + newName, "State": map[string]interface{}{"Running": newRunning}})
						return
					}
					if fault == "unhealthy" || fault == "remove-failed-new" {
						_ = json.NewEncoder(w).Encode(map[string]interface{}{"Name": "/" + newName, "State": map[string]interface{}{"Running": newRunning, "Health": map[string]string{"Status": "unhealthy"}}})
						return
					}
					healthy = true
					fmt.Fprint(w, `{"State":{"Running":true,"Health":{"Status":"healthy"}}}`)
					return
				case "DELETE old":
					if !healthy {
						violations = append(violations, "original deleted before replacement healthy")
					}
				case "DELETE new":
					if fault == "remove-failed-new" {
						fail()
						return
					}
					newExists = false
					newRunning = false
				case "POST new/stop":
					newRunning = false
				case "GET old/json":
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"Name": "/" + originalName, "State": map[string]interface{}{"Running": originalRunning}})
					return
				case "POST old/start":
					if newExists && newRunning {
						http.Error(w, "replacement is using the data volume and listener", http.StatusConflict)
						return
					}
					originalRunning = true
				default:
					violations = append(violations, "unexpected request: "+event)
				}
				w.WriteHeader(http.StatusNoContent)
			})
			err := dockerUpdateTakeover(ctx, "/v1.51", "old", "new", "panel")
			mu.Lock()
			defer mu.Unlock()
			if len(violations) != 0 {
				t.Fatal(violations)
			}
			if fault == "" {
				if err != nil || newName != "panel" || !healthy {
					t.Fatalf("takeover failed: %v events=%v", err, events)
				}
				if events[len(events)-1] != "DELETE old" {
					t.Fatalf("original not retained until health: %v", events)
				}
			} else {
				if err == nil || !originalRunning || originalName != "panel" {
					t.Fatalf("original not restored: err=%v running=%v name=%s events=%v", err, originalRunning, originalName, events)
				}
				for _, event := range events {
					if event == "DELETE old" {
						t.Fatal("failure deleted original")
					}
				}
			}
		})
	}
}

func TestDockerPrepareCleansContainersOnHelperFailure(t *testing.T) {
	for _, phase := range []string{"create-helper", "start-helper"} {
		t.Run(phase, func(t *testing.T) {
			t.Setenv("MERIDIAN_SELF_CONTAINER", "old")
			dockerEngineState.Lock()
			oldPrefix := dockerEngineState.apiPrefix
			dockerEngineState.apiPrefix = "/v1.51"
			dockerEngineState.Unlock()
			t.Cleanup(func() { dockerEngineState.Lock(); dockerEngineState.apiPrefix = oldPrefix; dockerEngineState.Unlock() })
			var events []string
			installDockerAPIFixture(t, func(w http.ResponseWriter, r *http.Request) {
				event := r.Method + " " + r.URL.Path
				events = append(events, event)
				switch event {
				case "POST /v1.51/images/create":
					fmt.Fprintln(w, `{}`)
				case "GET /v1.51/containers/old/json":
					fmt.Fprint(w, `{"Id":"old","Image":"sha256:installed-image","Name":"/panel","Config":{"Image":"previous"},"HostConfig":{"NetworkMode":"host"}}`)
				case "POST /v1.51/containers/create":
					if strings.HasSuffix(r.URL.Query().Get("name"), "-helper") {
						if phase == "create-helper" {
							http.Error(w, "synthetic create failure", 500)
							return
						}
						fmt.Fprint(w, `{"Id":"helper"}`)
					} else {
						fmt.Fprint(w, `{"Id":"new"}`)
					}
				case "POST /v1.51/containers/helper/start":
					http.Error(w, "synthetic start failure", 500)
				case "DELETE /v1.51/containers/new", "DELETE /v1.51/containers/helper":
					w.WriteHeader(http.StatusNoContent)
				default:
					http.Error(w, "unexpected request", 400)
				}
			})
			if err := applyDockerUpdate(context.Background(), "v1.11.21"); err == nil {
				t.Fatal("expected helper failure")
			}
			joined := strings.Join(events, "\n")
			if !strings.Contains(joined, "DELETE /v1.51/containers/new") {
				t.Fatalf("replacement leaked: %s", joined)
			}
			if phase == "start-helper" && !strings.Contains(joined, "DELETE /v1.51/containers/helper") {
				t.Fatalf("helper leaked: %s", joined)
			}
			if strings.Contains(joined, "/old/stop") || strings.Contains(joined, "DELETE /v1.51/containers/old") {
				t.Fatal("helper failure touched original")
			}
		})
	}
}

func TestDockerReplacementPreservesMountsAndNetworks(t *testing.T) {
	var inspected dockerContainerInspect
	if err := json.Unmarshal([]byte(`{
		"Config":{"Image":"old","Env":["SYNTHETIC_CONFIG=kept"],"Volumes":{"/app/data":{}}},
		"HostConfig":{"NetworkMode":"private","Binds":["/srv/synthetic:/logs:ro"],"Mounts":[{"Type":"volume","Source":"named","Target":"/named"}],"PortBindings":{"9090/tcp":[{"HostPort":"19090"}]}},
		"Mounts":[{"Type":"volume","Name":"anonymous-data","Destination":"/app/data","RW":true},{"Type":"volume","Name":"named","Destination":"/named","RW":true},{"Type":"bind","Source":"/srv/synthetic","Destination":"/logs","RW":false}],
		"NetworkSettings":{"Networks":{"private":{"Aliases":["panel"]},"extra":{"Aliases":["controller"]}}}
	}`), &inspected); err != nil {
		t.Fatal(err)
	}
	body, err := dockerReplacementCreateBody(inspected, "new")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var replacement struct {
		Image      string
		Env        []string
		HostConfig struct {
			Mounts []struct {
				Source, Target string
				ReadOnly       bool
			}
			Binds        []string
			PortBindings map[string]interface{}
		}
		NetworkingConfig struct {
			EndpointsConfig map[string]dockerContainerNetworkEndpoint
		}
	}
	if err := json.Unmarshal(encoded, &replacement); err != nil {
		t.Fatal(err)
	}
	if replacement.Image != "new" || len(replacement.Env) != 1 || len(replacement.HostConfig.Binds) != 1 || len(replacement.HostConfig.PortBindings) != 1 {
		t.Fatalf("config not preserved: %s", encoded)
	}
	if len(replacement.HostConfig.Mounts) != 2 || replacement.HostConfig.Mounts[1].Source != "anonymous-data" || replacement.HostConfig.Mounts[1].Target != "/app/data" || replacement.HostConfig.Mounts[1].ReadOnly {
		t.Fatalf("anonymous data volume lost: %s", encoded)
	}
	if len(replacement.NetworkingConfig.EndpointsConfig) != 2 || replacement.NetworkingConfig.EndpointsConfig["extra"].Aliases[0] != "controller" {
		t.Fatalf("networks lost: %s", encoded)
	}
	inspected.NetworkSettings.Networks["private"] = dockerContainerNetworkEndpoint{IPAMConfig: map[string]interface{}{"IPv4Address": "192.0.2.9"}}
	if _, err := dockerReplacementCreateBody(inspected, "new"); err == nil {
		t.Fatal("static address must fail safely before stopping original")
	}
}

func TestDockerReplacementRejectsUnrecoverableDeployment(t *testing.T) {
	for _, fixture := range []string{
		`{"Config":{},"HostConfig":{"AutoRemove":true}}`,
		`{"Config":{"Healthcheck":{"Test":["NONE"]}},"HostConfig":{}}`,
	} {
		var inspected dockerContainerInspect
		if err := json.Unmarshal([]byte(fixture), &inspected); err != nil {
			t.Fatal(err)
		}
		if _, err := dockerReplacementCreateBody(inspected, "new"); err == nil {
			t.Fatal("unrecoverable deployment should reject before stopping the original")
		}
	}
}

func TestDockerWaitHealthHonorsCancellation(t *testing.T) {
	installDockerAPIFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"State":{"Running":true,"Health":{"Status":"starting"}}}`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := dockerWaitContainerHealthy(ctx, "/v1.51", "new"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected bounded wait, got %v", err)
	}
}

func TestSystemUpdateGuardRejectsConcurrentAndReleasesOnFailure(t *testing.T) {
	previousDetect := detectSystemUpdateDeployment
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentUnknown }
	t.Cleanup(func() { detectSystemUpdateDeployment = previousDetect })
	app := newTestApp(t)
	app.systemUpdateInProgress.Store(true)
	response := httptest.NewRecorder()
	app.handleSystemUpdateApply(response, httptest.NewRequest(http.MethodPost, "/api/system/update", nil))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "already in progress") {
		t.Fatalf("concurrent request accepted: %d %s", response.Code, response.Body.String())
	}
	app.systemUpdateInProgress.Store(false)
	response = httptest.NewRecorder()
	app.handleSystemUpdateApply(response, httptest.NewRequest(http.MethodPost, "/api/system/update", nil))
	if response.Code != http.StatusConflict || app.systemUpdateInProgress.Load() {
		t.Fatal("failed request retained update guard")
	}
}

func TestSystemUpdateGuardTracksDockerHelperLifecycle(t *testing.T) {
	previousDetect, previousVersion := detectSystemUpdateDeployment, appVersion
	detectSystemUpdateDeployment = func() systemUpdateDeployment { return systemUpdateDeploymentDocker }
	appVersion = "v1.11.20"
	systemUpdateLatestCache.Lock()
	oldLatest, oldFetched := systemUpdateLatestCache.version, systemUpdateLatestCache.fetchedAt
	systemUpdateLatestCache.version, systemUpdateLatestCache.fetchedAt = "v1.11.21", time.Now()
	systemUpdateLatestCache.Unlock()
	dockerEngineState.Lock()
	oldSupported, oldChecked, oldPrefix := dockerEngineState.supported, dockerEngineState.checkedAt, dockerEngineState.apiPrefix
	supported := true
	dockerEngineState.supported, dockerEngineState.checkedAt, dockerEngineState.apiPrefix = &supported, time.Now(), "/v1.51"
	dockerEngineState.Unlock()
	finished := make(chan struct{})
	var finishOnce sync.Once
	var helperExited atomic.Bool
	installDockerAPIFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/images/create"):
			fmt.Fprintln(w, `{}`)
		case r.URL.Path == "/v1.51/containers/old/json":
			fmt.Fprint(w, `{"Id":"old","Image":"sha256:installed-image","Name":"/panel","Config":{},"HostConfig":{}}`)
		case r.URL.Path == "/v1.51/containers/helper/json":
			if helperExited.Load() {
				http.NotFound(w, r)
			} else {
				fmt.Fprint(w, `{"Id":"helper","State":{"Running":true}}`)
				finishOnce.Do(func() { close(finished) })
			}
		case strings.HasSuffix(r.URL.Path, "/create"):
			if strings.HasSuffix(r.URL.Query().Get("name"), "-helper") {
				var helper struct{ Image string }
				if err := json.NewDecoder(r.Body).Decode(&helper); err != nil || helper.Image != "sha256:installed-image" {
					http.Error(w, "updater must run from the installed image", http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `{"Id":"helper"}`)
			} else {
				fmt.Fprint(w, `{"Id":"new"}`)
			}
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	t.Cleanup(func() {
		detectSystemUpdateDeployment, appVersion = previousDetect, previousVersion
		systemUpdateLatestCache.Lock()
		systemUpdateLatestCache.version, systemUpdateLatestCache.fetchedAt = oldLatest, oldFetched
		systemUpdateLatestCache.Unlock()
		dockerEngineState.Lock()
		dockerEngineState.supported, dockerEngineState.checkedAt, dockerEngineState.apiPrefix = oldSupported, oldChecked, oldPrefix
		dockerEngineState.Unlock()
	})
	t.Setenv("MERIDIAN_SELF_CONTAINER", "old")
	app := newTestApp(t)
	t.Cleanup(func() {
		helperExited.Store(true)
		deadline := time.Now().Add(6 * time.Second)
		for app.systemUpdateInProgress.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	})
	response := httptest.NewRecorder()
	app.handleSystemUpdateApply(response, httptest.NewRequest(http.MethodPost, "/api/system/update", nil))
	if response.Code != http.StatusOK || !app.systemUpdateInProgress.Load() {
		t.Fatalf("handoff not locked: %d %s", response.Code, response.Body.String())
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("handoff did not complete")
	}
	if !app.systemUpdateInProgress.Load() {
		t.Fatal("running Docker helper released update guard")
	}
	helperExited.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for app.systemUpdateInProgress.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if app.systemUpdateInProgress.Load() {
		t.Fatal("exited helper left original controller permanently locked against another update")
	}
}
