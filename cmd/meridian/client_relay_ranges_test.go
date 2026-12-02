package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientAccessRelayWideCIDRsNormalize(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"10.42.7.9/8", "10.0.0.0/8"},
		{"192.0.2.99/16", "192.0.0.0/16"},
		{"2001:db8:1234::5/48", "2001:db8:1234::/48"},
		{"2001:db8:1234:5678::5/64", "2001:db8:1234:5678::/64"},
		{"192.0.2.4,2001:db8::4", "192.0.2.4/32,2001:db8::4/128"},
	} {
		got, err := normalizeClientAccessRelayCIDRs(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("normalize(%q)=%q,%v want %q", tc.input, got, err, tc.want)
		}
	}
}

func TestClientAccessRelayWideRangesSaveApplyAndMatch(t *testing.T) {
	app := newTestApp(t)
	settings := app.db.currentSystemSettings()
	settings.ClientAccessEnabled = true
	settings.ClientAccessRelayCIDRs = "10.42.7.9/8,2001:db8:1234::5/48,192.0.2.4,2001:db8:ffff::4"
	if err := app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	policy := newAgentClientAccessPolicy(app.db.currentSystemSettings())
	agentDB := &DB{}
	if err := applyAgentClientAccessPolicy(agentDB, policy); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		peer    string
		allowed bool
	}{
		{"10.0.0.0:1234", true}, {"10.255.255.255:1234", true}, {"11.0.0.1:1234", false},
		{"[2001:db8:1234::]:1234", true}, {"[2001:db8:1234:ffff:ffff:ffff:ffff:ffff]:1234", true},
		{"[2001:db8:1235::1]:1234", false}, {"192.0.2.4:1234", true}, {"192.0.2.5:1234", false},
		{"[2001:db8:ffff::4]:1234", true}, {"[2001:db8:ffff::5]:1234", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.peer
		r.Header.Set("X-Real-IP", "10.42.1.1")
		r.Header.Set("X-Forwarded-For", "10.42.1.1")
		for _, db := range []*DB{app.db, agentDB} {
			if got := clientRelayPeerAllowed(r, db.currentSystemSettings()); got != tc.allowed {
				t.Errorf("peer=%q allowed=%v want %v", tc.peer, got, tc.allowed)
			}
		}
	}
}

func TestClientAccessRelayWideCIDRCapabilityGuard(t *testing.T) {
	settings := defaultSystemSettings()
	settings.ClientAccessEnabled = true
	settings.ClientAccessRelayCIDRs = "10.0.0.0/8"
	for _, v := range []string{"v1.11.21-pre2", "v1.11.21-pre3", "v1.11.21-pre.3+aws", "v1.11.21-z-custom"} {
		if agentSupportsClientAccessSettings(v, settings) {
			t.Errorf("unsupported Agent accepted wide relay range: %s", v)
		}
	}
	for _, v := range []string{"v1.11.21-pre4", "v1.11.21-pre.4+aws", "v1.11.21-pre12", "v1.11.21", "v1.11.22-pre1", "v2.0.0"} {
		if !agentSupportsClientAccessSettings(v, settings) {
			t.Errorf("capable Agent rejected: %s", v)
		}
	}
	app := newTestApp(t)
	node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "relay-range-agent", Address: "203.0.113.12"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre3' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	if err = app.db.saveSystemSettings(settings); err == nil || !strings.Contains(err.Error(), "pre4") {
		t.Fatalf("unsupported range-save error=%v", err)
	}
	if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre4' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	if err = app.db.saveSystemSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre3' WHERE id=?", node.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := app.db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = requireClientAccessPolicySettingsTx(tx, "v1.11.21-pre3"); err == nil || !strings.Contains(err.Error(), "pre4") {
		t.Fatalf("unsupported assignment error=%v", err)
	}
}

func TestClientAccessRelayCIDRValidationBounds(t *testing.T) {
	for _, input := range []string{"192.0.2.1/33", "2001:db8::1/129", "192.0.2.256", "192.0.2.1:1234", "localhost", strings.Repeat("1", 4097)} {
		if _, err := normalizeClientAccessRelayCIDRs(input); err == nil {
			t.Errorf("invalid relay accepted: %q", input)
		}
	}
	var entries []string
	for i := 1; i <= 33; i++ {
		entries = append(entries, fmt.Sprintf("192.0.2.%d", i))
	}
	if _, err := normalizeClientAccessRelayCIDRs(strings.Join(entries[:32], ",")); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeClientAccessRelayCIDRs(strings.Join(entries, ",")); err == nil {
		t.Fatal("accepted more than 32 relay entries")
	}
}

func TestClientAccessDisabledWideRelayCapabilityGuard(t *testing.T) {
	for _, network := range []string{"10.0.0.0/8", "2001:db8:1234::/48"} {
		t.Run(network, func(t *testing.T) {
			settings := defaultSystemSettings()
			settings.ClientAccessEnabled = false
			settings.ClientAccessRelayCIDRs = network
			for _, version := range []string{"v1.11.21-pre2", "v1.11.21-pre3"} {
				if agentSupportsClientAccessSettings(version, settings) {
					t.Fatalf("disabled wide policy accepted by %s", version)
				}
			}
			if !agentSupportsClientAccessSettings("v1.11.21-pre4", settings) {
				t.Fatal("capable Agent rejected disabled wide policy")
			}
			app := newTestApp(t)
			node, _, err := app.db.CreateControlNode(NodeCreateInput{Name: "disabled-relay-agent", Address: "203.0.113.13"}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre3' WHERE id=?", node.ID); err != nil {
				t.Fatal(err)
			}
			before := app.db.currentSystemSettings()
			if err = app.db.saveSystemSettings(settings); err == nil || !strings.Contains(err.Error(), "pre4") {
				t.Fatalf("disabled unsupported range-save error=%v", err)
			}
			if got := app.db.currentSystemSettings(); got.ClientAccessRevision != before.ClientAccessRevision || got.ClientAccessRelayCIDRs != before.ClientAccessRelayCIDRs {
				t.Fatal("rejected policy changed saved revision or relay networks")
			}
			if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre4' WHERE id=?", node.ID); err != nil {
				t.Fatal(err)
			}
			if err = app.db.saveSystemSettings(settings); err != nil {
				t.Fatal(err)
			}
			policy := newAgentClientAccessPolicy(app.db.currentSystemSettings())
			agentDB := &DB{}
			if err = applyAgentClientAccessPolicy(agentDB, policy); err != nil {
				t.Fatal(err)
			}
			if agentDB.currentSystemSettings().ClientAccessEnabled {
				t.Fatal("disabled policy applied as enabled")
			}
			if _, err = app.db.db.Exec("UPDATE control_nodes SET agent_version='v1.11.21-pre3' WHERE id=?", node.ID); err != nil {
				t.Fatal(err)
			}
			tx, err := app.db.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err = requireClientAccessPolicySettingsTx(tx, "v1.11.21-pre3"); err == nil || !strings.Contains(err.Error(), "pre4") {
				t.Fatalf("disabled unsupported assignment error=%v", err)
			}
		})
	}
}
