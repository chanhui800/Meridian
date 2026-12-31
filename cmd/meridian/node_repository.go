package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/bits"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	nodeOnlineWindow                 = 45 * time.Second
	nodeEnrollmentLifetime           = 24 * time.Hour
	autoNodeQuotaHysteresisRatio     = 0.15
	autoNodeUnlimitedHysteresisBytes = int64(50) << 30
)

var (
	errNodeNotFound          = errors.New("node not found")
	errNodeNameConflict      = errors.New("node name already exists")
	errInvalidNodeToken      = errors.New("invalid or expired node token")
	errInvalidAgentToken     = errors.New("invalid agent token")
	errStaleAgentSession     = errors.New("stale agent session; fetch a fresh agent configuration")
	errManualNodeUnavailable = errors.New("manual node is unavailable")
	errOfflineCalibration    = errors.New("节点已离线，请等待 Agent 恢复上报后再校准已用量")
	errPersistentJWTRequired = errors.New("Agent nodes require a persistent JWT_SECRET")
)

type ControlNode struct {
	ID                int64                  `json:"id"`
	GUID              string                 `json:"guid"`
	Name              string                 `json:"name"`
	IconName          string                 `json:"icon_name"`
	IconURL           string                 `json:"icon_url"`
	Address           string                 `json:"address"`
	AddressV4         string                 `json:"address_v4"`
	AddressV6         string                 `json:"address_v6"`
	AddressV6Source   string                 `json:"address_v6_source,omitempty"`
	DNSPublish        string                 `json:"dns_publish"`
	NetAddresses      []NodeNetAddress       `json:"net_addresses,omitempty"`
	NetworkInterfaces []NodeNetworkInterface `json:"network_interfaces,omitempty"`
	// AddressSource records where the IPv4 address came from: "manual" when an
	// operator entered it, "enrollment" when the Agent's registration request
	// supplied it, or "report" when an authenticated heartbeat supplied it. The
	// panel surfaces inferred addresses so they are reviewed before DNS use.
	AddressSource               string   `json:"address_source"`
	Port                        int      `json:"port"`
	Enabled                     bool     `json:"enabled"`
	Priority                    int      `json:"priority"`
	TrafficQuota                int64    `json:"traffic_quota"`
	TrafficManualOffset         int64    `json:"traffic_manual_offset_bytes"`
	BillingMode                 string   `json:"billing_mode"`
	BillingInterfaces           []string `json:"billing_interfaces"`
	ResetDay                    int      `json:"reset_day"`
	CycleStartedAtMS            int64    `json:"cycle_started_at_ms"`
	PeriodRXBytes               int64    `json:"period_rx_bytes"`
	PeriodTXBytes               int64    `json:"period_tx_bytes"`
	LifetimeRXBytes             int64    `json:"lifetime_rx_bytes"`
	LifetimeTXBytes             int64    `json:"lifetime_tx_bytes"`
	InterfaceName               string   `json:"interface_name"`
	AgentVersion                string   `json:"agent_version"`
	DesiredConfigHash           string   `json:"desired_config_hash"`
	ConfigDirty                 bool     `json:"config_dirty"`
	AppliedConfigHash           string   `json:"applied_config_hash"`
	ConfigRevision              int64    `json:"config_revision"`
	DesiredConfigRevision       int64    `json:"desired_config_revision"`
	AppliedConfigRevision       int64    `json:"applied_config_revision"`
	AgentApplyError             string   `json:"agent_apply_error"`
	AgentApplyErrorAtMS         int64    `json:"agent_apply_error_at_ms"`
	AgentApplyFailures          int64    `json:"agent_apply_failures"`
	AgentListenerError          string   `json:"agent_listener_error"`
	UninstallPending            bool     `json:"uninstall_pending"`
	UninstallRequestedAtMS      int64    `json:"uninstall_requested_at_ms,omitempty"`
	DeletionPending             bool     `json:"deletion_pending"`
	EventSpoolError             string   `json:"event_spool_error"`
	EventQueueDepth             int      `json:"event_queue_depth"`
	EventDropped                int64    `json:"event_dropped"`
	CacheClearGeneration        int64    `json:"cache_clear_generation"`
	CacheClearAppliedGeneration int64    `json:"cache_clear_applied_generation"`
	EnrolledAtMS                int64    `json:"enrolled_at_ms"`
	LastSeenAtMS                int64    `json:"last_seen_at_ms"`
	CreatedAtMS                 int64    `json:"created_at_ms"`
	UpdatedAtMS                 int64    `json:"updated_at_ms"`
	Status                      string   `json:"status"`
	TrafficUsed                 int64    `json:"traffic_used"`
	TrafficRemaining            int64    `json:"traffic_remaining"`
	MeridianTrafficBytes        int64    `json:"meridian_traffic_bytes"`
	OtherTrafficBytes           int64    `json:"other_traffic_bytes"`
	MeridianSharePercent        float64  `json:"meridian_share_percent"`
	OtherSharePercent           float64  `json:"other_share_percent"`
	CurrentDownloadBPS          float64  `json:"current_download_bps"`
	CurrentUploadBPS            float64  `json:"current_upload_bps"`
	NICRateValid                bool     `json:"nic_rate_valid"`
	EnrollmentAvailable         bool     `json:"enrollment_available"`
	Depleted                    bool     `json:"depleted"`
	Active                      bool     `json:"active"`

	lastRawRXBytes        int64
	lastRawTXBytes        int64
	lastBootID            string // counter epoch (kernel boot + interface)
	lastReportSessionID   string
	activeAgentSessionID  string
	agentSessionEpoch     int64
	agentLeaseID          string
	lastSequence          int64
	enrollmentTokenHash   string
	agentTokenHash        string
	uninstallRequestID    string
	deletionPending       bool
	enrollmentExpiresMS   int64
	probeSecretCiphertext string
}

type NodeSchedulerSettings struct {
	Mode         string `json:"mode"`
	ManualNodeID int64  `json:"manual_node_id"`
	ActiveNodeID int64  `json:"active_node_id"`
	UpdatedAtMS  int64  `json:"updated_at_ms"`
}

type NodeControlSnapshot struct {
	Nodes         []ControlNode            `json:"nodes"`
	Scheduler     NodeSchedulerSettings    `json:"scheduler"`
	AgentSecurity AgentSecurityDiagnostics `json:"agent_security"`
	HostTraffic   *HostTrafficState        `json:"host_traffic,omitempty"`
}

// AgentSecurityDiagnostics contains bounded, aggregate counters for report
// authorization failures. It intentionally excludes tokens, headers and site
// payloads so the diagnostics response is safe for administrators to inspect.
type AgentSecurityDiagnostics struct {
	RejectedTotal  uint64 `json:"rejected_total"`
	RequestEvent   uint64 `json:"request_event"`
	SiteStat       uint64 `json:"site_stat"`
	MediaCount     uint64 `json:"media_count"`
	Retention      uint64 `json:"retention"`
	Observation    uint64 `json:"observation"`
	LastRejectedAt string `json:"last_rejected_at,omitempty"`
}

type NodeCreateInput struct {
	Name                     string
	IconName                 string
	IconURL                  string
	Address                  string
	AddressV4                string
	AddressV6                string
	DNSPublish               string
	Port                     int
	Priority                 int
	TrafficQuota             int64
	BillingMode              string
	BillingInterfaces        []string
	ResetDay                 int
	TrafficManualOffsetBytes int64
	CalibratedUsedBytes      *int64
	ExpectedCycleStartMS     *int64 `json:"expected_cycle_start_ms,omitempty"`
}

type NodeReport struct {
	BootID           string `json:"boot_id"`
	ReportSessionID  string `json:"report_session_id,omitempty"`
	SessionEpoch     int64  `json:"session_epoch,omitempty"`
	AgentLeaseID     string `json:"agent_lease_id,omitempty"`
	CounterEpoch     string `json:"counter_epoch,omitempty"`
	SiteCounterEpoch string `json:"site_counter_epoch,omitempty"`
	Sequence         int64  `json:"sequence"`
	// TelemetrySequence is shared by the full and lightweight report channels.
	// It lets the Controller reject a delayed sample from either channel.
	TelemetrySequence             int64                    `json:"telemetry_sequence,omitempty"`
	SampledAtMS                   int64                    `json:"sampled_at_ms,omitempty"`
	InterfaceName                 string                   `json:"interface_name"`
	NICCounters                   []nicDeviceCounter       `json:"nic_counters,omitempty"`
	NetAddresses                  []NodeNetAddress         `json:"net_addresses,omitempty"`
	NetworkInterfaces             []NodeNetworkInterface   `json:"network_interfaces,omitempty"`
	RXBytes                       int64                    `json:"rx_bytes"`
	TXBytes                       int64                    `json:"tx_bytes"`
	AgentVersion                  string                   `json:"agent_version"`
	AppliedConfigHash             string                   `json:"applied_config_hash"`
	AppliedConfigRevision         int64                    `json:"applied_config_revision,omitempty"`
	ClientAccessRevision          int64                    `json:"client_access_revision,omitempty"`
	ClientAccessHash              string                   `json:"client_access_hash,omitempty"`
	ClientAccessAttemptedRevision int64                    `json:"client_access_attempted_revision,omitempty"`
	ClientAccessError             string                   `json:"client_access_error,omitempty"`
	WatchBanRevision              int64                    `json:"watch_ban_revision,omitempty"`
	WatchBanHash                  string                   `json:"watch_ban_hash,omitempty"`
	ApplyError                    string                   `json:"apply_error,omitempty"`
	ApplyErrorAtMS                int64                    `json:"apply_error_at_ms,omitempty"`
	ApplyFailures                 int64                    `json:"apply_failures,omitempty"`
	ListenerError                 string                   `json:"listener_error"`
	EventSpoolError               string                   `json:"event_spool_error,omitempty"`
	EventQueueDepth               int                      `json:"event_queue_depth,omitempty"`
	EventDropped                  int64                    `json:"event_dropped,omitempty"`
	CacheClearGeneration          int64                    `json:"cache_clear_generation,omitempty"`
	SiteStats                     []NodeSiteStat           `json:"site_stats,omitempty"`
	MediaCounts                   []NodeMediaCount         `json:"media_counts,omitempty"`
	Retention                     []NodeRetentionStatus    `json:"retention,omitempty"`
	Observations                  []NodeDynamicObservation `json:"observations,omitempty"`
	UserIdentities                []NodeUserIdentity       `json:"user_identities,omitempty"`
	Events                        []NodeRequestEvent       `json:"events,omitempty"`
}

type NodeNetAddress struct {
	Family    string `json:"family"`
	Address   string `json:"address"`
	Interface string `json:"interface,omitempty"`
}

// NodeNetworkInterface reports only an interface name and supported address
// families. Local/private addresses remain on the Agent and are never exposed
// through the Controller API.
type NodeNetworkInterface struct {
	Name string `json:"name"`
	IPv4 bool   `json:"ipv4"`
	IPv6 bool   `json:"ipv6"`
}

// NodeLiveReport is the lightweight runtime sample used by the dashboard.
// It carries only process-stable per-site counters; the full NodeReport remains
// responsible for site state, media, observations, events, and persistence.
type NodeLiveReport struct {
	ReportSessionID   string                `json:"report_session_id"`
	SessionEpoch      int64                 `json:"session_epoch,omitempty"`
	AgentLeaseID      string                `json:"agent_lease_id,omitempty"`
	CounterEpoch      string                `json:"counter_epoch,omitempty"`
	Sequence          int64                 `json:"sequence"`
	TelemetrySequence int64                 `json:"telemetry_sequence,omitempty"`
	SampledAtMS       int64                 `json:"sampled_at_ms"`
	InterfaceName     string                `json:"interface_name,omitempty"`
	NICCounters       []nicDeviceCounter    `json:"nic_counters,omitempty"`
	RXBytes           int64                 `json:"rx_bytes,omitempty"`
	TXBytes           int64                 `json:"tx_bytes,omitempty"`
	NICDownloadBPS    float64               `json:"nic_download_bps,omitempty"`
	NICUploadBPS      float64               `json:"nic_upload_bps,omitempty"`
	NICRateValid      bool                  `json:"nic_rate_valid,omitempty"`
	SiteStats         []NodeLiveSiteTraffic `json:"site_stats,omitempty"`
}

type NodeLiveSiteTraffic struct {
	SiteID                  int64   `json:"site_id"`
	Host                    string  `json:"host"`
	CumulativeBytesIn       int64   `json:"cumulative_bytes_in"`
	CumulativeBytesOut      int64   `json:"cumulative_bytes_out"`
	CumulativeCacheBytesOut int64   `json:"cumulative_cache_bytes_out,omitempty"`
	Requests                int64   `json:"requests"`
	CounterEpoch            uint64  `json:"counter_epoch,omitempty"`
	DownloadBPS             float64 `json:"download_bps,omitempty"`
	UploadBPS               float64 `json:"upload_bps,omitempty"`
	RateValid               bool    `json:"rate_valid,omitempty"`
	SampledAtMS             int64   `json:"sampled_at_ms,omitempty"`
	AgentSampledAtMS        int64   `json:"-"`
	ReceivedAtMS            int64   `json:"-"`
	RateReceivedAtMS        int64   `json:"-"`
	CounterDomain           uint64  `json:"-"`
}

// NodeReportResult keeps the protocol acknowledgement tied to the exact
// validation/commit decision made by the controller. Handlers must not infer
// ACKs from their original request slice after invalid events are filtered.
type NodeReportResult struct {
	Node                         ControlNode
	AcceptedSiteIDs              []int64
	DiscardedSiteIDs             []int64
	AcceptedMediaSiteIDs         []int64
	DiscardedMediaSiteIDs        []int64
	AcceptedRetentionSiteIDs     []int64
	DiscardedRetentionSiteIDs    []int64
	AcceptedObservationSiteIDs   []int64
	DiscardedObservationSiteIDs  []int64
	AcceptedUserIdentitySiteIDs  []int64
	DiscardedUserIdentitySiteIDs []int64
	AcceptedEventIDs             []int64
	AcceptedEventUIDs            []string
	DiscardedEventIDs            []int64
	DiscardedEventUIDs           []string
}

type NodeSiteStat struct {
	// SiteID is the Controller-stable identity. Host is retained for protocol
	// compatibility and must agree with SiteID when both are supplied.
	SiteID                  int64  `json:"site_id,omitempty"`
	Host                    string `json:"host"`
	RequestCount            int64  `json:"request_count"`
	LastRequestAtMS         int64  `json:"last_request_at_ms"`
	LastStatus              int    `json:"last_status"`
	BytesIn                 int64  `json:"bytes_in"`
	BytesOut                int64  `json:"bytes_out"`
	CacheBytesOut           int64  `json:"cache_bytes_out,omitempty"`
	CumulativeBytesIn       int64  `json:"cumulative_bytes_in"`
	CumulativeBytesOut      int64  `json:"cumulative_bytes_out"`
	CumulativeCacheBytesOut int64  `json:"cumulative_cache_bytes_out,omitempty"`
	CacheSizeBytes          int64  `json:"cache_size_bytes,omitempty"`
	// CacheSizeValid distinguishes a failed cache directory read from a real
	// zero-byte cache. Older Agents omit the field and therefore never erase a
	// previously known Controller value by reporting an unknown size.
	CacheSizeValid bool `json:"cache_size_valid,omitempty"`
	// CounterEpoch changes when an Agent recreates a retired site counter. It
	// lets the Controller distinguish an A→B→A route transition from a
	// monotonic continuation of the old cumulative values.
	CounterEpoch uint64 `json:"counter_epoch,omitempty"`
	// Final marks the last snapshot for a route removed from an Agent bundle.
	// The Controller retires only that node's drain generation after accepting it.
	Final bool `json:"final,omitempty"`
}

type NodeMediaCount struct {
	SiteID       int64 `json:"site_id"`
	MovieCount   int64 `json:"movie_count"`
	SeriesCount  int64 `json:"series_count"`
	EpisodeCount int64 `json:"episode_count"`
	ObservedAtMS int64 `json:"observed_at_ms"`
}

type NodeRetentionStatus struct {
	SiteID              int64 `json:"site_id"`
	ExpectedStartedAtMS int64 `json:"expected_started_at_ms"`
	CompletedAtMS       int64 `json:"completed_at_ms"`
	Done                bool  `json:"done"`
}

type NodeDynamicObservation struct {
	SiteID             int64  `json:"site_id"`
	CanonicalAuthority string `json:"canonical_authority"`
	Source             string `json:"source"`
	Decision           string `json:"decision"`
	ReasonCode         string `json:"reason_code"`
	ObservedAtMS       int64  `json:"observed_at_ms"`
}

type NodeUserIdentity struct {
	SiteID       int64  `json:"site_id"`
	SourceKey    string `json:"source_key,omitempty"`
	UserID       string `json:"user_id"`
	UserName     string `json:"user_name"`
	ObservedAtMS int64  `json:"observed_at_ms"`
}

type NodeRequestEvent struct {
	RequestDiagnostics
	EventUID                string `json:"event_uid,omitempty"`
	EventID                 int64  `json:"event_id"`
	SiteID                  int64  `json:"site_id"`
	Host                    string `json:"host"`
	Method                  string `json:"method"`
	Path                    string `json:"path"`
	Query                   string `json:"query,omitempty"`
	StatusCode              int    `json:"status_code"`
	ClientIP                string `json:"client_ip,omitempty"`
	UserAgent               string `json:"user_agent,omitempty"`
	UserName                string `json:"user_name,omitempty"`
	UserID                  string `json:"user_id,omitempty"`
	SourceKey               string `json:"source_key,omitempty"`
	SourceName              string `json:"source_name,omitempty"`
	Authorization           string `json:"authorization,omitempty"`
	Body                    string `json:"body,omitempty"`
	ContentType             string `json:"content_type,omitempty"`
	ContentEncoding         string `json:"content_encoding,omitempty"`
	ResponseBody            string `json:"response_body,omitempty"`
	ResponseContentType     string `json:"response_content_type,omitempty"`
	ResponseContentEncoding string `json:"response_content_encoding,omitempty"`
	RecordedAtMS            int64  `json:"recorded_at_ms"`
	TimelineAtMS            *int64 `json:"timeline_at_ms,omitempty"`
	ResourceCategory        string `json:"resource_category,omitempty"`
	UpstreamUserAgent       string `json:"upstream_user_agent,omitempty"`
	BackendAddress          string `json:"backend_address,omitempty"`
	InboundColo             string `json:"inbound_colo,omitempty"`
	OutboundColo            string `json:"outbound_colo,omitempty"`
	SkipRequestLog          bool   `json:"skip_request_log,omitempty"`
	Priority                string `json:"priority,omitempty"`
	// WatchHistory carries a fully parsed playback event from an Agent.  It is
	// used when the Agent has no durable Controller database to run the normal
	// request-body parser against.
	WatchHistory *watchHistoryEvent `json:"watch_history,omitempty"`
}

const (
	nodeEventPriorityCritical   = "critical"
	nodeEventPriorityBestEffort = "best_effort"
)

// Metadata responses from Emby-compatible backends can include provider and
// image fields large enough to exceed the old 8 KiB event cap. Keep the event
// bounded, but leave enough room for a complete item response.
const maxNodeRequestEventBodyBytes = 8 << 10
const maxNodeRequestEventResponseBodyBytes = 64 << 10
const maxAgentReportBodyBytes = 2 << 20
const maxAgentLiveReportBodyBytes = 256 << 10

// Leave headroom below the Controller's hard 2 MiB limit so an event batch is
// accepted consistently by both the JSON HTTP fallback and WebSocket path.
const targetAgentReportBytes = 1536 << 10
const maxNodeRequestEventsPerReport = 128
const maxNodeTelemetryItemsPerReport = 128
const maxNodeSiteStatsPerReport = 512

func newNodeToken() (string, error) {
	value := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func hashNodeToken(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func normalizeNetworkInterfaceName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > 15 || value == "." || value == ".." || strings.Contains(value, "..") || strings.EqualFold(value, "metadata") {
		return "", errors.New("invalid network interface name")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return "", errors.New("invalid network interface name")
		}
		if !isAlphaNum && c != '.' && c != '_' && c != ':' && c != '@' && c != '-' {
			return "", errors.New("invalid network interface name")
		}
	}
	return value, nil
}

func normalizeReportedNetworkInterfaces(interfaces []NodeNetworkInterface) []NodeNetworkInterface {
	if len(interfaces) == 0 {
		return []NodeNetworkInterface{}
	}
	byName := make(map[string]NodeNetworkInterface, len(interfaces))
	for _, iface := range interfaces {
		name, err := normalizeNetworkInterfaceName(iface.Name)
		if err != nil || name == "" || (!iface.IPv4 && !iface.IPv6) {
			continue
		}
		value := byName[name]
		value.Name = name
		value.IPv4 = value.IPv4 || iface.IPv4
		value.IPv6 = value.IPv6 || iface.IPv6
		byName[name] = value
	}
	values := make([]NodeNetworkInterface, 0, len(byName))
	for _, iface := range byName {
		values = append(values, iface)
	}
	sort.Slice(values, func(i, j int) bool { return values[i].Name < values[j].Name })
	if len(values) > 64 {
		values = values[:64]
	}
	return values
}

func normalizeNodeInput(input NodeCreateInput) (NodeCreateInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	var err error
	input.IconName, input.IconURL, err = normalizeNodeIconSelection(input.IconName, input.IconURL)
	if err != nil {
		return input, err
	}
	input.Address = strings.TrimSpace(input.Address)
	input.AddressV4 = strings.TrimSpace(input.AddressV4)
	input.AddressV6 = strings.TrimSpace(input.AddressV6)
	input.DNSPublish = strings.ToLower(strings.TrimSpace(input.DNSPublish))
	if input.DNSPublish == "" {
		input.DNSPublish = "auto"
	}
	if input.DNSPublish != "auto" && input.DNSPublish != "v4" && input.DNSPublish != "v6" {
		return input, errors.New("dns_publish must be auto, v4, or v6")
	}
	// The selected family may have no public address until the Agent checks in.
	// Save the policy now; DNS publication waits for that family's address, while
	// an explicit v4/v6 policy can already prepare its matching listener. Keep
	// non-empty family-specific addresses strictly checked.
	if input.AddressV4 != "" {
		ip := net.ParseIP(input.AddressV4)
		if ip == nil || ip.To4() == nil || !nodeAddressIsGlobalUnicast(ip) {
			return input, errors.New("address_v4 must be an IPv4 address")
		}
		input.AddressV4 = ip.To4().String()
	}
	if input.AddressV6 != "" {
		ip := net.ParseIP(input.AddressV6)
		if ip == nil || ip.To4() != nil || !nodeAddressIsGlobalUnicast(ip) {
			return input, errors.New("address_v6 must be an IPv6 address")
		}
		input.AddressV6 = ip.String()
	}
	if ip := net.ParseIP(input.Address); ip != nil {
		if nodeAddressIsGlobalUnicast(ip) {
			if ip.To4() != nil && input.AddressV4 == "" {
				input.AddressV4 = ip.To4().String()
			}
			if ip.To4() == nil && input.AddressV6 == "" {
				input.AddressV6 = ip.String()
			}
		}
	}
	// The browser supplies the controller's current port for new nodes. Keep a
	// 443 fallback for API callers that omit the optional convenience default.
	if input.Port == 0 {
		input.Port = 443
	}
	input.BillingMode = strings.ToLower(strings.TrimSpace(input.BillingMode))
	if input.BillingMode == "" {
		input.BillingMode = "outbound"
	}
	if input.Name == "" || len(input.Name) > 64 {
		return input, errors.New("node name must be 1-64 characters")
	}
	if len(input.Address) > 255 {
		return input, errors.New("node address is too long")
	}
	if input.Port < 1 || input.Port > 65535 {
		return input, errors.New("node port must be between 1 and 65535")
	}
	if input.Priority < 0 || input.Priority > 1000 {
		return input, errors.New("priority must be between 0 and 1000")
	}
	if input.TrafficQuota < 0 {
		return input, errors.New("traffic quota cannot be negative")
	}
	if input.ResetDay < 0 || input.ResetDay > 31 {
		return input, errors.New("reset day must be between 0 and 31")
	}
	if input.CalibratedUsedBytes != nil && *input.CalibratedUsedBytes < 0 {
		return input, errors.New("calibrated used bytes cannot be negative")
	}
	normalizedMode, modeErr := normalizeNICBillingMode(input.BillingMode, nicBillingModeOutbound)
	if modeErr != nil {
		return input, errors.New("billing mode must be outbound, inbound, bidirectional, or max")
	}
	input.BillingMode = normalizedMode
	normalizedIfaces, ifaceErr := normalizeBillingInterfacesList(input.BillingInterfaces)
	if ifaceErr != nil {
		return input, ifaceErr
	}
	input.BillingInterfaces = normalizedIfaces
	return input, nil
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func nodeCycleStart(now time.Time, resetDay, offsetMinutes int) int64 {
	if resetDay == 0 {
		return now.UnixMilli()
	}
	local := now.UTC().Add(time.Duration(offsetMinutes) * time.Minute)
	day := resetDay
	if max := daysInMonth(local.Year(), local.Month()); day > max {
		day = max
	}
	candidateLocal := time.Date(local.Year(), local.Month(), day, 0, 0, 0, 0, time.UTC)
	if local.Before(candidateLocal) {
		// Subtract from the first day: March 29/30 minus one month would
		// otherwise normalize a missing February date back into March.
		previous := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
		day = resetDay
		if max := daysInMonth(previous.Year(), previous.Month()); day > max {
			day = max
		}
		candidateLocal = time.Date(previous.Year(), previous.Month(), day, 0, 0, 0, 0, time.UTC)
	}
	return candidateLocal.Add(-time.Duration(offsetMinutes) * time.Minute).UnixMilli()
}

// prorateCrossCycleBytes attributes only the in-cycle fraction of a host NIC
// counter delta whose previous sample landed before the active billing cycle
// started (for example after an outage spanning midnight on the reset day).
// Lifetime counters still receive 100% of the raw delta.
func prorateCrossCycleBytes(delta, previousSeenMS, cycleStartMS, nowMS int64) int64 {
	if delta <= 0 || cycleStartMS <= 0 || previousSeenMS <= 0 || previousSeenMS >= cycleStartMS {
		return delta
	}
	if nowMS <= cycleStartMS {
		return 0
	}
	totalElapsed := nowMS - previousSeenMS
	inCycleElapsed := nowMS - cycleStartMS
	if totalElapsed <= 0 {
		return delta
	}
	if inCycleElapsed >= totalElapsed {
		return delta
	}
	// 0 < inCycleElapsed < totalElapsed, so the quotient fits in int64 even
	// when delta is saturated. Use the same exact cut for every minute bucket.
	// #nosec G115 -- delta, inCycleElapsed, and totalElapsed are all verified strictly positive above.
	hi, lo := bits.Mul64(uint64(delta), uint64(inCycleElapsed))
	allocated, _ := bits.Div64(hi, lo, uint64(totalElapsed))
	if allocated > math.MaxInt64 {
		return delta
	}
	return int64(allocated)
}

// rebaseActiveNodeCyclesForTimezoneTx aligns active nodes' cycle_started_at_ms
// when the operator changes ScheduleTimezone so shifting westward does not
// falsely look overdue and wipe mid-cycle usage and manual offsets.
func rebaseActiveNodeCyclesForTimezoneTx(tx *sql.Tx, oldOffsetMinutes, newOffsetMinutes int, now time.Time) error {
	if tx == nil || oldOffsetMinutes == newOffsetMinutes {
		return nil
	}
	rows, err := tx.Query("SELECT id, reset_day, cycle_started_at_ms FROM control_nodes WHERE reset_day > 0")
	if err != nil {
		return err
	}
	type rebaseTarget struct {
		id       int64
		newStart int64
	}
	targets := make([]rebaseTarget, 0)
	for rows.Next() {
		var id, started int64
		var resetDay int
		if err := rows.Scan(&id, &resetDay, &started); err != nil {
			_ = rows.Close()
			return err
		}
		oldStart := nodeCycleStart(now, resetDay, oldOffsetMinutes)
		newStart := nodeCycleStart(now, resetDay, newOffsetMinutes)
		if started >= oldStart && started != newStart {
			targets = append(targets, rebaseTarget{id: id, newStart: newStart})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	nowMS := now.UnixMilli()
	for _, target := range targets {
		if _, err := tx.Exec(`UPDATE control_nodes SET alert_cycle_id=COALESCE(alert_cycle_id,cycle_started_at_ms), cycle_started_at_ms=?, updated_at_ms=? WHERE id=?`,
			target.newStart, nowMS, target.id); err != nil {
			return err
		}
	}
	var hostResetDay int
	var hostStarted int64
	if err := tx.QueryRow("SELECT reset_day, cycle_started_at_ms FROM host_traffic_state WHERE id=1").Scan(&hostResetDay, &hostStarted); err == nil && hostResetDay > 0 {
		oldStart := nodeCycleStart(now, hostResetDay, oldOffsetMinutes)
		newStart := nodeCycleStart(now, hostResetDay, newOffsetMinutes)
		if hostStarted >= oldStart && hostStarted != newStart {
			if _, err := tx.Exec(`UPDATE host_traffic_state SET alert_cycle_id=COALESCE(alert_cycle_id,cycle_started_at_ms), cycle_started_at_ms=?, updated_at_ms=? WHERE id=1`, newStart, nowMS); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *DB) resetDueNodeCycles(now time.Time) error {
	settings := d.currentSystemSettings()
	rows, err := d.db.Query("SELECT id, reset_day, cycle_started_at_ms FROM control_nodes WHERE reset_day > 0")
	if err != nil {
		return err
	}
	type dueCycle struct{ id, start int64 }
	due := make([]dueCycle, 0)
	for rows.Next() {
		var id, started int64
		var resetDay int
		if err := rows.Scan(&id, &resetDay, &started); err != nil {
			_ = rows.Close()
			return err
		}
		start := nodeCycleStart(now, resetDay, settings.ScheduleTimezone)
		if started < start {
			due = append(due, dueCycle{id: id, start: start})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, cycle := range due {
		if _, err := d.db.Exec(`UPDATE control_nodes SET alert_cycle_id=NULL, period_rx_bytes=0, period_tx_bytes=0, period_proxy_rx=0, period_proxy_tx=0, traffic_manual_offset_bytes=0,
			cycle_started_at_ms=?, updated_at_ms=? WHERE id=? AND cycle_started_at_ms < ?`, cycle.start, now.UnixMilli(), cycle.id, cycle.start); err != nil {
			return err
		}
		if _, err := d.db.Exec(`UPDATE site_node_schedules SET agent_boot_id='',agent_request_count=0,agent_last_request_at_ms=0,agent_last_status=0
			WHERE desired_node_id=?`, cycle.id); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) CreateControlNode(input NodeCreateInput, now time.Time) (ControlNode, string, error) {
	if jwtSecretEphemeral {
		return ControlNode{}, "", errPersistentJWTRequired
	}
	input, err := normalizeNodeInput(input)
	if err != nil {
		return ControlNode{}, "", err
	}
	releaseIcon, err := d.lockNodeIconReference(input.IconURL)
	if err != nil {
		return ControlNode{}, "", err
	}
	defer releaseIcon()
	guid, err := newNodeToken()
	if err != nil {
		return ControlNode{}, "", err
	}
	enrollmentToken, err := newNodeToken()
	if err != nil {
		return ControlNode{}, "", err
	}
	probeSecret, err := newNodeProbeSecret()
	if err != nil {
		return ControlNode{}, "", err
	}
	probeSecretCiphertext, err := encryptNodeProbeSecretWithSecret(probeSecret, jwtSecret)
	if err != nil {
		return ControlNode{}, "", err
	}
	nowMS := now.UnixMilli()
	cycleStart := nodeCycleStart(now, input.ResetDay, d.currentSystemSettings().ScheduleTimezone)
	addressV6Source := ""
	if input.AddressV6 != "" {
		addressV6Source = nodeAddressSourceManual
	}
	manualOffset := input.TrafficManualOffsetBytes
	if input.CalibratedUsedBytes != nil {
		manualOffset = *input.CalibratedUsedBytes
	}
	// address_source is left to its column default here: a row created from the
	// panel always carries an operator-entered address.
	result, err := d.db.Exec(`INSERT INTO control_nodes
		(guid,name,icon_name,icon_url,address,address_v4,address_v6,address_v6_source,dns_publish,entry_mode,http_port,https_port,priority,traffic_quota,billing_mode,billing_interfaces,reset_day,traffic_manual_offset_bytes,cycle_started_at_ms,
		 enrollment_token_hash,enrollment_expires_at_ms,probe_secret_ciphertext,created_at_ms,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,'direct',0,?,?,?,?,?,?,?,?,?,?,?,?,?)`, guid, input.Name, input.IconName, input.IconURL, input.Address, input.AddressV4, input.AddressV6, addressV6Source, input.DNSPublish, input.Port, input.Priority, input.TrafficQuota,
		input.BillingMode, encodeBillingInterfacesCSV(input.BillingInterfaces), input.ResetDay, manualOffset, cycleStart, hashNodeToken(enrollmentToken), now.Add(nodeEnrollmentLifetime).UnixMilli(), probeSecretCiphertext, nowMS, nowMS)
	if err != nil {
		if isSQLiteUniqueConstraintError(err) {
			return ControlNode{}, "", errNodeNameConflict
		}
		return ControlNode{}, "", err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return ControlNode{}, "", err
	}
	node, err := d.controlNodeByID(id, now)
	return node, enrollmentToken, err
}

type rowScanner interface{ Scan(...interface{}) error }

const controlNodeSelect = `SELECT id,guid,name,icon_name,icon_url,address,address_v4,address_v6,address_v6_source,dns_publish,reported_net_addresses,reported_interfaces,address_source,https_port,enabled,priority,traffic_quota,billing_mode,billing_interfaces,reset_day,
	cycle_started_at_ms,period_rx_bytes,period_tx_bytes,lifetime_rx_bytes,lifetime_tx_bytes,traffic_manual_offset_bytes,period_proxy_rx,period_proxy_tx,
	last_raw_rx_bytes,last_raw_tx_bytes,last_boot_id,last_report_session_id,active_agent_session_id,agent_session_epoch,agent_lease_id,last_sequence,interface_name,agent_version,desired_config_hash,config_dirty,applied_config_hash,agent_apply_error,agent_apply_error_at_ms,agent_apply_failures,agent_listener_error,event_spool_error,event_queue_depth,event_dropped,
	config_revision,desired_config_revision,applied_config_revision,
	enrollment_token_hash,enrollment_expires_at_ms,probe_secret_ciphertext,agent_token_hash,cache_clear_generation,cache_clear_applied_generation,enrolled_at_ms,last_seen_at_ms,created_at_ms,updated_at_ms,uninstall_request_id,uninstall_requested_at_ms,deletion_pending
	FROM control_nodes`

func scanControlNode(scanner rowScanner, now time.Time) (ControlNode, error) {
	var node ControlNode
	var enabled, configDirty int
	var proxyRX, proxyTX int64
	var reportedAddresses, reportedInterfaces, billingInterfacesCSV string
	err := scanner.Scan(&node.ID, &node.GUID, &node.Name, &node.IconName, &node.IconURL, &node.Address, &node.AddressV4, &node.AddressV6, &node.AddressV6Source, &node.DNSPublish, &reportedAddresses, &reportedInterfaces, &node.AddressSource, &node.Port, &enabled, &node.Priority, &node.TrafficQuota,
		&node.BillingMode, &billingInterfacesCSV, &node.ResetDay, &node.CycleStartedAtMS, &node.PeriodRXBytes, &node.PeriodTXBytes,
		&node.LifetimeRXBytes, &node.LifetimeTXBytes, &node.TrafficManualOffset, &proxyRX, &proxyTX, &node.lastRawRXBytes, &node.lastRawTXBytes, &node.lastBootID, &node.lastReportSessionID, &node.activeAgentSessionID, &node.agentSessionEpoch, &node.agentLeaseID,
		&node.lastSequence, &node.InterfaceName, &node.AgentVersion, &node.DesiredConfigHash, &configDirty, &node.AppliedConfigHash, &node.AgentApplyError, &node.AgentApplyErrorAtMS, &node.AgentApplyFailures, &node.AgentListenerError, &node.EventSpoolError, &node.EventQueueDepth, &node.EventDropped,
		&node.ConfigRevision, &node.DesiredConfigRevision, &node.AppliedConfigRevision,
		&node.enrollmentTokenHash, &node.enrollmentExpiresMS, &node.probeSecretCiphertext,
		&node.agentTokenHash, &node.CacheClearGeneration, &node.CacheClearAppliedGeneration, &node.EnrolledAtMS, &node.LastSeenAtMS, &node.CreatedAtMS, &node.UpdatedAtMS,
		&node.uninstallRequestID, &node.UninstallRequestedAtMS, &node.deletionPending)
	if err != nil {
		return ControlNode{}, err
	}
	node.BillingInterfaces = parseBillingInterfacesCSV(billingInterfacesCSV)
	if node.BillingInterfaces == nil {
		node.BillingInterfaces = []string{}
	}
	_ = json.Unmarshal([]byte(reportedAddresses), &node.NetAddresses)
	node.NetAddresses = normalizeReportedNodeNetAddresses(node.NetAddresses)
	_ = json.Unmarshal([]byte(reportedInterfaces), &node.NetworkInterfaces)
	node.NetworkInterfaces = normalizeReportedNetworkInterfaces(node.NetworkInterfaces)
	node.Enabled = enabled != 0
	node.ConfigDirty = configDirty != 0
	node.UninstallPending = node.uninstallRequestID != ""
	node.DeletionPending = node.deletionPending
	node.EnrollmentAvailable = node.enrollmentTokenHash != "" && now.UnixMilli() < node.enrollmentExpiresMS
	if node.LastSeenAtMS > 0 && now.Sub(time.UnixMilli(node.LastSeenAtMS)) <= nodeOnlineWindow {
		node.Status = "online"
	} else if node.EnrolledAtMS > 0 {
		node.Status = "offline"
	} else {
		node.Status = "pending"
	}
	node.TrafficUsed = nicBillableBytes(node.BillingMode, node.PeriodRXBytes, node.PeriodTXBytes)
	node.TrafficUsed = saturatingAddInt64(node.TrafficUsed, node.TrafficManualOffset)
	if node.TrafficUsed < 0 {
		node.TrafficUsed = 0
	}
	if node.TrafficQuota > 0 {
		node.TrafficRemaining = node.TrafficQuota - node.TrafficUsed
		if node.TrafficRemaining < 0 {
			node.TrafficRemaining = 0
		}
		node.Depleted = node.TrafficUsed >= node.TrafficQuota
	}
	node.MeridianTrafficBytes, node.OtherTrafficBytes, node.MeridianSharePercent, node.OtherSharePercent =
		computeTrafficShares(node.TrafficUsed, nicBillableBytes(node.BillingMode, proxyRX, proxyTX))
	return node, nil
}

func (d *DB) MigrateControlNodesToSinglePort(defaultPort int, now time.Time) error {
	if defaultPort < 1 || defaultPort > 65535 {
		return errors.New("default node port must be between 1 and 65535")
	}
	_, err := d.db.Exec(`UPDATE control_nodes
		SET entry_mode='direct',http_port=0,
			https_port=CASE WHEN https_port BETWEEN 1 AND 65535 THEN https_port ELSE ? END,
			updated_at_ms=?
		WHERE entry_mode!='direct' OR http_port!=0 OR https_port NOT BETWEEN 1 AND 65535`, defaultPort, now.UnixMilli())
	return err
}

func newAgentUninstallRequestID() (string, error) {
	value := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

// MarkNodeDeletionPending removes a node from scheduling before external DNS
// cleanup starts. Keeping this phase separate from the uninstall request means
// an Agent cannot remove itself while the Controller is still cleaning routes.
func (d *DB) MarkNodeDeletionPending(id int64, now time.Time) (ControlNode, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return ControlNode{}, err
	}
	defer tx.Rollback()
	_, err = scanControlNode(tx.QueryRow(controlNodeSelect+" WHERE id=?", id), now)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlNode{}, errNodeNotFound
	}
	if err != nil {
		return ControlNode{}, err
	}
	result, err := tx.Exec(`UPDATE control_nodes SET enabled=0,deletion_pending=1,
		config_revision=config_revision+CASE WHEN deletion_pending=0 OR enabled!=0 THEN 1 ELSE 0 END,
		desired_config_hash=CASE WHEN deletion_pending=0 OR enabled!=0 THEN '' ELSE desired_config_hash END,
		desired_config_revision=CASE WHEN deletion_pending=0 OR enabled!=0 THEN 0 ELSE desired_config_revision END,
		config_dirty=CASE WHEN deletion_pending=0 OR enabled!=0 THEN 1 ELSE config_dirty END,updated_at_ms=? WHERE id=?`, now.UnixMilli(), id)
	if err != nil {
		return ControlNode{}, err
	}
	if changed, rowsErr := result.RowsAffected(); rowsErr != nil {
		return ControlNode{}, rowsErr
	} else if changed != 1 {
		return ControlNode{}, errNodeNotFound
	}
	if err := d.commitControllerNodeAdmission(tx); err != nil {
		return ControlNode{}, err
	}
	return d.controlNodeByID(id, now)
}

// BeginNodeUninstall queues a remote uninstall only after local site/DNS
// cleanup removed every schedule reference to the node. An unenrolled node has
// no remote Agent to command and can be deleted immediately by the caller.
func (d *DB) BeginNodeUninstall(id int64, now time.Time) (ControlNode, bool, error) {
	node, err := d.MarkNodeDeletionPending(id, now)
	if err != nil {
		return ControlNode{}, false, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return ControlNode{}, false, err
	}
	defer tx.Rollback()
	node, err = scanControlNode(tx.QueryRow(controlNodeSelect+" WHERE id=?", id), now)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ControlNode{}, false, errNodeNotFound
		}
		return ControlNode{}, false, err
	}
	if node.UninstallPending {
		if err := tx.Commit(); err != nil {
			return ControlNode{}, false, err
		}
		return node, true, nil
	}
	if !node.DeletionPending {
		return ControlNode{}, false, errors.New("node deletion has not been prepared")
	}
	var hasSchedules int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM site_node_schedules WHERE fixed_node_id=? OR desired_node_id=? OR applied_node_id=?`, id, id, id).Scan(&hasSchedules); err != nil {
		return ControlNode{}, false, err
	}
	if hasSchedules != 0 {
		return ControlNode{}, false, errors.New("node still has site schedules; clean up its routes before uninstalling the Agent")
	}
	if node.agentTokenHash == "" {
		if err := tx.Commit(); err != nil {
			return ControlNode{}, false, err
		}
		return node, false, nil
	}
	requestID, err := newAgentUninstallRequestID()
	if err != nil {
		return ControlNode{}, false, err
	}
	result, err := tx.Exec(`UPDATE control_nodes SET uninstall_request_id=?,uninstall_requested_at_ms=?,
		config_revision=config_revision+1,desired_config_hash='',desired_config_revision=0,config_dirty=1,updated_at_ms=?
		WHERE id=? AND deletion_pending=1 AND uninstall_request_id=''`, requestID, now.UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return ControlNode{}, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return ControlNode{}, false, err
	}
	if changed == 0 {
		return ControlNode{}, false, errors.New("node uninstall request changed concurrently")
	}
	if err := d.commitControllerNodeAdmission(tx); err != nil {
		return ControlNode{}, false, err
	}
	node, err = d.controlNodeByID(id, now)
	return node, true, err
}

// AcknowledgeNodeUninstall binds completion to the still-pending node token,
// GUID, and one-shot request ID. The endpoint uses the standard Agent
// authentication middleware; if the response is lost after deletion commits,
// a retry receives 401, which the already-uninstalled helper treats as final.
func (d *DB) AcknowledgeNodeUninstall(agentToken, nodeGUID, requestID string) error {
	tokenHash := hashNodeToken(strings.TrimSpace(agentToken))
	nodeGUID = strings.TrimSpace(nodeGUID)
	requestID = strings.TrimSpace(requestID)
	if tokenHash == hashNodeToken("") || !validTLSNodeGUID(nodeGUID) || len(requestID) != 32 {
		return errInvalidAgentToken
	}
	if _, err := hex.DecodeString(requestID); err != nil {
		return errInvalidAgentToken
	}
	var nodeID int64
	var storedGUID, storedRequestID string
	err := d.db.QueryRow(`SELECT id,guid,uninstall_request_id FROM control_nodes WHERE agent_token_hash=?`, tokenHash).Scan(&nodeID, &storedGUID, &storedRequestID)
	if errors.Is(err, sql.ErrNoRows) {
		return errInvalidAgentToken
	}
	if err != nil {
		return err
	}
	if storedGUID != nodeGUID || storedRequestID != requestID || storedRequestID == "" {
		return errInvalidAgentToken
	}
	if err := d.DeleteControlNode(nodeID); errors.Is(err, errNodeNotFound) {
		return nil
	} else {
		return err
	}
}

func (d *DB) ForceDeletePendingNode(id int64) error {
	var deletionPending int
	if err := d.db.QueryRow(`SELECT deletion_pending FROM control_nodes WHERE id=?`, id).Scan(&deletionPending); errors.Is(err, sql.ErrNoRows) {
		return errNodeNotFound
	} else if err != nil {
		return err
	}
	if deletionPending == 0 {
		return errors.New("node does not have a pending Agent uninstall")
	}
	var hasSchedules int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM site_node_schedules WHERE fixed_node_id=? OR desired_node_id=? OR applied_node_id=?`, id, id, id).Scan(&hasSchedules); err != nil {
		return err
	}
	if hasSchedules != 0 {
		return errors.New("node still has site schedules; clean up its routes before removing the node")
	}
	return d.DeleteControlNode(id)
}

func (d *DB) controlNodeByID(id int64, now time.Time) (ControlNode, error) {
	node, err := scanControlNode(d.db.QueryRow(controlNodeSelect+" WHERE id=?", id), now)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlNode{}, errNodeNotFound
	}
	return node, err
}

func (d *DB) listControlNodes(now time.Time) ([]ControlNode, error) {
	rows, err := d.db.Query(controlNodeSelect + " ORDER BY priority DESC, id ASC")
	if err != nil {
		return nil, err
	}
	nodes := make([]ControlNode, 0)
	for rows.Next() {
		node, err := scanControlNode(rows, now)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return nodes, nil
}

// nodeAssignmentEligible answers whether a node may remain the desired
// assignment. Runtime readiness is checked separately during reconciliation;
// an apply failure must not make the scheduler erase the desired node and
// create a self-reinforcing "no eligible node" loop.
func nodeAssignmentEligible(node ControlNode) bool {
	return node.Enabled && !node.DeletionPending && node.Status == "online" && !node.Depleted &&
		strings.TrimSpace(node.AgentListenerError) == ""
}

func nodeRuntimeReady(node ControlNode) bool {
	return nodeAssignmentEligible(node) &&
		strings.TrimSpace(node.AgentListenerError) == "" &&
		strings.TrimSpace(node.AgentApplyError) == ""
}

// Keep the historical helper name for callers that only need assignment
// eligibility. Readiness-sensitive paths must call nodeRuntimeReady explicitly.
func nodeEligible(node ControlNode) bool {
	return nodeAssignmentEligible(node)
}

func nodeHasPublishableAddress(node ControlNode) bool {
	addresses, err := desiredNodeDNSAddresses(node)
	return err == nil && len(addresses) > 0
}

func nodeHasApplyError(node ControlNode) bool {
	return strings.TrimSpace(node.AgentApplyError) != ""
}

func nodeQuotaUtilization(node ControlNode) float64 {
	if node.TrafficQuota <= 0 {
		return 0
	}
	if node.TrafficUsed <= 0 {
		return 0
	}
	ratio := float64(node.TrafficUsed) / float64(node.TrafficQuota)
	if ratio > 1 {
		return 1
	}
	return ratio
}

// compareAutoNodes ranks two eligible candidate nodes for automatic selection.
// Negative means a is preferred over b.
//
// Ordering:
//  1. Nodes with a publishable public address ahead of nodes without one.
//  2. Nodes without an active AgentApplyError ahead of nodes reporting one.
//  3. Higher Priority first.
//  4. Better quota headroom: unlimited quota ahead of finite quota; among
//     finite-quota nodes, lower utilization ratio (then more remaining bytes);
//     among unlimited nodes, lower TrafficUsed; finally lower ID for determinism.
func compareAutoNodes(a, b ControlNode) int {
	aAddr, bAddr := nodeHasPublishableAddress(a), nodeHasPublishableAddress(b)
	if aAddr != bAddr {
		if aAddr {
			return -1
		}
		return 1
	}
	aApplyErr, bApplyErr := nodeHasApplyError(a), nodeHasApplyError(b)
	if aApplyErr != bApplyErr {
		if !aApplyErr {
			return -1
		}
		return 1
	}
	if a.Priority != b.Priority {
		if a.Priority > b.Priority {
			return -1
		}
		return 1
	}
	aUnlimited, bUnlimited := a.TrafficQuota <= 0, b.TrafficQuota <= 0
	if aUnlimited != bUnlimited {
		if aUnlimited {
			return -1
		}
		return 1
	}
	if !aUnlimited {
		aUtil, bUtil := nodeQuotaUtilization(a), nodeQuotaUtilization(b)
		if math.Abs(aUtil-bUtil) > 1e-6 {
			if aUtil < bUtil {
				return -1
			}
			return 1
		}
		if a.TrafficRemaining != b.TrafficRemaining {
			if a.TrafficRemaining > b.TrafficRemaining {
				return -1
			}
			return 1
		}
	}
	if a.TrafficUsed != b.TrafficUsed {
		if a.TrafficUsed < b.TrafficUsed {
			return -1
		}
		return 1
	}
	if a.ID != b.ID {
		if a.ID < b.ID {
			return -1
		}
		return 1
	}
	return 0
}

// shouldSwitchAutoNode decides whether an auto-scheduled workload currently on
// current should move to best. Higher health tier or higher priority switches
// immediately; equal-priority nodes apply hysteresis so DNS does not flap every
// scheduler tick as bytes accrue.
func shouldSwitchAutoNode(current, best ControlNode) bool {
	if current.ID == best.ID {
		return false
	}
	if !nodeHasPublishableAddress(current) && nodeHasPublishableAddress(best) {
		return true
	}
	if nodeHasPublishableAddress(current) && !nodeHasPublishableAddress(best) {
		return false
	}
	if nodeHasApplyError(current) && !nodeHasApplyError(best) {
		return true
	}
	if !nodeHasApplyError(current) && nodeHasApplyError(best) {
		return false
	}
	if best.Priority != current.Priority {
		return best.Priority > current.Priority
	}
	// Same tier and same priority: one-way upgrade from finite quota to unlimited
	// cannot flap back, whereas finite↔finite and unlimited↔unlimited require a
	// meaningful margin before triggering a DNS move.
	if current.TrafficQuota > 0 && best.TrafficQuota <= 0 {
		return true
	}
	if current.TrafficQuota <= 0 && best.TrafficQuota > 0 {
		return false
	}
	if current.TrafficQuota > 0 && best.TrafficQuota > 0 {
		return nodeQuotaUtilization(current)-nodeQuotaUtilization(best) >= autoNodeQuotaHysteresisRatio
	}
	return current.TrafficUsed-best.TrafficUsed >= autoNodeUnlimitedHysteresisBytes
}

// selectAutoNode chooses the best eligible candidate from nodes (assumed to be
// pre-sorted by compareAutoNodes), preferring non-deprioritized (e.g. not in
// cooldown) nodes while keeping currentID sticky unless shouldSwitchAutoNode
// warrants a move.
func selectAutoNode(nodes []ControlNode, currentID int64, isEligible func(ControlNode) bool, isDeprioritized func(ControlNode) bool) int64 {
	preferred := make([]ControlNode, 0, len(nodes))
	fallback := make([]ControlNode, 0, len(nodes))
	for _, node := range nodes {
		if isEligible != nil && !isEligible(node) {
			continue
		}
		fallback = append(fallback, node)
		if isDeprioritized == nil || !isDeprioritized(node) {
			preferred = append(preferred, node)
		}
	}
	pool := preferred
	if len(pool) == 0 {
		pool = fallback
	}
	if len(pool) == 0 {
		return 0
	}
	best := pool[0]
	if currentID > 0 {
		for _, candidate := range pool {
			if candidate.ID == currentID {
				if !shouldSwitchAutoNode(candidate, best) {
					return candidate.ID
				}
				break
			}
		}
	}
	return best.ID
}

func listControlNodesTx(tx *sql.Tx, now time.Time) ([]ControlNode, error) {
	rows, err := tx.Query(controlNodeSelect + " ORDER BY priority DESC, id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nodes := make([]ControlNode, 0)
	for rows.Next() {
		node, err := scanControlNode(rows, now)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

// cooledDownAcrossAllAutoSitesTx returns nodes currently in active probe cooldown
// on every enabled global-mode site (when at least one such site exists). This
// keeps the global active exit indicator consistent with real site routing.
func cooledDownAcrossAllAutoSitesTx(tx *sql.Tx, now time.Time) map[int64]bool {
	result := make(map[int64]bool)
	if tx == nil {
		return result
	}
	var totalGlobalSites int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM site_node_schedules n
		JOIN sites s ON s.id=n.site_id
		WHERE n.enabled=1 AND n.mode='global' AND s.enabled=1`).Scan(&totalGlobalSites); err != nil || totalGlobalSites <= 0 {
		return result
	}
	rows, err := tx.Query(`SELECT f.node_id, COUNT(DISTINCT f.site_id)
		FROM site_node_probe_failures f
		JOIN site_node_schedules n ON n.site_id=f.site_id
		JOIN sites s ON s.id=f.site_id
		WHERE f.failed_until_ms>? AND n.enabled=1 AND n.mode='global' AND s.enabled=1
		GROUP BY f.node_id`, now.UnixMilli())
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID int64
		var count int
		if err := rows.Scan(&nodeID, &count); err == nil && count >= totalGlobalSites {
			result[nodeID] = true
		}
	}
	return result
}

func (d *DB) NodeControlSnapshot(now time.Time) (NodeControlSnapshot, error) {
	snapshot, err := d.nodeSchedulingSnapshot(now)
	if err != nil {
		return NodeControlSnapshot{}, err
	}
	live := d.LiveNICTelemetrySnapshot(now)
	for i := range snapshot.Nodes {
		node := &snapshot.Nodes[i]
		if sample, ok := nodeLiveNIC(*node, live); ok && sample.RateValid {
			node.CurrentDownloadBPS, node.CurrentUploadBPS, node.NICRateValid = sample.DownloadBPS, sample.UploadBPS, true
		}
	}
	if host, hostErr := d.hostTrafficState(now, live); hostErr == nil {
		snapshot.HostTraffic = &host
	}
	snapshot.AgentSecurity = d.agentSecuritySnapshot()
	return snapshot, nil
}

// Heartbeat acknowledgements and route selection need only scheduler state.
// Live gauges, host inventory and presentation diagnostics belong to the UI.
func (d *DB) nodeSchedulingSnapshot(now time.Time) (NodeControlSnapshot, error) {
	if err := d.resetDueNodeCycles(now); err != nil {
		return NodeControlSnapshot{}, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return NodeControlSnapshot{}, err
	}
	defer tx.Rollback()
	nodes, err := listControlNodesTx(tx, now)
	if err != nil {
		return NodeControlSnapshot{}, err
	}
	var scheduler NodeSchedulerSettings
	var manualID, activeID sql.NullInt64
	if err := tx.QueryRow("SELECT mode,manual_node_id,active_node_id,updated_at_ms FROM node_scheduler_settings WHERE id=1").Scan(
		&scheduler.Mode, &manualID, &activeID, &scheduler.UpdatedAtMS); err != nil {
		return NodeControlSnapshot{}, err
	}
	if manualID.Valid {
		scheduler.ManualNodeID = manualID.Int64
	}
	if activeID.Valid {
		scheduler.ActiveNodeID = activeID.Int64
	}
	desired := int64(0)
	if scheduler.Mode == "manual" {
		for _, node := range nodes {
			if node.ID == scheduler.ManualNodeID && nodeEligible(node) {
				desired = node.ID
				break
			}
		}
	} else {
		sort.SliceStable(nodes, func(i, j int) bool {
			return compareAutoNodes(nodes[i], nodes[j]) < 0
		})
		cooledDown := cooledDownAcrossAllAutoSitesTx(tx, now)
		desired = selectAutoNode(nodes, scheduler.ActiveNodeID, nodeEligible, func(node ControlNode) bool {
			return cooledDown[node.ID]
		})
	}
	if desired != scheduler.ActiveNodeID {
		if _, err := tx.Exec("UPDATE node_scheduler_settings SET active_node_id=?,updated_at_ms=? WHERE id=1", nullableNodeID(desired), now.UnixMilli()); err != nil {
			return NodeControlSnapshot{}, err
		}
		scheduler.ActiveNodeID = desired
		scheduler.UpdatedAtMS = now.UnixMilli()
	}
	if err := tx.Commit(); err != nil {
		return NodeControlSnapshot{}, err
	}
	for i := range nodes {
		nodes[i].Active = nodes[i].ID == scheduler.ActiveNodeID
	}
	return NodeControlSnapshot{Nodes: nodes, Scheduler: scheduler}, nil
}

func nullableNodeID(id int64) interface{} {
	if id <= 0 {
		return nil
	}
	return id
}

// markAgentConfigsDirtyTx invalidates runtime snapshots for every enrolled
// Agent. Enrollment and scheduling eligibility are separate concerns: a
// disabled Agent may still need a route-removal or force-stop command.
func markAgentConfigsDirtyTx(tx *sql.Tx) error {
	if tx == nil {
		return errors.New("nil database transaction")
	}
	_, err := tx.Exec(`UPDATE control_nodes SET
		config_revision=config_revision+1,
		desired_config_hash='',
		desired_config_revision=0,
		config_dirty=1,
		updated_at_ms=?
		WHERE agent_token_hash<>''`, time.Now().UnixMilli())
	return err
}

func markAgentConfigsDirtyForNodeIDsTx(tx *sql.Tx, nodeIDs ...int64) error {
	if tx == nil {
		return errors.New("nil database transaction")
	}
	seen := make(map[int64]struct{}, len(nodeIDs))
	args := make([]interface{}, 0, len(nodeIDs)+1)
	placeholders := make([]string, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		if nodeID <= 0 {
			continue
		}
		if _, ok := seen[nodeID]; ok {
			continue
		}
		seen[nodeID] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, nodeID)
	}
	if len(placeholders) == 0 {
		return nil
	}
	args = append([]interface{}{time.Now().UnixMilli()}, args...)
	// #nosec G202 -- only the number of parameter placeholders is generated; all values remain bound arguments.
	_, err := tx.Exec(`UPDATE control_nodes SET
		config_revision=config_revision+1,
		desired_config_hash='',
		desired_config_revision=0,
		config_dirty=1,
		updated_at_ms=?
		WHERE agent_token_hash<>'' AND id IN (`+strings.Join(placeholders, ",")+")", args...)
	return err
}

func markAgentConfigsDirtyForSiteTx(tx *sql.Tx, siteID int64) error {
	if tx == nil || siteID <= 0 {
		return nil
	}
	rows, err := tx.Query(`SELECT desired_node_id,applied_node_id FROM site_node_schedules WHERE site_id=?
		UNION SELECT node_id,NULL FROM site_node_dns_graces WHERE site_id=? AND node_id>0`, siteID, siteID)
	if err != nil {
		return err
	}
	var nodeIDs []int64
	for rows.Next() {
		var desired, applied sql.NullInt64
		if err := rows.Scan(&desired, &applied); err != nil {
			_ = rows.Close()
			return err
		}
		if desired.Valid {
			nodeIDs = append(nodeIDs, desired.Int64)
		}
		if applied.Valid {
			nodeIDs = append(nodeIDs, applied.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return markAgentConfigsDirtyForNodeIDsTx(tx, nodeIDs...)
}

// markAgentConfigDirty invalidates one enrolled Agent after an out-of-band
// runtime input (such as a renewed Edge certificate) changes its config.
func (d *DB) markAgentConfigDirty(nodeID int64) error {
	if d == nil || d.db == nil || nodeID <= 0 {
		return nil
	}
	result, err := d.db.Exec(`UPDATE control_nodes SET
		config_revision=config_revision+1,
		desired_config_hash='',
		desired_config_revision=0,
		config_dirty=1,
		updated_at_ms=?
		WHERE id=? AND enabled=1 AND agent_token_hash<>''`, time.Now().UnixMilli(), nodeID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errNodeNotFound
	}
	return nil
}

func (d *DB) UpdateNodeScheduler(mode string, manualNodeID int64, now time.Time) (NodeControlSnapshot, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "auto" && mode != "manual" {
		return NodeControlSnapshot{}, errors.New("scheduler mode must be auto or manual")
	}
	if mode == "manual" {
		if manualNodeID <= 0 {
			return NodeControlSnapshot{}, errors.New("manual mode requires a node")
		}
		node, err := d.controlNodeByID(manualNodeID, now)
		if err != nil {
			return NodeControlSnapshot{}, err
		}
		if !nodeAssignmentEligible(node) {
			return NodeControlSnapshot{}, errManualNodeUnavailable
		}
	} else {
		manualNodeID = 0
	}
	tx, err := d.db.Begin()
	if err != nil {
		return NodeControlSnapshot{}, err
	}
	defer tx.Rollback()
	if mode == "manual" {
		var enabled, deletionPending int
		if err := tx.QueryRow("SELECT enabled,deletion_pending FROM control_nodes WHERE id=?", manualNodeID).Scan(&enabled, &deletionPending); errors.Is(err, sql.ErrNoRows) {
			return NodeControlSnapshot{}, errNodeNotFound
		} else if err != nil {
			return NodeControlSnapshot{}, err
		} else if enabled == 0 || deletionPending != 0 {
			return NodeControlSnapshot{}, errManualNodeUnavailable
		}
	}
	if _, err := tx.Exec("UPDATE node_scheduler_settings SET mode=?,manual_node_id=?,updated_at_ms=? WHERE id=1", mode, nullableNodeID(manualNodeID), now.UnixMilli()); err != nil {
		return NodeControlSnapshot{}, err
	}
	if err := markAgentConfigsDirtyTx(tx); err != nil {
		return NodeControlSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return NodeControlSnapshot{}, err
	}
	return d.NodeControlSnapshot(now)
}

func (d *DB) UpdateControlNode(id int64, input NodeCreateInput, enabled bool, now time.Time) (ControlNode, error) {
	input, err := normalizeNodeInput(input)
	if err != nil {
		return ControlNode{}, err
	}
	releaseIcon, err := d.lockNodeIconReference(input.IconURL)
	if err != nil {
		return ControlNode{}, err
	}
	defer releaseIcon()
	// Roll over any due billing cycles before computing calibration offsets so a
	// newly calibrated offset is never subtracted against stale previous-cycle
	// counters and immediately wiped on the next reset check.
	if err := d.resetDueNodeCycles(now); err != nil {
		return ControlNode{}, err
	}
	// Read the timezone before opening the write transaction. The database is
	// intentionally configured with a single SQLite connection, so issuing a
	// nested query while the transaction is open would deadlock.
	scheduleTimezone := d.currentSystemSettings().ScheduleTimezone
	tx, err := d.db.Begin()
	if err != nil {
		return ControlNode{}, err
	}
	defer tx.Rollback()
	var currentAddress, currentDNSPublish, currentAddressV4, currentAddressV6, uninstallRequestID string
	var deletionPending int
	var currentPort, currentResetDay, currentEnabled int
	var currentPeriodRX, currentPeriodTX, enrolledMS, lastSeenMS, currentCycleMS int64
	if err := tx.QueryRow(`SELECT address,dns_publish,address_v4,address_v6,https_port,reset_day,enabled,uninstall_request_id,
		deletion_pending,period_rx_bytes,period_tx_bytes,enrolled_at_ms,last_seen_at_ms,cycle_started_at_ms FROM control_nodes WHERE id=?`, id).Scan(
		&currentAddress, &currentDNSPublish, &currentAddressV4, &currentAddressV6, &currentPort, &currentResetDay, &currentEnabled,
		&uninstallRequestID, &deletionPending, &currentPeriodRX, &currentPeriodTX, &enrolledMS, &lastSeenMS, &currentCycleMS); errors.Is(err, sql.ErrNoRows) {
		return ControlNode{}, errNodeNotFound
	} else if err != nil {
		return ControlNode{}, err
	}
	if uninstallRequestID != "" || deletionPending != 0 {
		return ControlNode{}, errors.New("node deletion is already pending")
	}
	if input.ExpectedCycleStartMS != nil && *input.ExpectedCycleStartMS != currentCycleMS {
		return ControlNode{}, errStaleBillingCycle
	}
	portChanged := currentPort != input.Port
	currentListenerNode := ControlNode{Address: currentAddress, AddressV4: currentAddressV4, AddressV6: currentAddressV6, DNSPublish: currentDNSPublish}
	nextListenerNode := ControlNode{Address: input.Address, AddressV4: input.AddressV4, AddressV6: input.AddressV6, DNSPublish: input.DNSPublish}
	currentListenFamily, currentListenErr := effectiveNodeListenFamily(currentListenerNode)
	nextListenFamily, nextListenErr := effectiveNodeListenFamily(nextListenerNode)
	listenerFamilyChanged := currentListenFamily != nextListenFamily || (currentListenErr == nil) != (nextListenErr == nil)
	listenerChanged := portChanged || currentDNSPublish != input.DNSPublish || listenerFamilyChanged
	enabledChanged := currentEnabled != sqliteBool(enabled)
	manualOffset := input.TrafficManualOffsetBytes
	if input.CalibratedUsedBytes != nil {
		// A reconnect can still deliver all bytes since this baseline. A
		// vendor reading taken while offline would include those bytes twice.
		// Initial calibration before the first report has no such baseline.
		if enrolledMS > 0 && lastSeenMS > 0 && now.Sub(time.UnixMilli(lastSeenMS)) > nodeOnlineWindow {
			return ControlNode{}, errOfflineCalibration
		}
		effectiveRX, effectiveTX := currentPeriodRX, currentPeriodTX
		if currentResetDay != input.ResetDay {
			effectiveRX, effectiveTX = 0, 0
		}
		rawUsed := nicBillableBytes(input.BillingMode, effectiveRX, effectiveTX)
		manualOffset = *input.CalibratedUsedBytes - rawUsed
	}
	billingInterfacesCSV := encodeBillingInterfacesCSV(input.BillingInterfaces)
	// Saving from the panel always records the address as operator-confirmed, so
	// an address that enrollment once inferred loses its "please verify" marker
	// the moment a human touches the form.
	var result sql.Result
	if currentResetDay != input.ResetDay {
		cycleStart := nodeCycleStart(now, input.ResetDay, scheduleTimezone)
		result, err = tx.Exec(`UPDATE control_nodes SET name=?,icon_name=?,icon_url=?,address=?,address_v4=?,address_v6=?,dns_publish=?,address_source='manual',address_v6_source='manual',entry_mode='direct',http_port=0,https_port=?,enabled=?,priority=?,traffic_quota=?,billing_mode=?,billing_interfaces=?,reset_day=?,traffic_manual_offset_bytes=?,
			cycle_started_at_ms=?,alert_cycle_id=NULL,period_rx_bytes=0,period_tx_bytes=0,period_proxy_rx=0,period_proxy_tx=0,updated_at_ms=? WHERE id=?`,
			input.Name, input.IconName, input.IconURL, input.Address, input.AddressV4, input.AddressV6, input.DNSPublish, input.Port, sqliteBool(enabled), input.Priority, input.TrafficQuota, input.BillingMode, billingInterfacesCSV, input.ResetDay, manualOffset, cycleStart, now.UnixMilli(), id)
	} else {
		result, err = tx.Exec(`UPDATE control_nodes SET name=?,icon_name=?,icon_url=?,address=?,address_v4=?,address_v6=?,dns_publish=?,address_source='manual',address_v6_source='manual',entry_mode='direct',http_port=0,https_port=?,enabled=?,priority=?,traffic_quota=?,billing_mode=?,billing_interfaces=?,traffic_manual_offset_bytes=?,updated_at_ms=? WHERE id=?`,
			input.Name, input.IconName, input.IconURL, input.Address, input.AddressV4, input.AddressV6, input.DNSPublish, input.Port, sqliteBool(enabled), input.Priority, input.TrafficQuota, input.BillingMode, billingInterfacesCSV, manualOffset, now.UnixMilli(), id)
	}
	if err != nil {
		if isSQLiteUniqueConstraintError(err) {
			return ControlNode{}, errNodeNameConflict
		}
		return ControlNode{}, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return ControlNode{}, err
	}
	if rows != 1 {
		return ControlNode{}, errNodeNotFound
	}
	if listenerChanged {
		if _, err := tx.Exec(`UPDATE control_nodes SET desired_config_hash='',desired_config_revision=0 WHERE id=?`, id); err != nil {
			return ControlNode{}, err
		}
		if _, err := tx.Exec(`UPDATE site_node_schedules SET
			config_hash='',
			config_pending_since_ms=CASE WHEN enabled=1 THEN ? ELSE 0 END,
			schedule_revision=schedule_revision+1,
			updated_at_ms=?
			WHERE desired_node_id=?`, now.UnixMilli(), now.UnixMilli(), id); err != nil {
			return ControlNode{}, err
		}
	}
	if enabledChanged {
		if err := markAgentConfigsDirtyTx(tx); err != nil {
			return ControlNode{}, err
		}
	} else if listenerChanged {
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, id); err != nil {
			return ControlNode{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ControlNode{}, err
	}
	return d.controlNodeByID(id, now)
}

func (d *DB) RefreshNodeEnrollment(id int64, now time.Time) (ControlNode, string, error) {
	token, err := newNodeToken()
	if err != nil {
		return ControlNode{}, "", err
	}
	result, err := d.db.Exec(`UPDATE control_nodes SET enrollment_token_hash=?,enrollment_expires_at_ms=?,updated_at_ms=? WHERE id=? AND uninstall_request_id='' AND deletion_pending=0`, hashNodeToken(token),
		now.Add(nodeEnrollmentLifetime).UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return ControlNode{}, "", err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return ControlNode{}, "", err
	}
	if rows != 1 {
		var exists int
		if lookupErr := d.db.QueryRow(`SELECT COUNT(*) FROM control_nodes WHERE id=?`, id).Scan(&exists); lookupErr != nil {
			return ControlNode{}, "", lookupErr
		}
		if exists == 0 {
			return ControlNode{}, "", errNodeNotFound
		}
		return ControlNode{}, "", errors.New("node deletion is already pending")
	}
	node, err := d.controlNodeByID(id, now)
	return node, token, err
}

type nodeSiteTrafficMinute struct {
	id, siteID, bytesIn, bytesOut, cacheBytesOut, requests, recordedAtMS int64
}

func transferNodeSiteTrafficToSiteLogs(tx *sql.Tx, nodeID int64) error {
	const batchSize = 512
	var afterID int64
	for {
		rows, err := tx.Query(`SELECT id,site_id,bytes_in,bytes_out,cache_bytes_out,requests,recorded_at_ms
			FROM node_site_traffic_logs WHERE node_id=? AND id>? ORDER BY id LIMIT ?`, nodeID, afterID, batchSize)
		if err != nil {
			return err
		}
		batch := make([]nodeSiteTrafficMinute, 0, batchSize)
		for rows.Next() {
			var minute nodeSiteTrafficMinute
			if err := rows.Scan(&minute.id, &minute.siteID, &minute.bytesIn, &minute.bytesOut, &minute.cacheBytesOut, &minute.requests, &minute.recordedAtMS); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, minute)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, minute := range batch {
			instant := time.UnixMilli(minute.recordedAtMS).In(time.Local)
			wallBucket := time.Date(instant.Year(), instant.Month(), instant.Day(), instant.Hour(), instant.Minute(), 0, 0, time.Local).
				Format("2006-01-02 15:04:05")
			wallBucketMS := trafficWallClockMillis(wallBucket)
			if _, err := tx.Exec(`INSERT INTO traffic_logs(site_id,bytes_in,bytes_out,cache_bytes_out,requests,recorded_at,recorded_at_ms,local_bytes_in,local_bytes_out,local_cache_out)
				VALUES(?,?,?,?,?,?,?,0,0,0) ON CONFLICT(site_id,recorded_at) DO UPDATE SET
				local_bytes_in=COALESCE(traffic_logs.local_bytes_in,traffic_logs.bytes_in),
				local_bytes_out=COALESCE(traffic_logs.local_bytes_out,traffic_logs.bytes_out),
				local_cache_out=COALESCE(traffic_logs.local_cache_out,traffic_logs.cache_bytes_out),
				bytes_in=CASE WHEN traffic_logs.bytes_in > 9223372036854775807 - excluded.bytes_in THEN 9223372036854775807 ELSE traffic_logs.bytes_in + excluded.bytes_in END,
				bytes_out=CASE WHEN traffic_logs.bytes_out > 9223372036854775807 - excluded.bytes_out THEN 9223372036854775807 ELSE traffic_logs.bytes_out + excluded.bytes_out END,
				cache_bytes_out=CASE WHEN traffic_logs.cache_bytes_out > 9223372036854775807 - excluded.cache_bytes_out THEN 9223372036854775807 ELSE traffic_logs.cache_bytes_out + excluded.cache_bytes_out END,
				requests=CASE WHEN traffic_logs.requests > 9223372036854775807 - excluded.requests THEN 9223372036854775807 ELSE traffic_logs.requests + excluded.requests END`,
				minute.siteID, minute.bytesIn, minute.bytesOut, minute.cacheBytesOut, minute.requests, wallBucket, wallBucketMS); err != nil {
				return err
			}
			afterID = minute.id
		}
	}
}

func (d *DB) DeleteControlNode(id int64) error {
	d.nodeTLSMutationMu.Lock()
	defer d.nodeTLSMutationMu.Unlock()
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var guid string
	if err := tx.QueryRow("SELECT guid FROM control_nodes WHERE id=?", id).Scan(&guid); errors.Is(err, sql.ErrNoRows) {
		return errNodeNotFound
	} else if err != nil {
		return err
	}
	// Keep a durable cleanup handle before removing the node row. If the
	// managed TLS directory is temporarily unavailable, the scheduler can retry
	// cleanup without resurrecting the deleted control node.
	if validTLSNodeGUID(guid) {
		if _, err := tx.Exec(`INSERT INTO node_tls_cleanup_jobs(node_guid,created_at_ms,attempts,last_error,updated_at_ms)
			VALUES(?,?,0,'',?) ON CONFLICT(node_guid) DO UPDATE SET last_error='',updated_at_ms=excluded.updated_at_ms`, guid, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE node_scheduler_settings
		SET mode=CASE WHEN manual_node_id=? THEN 'auto' ELSE mode END,
			manual_node_id=CASE WHEN manual_node_id=? THEN NULL ELSE manual_node_id END,
			active_node_id=CASE WHEN active_node_id=? THEN NULL ELSE active_node_id END,
			updated_at_ms=?
		WHERE manual_node_id=? OR active_node_id=?`, id, id, id, time.Now().UnixMilli(), id, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE site_node_schedules SET enabled=0,fixed_node_id=NULL,desired_node_id=NULL,applied_node_id=NULL,
		dns_status='disabled',last_error='',schedule_revision=schedule_revision+1 WHERE fixed_node_id=? OR desired_node_id=? OR applied_node_id=?`, id, id, id); err != nil {
		return err
	}
	// The SQLite DSN does not enforce foreign keys, so the node's child rows
	// need explicit cleanup; without it, drains/revocations/probe failures for
	// the deleted node accumulate forever (their finalization can never be
	// ACKed once the node row is gone).
	if _, err := tx.Exec("DELETE FROM site_node_drains WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_dns_graces WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_host_aliases WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_request_events WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM client_access_agent_state WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM agent_route_revocations WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM site_node_probe_failures WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_counters WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_counter_epochs WHERE node_id=?", id); err != nil {
		return err
	}
	// A node owns its telemetry watermarks, but the site owns traffic already
	// billed from that node. Move the bounded minute ledger into the site ledger
	// in this transaction before deleting the node's rows. Upsert aggregation
	// preserves minutes that also contain controller traffic or another node's
	// traffic, and lifetime counters are intentionally left untouched.
	if err := transferNodeSiteTrafficToSiteLogs(tx, id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_site_traffic_logs WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_nic_traffic_logs WHERE node_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM node_nic_traffic_spans WHERE node_id=?", id); err != nil {
		return err
	}
	d.ClearLiveNICTelemetry(id)
	result, err := tx.Exec("DELETE FROM control_nodes WHERE id=?", id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errNodeNotFound
	}
	if err := d.commitControllerNodeAdmission(tx); err != nil {
		return err
	}
	// The database deletion is authoritative. Complete the cleanup immediately
	// when possible; failures remain durable for the scheduler retry loop.
	if err := d.retryNodeTLSCleanupUnlocked(guid); err != nil {
		log.Printf("[node] removed node %d but managed Edge TLS cleanup is pending: %v", id, err)
	}
	return nil
}

func (d *DB) retryNodeTLSCleanup(onlyGUID string) error {
	d.nodeTLSMutationMu.Lock()
	defer d.nodeTLSMutationMu.Unlock()
	return d.retryNodeTLSCleanupUnlocked(onlyGUID)
}

func (d *DB) retryNodeTLSCleanupUnlocked(onlyGUID string) error {
	if d == nil || d.db == nil {
		return nil
	}
	query := "SELECT node_guid FROM node_tls_cleanup_jobs"
	args := []interface{}{}
	if strings.TrimSpace(onlyGUID) != "" {
		query += " WHERE node_guid=?"
		args = append(args, onlyGUID)
	}
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return err
	}
	guids := make([]string, 0)
	for rows.Next() {
		var guid string
		if err := rows.Scan(&guid); err != nil {
			_ = rows.Close()
			return err
		}
		guids = append(guids, guid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var failures []error
	for _, guid := range guids {
		if err := removeManagedEdgeNodeTLS(d.dbPath, guid); err != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", guid, err))
			_, _ = d.db.Exec(`UPDATE node_tls_cleanup_jobs SET attempts=attempts+1,last_error=?,updated_at_ms=? WHERE node_guid=?`, err.Error(), time.Now().UnixMilli(), guid)
			continue
		}
		if _, err := d.db.Exec("DELETE FROM node_tls_cleanup_jobs WHERE node_guid=?", guid); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (d *DB) AuthorizeEnrollmentToken(token string, now time.Time) error {
	var count int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM control_nodes WHERE enrollment_token_hash=? AND enrollment_expires_at_ms>? AND uninstall_request_id='' AND deletion_pending=0`, hashNodeToken(token), now.UnixMilli()).Scan(&count)
	if err != nil {
		return err
	}
	if count != 1 {
		return errInvalidNodeToken
	}
	return nil
}

// Address provenance values stored in control_nodes.address_source.
const (
	nodeAddressSourceManual       = "manual"
	nodeAddressSourceEnrollment   = "enrollment"
	nodeAddressSourceReport       = "report"
	agentIPv6CapabilityMinVersion = "v1.11.15"
)

func nodeAddressSourceIsAutomatic(value string) bool {
	return value == nodeAddressSourceEnrollment || value == nodeAddressSourceReport
}

func agentSupportsIPv6CapabilityInventory(version string) bool {
	major, minor, patch, ok := parseAgentVersion(version)
	if !ok {
		return false
	}
	requiredMajor, requiredMinor, requiredPatch, requiredOK := parseAgentVersion(agentIPv6CapabilityMinVersion)
	if !requiredOK {
		return false
	}
	if major != requiredMajor {
		return major > requiredMajor
	}
	if minor != requiredMinor {
		return minor > requiredMinor
	}
	return patch >= requiredPatch
}

func nodeReportsNoIPv6(version string, interfaces []NodeNetworkInterface, addresses []NodeNetAddress) bool {
	if !agentSupportsIPv6CapabilityInventory(version) || len(interfaces) == 0 || len(interfaces) >= 64 {
		return false
	}
	for _, iface := range interfaces {
		if iface.IPv6 {
			return false
		}
	}
	for _, address := range normalizeReportedNodeNetAddresses(addresses) {
		if address.Family == "v6" {
			return false
		}
	}
	return true
}

// nodeLegacyAddressProtectsFamily identifies an older manually entered
// address whose family-specific column is still empty. Once discovered, that
// empty column must not shadow the existing manual DNS value.
func nodeLegacyAddressProtectsFamily(legacyAddress, addressSource, addressV6Source, family string) bool {
	v4, v6 := publicNodeAddressFamilies(legacyAddress)
	switch family {
	case "v4":
		return v4 != "" && addressSource == nodeAddressSourceManual
	case "v6":
		return v6 != "" && (addressV6Source == nodeAddressSourceManual || (addressV6Source == "" && addressSource == nodeAddressSourceManual))
	default:
		return false
	}
}

// enrollSourceAddressAnswer decides whether the source address of an enrollment
// request may stand in for a node address the operator left empty.
//
// The address ends up in a site's DNS A/AAAA record, so a wrong guess publishes
// the wrong host and breaks the site. It is therefore accepted only when the
// controller observed it directly and it is globally routable: a private or
// loopback address cannot serve public DNS, and an address seen through a
// trusted proxy describes that proxy rather than the node.
func enrollSourceAddressAnswer(sourceIP string) (string, bool) {
	trimmed := strings.TrimSpace(sourceIP)
	if trimmed == "" {
		return "", false
	}
	// The caller supplies the direct peer or a single validated proxy client IP;
	// only a real address can be published.
	parsed := net.ParseIP(trimmed)
	if parsed == nil || !nodeAddressIsGlobalUnicast(parsed) {
		return "", false
	}
	return parsed.String(), true
}

// nodeAddressIsGlobalUnicast reports whether an address could be published as a
// public DNS record. Link-local, loopback, private, carrier-grade NAT, and
// unspecified ranges are rejected, as are IPv6 addresses that are not globally
// routable.
func nodeAddressIsGlobalUnicast(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if address, ok := netip.AddrFromSlice(ip); ok && nodeCarrierGradeNATPrefix.Contains(address.Unmap()) {
		return false
	}
	// IPv4-mapped IPv6 addresses compare as IPv4 for routability, which is what
	// the DNS record type will be derived from anyway.
	return true
}

var nodeCarrierGradeNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

func publicNodeAddressFamilies(value string) (v4, v6 string) {
	ip := net.ParseIP(strings.TrimSpace(value))
	if !nodeAddressIsGlobalUnicast(ip) {
		return "", ""
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		return ipv4.String(), ""
	}
	return "", ip.String()
}

func normalizeReportedNodeNetAddresses(addresses []NodeNetAddress) []NodeNetAddress {
	if len(addresses) == 0 {
		return []NodeNetAddress{}
	}
	capacity := len(addresses)
	if capacity > 32 {
		capacity = 32
	}
	result := make([]NodeNetAddress, 0, capacity)
	seen := make(map[string]bool, capacity)
	for _, candidate := range addresses {
		// "controller" was once used as a client-supplied provenance marker.
		// Server-observed addresses now use an authenticated endpoint, so this
		// reserved label must never turn report JSON into trusted address data.
		if strings.EqualFold(strings.TrimSpace(candidate.Interface), "controller") {
			continue
		}
		v4, v6 := publicNodeAddressFamilies(candidate.Address)
		family, address := "v4", v4
		if v6 != "" {
			family, address = "v6", v6
		}
		if address == "" || (candidate.Family != "" && candidate.Family != family) {
			continue
		}
		key := family + ":" + address
		if seen[key] {
			continue
		}
		seen[key] = true
		candidate.Family = family
		candidate.Address = address
		result = append(result, candidate)
		if len(result) == 32 {
			break
		}
	}
	return result
}

func (d *DB) EnrollControlNode(token string, now time.Time) (ControlNode, string, error) {
	return d.EnrollControlNodeFromSource(token, now, "")
}

// EnrollControlNodeFromSource enrolls a node and, when the operator left the
// address empty, records the address the controller observed the Agent connect
// from. sourceIP comes from the enrollment request and is ignored when empty,
// non-routable, or when the operator already supplied an address.
func (d *DB) EnrollControlNodeFromSource(token string, now time.Time, sourceIP string) (ControlNode, string, error) {
	if jwtSecretEphemeral {
		return ControlNode{}, "", errPersistentJWTRequired
	}
	agentToken, err := newNodeToken()
	if err != nil {
		return ControlNode{}, "", err
	}
	probeSecret, err := newNodeProbeSecret()
	if err != nil {
		return ControlNode{}, "", err
	}
	probeSecretCiphertext, err := encryptNodeProbeSecretWithSecret(probeSecret, jwtSecret)
	if err != nil {
		return ControlNode{}, "", err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return ControlNode{}, "", err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM control_nodes WHERE enrollment_token_hash=? AND enrollment_expires_at_ms>? AND uninstall_request_id='' AND deletion_pending=0`, hashNodeToken(token), now.UnixMilli()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlNode{}, "", errInvalidNodeToken
	}
	if err != nil {
		return ControlNode{}, "", err
	}
	result, err := tx.Exec(`UPDATE control_nodes SET enrollment_token_hash='',enrollment_expires_at_ms=0,
		agent_token_hash=?,probe_secret_ciphertext=?,
		active_agent_session_id='',agent_session_epoch=0,agent_lease_id='',agent_lease_expires_at_ms=0,
		last_boot_id='',last_raw_rx_bytes=0,last_raw_tx_bytes=0,last_nic_counters='',last_report_session_id='',last_sequence=0,
		applied_config_hash='',applied_config_revision=0,desired_config_hash='',desired_config_revision=0,
		config_dirty=1,config_revision=config_revision+1,
		agent_apply_error='',agent_apply_error_at_ms=0,agent_apply_failures=0,agent_listener_error='',
		enrolled_at_ms=?,updated_at_ms=? WHERE id=? AND enrollment_token_hash<>''`, hashNodeToken(agentToken), probeSecretCiphertext, now.UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return ControlNode{}, "", err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return ControlNode{}, "", errInvalidNodeToken
	}
	if inferred, ok := enrollSourceAddressAnswer(sourceIP); ok {
		// Persist the observed family as well as the legacy dial address only when
		// the target address slot is empty, so manually configured ingress IPs are
		// never downgraded to automatic enrollment sources.
		v4, v6 := publicNodeAddressFamilies(inferred)
		if _, err := tx.Exec(`UPDATE control_nodes SET
			address=CASE WHEN TRIM(address)='' AND TRIM(address_v4)='' AND TRIM(address_v6)='' THEN ? ELSE address END,
			address_source=CASE WHEN (TRIM(address)='' AND TRIM(address_v4)='' AND TRIM(address_v6)='') OR (TRIM(address_v4)='' AND ?<>'') THEN ? ELSE address_source END,
			address_v4=CASE WHEN TRIM(address_v4)='' THEN ? ELSE address_v4 END,
			address_v6_source=CASE WHEN TRIM(address_v6)='' AND ?<>'' THEN ? ELSE address_v6_source END,
			address_v6=CASE WHEN TRIM(address_v6)='' THEN ? ELSE address_v6 END
			WHERE id=? AND TRIM(address)=''`,
			inferred, v4, nodeAddressSourceEnrollment, v4, v6, nodeAddressSourceEnrollment, v6, id); err != nil {
			return ControlNode{}, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return ControlNode{}, "", err
	}
	d.clearNodeLiveTraffic(id)
	d.ClearLiveNICTelemetry(id)
	node, err := d.controlNodeByID(id, now)
	return node, agentToken, err
}

func validateNodeReport(report NodeReport) error {
	report.BootID = strings.TrimSpace(report.BootID)
	report.ReportSessionID = strings.TrimSpace(report.ReportSessionID)
	report.CounterEpoch = strings.TrimSpace(report.CounterEpoch)
	report.InterfaceName = strings.TrimSpace(report.InterfaceName)
	if report.BootID == "" || len(report.BootID) > 128 || len(report.ReportSessionID) > 128 || len(report.AgentLeaseID) > 128 || report.SessionEpoch < 0 || len(report.CounterEpoch) > 128 || len(report.SiteCounterEpoch) > 128 {
		return errors.New("invalid boot_id")
	}
	if report.Sequence <= 0 || report.TelemetrySequence < 0 || report.RXBytes < 0 || report.TXBytes < 0 || report.CacheClearGeneration < 0 {
		return errors.New("invalid traffic counters")
	}
	if err := validateNICCounters(report.NICCounters, report.InterfaceName, report.RXBytes, report.TXBytes); err != nil {
		return err
	}
	if report.InterfaceName == "" || len(report.InterfaceName) > 160 || len(report.AgentVersion) > 128 || len(report.AppliedConfigHash) > 128 || len(report.ApplyError) > 1024 || len(report.ListenerError) > 1024 || len(report.EventSpoolError) > 1024 || report.EventQueueDepth < 0 || report.EventQueueDepth > edgeEventQueueLimit || report.EventDropped < 0 {
		return errors.New("invalid agent metadata")
	}
	if len(report.NetAddresses) > 32 {
		return errors.New("too many network addresses")
	}
	if len(report.NetworkInterfaces) > maxNodeTelemetryItemsPerReport {
		return errors.New("too many network interfaces")
	}
	for _, candidate := range report.NetAddresses {
		ip := net.ParseIP(strings.TrimSpace(candidate.Address))
		if ip == nil || (candidate.Family == "v4" && ip.To4() == nil) || (candidate.Family == "v6" && ip.To4() != nil) {
			return errors.New("invalid network address")
		}
	}
	if len(report.SiteStats) > 512 {
		return errors.New("too many site stats")
	}
	if len(report.MediaCounts) > maxNodeTelemetryItemsPerReport || len(report.Retention) > maxNodeTelemetryItemsPerReport || len(report.Observations) > maxNodeTelemetryItemsPerReport || len(report.UserIdentities) > maxNodeTelemetryItemsPerReport {
		return errors.New("too many telemetry items")
	}
	if len(report.Events) > maxNodeRequestEventsPerReport {
		return errors.New("too many request events")
	}
	for _, event := range report.Events {
		if err := validateNodeRequestEvent(event); err != nil {
			return err
		}
	}
	for _, stat := range report.SiteStats {
		if stat.SiteID < 0 || strings.TrimSpace(stat.Host) == "" || len(stat.Host) > 255 || stat.RequestCount < 0 || stat.LastRequestAtMS < 0 || stat.LastStatus < 0 || stat.LastStatus > 999 || stat.BytesIn < 0 || stat.BytesOut < 0 || stat.CacheBytesOut < 0 || stat.CumulativeBytesIn < 0 || stat.CumulativeBytesOut < 0 || stat.CumulativeCacheBytesOut < 0 || stat.CacheSizeBytes < 0 {
			return errors.New("invalid site stats")
		}
	}
	for _, count := range report.MediaCounts {
		if count.SiteID <= 0 || count.MovieCount < 0 || count.SeriesCount < 0 || count.EpisodeCount < 0 || count.ObservedAtMS <= 0 || count.MovieCount > mediaLibraryCountMaxValue || count.SeriesCount > mediaLibraryCountMaxValue || count.EpisodeCount > mediaLibraryCountMaxValue {
			return errors.New("invalid media counts")
		}
	}
	for _, status := range report.Retention {
		if status.SiteID <= 0 || status.ExpectedStartedAtMS <= 0 || status.CompletedAtMS < status.ExpectedStartedAtMS {
			return errors.New("invalid retention status")
		}
	}
	for _, observation := range report.Observations {
		if observation.SiteID <= 0 || observation.ObservedAtMS <= 0 || !validDynamicObservationEnums(observation.Source, observation.Decision, observation.ReasonCode) || !isCanonicalDynamicObservationAuthority(observation.CanonicalAuthority) {
			return errors.New("invalid dynamic observation")
		}
	}
	for _, identity := range report.UserIdentities {
		if !validSiteUserIdentityEvent(siteUserIdentityEvent{
			SiteID:       identity.SiteID,
			SourceKey:    identity.SourceKey,
			UserID:       identity.UserID,
			UserName:     identity.UserName,
			ObservedAtMS: identity.ObservedAtMS,
		}) {
			return errors.New("invalid user identity")
		}
	}
	return nil
}

func validateNodeRequestEvent(event NodeRequestEvent) error {
	if event.EventID <= 0 || (event.EventUID != "" && (len(event.EventUID) != 32 || !isHexString(event.EventUID))) || event.SiteID <= 0 || len(event.Host) > 255 || len(event.Method) > 16 || len(event.Path) > 2048 || len(event.Query) > 4096 || event.StatusCode < 0 || event.StatusCode > 999 || len(event.ClientIP) > 64 || len(event.UserAgent) > 512 || len(event.UserName) > userIdentityMaxUserNameBytes || len(event.UserID) > userIdentityMaxUserIDBytes || (event.SourceKey != "" && (len(event.SourceKey) != 64 || !isHexString(event.SourceKey))) || len(event.SourceName) > requestLogMaxSiteNameBytes || len(event.Authorization) > 8192 || len(event.Body) > maxNodeRequestEventBodyBytes || len(event.ContentType) > 128 || len(event.ContentEncoding) > 64 || len(event.ResponseBody) > maxNodeRequestEventResponseBodyBytes || len(event.ResponseContentType) > 128 || len(event.ResponseContentEncoding) > 64 || len(event.ResourceCategory) > 32 || len(event.UpstreamUserAgent) > 512 || len(event.BackendAddress) > 2048 || len(event.InboundColo) > 64 || len(event.OutboundColo) > 64 || event.RecordedAtMS <= 0 || (event.Priority != "" && event.Priority != nodeEventPriorityCritical && event.Priority != nodeEventPriorityBestEffort) {
		return errors.New("invalid request event")
	}
	if !validRequestDiagnosticsWire(event.RequestDiagnostics) {
		return errors.New("invalid request diagnostics")
	}
	if event.WatchHistory != nil {
		if event.WatchHistory.SiteID != event.SiteID || !validWatchHistoryEvent(*event.WatchHistory) {
			return errors.New("invalid watch history event")
		}
		if event.WatchHistory.ClientStopOutcome != "" && event.WatchHistory.ResponseStatusCode != event.StatusCode {
			return errors.New("watch history response status mismatch")
		}
	}
	return nil
}

type authorizedNodeSite struct {
	ID          int64
	PublicHost  string
	HostAliases map[string]struct{}
}

// authorizedNodeSitesTx is the single source of truth for report-side site
// authorization. A site remains authorized while desired/applied points at the
// reporting node and, after a completed DNS move, through its bounded drain
// window so admitted streams can report their final traffic.
func authorizedNodeSitesTx(tx *sql.Tx, nodeID, nowMS int64) (map[int64]authorizedNodeSite, error) {
	rows, err := tx.Query(`
		SELECT s.id, LOWER(TRIM(s.public_host))
		FROM site_node_schedules n
		JOIN sites s ON s.id=n.site_id
		WHERE s.enabled=1
		  AND ((n.enabled=1 AND n.desired_node_id=?) OR n.applied_node_id=?)
	`, nodeID, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]authorizedNodeSite)
	for rows.Next() {
		var site authorizedNodeSite
		if err := rows.Scan(&site.ID, &site.PublicHost); err != nil {
			return nil, err
		}
		site.HostAliases = map[string]struct{}{site.PublicHost: {}}
		result[site.ID] = site
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A disabled route remains authorized for the short finalization window
	// represented by its revocation tombstone. This lets the Agent flush its
	// last counters and queued events after ForceStop without reopening the
	// route for scheduling. Deleted sites have no durable application state to
	// update, so they are intentionally omitted here while the tombstone still
	// drives the Agent-side force stop.
	revocationRows, err := tx.Query(`SELECT r.site_id,
		LOWER(TRIM(COALESCE(NULLIF(r.public_host,''),s.public_host,'')))
		FROM agent_route_revocations r
		LEFT JOIN sites s ON s.id=r.site_id
		WHERE r.node_id=? AND s.id IS NOT NULL
		  AND (r.acked_at_ms<=0 OR r.finalization_expires_at_ms<=0 OR r.finalization_expires_at_ms > ?)`, nodeID, nowMS)
	if err != nil {
		return nil, err
	}
	for revocationRows.Next() {
		var siteID int64
		var host string
		if err := revocationRows.Scan(&siteID, &host); err != nil {
			revocationRows.Close()
			return nil, err
		}
		if siteID <= 0 || host == "" {
			continue
		}
		if _, exists := result[siteID]; !exists {
			result[siteID] = authorizedNodeSite{ID: siteID, PublicHost: host, HostAliases: map[string]struct{}{host: {}}}
		}
	}
	if err := revocationRows.Err(); err != nil {
		revocationRows.Close()
		return nil, err
	}
	if err := revocationRows.Close(); err != nil {
		return nil, err
	}
	// Public-host renames do not create DNS drain rows. Keep old hosts pending
	// until the replacement config is acknowledged, then retain them only for
	// the bounded finalization window so offline Agents do not lose buffered
	// events without widening authorization to another site.
	aliasRows, err := tx.Query(`SELECT site_id, LOWER(TRIM(public_host))
		FROM site_node_host_aliases
		WHERE node_id=?
		  AND (acked_at_ms<=0 OR finalization_expires_at_ms<=0 OR finalization_expires_at_ms>?)`, nodeID, nowMS)
	if err != nil {
		return nil, err
	}
	for aliasRows.Next() {
		var siteID int64
		var host string
		if err := aliasRows.Scan(&siteID, &host); err != nil {
			return nil, err
		}
		if host == "" {
			continue
		}
		if site, ok := result[siteID]; ok {
			if site.HostAliases == nil {
				site.HostAliases = make(map[string]struct{})
			}
			site.HostAliases[host] = struct{}{}
			result[siteID] = site
		}
	}
	if err := aliasRows.Err(); err != nil {
		aliasRows.Close()
		return nil, err
	}
	if err := aliasRows.Close(); err != nil {
		return nil, err
	}
	// A site may have multiple in-flight drain generations. Keep each former
	// host as an alias so late events from an admitted old bundle remain valid.
	drainRows, err := tx.Query(`SELECT d.site_id, LOWER(TRIM(d.public_host))
		FROM site_node_drains d JOIN sites s ON s.id=d.site_id
		WHERE d.node_id=? AND (d.acked_at_ms<=0 OR d.finalization_expires_at_ms<=0 OR d.finalization_expires_at_ms > ?)`, nodeID, nowMS)
	if err != nil {
		return nil, err
	}
	defer drainRows.Close()
	for drainRows.Next() {
		var siteID int64
		var host string
		if err := drainRows.Scan(&siteID, &host); err != nil {
			return nil, err
		}
		if site, ok := result[siteID]; ok {
			if site.HostAliases == nil {
				site.HostAliases = make(map[string]struct{})
			}
			if host != "" {
				site.HostAliases[host] = struct{}{}
			}
			result[siteID] = site
		} else {
			var currentHost string
			if err := tx.QueryRow("SELECT LOWER(TRIM(public_host)) FROM sites WHERE id=?", siteID).Scan(&currentHost); err == nil {
				result[siteID] = authorizedNodeSite{ID: siteID, PublicHost: currentHost, HostAliases: map[string]struct{}{host: {}}}
			}
		}
	}
	return result, drainRows.Err()
}

func authorizedNodeSiteHost(sites map[int64]authorizedNodeSite, siteID int64, host string) bool {
	site, ok := sites[siteID]
	if !ok {
		return false
	}
	normalized := requestPublicHost(strings.TrimSpace(host))
	if normalized == "" {
		return false
	}
	if strings.EqualFold(normalized, site.PublicHost) {
		return true
	}
	for alias := range site.HostAliases {
		if strings.EqualFold(normalized, alias) {
			return true
		}
	}
	return false
}

// authorizedNodeSiteForStat accepts legacy Host-only reports but requires the
// supplied host to match when a current Agent includes its stable SiteID.
func authorizedNodeSiteForStat(sites map[int64]authorizedNodeSite, stat NodeSiteStat) (authorizedNodeSite, bool) {
	if stat.SiteID > 0 {
		site, ok := sites[stat.SiteID]
		return site, ok && authorizedNodeSiteHost(sites, stat.SiteID, stat.Host)
	}
	host := requestPublicHost(strings.TrimSpace(stat.Host))
	for _, site := range sites {
		if authorizedNodeSiteHost(sites, site.ID, host) {
			return site, true
		}
	}
	return authorizedNodeSite{}, false
}

func (d *DB) authorizedNodeSitesForAgentToken(token string) (int64, map[int64]authorizedNodeSite, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	var nodeID int64
	if err := tx.QueryRow("SELECT id FROM control_nodes WHERE agent_token_hash=?", hashNodeToken(token)).Scan(&nodeID); errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errInvalidAgentToken
	} else if err != nil {
		return 0, nil, err
	}
	sites, err := authorizedNodeSitesTx(tx, nodeID, time.Now().UnixMilli())
	if err != nil {
		return 0, nil, err
	}
	return nodeID, sites, nil
}

func (d *DB) recordAgentSecurityRejection(nodeID, siteID int64, category string) {
	if d == nil {
		return
	}
	d.agentSecurityRejected.Add(1)
	switch category {
	case "request-event":
		d.agentSecurityRequestEvent.Add(1)
	case "site-stats":
		d.agentSecuritySiteStat.Add(1)
	case "media-counts":
		d.agentSecurityMediaCount.Add(1)
	case "retention":
		d.agentSecurityRetention.Add(1)
	case "observation":
		d.agentSecurityObservation.Add(1)
	}
	d.agentSecurityLastRejectedMS.Store(time.Now().UnixMilli())
	// SiteID is deliberately excluded from the log key. It is attacker
	// controlled input and must not create an unbounded map entry per spoofed
	// site. One bounded key per node/category is sufficient for rate limiting.
	key := fmt.Sprintf("%d:%s", nodeID, category)
	now := time.Now()
	d.agentSecurityMu.Lock()
	if d.agentSecurityLastLog == nil {
		d.agentSecurityLastLog = make(map[string]time.Time)
	}
	for existingKey, timestamp := range d.agentSecurityLastLog {
		if now.Sub(timestamp) >= 10*time.Minute {
			delete(d.agentSecurityLastLog, existingKey)
		}
	}
	if len(d.agentSecurityLastLog) >= 4096 {
		var oldestKey string
		var oldest time.Time
		for existingKey, timestamp := range d.agentSecurityLastLog {
			if oldestKey == "" || timestamp.Before(oldest) {
				oldestKey, oldest = existingKey, timestamp
			}
		}
		if oldestKey != "" {
			delete(d.agentSecurityLastLog, oldestKey)
		}
	}
	last := d.agentSecurityLastLog[key]
	if last.IsZero() || now.Sub(last) >= time.Minute {
		d.agentSecurityLastLog[key] = now
		d.agentSecurityMu.Unlock()
		log.Printf("[agent-security] rejected unauthorized site report node_id=%d site_id=%d category=%s", nodeID, siteID, category)
		return
	}
	d.agentSecurityMu.Unlock()
}

func (d *DB) agentSecuritySnapshot() AgentSecurityDiagnostics {
	if d == nil {
		return AgentSecurityDiagnostics{}
	}
	result := AgentSecurityDiagnostics{
		RejectedTotal: d.agentSecurityRejected.Load(),
		RequestEvent:  d.agentSecurityRequestEvent.Load(),
		SiteStat:      d.agentSecuritySiteStat.Load(),
		MediaCount:    d.agentSecurityMediaCount.Load(),
		Retention:     d.agentSecurityRetention.Load(),
		Observation:   d.agentSecurityObservation.Load(),
	}
	if timestamp := d.agentSecurityLastRejectedMS.Load(); timestamp > 0 {
		result.LastRejectedAt = time.UnixMilli(timestamp).UTC().Format(time.RFC3339)
	}
	return result
}

func isHexString(value string) bool {
	if value == "" {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

type appliedNodeSourceName struct {
	siteID     int64
	sourceKey  string
	authority  string
	sourceName string
}

func (d *DB) recordNodeRequestEventTx(tx *sql.Tx, nodeID int64, event NodeRequestEvent, appliedSourceNames *[]appliedNodeSourceName) error {
	var siteName string
	if err := tx.QueryRow("SELECT name FROM sites WHERE id=?", event.SiteID).Scan(&siteName); err != nil {
		return nil
	}
	category := event.ResourceCategory
	if !validRequestLogCategory(category) && !(category == "" && event.DiagnosticsVersion == requestDiagnosticsVersion) {
		path, _, _ := strings.Cut(event.Path, "?")
		category = classifyRequestLogResource(&http.Request{Method: event.Method, URL: &url.URL{Path: path}})
	}
	var finalNode string
	if err := tx.QueryRow("SELECT name FROM control_nodes WHERE id=?", nodeID).Scan(&finalNode); err != nil {
		finalNode = fmt.Sprintf("节点 #%d", nodeID)
	}
	backendAddress := event.BackendAddress
	if backendAddress == "" && event.DiagnosticsVersion == 0 {
		backendAddress = fmt.Sprintf("node:%d", nodeID)
	}
	settings := d.currentSystemSettings()
	userName := event.UserName
	if settings.LogWriteUser && userName == "" && event.UserID != "" {
		userName = d.lookupPersistedUserNameTx(tx, event.SiteID, event.SourceKey, event.UserID)
		if userName == "" && event.SourceKey != "" {
			userName = d.lookupUniquePersistedUserNameByIDTx(tx, event.SiteID, event.UserID)
		}
	}
	sourceName := requestLogSafeText(event.SourceName, requestLogMaxSiteNameBytes)
	knownSourceName := d.resolvePathTargetSourceName(event.SiteID, event.SourceKey, backendAddress)
	if settings.LogWriteNode && sourceName == "" && (event.SourceKey != "" || backendAddress != "") {
		sourceName = knownSourceName
	}
	entry, accepted, filterErr := filterAndSanitizeRequestLogEvent(settings, requestLogEvent{
		RequestDiagnostics: event.RequestDiagnostics,
		SiteID:             event.SiteID, SiteName: siteName, SourceName: sourceName, FinalNode: finalNode,
		UserName: userName, UserID: event.UserID, SourceKey: event.SourceKey, ResourceCategory: category,
		StatusCode: event.StatusCode, ClientIP: event.ClientIP, UserAgent: event.UserAgent,
		UpstreamUserAgent: event.UpstreamUserAgent, BackendAddress: backendAddress,
		InboundColo: event.InboundColo, OutboundColo: event.OutboundColo, Method: event.Method, Path: event.Path,
	})
	if filterErr != nil {
		d.droppedRequestLogs.Add(1)
	}
	if !accepted {
		return nil
	}
	if settings.LogWriteNode && entry.SourceName != "" && len(entry.SourceKey) == 64 && isHexString(entry.SourceKey) {
		if _, err := tx.Exec(`INSERT INTO watch_history_sources (site_id, source_key, source_address, source_name)
			SELECT ?, ?, '', ? WHERE EXISTS (SELECT 1 FROM sites WHERE id=?)
			ON CONFLICT(site_id, source_key) DO UPDATE SET source_name=excluded.source_name`,
			entry.SiteID, entry.SourceKey, entry.SourceName, entry.SiteID); err != nil {
			return err
		}
		if knownSourceName != entry.SourceName {
			if err := backfillRecentRequestLogSourceNameTx(tx, entry.SiteID, entry.SourceKey, entry.SourceName, event.RecordedAtMS); err != nil {
				return err
			}
		}
		if appliedSourceNames != nil {
			*appliedSourceNames = append(*appliedSourceNames, appliedNodeSourceName{
				siteID:     entry.SiteID,
				sourceKey:  entry.SourceKey,
				authority:  pathTargetCanonicalAuthorityString(backendAddress),
				sourceName: entry.SourceName,
			})
		}
	}
	timelineAtMS := int64(0)
	if settings.LogWriteTimeline {
		timelineAtMS = event.RecordedAtMS
		if event.TimelineAtMS != nil && *event.TimelineAtMS >= 0 && *event.TimelineAtMS <= event.RecordedAtMS {
			timelineAtMS = *event.TimelineAtMS
		}
	}
	_, err := tx.Exec(`INSERT INTO request_logs(site_id,site_name,source_name,final_node,user_name,user_id,source_key,resource_category,status_code,client_ip,user_agent,upstream_user_agent,backend_address,inbound_colo,outbound_colo,method,path,recorded_at_ms,timeline_at_ms,diagnostics_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, entry.SiteID, entry.SiteName, entry.SourceName, entry.FinalNode, entry.UserName, entry.UserID, entry.SourceKey, entry.ResourceCategory, entry.StatusCode, entry.ClientIP, entry.UserAgent, entry.UpstreamUserAgent, entry.BackendAddress, entry.InboundColo, entry.OutboundColo, entry.Method, entry.Path, event.RecordedAtMS, timelineAtMS, requestDiagnosticsJSON(entry.RequestDiagnostics))
	if err == nil && settings.LogWriteClientIP {
		d.notifyRequestLogClientIP(entry.ClientIP)
	}
	return err
}

func recordNodeSiteTrafficTx(tx *sql.Tx, nodeID int64, counterEpoch string, stat *NodeSiteStat, nowMS int64, allowedSites map[int64]authorizedNodeSite, delayedFullReport bool, identity nodeTrafficReportIdentity) (bool, error) {
	return recordNodeTrafficPeriodTx(tx, nodeID, counterEpoch, stat, nowMS, allowedSites, delayedFullReport, identity)
}

type nodeReportCommitResult struct {
	node                         ControlNode
	acceptedSiteIDs              []int64
	appliedTelemetrySiteIDs      []int64
	appliedTelemetryStats        []NodeSiteStat
	discardedSiteIDs             []int64
	acceptedMediaSiteIDs         []int64
	discardedMediaSiteIDs        []int64
	acceptedRetentionSiteIDs     []int64
	discardedRetentionSiteIDs    []int64
	acceptedObservationSiteIDs   []int64
	discardedObservationSiteIDs  []int64
	acceptedUserIdentitySiteIDs  []int64
	discardedUserIdentitySiteIDs []int64
	appliedUserIdentities        []NodeUserIdentity
	appliedSourceNames           []appliedNodeSourceName
	acceptedNew                  []NodeRequestEvent
	acceptedDuplicate            []NodeRequestEvent
	pendingEffects               []NodeRequestEvent
	discardedIDs                 []int64
	discardedUIDs                []string
}

func appendUniqueNodeSiteID(ids *[]int64, siteID int64) {
	if siteID <= 0 {
		return
	}
	for _, existing := range *ids {
		if existing == siteID {
			return
		}
	}
	*ids = append(*ids, siteID)
}

func appendNodeEventIdentity(ids *[]int64, uids *[]string, event NodeRequestEvent) {
	if event.EventID > 0 {
		*ids = append(*ids, event.EventID)
	}
	if len(event.EventUID) == 32 && isHexString(event.EventUID) {
		*uids = append(*uids, event.EventUID)
	}
}

// agentLeaseTTL is how long a claimed Agent lease stays valid without a
// renewal. Agents report every five seconds and renew on every accepted report
// and config fetch, so a healthy lease never lapses; a lapsed lease means the
// owning Agent stopped reporting and may be taken over by another session.
const agentLeaseTTL = 90 * time.Second

// claimAgentLeaseTx binds a process session to the node before the first
// report is accepted. A newer session epoch rotates the lease; an older
// session can no longer overwrite state after a restart or failover. A lease
// whose TTL lapsed proves the owning Agent stopped reporting, so another
// enrolled session may take the node over: the takeover rotates the lease and
// stamps a fresh expiry, and the superseded session can only reclaim after the
// new lease itself expires.
func claimAgentLeaseTx(tx *sql.Tx, nodeID int64, sessionID string, sessionEpoch int64, now time.Time) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || sessionEpoch <= 0 {
		var activeSession, lease string
		if err := tx.QueryRow("SELECT active_agent_session_id, agent_lease_id FROM control_nodes WHERE id=?", nodeID).Scan(&activeSession, &lease); err != nil {
			return "", err
		}
		if strings.TrimSpace(activeSession) != "" {
			return "", errStaleAgentSession
		}
		return strings.TrimSpace(lease), nil
	}
	var activeSession, lease string
	var activeEpoch, activeExpiryMS int64
	if err := tx.QueryRow("SELECT active_agent_session_id,agent_session_epoch,agent_lease_id,agent_lease_expires_at_ms FROM control_nodes WHERE id=?", nodeID).Scan(&activeSession, &activeEpoch, &lease, &activeExpiryMS); err != nil {
		return "", err
	}
	activeSession = strings.TrimSpace(activeSession)
	lease = strings.TrimSpace(lease)
	nowMS := now.UnixMilli()
	expiresMS := now.Add(agentLeaseTTL).UnixMilli()
	if activeSession == sessionID && activeEpoch == sessionEpoch && lease != "" {
		// Same session reclaiming through the config path: renew the window.
		if _, err := tx.Exec("UPDATE control_nodes SET agent_lease_expires_at_ms=?,updated_at_ms=? WHERE id=?", expiresMS, nowMS, nodeID); err != nil {
			return "", err
		}
		return lease, nil
	}
	leaseExpired := activeSession != "" && activeExpiryMS > 0 && nowMS > activeExpiryMS
	if activeSession != "" && !leaseExpired && sessionEpoch <= activeEpoch {
		return "", errStaleAgentSession
	}
	newLease, err := newNodeToken()
	if err != nil {
		return "", err
	}
	// The claiming session keeps its own epoch so its subsequent reports keep
	// matching the stored (session, epoch, lease) triple. Fencing against the
	// superseded owner is preserved by the rotated lease ID: the old lease can
	// never validate again, and reclaiming it requires the new lease to expire.
	if _, err := tx.Exec("UPDATE control_nodes SET active_agent_session_id=?,agent_session_epoch=?,agent_lease_id=?,agent_lease_expires_at_ms=?,updated_at_ms=? WHERE id=?", sessionID, sessionEpoch, newLease, expiresMS, nowMS, nodeID); err != nil {
		return "", err
	}
	return newLease, nil
}

// saturatingAddInt64 adds two byte counters without wrapping: a counter that
// reaches the int64 ceiling must read as the ceiling, not wrap negative and
// get zeroed by downstream clamp-to-zero logic.
func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func (d *DB) recordNodeReportCommit(agentToken string, report NodeReport, now time.Time, sourceIP string) (nodeReportCommitResult, error) {
	result := nodeReportCommitResult{}
	validEvents := make([]NodeRequestEvent, 0, len(report.Events))
	for _, event := range report.Events {
		if validateNodeRequestEvent(event) == nil {
			validEvents = append(validEvents, event)
			continue
		}
		appendNodeEventIdentity(&result.discardedIDs, &result.discardedUIDs, event)
	}
	report.Events = validEvents
	if err := validateNodeReport(report); err != nil {
		return nodeReportCommitResult{}, err
	}
	if err := d.resetDueNodeCycles(now); err != nil {
		return nodeReportCommitResult{}, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nodeReportCommitResult{}, err
	}
	defer tx.Rollback()

	var id, lastSequence, lastRX, lastTX, cycleStartedAtMS, lastSeenAtMS int64
	var previousApplyFailures int64
	var cacheClearGeneration int64
	var lastBootID, lastSessionID, activeSessionID, desiredConfigHash, previousApplyError, previousAgentVersion, agentLeaseID, previousInterfacesJSON, previousAddressesJSON string
	var legacyAddress, addressSource, nodeDNSPublish, nodeAddressV4, nodeAddressV6, nodeAddressV6Source, selectedInterfaces string
	var activeSessionEpoch int64
	var configDirty, configRevision, desiredConfigRevision, appliedConfigRevision int64
	var lastCounters string
	err = tx.QueryRow(`SELECT id,last_sequence,last_raw_rx_bytes,last_raw_tx_bytes,cycle_started_at_ms,last_seen_at_ms,last_boot_id,last_report_session_id,active_agent_session_id,agent_session_epoch,agent_lease_id,cache_clear_generation,desired_config_hash,config_dirty,agent_apply_error,agent_apply_failures,config_revision,desired_config_revision,applied_config_revision,agent_version,address,address_source,reported_interfaces,dns_publish,address_v4,address_v6,address_v6_source,reported_net_addresses,billing_interfaces,last_nic_counters FROM control_nodes WHERE agent_token_hash=?`, hashNodeToken(agentToken)).Scan(
		&id, &lastSequence, &lastRX, &lastTX, &cycleStartedAtMS, &lastSeenAtMS, &lastBootID, &lastSessionID, &activeSessionID, &activeSessionEpoch, &agentLeaseID, &cacheClearGeneration, &desiredConfigHash, &configDirty, &previousApplyError, &previousApplyFailures, &configRevision, &desiredConfigRevision, &appliedConfigRevision, &previousAgentVersion, &legacyAddress, &addressSource, &previousInterfacesJSON, &nodeDNSPublish, &nodeAddressV4, &nodeAddressV6, &nodeAddressV6Source, &previousAddressesJSON, &selectedInterfaces, &lastCounters)
	if errors.Is(err, sql.ErrNoRows) {
		return nodeReportCommitResult{}, errInvalidAgentToken
	}
	if err != nil {
		return nodeReportCommitResult{}, err
	}
	if activeSessionID != "" && strings.TrimSpace(report.AgentLeaseID) == "" && report.SessionEpoch == 0 {
		return nodeReportCommitResult{}, errStaleAgentSession
	}
	if strings.TrimSpace(report.AgentLeaseID) != "" || report.SessionEpoch > 0 {
		if strings.TrimSpace(report.AgentLeaseID) == "" || report.SessionEpoch <= 0 || strings.TrimSpace(report.ReportSessionID) != strings.TrimSpace(activeSessionID) || report.SessionEpoch != activeSessionEpoch || strings.TrimSpace(report.AgentLeaseID) != strings.TrimSpace(agentLeaseID) {
			return nodeReportCommitResult{}, errStaleAgentSession
		}
	}

	// Authorization and every report mutation use one transaction. A scheduler
	// transition therefore resolves as either authorized-and-committed or
	// unauthorized-and-discarded; ACKs are never inferred from a preflight.
	allowedSites, err := authorizedNodeSitesTx(tx, id, now.UnixMilli())
	if err != nil {
		return nodeReportCommitResult{}, err
	}

	legacyBootID := strings.TrimSpace(report.BootID)
	sessionID := strings.TrimSpace(report.ReportSessionID)
	if sessionID == "" {
		sessionID = legacyBootID
	}
	siteEpoch := strings.TrimSpace(report.SiteCounterEpoch)
	counterEpoch := strings.TrimSpace(report.CounterEpoch)
	if counterEpoch == "" {
		counterEpoch = legacyBootID
	}
	// Site proxy counters are independent from the host network interface
	// counters above. Bind them to the Agent report session and the applied
	// runtime configuration so a process restart or hot apply starts a fresh
	// epoch even when the kernel boot/interface epoch is unchanged.
	siteCounterEpoch := sessionID
	if siteCounterEpoch == "" {
		siteCounterEpoch = legacyBootID
	}
	if siteEpoch != "" {
		// A monotonic Agent-side apply epoch distinguishes A→B→A route
		// transitions even when the configuration hash returns to an earlier
		// value within the same process session.
		siteCounterEpoch += ":" + siteEpoch
	} else if appliedHash := strings.TrimSpace(report.AppliedConfigHash); appliedHash != "" {
		siteCounterEpoch += ":" + appliedHash
	} else if counterEpoch != "" {
		siteCounterEpoch += ":" + counterEpoch
	}
	// Preserve the captured report identity before host counter ordering clamps
	// report.Sequence. Site periods use their own durable watermarks.
	siteReportIdentity := nodeTrafficReportIdentity{sessionID: sessionID, source: siteCounterEpoch, runtimeEpoch: siteEpoch, sequence: report.Sequence}
	if activeSessionID != "" {
		// Lease validation above makes earlier process sessions unreachable.
		// Keep one watermark per period only within the current session rather
		// than accumulating every process's periods over the node's lifetime.
		if _, err := tx.Exec("DELETE FROM node_site_counter_epochs WHERE node_id=? AND report_session_id<>?", id, sessionID); err != nil {
			return nodeReportCommitResult{}, err
		}
	}
	deltaRX, deltaTX := int64(0), int64(0)
	reading := nicReading{counterEpoch, report.RXBytes, report.TXBytes, report.NICCounters}
	current, label, _ := reading.selected(strings.TrimSpace(report.InterfaceName),parseBillingInterfacesCSV(selectedInterfaces))
	report.InterfaceName, counterEpoch, report.RXBytes, report.TXBytes, report.NICCounters = label, current.epoch, current.rx, current.tx, current.devices
	if sessionID != lastSessionID || report.Sequence > lastSequence {
		deltaRX, deltaTX, _ = current.delta(storedNICReading(lastBootID, lastRX, lastTX, lastCounters))
	}
	periodDeltaRX, periodDeltaTX := deltaRX, deltaTX
	if cycleStartedAtMS > 0 && lastSeenAtMS > 0 && lastSeenAtMS < cycleStartedAtMS {
		periodDeltaRX = prorateCrossCycleBytes(deltaRX, lastSeenAtMS, cycleStartedAtMS, now.UnixMilli())
		periodDeltaTX = prorateCrossCycleBytes(deltaTX, lastSeenAtMS, cycleStartedAtMS, now.UnixMilli())
	}
	delayedFullReport := sessionID == lastSessionID && report.Sequence <= lastSequence
	if delayedFullReport {
		deltaRX, deltaTX = 0, 0
		periodDeltaRX, periodDeltaTX = 0, 0
		report.RXBytes, report.TXBytes, report.Sequence = lastRX, lastTX, lastSequence
		if previousAgentVersion != "" {
			report.AgentVersion = previousAgentVersion
		}
		report.NetworkInterfaces, report.NetAddresses = nil, nil
		if json.Unmarshal([]byte(previousInterfacesJSON), &report.NetworkInterfaces) != nil {
			report.NetworkInterfaces = nil
		}
		if json.Unmarshal([]byte(previousAddressesJSON), &report.NetAddresses) != nil {
			report.NetAddresses = nil
		}
		sourceIP = ""
	}
	if err := recordClientAccessPolicyAckTx(tx, id, report, now, delayedFullReport); err != nil {
		return nodeReportCommitResult{}, err
	}
	reportedApplyError := strings.TrimSpace(report.ApplyError)
	applyError := reportedApplyError
	listenerError := strings.TrimSpace(report.ListenerError)
	appliedHash := strings.TrimSpace(report.AppliedConfigHash)
	desiredHash := strings.TrimSpace(desiredConfigHash)
	clearAppliedConfig := false
	if applyError == "" && listenerError == "" {
		if report.AppliedConfigRevision > 0 {
			clearAppliedConfig = report.AppliedConfigRevision == configRevision &&
				report.AppliedConfigRevision == desiredConfigRevision &&
				appliedHash != "" && appliedHash == desiredHash
		} else {
			// Legacy Agents do not send a revision. They may acknowledge a
			// non-blank desired hash, but can never clear a deliberate blank
			// invalidation marker left by a newer configuration revision.
			clearAppliedConfig = appliedHash != "" && desiredHash != "" && appliedHash == desiredHash
		}
	}
	legacyDiagnostic := false
	if applyError == "" && appliedHash == "" {
		// Older Agents do not know about apply_error. Preserve an existing
		// diagnostic until a report confirms that the desired configuration was
		// actually applied, instead of letting a legacy heartbeat erase it.
		applyError = strings.TrimSpace(previousApplyError)
		legacyDiagnostic = applyError != ""
	}
	applyErrorAtMS := int64(0)
	applyFailures := int64(0)
	if applyError != "" {
		if !legacyDiagnostic && (report.ApplyFailures > 0 || report.ApplyErrorAtMS > 0) {
			// Current Agents report the number and timestamp of the actual apply
			// attempt. Heartbeats must not increment these values.
			applyFailures = report.ApplyFailures
			if applyFailures < 1 {
				applyFailures = 1
			}
			applyErrorAtMS = report.ApplyErrorAtMS
			if applyErrorAtMS <= 0 {
				applyErrorAtMS = now.UnixMilli()
			}
		} else if legacyDiagnostic {
			// A legacy heartbeat only carries the previous error. Preserve its
			// counters rather than treating every heartbeat as another attempt.
			applyFailures = previousApplyFailures
			applyErrorAtMS = now.UnixMilli()
		} else if applyError == strings.TrimSpace(previousApplyError) {
			applyFailures = previousApplyFailures + 1
			applyErrorAtMS = now.UnixMilli()
		} else {
			applyFailures = 1
			applyErrorAtMS = now.UnixMilli()
		}
	} else if clearAppliedConfig {
		// A matching applied hash is the only successful completion signal. It
		// clears the previous failure and its counters atomically with the report.
		applyErrorAtMS = 0
		applyFailures = 0
	}
	addressesJSON, _ := json.Marshal(normalizeReportedNodeNetAddresses(report.NetAddresses))
	reportedInterfaces := normalizeReportedNetworkInterfaces(report.NetworkInterfaces)
	if !agentSupportsNetworkInterfaceInventory(report.AgentVersion) {
		// Older Agents do not send interface inventory. Preserve a previously
		// collected list during a rolling upgrade instead of erasing it.
		_ = json.Unmarshal([]byte(previousInterfacesJSON), &reportedInterfaces)
		reportedInterfaces = normalizeReportedNetworkInterfaces(reportedInterfaces)
	}
	interfacesJSON, _ := json.Marshal(reportedInterfaces)
	if delayedFullReport {
		// Out-of-order delayed heartbeats must never regress runtime config,
		// listener/apply errors, or interface inventory from a newer sequence.
		// A retry may renew the process lease, but it does not advance the
		// NIC reading. Keep its original time boundary for both cross-cycle
		// proration and the offline calibration guard.
		if _, err = tx.Exec(`UPDATE control_nodes SET
			cache_clear_applied_generation=CASE WHEN ? > cache_clear_applied_generation AND ? <= ? THEN ? ELSE cache_clear_applied_generation END,
			agent_lease_expires_at_ms=?,
			updated_at_ms=? WHERE id=?`,
			report.CacheClearGeneration, report.CacheClearGeneration, cacheClearGeneration, report.CacheClearGeneration,
			now.Add(agentLeaseTTL).UnixMilli(), now.UnixMilli(), id); err != nil {
			return nodeReportCommitResult{}, err
		}
	} else {
		if _, err = tx.Exec(`UPDATE control_nodes SET
				period_rx_bytes=CASE WHEN period_rx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE period_rx_bytes + ? END,
				period_tx_bytes=CASE WHEN period_tx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE period_tx_bytes + ? END,
				lifetime_rx_bytes=CASE WHEN lifetime_rx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE lifetime_rx_bytes + ? END,
				lifetime_tx_bytes=CASE WHEN lifetime_tx_bytes > 9223372036854775807 - ? THEN 9223372036854775807 ELSE lifetime_tx_bytes + ? END,
				last_raw_rx_bytes=?,last_raw_tx_bytes=?,last_nic_counters=?,
				last_boot_id=?,last_report_session_id=?,last_sequence=?,interface_name=?,agent_version=?,reported_net_addresses=?,reported_interfaces=?,applied_config_hash=?,applied_config_revision=?,agent_apply_error=?,agent_apply_error_at_ms=?,agent_apply_failures=?,agent_listener_error=?,event_spool_error=?,event_queue_depth=?,event_dropped=?,config_dirty=CASE WHEN ? THEN 0 ELSE config_dirty END,cache_clear_applied_generation=CASE WHEN ? > cache_clear_applied_generation AND ? <= ? THEN ? ELSE cache_clear_applied_generation END,agent_lease_expires_at_ms=?,last_seen_at_ms=?,updated_at_ms=? WHERE id=?`,
			periodDeltaRX, periodDeltaRX, periodDeltaTX, periodDeltaTX, deltaRX, deltaRX, deltaTX, deltaTX, report.RXBytes, report.TXBytes, encodeNICCounters(report.NICCounters), counterEpoch, sessionID, report.Sequence,
			strings.TrimSpace(report.InterfaceName), strings.TrimSpace(report.AgentVersion), string(addressesJSON), string(interfacesJSON), appliedHash, report.AppliedConfigRevision, applyError, applyErrorAtMS, applyFailures, listenerError, strings.TrimSpace(report.EventSpoolError), report.EventQueueDepth, report.EventDropped,
			clearAppliedConfig,
			report.CacheClearGeneration, report.CacheClearGeneration, cacheClearGeneration, report.CacheClearGeneration,
			now.Add(agentLeaseTTL).UnixMilli(), now.UnixMilli(), now.UnixMilli(), id); err != nil {
			return nodeReportCommitResult{}, err
		}
		if err := recordNICIntervalTx(tx, id, deltaRX, deltaTX, lastSeenAtMS, now.UnixMilli()); err != nil {
			return nodeReportCommitResult{}, err
		}
		if clearAppliedConfig && report.AppliedConfigRevision > 0 {
			// The node's current port is now the listener from the config this exact
			// report acknowledged. A pending/failed config leaves the previously
			// applied site entry port untouched.
			if _, err := tx.Exec(`UPDATE site_node_schedules SET applied_node_port=(
				SELECT https_port FROM control_nodes WHERE id=?),updated_at_ms=? WHERE applied_node_id=?`, id, now.UnixMilli(), id); err != nil {
				return nodeReportCommitResult{}, err
			}
		}
	}
	// Adopt only empty address slots from Agent hints. Manual values are never
	// overwritten; DNS publication remains controlled by dns_publish. Older NAT
	// enrollments stored only the observed legacy address, so repair that family
	// even when the Agent legitimately reports no public interface addresses.
	manualLegacyV4 := nodeLegacyAddressProtectsFamily(legacyAddress, addressSource, nodeAddressV6Source, "v4")
	manualLegacyV6 := nodeLegacyAddressProtectsFamily(legacyAddress, addressSource, nodeAddressV6Source, "v6")
	oldListenerNode := ControlNode{Address: legacyAddress, AddressV4: nodeAddressV4, AddressV6: nodeAddressV6, DNSPublish: nodeDNSPublish}
	noIPv6 := nodeReportsNoIPv6(report.AgentVersion, reportedInterfaces, report.NetAddresses)
	if !delayedFullReport && noIPv6 && !manualLegacyV6 && nodeAddressSourceIsAutomatic(nodeAddressV6Source) {
		automaticAddressV6 := nodeAddressV6
		legacyV4, legacyV6 := publicNodeAddressFamilies(legacyAddress)
		automaticLegacyIPv6 := nodeAddressSourceIsAutomatic(addressSource) &&
			legacyV6 != "" && legacyV6 == strings.TrimSpace(automaticAddressV6)
		nodeAddressV6, nodeAddressV6Source = "", ""
		if automaticLegacyIPv6 {
			legacyAddress = nodeAddressV4
			if legacyAddress == "" && legacyV4 != "" && nodeAddressSourceIsAutomatic(addressSource) {
				legacyAddress = legacyV4
			}
		}
		if _, err := tx.Exec(`UPDATE control_nodes SET address=?,address_v6='',address_v6_source='' WHERE id=?`, legacyAddress, id); err != nil {
			return nodeReportCommitResult{}, err
		}
	}
	var hintedV4, hintedV6 string
	var inferredV4Source, inferredV6Source string
	for _, candidate := range report.NetAddresses {
		if strings.EqualFold(strings.TrimSpace(candidate.Interface), "controller") {
			continue
		}
		v4, v6 := publicNodeAddressFamilies(candidate.Address)
		if hintedV4 == "" {
			hintedV4 = v4
			if v4 != "" && strings.TrimSpace(nodeAddressV4) == "" {
				inferredV4Source = nodeAddressSourceReport
			}
		}
		if hintedV6 == "" {
			hintedV6 = v6
			if v6 != "" && strings.TrimSpace(nodeAddressV6) == "" {
				inferredV6Source = nodeAddressSourceReport
			}
		}
	}
	// Agent interface reports correctly omit NAT/private addresses. The
	// authenticated request's observed source supplies the public egress
	// address in that case, including when the Controller sits behind a
	// configured trusted reverse proxy.
	observedV4, observedV6 := publicNodeAddressFamilies(sourceIP)
	if manualLegacyV4 {
		hintedV4, observedV4 = "", ""
		inferredV4Source = ""
	}
	if manualLegacyV6 {
		hintedV6, observedV6 = "", ""
		inferredV6Source = ""
	}
	if noIPv6 {
		hintedV6, observedV6 = "", ""
		inferredV6Source = ""
	}
	// A real public interface hint takes precedence over an old observed
	// enrollment address. The legacy value is only a fallback for NAT-only
	// reports, not a replacement for newly observed public-family telemetry.
	// Agent interface hints may fill empty family slots, but only an address
	// observed by this Controller can refresh an already populated automatic
	// slot. This keeps a token holder from redirecting DNS through report JSON.
	// Controller-observed addresses are a NAT fallback. If the Agent reports a
	// real public interface address for this family, keep that ingress address:
	// a multi-homed node may egress through a different SNAT address that cannot
	// accept incoming proxy traffic.
	replaceObservedV4 := (hintedV4 == "" || hintedV4 == observedV4) && observedV4 != "" && strings.TrimSpace(nodeAddressV4) != "" && nodeAddressSourceIsAutomatic(addressSource) && observedV4 != strings.TrimSpace(nodeAddressV4)
	replaceObservedV6 := (hintedV6 == "" || hintedV6 == observedV6) && observedV6 != "" && strings.TrimSpace(nodeAddressV6) != "" && nodeAddressSourceIsAutomatic(nodeAddressV6Source) && observedV6 != strings.TrimSpace(nodeAddressV6)
	if replaceObservedV4 {
		hintedV4, inferredV4Source = observedV4, nodeAddressSourceReport
	} else if hintedV4 == "" {
		hintedV4 = observedV4
		if hintedV4 != "" && strings.TrimSpace(nodeAddressV4) == "" {
			inferredV4Source = nodeAddressSourceReport
		}
	}
	if replaceObservedV6 {
		hintedV6, inferredV6Source = observedV6, nodeAddressSourceReport
	} else if hintedV6 == "" {
		hintedV6 = observedV6
		if hintedV6 != "" && strings.TrimSpace(nodeAddressV6) == "" {
			inferredV6Source = nodeAddressSourceReport
		}
	}
	if !delayedFullReport && addressSource == nodeAddressSourceEnrollment {
		v4, v6 := publicNodeAddressFamilies(legacyAddress)
		if hintedV4 == "" {
			hintedV4 = v4
			if v4 != "" && strings.TrimSpace(nodeAddressV4) == "" {
				inferredV4Source = nodeAddressSourceEnrollment
			}
		}
		if hintedV6 == "" && !noIPv6 {
			hintedV6 = v6
			if v6 != "" {
				inferredV6Source = nodeAddressSourceEnrollment
			}
		}
	}
	if hintedV4 != "" || hintedV6 != "" {
		newLegacyAddress := legacyAddress
		legacyV4, legacyV6 := publicNodeAddressFamilies(legacyAddress)
		if strings.TrimSpace(legacyAddress) == "" {
			if hintedV4 != "" {
				newLegacyAddress = hintedV4
			} else if hintedV6 != "" {
				newLegacyAddress = hintedV6
			}
		} else if hintedV4 != "" && legacyV4 != "" && nodeAddressSourceIsAutomatic(addressSource) &&
			(strings.TrimSpace(nodeAddressV4) == "" || replaceObservedV4) {
			newLegacyAddress = hintedV4
		} else if hintedV6 != "" && legacyV6 != "" &&
			(nodeAddressSourceIsAutomatic(nodeAddressV6Source) || (nodeAddressV6Source == "" && nodeAddressSourceIsAutomatic(addressSource))) &&
			(strings.TrimSpace(nodeAddressV6) == "" || replaceObservedV6) {
			newLegacyAddress = hintedV6
		}
		newAddressV6Source := nodeAddressV6Source
		if manualLegacyV6 && newAddressV6Source == "" && hintedV4 != "" {
			// Preserve provenance for a legacy manual IPv6 address when an
			// automatically discovered IPv4 address changes address_source.
			newAddressV6Source = nodeAddressSourceManual
		}
		if _, err := tx.Exec(`UPDATE control_nodes SET address=?,address_source=CASE WHEN (TRIM(address_v4)='' OR ?) AND ?<>'' THEN ? ELSE address_source END,
			address_v4=CASE WHEN TRIM(address_v4)='' OR ? THEN ? ELSE address_v4 END,
			address_v6_source=CASE WHEN (TRIM(address_v6)='' OR ?) AND ?<>'' THEN ? ELSE ? END,
			address_v6=CASE WHEN TRIM(address_v6)='' OR ? THEN ? ELSE address_v6 END,updated_at_ms=? WHERE id=?`,
			newLegacyAddress, replaceObservedV4, inferredV4Source, inferredV4Source,
			replaceObservedV4, hintedV4,
			replaceObservedV6, inferredV6Source, inferredV6Source, newAddressV6Source,
			replaceObservedV6, hintedV6, now.UnixMilli(), id); err != nil {
			return nodeReportCommitResult{}, err
		}
	}
	newAddressV4, newAddressV6 := nodeAddressV4, nodeAddressV6
	if newAddressV4 == "" || replaceObservedV4 {
		newAddressV4 = hintedV4
	}
	if newAddressV6 == "" || replaceObservedV6 {
		newAddressV6 = hintedV6
	}
	newListenerNode := ControlNode{Address: legacyAddress, AddressV4: newAddressV4, AddressV6: newAddressV6, DNSPublish: nodeDNSPublish}
	oldFamily, oldFamilyErr := effectiveNodeListenFamily(oldListenerNode)
	newFamily, newFamilyErr := effectiveNodeListenFamily(newListenerNode)
	listenerFamilyChanged := oldFamily != newFamily || (oldFamilyErr == nil) != (newFamilyErr == nil)
	if listenerFamilyChanged {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET config_hash='',config_pending_since_ms=CASE WHEN enabled=1 THEN ? ELSE 0 END,
			schedule_revision=schedule_revision+1,updated_at_ms=? WHERE desired_node_id=?`, now.UnixMilli(), now.UnixMilli(), id); err != nil {
			return nodeReportCommitResult{}, err
		}
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, id); err != nil {
			return nodeReportCommitResult{}, err
		}
	}
	// A cold-started Agent may report before it has successfully applied the
	// desired runtime config. Start the scheduler's pending clock from that
	// report even when the config hash itself did not change (for example after
	// an Agent process restart). Without this, a persistent apply failure leaves
	// config_pending_since_ms at zero and the automatic failover cooldown can
	// never begin.
	if !delayedFullReport && desiredHash != "" && (appliedHash != desiredHash || applyError != "" || listenerError != "") {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET
			config_pending_since_ms=CASE WHEN config_pending_since_ms=0 THEN ? ELSE config_pending_since_ms END,
			updated_at_ms=CASE WHEN config_pending_since_ms=0 THEN ? ELSE updated_at_ms END
			WHERE enabled=1 AND desired_node_id=? AND config_hash=?`, now.UnixMilli(), now.UnixMilli(), id, desiredHash); err != nil {
			return nodeReportCommitResult{}, err
		}
	} else if !delayedFullReport && clearAppliedConfig && appliedHash != "" && appliedHash == desiredHash {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET config_pending_since_ms=0,updated_at_ms=?
			WHERE enabled=1 AND desired_node_id=? AND config_hash=? AND config_pending_since_ms>0`, now.UnixMilli(), id, appliedHash); err != nil {
			return nodeReportCommitResult{}, err
		}
	}
	// A matching revision is the Agent's acknowledgement that it received the
	// complete transition payload. Start the finalization window only then;
	// commands and drain authorization must survive an offline Agent rather than
	// expiring from their creation timestamp. Legacy Agents that do not support
	// ForceStopSiteIDs stay pending and are handled by the scheduler fallback.
	if !delayedFullReport && clearAppliedConfig && report.AppliedConfigRevision > 0 {
		ackMS := now.UnixMilli()
		finalizeMS := now.Add(siteNodeDrainWindow).UnixMilli()
		if _, err := tx.Exec(`UPDATE site_node_drains SET acked_at_ms=?,finalization_expires_at_ms=?
			WHERE node_id=? AND acked_at_ms<=0`, ackMS, finalizeMS, id); err != nil {
			return nodeReportCommitResult{}, err
		}
		effectiveAgentVersion := strings.TrimSpace(report.AgentVersion)
		if effectiveAgentVersion == "" {
			effectiveAgentVersion = strings.TrimSpace(previousAgentVersion)
		}
		if agentSupportsForceStop(effectiveAgentVersion) {
			if _, err := tx.Exec(`UPDATE agent_route_revocations SET acked_at_ms=?,finalization_expires_at_ms=?
				WHERE node_id=? AND acked_at_ms<=0`, ackMS, finalizeMS, id); err != nil {
				return nodeReportCommitResult{}, err
			}
		}
		if _, err := tx.Exec(`UPDATE site_node_host_aliases SET acked_at_ms=?,finalization_expires_at_ms=?
			WHERE node_id=? AND acked_at_ms<=0`, ackMS, finalizeMS, id); err != nil {
			return nodeReportCommitResult{}, err
		}
	}

	for _, stat := range report.SiteStats {
		host := strings.ToLower(strings.TrimSpace(stat.Host))
		if host == "" || len(host) > 255 || stat.RequestCount < 0 || stat.LastRequestAtMS < 0 || stat.LastStatus < 0 || stat.LastStatus > 999 {
			continue
		}
		authorizedSite, authorized := authorizedNodeSiteForStat(allowedSites, stat)
		if !authorized {
			d.recordAgentSecurityRejection(id, stat.SiteID, "site-stats")
			appendUniqueNodeSiteID(&result.discardedSiteIDs, stat.SiteID)
			continue
		}
		scheduleID := authorizedSite.ID
		statCounterEpoch := siteCounterEpoch
		if stat.CounterEpoch > 0 {
			statCounterEpoch = fmt.Sprintf("%s:%d", siteCounterEpoch, stat.CounterEpoch)
		}
		applied, err := recordNodeSiteTrafficTx(tx, id, statCounterEpoch, &stat, now.UnixMilli(), allowedSites, delayedFullReport, siteReportIdentity)
		if err != nil {
			return nodeReportCommitResult{}, err
		}
		if !applied {
			appendUniqueNodeSiteID(&result.acceptedSiteIDs, scheduleID)
			continue
		}
		var previousBoot string
		var previousCount int64
		var appliedNodeID, desiredNodeID sql.NullInt64
		err = tx.QueryRow(`SELECT agent_boot_id,agent_request_count,applied_node_id,desired_node_id FROM site_node_schedules WHERE site_id=?`, scheduleID).Scan(&previousBoot, &previousCount, &appliedNodeID, &desiredNodeID)
		if err != nil {
			return nodeReportCommitResult{}, err
		}
		ownsSchedule := (appliedNodeID.Valid && appliedNodeID.Int64 == id) || (!appliedNodeID.Valid && desiredNodeID.Valid && desiredNodeID.Int64 == id)
		if ownsSchedule {
			count := stat.RequestCount
			if previousBoot != sessionID || count < previousCount {
				previousCount = 0
			}
			if count < previousCount {
				count = previousCount
			}
			if _, err = tx.Exec(`UPDATE site_node_schedules SET agent_boot_id=?,agent_request_count=?,agent_last_request_at_ms=?,agent_last_status=?,updated_at_ms=? WHERE site_id=?`,
				sessionID, count, stat.LastRequestAtMS, stat.LastStatus, now.UnixMilli(), scheduleID); err != nil {
				return nodeReportCommitResult{}, err
			}
		}
		appendUniqueNodeSiteID(&result.acceptedSiteIDs, scheduleID)
		appendUniqueNodeSiteID(&result.appliedTelemetrySiteIDs, scheduleID)
		stat.SiteID = scheduleID
		result.appliedTelemetryStats = append(result.appliedTelemetryStats, stat)
	}

	for _, count := range report.MediaCounts {
		if _, allowed := allowedSites[count.SiteID]; !allowed {
			d.recordAgentSecurityRejection(id, count.SiteID, "media-counts")
			appendUniqueNodeSiteID(&result.discardedMediaSiteIDs, count.SiteID)
			continue
		}
		if _, err := tx.Exec(`UPDATE sites SET media_movie_count=?,media_series_count=?,media_episode_count=?,media_count_updated_at_ms=? WHERE id=? AND media_count_updated_at_ms<?`, count.MovieCount, count.SeriesCount, count.EpisodeCount, count.ObservedAtMS, count.SiteID, count.ObservedAtMS); err != nil {
			return nodeReportCommitResult{}, err
		}
		appendUniqueNodeSiteID(&result.acceptedMediaSiteIDs, count.SiteID)
	}
	for _, status := range report.Retention {
		if _, allowed := allowedSites[status.SiteID]; !allowed {
			d.recordAgentSecurityRejection(id, status.SiteID, "retention")
			appendUniqueNodeSiteID(&result.discardedRetentionSiteIDs, status.SiteID)
			continue
		}
		if _, err := tx.Exec(`UPDATE sites SET account_retention_started_at_ms=?,account_retention_last_completed_at_ms=? WHERE id=? AND account_retention_days>0 AND account_retention_started_at_ms=?`, status.CompletedAtMS, status.CompletedAtMS, status.SiteID, status.ExpectedStartedAtMS); err != nil {
			return nodeReportCommitResult{}, err
		}
		appendUniqueNodeSiteID(&result.acceptedRetentionSiteIDs, status.SiteID)
	}
	for _, observation := range report.Observations {
		if _, allowed := allowedSites[observation.SiteID]; !allowed {
			d.recordAgentSecurityRejection(id, observation.SiteID, "observation")
			appendUniqueNodeSiteID(&result.discardedObservationSiteIDs, observation.SiteID)
			continue
		}
		if _, err := tx.Exec(`INSERT INTO dynamic_observations(site_id,canonical_authority,source,decision,reason_code,first_seen_ms,last_seen_ms,count) VALUES(?,?,?,?,?,?,?,1) ON CONFLICT(site_id,canonical_authority,source,decision,reason_code) DO UPDATE SET last_seen_ms=excluded.last_seen_ms,count=count+1`, observation.SiteID, observation.CanonicalAuthority, observation.Source, observation.Decision, observation.ReasonCode, observation.ObservedAtMS, observation.ObservedAtMS); err != nil {
			return nodeReportCommitResult{}, err
		}
		appendUniqueNodeSiteID(&result.acceptedObservationSiteIDs, observation.SiteID)
	}
	for _, identity := range report.UserIdentities {
		if _, allowed := allowedSites[identity.SiteID]; !allowed {
			d.recordAgentSecurityRejection(id, identity.SiteID, "user-identity")
			appendUniqueNodeSiteID(&result.discardedUserIdentitySiteIDs, identity.SiteID)
			continue
		}
		prevUserName := d.lookupPersistedUserNameTx(tx, identity.SiteID, identity.SourceKey, identity.UserID)
		if err := upsertSiteUserIdentityTx(tx, siteUserIdentityEvent{
			SiteID:       identity.SiteID,
			SourceKey:    identity.SourceKey,
			UserID:       identity.UserID,
			UserName:     identity.UserName,
			ObservedAtMS: identity.ObservedAtMS,
		}); err != nil {
			return nodeReportCommitResult{}, err
		}
		if prevUserName != sanitizeEmbyUserName(identity.UserName) && d.currentSystemSettings().LogWriteUser {
			if err := backfillRecentRequestLogUserNameTx(tx, identity.SiteID, identity.SourceKey, identity.UserID, identity.UserName, now.UnixMilli()); err != nil {
				return nodeReportCommitResult{}, err
			}
		}
		result.appliedUserIdentities = append(result.appliedUserIdentities, identity)
		appendUniqueNodeSiteID(&result.acceptedUserIdentitySiteIDs, identity.SiteID)
	}

	insertedRequestLogs := int64(0)
	for _, event := range report.Events {
		if !authorizedNodeSiteHost(allowedSites, event.SiteID, event.Host) {
			d.recordAgentSecurityRejection(id, event.SiteID, "request-event")
			appendNodeEventIdentity(&result.discardedIDs, &result.discardedUIDs, event)
			continue
		}
		inserted, err := tx.Exec(`INSERT OR IGNORE INTO node_request_events(node_id,agent_boot_id,event_id,event_uid,received_at_ms,processed_at_ms) VALUES(?,?,?,?,?,0)`, id, sessionID, event.EventID, event.EventUID, now.UnixMilli())
		if err != nil {
			return nodeReportCommitResult{}, err
		}
		rows, err := inserted.RowsAffected()
		if err != nil {
			return nodeReportCommitResult{}, err
		}
		if rows == 0 {
			var existingBoot, existingUID string
			var existingID int64
			var processedAtMS int64
			lookupErr := tx.QueryRow(`SELECT agent_boot_id,event_id,event_uid,processed_at_ms FROM node_request_events WHERE node_id=? AND ((agent_boot_id=? AND event_id=?) OR (event_uid<>'' AND event_uid=?)) LIMIT 1`, id, sessionID, event.EventID, event.EventUID).Scan(&existingBoot, &existingID, &existingUID, &processedAtMS)
			if errors.Is(lookupErr, sql.ErrNoRows) {
				return nodeReportCommitResult{}, errors.New(`event insert was ignored without an existing identity`)
			}
			if lookupErr != nil {
				return nodeReportCommitResult{}, lookupErr
			}
			if (event.EventUID != "" && existingUID != "" && !strings.EqualFold(event.EventUID, existingUID)) ||
				(existingBoot != sessionID && existingUID == "") ||
				(existingBoot == sessionID && existingID != event.EventID) {
				appendNodeEventIdentity(&result.discardedIDs, &result.discardedUIDs, event)
				continue
			}
			if processedAtMS > 0 {
				result.acceptedDuplicate = append(result.acceptedDuplicate, event)
			} else {
				result.pendingEffects = append(result.pendingEffects, event)
			}
			continue
		}
		if !event.SkipRequestLog {
			if err := d.recordNodeRequestEventTx(tx, id, event, &result.appliedSourceNames); err != nil {
				return nodeReportCommitResult{}, err
			}
			insertedRequestLogs++
		}
		result.pendingEffects = append(result.pendingEffects, event)
	}

	prunedRequestLogs := false
	if insertedRequestLogs > 0 {
		pendingSince := d.requestLogRowsSincePrune.Load() + insertedRequestLogs
		lastPrune := d.lastRequestLogPruneMS.Load()
		if pendingSince >= 500 || now.UnixMilli()-lastPrune >= int64((30*time.Second)/time.Millisecond) {
			if err := pruneRequestLogsTx(tx, now, time.Duration(d.currentSystemSettings().LogRetentionDays)*24*time.Hour); err != nil {
				return nodeReportCommitResult{}, err
			}
			prunedRequestLogs = true
		}
	}

	if err := tx.Commit(); err != nil {
		return nodeReportCommitResult{}, err
	}
	if insertedRequestLogs > 0 {
		if prunedRequestLogs {
			d.requestLogRowsSincePrune.Store(0)
			d.lastRequestLogPruneMS.Store(now.UnixMilli())
		} else {
			d.requestLogRowsSincePrune.Add(insertedRequestLogs)
		}
	}
	// Publish the committed full-report sample to the dashboard overlay only
	// after the transaction succeeds. The shared telemetry sequence keeps this
	// overlay ordered with the lightweight live-report channel.
	if len(result.acceptedSiteIDs) > 0 {
		d.nodeTrafficCommitGen.Add(1)
	}
	telemetryReport := report
	telemetryReport.SiteStats = result.appliedTelemetryStats
	d.recordNodeFullTelemetry(id, telemetryReport, result.appliedTelemetrySiteIDs, now)
	for _, identity := range result.appliedUserIdentities {
		d.rememberUserIdentity(identity.SiteID, identity.SourceKey, identity.UserID, identity.UserName, "", "", identity.ObservedAtMS, false)
	}
	if d.sourceNames != nil {
		for _, item := range result.appliedSourceNames {
			d.sourceNames.set(item.siteID, item.sourceKey, item.authority, item.sourceName)
		}
	}
	result.node, err = d.controlNodeByID(id, now)
	if err != nil {
		return nodeReportCommitResult{}, err
	}
	// Derived effects are acknowledged only after they have been accepted by
	// their bounded queue/observer. If an effect fails, leave processed_at_ms at
	// zero so the Agent retries the event instead of deleting it permanently.
	for _, event := range result.pendingEffects {
		if err := d.processNodeEventFromSource(event, id); err != nil {
			log.Printf("[node-event] deferred event node=%d site=%d: %v", id, event.SiteID, err)
			continue
		}
		if _, markErr := d.db.Exec(`UPDATE node_request_events SET processed_at_ms=? WHERE node_id=? AND ((agent_boot_id=? AND event_id=?) OR (event_uid<>'' AND event_uid=?))`, now.UnixMilli(), id, sessionID, event.EventID, event.EventUID); markErr != nil {
			log.Printf("[node-event] could not mark event processed node=%d site=%d: %v", id, event.SiteID, markErr)
			continue
		}
		result.acceptedNew = append(result.acceptedNew, event)
	}
	_, _ = d.nodeSchedulingSnapshot(now)
	return result, nil
}

func (d *DB) RecordNodeReport(agentToken string, report NodeReport, now time.Time) (ControlNode, error) {
	result, err := d.recordNodeReportCommit(agentToken, report, now, "")
	if err != nil {
		return ControlNode{}, err
	}
	return result.node, nil
}

// RecordNodeReportResult is the acknowledgement-safe variant used by HTTP
// and WebSocket handlers. It authenticates, snapshots authorization, commits
// mutations, and derives ACK/discarded lists from that same transaction.
func (d *DB) RecordNodeReportResult(agentToken string, report NodeReport, now time.Time) (NodeReportResult, error) {
	return d.RecordNodeReportResultFromSource(agentToken, report, now, "")
}

// RecordNodeReportResultFromSource is the acknowledgement-safe report path
// with the request source supplied by the authenticated HTTP/WebSocket handler.
// The source is used only as a public-address hint when a DNS family is still
// empty; the Agent payload cannot claim or override it.
func (d *DB) RecordNodeReportResultFromSource(agentToken string, report NodeReport, now time.Time, sourceIP string) (NodeReportResult, error) {
	committed, err := d.recordNodeReportCommit(agentToken, report, now, sourceIP)
	if err != nil {
		return NodeReportResult{}, err
	}
	result := NodeReportResult{Node: committed.node}
	result.AcceptedSiteIDs = committed.acceptedSiteIDs
	result.DiscardedSiteIDs = committed.discardedSiteIDs
	result.AcceptedMediaSiteIDs = committed.acceptedMediaSiteIDs
	result.DiscardedMediaSiteIDs = committed.discardedMediaSiteIDs
	result.AcceptedRetentionSiteIDs = committed.acceptedRetentionSiteIDs
	result.DiscardedRetentionSiteIDs = committed.discardedRetentionSiteIDs
	result.AcceptedObservationSiteIDs = committed.acceptedObservationSiteIDs
	result.DiscardedObservationSiteIDs = committed.discardedObservationSiteIDs
	result.AcceptedUserIdentitySiteIDs = committed.acceptedUserIdentitySiteIDs
	result.DiscardedUserIdentitySiteIDs = committed.discardedUserIdentitySiteIDs
	for _, event := range committed.acceptedNew {
		appendNodeEventIdentity(&result.AcceptedEventIDs, &result.AcceptedEventUIDs, event)
	}
	for _, event := range committed.acceptedDuplicate {
		appendNodeEventIdentity(&result.AcceptedEventIDs, &result.AcceptedEventUIDs, event)
	}
	result.DiscardedEventIDs = committed.discardedIDs
	result.DiscardedEventUIDs = committed.discardedUIDs
	return result, nil
}

// RecordNodeObservedAddress adopts the public source address of a family-
// specific, authenticated Agent request. The address never comes from the
// Agent's JSON payload, so only server-observed, routable sources can update
// automatic address slots.
func (d *DB) RecordNodeObservedAddress(agentToken, family, sourceIP string, now time.Time) (string, error) {
	v4, v6 := publicNodeAddressFamilies(sourceIP)
	observed := v4
	if family == "v6" {
		observed = v6
	} else if family != "v4" {
		return "", errors.New("family must be v4 or v6")
	}
	if observed == "" {
		return "", nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var id int64
	var legacyAddress, addressSource, addressV4, addressV6, addressV6Source string
	var dnsPublish, agentVersion, interfacesJSON, addressesJSON string
	if err := tx.QueryRow(`SELECT id,address,address_source,address_v4,address_v6,address_v6_source,dns_publish,agent_version,reported_interfaces,reported_net_addresses FROM control_nodes WHERE agent_token_hash=?`, hashNodeToken(agentToken)).Scan(
		&id, &legacyAddress, &addressSource, &addressV4, &addressV6, &addressV6Source, &dnsPublish, &agentVersion, &interfacesJSON, &addressesJSON); errors.Is(err, sql.ErrNoRows) {
		return "", errInvalidAgentToken
	} else if err != nil {
		return "", err
	}
	var interfaces []NodeNetworkInterface
	var addresses []NodeNetAddress
	if family == "v6" && json.Unmarshal([]byte(interfacesJSON), &interfaces) == nil && json.Unmarshal([]byte(addressesJSON), &addresses) == nil &&
		nodeReportsNoIPv6(agentVersion, normalizeReportedNetworkInterfaces(interfaces), addresses) {
		return "", nil
	}

	oldNode := ControlNode{Address: legacyAddress, AddressV4: addressV4, AddressV6: addressV6, DNSPublish: dnsPublish}

	legacyV4, legacyV6 := publicNodeAddressFamilies(legacyAddress)
	manualLegacyV4 := nodeLegacyAddressProtectsFamily(legacyAddress, addressSource, addressV6Source, "v4")
	manualLegacyV6 := nodeLegacyAddressProtectsFamily(legacyAddress, addressSource, addressV6Source, "v6")
	updateV4, updateV6 := false, false
	newAddressV4, newAddressV6 := addressV4, addressV6
	newAddressV6Source := addressV6Source
	if family == "v4" {
		updateV4 = !manualLegacyV4 && (strings.TrimSpace(addressV4) == "" || (nodeAddressSourceIsAutomatic(addressSource) && strings.TrimSpace(addressV4) != observed))
		if updateV4 {
			newAddressV4 = observed
		}
	} else {
		updateV6 = !manualLegacyV6 && (strings.TrimSpace(addressV6) == "" || (nodeAddressSourceIsAutomatic(addressV6Source) && strings.TrimSpace(addressV6) != observed))
		if updateV6 {
			newAddressV6 = observed
			newAddressV6Source = nodeAddressSourceReport
		}
	}
	if manualLegacyV6 && updateV4 && newAddressV6Source == "" {
		// Keep a migrated manual legacy IPv6 address marked manual if the
		// IPv4 discovery below changes address_source to report.
		newAddressV6Source = nodeAddressSourceManual
	}
	if !updateV4 && !updateV6 {
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return observed, nil
	}

	newLegacyAddress, newLegacySource := legacyAddress, addressSource
	if updateV4 {
		newLegacySource = nodeAddressSourceReport
	}
	if strings.TrimSpace(legacyAddress) == "" {
		newLegacyAddress = observed
		if family == "v4" {
			newLegacySource = nodeAddressSourceReport
		}
	} else if family == "v4" && updateV4 && nodeAddressSourceIsAutomatic(addressSource) && legacyV4 != "" &&
		(strings.TrimSpace(addressV4) == "" || legacyV4 == strings.TrimSpace(addressV4)) {
		newLegacyAddress = observed
	} else if family == "v6" && updateV6 && legacyV6 != "" &&
		(nodeAddressSourceIsAutomatic(addressV6Source) || (addressV6Source == "" && nodeAddressSourceIsAutomatic(addressSource))) &&
		(strings.TrimSpace(addressV6) == "" || legacyV6 == strings.TrimSpace(addressV6)) {
		newLegacyAddress = observed
	}
	if _, err := tx.Exec(`UPDATE control_nodes SET address=?,address_source=?,address_v4=?,address_v6=?,address_v6_source=?,updated_at_ms=? WHERE id=?`,
		newLegacyAddress, newLegacySource, newAddressV4, newAddressV6, newAddressV6Source, now.UnixMilli(), id); err != nil {
		return "", err
	}
	newNode := ControlNode{Address: newLegacyAddress, AddressV4: newAddressV4, AddressV6: newAddressV6, DNSPublish: dnsPublish}
	oldFamily, oldFamilyErr := effectiveNodeListenFamily(oldNode)
	newFamily, newFamilyErr := effectiveNodeListenFamily(newNode)
	listenerFamilyChanged := oldFamily != newFamily || (oldFamilyErr == nil) != (newFamilyErr == nil)
	if listenerFamilyChanged {
		if _, err := tx.Exec(`UPDATE site_node_schedules SET config_hash='',config_pending_since_ms=CASE WHEN enabled=1 THEN ? ELSE 0 END,
			schedule_revision=schedule_revision+1,updated_at_ms=? WHERE desired_node_id=?`, now.UnixMilli(), now.UnixMilli(), id); err != nil {
			return "", err
		}
		if err := markAgentConfigsDirtyForNodeIDsTx(tx, id); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	_, _ = d.nodeSchedulingSnapshot(now)
	return observed, nil
}

func (d *DB) recordNodeWatchHistoryEvent(event NodeRequestEvent) error {
	return d.recordNodeWatchHistoryEventFromSource(event, 0)
}

func (d *DB) recordNodeWatchHistoryEventFromSource(event NodeRequestEvent, sourceNodeID int64) error {
	if d == nil || event.Body == "" || !isRequestLogPlaybackActivityPath(event.Path) {
		return nil
	}
	site, err := d.GetSite(event.SiteID)
	if err != nil || !site.Enabled || !site.WatchHistoryEnabled {
		return nil
	}
	parsed, err := url.Parse("https://" + event.Host + event.Path)
	if err != nil {
		return err
	}
	parsed.RawQuery = event.Query
	req, err := http.NewRequest(event.Method, parsed.String(), strings.NewReader(event.Body))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", event.UserAgent)
	if event.ContentType != "" {
		req.Header.Set("Content-Type", event.ContentType)
	}
	if event.ContentEncoding != "" {
		req.Header.Set("Content-Encoding", event.ContentEncoding)
	}
	if event.Authorization != "" {
		req.Header.Set("Authorization", event.Authorization)
	}
	req.ContentLength = int64(len(event.Body))
	capture := startWatchHistoryCapture(*site, req, requestLogCategoryPlaybackSync, d)
	if capture == nil {
		return nil
	}
	_, _ = io.Copy(io.Discard, capture)
	var history watchHistoryEvent
	var ok bool
	if watchHistoryEventType(req.URL.Path) == "stopped" {
		history, ok = watchHistoryStopEventFromCapture(capture, *site, req, nil, time.UnixMilli(event.RecordedAtMS))
		if ok {
			history.ResponseStatusCode = event.StatusCode
			switch event.StatusCode {
			case http.StatusNoContent:
				history.ClientStopOutcome = "confirmed"
				history.StopResponseAtMS = event.RecordedAtMS
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity:
				history.ClientStopOutcome = "denied"
			default:
				history.ClientStopOutcome = "unconfirmed"
			}
		}
	} else {
		history, ok = watchHistoryEventFromCapture(capture, d, *site, req, nil, event.StatusCode, time.UnixMilli(event.RecordedAtMS))
	}
	if ok {
		history.sourceNodeID = sourceNodeID
		// Agent events are acknowledged only after the derived watch history is
		// committed. The proxy hot path may remain asynchronous, but replayed
		// control-plane events must not be ACKed while they only exist in memory.
		if _, err := d.writeWatchHistoryBatch([]watchHistoryEvent{history}); err != nil {
			return fmt.Errorf("persist watch history: %w", err)
		}
	}
	return nil
}

// recordNodeMetadataEvent replays the Agent's bounded JSON metadata response
// through the same in-process observer used by the controller proxy. This
// keeps media enrichment identical for direct-node and controller traffic.
func (d *DB) recordNodeMetadataEvent(event NodeRequestEvent) error {
	if d == nil || event.ResponseBody == "" || event.StatusCode < 200 || event.StatusCode >= 300 {
		return nil
	}
	site, err := d.GetSite(event.SiteID)
	if err != nil || !site.WatchHistoryEnabled {
		return nil
	}
	parsed, err := url.Parse("https://" + event.Host + event.Path)
	if err != nil {
		return err
	}
	parsed.RawQuery = event.Query
	req, err := http.NewRequest(http.MethodGet, parsed.String(), nil)
	if err != nil {
		return err
	}
	response := &http.Response{
		StatusCode:    event.StatusCode,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader(event.ResponseBody)),
		ContentLength: int64(len(event.ResponseBody)),
		Request:       req,
	}
	if event.ResponseContentType != "" {
		response.Header.Set("Content-Type", event.ResponseContentType)
	}
	if event.ResponseContentEncoding != "" {
		response.Header.Set("Content-Encoding", event.ResponseContentEncoding)
	}
	if err := captureWatchHistoryMetadata(response, d, event.SiteID); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return nil
}

func (d *DB) processNodeEvent(event NodeRequestEvent) error {
	return d.processNodeEventFromSource(event, 0)
}

func (d *DB) processNodeEventFromSource(event NodeRequestEvent, sourceNodeID int64) error {
	if sourceName := requestLogSafeText(event.SourceName, requestLogMaxSiteNameBytes); sourceName != "" && len(event.SourceKey) == 64 && isHexString(event.SourceKey) {
		allowSourceName := d.currentSystemSettings().LogWriteNode
		if !allowSourceName && event.WatchHistory != nil {
			if site, err := d.GetSite(event.SiteID); err == nil && site.Enabled && site.WatchHistoryEnabled {
				allowSourceName = true
			}
		}
		if allowSourceName {
			sourceAddress := ""
			if event.WatchHistory != nil && validWatchHistorySourceAddress(event.SourceKey, event.WatchHistory.SourceAddress) {
				sourceAddress = event.WatchHistory.SourceAddress
			}
			d.recordPathTargetSourceName(event.SiteID, event.SourceKey, sourceAddress, pathTargetCanonicalAuthorityString(event.BackendAddress), sourceName)
		}
	}
	if event.ResponseBody != "" {
		if err := d.recordNodeMetadataEvent(event); err != nil {
			return err
		}
	}
	if event.WatchHistory != nil {
		if event.WatchHistory.SiteID != event.SiteID || !validWatchHistoryEvent(*event.WatchHistory) {
			return errors.New("watch history event site/host mismatch")
		}
		site, err := d.GetSite(event.SiteID)
		if err != nil || !site.Enabled || !site.WatchHistoryEnabled {
			return nil
		}
		// Token ciphertext is encrypted with the Controller's private JWT key
		// for direct requests. An Agent cannot legitimately produce that value,
		// so never persist attacker-supplied ciphertext from the wire event.
		history := *event.WatchHistory
		history.TokenCiphertext = ""
		history.sourceNodeID = sourceNodeID
		// Canonicalize PlaySessionId-bound hashes with the Controller's stable
		// key and SiteID so Agent restarts, upgrades, hot applies, or node
		// failovers never split one active Emby session into duplicate rows.
		if strings.TrimSpace(history.PlaySessionID) != "" {
			history.SessionHash = watchHistorySessionDigest(history.SiteID, history.PlaySessionID, "", history.UpstreamItemID, time.UnixMilli(history.ObservedAtMS), history.SourceKey)
		}
		if history.UserName == "" && history.UserID != "" {
			if resolved := d.resolveUserNameByID(history.SiteID, history.SourceKey, history.UserID); resolved != "" {
				history.UserName = resolved
			}
		}
		if history.ClientStopOutcome == "" {
			// Legacy successful progress remains compatible, but an unbound
			// structured Stopped event cannot hide another viewer's session.
			if history.EventType == "stopped" || event.StatusCode < 200 || event.StatusCode >= 300 {
				return nil
			}
		} else if history.ResponseStatusCode != event.StatusCode {
			return errors.New("watch history response status mismatch")
		}
		if _, err := d.writeWatchHistoryBatch([]watchHistoryEvent{history}); err != nil {
			return fmt.Errorf("persist watch history: %w", err)
		}
		return nil
	}
	return d.recordNodeWatchHistoryEventFromSource(event, sourceNodeID)
}

func (node ControlNode) String() string {
	return fmt.Sprintf("%s(%d)", node.Name, node.ID)
}
