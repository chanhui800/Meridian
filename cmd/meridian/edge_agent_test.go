package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testEdgeRuntimeKey(t *testing.T) string {
	t.Helper()
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func TestEdgeAgentRollbackSurfacesListenerRestoreFailure(t *testing.T) {
	cause := errors.New("clear asset cache failed")
	listenErr := errors.New("address already in use")
	runtime := &edgeAgentRuntime{listen: func(string, string) (net.Listener, error) {
		return nil, listenErr
	}}
	oldServer := &http.Server{}
	err := runtime.rollbackApply(edgeAgentRuntimeState{port: 9090, server: oldServer}, true, false, cause)
	if !errors.Is(err, cause) || !errors.Is(err, listenErr) {
		t.Fatalf("rollback error=%v, want cause and listener error", err)
	}
	if runtime.server != nil {
		t.Fatal("runtime retained a server after listener restore failed")
	}
	_, _, listenerError, applyError, _, _ := runtime.status()
	if !strings.Contains(listenerError, "restore old listener on port 9090") {
		t.Fatalf("listener error=%q, want restore failure", listenerError)
	}
	if applyError != "" {
		t.Fatalf("unexpected apply error=%q", applyError)
	}
}

func TestEdgeAgentApplyFailureIsExposedInRuntimeStatus(t *testing.T) {
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	err := runtime.apply(AgentRuntimeConfig{})
	if err == nil {
		t.Fatal("invalid configuration unexpectedly applied")
	}
	_, _, _, applyError, _, _ := runtime.status()
	if applyError == "" || !strings.Contains(applyError, "Agent configuration is invalid") {
		t.Fatalf("apply error=%q, want the runtime apply failure", applyError)
	}
}

func TestEdgeAgentNoneListenerFamilyNeverBindsPort(t *testing.T) {
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	defer runtime.close()
	config := AgentRuntimeConfig{
		SchemaVersion:  agentConfigSchemaVersion,
		ConfigRevision: 1,
		NodeGUID:       "pending-dns-family",
		HTTPSPort:      19443,
		ListenFamily:   "none",
		DynamicKey:     testEdgeRuntimeKey(t),
		ProbeSecret:    testEdgeRuntimeKey(t),
		Routes:         []AgentSiteRoute{},
	}
	var err error
	config.ConfigHash, err = agentConfigHash(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.apply(config); err != nil {
		t.Fatal(err)
	}
	if runtime.server != nil {
		t.Fatal("Agent opened a listener before automatic DNS had any address family")
	}
	if runtime.listenFamily != "none" || runtime.appliedHash != config.ConfigHash {
		t.Fatalf("pending family config was not acknowledged safely: family=%q hash=%q", runtime.listenFamily, runtime.appliedHash)
	}
}

func TestAgentConfigIdentityRequiresRevisionAndHash(t *testing.T) {
	base := AgentRuntimeConfig{ConfigHash: "same", ConfigRevision: 7}
	if !agentConfigIdentityEqual(base, AgentRuntimeConfig{ConfigHash: "same", ConfigRevision: 7}) {
		t.Fatal("matching config hash and revision were not recognized")
	}
	if agentConfigIdentityEqual(base, AgentRuntimeConfig{ConfigHash: "same", ConfigRevision: 8}) {
		t.Fatal("different config revision was incorrectly acknowledged")
	}
	if agentConfigIdentityEqual(base, AgentRuntimeConfig{ConfigHash: "other", ConfigRevision: 7}) {
		t.Fatal("different config hash was incorrectly acknowledged")
	}
}

func TestEdgeTrafficCounterSurvivesHotApply(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	first := runtime.trafficCounterFor(42)
	if first == nil {
		t.Fatal("missing stable traffic counter")
	}
	first.cumulativeOut.Store(100)
	second := runtime.trafficCounterFor(42)
	if second != first {
		t.Fatal("hot apply created a new counter for the same site")
	}
	if got := second.cumulativeOut.Load(); got != 100 {
		t.Fatalf("stable counter cumulative bytes = %d, want 100", got)
	}
}

func TestEdgeSiteRequestAdmissionIsSharedAcrossHotApplyGenerations(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	firstCounter := runtime.trafficCounterFor(42)
	secondCounter := runtime.trafficCounterFor(42)
	if firstCounter == nil || firstCounter != secondCounter {
		t.Fatal("hot apply did not retain the site's traffic counter")
	}
	// Use one slot to make a simulated draining generation deterministic.
	firstCounter.requestSlots = make(chan struct{}, 1)
	oldGeneration := &ProxyInstance{trafficCounter: firstCounter, requestSlots: firstCounter.requestSlots}
	newGeneration := &ProxyInstance{trafficCounter: secondCounter, requestSlots: secondCounter.requestSlots}
	if !oldGeneration.acquireRequestSlot() {
		t.Fatal("old generation could not acquire the available site slot")
	}
	if newGeneration.acquireRequestSlot() {
		newGeneration.releaseRequestSlot()
		t.Fatal("new generation exceeded the shared site capacity while old request was draining")
	}
	oldGeneration.releaseRequestSlot()
	if !newGeneration.acquireRequestSlot() {
		t.Fatal("new generation did not acquire the site slot after old request drained")
	}
	newGeneration.releaseRequestSlot()
}

func TestEdgeRetiredTrafficCounterGCWaitsForRequestSlotRelease(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42)
	if counter == nil {
		t.Fatal("missing stable traffic counter")
	}
	runtime.siteReported = map[int64]ProxyRuntimeStat{
		42: {SiteID: 42},
	}
	counter.admissionMu.Lock()
	counter.requestSlots <- struct{}{}
	gcDone := make(chan struct{})
	go func() {
		runtime.gcRetiredTrafficCounters(map[int64]bool{42: true})
		close(gcDone)
	}()
	counter.admissionMu.Unlock()
	<-gcDone
	if got := runtime.trafficCounters[42]; got != counter {
		t.Fatal("GC retired a site counter while its old-generation request slot was still occupied")
	}
	<-counter.requestSlots
	runtime.gcRetiredTrafficCounters(map[int64]bool{42: true})
	if _, exists := runtime.trafficCounters[42]; exists {
		t.Fatal("GC did not retire an acknowledged, idle counter after the final slot was released")
	}
	if next := runtime.trafficCounterFor(42); next == counter || next.requestSlots == counter.requestSlots {
		t.Fatal("rejoining site reused the retired generation's counter or request gate")
	}
	oldGeneration := &ProxyInstance{trafficCounter: counter, requestSlots: counter.requestSlots}
	if _, accepted := oldGeneration.beginHTTPRequest(httptest.NewRecorder()); accepted {
		t.Fatal("a retired generation reopened its request gate after a new generation was created")
	}
}

func TestEdgeTrafficCounterEpochAdvancesAfterRetirement(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	first := runtime.trafficCounterFor(42, "epoch.example.test")
	if first.epoch != 1 {
		t.Fatalf("first counter epoch=%d, want 1", first.epoch)
	}
	runtime.trafficCounters = make(map[int64]*edgeSiteTrafficCounter)
	second := runtime.trafficCounterFor(42, "epoch.example.test")
	if second.epoch != 2 {
		t.Fatalf("recreated counter epoch=%d, want 2", second.epoch)
	}
}

func TestAgentTelemetrySequenceIsBoundToSnapshotOrder(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan int64, 1)
	go func() {
		sequence, _ := runtime.sampleTelemetry(func() {
			close(firstEntered)
			<-releaseFirst
		})
		firstDone <- sequence
	}()
	<-firstEntered

	secondEntered := make(chan struct{})
	secondDone := make(chan int64, 1)
	go func() {
		sequence, _ := runtime.sampleTelemetry(func() { close(secondEntered) })
		secondDone <- sequence
	}()
	select {
	case <-secondEntered:
		t.Fatal("second telemetry snapshot ran before the first snapshot released its sampler lock")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseFirst)
	firstSequence := <-firstDone
	secondSequence := <-secondDone
	if firstSequence <= 0 || secondSequence != firstSequence+1 {
		t.Fatalf("telemetry sequence order=%d,%d, want consecutive snapshot order", firstSequence, secondSequence)
	}
}

func TestCaptureLiveTelemetryUsesAgentSampleInterval(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42, "rate.example.test")
	firstAt := time.Unix(1_700_000_000, 0)
	firstSequence, firstSampledAt, first := runtime.captureLiveTelemetryAt(firstAt)
	if firstSequence != 1 || firstSampledAt != firstAt.UnixMilli() || len(first) != 1 || first[0].RateValid {
		t.Fatalf("first live telemetry=%d/%d/%+v, want baseline without rate", firstSequence, firstSampledAt, first)
	}
	counter.cumulativeIn.Store(40)
	counter.cumulativeOut.Store(60)
	counter.requests.Store(1)
	secondSequence, secondSampledAt, second := runtime.captureLiveTelemetryAt(firstAt.Add(2 * time.Second))
	if secondSequence != 2 || secondSampledAt != firstAt.Add(2*time.Second).UnixMilli() || len(second) != 1 {
		t.Fatalf("second live telemetry=%d/%d/%+v", secondSequence, secondSampledAt, second)
	}
	if !second[0].RateValid || second[0].UploadBPS != 20 || second[0].DownloadBPS != 30 {
		t.Fatalf("Agent rates=%+v, want upload=20 download=30", second[0])
	}
	counter.cumulativeIn.Store(1)
	counter.cumulativeOut.Store(2)
	_, _, reset := runtime.captureLiveTelemetryAt(firstAt.Add(4 * time.Second))
	if len(reset) != 1 || reset[0].RateValid {
		t.Fatalf("counter reset produced a rate: %+v", reset)
	}
}

func TestCaptureLiveTelemetryDoesNotReuseRetiredCounterRate(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42, "epoch.example.test")
	counter.cumulativeOut.Store(100)
	startedAt := time.Unix(1_700_000_000, 0)
	_, _, baseline := runtime.captureLiveTelemetryAt(startedAt)
	if len(baseline) != 1 || baseline[0].CounterEpoch != 1 {
		t.Error("live baseline did not advertise the site counter epoch")
	}
	runtime.mu.Lock()
	runtime.trafficCounters = make(map[int64]*edgeSiteTrafficCounter)
	runtime.mu.Unlock()
	counter = runtime.trafficCounterFor(42, "epoch.example.test")
	counter.cumulativeOut.Store(300)
	_, _, retired := runtime.captureLiveTelemetryAt(startedAt.Add(2 * time.Second))
	if len(retired) != 1 || retired[0].CounterEpoch != 2 || retired[0].RateValid {
		t.Errorf("retired counter sample = %+v, want a new epoch without a rate", retired)
	}
	counter.cumulativeOut.Store(340)
	_, _, resumed := runtime.captureLiveTelemetryAt(startedAt.Add(4 * time.Second))
	if len(resumed) != 1 || !resumed[0].RateValid || resumed[0].DownloadBPS != 20 {
		t.Fatalf("rate after the new baseline = %+v, want 20", resumed)
	}
}

func TestEdgeMetadataIPv4FromResponse(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "public ipv4", value: "198.51.100.42\n", want: "198.51.100.42"},
		{name: "ipv6 rejected", value: "2001:db8::42", want: ""},
		{name: "private ipv4 rejected", value: "10.0.0.42", want: ""},
		{name: "carrier nat ipv4 rejected", value: "100.64.0.42", want: ""},
		{name: "invalid rejected", value: "not-an-ip", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := edgeMetadataIPv4FromResponse(test.value); got != test.want {
				t.Fatalf("metadata IPv4=%q, want %q", got, test.want)
			}
		})
	}
}

func TestEdgeControllerObservedAddressProbeUsesRequestedFamilyAndAuth(t *testing.T) {
	for _, testCase := range []struct {
		name, requested, response, want string
		found                           bool
	}{
		{"ipv4", "v4", `{"family":"v4","address":"140.245.35.86"}`, "140.245.35.86", true},
		{"ipv6", "v6", `{"family":"v6","address":"2606:4700:4700::1111"}`, "2606:4700:4700::1111", true},
		{"private_rejected", "v4", `{"family":"v4","address":"100.64.0.1"}`, "", false},
		{"mismatched_family_rejected", "v4", `{"family":"v6","address":"2606:4700:4700::1111"}`, "", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.URL.String() != "https://panel.example.test/base/api/agent/observed-address" {
					t.Fatalf("probe URL=%q", request.URL.String())
				}
				if request.Method != http.MethodPost {
					t.Fatalf("probe method=%q, want POST", request.Method)
				}
				if request.Header.Get("Authorization") != "Bearer agent-token" {
					t.Fatalf("authorization header=%q", request.Header.Get("Authorization"))
				}
				var body struct {
					Family string `json:"family"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					t.Fatalf("decode probe body: %v", err)
				}
				if body.Family != testCase.requested {
					t.Fatalf("probe family=%q, want %q", body.Family, testCase.requested)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(testCase.response)),
					Request:    request,
				}, nil
			})}
			address, found := edgeFetchControllerObservedAddress(context.Background(), client, "https://panel.example.test/base", "agent-token", testCase.requested)
			if found != testCase.found {
				t.Fatalf("found=%v, want %v", found, testCase.found)
			}
			if found && (address.Family != testCase.requested || address.Address != testCase.want || address.Interface != "controller") {
				t.Fatalf("observed address=%+v", address)
			}
		})
	}
	if network, ok := edgeControllerAddressProbeNetwork("v4"); !ok || network != "tcp4" {
		t.Fatalf("IPv4 probe network=%q ok=%v", network, ok)
	}
	if network, ok := edgeControllerAddressProbeNetwork("v6"); !ok || network != "tcp6" {
		t.Fatalf("IPv6 probe network=%q ok=%v", network, ok)
	}
}

func TestEdgeDiscoverControllerObservedAddressOnlyProbesMissingFamily(t *testing.T) {
	controller := "https://panel.example.test/base"
	v4Key := edgeControllerAddressCacheKey(controller, "agent-token", "v4")
	v6Key := edgeControllerAddressCacheKey(controller, "agent-token", "v6")
	checkedAt := time.Now().Add(-10 * time.Minute)
	edgeControllerAddressCache.Lock()
	previous := edgeControllerAddressCache.entries
	edgeControllerAddressCache.entries = map[string]edgeControllerAddressCacheEntry{
		v4Key: {checkedAt: time.Now(), address: "140.245.35.86"},
		v6Key: {checkedAt: checkedAt, address: "2606:4700:4700::1111"},
	}
	edgeControllerAddressCache.Unlock()
	t.Cleanup(func() {
		edgeControllerAddressCache.Lock()
		edgeControllerAddressCache.entries = previous
		edgeControllerAddressCache.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	edgeDiscoverControllerObservedAddresses(ctx, controller, "agent-token", []NodeNetAddress{
		{Family: "v6", Address: "2606:4700:4700::1111", Interface: "eth0"},
	}, nil)
	edgeControllerAddressCache.Lock()
	defer edgeControllerAddressCache.Unlock()
	if got := edgeControllerAddressCache.entries[v4Key]; got.address != "140.245.35.86" {
		t.Fatalf("missing-family cache entry=%+v", got)
	}
	if got := edgeControllerAddressCache.entries[v6Key]; got.address != "2606:4700:4700::1111" || !got.checkedAt.Equal(checkedAt) {
		t.Fatalf("existing-family entry was unexpectedly probed: %+v", got)
	}
}

func TestIPv4OnlyAgentDoesNotProbeIPv6(t *testing.T) {
	controller, token := "https://ipv4-only.example.test", "ipv4-test-token"
	key := edgeControllerAddressCacheKey(controller, token, "v6")
	edgeControllerAddressCache.Lock()
	previous := edgeControllerAddressCache.entries
	edgeControllerAddressCache.entries = make(map[string]edgeControllerAddressCacheEntry)
	edgeControllerAddressCache.Unlock()
	t.Cleanup(func() {
		edgeControllerAddressCache.Lock()
		edgeControllerAddressCache.entries = previous
		edgeControllerAddressCache.Unlock()
	})
	previousVersion := appVersion
	appVersion = agentIPv6CapabilityMinVersion
	t.Cleanup(func() { appVersion = previousVersion })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	edgeDiscoverControllerObservedAddresses(ctx, controller, token,
		[]NodeNetAddress{{Family: "v4", Address: "198.51.100.24", Interface: "eth0"}},
		[]NodeNetworkInterface{{Name: "eth0", IPv4: true}},
	)
	edgeControllerAddressCache.Lock()
	defer edgeControllerAddressCache.Unlock()
	if _, probed := edgeControllerAddressCache.entries[key]; probed {
		t.Fatal("IPv4-only interface inventory triggered an IPv6 address probe")
	}
}

func TestEdgeNetworkInterfaceReportsIPv6CapabilityForULA(t *testing.T) {
	for _, testCase := range []struct {
		address string
		want    bool
	}{
		{address: "2001:db8::24", want: true},
		{address: "fd12:3456::24", want: true},
		{address: "fe80::24", want: false},
		{address: "::1", want: false},
		{address: "192.0.2.24", want: false},
	} {
		if got := edgeNetworkInterfaceReportsIPv6(net.ParseIP(testCase.address)); got != testCase.want {
			t.Errorf("edgeNetworkInterfaceReportsIPv6(%q)=%v, want %v", testCase.address, got, testCase.want)
		}
	}
}

func TestEdgeNetworkInterfaceEligibilityExcludesEgressTunnels(t *testing.T) {
	for _, testCase := range []struct {
		name string
		want bool
	}{
		{name: "ens17", want: true},
		{name: "warp0", want: false},
		{name: "CloudflareWARP", want: false},
		{name: "wg0", want: false},
		{name: "wgcf", want: false},
	} {
		if got := edgeNetworkInterfaceEligible(net.Interface{Name: testCase.name, Flags: net.FlagUp}); got != testCase.want {
			t.Errorf("edgeNetworkInterfaceEligible(%q)=%v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestEdgeControllerAddressCacheIsScopedToAgent(t *testing.T) {
	controller := "https://panel.example.test/base"
	first := edgeControllerAddressCacheKey(controller, "agent-one", "v4")
	second := edgeControllerAddressCacheKey(controller, "agent-two", "v4")
	if first == second || strings.Contains(first, "agent-one") || strings.Contains(second, "agent-two") {
		t.Fatalf("cache keys must be per-agent without embedding raw tokens: first=%q second=%q", first, second)
	}
}

func TestEdgeLiveReportRetriesAfterBoundedTimeout(t *testing.T) {
	firstStarted := make(chan struct{})
	secondReceived := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			// Outlive the 1.5s per-attempt deadline without depending on
			// server-side request-context cancellation semantics.
			time.Sleep(1600 * time.Millisecond)
			return
		}
		close(secondReceived)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	started := time.Now()
	go func() {
		done <- edgeLiveReportLoop(ctx, server.Client(), server.URL, "token", "session", 0, &edgeAgentRuntime{})
	}()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("live report did not start")
	}
	select {
	case <-secondReceived:
	case <-time.After(4 * time.Second):
		t.Fatal("live report did not retry after the bounded timeout")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("live report loop returned error after cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("live report loop did not stop after cancellation")
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("bounded live retry took %v, want under 4s", elapsed)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("live report attempts=%d, want at least 2", got)
	}
}

func TestEdgeSiteStatsRetainRemovedRouteUntilControllerAcknowledgesIt(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42, "tail.example.test")
	counter.cumulativeIn.Store(123)
	counter.cumulativeOut.Store(456)
	counter.requests.Store(7)
	pending := runtime.prepareSiteStats()
	if len(pending.stats) != 1 || pending.stats[0].SiteID != 42 || pending.stats[0].CumulativeBytesOut != 456 {
		t.Fatalf("tail route stats=%#v, want stable removed-route report", pending.stats)
	}
	runtime.commitSiteStatsWithACK(pending, nil)
	if _, ok := runtime.siteReported[42]; ok {
		t.Fatal("unacknowledged tail stats advanced local watermark")
	}
	runtime.commitSiteStatsWithACK(pending, map[int64]bool{42: true})
	if got := runtime.siteReported[42].CumulativeBytesOut; got != 456 {
		t.Fatalf("acknowledged tail watermark=%d, want 456", got)
	}
}

func TestEdgeSiteStatsUseStableControllerSiteIndex(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42, "stable.example.test")
	bundle := &edgeProxyBundle{
		localSites:   map[int64]edgeSiteIdentity{1: {centralID: 42}},
		centralSites: map[int64]struct{}{42: {}},
	}
	runtime.bundle = bundle
	pending := runtime.prepareSiteStats()
	if len(pending.stats) != 1 || pending.stats[0].Final {
		t.Fatalf("current route with local ID 1 and controller ID 42 was marked final: %#v", pending.stats)
	}
	counter.cumulativeOut.Store(1)
	runtime.siteReported = map[int64]ProxyRuntimeStat{42: {SiteID: 42, CumulativeBytesOut: 1}}
	runtime.commitSiteStatsWithACK(pending, map[int64]bool{42: true})
	if _, ok := runtime.trafficCounters[42]; !ok {
		t.Fatal("active route counter was garbage-collected")
	}
}

func TestEdgeSiteStatsWaitForActiveRequestsBeforeFinal(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	counter := runtime.trafficCounterFor(42, "draining.example.test")
	counter.activeRequests.Add(1)
	runtime.bundle = &edgeProxyBundle{centralSites: map[int64]struct{}{}}
	pending := runtime.prepareSiteStats()
	if len(pending.stats) != 1 || pending.stats[0].Final {
		t.Fatal("active request was ignored when deciding final site stats")
	}
	counter.activeRequests.Add(-1)
	pending = runtime.prepareSiteStats()
	if len(pending.stats) != 1 || !pending.stats[0].Final {
		t.Fatal("site was not marked final after the active request ended")
	}
}

func TestEdgeSiteStatsRoundRobinPaging(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	bundle := &edgeProxyBundle{centralSites: make(map[int64]struct{})}
	for siteID := int64(1); siteID <= 600; siteID++ {
		runtime.trafficCounterFor(siteID, fmt.Sprintf("site-%d.example.test", siteID))
		bundle.centralSites[siteID] = struct{}{}
	}
	runtime.bundle = bundle
	first := runtime.prepareSiteStats()
	if len(first.stats) != maxNodeSiteStatsPerReport || first.stats[0].SiteID != 1 {
		t.Fatalf("first site stats page=%d first=%d", len(first.stats), first.stats[0].SiteID)
	}
	ack := make(map[int64]bool, len(first.current))
	for siteID := range first.current {
		ack[siteID] = true
	}
	runtime.commitSiteStatsWithACK(first, ack)
	second := runtime.prepareSiteStats()
	if len(second.stats) == 0 || second.stats[0].SiteID != 513 {
		t.Fatalf("second site stats page first=%d, want 513", second.stats[0].SiteID)
	}
}

func TestEdgeReportEventsRespectEncodedByteBudget(t *testing.T) {
	base := NodeReport{BootID: "boot", ReportSessionID: "session", CounterEpoch: "epoch", Sequence: 1, InterfaceName: "eth0"}
	events := make([]NodeRequestEvent, 40)
	for index := range events {
		events[index] = NodeRequestEvent{EventID: int64(index + 1), SiteID: 1, Host: "site.example.test", Method: "GET", Path: "/Items", StatusCode: 200, ResponseBody: strings.Repeat("x", 60<<10), RecordedAtMS: 1}
	}
	selected := edgeReportEventsByBudget(base, events)
	if len(selected) == 0 || len(selected) >= len(events) {
		t.Fatalf("byte budget did not page large events: selected=%d total=%d", len(selected), len(events))
	}
	base.Events = selected
	encoded, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > targetAgentReportBytes {
		t.Fatalf("encoded event page=%d exceeds target=%d", len(encoded), targetAgentReportBytes)
	}
}

func TestEdgeTelemetryNeedsCategoryAcknowledgement(t *testing.T) {
	runtime := &edgeAgentRuntime{mediaCounts: map[int64]NodeMediaCount{7: {SiteID: 7, MovieCount: 1, ObservedAtMS: 1}}}
	pending := runtime.prepareTelemetry()
	runtime.commitTelemetryWithACK(pending, nil, nil, nil)
	if _, ok := runtime.mediaCounts[7]; !ok {
		t.Fatal("unacknowledged telemetry was discarded")
	}
	runtime.commitTelemetryWithACK(pending, map[int64]bool{7: true}, nil, nil)
	if _, ok := runtime.mediaCounts[7]; ok {
		t.Fatal("acknowledged telemetry remained pending")
	}
}

func TestEdgeTelemetryRoundRobinPaging(t *testing.T) {
	runtime := &edgeAgentRuntime{mediaCounts: make(map[int64]NodeMediaCount), retention: make(map[int64]NodeRetentionStatus)}
	for siteID := int64(1); siteID <= 256; siteID++ {
		runtime.mediaCounts[siteID] = NodeMediaCount{SiteID: siteID, MovieCount: 1, ObservedAtMS: siteID}
		runtime.retention[siteID] = NodeRetentionStatus{SiteID: siteID, ExpectedStartedAtMS: 1, CompletedAtMS: siteID, Done: true}
	}
	first := runtime.prepareTelemetry()
	if len(first.media) != maxNodeTelemetryItemsPerReport || len(first.retention) != maxNodeTelemetryItemsPerReport {
		t.Fatalf("first telemetry page sizes media=%d retention=%d", len(first.media), len(first.retention))
	}
	mediaACK := make(map[int64]bool, len(first.media))
	retentionACK := make(map[int64]bool, len(first.retention))
	for _, value := range first.media {
		mediaACK[value.SiteID] = true
	}
	for _, value := range first.retention {
		retentionACK[value.SiteID] = true
	}
	runtime.commitTelemetryWithACK(first, mediaACK, retentionACK, nil)
	second := runtime.prepareTelemetry()
	if len(second.media) == 0 || second.media[0].SiteID != 129 || len(second.retention) == 0 || second.retention[0].SiteID != 129 {
		t.Fatalf("second telemetry page did not advance cursor: media=%d retention=%d", second.media[0].SiteID, second.retention[0].SiteID)
	}
}

func TestEdgeRevocationMarkerFailureStaysQuiescent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := edgeQuiesceRevoked(ctx, &edgeAgentRuntime{}, filepath.Join(t.TempDir(), "missing", "agent.revoked")); err != nil {
		t.Fatalf("quiesce revoked: %v", err)
	}
}

func TestEdgeHotReloadDrainDoesNotForceCloseActiveRequest(t *testing.T) {
	instance := &ProxyInstance{}
	instance.activeRequests.Add(1)
	bundle := &edgeProxyBundle{manager: &ProxyManager{proxies: map[int64]*ProxyInstance{1: instance}}}
	runtime := &edgeAgentRuntime{}
	runtime.beginBundleDrain(bundle)
	deadline := time.Now().Add(time.Second)
	for {
		runtime.mu.RLock()
		_, draining := runtime.drainingBundles[bundle]
		runtime.mu.RUnlock()
		if draining || time.Now().After(deadline) {
			if !draining {
				t.Fatal("hot reload drain ended before its active request completed")
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	instance.activeRequests.Done()
	for time.Now().Before(deadline) {
		runtime.mu.RLock()
		_, draining := runtime.drainingBundles[bundle]
		runtime.mu.RUnlock()
		if !draining {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("hot reload drain did not finish after active request completed")
}

func TestCommitSiteStatsRebasesAuthoritativeQuotaImmediately(t *testing.T) {
	counter := &edgeSiteTrafficCounter{}
	inst := &ProxyInstance{
		Site:                      Site{ID: 1},
		trafficCounter:            counter,
		trafficCycleAuthoritative: true,
		trafficCycleMode:          trafficBillingModeOutbound,
		trafficCycleUsage:         100,
	}
	bundle := &edgeProxyBundle{
		manager:    &ProxyManager{proxies: map[int64]*ProxyInstance{1: inst}},
		localSites: map[int64]edgeSiteIdentity{1: {centralID: 42}},
	}
	runtime := &edgeAgentRuntime{
		bundle:       bundle,
		siteReported: make(map[int64]ProxyRuntimeStat),
	}
	counter.cumulativeOut.Store(10)
	runtime.commitSiteStats(edgeSiteStatsPending{current: map[int64]ProxyRuntimeStat{
		42: {SiteID: 42, CumulativeBytesOut: 10},
	}})
	if got := inst.trafficCycleUsage; got != 110 {
		t.Fatalf("quota baseline after report ACK = %d, want 110", got)
	}
	if got := inst.trafficAckedCumulativeOut; got != 10 {
		t.Fatalf("ACK watermark = %d, want 10", got)
	}
	usage, err := (&ProxyManager{}).currentTrafficCycleUsage(inst, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if usage != 110 {
		t.Fatalf("effective quota usage after report ACK = %d, want 110", usage)
	}
}

func TestEdgeAPIRequestSurfacesRevokedAgentState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Meridian-Agent-State", "revoked")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid agent token","agent_state":"revoked"}`)
	}))
	defer server.Close()
	err := edgeAPIRequest(context.Background(), server.Client(), http.MethodGet, server.URL, "stale-token", nil, nil)
	if !isEdgeAgentRevoked(err) {
		t.Fatalf("revoked response error = %v, want revoked agent state", err)
	}
}

func TestEdgeEnrollmentTokenAvailabilityUsesFileContents(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-token")
	if edgeEnrollmentTokenAvailable(missing) {
		t.Fatal("missing enrollment token was treated as available")
	}
	empty := filepath.Join(dir, "empty-token")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if edgeEnrollmentTokenAvailable(empty) {
		t.Fatal("empty enrollment token was treated as available")
	}
	valid := filepath.Join(dir, "valid-token")
	if err := os.WriteFile(valid, []byte("one-time-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !edgeEnrollmentTokenAvailable(valid) {
		t.Fatal("non-empty enrollment token was not detected")
	}
}

func TestBuildEdgeProxyIgnoresControllerOnlySiteIconMetadata(t *testing.T) {
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	config := AgentRuntimeConfig{
		SchemaVersion: 1,
		NodeGUID:      "edge-icon-node",
		HTTPSPort:     19090,
		DynamicKey:    testEdgeRuntimeKey(t),
		Routes: []AgentSiteRoute{{
			SiteID:    17,
			Host:      "icon.example.test",
			TargetURL: "http://127.0.0.1:18096",
			Site: Site{
				Name: "Icon site", PublicHost: "icon.example.test", IngressMode: ingressModeHost,
				TargetURL: "http://127.0.0.1:18096", PlaybackMode: "direct", MainVideoStreamMode: "proxy",
				StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth,
				IconName: "Emby", IconURL: "https://icons.example.test/emby.png",
			},
			FailoverTargets: "[]", StreamHostsRaw: "[]",
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatalf("build edge proxy with UI icon metadata: %v", err)
	}
	if !runtime.structuredPlaybackEvents.Load() {
		t.Fatal("production Agent proxy did not enable structured playback events")
	}
	bundle.close()
}

func TestEdgeProxyReportsMediaCountsWithCentralSiteID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isMediaLibraryCountsPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"MovieCount":12,"SeriesCount":34,"EpisodeCount":56}`)
	}))
	defer upstream.Close()
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "media-count-node", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		Routes: []AgentSiteRoute{{
			SiteID: 73, Host: "counts.example.test", TargetURL: upstream.URL,
			Site: Site{
				Name: "counts", PublicHost: "counts.example.test", IngressMode: ingressModeHost,
				TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy",
				StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth,
			},
			FailoverTargets: "[]", StreamHostsRaw: "[]",
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatalf("build edge proxy: %v", err)
	}
	defer bundle.close()
	response := httptest.NewRecorder()
	bundle.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://counts.example.test/Items/Counts", nil))
	if response.Code != http.StatusOK || response.Body.String() != `{"MovieCount":12,"SeriesCount":34,"EpisodeCount":56}` {
		t.Fatalf("media count response = %d %q", response.Code, response.Body.String())
	}
	media, _, _ := runtime.telemetrySnapshot()
	if len(media) != 1 {
		t.Fatalf("media telemetry = %#v, want one event", media)
	}
	if media[0].SiteID != 73 || media[0].MovieCount != 12 || media[0].SeriesCount != 34 || media[0].EpisodeCount != 56 {
		t.Fatalf("media telemetry = %#v, want central site 73 with counts", media[0])
	}
}

func TestEdgeProxyEnforcesControllerTrafficQuotaAfterConfigRefresh(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "should-not-be-reached")
	}))
	defer upstream.Close()
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	settings := defaultSystemSettings()
	cycleStart := trafficCycleStart(time.Now(), settings.TrafficResetDay, timezoneLocation(settings.ScheduleTimezone))
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "quota-node", HTTPSPort: 19090, DynamicKey: testEdgeRuntimeKey(t),
		Routes: []AgentSiteRoute{{
			SiteID: 74, Host: "quota.example.test", TargetURL: upstream.URL,
			TrafficCycleUsage: 100, TrafficCycleStartMS: cycleStart.UnixMilli(), TrafficBillingMode: trafficBillingModeBidirectional,
			Site: Site{
				Name: "quota", PublicHost: "quota.example.test", IngressMode: ingressModeHost,
				TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy",
				StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth,
				TrafficQuota: 100, TrafficUsed: 100,
			},
			FailoverTargets: "[]", StreamHostsRaw: "[]",
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatalf("build edge proxy: %v", err)
	}
	defer bundle.close()
	runtime.mu.Lock()
	runtime.bundle = bundle
	runtime.mu.Unlock()
	response := httptest.NewRecorder()
	bundle.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://quota.example.test/Items", nil))
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "traffic quota exceeded") {
		t.Fatalf("quota response = %d %q, want 403 quota exceeded", response.Code, response.Body.String())
	}
}

func TestEdgeTelemetryMapsRetentionAndObservationToCentralSiteID(t *testing.T) {
	localSites := map[int64]edgeSiteIdentity{
		3: {centralID: 91, host: "mapped.example.test"},
	}
	retention, ok := edgeTelemetryEventSiteID(edgeTelemetryEvent{
		Kind:      "retention",
		Retention: accountRetentionCompletionEvent{SiteID: 3, ExpectedStartedAtMS: 10, CompletedAtMS: 20},
	}, localSites)
	if !ok || retention.Retention.SiteID != 91 {
		t.Fatalf("retention mapping = %#v, ok=%t", retention.Retention, ok)
	}
	observation, ok := edgeTelemetryEventSiteID(edgeTelemetryEvent{
		Kind:        "observation",
		Observation: dynamicObservationEvent{SiteID: 3, CanonicalAuthority: "mapped.example.test", Source: dynamicObservationSourceHLS, Decision: "allow", ReasonCode: dynamicObservationReasonCandidateAllowed},
	}, localSites)
	if !ok || observation.Observation.SiteID != 91 {
		t.Fatalf("observation mapping = %#v, ok=%t", observation.Observation, ok)
	}
}

func TestEdgeTelemetryDropsUnknownLocalSiteID(t *testing.T) {
	event := edgeTelemetryEvent{Kind: "retention", Retention: accountRetentionCompletionEvent{SiteID: 404}}
	if _, ok := edgeTelemetryEventSiteID(event, map[int64]edgeSiteIdentity{3: {centralID: 91}}); ok {
		t.Fatal("unknown local site ID was accepted")
	}
}

func TestEdgeEventSpoolUsesIndependentKeyAcrossReenrollment(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	var first edgeEventStore
	if err := first.initWithRawKey(dir, key, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.close() })
	if err := first.add(NodeRequestEvent{SiteID: 1, Host: "media.example.test", Method: "GET", Path: "/Sessions/Playing", Priority: nodeEventPriorityCritical, StatusCode: 200, RecordedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := first.close(); err != nil {
		t.Fatal(err)
	}
	var restored edgeEventStore
	if err := restored.initWithRawKey(dir, key, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.close() })
	if len(restored.snapshot()) != 1 {
		t.Fatal("event spool did not survive an agent token change")
	}
}

func TestEdgeEventQueueRetainsCriticalEventsWhenFull(t *testing.T) {
	var store edgeEventStore
	for i := 0; i < edgeEventQueueLimit; i++ {
		if err := store.add(NodeRequestEvent{SiteID: 1, Host: "media.example.test", Method: "GET", Path: "/api/Items", ResourceCategory: requestLogCategoryAPI, StatusCode: 200, RecordedAtMS: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.add(NodeRequestEvent{SiteID: 1, Host: "media.example.test", Method: "POST", Path: "/Sessions/Playing/Progress", ResourceCategory: requestLogCategoryPlaybackSync, StatusCode: 204, RecordedAtMS: edgeEventQueueLimit + 1}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	foundCritical := false
	for _, event := range store.items {
		if event.ResourceCategory == requestLogCategoryPlaybackSync {
			foundCritical = true
			break
		}
	}
	if !foundCritical {
		t.Fatal("critical playback event was dropped when queue was full")
	}
}

func TestEdgeObserverMarksReplayEventsCritical(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	runtime := &edgeAgentRuntime{}
	if err := runtime.events.initWithRawKey(dir, key, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.close() })
	handler := runtime.observe(map[string]int64{"media.example.test": 7}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "https://media.example.test/Sessions/Playing", strings.NewReader(`{"ItemId":"1"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	events := runtime.events.snapshot()
	if len(events) != 1 || events[0].Priority != nodeEventPriorityCritical {
		t.Fatalf("observer event priority = %#v, want critical", events)
	}
}

func TestEdgeObserverDoesNotReplayStructuredPlaybackSync(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	runtime := &edgeAgentRuntime{}
	if err := runtime.events.initWithRawKey(dir, key, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.events.close() })
	runtime.structuredPlaybackEvents.Store(true)
	const body = `{"ItemId":"item-1","PlaySessionId":"session-1"}`
	var upstreamBody string
	handler := runtime.observe(map[string]int64{"media.example.test": 7}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		upstreamBody = string(data)
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "https://media.example.test/Sessions/Playing/Progress", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("observer response status = %d, want %d", response.Code, http.StatusNoContent)
	}
	if upstreamBody != body {
		t.Fatalf("upstream body = %q, want %q", upstreamBody, body)
	}
	if events := runtime.events.snapshot(); len(events) != 0 {
		t.Fatalf("structured playback request generated replay events: %#v", events)
	}
}

func TestEdgeAgentHealthProbeBypassesRouteAssignment(t *testing.T) {
	runtime := &edgeAgentRuntime{}
	probeSecret := []byte("probe-secret")
	handler := runtime.observe(map[string]int64{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Meridian-Node", "edge-node")
		w.WriteHeader(http.StatusOK)
	}), probeSecret)

	request := httptest.NewRequest(http.MethodGet, "https://unassigned.example.test/.well-known/meridian-agent-health", nil)
	request.Header.Set("X-Meridian-Probe", encodeRuntimeKey(probeSecret))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("health probe status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("X-Meridian-Node"); got != "edge-node" {
		t.Fatalf("health probe node header = %q, want edge-node", got)
	}
}

func TestEdgeAgentHealthProbeRequiresSecret(t *testing.T) {
	handler := (&edgeAgentRuntime{}).observe(map[string]int64{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("unauthorized health probe reached router")
	}), []byte("probe-secret"))
	request := httptest.NewRequest(http.MethodGet, "https://unassigned.example.test/.well-known/meridian-agent-health", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("health probe status = %d, want %d", response.Code, http.StatusNotFound)
	}
}

func TestScheduledProbeUsesWireProbeSecret(t *testing.T) {
	probeSecret := make([]byte, sha256.Size)
	if _, err := rand.Read(probeSecret); err != nil {
		t.Fatal(err)
	}
	const nodeGUID = "scheduled-probe-node"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("X-Meridian-Probe"), encodeRuntimeKey(probeSecret); got != want {
			t.Fatalf("probe header=%q, want %q", got, want)
		}
		w.Header().Set("X-Meridian-Node", nodeGUID)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	certificate, err := x509.ParseCertificate(server.TLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	host := "127.0.0.1"
	if len(certificate.DNSNames) > 0 {
		host = certificate.DNSNames[0]
	}
	address, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	node := ControlNode{GUID: nodeGUID, Address: address, DNSPublish: "v4", Port: port}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	// This test isolates wire-authentication behavior with a loopback listener;
	// DNS publication rejects loopback addresses, so exercise the production
	// single-address TLS probe directly rather than the public-address selector.
	if err := probeScheduledNodeAtAddress(context.Background(), node, host, probeSecret, roots, address); err != nil {
		t.Fatalf("scheduled probe failed: %v", err)
	}
}

func TestNodeProbeSecretWireRoundTrip(t *testing.T) {
	plaintext, err := newNodeProbeSecret()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := decodeNodeProbeSecret(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != sha256.Size {
		t.Fatalf("decoded probe secret length=%d, want %d", len(raw), sha256.Size)
	}
	wire := encodeRuntimeKey(raw)
	decoded, err := edgeDecodeKey(wire)
	if err != nil || len(decoded) != sha256.Size || string(decoded) != string(raw) {
		t.Fatalf("probe secret wire round trip failed: len=%d err=%v", len(decoded), err)
	}
}

func TestEdgeEventSpoolCorruptionCanBeQuarantined(t *testing.T) {
	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "events")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(spoolDir, "events.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"nonce":"bad","ciphertext":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	var store edgeEventStore
	if err := store.initWithRawKey(spoolDir, key, nil); err == nil {
		t.Fatal("corrupt spool unexpectedly loaded")
	}
	if err := quarantineEventSpool(path); err != nil {
		t.Fatal(err)
	}
	if err := store.initWithRawKey(spoolDir, key, nil); err != nil {
		t.Fatalf("reinitialize after quarantine: %v", err)
	}
	t.Cleanup(func() { _ = store.close() })
}

func TestBuildNodeInstallCommandUsesControllerInstaller(t *testing.T) {
	command := buildNodeInstallCommand("https://panel.example.test:9090", "token")
	if strings.Contains(command, "raw.githubusercontent.com") || strings.Contains(command, "/main/") {
		t.Fatalf("installer command still uses mutable GitHub main: %s", command)
	}
	if !strings.Contains(command, "https://panel.example.test:9090/api/agent/install.sh") {
		t.Fatalf("installer command does not use controller endpoint: %s", command)
	}
}

func TestEdgeProxyRewritesAndServesDynamicPlaybackBackend(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Items/1/PlaybackInfo" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"MediaSources":[{"DirectStreamUrl":"https://cdn.example.com/movie.mp4?sig=edge-secret"}]}`)
	}))
	defer upstream.Close()
	captures := make(chan redirectRuntimeDialCapture, 1)
	runtime := &edgeAgentRuntime{
		stateDir: t.TempDir(),
		resolver: dynamicIPResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
		}),
		transport: redirectRuntimeFactory(captures, func(*http.Request) string {
			return "HTTP/1.1 200 OK\r\nContent-Type: video/mp4\r\nContent-Length: 8\r\n\r\nedge-ok!"
		}),
	}
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "edge-node", HTTPSPort: 9090, DynamicKey: testEdgeRuntimeKey(t),
		Routes: []AgentSiteRoute{{
			SiteID: 51, Host: "dynamic.example.test", TargetURL: upstream.URL, PlaybackMode: "direct",
			Site: Site{Name: "dynamic", PublicHost: "dynamic.example.test", IngressMode: ingressModeHost,
				TargetURL: upstream.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]",
				UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth},
			FailoverTargets: "[]", StreamHostsRaw: "[]",
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	playbackInfo := httptest.NewRecorder()
	bundle.handler.ServeHTTP(playbackInfo, httptest.NewRequest(http.MethodGet, "https://dynamic.example.test/Items/1/PlaybackInfo", nil))
	body := playbackInfo.Body.String()
	if playbackInfo.Code != http.StatusOK || strings.Contains(body, "cdn.example.com") || strings.Contains(body, "edge-secret") {
		t.Fatalf("dynamic backend leaked: status=%d body=%s", playbackInfo.Code, body)
	}
	start := strings.Index(body, dynamicRoutePrefix)
	if start < 0 {
		t.Fatalf("PlaybackInfo has no dynamic capability: %s", body)
	}
	end := strings.IndexByte(body[start:], '"')
	if end < 0 {
		t.Fatalf("dynamic capability is not JSON-delimited: %s", body)
	}
	media := httptest.NewRecorder()
	bundle.handler.ServeHTTP(media, httptest.NewRequest(http.MethodGet, "https://dynamic.example.test"+body[start:start+end], nil))
	if media.Code != http.StatusOK || media.Body.String() != "edge-ok!" {
		t.Fatalf("dynamic media = %d %q", media.Code, media.Body.String())
	}
	select {
	case capture := <-captures:
		if capture.err != nil || capture.address != "1.1.1.1:443" || capture.request.URL.RequestURI() != "/movie.mp4?sig=edge-secret" {
			t.Fatalf("dynamic edge request = %#v", capture)
		}
	case <-time.After(time.Second):
		t.Fatal("dynamic edge request did not use the pinned transport")
	}
}

func TestEdgeProxyReusesPrimaryPlaybackAndHeaderPolicies(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Origin-Secret") != "configured" {
			t.Errorf("primary request missing runtime header")
		}
		_, _ = io.WriteString(w, "api")
	}))
	defer api.Close()
	playback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Origin-Secret") != "" {
			t.Errorf("origin-bound header leaked to playback authority")
		}
		_, _ = io.WriteString(w, "media")
	}))
	defer playback.Close()
	runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
	config := AgentRuntimeConfig{
		SchemaVersion: 1, NodeGUID: "edge-node", HTTPSPort: 9090, DynamicKey: testEdgeRuntimeKey(t),
		Routes: []AgentSiteRoute{{
			SiteID: 41, Host: "edge.example.test", TargetURL: api.URL, PlaybackTargetURL: playback.URL, PlaybackMode: "direct",
			Headers: map[string][]string{"X-Origin-Secret": {"configured"}},
			Site: Site{Name: "edge", PublicHost: "edge.example.test", IngressMode: ingressModeHost,
				TargetURL: api.URL, PlaybackTargetURL: playback.URL, PlaybackMode: "direct", MainVideoStreamMode: "proxy",
				StreamHosts: "[]", UAMode: passthroughUAMode, ClientIPMode: clientIPModeBoth},
			FailoverTargets: "[]", StreamHostsRaw: "[]",
		}},
	}
	bundle, err := buildEdgeProxy(config, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	for _, test := range []struct{ path, want string }{
		{path: "/Items/abc", want: "api"},
		{path: "/Videos/abc/file", want: "media"},
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://edge.example.test"+test.path, nil)
		bundle.handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Body.String() != test.want {
			t.Fatalf("%s = %d %q, want %q", test.path, response.Code, response.Body.String(), test.want)
		}
	}
	events := runtime.events.snapshot()
	if len(events) != 2 || events[0].SiteID != 41 || events[1].SiteID != 41 {
		t.Fatalf("central Agent events = %#v", events)
	}
	if events[0].ResourceCategory != requestLogCategoryMetadata || events[1].ResourceCategory != requestLogCategoryStream || events[1].BackendAddress == "" {
		t.Fatalf("Agent did not preserve proxy log classification/backend: %#v", events)
	}
}

func TestDerivedNodeRuntimeKeysAreStableAndNodeScoped(t *testing.T) {
	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	first := deriveNodeRuntimeKey(master, "node-a", "dynamic-routes")
	second := deriveNodeRuntimeKey(master, "node-a", "dynamic-routes")
	other := deriveNodeRuntimeKey(master, "node-b", "dynamic-routes")
	if len(first) != 32 || string(first) != string(second) || string(first) == string(other) {
		t.Fatalf("derived keys are not stable and node-scoped")
	}
}

func TestBuildAgentConfigCarriesCompleteDynamicSiteWithoutNestedQueryDeadlock(t *testing.T) {
	app := newTestApp(t)
	app.dynamicRouteKey = make([]byte, 32)
	if _, err := rand.Read(app.dynamicRouteKey); err != nil {
		t.Fatal(err)
	}
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsServer.Close()
	certificate := tlsServer.TLS.Certificates[0]
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	tlsDir := t.TempDir()
	certFile, keyFile := filepath.Join(tlsDir, "fullchain.pem"), filepath.Join(tlsDir, "privkey.pem")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	app.panelCertificates = &panelCertificateManager{certFile: certFile, keyFile: keyFile, edgeCertFile: certFile, edgeKeyFile: keyFile, accountDir: tlsDir}
	now := time.Now()
	node, enrollment, err := app.db.CreateControlNode(NodeCreateInput{Name: "edge", Address: "203.0.113.10", Port: 9090}, now)
	if err != nil {
		t.Fatal(err)
	}
	edgeCertFile, edgeKeyFile, err := app.panelCertificates.nodeEdgeTLSPaths(node.GUID)
	if err != nil {
		t.Fatal(err)
	}
	if err := installCertificatePairAtomic(edgeCertFile, edgeKeyFile, certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})); err != nil {
		t.Fatal(err)
	}
	_, token, err := app.db.EnrollControlNode(enrollment, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.RecordNodeReport(token, NodeReport{BootID: "boot", Sequence: 1, InterfaceName: "eth0"}, now); err != nil {
		t.Fatal(err)
	}
	site, err := app.db.CreateSiteRecord(Site{
		Name: "dynamic", PublicHost: "dynamic.example.test", IngressMode: ingressModeHost, TargetURL: "https://origin.example.test",
		PlaybackMode: "direct", MainVideoStreamMode: "proxy", StreamHosts: "[]", UAMode: passthroughUAMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.SaveSiteNodeSchedule(site.ID, true, "fixed", node.ID, now); err != nil {
		t.Fatal(err)
	}
	result := make(chan AgentRuntimeConfig, 1)
	errorsCh := make(chan error, 1)
	go func() {
		config, buildErr := app.buildAgentConfig(token, now.Add(time.Second))
		if buildErr != nil {
			errorsCh <- buildErr
			return
		}
		result <- config
	}()
	select {
	case err := <-errorsCh:
		t.Fatal(err)
	case config := <-result:
		if len(config.Routes) != 1 || config.DynamicKey == "" {
			t.Fatalf("incomplete runtime config: %#v", config)
		}
		decodedProbe, decodeErr := edgeDecodeKey(config.ProbeSecret)
		if decodeErr != nil || len(decodedProbe) != sha256.Size {
			t.Fatalf("Agent config probe secret is not a 32-byte wire key: len=%d err=%v", len(decodedProbe), decodeErr)
		}
		// Exercise the same wire envelope through the production Agent runtime,
		// rather than only decoding a hand-built value. A free listener port keeps
		// this Controller -> Config -> Agent regression test hermetic.
		port := freePort(t)
		releasePort(port)
		config.HTTPSPort = port
		config.ConfigHash, err = agentConfigLegacyHash(config)
		if err != nil {
			t.Fatalf("recompute test config hash: %v", err)
		}
		runtime := &edgeAgentRuntime{stateDir: t.TempDir()}
		if err := runtime.apply(config); err != nil {
			runtime.close()
			t.Fatalf("current Agent rejected Controller config: %v", err)
		}
		runtime.close()
	case <-time.After(3 * time.Second):
		t.Fatal("buildAgentConfig deadlocked while expanding routes")
	}
}
