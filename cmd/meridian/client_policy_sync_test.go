package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClientAccessPolicyRevisionIndependentOfRoutes(t *testing.T) {
	app := newTestApp(t)
	before := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	settings := app.db.currentSystemSettings()
	settings.ClientAccessRevision = 99999
	settings.UIRadius = 12
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	same := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	if same.Revision != before.Revision || same.Hash != before.Hash {
		t.Fatal("unrelated save or UI revision changed policy identity")
	}
	settings = app.db.currentSystemSettings()
	settings.ClientAccessAllowUnknown = !settings.ClientAccessAllowUnknown
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	after := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	if after.Revision != before.Revision+1 || after.Hash == before.Hash {
		t.Fatal("policy save did not advance independent identity")
	}
	if err := validateAgentClientAccessPolicy(after); err != nil {
		t.Fatal(err)
	}
	altered := *after
	altered.AllowUnknown = !altered.AllowUnknown
	if err := validateAgentClientAccessPolicy(&altered); err == nil {
		t.Fatal("policy checksum accepted tampering")
	}
}

func policyTestNode(t *testing.T, app *App) (ControlNode, string) {
	t.Helper()
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "policy-test", Address: "203.0.113.99", Port: 19090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE control_nodes SET agent_version=?,last_seen_at_ms=?,active_agent_session_id=?,agent_session_epoch=? WHERE id=?`, "v1.11.21-pre2", now.UnixMilli(), "policy-session", 1, node.ID); err != nil {
		t.Fatal(err)
	}
	return node, token
}

func TestClientAccessIndependentAckRequiresExactIdentity(t *testing.T) {
	app := newTestApp(t)
	node, _ := policyTestNode(t, app)
	policy := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	saveAck := func(report NodeReport) {
		t.Helper()
		tx, err := app.db.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		report.AgentVersion = "v1.11.21-pre2"
		report.ReportSessionID = "policy-session"
		if err := recordClientAccessPolicyAckTx(tx, node.ID, report, time.Now(), false); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	saveAck(NodeReport{ClientAccessRevision: policy.Revision, ClientAccessHash: strings.Repeat("a", 64), ClientAccessAttemptedRevision: policy.Revision})
	status, err := app.db.clientAccessStatus(time.Now())
	if err != nil || len(status.Nodes) != 1 || status.Nodes[0].Status != "pending" {
		t.Fatalf("hash mismatch acknowledged: %+v %v", status, err)
	}
	saveAck(NodeReport{ClientAccessRevision: policy.Revision, ClientAccessHash: policy.Hash, ClientAccessAttemptedRevision: policy.Revision})
	status, err = app.db.clientAccessStatus(time.Now())
	if err != nil || status.AppliedCount != 1 || status.Nodes[0].Status != "applied" {
		t.Fatalf("exact ACK missing: %+v %v", status, err)
	}
	settings := app.db.currentSystemSettings()
	settings.ClientAccessAllowUnknown = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	status, err = app.db.clientAccessStatus(time.Now())
	if err != nil || status.AppliedCount != 0 || status.PendingCount != 1 {
		t.Fatalf("old ACK accepted for new revision: %+v %v", status, err)
	}
}

func TestClientAccessPolicyIncludesDisabledServingEntries(t *testing.T) {
	for _, stage := range []string{"applied-cleanup", "dns-grace"} {
		t.Run(stage, func(t *testing.T) {
			const version = "v1.11.21-pre2"
			f := newPathTargetNodeFixture(t, version)
			if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?", f.node.ID, f.node.ID, f.fixed.ID); err != nil {
				t.Fatal(err)
			}
			schedule, err := f.app.db.SaveSiteNodeSchedule(f.fixed.ID, false, "fixed", f.node.ID, f.now)
			if err != nil {
				t.Fatal(err)
			}
			if stage == "dns-grace" {
				if err := f.app.finalizeDisabledSiteNodeSchedule(schedule); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.app.db.db.Exec("DELETE FROM site_node_schedules WHERE site_id=?", f.generic.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.app.db.db.Exec("UPDATE control_nodes SET enabled=0 WHERE id=?", f.node.ID); err != nil {
				t.Fatal(err)
			}
			config := f.httpConfig(t, version)
			if !agentDNSGraceConfigContains(config, f.fixed.ID) {
				t.Fatal("fixture is not serving the former entry")
			}
			now := time.Now()
			status, err := f.app.db.clientAccessStatus(now)
			if err != nil || len(status.Nodes) != 1 || status.Nodes[0].NodeID != f.node.ID || status.PendingCount != 1 {
				t.Fatalf("serving former entry omitted: %+v err=%v", status, err)
			}
			// Both the original country gate and its new options must check the
			// same serving set, even when the node is no longer eligible.
			for _, gate := range []string{"original", "relay"} {
				oldVersion := "v1.11.20"
				if gate == "relay" {
					oldVersion = "v1.11.21-pre1"
				}
				if _, err := f.app.db.db.Exec("UPDATE control_nodes SET agent_version=? WHERE id=?", oldVersion, f.node.ID); err != nil {
					t.Fatal(err)
				}
				settings := f.app.db.currentSystemSettings()
				settings.ClientAccessEnabled = true
				if gate == "relay" {
					settings.ClientAccessRelayCIDRs = "192.0.2.10/32"
				}
				if err := f.app.db.saveSystemSettings(settings); err == nil {
					t.Fatalf("%s capability gate omitted serving former entry", gate)
				}
			}
			if stage == "dns-grace" {
				deadline := config.DNSGraceDeadlines[f.fixed.ID]
				status, err = f.app.db.clientAccessStatus(time.UnixMilli(deadline))
				if err != nil || len(status.Nodes) != 0 {
					t.Fatalf("expired former entry retained in status: %+v err=%v", status, err)
				}
			}
		})
	}
}

func TestClientAccessWatchWakesOnSaveAndFencesSession(t *testing.T) {
	app := newTestApp(t)
	_, token := policyTestNode(t, app)
	revision := app.db.currentSystemSettings().ClientAccessRevision
	request := httptest.NewRequest(http.MethodGet, "/api/agent/client-access/watch?revision="+strconv.FormatInt(revision, 10), nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(agentSessionHeader, "policy-session")
	request.Header.Set(agentEpochHeader, "1")
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); app.handleAgentClientAccessWatch(recorder, request) }()
	deadline := time.After(time.Second)
	for {
		app.clientPolicyWatch.mu.Lock()
		connected := len(app.clientPolicyWatch.active) > 0
		app.clientPolicyWatch.mu.Unlock()
		if connected {
			break
		}
		select {
		case <-deadline:
			t.Fatal("watcher never connected")
		case <-time.After(time.Millisecond):
		}
	}
	settings := app.db.currentSystemSettings()
	settings.ClientAccessAllowUnknown = true
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	app.notifyClientAccessPolicyChanged()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("saved policy did not notify immediately")
	}
	var response struct {
		Revision int64 `json:"revision"`
		Changed  bool  `json:"changed"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil || !response.Changed || response.Revision != 2 {
		t.Fatalf("watch response=%d %s", recorder.Code, recorder.Body.String())
	}
	stale := request.Clone(context.Background())
	stale.Header = request.Header.Clone()
	stale.Header.Set(agentSessionHeader, "old-session")
	rejected := httptest.NewRecorder()
	app.handleAgentClientAccessWatch(rejected, stale)
	if rejected.Code != http.StatusConflict {
		t.Fatalf("stale watcher status=%d", rejected.Code)
	}
}

func TestClientAccessRelayCIDRsCanonicalAndBounded(t *testing.T) {
	result, err := normalizeClientAccessRelayCIDRs("192.0.2.4\n2001:db8::1,192.0.2.4/32")
	if err != nil || result != "192.0.2.4/32,2001:db8::1/128" {
		t.Fatalf("result=%q err=%v", result, err)
	}
	for _, input := range []string{"0.0.0.0/0", "::/0", "0.1.2.3/8", "::ffff:192.0.2.1/128", "224.0.0.1/32", "127.0.0.1", "169.254.1.2/32", "::1", "fe80::1/128", "fe80::1%eth0"} {
		if _, err := normalizeClientAccessRelayCIDRs(input); err == nil {
			t.Errorf("accepted overly broad or invalid relay %q", input)
		}
	}
}

func TestClientAccessPolicySyncVersionGate(t *testing.T) {
	for _, version := range []string{"v1.11.21-pre2", "v1.11.21-pre2+aws", "v1.11.21-pre.2+aws", "1.11.21-pre12", "v1.11.21", "v1.11.22-pre1", "v2.0.0"} {
		if !agentSupportsClientAccessPolicySync(version) {
			t.Errorf("supported version rejected: %s", version)
		}
	}
	for _, version := range []string{"v1.11.20", "v1.11.21-pre1", "v1.11.21-pre.1+aws", "v1.11.21-z-custom", "v1.11.21-prebad", "invalid"} {
		if agentSupportsClientAccessPolicySync(version) {
			t.Errorf("unsupported version accepted: %s", version)
		}
	}
}

func TestClientAccessRuntimePolicyCannotRegressOrAcknowledgeFailure(t *testing.T) {
	database := &DB{}
	initial := defaultSystemSettings()
	database.systemSettings.Store(&initial)
	runtime := &edgeAgentRuntime{bundle: &edgeProxyBundle{database: database}}
	settings := initial
	settings.ClientAccessRevision = 2
	settings.ClientAccessAllowUnknown = true
	current := newAgentClientAccessPolicy(settings)
	runtime.syncClientAccessPolicy(current)
	if runtime.clientAccessRevision != current.Revision || runtime.clientAccessHash != current.Hash || !database.currentSystemSettings().ClientAccessAllowUnknown {
		t.Fatal("live policy not applied or acknowledged")
	}
	older := newAgentClientAccessPolicy(initial)
	runtime.syncClientAccessPolicy(older)
	if runtime.clientAccessRevision != 2 || runtime.clientAccessHash != current.Hash || runtime.clientAccessError == "" || runtime.clientAccessAttemptedRevision != older.Revision || !database.currentSystemSettings().ClientAccessAllowUnknown {
		t.Fatal("stale policy changed runtime or acknowledgement")
	}
	altered := *current
	altered.AllowUnknown = false
	altered.Hash = clientAccessPolicyHash(&altered)
	runtime.syncClientAccessPolicy(&altered)
	if runtime.clientAccessRevision != 2 || runtime.clientAccessHash != current.Hash || runtime.clientAccessError == "" || !database.currentSystemSettings().ClientAccessAllowUnknown {
		t.Fatal("conflicting same-revision policy changed runtime")
	}
	runtime.syncClientAccessPolicy(nil)
	if runtime.clientAccessRevision != 2 || runtime.clientAccessHash != current.Hash || runtime.clientAccessError == "" || !database.currentSystemSettings().ClientAccessAllowUnknown {
		t.Fatal("missing policy revision disabled established policy")
	}
	runtime.syncClientAccessPolicy(current)
	if runtime.clientAccessError != "" || runtime.clientAccessHash != current.Hash {
		t.Fatal("valid policy did not recover acknowledgement")
	}
}

func TestClientAccessRelayExceptionUsesOnlyTransportPeer(t *testing.T) {
	app := newTestApp(t)
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	settings.ClientAccessRelayCIDRs = "192.0.2.10/32,fd00::10/128"
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"192.0.2.10:1234", "[fd00::10]:1234"} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.RemoteAddr = address
		if reason := app.pm.clientCountryAdmission(request); reason != "" {
			t.Fatalf("transport relay %s was denied: %s", address, reason)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "192.0.2.11:1234"
	request.Header.Set("X-Real-IP", "192.0.2.10")
	request.Header.Set("X-Forwarded-For", "192.0.2.10")
	if reason := app.pm.clientCountryAdmission(request); reason != "client_country_unknown" {
		t.Fatalf("spoofed relay header bypassed policy: %s", reason)
	}
	settings.ClientAccessRelayCIDRs = ""
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	request.RemoteAddr = "192.0.2.10:1234"
	if reason := app.pm.clientCountryAdmission(request); reason != "client_country_unknown" {
		t.Fatalf("removing relay exception did not apply live: %s", reason)
	}
}

func TestClientAccessWatchClientSignalsImmediateConfigFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/client-access/watch" || r.URL.Query().Get("revision") != "1" || r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get(agentSessionHeader) != "test-session" || r.Header.Get(agentEpochHeader) != "3" {
			t.Error("invalid authenticated watch request")
		}
		select {
		case served <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revision":2,"changed":true}`))
	}))
	defer server.Close()
	runtime := &edgeAgentRuntime{clientAccessRevision: 1}
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		edgeClientAccessWatchLoop(ctx, server.Client(), server.URL, "test-token", "test-session", 3, runtime, wake)
	}()
	select {
	case <-served:
	case <-time.After(time.Second):
		t.Fatal("watch request was not sent")
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("watch did not wake config fetch")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watch loop did not stop")
	}
}

func TestClientAccessSettingsCapabilityFollowsEnabledPolicy(t *testing.T) {
	settings := defaultSystemSettings()
	settings.ClientAccessEnabled = true
	if !agentSupportsClientAccessSettings("v1.11.21-pre1", settings) {
		t.Fatal("original strict country policy lost compatibility")
	}
	for _, version := range []string{"v1.11.20", "v1.11.21-pre1"} {
		settings.ClientAccessRelayCIDRs = "192.0.2.10/32"
		if agentSupportsClientAccessSettings(version, settings) {
			t.Fatalf("%s accepted unsupported relay exception", version)
		}
		settings.ClientAccessRelayCIDRs = ""
		settings.ClientAccessLookupMode = "availability"
		if agentSupportsClientAccessSettings(version, settings) {
			t.Fatalf("%s accepted unsupported availability mode", version)
		}
		settings.ClientAccessLookupMode = "strict"
	}
	settings.ClientAccessRelayCIDRs = "192.0.2.10/32"
	if !agentSupportsClientAccessSettings("v1.11.21-pre2", settings) {
		t.Fatal("new Agent rejected supported policy")
	}
	settings.ClientAccessEnabled = false
	if !agentSupportsClientAccessSettings("v1.11.20", settings) {
		t.Fatal("disabled policy rejected legacy Agent")
	}
}

func TestClientAccessRelayPolicyRejectsLaterOldAgentAssignment(t *testing.T) {
	app := newTestApp(t)
	now := time.Now()
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "relay-agent", Address: "203.0.113.10"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre2' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	settings.ClientAccessRelayCIDRs = "192.0.2.10/32"
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre1' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{Name: "relay", PublicHost: "relay.example.test", IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:18096", PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err == nil || !strings.Contains(err.Error(), "pre2") {
		t.Fatalf("unsupported assignment err=%v", err)
	}
}
