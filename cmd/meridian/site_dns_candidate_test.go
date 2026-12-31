package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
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

func TestDualStackHandoffOnlyCommitsAfterBothFamilies(t *testing.T) {
	for _, phase := range []string{"secondary fails", "schedule changed after last write", "ownership conflict", "lost primary response", "lost secondary response", "cannot retire old family"} {
		t.Run(phase, func(t *testing.T) {
			f := newSchedulerDNSFixture(t, true)
			db := f.app.db
			old, _, err := db.CreateControlNode(NodeCreateInput{Name: "previous", AddressV4: "203.0.113.9", AddressV6: "2001:db8::9", Port: 443}, f.now)
			if err != nil {
				t.Fatal(err)
			}
			oldA := f.records["record-a"]
			oldA.Content = old.AddressV4
			f.records[oldA.ID] = oldA
			old6 := f.records["record-aaaa"]
			old6.Content = old.AddressV6
			f.records[old6.ID] = old6
			if _, err := db.db.Exec(`UPDATE site_node_schedules SET applied_node_id=?,applied_address=?,dns_status='pending' WHERE site_id=?`, old.ID, old.AddressV4, f.site.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.Exec(`UPDATE site_node_dns_records SET address=? WHERE site_id=? AND family='v6'`, old.AddressV6, f.site.ID); err != nil {
				t.Fatal(err)
			}

			if phase == "ownership conflict" {
				foreign := old6
				foreign.Comment = "external"
				f.records[old6.ID] = foreign
			}
			injected := false
			if phase=="cannot retire old family" {
				if _,err:=db.db.Exec(`UPDATE control_nodes SET dns_publish='v4' WHERE id=?`,f.node.ID);err!=nil{t.Fatal(err)}
			}
			http.DefaultTransport = schedulerDNSRoundTripper(func(req *http.Request) (*http.Response, error) {
				if phase=="cannot retire old family" && req.Method==http.MethodDelete && strings.HasSuffix(req.URL.Path,"/record-aaaa"){injected=true;return nil,errors.New("provider unavailable")}
				if !injected && req.Method==http.MethodPut && ((phase=="lost primary response" && strings.HasSuffix(req.URL.Path,"/record-a")) || (phase=="lost secondary response" && strings.HasSuffix(req.URL.Path,"/record-aaaa"))){
					injected=true;response,err:=f.roundTrip(req);if err!=nil{return nil,err};response.Body.Close();response.Body=io.NopCloser(strings.NewReader("{"));return response,nil
				}
				if req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/record-aaaa") && (!injected || phase == "secondary fails") {
					injected = true
					if phase == "secondary fails" {
						return nil, errors.New("unavailable secondary")
					}
					if phase == "schedule changed after last write" {
						resp, err := f.roundTrip(req)
						if _, e := db.db.Exec(`UPDATE site_node_schedules SET schedule_revision=schedule_revision+1 WHERE site_id=?`, f.site.ID); e != nil {
							t.Fatal(e)
						}
						return resp, err
					}
				}
				return f.roundTrip(req)
			})
			if err := f.reconcile(f.now); err == nil {
				t.Fatal("expected failed handoff")
			}
			if phase == "ownership conflict" {
				if f.puts.Load() != 0 {
					t.Fatal("wrote primary before checking secondary ownership")
				}
			} else if !injected {
				t.Fatal("did not reach secondary")
			}
			current, err := db.siteNodeSchedule(f.site.ID)
			if err != nil {
				t.Fatal(err)
			}
			var grace int
			if err := db.db.QueryRow(`SELECT count(*) FROM site_node_dns_graces WHERE site_id=? AND node_id=?`, f.site.ID, old.ID).Scan(&grace); err != nil {
				t.Fatal(err)
			}
			if grace != 0 || current.AppliedNodeID != old.ID || f.records[oldA.ID].Content != oldA.Content || f.records[old6.ID].Content != old6.Content {
				t.Fatal("partial handoff or premature retirement")
			}
			f.records[old6.ID] = old6
			http.DefaultTransport = schedulerDNSRoundTripper(f.roundTrip)
			retry := f.now.Add(16 * time.Minute)
			f.heartbeat(t, retry)
			if err := db.expireSiteNodeDNSGraces(retry); err != nil {
				t.Fatal(err)
			}
			if err := f.reconcile(retry); err != nil {
				t.Fatal(err)
			}
			current, err = db.siteNodeSchedule(f.site.ID)
			wantSecondary:=f.node.AddressV6
			if phase=="cannot retire old family"{wantSecondary=""}
			if err != nil || current.AppliedNodeID != f.node.ID || f.records[oldA.ID].Content != f.node.AddressV4 || f.records[old6.ID].Content != wantSecondary {
				t.Fatal("retry did not converge", err)
			}
		})
	}
}
