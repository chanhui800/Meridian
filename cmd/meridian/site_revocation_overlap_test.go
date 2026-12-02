package main

import (
	"testing"
	"time"
)

func TestForceStopSiteIDsOmitsAcknowledgedRevocations(t *testing.T) {
	fixture := newPathTargetNodeFixture(t, pathTargetNodeTestVersion)
	now := time.Now().UnixMilli()

	// A stale, already-acknowledged revocation must not be re-sent as a
	// force-stop command once the site is back in rotation.
	if _, err := fixture.app.db.db.Exec(
		"INSERT INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms,acked_at_ms,finalization_expires_at_ms) VALUES(?,?,?,?,?,?)",
		fixture.node.ID, fixture.fixed.ID, fixture.fixed.PublicHost, now, now, now+60000,
	); err != nil {
		t.Fatal(err)
	}
	// An unacknowledged revocation must still be delivered as a force-stop.
	if _, err := fixture.app.db.db.Exec(
		"INSERT INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms) VALUES(?,?,?,?)",
		fixture.node.ID, fixture.generic.ID, fixture.generic.PublicHost, now,
	); err != nil {
		t.Fatal(err)
	}

	config := fixture.httpConfig(t, pathTargetNodeTestVersion)
	forceStop := make(map[int64]struct{}, len(config.ForceStopSiteIDs))
	for _, siteID := range config.ForceStopSiteIDs {
		forceStop[siteID] = struct{}{}
	}
	if _, ok := forceStop[fixture.fixed.ID]; ok {
		t.Fatalf("acknowledged revocation for site %d was re-sent as force-stop", fixture.fixed.ID)
	}
	if _, ok := forceStop[fixture.generic.ID]; !ok {
		t.Fatalf("unacknowledged revocation for site %d was omitted from force-stop", fixture.generic.ID)
	}
}

func TestReenablingSiteScheduleClearsStaleRevocation(t *testing.T) {
	app := newTestApp(t)
	now := time.Now().UTC()
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "reenable-node", Address: "203.0.113.222"}, now)
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "reenable-site",
		PublicHost:  "reenable.example.test",
		IngressMode: ingressModeHost,
		TargetURL:   "http://127.0.0.1:18081",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatal(err)
	}
	// Simulate the disabled-generation cleanup leaving a stale tombstone behind.
	if _, err := app.db.db.Exec(
		"INSERT INTO agent_route_revocations(node_id,site_id,public_host,created_at_ms,acked_at_ms,finalization_expires_at_ms) VALUES(?,?,?,?,?,?)",
		node.ID, site.ID, site.PublicHost, now.UnixMilli(), now.UnixMilli(), now.Add(time.Hour).UnixMilli(),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, false, "fixed", node.ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var revocations int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM agent_route_revocations WHERE site_id=?", site.ID).Scan(&revocations); err != nil {
		t.Fatal(err)
	}
	if revocations != 0 {
		t.Fatalf("stale revocation survived re-enable: %d", revocations)
	}
}

func TestEditingDisabledSiteSchedulePreservesPendingForceStop(t *testing.T) {
	app := newTestApp(t)
	now := time.Now().UTC()
	first, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "disabled-first", Address: "203.0.113.201"}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "disabled-second", Address: "203.0.113.202"}, now)
	if err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{
		Name: "disabled-schedule", PublicHost: "disabled-schedule.example.test",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:18080",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", first.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := app.db.SetSiteEnabled(site.ID, false); err != nil {
		t.Fatal(err)
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.finalizeDisabledSiteNodeRuntime(schedule, now); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM agent_route_revocations WHERE site_id=? AND acked_at_ms<=0", site.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before == 0 {
		t.Fatal("fixture has no pending force-stop")
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", second.ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var after int
	if err := app.db.db.QueryRow("SELECT COUNT(*) FROM agent_route_revocations WHERE site_id=? AND acked_at_ms<=0", site.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("editing disabled site schedule lost pending force-stop: before=%d after=%d", before, after)
	}
}
