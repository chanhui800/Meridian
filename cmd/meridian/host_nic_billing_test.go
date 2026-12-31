package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNICBillingModesAndAttributionMath(t *testing.T) {
	rx, tx := int64(300<<20), int64(500<<20)
	if got := nicBillableBytes("outbound", rx, tx); got != tx {
		t.Fatalf("outbound = %d, want %d", got, tx)
	}
	if got := nicBillableBytes("inbound", rx, tx); got != rx {
		t.Fatalf("inbound = %d, want %d", got, rx)
	}
	if got := nicBillableBytes("bidirectional", rx, tx); got != rx+tx {
		t.Fatalf("bidirectional = %d, want %d", got, rx+tx)
	}
	if got := nicBillableBytes("max", rx, tx); got != tx {
		t.Fatalf("max(300,500) = %d, want %d", got, tx)
	}
	if got := nicBillableBytes("max", tx, rx); got != tx {
		t.Fatalf("max(500,300) = %d, want %d", got, tx)
	}

	if _, err := normalizeNICBillingMode("bogus", ""); err == nil {
		t.Fatalf("expected invalid billing mode error")
	}

	// Relay 100 MiB from upstream to client with 20 MiB from local cache:
	// NIC TX = 100 + 10 = 110 MiB; NIC RX = (100 - 20) + 10 = 90 MiB.
	bIn, bOut, cacheOut := int64(10<<20), int64(100<<20), int64(20<<20)
	if got := proxyToNICBillingEquivalent("outbound", bIn, bOut, cacheOut); got != 110<<20 {
		t.Fatalf("proxy->nic outbound = %d, want %d", got, 110<<20)
	}
	if got := proxyToNICBillingEquivalent("inbound", bIn, bOut, cacheOut); got != 90<<20 {
		t.Fatalf("proxy->nic inbound = %d, want %d", got, 90<<20)
	}
	if got := proxyToNICBillingEquivalent("bidirectional", bIn, bOut, cacheOut); got != 200<<20 {
		t.Fatalf("proxy->nic bidirectional = %d, want %d", got, 200<<20)
	}
	if got := proxyToNICBillingEquivalent("max", bIn, bOut, cacheOut); got != 110<<20 {
		t.Fatalf("proxy->nic max = %d, want %d", got, 110<<20)
	}

	meridian, other, mPct, oPct := computeTrafficShares(1000, 600)
	if meridian != 600 || other != 400 || mPct != 60 || oPct != 40 {
		t.Fatalf("shares = (%d,%d,%.1f,%.1f), want (600,400,60,40)", meridian, other, mPct, oPct)
	}
	meridian, other, mPct, oPct = computeTrafficShares(500, 700)
	if meridian != 500 || other != 0 || mPct != 100 || oPct != 0 {
		t.Fatalf("clamped shares = (%d,%d,%.1f,%.1f), want (500,0,100,0)", meridian, other, mPct, oPct)
	}
}

func TestBillingInterfacesValidationAndVirtualFilter(t *testing.T) {
	list, err := normalizeBillingInterfacesList([]string{"ens5, eth0", "eth0"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(list) != 2 || list[0] != "ens5" || list[1] != "eth0" {
		t.Fatalf("got %v, want [ens5 eth0]", list)
	}
	for _, bad := range []string{"../eth0", "eth0/stats", "a b", "..", "metadata", "<img/onerror>", "eth0\"x", "eth0'x", "eth0&x", "-eth0", "eth0\x0cx"} {
		if _, err := normalizeBillingInterfacesList([]string{bad}); err == nil {
			t.Fatalf("expected error for invalid interface %q", bad)
		}
	}
	for _, virt := range []string{"lo", "docker0", "veth123", "br-abc", "tun0", "wg0", "warp0", "tailscale0", "mihomo", "singbox0"} {
		if !nicInterfaceNameIsVirtual(virt) {
			t.Fatalf("expected %q to be classified virtual", virt)
		}
	}
	for _, phys := range []string{"eth0", "ens5", "enp1s0", "eno1"} {
		if nicInterfaceNameIsVirtual(phys) {
			t.Fatalf("expected %q to be classified physical", phys)
		}
	}
}

func TestHostTrafficStateCalibrationBucketsAndTelegramAlert(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "host_nic.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if err := db.RecordHostNICSample(hostNICSample{
		InterfaceName: "eth0",
		Interfaces:    []string{"eth0"},
		CounterEpoch:  "boot-1:eth0",
		RXBytes:       1000 << 20,
		TXBytes:       2000 << 20,
		NetworkScope:  "host",
	}, base); err != nil {
		t.Fatalf("RecordHostNICSample initial: %v", err)
	}
	if err := db.RecordHostNICSample(hostNICSample{
		InterfaceName: "eth0",
		Interfaces:    []string{"eth0"},
		CounterEpoch:  "boot-1:eth0",
		RXBytes:       1300 << 20, // +300 MiB
		TXBytes:       2500 << 20, // +500 MiB
		NetworkScope:  "host",
	}, base.Add(10*time.Second)); err != nil {
		t.Fatalf("RecordHostNICSample delta: %v", err)
	}

	// Switch to "max" mode and calibrate to 1000 MiB -> offset should become +500 MiB.
	cal := int64(1000 << 20)
	updated, err := db.UpdateHostTrafficSettings(HostTrafficUpdateInput{
		BillingInterfaces:   []string{"eth0"},
		BillingMode:         "max",
		ResetDay:            1,
		TrafficQuota:        1100 << 20,
		CalibratedUsedBytes: &cal,
	}, base.Add(15*time.Second))
	if err != nil {
		t.Fatalf("UpdateHostTrafficSettings: %v", err)
	}
	if updated.BillingMode != "max" {
		t.Fatalf("billing_mode = %q, want max", updated.BillingMode)
	}
	if updated.TrafficManualOffsetBytes != 500<<20 {
		t.Fatalf("offset = %d, want %d", updated.TrafficManualOffsetBytes, 500<<20)
	}
	if updated.TrafficUsed != 1000<<20 {
		t.Fatalf("traffic_used = %d, want %d", updated.TrafficUsed, 1000<<20)
	}
	if len(updated.BillingInterfaces) != 1 || updated.BillingInterfaces[0] != "eth0" {
		t.Fatalf("billing_interfaces = %v, want [eth0]", updated.BillingInterfaces)
	}

	// Verify minute-level NIC history query for host target.
	buckets, err := db.QueryNICTrafficBuckets("host", base.Add(-time.Minute).UnixMilli(), base.Add(2*time.Minute).UnixMilli(), 60)
	if err != nil {
		t.Fatalf("QueryNICTrafficBuckets: %v", err)
	}
	var sumRX, sumTX int64
	for _, b := range buckets {
		sumRX += b.RXBytes
		sumTX += b.TXBytes
	}
	if sumRX != 300<<20 || sumTX != 500<<20 {
		t.Fatalf("host nic buckets = (rx=%d, tx=%d), want (%d, %d)", sumRX, sumTX, 300<<20, 500<<20)
	}

	// Verify host quota proximity alert triggers (1000/1100 = 90.9% >= default 80%).
	alerts, warnPct, err := db.scanTelegramTrafficAlerts(base.Add(20 * time.Second))
	if err != nil {
		t.Fatalf("scanTelegramTrafficAlerts: %v", err)
	}
	foundHostAlert := false
	for _, a := range alerts {
		if a.kind == "host" && a.id == 1 && a.bucket >= warnPct {
			foundHostAlert = true
			msg := buildTelegramTrafficAlertMessage(a, warnPct, base)
			if !strings.Contains(msg, "主控：主控本机") {
				t.Fatalf("unexpected host alert message: %s", msg)
			}
			if err := db.recordTelegramTrafficAlert(a, base.Add(20*time.Second)); err != nil {
				t.Fatalf("recordTelegramTrafficAlert host: %v", err)
			}
		}
	}
	if !foundHostAlert {
		t.Fatalf("expected host traffic quota alert, got %+v", alerts)
	}

	// Verify HTTP handler GET/PUT /api/host-traffic.
	app := &App{db: db}
	getRec := httptest.NewRecorder()
	app.handleHostTrafficAt(getRec, httptest.NewRequest(http.MethodGet, "/api/host-traffic", nil), base.Add(25*time.Second))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/host-traffic status = %d", getRec.Code)
	}
	var got HostTrafficState
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal GET /api/host-traffic: %v", err)
	}
	if got.TrafficUsed != 1000<<20 {
		t.Fatalf("GET traffic_used = %d, want %d", got.TrafficUsed, 1000<<20)
	}

	putBody, _ := json.Marshal(map[string]any{
		"billing_mode":       "inbound",
		"reset_day":          1,
		"traffic_quota":      2000 << 20,
		"billing_interfaces": []string{"eth0"},
	})
	putRec := httptest.NewRecorder()
	app.handleHostTrafficAt(putRec, httptest.NewRequest(http.MethodPut, "/api/host-traffic", bytes.NewReader(putBody)), base.Add(30*time.Second))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/host-traffic status = %d body=%s", putRec.Code, putRec.Body.String())
	}
}

func TestControlNodeNICBillingModesCalibrationAndConfigHashStability(t *testing.T) {
	origEphemeral := jwtSecretEphemeral
	origSecret := jwtSecret
	jwtSecretEphemeral = false
	jwtSecret = []byte("test-persistent-secret-0123456789abcdef")
	t.Cleanup(func() {
		jwtSecretEphemeral = origEphemeral
		jwtSecret = origSecret
	})

	dbPath := filepath.Join(t.TempDir(), "node_nic.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	node, enrollToken, err := db.CreateControlNode(NodeCreateInput{
		Name:              "edge-max",
		AddressV4:         "198.51.100.10",
		Port:              8443,
		Priority:          100,
		TrafficQuota:      1000 << 20,
		BillingMode:       "max",
		BillingInterfaces: []string{"eth0"},
		ResetDay:          1,
	}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	if node.BillingMode != "max" || len(node.BillingInterfaces) != 1 || node.BillingInterfaces[0] != "eth0" {
		t.Fatalf("unexpected created node: mode=%q ifaces=%v", node.BillingMode, node.BillingInterfaces)
	}

	_, agentToken, err := db.EnrollControlNode(enrollToken, now)
	if err != nil {
		t.Fatalf("EnrollControlNode: %v", err)
	}

	// Report two NIC samples: delta RX=400 MiB, delta TX=250 MiB -> max = 400 MiB.
	if _, err := db.RecordNodeReport(agentToken, NodeReport{
		BootID:          "sess-1",
		ReportSessionID: "sess-1",
		CounterEpoch:    "boot-a:eth0",
		Sequence:        1,
		InterfaceName:   "eth0",
		RXBytes:         100 << 20,
		TXBytes:         100 << 20,
		AgentVersion:    appVersion,
	}, now.Add(5*time.Second)); err != nil {
		t.Fatalf("RecordNodeReport 1: %v", err)
	}
	reported, err := db.RecordNodeReport(agentToken, NodeReport{
		BootID:          "sess-1",
		ReportSessionID: "sess-1",
		CounterEpoch:    "boot-a:eth0",
		Sequence:        2,
		InterfaceName:   "eth0",
		RXBytes:         500 << 20,
		TXBytes:         350 << 20,
		AgentVersion:    appVersion,
	}, now.Add(10*time.Second))
	if err != nil {
		t.Fatalf("RecordNodeReport 2: %v", err)
	}
	if reported.TrafficUsed != 400<<20 {
		t.Fatalf("max mode TrafficUsed = %d, want %d", reported.TrafficUsed, 400<<20)
	}

	// One-click vendor calibration to 650 MiB -> offset becomes +250 MiB.
	cal := int64(650 << 20)
	updated, err := db.UpdateControlNode(node.ID, NodeCreateInput{
		Name:                node.Name,
		AddressV4:           node.AddressV4,
		Port:                node.Port,
		Priority:            node.Priority,
		TrafficQuota:        node.TrafficQuota,
		BillingMode:         "max",
		BillingInterfaces:   []string{"eth0", "eth1"},
		ResetDay:            1,
		CalibratedUsedBytes: &cal,
	}, true, now.Add(15*time.Second))
	if err != nil {
		t.Fatalf("UpdateControlNode calibrate: %v", err)
	}
	if updated.TrafficManualOffset != 250<<20 || updated.TrafficUsed != 650<<20 {
		t.Fatalf("calibrated node = (offset=%d, used=%d), want (%d, %d)", updated.TrafficManualOffset, updated.TrafficUsed, 250<<20, 650<<20)
	}

	// Record live NIC rate and verify ClusterNICSummary + node NIC buckets.
	db.RecordLiveNICTelemetry(node.ID, "eth0+eth1", 500<<20, 350<<20, 12.5*1024*1024, 4.0*1024*1024, true, now.Add(16*time.Second).UnixMilli(), now.Add(16*time.Second))
	summary, err := db.ClusterNICSummary(now.Add(16 * time.Second))
	if err != nil {
		t.Fatalf("ClusterNICSummary: %v", err)
	}
	if !summary.RateAvailable || summary.CurrentDownloadBPS < 12*1024*1024 {
		t.Fatalf("unexpected cluster nic summary: %+v", summary)
	}
	nodeBuckets, err := db.QueryNICTrafficBuckets("node:1", now.Add(-time.Minute).UnixMilli(), now.Add(2*time.Minute).UnixMilli(), 60)
	if err != nil {
		t.Fatalf("QueryNICTrafficBuckets node:1: %v", err)
	}
	var gotRX, gotTX int64
	for _, b := range nodeBuckets {
		gotRX += b.RXBytes
		gotTX += b.TXBytes
	}
	if gotRX != 400<<20 || gotTX != 250<<20 {
		t.Fatalf("node:1 nic buckets = (%d, %d), want (%d, %d)", gotRX, gotTX, 400<<20, 250<<20)
	}
}

func TestControlNodesBillingModeConstraintMigrationPreservesChildRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_billing.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB initial: %v", err)
	}
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	node, _, err := db.CreateControlNode(NodeCreateInput{
		Name:        "legacy-edge",
		AddressV4:   "198.51.100.50",
		Port:        443,
		Priority:    100,
		BillingMode: "outbound",
		ResetDay:    1,
	}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}
	if _, err := db.db.Exec(`INSERT INTO node_request_events(node_id, agent_boot_id, event_id, event_uid, received_at_ms, processed_at_ms) VALUES(?, 'boot-legacy', 1, 'uid-1', ?, ?)`,
		node.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatalf("insert child row: %v", err)
	}

	// Simulate an upgraded schema-66 database whose control_nodes table still has
	// the legacy 2-mode CHECK constraint.
	var currentSQL string
	if err := db.db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='control_nodes'").Scan(&currentSQL); err != nil {
		t.Fatalf("read control_nodes sql: %v", err)
	}
	legacySQL := strings.Replace(currentSQL,
		"CHECK(billing_mode IN ('outbound','inbound','bidirectional','max'))",
		"CHECK(billing_mode IN ('outbound','bidirectional'))", 1)
	if legacySQL == currentSQL {
		t.Fatalf("expected 4-mode CHECK constraint in current DDL")
	}
	legacySQL = strings.Replace(legacySQL, "CREATE TABLE control_nodes", "CREATE TABLE control_nodes_legacy", 1)
	if _, err := db.db.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatalf("disable fk: %v", err)
	}
	// Also seed a pre-existing orphan child row (historical deleted node) to prove
	// the migration does not fail on unrelated legacy orphan rows.
	if _, err := db.db.Exec(`INSERT INTO node_request_events(node_id, agent_boot_id, event_id, event_uid, received_at_ms, processed_at_ms) VALUES(999999, 'boot-orphan', 1, 'uid-orphan', ?, ?)`,
		now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatalf("insert legacy orphan row: %v", err)
	}
	if _, err := db.db.Exec(legacySQL); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := db.db.Exec("INSERT INTO control_nodes_legacy SELECT * FROM control_nodes"); err != nil {
		t.Fatalf("copy legacy rows: %v", err)
	}
	if _, err := db.db.Exec("DROP TABLE control_nodes"); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := db.db.Exec("ALTER TABLE control_nodes_legacy RENAME TO control_nodes"); err != nil {
		t.Fatalf("rename legacy table: %v", err)
	}
	if _, err := db.db.Exec(`
		DROP TRIGGER IF EXISTS telegram_alert_state_node_deleted;
		DROP TRIGGER IF EXISTS telegram_alert_state_site_deleted;
		DROP TABLE telegram_traffic_alert_state;
		CREATE TABLE telegram_traffic_alert_state (
			kind TEXT NOT NULL CHECK(kind IN ('node','site')),
			resource_id INTEGER NOT NULL CHECK(resource_id>0),
			cycle_start_ms INTEGER NOT NULL CHECK(cycle_start_ms>=0),
			highest_bucket INTEGER NOT NULL DEFAULT 0 CHECK(highest_bucket>=0),
			lease_id TEXT NOT NULL DEFAULT '',
			lease_until_ms INTEGER NOT NULL DEFAULT 0,
			retry_attempts INTEGER NOT NULL DEFAULT 0,
			next_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
			updated_at_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(kind,resource_id,cycle_start_ms)
		) WITHOUT ROWID;
		CREATE TRIGGER telegram_alert_state_node_deleted AFTER DELETE ON control_nodes
		BEGIN DELETE FROM telegram_traffic_alert_state WHERE kind='node' AND resource_id=OLD.id; END;
		CREATE TRIGGER telegram_alert_state_site_deleted AFTER DELETE ON sites
		BEGIN DELETE FROM telegram_traffic_alert_state WHERE kind='site' AND resource_id=OLD.id; END;
	`); err != nil {
		t.Fatalf("create legacy telegram_traffic_alert_state: %v", err)
	}
	if _, err := db.db.Exec("PRAGMA user_version = 66"); err != nil {
		t.Fatalf("set legacy user_version: %v", err)
	}
	db.Close()

	// Re-open with openDB to run the real migration.
	upgraded, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB upgrade: %v", err)
	}
	defer upgraded.Close()

	var childCount int
	if err := upgraded.db.QueryRow("SELECT COUNT(*) FROM node_request_events WHERE node_id=?", node.ID).Scan(&childCount); err != nil {
		t.Fatalf("count child rows: %v", err)
	}
	if childCount != 1 {
		t.Fatalf("child rows after migration = %d, want 1 (must not cascade delete)", childCount)
	}

	// Verify both newly allowed modes ('inbound' and 'max') succeed on the migrated table.
	for _, mode := range []string{"inbound", "max"} {
		updated, err := upgraded.UpdateControlNode(node.ID, NodeCreateInput{
			Name:        node.Name,
			AddressV4:   node.AddressV4,
			Port:        node.Port,
			Priority:    node.Priority,
			BillingMode: mode,
			ResetDay:    1,
		}, true, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("UpdateControlNode(%s) after migration: %v", mode, err)
		}
		if updated.BillingMode != mode {
			t.Fatalf("billing_mode = %q, want %q", updated.BillingMode, mode)
		}
	}
}

func TestHostLocalProxyAttributionUsesMillisAndLegacyLocalTime(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "host_tz.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if _, err := db.db.Exec(`INSERT INTO sites(name, listen_port, target_url, enabled) VALUES('tz-site', 19001, 'https://tz.example', 1)`); err != nil {
		t.Fatalf("insert site: %v", err)
	}
	// Cycle starts at 2026-12-01 00:00:00 UTC+8 = 2026-11-30 16:00:00 UTC.
	// Traffic occurs 1 hour later (2026-11-30 17:00:00 UTC), which is BEFORE
	// "2026-12-01 00:00:00" if erroneously compared as a UTC+8 local string.
	cycleStart := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	eventTime := cycleStart.Add(time.Hour)
	if _, err := db.db.Exec(`INSERT INTO traffic_logs(site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at, recorded_at_ms)
		VALUES(1, 1000, 50000, 5000, 10, ?, ?)`,
		trafficMinuteBucket(eventTime), eventTime.UnixMilli()); err != nil {
		t.Fatalf("insert traffic_log: %v", err)
	}
	// The legacy writer stored server wall-clock text without a timezone.
	legacyTime := cycleStart.Add(2 * time.Hour)
	if _, err := db.db.Exec(`INSERT INTO traffic_logs(site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at, recorded_at_ms)
		VALUES(1, 200, 10000, 0, 2, ?, 0)`,
		trafficMinuteBucket(legacyTime)); err != nil {
		t.Fatalf("insert legacy traffic_log: %v", err)
	}

	// The query window uses scheduler time, independent of the server zone.
	utcPlus8 := time.FixedZone("CST", 8*3600)
	buckets, err := db.QueryNICMeridianProxyBuckets("host", cycleStart.In(utcPlus8).UnixMilli(), cycleStart.Add(3*time.Hour).UnixMilli(), 3600, nil)
	if err != nil {
		t.Fatalf("QueryNICMeridianProxyBuckets: %v", err)
	}
	if current := buckets[eventTime.UnixMilli()]; current.PayloadBytes != 51000 || current.BillableBytes != 97000 {
		t.Fatalf("millisecond timestamp attributed to the wrong bucket: %+v", current)
	}
	if legacy := buckets[legacyTime.UnixMilli()]; legacy.PayloadBytes != 10200 || legacy.BillableBytes != 20400 {
		t.Fatalf("server wall-clock row attributed to the wrong bucket: %+v", legacy)
	}
}

func TestNICBucketsMixedBillingModesMaxSummaryAndPerMachineMeridian(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nic_accuracy.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if _, err := db.db.Exec(`INSERT INTO sites(name, listen_port, target_url, enabled) VALUES('m-site', 19002, 'https://m.example', 1)`); err != nil {
		t.Fatalf("insert site: %v", err)
	}
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	b1 := base.UnixMilli()
	b2 := base.Add(time.Minute).UnixMilli()

	// Seed 3 machines with different billing modes across two 1-minute buckets:
	// - node 0 (host): bidirectional -> b1(rx=100, tx=200)=300, b2(rx=50, tx=50)=100 -> period=400
	// - node 1: outbound             -> b1(rx=900, tx=300)=300, b2(rx=800, tx=200)=200 -> period=500 (RX excluded!)
	// - node 2: max(RX, TX)          -> b1(rx=500, tx=100)=500, b2(rx=100, tx=400)=400 -> period=max(600,500)=600 (NOT 900!)
	for _, row := range []struct {
		nid, ts, rx, tx int64
	}{
		{0, b1, 100, 200},
		{0, b2, 50, 50},
		{1, b1, 900, 300},
		{1, b2, 800, 200},
		{2, b1, 500, 100},
		{2, b2, 100, 400},
	} {
		if _, err := db.db.Exec(`INSERT INTO node_nic_traffic_logs(node_id, rx_bytes, tx_bytes, recorded_at_ms) VALUES(?, ?, ?, ?)`,
			row.nid, row.rx, row.tx, row.ts); err != nil {
			t.Fatalf("insert nic log: %v", err)
		}
	}

	modes := map[int64]string{
		0: nicBillingModeBidirectional,
		1: nicBillingModeOutbound,
		2: nicBillingModeMax,
	}
	buckets, totals, err := db.QueryNICTrafficBucketsByMode("all", b1, b2+60000, 60, modes)
	if err != nil {
		t.Fatalf("QueryNICTrafficBucketsByMode: %v", err)
	}
	if got := buckets[b1].BillableBytes; got != 1100 {
		t.Fatalf("bucket1 billable = %d, want 1100 (host 300 + node1 outbound 300 + node2 max 500)", got)
	}
	if got := buckets[b2].BillableBytes; got != 700 {
		t.Fatalf("bucket2 billable = %d, want 700 (host 100 + node1 outbound 200 + node2 max 400)", got)
	}
	var exactTotal int64
	for _, tot := range totals {
		exactTotal += tot.BillableBytes
	}
	if exactTotal != 1500 {
		t.Fatalf("exact per-machine period total = %d, want 1500 (host 400 + node1 500 + node2 max(600,500)=600)", exactTotal)
	}

	// Seed Meridian proxy logs: host has 40B out in b1; node 1 has 250B out in b1; node 2 has 0B.
	if _, err := db.db.Exec(`INSERT INTO traffic_logs(site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at, recorded_at_ms)
		VALUES(1, 10, 40, 0, 1, ?, ?)`, time.UnixMilli(b1).UTC().Format("2006-01-02 15:04:05"), b1); err != nil {
		t.Fatalf("insert host proxy log: %v", err)
	}
	if _, err := db.db.Exec(`INSERT INTO node_site_traffic_logs(node_id, site_id, bytes_in, bytes_out, cache_bytes_out, requests, recorded_at_ms)
		VALUES(1, 1, 5, 250, 0, 3, ?)`, b1); err != nil {
		t.Fatalf("insert node1 proxy log: %v", err)
	}

	hostMeridian, err := db.QueryNICMeridianProxyBuckets("host", b1, b2+60000, 60, modes)
	if err != nil {
		t.Fatalf("QueryNICMeridianProxyBuckets(host): %v", err)
	}
	// host bidirectional: nicRX = 10+40 = 50, nicTX = 40+10 = 50 -> 100
	if got := hostMeridian[b1].BillableBytes; got != 100 {
		t.Fatalf("host meridian billable = %d, want 100", got)
	}

	node1Meridian, err := db.QueryNICMeridianProxyBuckets("node:1", b1, b2+60000, 60, modes)
	if err != nil {
		t.Fatalf("QueryNICMeridianProxyBuckets(node:1): %v", err)
	}
	// node:1 outbound: nicTX = bytesOut + bytesIn = 250 + 5 = 255
	if got := node1Meridian[b1].BillableBytes; got != 255 {
		t.Fatalf("node:1 meridian billable = %d, want 255", got)
	}

	node2Meridian, err := db.QueryNICMeridianProxyBuckets("node:2", b1, b2+60000, 60, modes)
	if err != nil {
		t.Fatalf("QueryNICMeridianProxyBuckets(node:2): %v", err)
	}
	if got := node2Meridian[b1].BillableBytes; got != 0 {
		t.Fatalf("node:2 meridian billable = %d, want 0 (must not leak cluster traffic)", got)
	}

	// Verify realtime per-machine MeridianBPS isolation.
	rtPoint := dashboardTrendPoint{
		TimestampMS: b1,
		DownloadBPS: 1000,
		UploadBPS:   500,
		SiteContributions: map[int64]dashboardTrendPoint{
			10: {DownloadBPS: 800, UploadBPS: 200}, // running on node:1
			20: {DownloadBPS: 200, UploadBPS: 300}, // running on host
		},
	}
	snap := &TrafficSnapshot{
		LiveSites: []SiteTraffic{
			{ID: 10, AgentRuntime: true, AgentNodeID: 1},
			{ID: 20, AgentRuntime: false, AgentNodeID: 0},
		},
		ClusterNIC: &ClusterNICSummary{
			CurrentDownloadBPS: 2000,
			CurrentUploadBPS:   1000,
			RateAvailable:      true,
			Machines: []ClusterNICMachineSummary{
				{Target: "host", NodeID: 0, CurrentDownloadBPS: 600, CurrentUploadBPS: 400, RateValid: true},
				{Target: "node:1", NodeID: 1, CurrentDownloadBPS: 1200, CurrentUploadBPS: 500, RateValid: true},
				{Target: "node:2", NodeID: 2, CurrentDownloadBPS: 200, CurrentUploadBPS: 100, RateValid: true},
			},
		},
	}
	pm := &ProxyManager{}
	snap.ClusterNIC.Machines[0].nicSample = nodeLiveNICState{SampledAtMS: b1 - 2000, InterfaceName: "nic", RXBytes: 100, TXBytes: 200}
	pm.applyRealtimeNICOverlay(&dashboardTrendPoint{TimestampMS: b1 - 2000}, snap, nil)
	snap.ClusterNIC.Machines[0].nicSample = nodeLiveNICState{SampledAtMS: b1, InterfaceName: "nic", RXBytes: 1300, TXBytes: 1000}
	pm.applyRealtimeNICOverlay(&rtPoint, snap, nil)
	hostProj := projectRealtimePointForNICTarget(rtPoint, "host")
	node1Proj := projectRealtimePointForNICTarget(rtPoint, "node:1")
	node2Proj := projectRealtimePointForNICTarget(rtPoint, "node:2")
	if hostProj.NICMeridianBPS == nil || *hostProj.NICMeridianBPS != 500 {
		t.Fatalf("host realtime meridian_bps = %v, want 500", hostProj.NICMeridianBPS)
	}
	if node1Proj.NICMeridianBPS == nil || *node1Proj.NICMeridianBPS != 1000 {
		t.Fatalf("node:1 realtime meridian_bps = %v, want 1000", node1Proj.NICMeridianBPS)
	}
	if node2Proj.NICMeridianBPS == nil || *node2Proj.NICMeridianBPS != 0 {
		t.Fatalf("node:2 realtime meridian_bps = %v, want 0", node2Proj.NICMeridianBPS)
	}
	if hostProj.NICRXBytes != 1200 || hostProj.NICTXBytes != 800 {
		t.Fatalf("host realtime nic bytes = (%d, %d), want (1200, 800)", hostProj.NICRXBytes, hostProj.NICTXBytes)
	}
}

func TestHostCalibrationSurvivesFreshUninitializedCycle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fresh_cal.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	// Fresh DB has host_traffic_state.cycle_started_at_ms = 0, reset_day = 1.
	// Calibrating BEFORE any host NIC sample arrives must NOT wipe the offset.
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	cal := int64(250 << 30)
	updated, err := db.UpdateHostTrafficSettings(HostTrafficUpdateInput{
		BillingMode:         "bidirectional",
		ResetDay:            1,
		TrafficQuota:        500 << 30,
		CalibratedUsedBytes: &cal,
	}, now)
	if err != nil {
		t.Fatalf("UpdateHostTrafficSettings: %v", err)
	}
	if updated.TrafficUsed != cal {
		t.Fatalf("fresh DB calibrated TrafficUsed = %d, want %d (must not be wiped by cycle rollover)", updated.TrafficUsed, cal)
	}
	if updated.CycleStartedAtMS <= 0 {
		t.Fatalf("expected cycle_started_at_ms to be initialized, got %d", updated.CycleStartedAtMS)
	}
	next, err := db.GetHostTrafficState(now.AddDate(0, 1, 0))
	if err != nil || next.CycleStartedAtMS <= updated.CycleStartedAtMS || next.TrafficUsed != 0 || next.TrafficManualOffsetBytes != 0 {
		t.Fatalf("next cycle retained calibration: used=%d offset=%d err=%v", next.TrafficUsed, next.TrafficManualOffsetBytes, err)
	}

	// Half-open [startMS, endMS) boundary: a row at ts == endMS must NOT be included.
	b1 := now.Truncate(time.Minute).UnixMilli()
	b2 := b1 + 60000
	if _, err := db.db.Exec(`INSERT INTO node_nic_traffic_logs(node_id, rx_bytes, tx_bytes, recorded_at_ms) VALUES(0, 100, 200, ?), (0, 999, 999, ?)`, b1, b2); err != nil {
		t.Fatalf("insert boundary rows: %v", err)
	}
	buckets, totals, err := db.QueryNICTrafficBucketsByMode("host", b1, b2, 60, map[int64]string{0: nicBillingModeBidirectional})
	if err != nil {
		t.Fatalf("QueryNICTrafficBucketsByMode: %v", err)
	}
	if len(buckets) != 1 || buckets[b1].BillableBytes != 300 || totals[0].BillableBytes != 300 {
		t.Fatalf("half-open boundary failed: buckets=%+v totals=%+v", buckets, totals)
	}
}

func TestNICLargeRangeTrueMinutePeakAndCoveredSeconds(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "large_range_nic.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	// Seed a 1-hour bucket (3600s) that only has 2 active minutes of NIC data:
	// minute 0: rx=60MB (1 MB/s), tx=600MB (10 MB/s)
	// minute 1: rx=60MB (1 MB/s), tx=60MB  (1 MB/s)
	hourStart := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	m0 := hourStart.UnixMilli()
	m1 := hourStart.Add(time.Minute).UnixMilli()
	if _, err := db.db.Exec(`INSERT INTO node_nic_traffic_logs(node_id, rx_bytes, tx_bytes, recorded_at_ms) VALUES(0, ?, ?, ?), (0, ?, ?, ?)`,
		60<<20, 600<<20, m0, 60<<20, 60<<20, m1); err != nil {
		t.Fatalf("insert nic logs: %v", err)
	}
	buckets, _, err := db.QueryNICTrafficBucketsByMode("host", m0, hourStart.Add(time.Hour).UnixMilli(), 3600, map[int64]string{0: nicBillingModeBidirectional})
	if err != nil {
		t.Fatalf("QueryNICTrafficBucketsByMode: %v", err)
	}
	b := buckets[m0]
	if b.CoveredSeconds != 120 {
		t.Fatalf("CoveredSeconds = %.0f, want 120 (2 sampled minutes)", b.CoveredSeconds)
	}
	wantPeakTX := float64(600<<20) / 60.0 // 10 MiB/s true 1-min peak, NOT smeared 660 MiB / 3600s!
	if b.PeakTXBPS != wantPeakTX {
		t.Fatalf("PeakTXBPS = %.2f, want %.2f", b.PeakTXBPS, wantPeakTX)
	}
}

func TestAgentReportAndDispatchAuditFixes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent_audit_fixes.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	now := time.Now()
	node, _, err := db.CreateControlNode(NodeCreateInput{
		Name:              "audit-node",
		Address:           "198.51.100.88",
		Port:              443,
		Priority:          100,
		BillingMode:       "bidirectional",
		BillingInterfaces: []string{"eth0"},
		ResetDay:          1,
	}, now)
	if err != nil {
		t.Fatalf("CreateControlNode: %v", err)
	}

	// 1. P1: Changing reset_day must succeed (exact SQL parameter count match).
	updated, err := db.UpdateControlNode(node.ID, NodeCreateInput{
		Name:              node.Name,
		Address:           node.Address,
		AddressV4:         node.AddressV4,
		AddressV6:         node.AddressV6,
		DNSPublish:        node.DNSPublish,
		Port:              node.Port,
		Priority:          node.Priority,
		TrafficQuota:      node.TrafficQuota,
		BillingMode:       "outbound",
		BillingInterfaces: []string{"eth0"},
		ResetDay:          15,
		IconName:          "AWS",
		IconURL:           "/api/provider-logos/117.ad371fb540.png",
	}, true, now.Add(time.Second))
	if err != nil {
		t.Fatalf("UpdateControlNode with reset_day change failed: %v", err)
	}
	if updated.ResetDay != 15 || updated.IconName != "AWS" {
		t.Fatalf("unexpected updated node: reset_day=%d icon=%q", updated.ResetDay, updated.IconName)
	}

	// 2. P2: Changing billing_interfaces must NOT mark config_dirty or bump config_revision.
	revBefore := updated.ConfigRevision
	dirtyBefore := updated.ConfigDirty
	updated2, err := db.UpdateControlNode(node.ID, NodeCreateInput{
		Name:              updated.Name,
		Address:           updated.Address,
		AddressV4:         updated.AddressV4,
		AddressV6:         updated.AddressV6,
		DNSPublish:        updated.DNSPublish,
		Port:              updated.Port,
		Priority:          updated.Priority,
		TrafficQuota:      updated.TrafficQuota,
		BillingMode:       updated.BillingMode,
		BillingInterfaces: []string{"enp0s31f6", "enx001122334455"},
		ResetDay:          updated.ResetDay,
	}, true, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("UpdateControlNode billing_interfaces change failed: %v", err)
	}
	if updated2.ConfigRevision != revBefore || updated2.ConfigDirty != dirtyBefore {
		t.Fatalf("billing_interfaces edit perturbed proxy config: rev %d->%d dirty %v->%v", revBefore, updated2.ConfigRevision, dirtyBefore, updated2.ConfigDirty)
	}

	// 3. P2: 8 long-named NICs (127-byte InterfaceName) pass full & live report validation.
	longIfaces := strings.Join([]string{
		"enx001122334451", "enx001122334452", "enx001122334453", "enx001122334454",
		"enx001122334455", "enx001122334456", "enx001122334457", "enx001122334458",
	}, "+")
	if err := validateNodeReport(NodeReport{
		BootID:          "boot-1",
		ReportSessionID: "sess-1",
		CounterEpoch:    "boot-1:multi:0123456789abcdef",
		InterfaceName:   longIfaces,
		Sequence:        1,
		RXBytes:         100,
		TXBytes:         200,
	}); err != nil {
		t.Fatalf("validateNodeReport rejected 8 long NICs (%d bytes): %v", len(longIfaces), err)
	}

	// 5. P2: validateNodeLiveReport rejects oversized InterfaceName, negative bytes, and NaN/Inf/huge rates.
	baseLive := NodeLiveReport{
		ReportSessionID: "sess-1",
		CounterEpoch:    "boot-1:eth0",
		Sequence:        1,
		SampledAtMS:     now.UnixMilli(),
		InterfaceName:   longIfaces,
		RXBytes:         100,
		TXBytes:         200,
		NICDownloadBPS:  1024,
		NICUploadBPS:    2048,
		NICRateValid:    true,
	}
	if err := validateNodeLiveReport(baseLive, now); err != nil {
		t.Fatalf("valid live report rejected: %v", err)
	}
	badName := baseLive
	badName.InterfaceName = strings.Repeat("a", 161)
	if err := validateNodeLiveReport(badName, now); err == nil {
		t.Fatal("expected oversized InterfaceName to be rejected")
	}
	badRate := baseLive
	badRate.NICDownloadBPS = 1e308
	if err := validateNodeLiveReport(badRate, now); err == nil {
		t.Fatal("expected extreme NICDownloadBPS (1e308) to be rejected")
	}
	nanRate := baseLive
	nanRate.NICUploadBPS = math.NaN()
	if err := validateNodeLiveReport(nanRate, now); err == nil {
		t.Fatal("expected NaN NICUploadBPS to be rejected")
	}
	negBytes := baseLive
	negBytes.RXBytes = -1
	if err := validateNodeLiveReport(negBytes, now); err == nil {
		t.Fatal("expected negative RXBytes to be rejected")
	}

	// 6. P3: Out-of-order 2s live NIC sample must not overwrite a newer TelemetrySequence.
	t1 := now.Add(5 * time.Second)
	t2 := now.Add(7 * time.Second)
	db.RecordLiveNICTelemetryOrdered(node.ID, "sess-A", 10, "eth0", 2000, 3000, 5000, 6000, true, t2.UnixMilli(), t2)
	db.RecordLiveNICTelemetryOrdered(node.ID, "sess-A", 9, "eth0", 1000, 1500, 100, 200, true, t1.UnixMilli(), t2.Add(500*time.Millisecond))
	snap := db.LiveNICTelemetrySnapshot(t2.Add(time.Second))
	got, ok := snap[node.ID]
	if !ok || got.DownloadBPS != 5000 || got.UploadBPS != 6000 {
		t.Fatalf("stale out-of-order live sample overwrote fresher rate: %#v", got)
	}

	// P2-2: validateNodeLiveReport rejects extreme SiteStats BPS that could overflow float64 to +Inf.
	badSiteRate := baseLive
	badSiteRate.SiteStats = []NodeLiveSiteTraffic{{
		SiteID:      1,
		Host:        "media.example.test",
		DownloadBPS: 1e308,
		RateValid:   true,
	}}
	if err := validateNodeLiveReport(badSiteRate, now); err == nil {
		t.Fatal("expected extreme SiteStats DownloadBPS (1e308) to be rejected")
	}
}

func TestFullProjectAuditFixes(t *testing.T) {
	app := newTestApp(t)

	// P3-6: Authenticated icon headers must use Cache-Control: private.
	items, _, err := loadProviderLogoCatalog()
	if err != nil || len(items) == 0 {
		t.Fatalf("catalog unavailable: %v", err)
	}
	rec := httptest.NewRecorder()
	app.handleProviderLogos(rec, httptest.NewRequest(http.MethodGet, "/api/provider-logos/"+items[0].File, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("provider logo status = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private,") {
		t.Fatalf("Cache-Control = %q, want private", cc)
	}

	// P3-10: Single-site realtime trend must not attach cluster_nic or mark nic_available=true.
	site, err := app.db.CreateSite("Single Site", 0, "https://origin.example.test", "single.example.test", "", "", "", 0, 1)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	app.db.RecordLiveNICTelemetry(0, "eth0", 1024, 2048, 512, 1024, true, time.Now().UnixMilli(), time.Now())
	trendRec := httptest.NewRecorder()
	app.handleDashboardTrends(trendRec, httptest.NewRequest(http.MethodGet, "/api/dashboard-trends?range=realtime&site_id="+strings.TrimSpace(strconv.FormatInt(site.ID, 10)), nil))
	if trendRec.Code != http.StatusOK {
		t.Fatalf("dashboard-trends status = %d body=%s", trendRec.Code, trendRec.Body.String())
	}
	var trendResp struct {
		ClusterNIC *ClusterNICSummary `json:"cluster_nic"`
		Summary    struct {
			NICAvailable bool `json:"nic_available"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(trendRec.Body.Bytes(), &trendResp); err != nil {
		t.Fatalf("unmarshal trend: %v", err)
	}
	if trendResp.ClusterNIC != nil || trendResp.Summary.NICAvailable {
		t.Fatalf("single-site realtime trend leaked cluster_nic=%v nic_available=%v", trendResp.ClusterNIC != nil, trendResp.Summary.NICAvailable)
	}

	// P2-3: Telegram traffic alert timestamp uses configured ScheduleTimezone rather than UTC.
	utcNow := time.Date(2026, 12, 24, 1, 30, 0, 0, time.UTC)
	shanghaiNow := utcNow.In(timezoneLocation(480))
	msg := buildTelegramTrafficAlertMessage(telegramTrafficAlert{
		kind:  "host",
		name:  "主控本机",
		used:  90 << 30,
		limit: 100 << 30,
	}, 85, shanghaiNow)
	if !strings.Contains(msg, "2026-12-24 09:30") {
		t.Fatalf("expected Asia/Shanghai formatted time 2026-12-24 09:30 in alert message, got:\n%s", msg)
	}
}
