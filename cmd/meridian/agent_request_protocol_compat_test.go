package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

type legacyRequestProtocolAttempt struct {
	AttemptIndex       int    `json:"attempt_index"`
	SourceRole         string `json:"source_role,omitempty"`
	Authority          string `json:"authority,omitempty"`
	ResponseStatusCode int    `json:"response_status_code,omitempty"`
	ConnectionState    string `json:"connection_state,omitempty"`
	Outcome            string `json:"outcome,omitempty"`
}

type legacyRequestProtocolEvent struct {
	DiagnosticsVersion int                            `json:"diagnostics_version,omitempty"`
	ResponseStatusCode int                            `json:"response_status_code,omitempty"`
	RangeMode          int                            `json:"range_mode,omitempty"`
	UpstreamAttempts   []legacyRequestProtocolAttempt `json:"upstream_attempts,omitempty"`
	EventUID           string                         `json:"event_uid,omitempty"`
	EventID            int64                          `json:"event_id"`
	SiteID             int64                          `json:"site_id"`
	Host               string                         `json:"host"`
	Method             string                         `json:"method"`
	Path               string                         `json:"path"`
	StatusCode         int                            `json:"status_code"`
	UserAgent          string                         `json:"user_agent,omitempty"`
	RecordedAtMS       int64                          `json:"recorded_at_ms"`
}

type legacyRequestProtocolReport struct {
	NodeReport
	UserIdentities struct{}                     `json:"-"`
	Events         []legacyRequestProtocolEvent `json:"events,omitempty"`
}

func requestProtocolReportFixture() NodeReport {
	return NodeReport{
		BootID: "protocol-compat-boot", ReportSessionID: "protocol-compat-boot", SessionEpoch: 5,
		Sequence: 17, InterfaceName: "test0", RXBytes: 40, TXBytes: 80, AgentVersion: "test",
		AppliedConfigHash: "stable-config", AppliedConfigRevision: 3,
		UserIdentities: []NodeUserIdentity{{
			SiteID: 7, SourceKey: "https://origin.example.test", UserID: "0123456789abcdef0123456789abcdef",
			UserName: "alice", ObservedAtMS: 1000,
		}},
		Events: []NodeRequestEvent{{
			EventUID: "protocol-compat-event", EventID: 23, SiteID: 7, Host: "protocol.example.test",
			Method: http.MethodGet, Path: "/Videos/example/stream", StatusCode: http.StatusOK,
			UserName: "alice", UserID: "0123456789abcdef0123456789abcdef", SourceKey: "https://origin.example.test",
			UserAgent: strings.Repeat("synthetic-agent", 100), RecordedAtMS: 1000,
			RequestDiagnostics: RequestDiagnostics{
				DiagnosticsVersion: 1, ClientProtocol: "HTTP/2.0", UpstreamProtocol: "HTTP/1.1",
				ResponseStatusCode: http.StatusOK, RangeMode: 2,
				UpstreamAttempts: []RequestUpstreamAttempt{{AttemptIndex: 1, SourceRole: "configured", Authority: "https://origin.example.test", Protocol: "HTTP/1.1", ResponseStatusCode: http.StatusOK, ConnectionState: "reused", Outcome: "response"}},
			},
		}},
	}
}

func TestAgentRequestProtocolCapabilityRefreshPreservesRouteIdentity(t *testing.T) {
	config := AgentRuntimeConfig{
		SchemaVersion: agentConfigSchemaVersion, NodeGUID: "protocol-capability", HTTPSPort: 19443,
		RequestProtocolVersion: 1, ConfigHash: "same", ConfigRevision: 4,
		Routes: []AgentSiteRoute{{SiteID: 7, Host: "protocol.example.test", TargetURL: "https://origin.example.test", Site: Site{ID: 7, TargetURL: "https://origin.example.test", UAMode: passthroughUAMode}}},
	}
	for _, agentVersion := range []string{"v1.9.29", "v1.11.21", "dev"} {
		before, err := agentConfigHashForVersion(config, agentVersion)
		if err != nil {
			t.Fatal(err)
		}
		legacy := config
		legacy.RequestProtocolVersion = 0
		after, err := agentConfigHashForVersion(legacy, agentVersion)
		if err != nil || before != after || !agentConfigIdentityEqual(config, legacy) {
			t.Fatalf("protocol capability changed route identity for %s", agentVersion)
		}
	}
	version := 1
	for _, payload := range []string{`{"request_protocol_version":1}`, `{}`, `{"request_protocol_version":1}`, `{"request_protocol_version":0}`} {
		var refreshed AgentRuntimeConfig
		if err := json.Unmarshal([]byte(payload), &refreshed); err != nil {
			t.Fatal(err)
		}
		version = edgeReportProtocolVersion(refreshed)
		outbound := edgeReportForProtocolVersion(requestProtocolReportFixture(), version)
		if (outbound.Events[0].ClientProtocol != "") != strings.Contains(payload, `:1`) {
			t.Fatalf("capability refresh was not applied for %s", payload)
		}
	}
	if version != 0 {
		t.Fatal("Controller downgrade did not reset capability")
	}
}

func TestAgentRequestProtocolLegacyStrictHTTPFallback(t *testing.T) {
	var mu sync.Mutex
	requests, accepted := 0, 0
	var received legacyRequestProtocolReport
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		var payload legacyRequestProtocolReport
		if err := decodeJSONBodyWithLimit(writer, request, &payload, maxAgentReportBodyBytes); err != nil {
			(&App{}).jsonErr(writer, http.StatusBadRequest, "invalid request")
			return
		}
		accepted++
		received = payload
		(&App{}).jsonOK(writer, edgeReportAck{Accepted: true, AcceptedEventIDs: []int64{payload.Events[0].EventID}, AcceptedEventUIDs: []string{payload.Events[0].EventUID}})
	}))
	defer server.Close()
	report := requestProtocolReportFixture()
	before, _ := json.Marshal(report)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ack, version, err := edgeReportToController(ctx, server.Client(), nil, server.URL, "synthetic-token", report, 1)
	if err != nil || !ack.Accepted || version != 0 || !reflect.DeepEqual(ack.AcceptedEventUIDs, []string{report.Events[0].EventUID}) {
		t.Fatalf("legacy fallback ack=%+v version=%d error=%v", ack, version, err)
	}
	mu.Lock()
	if requests != 2 || accepted != 1 || received.Sequence != report.Sequence || received.ReportSessionID != report.ReportSessionID || received.Events[0].EventID != report.Events[0].EventID || received.Events[0].Path != report.Events[0].Path || received.Events[0].RangeMode != 2 || received.Events[0].UpstreamAttempts[0].ResponseStatusCode != http.StatusOK {
		t.Fatalf("compatibility fallback changed report or retry count: requests=%d accepted=%d report=%+v", requests, accepted, received)
	}
	mu.Unlock()
	after, _ := json.Marshal(report)
	if string(before) != string(after) {
		t.Fatal("legacy retry mutated queued event data")
	}
	if _, version, err = edgeReportToController(ctx, server.Client(), nil, server.URL, "synthetic-token", report, version); err != nil || version != 0 {
		t.Fatalf("cached legacy capability failed: version=%d error=%v", version, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 3 || accepted != 2 {
		t.Fatalf("legacy capability retried new fields again: requests=%d accepted=%d", requests, accepted)
	}
}

func TestAgentRequestProtocolWSAndHTTPRespectNegotiatedCapability(t *testing.T) {
	for _, modern := range []bool{false, true} {
		for _, websocketAvailable := range []bool{false, true} {
			name := "legacy"
			version := 0
			if modern {
				name, version = "modern", 1
			}
			if websocketAvailable {
				name += "_ws"
			} else {
				name += "_http"
			}
			t.Run(name, func(t *testing.T) {
				reports := make(chan NodeReport, 2)
				ws := websocket.Server{
					Handshake: func(*websocket.Config, *http.Request) error { return nil },
					Handler: websocket.Handler(func(connection *websocket.Conn) {
						var payload NodeReport
						if err := websocket.JSON.Receive(connection, &payload); err != nil {
							return
						}
						reports <- payload
						_ = websocket.JSON.Send(connection, edgeReportAck{Accepted: true})
					}),
				}
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/api/agent/ws" {
						if websocketAvailable {
							ws.ServeHTTP(writer, request)
						} else {
							writer.WriteHeader(http.StatusNotFound)
						}
						return
					}
					var payload NodeReport
					if err := decodeJSONBodyWithLimit(writer, request, &payload, maxAgentReportBodyBytes); err != nil {
						(&App{}).jsonErr(writer, http.StatusBadRequest, "invalid request")
						return
					}
					reports <- payload
					(&App{}).jsonOK(writer, edgeReportAck{Accepted: true})
				}))
				defer server.Close()
				client := newEdgeWSReportClient(server.URL, "synthetic-token")
				defer client.close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				report := requestProtocolReportFixture()
				ack, afterVersion, err := edgeReportToController(ctx, server.Client(), client, server.URL, "synthetic-token", report, version)
				if err != nil || !ack.Accepted || afterVersion != version {
					t.Fatalf("delivery ack=%+v version=%d err=%v", ack, afterVersion, err)
				}
				payload := <-reports
				if modern {
					if payload.Events[0].ClientProtocol != "HTTP/2.0" || payload.Events[0].UpstreamAttempts[0].Protocol != "HTTP/1.1" || len(payload.UserIdentities) != 1 || payload.Events[0].UserName != "alice" {
						t.Fatal("modern Controller lost actual protocols or user identities")
					}
				} else if payload.Events[0].ClientProtocol != "" || payload.Events[0].UpstreamProtocol != "" || payload.Events[0].UpstreamAttempts[0].Protocol != "" || len(payload.UserIdentities) != 0 || payload.Events[0].UserName != "" || payload.Events[0].UserID != "" || payload.Events[0].SourceKey != "" {
					t.Fatal("legacy Controller received unsupported protocol or user identity fields")
				}
				if report.Events[0].ClientProtocol != "HTTP/2.0" || report.Events[0].UpstreamAttempts[0].Protocol != "HTTP/1.1" || len(report.UserIdentities) != 1 || report.Events[0].UserName != "alice" {
					t.Fatal("wire downgrade mutated the spool snapshot")
				}
			})
		}
	}
}

func TestAgentRequestProtocolHTTPFallbackDoesNotHideFailures(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		status  int
		message string
		modern  bool
		trimmed bool
		want    int
	}{
		{name: "modern_validation", status: 400, message: "invalid request", modern: true, want: 1},
		{name: "semantic_validation", status: 400, message: "invalid request log event", want: 1},
		{name: "auth", status: 401, message: "invalid request", want: 1},
		{name: "unavailable", status: 503, message: "invalid request", want: 1},
		{name: "no_new_fields", status: 400, message: "invalid request", trimmed: true, want: 1},
		{name: "retry_still_rejected", status: 400, message: "invalid request", want: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				if scenario.modern {
					writer.Header().Set(agentRequestProtocolHeader, "1")
				}
				(&App{}).jsonErr(writer, scenario.status, scenario.message)
			}))
			defer server.Close()
			report := requestProtocolReportFixture()
			if scenario.trimmed {
				report = edgeReportForProtocolVersion(report, 0)
			}
			_, downgraded, err := edgeReportHTTP(context.Background(), server.Client(), server.URL, "synthetic-token", report)
			var apiError *edgeAPIError
			if err == nil || downgraded || !errors.As(err, &apiError) || apiError.StatusCode != scenario.status {
				t.Fatalf("failure was hidden: downgraded=%v err=%v", downgraded, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if requests != scenario.want {
				t.Fatalf("unbounded or inapplicable compatibility retries: got=%d want=%d", requests, scenario.want)
			}
		})
	}
}

func TestAgentRequestProtocolModernReportHandlerAdvertisesCapabilityOnFailure(t *testing.T) {
	response := httptest.NewRecorder()
	(&App{}).handleAgentReport(response, httptest.NewRequest(http.MethodGet, "/api/agent/report", nil))
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get(agentRequestProtocolHeader) != "1" {
		t.Fatalf("modern Controller omitted protocol capability: status=%d header=%q", response.Code, response.Header().Get(agentRequestProtocolHeader))
	}
	app := newTestApp(t)
	now := time.Now()
	_, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "protocol-header", Address: "203.0.113.25", Port: 19090}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/agent/report", strings.NewReader(`{"events":[`))
	request.Header.Set("Authorization", "Bearer "+token)
	response = httptest.NewRecorder()
	app.handleAgentReport(response, request)
	if response.Code != http.StatusBadRequest || response.Header().Get(agentRequestProtocolHeader) != "1" {
		t.Fatalf("modern parse failure omitted protocol capability: status=%d header=%q", response.Code, response.Header().Get(agentRequestProtocolHeader))
	}
}
