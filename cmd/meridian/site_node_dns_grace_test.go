package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestControllerDNSGraceCoversCachedEntryUntilAbsoluteDeadline(t *testing.T) {
	f := newControllerNodeAdmissionFixture(t, false, ingressModeHost, nil)
	if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET config_pending_since_ms=0 WHERE site_id=?", f.site.ID); err != nil {
		t.Fatal(err)
	}
	cutover := f.now.Add(time.Second)
	if err := f.reconcile(cutover); err != nil {
		t.Fatal(err)
	}
	var deadline int64
	if err := f.app.db.db.QueryRow("SELECT expires_at_ms FROM site_node_dns_graces WHERE site_id=? AND node_id=0", f.site.ID).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	if deadline != cutover.Add(siteNodeDNSGraceWindow).UnixMilli() {
		t.Fatalf("deadline=%d, want transition plus fifteen minutes", deadline)
	}
	if response := f.request(t, http.MethodGet, "/ping", "host", nil, false); response.Code != http.StatusOK {
		t.Fatalf("cached controller request during grace=%d body=%s", response.Code, response.Body.String())
	}
	if f.app.db.controllerNodeOwnsSiteAt(f.site.ID, time.UnixMilli(deadline-1)) {
		t.Fatal("controller closed one millisecond before the deadline")
	}
	if !f.app.db.controllerNodeOwnsSiteAt(f.site.ID, time.UnixMilli(deadline)) {
		t.Fatal("controller did not close at absolute deadline without another config poll")
	}
	// Repeated DNS maintenance must not extend the transition.
	if _, err := f.app.db.db.Exec("UPDATE control_nodes SET desired_config_hash=applied_config_hash WHERE id=?", f.node.ID); err != nil {
		t.Fatal(err)
	}
	f.app.forgetSiteDNSMaintenance(f.site.ID)
	f.heartbeat(t, cutover.Add(time.Minute))
	if err := f.reconcile(cutover.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := f.app.db.db.QueryRow("SELECT expires_at_ms FROM site_node_dns_graces WHERE site_id=? AND node_id=0", f.site.ID).Scan(&after); err != nil || after != deadline {
		t.Fatalf("maintenance changed deadline=%d err=%v", after, err)
	}
	// A process restart reconstructs the same absolute boundary.
	reloaded, err := readControllerNodeAdmission(f.app.db.db)
	if err != nil || reloaded.graceUntil[f.site.ID] != deadline {
		t.Fatalf("durable snapshot=%v err=%v", reloaded, err)
	}
}

func TestAgentDNSGraceDisablingScheduleRetainsRouteThenExpires(t *testing.T) {
	const version = "v1.11.21-pre2"
	f := newPathTargetNodeFixture(t, version)
	if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?", f.node.ID, f.node.ID, f.fixed.ID); err != nil {
		t.Fatal(err)
	}
	schedule, err := f.app.db.SaveSiteNodeSchedule(f.fixed.ID, false, "fixed", f.node.ID, f.now)
	if err != nil {
		t.Fatal(err)
	}
	// Until DNS cleanup actually completes the applied entry remains live.
	pending := f.httpConfig(t, version)
	if !agentDNSGraceConfigContains(pending, f.fixed.ID) || pending.DNSGraceDeadlines[f.fixed.ID] != 0 {
		t.Fatal("saving disabled removed or prematurely expired the applied route")
	}
	if err := f.app.finalizeDisabledSiteNodeSchedule(schedule); err != nil {
		t.Fatal(err)
	}
	config := f.httpConfig(t, version)
	deadline := config.DNSGraceDeadlines[f.fixed.ID]
	if !agentDNSGraceConfigContains(config, f.fixed.ID) || deadline <= time.Now().UnixMilli() {
		t.Fatalf("former Agent missing grace route/deadline: %+v", config.DNSGraceDeadlines)
	}
	for _, siteID := range config.ForceStopSiteIDs {
		if siteID == f.fixed.ID {
			t.Fatal("DNS grace route received immediate ForceStop")
		}
	}
	if err := validateAgentConfigEnvelope(config); err != nil {
		t.Fatalf("grace config cannot validate: %v", err)
	}
	// An older binary cannot enforce the expiry and must never get a fresh
	// grace-only assignment through a compatible rolling-upgrade config.
	old := f.httpConfig(t, "v1.11.21-pre1")
	if agentDNSGraceConfigContains(old, f.fixed.ID) || len(old.DNSGraceDeadlines) != 0 {
		t.Fatal("old Agent received unenforceable DNS grace")
	}
	// The modern config remains valid independent of control-link availability.
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	pathTargetTestConfigureEdgeRuntime(runtime)
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bundle.close)
	if got := bundle.database.controllerNodeAdmission.Load(); got == nil || len(got.edgeGrace) != 1 {
		t.Fatal("initial Agent route did not install its absolute grace deadline")
	}
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		bundle.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://"+f.fixed.PublicHost+"/fixed-ping", nil))
		return response
	}
	if response := request(); response.Code != http.StatusOK {
		t.Fatalf("old DNS entry during grace=%d body=%s", response.Code, response.Body.String())
	}
	// Advance only this local gate. No controller response or route rebuild is
	// available: the Agent must reject at the supplied absolute deadline.
	expired := config
	expired.DNSGraceDeadlines = map[int64]int64{f.fixed.ID: time.Now().Add(-time.Millisecond).UnixMilli()}
	applyAgentDNSGraces(bundle.database, bundle.localSites, expired)
	if response := request(); response.Code != http.StatusMisdirectedRequest {
		t.Fatalf("expired Agent route=%d body=%s", response.Code, response.Body.String())
	}
	if err := f.app.db.expireSiteNodeDNSGraces(time.UnixMilli(deadline)); err != nil {
		t.Fatal(err)
	}
	expiredConfig, err := f.app.buildAgentConfigForRequest(context.Background(), f.token, time.UnixMilli(deadline), "", version)
	if err != nil {
		t.Fatal(err)
	}
	if agentDNSGraceConfigContains(expiredConfig, f.fixed.ID) || len(expiredConfig.DNSGraceDeadlines) != 0 {
		t.Fatal("expired route remained in new Agent config")
	}
}

func TestAgentDNSGraceExplicitSiteDisableRevokesEveryFormerEntry(t *testing.T) {
	const version = "v1.11.21-pre2"
	f := newPathTargetNodeFixture(t, version)
	if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?", f.node.ID, f.node.ID, f.fixed.ID); err != nil {
		t.Fatal(err)
	}
	schedule, err := f.app.db.SaveSiteNodeSchedule(f.fixed.ID, false, "fixed", f.node.ID, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.finalizeDisabledSiteNodeSchedule(schedule); err != nil {
		t.Fatal(err)
	}
	if before := f.httpConfig(t, version); before.DNSGraceDeadlines[f.fixed.ID] <= time.Now().UnixMilli() {
		t.Fatal("fixture never established DNS grace")
	}
	if err := f.app.db.SetSiteEnabled(f.fixed.ID, false); err != nil {
		t.Fatal(err)
	}
	after := f.httpConfig(t, version)
	if agentDNSGraceConfigContains(after, f.fixed.ID) || after.DNSGraceDeadlines[f.fixed.ID] != 0 {
		t.Fatal("explicitly disabled site retained a grace route")
	}
	stopped := false
	for _, id := range after.ForceStopSiteIDs {
		stopped = stopped || id == f.fixed.ID
	}
	if !stopped {
		t.Fatal("former entry did not receive explicit stop command")
	}
}

func TestAgentDNSGraceExpiryRemovesOnlyFormerRoute(t *testing.T) {
	const version = "v1.11.21-pre2"
	f := newPathTargetNodeFixture(t, version)
	if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?", f.node.ID, f.node.ID, f.fixed.ID); err != nil {
		t.Fatal(err)
	}
	schedule, err := f.app.db.SaveSiteNodeSchedule(f.fixed.ID, false, "fixed", f.node.ID, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.finalizeDisabledSiteNodeSchedule(schedule); err != nil {
		t.Fatal(err)
	}
	before := f.httpConfig(t, version)
	deadline := before.DNSGraceDeadlines[f.fixed.ID]
	if deadline <= time.Now().UnixMilli() {
		t.Fatal("fixture never established DNS grace")
	}
	if err := f.app.db.expireSiteNodeDNSGraces(time.UnixMilli(deadline)); err != nil {
		t.Fatal(err)
	}
	after := f.httpConfig(t, version)
	if agentDNSGraceConfigContains(after, f.fixed.ID) || after.DNSGraceDeadlines[f.fixed.ID] != 0 {
		t.Fatal("expired former entry still received a route")
	}
	if !agentDNSGraceConfigContains(after, f.generic.ID) {
		t.Fatal("expiring one site's grace removed another site's active route")
	}
	if after.ConfigHash == before.ConfigHash {
		t.Fatal("grace expiry did not invalidate the Agent route configuration")
	}
}

func agentDNSGraceConfigContains(config AgentRuntimeConfig, siteID int64) bool {
	for _, route := range config.Routes {
		if route.SiteID == siteID {
			return true
		}
	}
	return false
}

func TestAgentDNSGraceCapabilityAndHash(t *testing.T) {
	for _, test := range []struct {
		version string
		want    bool
	}{
		{"v1.11.20", false}, {"v1.11.21-pre1", false}, {"v1.11.21-pre2", true},
		{"v1.11.21-pre.2+aws", true}, {"v1.11.21", true}, {"v1.11.22", true},
		{"v1.11.21-beta1", false}, {"bogus", false},
	} {
		if got := agentSupportsDNSGrace(test.version); got != test.want {
			t.Fatalf("capability(%q)=%v want %v", test.version, got, test.want)
		}
	}
	config := AgentRuntimeConfig{SchemaVersion: agentConfigSchemaVersion, NodeGUID: "synthetic", Routes: []AgentSiteRoute{{SiteID: 1}}}
	before, err := agentConfigHash(config)
	if err != nil {
		t.Fatal(err)
	}
	config.DNSGraceDeadlines = map[int64]int64{1: 123456}
	after, err := agentConfigHash(config)
	if err != nil || before == after {
		t.Fatal("DNS grace deadline is not protected by modern route checksum")
	}
	old, err := agentConfigHashForVersion(config, "v1.11.21-pre1")
	if err != nil || old != before {
		t.Fatalf("old checksum contract changed: %s/%s err=%v", old, before, err)
	}
	if err := validateAgentDNSGraces(config); err != nil {
		t.Fatal(err)
	}
	config.DNSGraceDeadlines[2] = 123456
	if err := validateAgentDNSGraces(config); err == nil {
		t.Fatal("unassigned deadline accepted")
	}
}

func TestAgentDNSGraceMovesBetweenNodesAndDoesNotExpireReturningOwner(t *testing.T) {
	f := newSchedulerDNSFixture(t, false)
	const version = "v1.11.21-pre2"
	next, _, err := f.app.db.CreateControlNode(NodeCreateInput{Name: "replacement-entry", Address: "203.0.113.77", Port: 443}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	oldCert, _, err := f.app.panelCertificates.nodeEdgeTLSPaths(f.node.GUID)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := os.ReadFile(oldCert)
	if err != nil {
		t.Fatal(err)
	}
	nextCert, _, err := f.app.panelCertificates.nodeEdgeTLSPaths(next.GUID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nextCert), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nextCert, certificate, 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{f.node.ID, next.ID} {
		if _, err := f.app.db.db.Exec("UPDATE control_nodes SET agent_version=?,desired_config_hash='fixture-hash',applied_config_hash='fixture-hash' WHERE id=?", version, id); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(owner int64, at time.Time) {
		t.Helper()
		if _, err := f.app.db.SaveSiteNodeSchedule(f.site.ID, true, "fixed", owner, at); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.db.db.Exec("UPDATE control_nodes SET desired_config_hash='fixture-hash',applied_config_hash='fixture-hash',last_seen_at_ms=? WHERE id=?", at.UnixMilli(), owner); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,config_hash='fixture-hash',config_pending_since_ms=0 WHERE site_id=?", owner, f.site.ID); err != nil {
			t.Fatal(err)
		}
		value, err := f.app.db.siteNodeSchedule(f.site.ID)
		if err != nil {
			t.Fatal(err)
		}
		unlock := f.app.lockSiteSchedule(f.site.ID)
		defer unlock()
		if err := f.app.reconcileOneSiteScheduleWithProbeLocked(t.Context(), value, at, func(context.Context, ControlNode, string, []byte) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	first := f.now.Add(time.Second)
	commit(next.ID, first)
	var deadline int64
	if err := f.app.db.db.QueryRow("SELECT expires_at_ms FROM site_node_dns_graces WHERE site_id=? AND node_id=?", f.site.ID, f.node.ID).Scan(&deadline); err != nil || deadline != first.Add(siteNodeDNSGraceWindow).UnixMilli() {
		t.Fatalf("old Agent grace deadline=%d err=%v", deadline, err)
	}
	second := first.Add(time.Minute)
	commit(f.node.ID, second)
	var count int
	if err := f.app.db.db.QueryRow("SELECT COUNT(*) FROM site_node_dns_graces WHERE site_id=? AND node_id=?", f.site.ID, f.node.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("returning owner kept stale grace count=%d err=%v", count, err)
	}
	if err := f.app.db.db.QueryRow("SELECT expires_at_ms FROM site_node_dns_graces WHERE site_id=? AND node_id=?", f.site.ID, next.ID).Scan(&deadline); err != nil || deadline != second.Add(siteNodeDNSGraceWindow).UnixMilli() {
		t.Fatalf("replacement old entry grace=%d err=%v", deadline, err)
	}
}

func TestAgentDNSGraceFormerEntryReceivesSiteConfigInvalidationAndNodeDeletionCleansLedger(t *testing.T) {
	const version = "v1.11.21-pre2"
	f := newPathTargetNodeFixture(t, version)
	if _, err := f.app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=?,applied_node_id=? WHERE site_id=?", f.node.ID, f.node.ID, f.fixed.ID); err != nil {
		t.Fatal(err)
	}
	schedule, err := f.app.db.SaveSiteNodeSchedule(f.fixed.ID, false, "fixed", f.node.ID, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.finalizeDisabledSiteNodeSchedule(schedule); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.db.Exec("UPDATE control_nodes SET config_dirty=0 WHERE id=?", f.node.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := f.app.db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := markAgentConfigsDirtyForSiteTx(tx, f.fixed.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var dirty int
	if err := f.app.db.db.QueryRow("SELECT config_dirty FROM control_nodes WHERE id=?", f.node.ID).Scan(&dirty); err != nil || dirty != 1 {
		t.Fatalf("former entry not invalidated: dirty=%d err=%v", dirty, err)
	}
	if err := f.app.db.DeleteControlNode(f.node.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.app.db.db.QueryRow("SELECT COUNT(*) FROM site_node_dns_graces WHERE node_id=?", f.node.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted node retained transition state: count=%d err=%v", count, err)
	}
}
