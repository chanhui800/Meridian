package main

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestDNSPublicationRechecksCandidateDuringHandoff(t *testing.T) {
	for _, phase := range []string{"calibrated before probe", "offline before probe", "depleted before write", "depleted after write"} {
		t.Run(phase, func(t *testing.T) {
			f := newSchedulerDNSFixture(t, false)
			db := f.app.db
			if _, err := db.db.Exec(`UPDATE site_node_schedules SET mode='global',fixed_node_id=NULL,applied_node_id=NULL,
				dns_status='pending',applied_address='',cf_record_id='',cf_zone_id='',cf_record_type='' WHERE site_id=?`, f.site.ID); err != nil {
				t.Fatal(err)
			}
			delete(f.records, "record-a")
			if _, err := db.db.Exec(`UPDATE control_nodes SET traffic_quota=100 WHERE id=?`, f.node.ID); err != nil {
				t.Fatal(err)
			}
			before, err := db.siteNodeSchedule(f.site.ID)
			if err != nil {
				t.Fatal(err)
			}
			node, err := db.controlNodeByID(f.node.ID, f.now)
			if err != nil || !nodeRuntimeReady(node) || !siteScheduleConfigReady(before, node) {
				t.Fatal("expected a ready candidate", err)
			}
			deplete := func() {
				if _, err := db.db.Exec(`UPDATE control_nodes SET period_tx_bytes=traffic_quota WHERE id=?`, node.ID); err != nil {
					t.Error(err)
				}
			}
			var wantProbes, wantWrites int64
			switch phase {
			case "calibrated before probe":
				cal := node.TrafficQuota
				updated, err := db.UpdateControlNode(node.ID, NodeCreateInput{
					Name: node.Name, Port: node.Port, AddressV4: node.AddressV4, DNSPublish: node.DNSPublish,
					Priority: node.Priority, BillingMode: node.BillingMode, ResetDay: node.ResetDay,
					TrafficQuota: node.TrafficQuota, CalibratedUsedBytes: &cal,
				}, true, f.now.Add(time.Second))
				if err != nil || !updated.Depleted {
					t.Fatal("calibration must exhaust the quota", err)
				}
			case "offline before probe":
				f.heartbeat(t, f.now.Add(-nodeOnlineWindow))
			case "depleted before write":
				wantProbes = 1
				f.onGet = deplete
			case "depleted after write":
				wantProbes, wantWrites = 1, 1
				http.DefaultTransport = schedulerDNSRoundTripper(func(req *http.Request) (*http.Response, error) {
					response, err := f.roundTrip(req)
					if err == nil && req.Method == http.MethodPost {
						deplete()
					}
					return response, err
				})
			}
			if err := f.reconcile(f.now.Add(2 * time.Second)); !errors.Is(err, errDNSCandidateUnavailable) {
				t.Fatalf("reconcile: %v, want ineligible candidate", err)
			}
			current, err := db.siteNodeSchedule(f.site.ID)
			if err != nil || current.ScheduleRevision != before.ScheduleRevision || current.AppliedNodeID != 0 {
				t.Fatalf("ineligible candidate was published: applied=%d, err=%v", current.AppliedNodeID, err)
			}
			if f.probes.Load() != wantProbes || f.posts.Load()+f.puts.Load() != wantWrites || f.deletes.Load() != wantWrites || len(f.records) != 0 {
				t.Fatalf("expected no published record: probes=%d writes=%d deletes=%d", f.probes.Load(), f.posts.Load()+f.puts.Load(), f.deletes.Load())
			}
		})
	}
}
