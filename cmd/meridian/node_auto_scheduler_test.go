package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAutoSchedulerSamePriorityStickinessPreventsFlapping(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	site, err := app.db.CreateSiteRecord(Site{
		Name: "sticky-site", ListenPort: freePort(t), PublicHost: "sticky.example.com",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096",
		PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
	})
	if err != nil {
		t.Fatal(err)
	}

	const quota = int64(100) << 30 // 100 GiB
	nodeA, tokenA, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Edge-A", Address: "203.0.113.10", Port: 9090, Priority: 100, TrafficQuota: quota, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	nodeB, tokenB, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Edge-B", Address: "203.0.113.11", Port: 9090, Priority: 100, TrafficQuota: quota, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentA, err := app.db.EnrollControlNode(tokenA, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentB, err := app.db.EnrollControlNode(tokenB, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 1, InterfaceName: "eth0", TXBytes: 10 << 30}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(agentB, NodeReport{BootID: "b", Sequence: 1, InterfaceName: "eth0", TXBytes: 10 << 30}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now); err != nil {
		t.Fatal(err)
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != nodeA.ID {
		t.Fatalf("initial desired=%d want %d err=%v", schedule.DesiredNodeID, nodeA.ID, err)
	}

	// Simulate A serving 5 GiB (15% vs 10%, gap = 5% < 15% hysteresis): must stay sticky on A!
	if _, err := app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 2, InterfaceName: "eth0", TXBytes: 15 << 30}, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now.Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, err = app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != nodeA.ID {
		t.Fatalf("flapped to node %d on 5%% traffic difference; want sticky on %d", schedule.DesiredNodeID, nodeA.ID)
	}
	snap, err := app.db.NodeControlSnapshot(now.Add(6 * time.Second))
	if err != nil || snap.Scheduler.ActiveNodeID != nodeA.ID {
		t.Fatalf("global ActiveNodeID flapped to %d; want sticky on %d", snap.Scheduler.ActiveNodeID, nodeA.ID)
	}

	// Once A crosses >= 15% ahead of B (26 GiB vs 10 GiB => 16% gap), switch smoothly to B.
	if _, err := app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 3, InterfaceName: "eth0", TXBytes: 26 << 30}, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now.Add(11 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, err = app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != nodeB.ID {
		t.Fatalf("after 16%% gap desired=%d, want %d", schedule.DesiredNodeID, nodeB.ID)
	}
}

func TestAutoSchedulerPrefersQuotaHeadroomOverRawTrafficUsed(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 1, 13, 0, 0, 0, time.UTC)

	nearlyFull, tokenA, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Small-95pct", Address: "203.0.113.20", Port: 9090, Priority: 100, TrafficQuota: 100 << 30, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	plentyLeft, tokenB, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Large-5pct", Address: "203.0.113.21", Port: 9090, Priority: 100, TrafficQuota: 2000 << 30, BillingMode: "outbound", ResetDay: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentA, _ := app.db.EnrollControlNode(tokenA, now)
	_, agentB, _ := app.db.EnrollControlNode(tokenB, now)
	// First report sets baseline; second report adds delta.
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 1, InterfaceName: "eth0", TXBytes: 0}, now)
	_, _ = app.db.RecordNodeReport(agentB, NodeReport{BootID: "b", Sequence: 1, InterfaceName: "eth0", TXBytes: 0}, now)
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 2, InterfaceName: "eth0", TXBytes: 95 << 30}, now.Add(time.Second))
	_, _ = app.db.RecordNodeReport(agentB, NodeReport{BootID: "b", Sequence: 2, InterfaceName: "eth0", TXBytes: 100 << 30}, now.Add(time.Second))

	snap, err := app.db.NodeControlSnapshot(now.Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Scheduler.ActiveNodeID != plentyLeft.ID {
		t.Fatalf("active=%d (nearlyFull=%d, plentyLeft=%d); must prefer 5%% utilized 2TiB node over 95%% utilized 100GiB node",
			snap.Scheduler.ActiveNodeID, nearlyFull.ID, plentyLeft.ID)
	}

	// Adding an unlimited same-priority node with 500 GiB used must beat finite-quota nodes.
	unlimited, tokenC, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Unlimited", Address: "203.0.113.22", Port: 9090, Priority: 100, TrafficQuota: 0, BillingMode: "outbound", ResetDay: 1,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, agentC, _ := app.db.EnrollControlNode(tokenC, now.Add(3*time.Second))
	_, _ = app.db.RecordNodeReport(agentC, NodeReport{BootID: "c", Sequence: 1, InterfaceName: "eth0", TXBytes: 0}, now.Add(3*time.Second))
	_, _ = app.db.RecordNodeReport(agentC, NodeReport{BootID: "c", Sequence: 2, InterfaceName: "eth0", TXBytes: 500 << 30}, now.Add(4*time.Second))

	snap, err = app.db.NodeControlSnapshot(now.Add(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Scheduler.ActiveNodeID != unlimited.ID {
		t.Fatalf("active=%d, want unlimited node %d", snap.Scheduler.ActiveNodeID, unlimited.ID)
	}
}

func TestAutoSchedulerSkipsUnpublishableAddressNodeWhenHealthyNodeExists(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)

	site, err := app.db.CreateSiteRecord(Site{
		Name: "addr-site", ListenPort: freePort(t), PublicHost: "addr.example.com",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096",
		PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Higher-priority node has NO publishable public IP yet (e.g. v6-only without IPv6).
	noAddr, tokenNoAddr, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "NoAddr-High", Address: "", DNSPublish: "v6", Port: 9090, Priority: 200,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	ready, tokenReady, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Ready-Low", Address: "203.0.113.30", Port: 9090, Priority: 100,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentNoAddr, _ := app.db.EnrollControlNode(tokenNoAddr, now)
	_, agentReady, _ := app.db.EnrollControlNode(tokenReady, now)
	_, _ = app.db.RecordNodeReport(agentNoAddr, NodeReport{BootID: "na", Sequence: 1, InterfaceName: "eth0"}, now)
	_, _ = app.db.RecordNodeReport(agentReady, NodeReport{BootID: "ok", Sequence: 1, InterfaceName: "eth0"}, now)

	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now); err != nil {
		t.Fatal(err)
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != ready.ID {
		t.Fatalf("desired=%d, want ready node %d (must not pick unpublishable %d)", schedule.DesiredNodeID, ready.ID, noAddr.ID)
	}
	snap, err := app.db.NodeControlSnapshot(now)
	if err != nil || snap.Scheduler.ActiveNodeID != ready.ID {
		t.Fatalf("ActiveNodeID=%d, want ready node %d", snap.Scheduler.ActiveNodeID, ready.ID)
	}

	// Once the higher-priority node gains a valid public IPv6 address, it takes over.
	if _, err := app.db.UpdateControlNode(noAddr.ID, NodeCreateInput{
		Name: noAddr.Name, AddressV6: "2001:db8::10", DNSPublish: "v6", Port: 9090, Priority: 200, BillingMode: "outbound", ResetDay: 1,
	}, true, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, err = app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != noAddr.ID {
		t.Fatalf("after public address added desired=%d, want %d", schedule.DesiredNodeID, noAddr.ID)
	}
}

func TestAutoSchedulerImmediateFailoverOnApplyErrorAndExponentialProbeCooldown(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 1, 15, 0, 0, 0, time.UTC)

	site, err := app.db.CreateSiteRecord(Site{
		Name: "failover-site", ListenPort: freePort(t), PublicHost: "failover.example.com",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096",
		PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
	})
	if err != nil {
		t.Fatal(err)
	}
	primary, tokenPrimary, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Primary", Address: "203.0.113.40", Port: 9090, Priority: 200,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	backup, tokenBackup, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Backup", Address: "203.0.113.41", Port: 9090, Priority: 100,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, agentPrimary, _ := app.db.EnrollControlNode(tokenPrimary, now)
	_, agentBackup, _ := app.db.EnrollControlNode(tokenBackup, now)
	_, _ = app.db.RecordNodeReport(agentPrimary, NodeReport{BootID: "p", Sequence: 1, InterfaceName: "eth0", ApplyError: "bind failed"}, now)
	_, _ = app.db.RecordNodeReport(agentBackup, NodeReport{BootID: "b", Sequence: 1, InterfaceName: "eth0"}, now)

	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	// Primary reports ApplyError: auto-scheduler must immediately pick healthy backup without waiting 90s.
	if err := app.refreshSiteAssignments(now); err != nil {
		t.Fatal(err)
	}
	schedule, err := app.db.siteNodeSchedule(site.ID)
	if err != nil || schedule.DesiredNodeID != backup.ID {
		t.Fatalf("with primary ApplyError desired=%d, want backup %d", schedule.DesiredNodeID, backup.ID)
	}

	// Verify reconcileOneSiteSchedule classifies AgentApplyError as readinessApply (immediate cooldown).
	_, _ = app.db.db.Exec("UPDATE site_node_schedules SET desired_node_id=? WHERE site_id=?", primary.ID, site.ID)
	forced, _ := app.db.siteNodeSchedule(site.ID)
	recErr := app.reconcileOneSiteSchedule(context.Background(), forced, now)
	var readiness *nodeReadinessError
	if !errors.As(recErr, &readiness) || readiness.Kind != readinessApply {
		t.Fatalf("reconcile error=%v, want readinessApply", recErr)
	}

	// Verify exponential backoff steps: 2m -> 5m -> 15m -> 30m -> 30m, and reset after clear.
	_, _ = app.db.RecordNodeReport(agentPrimary, NodeReport{BootID: "p", Sequence: 2, InterfaceName: "eth0"}, now.Add(time.Second))
	t0 := now.Add(2 * time.Second)
	wantSteps := []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	cur := t0
	seq := int64(3)
	for i, want := range wantSteps {
		if _, err := app.db.RecordNodeReport(agentPrimary, NodeReport{BootID: "p", Sequence: seq, InterfaceName: "eth0"}, cur); err != nil {
			t.Fatal(err)
		}
		if _, err := app.db.RecordNodeReport(agentBackup, NodeReport{BootID: "b", Sequence: seq, InterfaceName: "eth0"}, cur); err != nil {
			t.Fatal(err)
		}
		seq++
		if err := app.db.recordSiteNodeProbeFailure(site.ID, primary.ID, errors.New("dial timeout"), cur); err != nil {
			t.Fatal(err)
		}
		var untilMS, updatedMS int64
		if err := app.db.db.QueryRow("SELECT failed_until_ms, updated_at_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?", site.ID, primary.ID).Scan(&untilMS, &updatedMS); err != nil {
			t.Fatal(err)
		}
		got := time.Duration(untilMS-updatedMS) * time.Millisecond
		if got != want {
			t.Fatalf("failure #%d cooldown=%v, want %v", i+1, got, want)
		}
		// While primary is cooled down on all global sites, global ActiveNodeID must report backup.
		snap, err := app.db.NodeControlSnapshot(cur.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if snap.Scheduler.ActiveNodeID != backup.ID {
			t.Fatalf("during primary cooldown ActiveNodeID=%d, want backup %d", snap.Scheduler.ActiveNodeID, backup.ID)
		}
		cur = time.UnixMilli(untilMS).Add(time.Second)
	}

	if err := app.db.clearSiteNodeProbeFailure(site.ID, primary.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.db.recordSiteNodeProbeFailure(site.ID, primary.ID, errors.New("new failure"), cur); err != nil {
		t.Fatal(err)
	}
	var untilMS, updatedMS int64
	if err := app.db.db.QueryRow("SELECT failed_until_ms, updated_at_ms FROM site_node_probe_failures WHERE site_id=? AND node_id=?", site.ID, primary.ID).Scan(&untilMS, &updatedMS); err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(untilMS-updatedMS) * time.Millisecond; got != 2*time.Minute {
		t.Fatalf("after clear cooldown=%v, want reset to 2m", got)
	}
}

func TestAutoSchedulerApplyErrorRecordsCooldownToPreventEmptyRouteOscillation(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)

	site, err := app.db.CreateSiteRecord(Site{
		Name: "osc-site", ListenPort: freePort(t), PublicHost: "osc.example.com",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096",
		PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, tokenA, _ := app.db.CreateControlNode(NodeCreateInput{Name: "High-Broken", Address: "203.0.113.60", Port: 9090, Priority: 200}, now)
	nodeB, tokenB, _ := app.db.CreateControlNode(NodeCreateInput{Name: "Low-Healthy", Address: "203.0.113.61", Port: 9090, Priority: 100}, now)
	_, agentA, _ := app.db.EnrollControlNode(tokenA, now)
	_, agentB, _ := app.db.EnrollControlNode(tokenB, now)
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 1, InterfaceName: "eth0"}, now)
	_, _ = app.db.RecordNodeReport(agentB, NodeReport{BootID: "b", Sequence: 1, InterfaceName: "eth0"}, now)
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "global", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := app.refreshSiteAssignments(now); err != nil {
		t.Fatal(err)
	}
	// Node A initially assigned. Now Node A reports ApplyError.
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 2, InterfaceName: "eth0", ApplyError: "bind :9090 in use"}, now.Add(2*time.Second))
	if err := app.refreshSiteAssignments(now.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, _ := app.db.siteNodeSchedule(site.ID)
	if schedule.DesiredNodeID != nodeB.ID {
		t.Fatalf("expected failover to B (%d), got %d", nodeB.ID, schedule.DesiredNodeID)
	}
	// Node A now applies empty routes and clears ApplyError.
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 3, InterfaceName: "eth0", AppliedConfigHash: "empty-ok"}, now.Add(6*time.Second))
	// Next 15s tick must KEEP site on B because (site, A) is in cooldown!
	if err := app.refreshSiteAssignments(now.Add(18 * time.Second)); err != nil {
		t.Fatal(err)
	}
	schedule, _ = app.db.siteNodeSchedule(site.ID)
	if schedule.DesiredNodeID != nodeB.ID {
		t.Fatalf("site oscillated back to A (%d) after empty-route error clear; want sticky on B (%d)", schedule.DesiredNodeID, nodeB.ID)
	}
}

func TestEdgeConfigAckRefreshThrottlesBackoffAndRejectedConfig(t *testing.T) {
	base := time.Date(2026, 9, 2, 11, 0, 0, 0, time.UTC)
	var lastAckAt time.Time
	pending := &AgentRuntimeConfig{ConfigHash: "hash-bad"}

	// Same failing hash while in apply backoff -> do not refetch or spin!
	fetch, immediate := edgeShouldApplyConfigAckRefresh(edgeReportAck{ConfigChanged: true, ConfigHash: "hash-bad"}, pending, base, base.Add(10*time.Second), &lastAckAt, 5*time.Second)
	if fetch || immediate {
		t.Fatalf("expected throttled during same-hash backoff, got fetch=%t immediate=%t", fetch, immediate)
	}
	// Different hash from Controller while in backoff -> allow immediate fetch!
	fetch, immediate = edgeShouldApplyConfigAckRefresh(edgeReportAck{ConfigChanged: true, ConfigHash: "hash-fixed"}, pending, base, base.Add(10*time.Second), &lastAckAt, 5*time.Second)
	if !fetch || !immediate {
		t.Fatalf("expected immediate fetch for replacement hash, got fetch=%t immediate=%t", fetch, immediate)
	}
	// Back-to-back config_changed within 5s (e.g. rejected envelope) -> throttled!
	fetch, immediate = edgeShouldApplyConfigAckRefresh(edgeReportAck{ConfigChanged: true, ConfigHash: "hash-fixed"}, nil, base.Add(500*time.Millisecond), time.Time{}, &lastAckAt, 5*time.Second)
	if fetch || immediate {
		t.Fatalf("expected immediate spin to be throttled within cooldown, got fetch=%t immediate=%t", fetch, immediate)
	}
	// After 5s cooldown -> allowed again.
	fetch, immediate = edgeShouldApplyConfigAckRefresh(edgeReportAck{ConfigChanged: true, ConfigHash: "hash-fixed"}, nil, base.Add(6*time.Second), time.Time{}, &lastAckAt, 5*time.Second)
	if !fetch || !immediate {
		t.Fatalf("expected fetch allowed after cooldown, got fetch=%t immediate=%t", fetch, immediate)
	}
}

func TestReenrollResetsSessionLeaseErrorsAndPreservesManualIPv4(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

	node, token1, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Manual-NAT", Address: "", AddressV4: "203.0.113.70", Port: 9090, Priority: 100,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Enroll from a different NAT egress IP; manual AddressV4 & address_source='manual' must survive!
	enrolled, agent1, err := app.db.EnrollControlNodeFromSource(token1, now.Add(time.Second), "198.51.100.77")
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.AddressV4 != "203.0.113.70" || enrolled.AddressSource != nodeAddressSourceManual {
		t.Fatalf("manual IPv4 corrupted on enroll: v4=%q source=%q", enrolled.AddressV4, enrolled.AddressSource)
	}
	// Simulate stale lease, epoch, applied hash, and errors before re-enroll.
	_, _ = app.db.RecordNodeReport(agent1, NodeReport{
		BootID: "old-boot", SessionEpoch: 9999999999, Sequence: 1, InterfaceName: "eth0",
		AppliedConfigHash: "old-hash", ApplyError: "old err", ListenerError: "old listen err",
	}, now.Add(2*time.Second))
	_, _ = app.db.db.Exec(`UPDATE control_nodes SET active_agent_session_id='old-sess',agent_session_epoch=9999999999,agent_lease_id='old-lease',agent_lease_expires_at_ms=?,config_dirty=0 WHERE id=?`, now.Add(time.Hour).UnixMilli(), node.ID)

	_, token2, err := app.db.RefreshNodeEnrollment(node.ID, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	reenrolled, _, err := app.db.EnrollControlNodeFromSource(token2, now.Add(4*time.Second), "198.51.100.88")
	if err != nil {
		t.Fatal(err)
	}
	if !reenrolled.ConfigDirty || reenrolled.AppliedConfigHash != "" || reenrolled.AgentApplyError != "" || reenrolled.AgentListenerError != "" {
		t.Fatalf("stale runtime/error state survived re-enroll: %+v", reenrolled)
	}
	if reenrolled.agentSessionEpoch != 0 || reenrolled.activeAgentSessionID != "" || reenrolled.agentLeaseID != "" {
		t.Fatalf("stale session/lease survived re-enroll: epoch=%d sess=%q lease=%q", reenrolled.agentSessionEpoch, reenrolled.activeAgentSessionID, reenrolled.agentLeaseID)
	}
	if reenrolled.AddressV4 != "203.0.113.70" || reenrolled.AddressSource != nodeAddressSourceManual {
		t.Fatalf("manual IPv4 corrupted on re-enroll: v4=%q source=%q", reenrolled.AddressV4, reenrolled.AddressSource)
	}
}

func TestBillingCycleResetClearsManualTrafficOffset(t *testing.T) {
	app := newTestApp(t)
	jan := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	node, _, err := app.db.CreateControlNode(NodeCreateInput{
		Name: "Monthly", Address: "203.0.113.80", Port: 9090, TrafficQuota: 500 << 30,
		BillingMode: "outbound", ResetDay: 1,
	}, jan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpdateControlNode(node.ID, NodeCreateInput{
		Name: "Monthly", Address: "203.0.113.80", Port: 9090, TrafficQuota: 500 << 30,
		BillingMode: "outbound", ResetDay: 1, TrafficManualOffsetBytes: 500 << 30,
	}, true, jan.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	before, _ := app.db.controlNodeByID(node.ID, jan)
	if !before.Depleted {
		t.Fatalf("expected node depleted in January with 500GiB manual offset")
	}
	feb := time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC)
	if err := app.db.resetDueNodeCycles(feb); err != nil {
		t.Fatal(err)
	}
	after, _ := app.db.controlNodeByID(node.ID, feb)
	if after.TrafficManualOffset != 0 || after.TrafficUsed != 0 || after.Depleted {
		t.Fatalf("cycle reset did not clear manual offset: offset=%d used=%d depleted=%t", after.TrafficManualOffset, after.TrafficUsed, after.Depleted)
	}
}

func TestDelayedFullReportDoesNotOverwriteNewerConfigOrErrors(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 2, 13, 0, 0, 0, time.UTC)
	node, token, _ := app.db.CreateControlNode(NodeCreateInput{Name: "Reorder", Address: "203.0.113.81", Port: 9090}, now)
	_, agentToken, _ := app.db.EnrollControlNode(token, now)

	// Commit newer seq 2 healthy report.
	_, err := app.db.RecordNodeReport(agentToken, NodeReport{
		BootID: "b1", ReportSessionID: "sess-1", Sequence: 2, InterfaceName: "eth0",
		AppliedConfigHash: "good-hash", AppliedConfigRevision: 5,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Delayed seq 1 report arrives carrying old ListenerError & ApplyError.
	_, err = app.db.RecordNodeReport(agentToken, NodeReport{
		BootID: "b1", ReportSessionID: "sess-1", Sequence: 1, InterfaceName: "eth0",
		AppliedConfigHash: "stale-hash", AppliedConfigRevision: 4,
		ApplyError: "stale apply err", ListenerError: "stale listen err",
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := app.db.controlNodeByID(node.ID, now.Add(2*time.Second))
	if got.AppliedConfigHash != "good-hash" || got.AgentApplyError != "" || got.AgentListenerError != "" {
		t.Fatalf("delayed report regressed newer state: hash=%q applyErr=%q listenErr=%q", got.AppliedConfigHash, got.AgentApplyError, got.AgentListenerError)
	}
}

func TestDeleteManualNodeRevertsSchedulerToAutoAndPreservesOtherManualNode(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 2, 14, 0, 0, 0, time.UTC)
	nodeA, tokenA, _ := app.db.CreateControlNode(NodeCreateInput{Name: "A", Address: "203.0.113.82", Port: 9090, Priority: 100}, now)
	nodeB, tokenB, _ := app.db.CreateControlNode(NodeCreateInput{Name: "B", Address: "203.0.113.83", Port: 9090, Priority: 100}, now)
	_, agentA, _ := app.db.EnrollControlNode(tokenA, now)
	_, agentB, _ := app.db.EnrollControlNode(tokenB, now)
	_, _ = app.db.RecordNodeReport(agentA, NodeReport{BootID: "a", Sequence: 1, InterfaceName: "eth0"}, now)
	_, _ = app.db.RecordNodeReport(agentB, NodeReport{BootID: "b", Sequence: 1, InterfaceName: "eth0"}, now)

	if _, err := app.db.UpdateNodeScheduler("manual", nodeA.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := app.db.DeleteControlNode(nodeA.ID); err != nil {
		t.Fatal(err)
	}
	snap, err := app.db.NodeControlSnapshot(now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Scheduler.Mode != "auto" || snap.Scheduler.ManualNodeID != 0 || snap.Scheduler.ActiveNodeID != nodeB.ID {
		t.Fatalf("deleting manual node left broken scheduler: %+v", snap.Scheduler)
	}
}

func TestDisabledScheduleWithAppliedNodeRemainsAuthorizedDuringDNSCleanup(t *testing.T) {
	app := newTestApp(t)
	now := time.Date(2026, 9, 2, 15, 0, 0, 0, time.UTC)
	site, _ := app.db.CreateSiteRecord(Site{
		Name: "cleanup-auth", ListenPort: freePort(t), PublicHost: "cleanup-auth.example.com",
		IngressMode: ingressModeHost, TargetURL: "http://127.0.0.1:8096",
		PlaybackMode: "direct", StreamHosts: "[]", UAMode: "passthrough",
	})
	node, token, _ := app.db.CreateControlNode(NodeCreateInput{Name: "Serving", Address: "203.0.113.84", Port: 9090}, now)
	_, _, _ = app.db.EnrollControlNode(token, now)
	_, _ = app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now)
	_, _ = app.db.db.Exec(`UPDATE site_node_schedules SET enabled=0,applied_node_id=?,dns_status='waiting' WHERE site_id=?`, node.ID, site.ID)

	tx, err := app.db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	allowed, err := authorizedNodeSitesTx(tx, node.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := allowed[site.ID]; !ok {
		t.Fatalf("serving applied_node_id lost authorization while DNS cleanup is still pending")
	}
}

func TestPrepareNodeDeletionOfNonAppliedCandidatePreservesHealthyAppliedNode(t *testing.T) {
	f := newSchedulerDNSFixture(t, false)
	candidate, _, err := f.app.db.CreateControlNode(NodeCreateInput{Name: "BrokenCandidate", Address: "203.0.113.99", Port: 443}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	// Site is live on f.node (applied_node_id=f.node.ID), while desired_node_id=candidate.ID.
	if _, err := f.app.db.db.Exec(`UPDATE site_node_schedules SET desired_node_id=?,fixed_node_id=?,mode='fixed' WHERE site_id=?`, candidate.ID, candidate.ID, f.site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.MarkNodeDeletionPending(candidate.ID, f.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.app.prepareNodeDeletion(context.Background(), candidate.ID); err != nil {
		t.Fatalf("prepareNodeDeletion(candidate): %v", err)
	}
	current, err := f.app.db.siteNodeSchedule(f.site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Enabled || current.AppliedNodeID != f.node.ID || current.DesiredNodeID != f.node.ID || current.cfRecordID == "" {
		t.Fatalf("deleting non-applied candidate damaged healthy applied node: %+v", current)
	}
	if f.deletes.Load() != 0 {
		t.Fatalf("deleting non-applied candidate deleted live Cloudflare DNS (deletes=%d)", f.deletes.Load())
	}
	var healthyRevoked int
	_ = f.app.db.db.QueryRow(`SELECT COUNT(*) FROM agent_route_revocations WHERE node_id=? AND site_id=?`, f.node.ID, f.site.ID).Scan(&healthyRevoked)
	if healthyRevoked != 0 {
		t.Fatalf("deleting non-applied candidate force-stopped healthy applied node")
	}
}
