package main

import (
	"errors"
	"testing"
	"time"
)

func addOnlineSchedulerNode(t *testing.T, app *App, name string, priority int, now time.Time) (ControlNode, string) {
	t.Helper()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{
		Name: name, Address: "198.51.100.20", Priority: priority, Port: 9090,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(token, NodeReport{
		BootID: name, Sequence: 1, InterfaceName: "eth0", AgentVersion: "v1.11.15",
	}, now); err != nil {
		t.Fatal(err)
	}
	return node, token
}

func TestGlobalAutoSchedulerFailsOverDuringNodeConfigCooldown(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	preferred, _ := addOnlineSchedulerNode(t, app, "preferred-rak", 200, now)
	fallback, _ := addOnlineSchedulerNode(t, app, "fallback-9929", 100, now)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "global-egress", PublicHost: "global.example.test", IngressMode: ingressModeHost,
		TargetURL: "http://127.0.0.1:8096",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now); err != nil {
		t.Fatal(err)
	}
	snapshot, err := app.db.NodeControlSnapshot(now)
	if err != nil || snapshot.Scheduler.Mode != "auto" || snapshot.Scheduler.ActiveNodeID != preferred.ID {
		t.Fatalf("initial global node=%+v err=%v, want preferred node %d in auto mode", snapshot.Scheduler, err, preferred.ID)
	}
	if err := app.db.recordSiteNodeProbeFailure(site.ID, preferred.ID,
		errors.New("Agent has not applied the site configuration"), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	snapshot, err = app.db.NodeControlSnapshot(now.Add(2 * time.Second))
	if err != nil || snapshot.Scheduler.ActiveNodeID != fallback.ID {
		t.Fatalf("global active node=%d err=%v, want fallback %d while preferred Agent config is cooling down", snapshot.Scheduler.ActiveNodeID, err, fallback.ID)
	}
	if err := app.refreshSiteAssignments(now.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != fallback.ID {
		t.Fatalf("site desired node=%d err=%v, want fallback %d", schedule.DesiredNodeID, err, fallback.ID)
	}
}

func TestSiteSpecificProbeFailureDoesNotChangeGlobalActiveNode(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	preferred, _ := addOnlineSchedulerNode(t, app, "preferred-rak", 200, now)
	_, _ = addOnlineSchedulerNode(t, app, "fallback-9929", 100, now)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "host-specific-probe", PublicHost: "host.example.test", IngressMode: ingressModeHost,
		TargetURL: "http://127.0.0.1:8096",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := app.db.recordSiteNodeProbeFailure(site.ID, preferred.ID,
		errors.New("A entry health check failed for this host"), now); err != nil {
		t.Fatal(err)
	}

	snapshot, err := app.db.NodeControlSnapshot(now.Add(time.Second))
	if err != nil || snapshot.Scheduler.ActiveNodeID != preferred.ID {
		t.Fatalf("host-specific probe failure changed global active node to %d (err=%v), want %d", snapshot.Scheduler.ActiveNodeID, err, preferred.ID)
	}
}

func TestFixedSiteConfigFailureDoesNotChangeGlobalActiveNode(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 11, 29, 10, 30, 0, 0, time.UTC)
	preferred, _ := addOnlineSchedulerNode(t, app, "preferred-rak", 200, now)
	fallback, _ := addOnlineSchedulerNode(t, app, "fallback-9929", 100, now)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "fixed-config-failure", PublicHost: "fixed.example.test", IngressMode: ingressModeHost,
		TargetURL: "http://127.0.0.1:8096",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", preferred.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := app.db.recordSiteNodeProbeFailure(site.ID, preferred.ID,
		errors.New(nodeAgentConfigNotAppliedMessage), now); err != nil {
		t.Fatal(err)
	}

	snapshot, err := app.db.NodeControlSnapshot(now.Add(time.Second))
	if err != nil || snapshot.Scheduler.ActiveNodeID != preferred.ID || snapshot.Scheduler.ActiveNodeID == fallback.ID {
		t.Fatalf("fixed-site failure changed global active node to %d (err=%v), want preferred %d", snapshot.Scheduler.ActiveNodeID, err, preferred.ID)
	}
}

func TestRepeatedGlobalConfigFailuresBackOffAndSuccessClearsCooldown(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC)
	node, _ := addOnlineSchedulerNode(t, app, "retry-rak", 100, now)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "retry", PublicHost: "retry.example.test", IngressMode: ingressModeHost,
		TargetURL: "http://127.0.0.1:8096",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("Agent has not applied the site configuration")
	if err := app.db.recordSiteNodeProbeFailure(site.ID, node.ID, failure, now); err != nil {
		t.Fatal(err)
	}
	var firstUntil int64
	if err := app.db.db.QueryRow(`SELECT failed_until_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?`, site.ID, node.ID).Scan(&firstUntil); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(2 * time.Minute).UnixMilli(); firstUntil != want {
		t.Fatalf("first cooldown ends at %d, want %d", firstUntil, want)
	}
	secondFailureAt := time.UnixMilli(firstUntil + 1)
	if err := app.db.recordSiteNodeProbeFailure(site.ID, node.ID, failure, secondFailureAt); err != nil {
		t.Fatal(err)
	}
	var secondUntil int64
	if err := app.db.db.QueryRow(`SELECT failed_until_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?`, site.ID, node.ID).Scan(&secondUntil); err != nil {
		t.Fatal(err)
	}
	if want := secondFailureAt.Add(4 * time.Minute).UnixMilli(); secondUntil != want {
		t.Fatalf("second cooldown ends at %d, want %d", secondUntil, want)
	}
	if err := app.db.clearSiteNodeProbeFailure(site.ID, node.ID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM site_node_probe_failures WHERE site_id=? AND node_id=?`, site.ID, node.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("successful probe left %d failure rows", remaining)
	}
}

func TestSchema64AddsGlobalFailoverFailureCount(t *testing.T) {
	app := newTestApp(t)
	if _, err := app.db.db.Exec(`ALTER TABLE site_node_probe_failures DROP COLUMN failure_count`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`PRAGMA user_version=63`); err != nil {
		t.Fatal(err)
	}
	if err := app.db.migrate(); err != nil {
		t.Fatal(err)
	}
	var schema, columns int
	if err := app.db.db.QueryRow(`PRAGMA user_version`).Scan(&schema); err != nil || schema != 64 {
		t.Fatalf("schema=%d err=%v, want 64", schema, err)
	}
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('site_node_probe_failures') WHERE name='failure_count'`).Scan(&columns); err != nil || columns != 1 {
		t.Fatalf("failure_count columns=%d err=%v, want 1", columns, err)
	}
	var defaultValue string
	if err := app.db.db.QueryRow(`SELECT dflt_value FROM pragma_table_info('site_node_probe_failures') WHERE name='failure_count'`).Scan(&defaultValue); err != nil {
		t.Fatal(err)
	}
	if defaultValue != "0" {
		t.Fatalf("failure_count default=%q, want 0", defaultValue)
	}
}
