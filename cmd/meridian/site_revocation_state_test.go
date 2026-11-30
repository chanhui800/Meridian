package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDisabledSiteRevocationShowsCleanupInsteadOfAppliedAfterAgentRemovesRoute(t *testing.T) {
	fixture := newPathTargetNodeFixture(t, pathTargetNodeTestVersion)
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	pathTargetTestConfigureEdgeRuntime(runtime)
	if err := runtime.events.initWithRawKey(runtime.stateDir, bytes.Repeat([]byte{0x44}, 32), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.close() })
	initial := fixture.httpConfig(t, pathTargetNodeTestVersion)
	if err := runtime.apply(initial); err != nil {
		t.Fatalf("apply initial config: %v", err)
	}
	if _, err := fixture.app.db.db.Exec(`UPDATE site_node_schedules SET applied_node_id=?,applied_node_port=?,config_hash=?,dns_status='active',config_pending_since_ms=0 WHERE site_id=?`, fixture.node.ID, fixture.node.Port, initial.ConfigHash, fixture.fixed.ID); err != nil {
		t.Fatal(err)
	}
	admissionTx, err := fixture.app.db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.app.db.commitControllerNodeAdmission(admissionTx); err != nil {
		t.Fatal(err)
	}
	initialReport := NodeReport{BootID: "path-target-bootstrap", ReportSessionID: "path-target-bootstrap", CounterEpoch: "synthetic:eth0", Sequence: 2, InterfaceName: "eth0", AgentVersion: pathTargetNodeTestVersion, AppliedConfigHash: initial.ConfigHash, AppliedConfigRevision: initial.ConfigRevision}
	fixture.httpReport(t, initialReport)
	if err := fixture.app.db.SetSiteEnabled(fixture.fixed.ID, false); err != nil {
		t.Fatal(err)
	}
	schedule, err := fixture.app.db.siteNodeSchedule(fixture.fixed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if schedule.DNSStatus != "waiting" {
		t.Fatalf("disabled site status = %q before Agent acknowledgement, want waiting for route and DNS cleanup", schedule.DNSStatus)
	}
	revoked := fixture.httpConfig(t, pathTargetNodeTestVersion)
	var fixedRoutePresent bool
	for _, route := range revoked.Routes {
		fixedRoutePresent = fixedRoutePresent || route.SiteID == fixture.fixed.ID
	}
	if fixedRoutePresent {
		t.Fatal("disabled site remained in the replacement Agent route set")
	}
	foundForceStop := false
	for _, siteID := range revoked.ForceStopSiteIDs {
		foundForceStop = foundForceStop || siteID == fixture.fixed.ID
	}
	if !foundForceStop {
		t.Fatal("disabled site's revocation tombstone was not sent to the Agent")
	}
	if err := runtime.apply(revoked); err != nil {
		t.Fatalf("apply revoking config: %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://"+fixture.fixed.PublicHost+"/", nil)
	response := httptest.NewRecorder()
	runtime.ServeHTTP(response, request)
	if response.Code != http.StatusMisdirectedRequest {
		t.Fatalf("Agent still served revoked route: %d %s", response.Code, response.Body.String())
	}
	initialReport.Sequence++
	initialReport.AppliedConfigHash = revoked.ConfigHash
	initialReport.AppliedConfigRevision = revoked.ConfigRevision
	fixture.httpReport(t, initialReport)
	schedule, err = fixture.app.db.siteNodeSchedule(fixture.fixed.ID)
	if err != nil {
		t.Fatal(err)
	}
	node, err := fixture.app.db.controlNodeByID(fixture.node.ID, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	if schedule.AppliedNodeID != fixture.node.ID || node.AppliedConfigHash != node.DesiredConfigHash {
		t.Fatalf("repro state changed: applied_node_id=%d node_hashes=%q/%q", schedule.AppliedNodeID, node.AppliedConfigHash, node.DesiredConfigHash)
	}
	if schedule.SiteEnabled || schedule.DNSStatus != "waiting" || siteScheduleConfigReady(schedule, node) {
		t.Fatalf("controller still reports a revoked site as applied: site_enabled=%t dns_status=%q config_ready=%t",
			schedule.SiteEnabled, schedule.DNSStatus, siteScheduleConfigReady(schedule, node))
	}
	if !fixture.app.db.controllerNodeOwnsSite(fixture.fixed.ID) {
		t.Fatal("controller admission opened before the old DNS assignment was cleaned up")
	}

	cleanupErr := errors.New("Cloudflare cleanup unavailable")
	fixture.app.processNodeSchedulerOutcome(nodeSchedulerJob{value: schedule}, cleanupErr)
	failedCleanup, err := fixture.app.db.siteNodeSchedule(fixture.fixed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failedCleanup.DNSStatus != "waiting" || failedCleanup.LastError != cleanupErr.Error() {
		t.Fatalf("failed cleanup state = dns_status %q, last_error %q", failedCleanup.DNSStatus, failedCleanup.LastError)
	}

	if err := fixture.app.reconcileOneSiteSchedule(t.Context(), failedCleanup, fixture.now); err != nil {
		t.Fatalf("finalize disabled site after cleanup: %v", err)
	}
	final, err := fixture.app.db.siteNodeSchedule(fixture.fixed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.DesiredNodeID != 0 || final.AppliedNodeID != 0 || final.DNSStatus != "disabled" || final.LastError != "" {
		t.Fatalf("finalized disabled site state = %#v", final)
	}
	if fixture.app.db.controllerNodeOwnsSite(fixture.fixed.ID) {
		t.Fatal("controller admission remained closed after the DNS assignment was cleaned up")
	}
}
