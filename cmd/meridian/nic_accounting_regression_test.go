package main

import (
	"database/sql"
	"math"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestBillingModeMigrationKeepsDeletedNodeIDsReserved(t *testing.T) {
	for _, deleted := range []string{"highest", "all"} {
		t.Run(deleted, func(t *testing.T) {
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := t.Context()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, `CREATE TABLE control_nodes (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				billing_mode TEXT NOT NULL CHECK(billing_mode IN ('outbound','bidirectional')));
				INSERT INTO control_nodes(billing_mode) VALUES('outbound'),('bidirectional');
				DELETE FROM control_nodes WHERE id=2;`); err != nil {
				t.Fatal(err)
			}
			if deleted == "all" {
				if _, err := conn.ExecContext(ctx, `DELETE FROM control_nodes`); err != nil {
					t.Fatal(err)
				}
			}
			if err := upgradeControlNodesBillingModeConstraint(ctx, conn); err != nil {
				t.Fatal(err)
			}
			result, err := conn.ExecContext(ctx, `INSERT INTO control_nodes(billing_mode) VALUES('inbound')`)
			if err != nil {
				t.Fatal(err)
			}
			if id, err := result.LastInsertId(); err != nil || id <= 2 {
				t.Fatalf("node ID %d reused after %s deleted: %v", id, deleted, err)
			}
		})
	}
}

func TestHostNICSampleOrderingAndCounterResets(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	at := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	write := func(sec, rx, sent int64, epoch string) {
		t.Helper()
		if err := db.RecordHostNICSample(hostNICSample{InterfaceName: "eth0", CounterEpoch: epoch, RXBytes: rx, TXBytes: sent}, at.Add(time.Duration(sec)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for _, sec := range []int64{0, 2, 1, 3} {
		write(sec, 10, 100*(sec+1), "boot:eth0")
	}
	state, err := db.GetHostTrafficState(at.Add(4 * time.Second))
	if err != nil || state.PeriodTXBytes != 300 || state.LifetimeTXBytes != 300 {
		t.Fatalf("late sample changed the baseline: period=%d lifetime=%d err=%v", state.PeriodTXBytes, state.LifetimeTXBytes, err)
	}
	// A real one-direction counter reset counts the other direction, then
	// starts a new baseline. A reboot resets both baselines independently.
	write(4, 20, 2, "boot:eth0")
	write(5, 40, 7, "boot:eth0")
	write(6, 5000, 8000, "reboot:eth0")
	write(7, 5010, 8005, "reboot:eth0")
	state, err = db.GetHostTrafficState(at.Add(8 * time.Second))
	if err != nil || state.PeriodRXBytes != 40 || state.PeriodTXBytes != 310 {
		t.Fatalf("counter reset: rx=%d tx=%d err=%v", state.PeriodRXBytes, state.PeriodTXBytes, err)
	}
}

func TestUnavailableBillingSelectionKeepsHeartbeatWithoutCharging(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	at := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	if _, err := db.db.Exec(`UPDATE host_traffic_state SET billing_interfaces='eth1',billing_mode='outbound',traffic_quota=100 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	_, enrollment, err := db.CreateControlNode(NodeCreateInput{Name: "selected", BillingInterfaces: []string{"eth1"}, BillingMode: "outbound", TrafficQuota: 100}, at)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := db.EnrollControlNode(enrollment, at)
	if err != nil {
		t.Fatal(err)
	}
	for index, input := range []struct {
		name          string
		sent, charged int64
	}{
		{"eth1", 100, 0}, {"eth1", 110, 10}, {"eth0", 500, 10}, {"eth0", 620, 10},
		{nicUnavailable, 0, 10}, {"eth1", 950, 10}, {"eth1", 980, 40},
	} {
		now := at.Add(time.Duration(index) * 5 * time.Second)
		sample := hostNICSample{InterfaceName: input.name, CounterEpoch: "boot:" + input.name, TXBytes: input.sent}
		if err := db.RecordHostNICSample(sample, now); err != nil {
			t.Fatal(err)
		}
		host, err := db.GetHostTrafficState(now)
		if err != nil {
			t.Fatal(err)
		}
		node, err := db.RecordNodeReport(token, NodeReport{BootID: "process", Sequence: int64(index + 1),
			InterfaceName: input.name, CounterEpoch: sample.CounterEpoch, TXBytes: input.sent}, now)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != "online" || node.LastSeenAtMS != now.UnixMilli() || host.LastSeenAtMS != now.UnixMilli() ||
			node.Depleted || host.Depleted || node.TrafficUsed != input.charged || host.TrafficUsed != input.charged {
			t.Fatalf("sample %d: heartbeat=%s host=%d node=%d want=%d", index, node.Status, host.TrafficUsed, node.TrafficUsed, input.charged)
		}
		if input.name != "eth1" && (host.InterfaceName != nicUnavailable || node.InterfaceName != nicUnavailable) {
			t.Fatalf("sample %d: unavailable selection was not reported", index)
		}
	}
}

func TestHostAndAgentNICHistoryProrateOutageAcrossReset(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	settings := db.currentSystemSettings()
	settings.ScheduleTimezone = 0
	if err := db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 10, 31, 20, 0, 0, 0, time.UTC)
	end := start.Add(241 * time.Minute)
	boundary := end.Add(-time.Minute)
	node, enrollment, err := db.CreateControlNode(NodeCreateInput{Name: "cross-cycle", BillingMode: "outbound", ResetDay: 1}, start)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := db.EnrollControlNode(enrollment, start)
	if err != nil {
		t.Fatal(err)
	}
	for index, when := range []time.Time{start, end} {
		sample := hostNICSample{InterfaceName: "eth0", CounterEpoch: "boot:eth0", RXBytes: 5 + 241001*int64(index), TXBytes: 800000 + 241000*int64(index)}
		if err := db.RecordHostNICSample(sample, when); err != nil {
			t.Fatal(err)
		}
		node, err = db.RecordNodeReport(token, NodeReport{BootID: "boot", Sequence: int64(index + 1),
			InterfaceName: sample.InterfaceName, CounterEpoch: sample.CounterEpoch, RXBytes: sample.RXBytes, TXBytes: sample.TXBytes}, when)
		if err != nil {
			t.Fatal(err)
		}
	}
	host, err := db.GetHostTrafficState(end)
	if err != nil || host.PeriodTXBytes != 1000 || node.PeriodTXBytes != 1000 || host.LifetimeTXBytes != 241000 || node.LifetimeTXBytes != 241000 {
		t.Fatalf("host period/lifetime=%d/%d node=%d/%d err=%v", host.PeriodTXBytes, host.LifetimeTXBytes, node.PeriodTXBytes, node.LifetimeTXBytes, err)
	}
	query := func(from, to time.Time) map[int64]nicTrafficBucket {
		t.Helper()
		_, totals, err := db.QueryNICTrafficBucketsByMode("all", from.UnixMilli(), to.UnixMilli(), 60, nil)
		if err != nil {
			t.Fatal(err)
		}
		return totals
	}
	previous, current := query(start, boundary), query(boundary, end.Add(time.Minute))
	for _, id := range []int64{0, node.ID} {
		if previous[id].TXBytes != 240000 || current[id].TXBytes != 1000 || previous[id].RXBytes != 240001 || current[id].RXBytes != 1000 {
			t.Fatalf("node %d: previous=%+v current=%+v", id, previous[id], current[id])
		}
	}
	var stored int
	if err := db.db.QueryRow(`SELECT (SELECT COUNT(*) FROM node_nic_traffic_logs)+(SELECT COUNT(*) FROM node_nic_traffic_spans)`).Scan(&stored); err != nil || stored != 2 {
		t.Fatalf("long gap expanded to %d stored rows, want one per machine: %v", stored, err)
	}
	if half := prorateCrossCycleBytes(math.MaxInt64, 1, 2, 3); half != math.MaxInt64/2 {
		t.Fatalf("saturated half=%d; integer cut lost precision", half)
	}
}

func TestShortNICSampleStraddlingMinuteKeepsIntegerRemainder(t *testing.T) {
	db := openWatchHistoryTestDB(t)
	cut := time.Date(2026, 12, 15, 12, 1, 0, 0, time.UTC)
	for i, when := range []time.Time{cut.Add(-4 * time.Second), cut.Add(time.Second)} {
		if err := db.RecordHostNICSample(hostNICSample{InterfaceName: "sample", CounterEpoch: "boot:sample", TXBytes: int64(i) * 101}, when); err != nil {
			t.Fatal(err)
		}
	}
	first := cut.Add(-time.Minute).UnixMilli()
	buckets, err := db.QueryNICTrafficBuckets("host", first, cut.Add(time.Minute).UnixMilli(), 60)
	if err != nil || buckets[first].TXBytes != 81 || buckets[cut.UnixMilli()].TXBytes != 20 {
		t.Fatalf("minute split=%+v, want 81/20, err=%v", buckets, err)
	}
}

func TestRetiredNodeTransfersStayOutOfHostAttribution(t *testing.T) {
	f := newDeletedNodeTrafficFixture(t, "outbound", 1)
	db := f.app.db
	if _, err := db.db.Exec(`UPDATE host_traffic_state SET billing_mode='outbound', period_tx_bytes=1000 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	checkHost := func(want int64) {
		t.Helper()
		buckets, err := db.QueryNICMeridianProxyBuckets("host", f.base.UnixMilli(), f.base.Add(3*time.Minute).UnixMilli(), 60, map[int64]string{0: "outbound"})
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, b := range buckets {
			total += b.BillableBytes
		}
		state, err := db.GetHostTrafficState(f.base.Add(2 * time.Minute))
		if err != nil || total != want || state.MeridianTrafficBytes != want {
			t.Fatalf("host history=%d, period attribution=%d, want=%d err=%v", total, state.MeridianTrafficBytes, want, err)
		}
	}
	checkHost(29)
	for _, node := range f.nodes {
		if got := f.delete(t, node.ID); got != http.StatusOK {
			t.Fatalf("delete status=%d", got)
		}
		if err := db.ForceDeletePendingNode(node.ID); err != nil {
			t.Fatal(err)
		}
		f.assertTraffic(t)
		checkHost(29)
	}
	// Local writes can continue in the same minute after either transfer.
	if err := db.addTrafficWithRequestsAt(f.sites[0].ID, 2, 8, 1, f.base.Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	checkHost(39)
}

func TestMachineAttributionResetsWithNICAndSurvivesLogRetention(t *testing.T) {
	f := newTelemetryFixture(t)
	db := f.app.db
	at := f.now
	if err := db.addTrafficWithRequestsAt(f.site.ID, 0, 500, 1, at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateHostTrafficSettings(HostTrafficUpdateInput{ResetDay: 0, BillingMode: "outbound"}, at); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.RecordHostNICSample(hostNICSample{InterfaceName: "eth0", CounterEpoch: "test:eth0", TXBytes: 1000 + 250*int64(i)}, at.Add(time.Duration(i+1)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	state, err := db.GetHostTrafficState(at.Add(3 * time.Second))
	if err != nil || state.MeridianTrafficBytes != 0 || state.TrafficUsed != 250 {
		t.Fatalf("host after cumulative switch: used=%d proxy=%d err=%v", state.TrafficUsed, state.MeridianTrafficBytes, err)
	}
	if err := db.addTrafficWithRequestsAt(f.site.ID, 5, 35, 1, at.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	// The same minute may straddle the switch. Count only newly accepted
	// payload deltas, even when that minute is later pruned.
	if _, err := db.db.Exec(`UPDATE control_nodes SET reset_day=1,period_proxy_rx=500,period_proxy_tx=500 WHERE id=?`, f.node.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateControlNode(f.node.ID, NodeCreateInput{Name: f.node.Name, Address: f.node.Address, Port: f.node.Port, ResetDay: 0, BillingMode: "outbound"}, true, at); err != nil {
		t.Fatal(err)
	}
	report := NodeReport{BootID: "billing-boot", CounterEpoch: "boot:eth0", Sequence: 1, InterfaceName: "eth0", TXBytes: 1000}
	if _, err := db.RecordNodeReport(f.token, report, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	report.Sequence, report.TXBytes = 2, 1250
	report.SiteStats = []NodeSiteStat{{SiteID: f.site.ID, Host: f.site.PublicHost, CounterEpoch: 1, BytesIn: 2, BytesOut: 10, CumulativeBytesIn: 2, CumulativeBytesOut: 10, RequestCount: 1}}
	if _, err := db.RecordNodeReport(f.token, report, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := db.pruneTrafficLogs(at.Add(trafficLogRetention + time.Hour)); err != nil {
		t.Fatal(err)
	}
	state, err = db.GetHostTrafficState(at.Add(trafficLogRetention + time.Hour))
	if err != nil || state.MeridianTrafficBytes != 40 || state.OtherTrafficBytes != 210 {
		t.Fatalf("host after log pruning: proxy=%d other=%d err=%v", state.MeridianTrafficBytes, state.OtherTrafficBytes, err)
	}
	node, err := db.controlNodeByID(f.node.ID, at.Add(trafficLogRetention+time.Hour))
	if err != nil || node.MeridianTrafficBytes != 12 || node.OtherTrafficBytes != 238 {
		t.Fatalf("node after log pruning: proxy=%d other=%d err=%v", node.MeridianTrafficBytes, node.OtherTrafficBytes, err)
	}
}

func TestIdleFullHeartbeatDoesNotRebuildMachineAttribution(t *testing.T) {
	f := newTelemetryFixture(t)
	db := f.app.db
	f.full(t, 1, 1, 100, 200, 1, 0, 0)
	f.full(t, 2, 2, 105, 250, 2, time.Second, time.Second)
	// Once the previous minute has been pruned the saved attribution must be
	// sufficient on its own. Idle heartbeats must not rewrite that ledger.
	if _, err := db.db.Exec(`DELETE FROM node_site_traffic_logs;
		UPDATE control_nodes SET period_tx_bytes=1000;
		CREATE TEMP TRIGGER reject_idle_machine_credits BEFORE UPDATE OF period_proxy_rx,period_proxy_tx ON control_nodes
		BEGIN SELECT RAISE(FAIL,'idle heartbeat rewrote machine attribution'); END;`); err != nil {
		t.Fatal(err)
	}
	for i := int64(3); i <= 5; i++ {
		delay := time.Duration(i-1) * 5 * time.Second
		f.full(t, i, i, 105, 250, 2, delay, delay)
	}
	snapshot, err := db.NodeControlSnapshot(f.now.Add(20 * time.Second))
	if err != nil || len(snapshot.Nodes) != 1 || snapshot.Nodes[0].MeridianTrafficBytes != 55 {
		t.Fatalf("idle heartbeats lost committed proxy attribution, err=%v", err)
	}
}

func TestTelegramTodayTrafficByNodeModeWithRequestsAndCache(t *testing.T) {
	f := newTelemetryFixture(t)
	db := f.app.db
	if _, err := db.db.Exec(`INSERT INTO node_site_traffic_logs(node_id,site_id,bytes_in,bytes_out,cache_bytes_out,requests,recorded_at_ms)
		VALUES(?,?,100,400,50,1,?)`, f.node.ID, f.site.ID, f.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]int64{"outbound": 400, "inbound": 450, "bidirectional": 950, "max": 500} {
		if _, err := db.db.Exec(`UPDATE control_nodes SET billing_mode=? WHERE id=?`, mode, f.node.ID); err != nil {
			t.Fatal(err)
		}
		stats, err := db.telegramReportNodeStats(f.now, f.now.Add(-time.Hour), f.now.Add(time.Hour), trafficBillingModeBidirectional, false)
		if err != nil || len(stats) != 1 || stats[0].TodayTraffic != want {
			t.Fatalf("today %s: %+v, want %d err=%v", mode, stats, want, err)
		}
	}
}
