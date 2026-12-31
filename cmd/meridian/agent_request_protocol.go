package main

import (
	"context"
	"errors"
	"net/http"
)

const agentRequestProtocolVersion = 1
const agentRequestProtocolHeader = "X-Meridian-Request-Protocol-Version"

func edgeReportProtocolVersion(config AgentRuntimeConfig) int {
	if config.RequestProtocolVersion >= agentRequestProtocolVersion {
		return agentRequestProtocolVersion
	}
	return 0
}

func edgeReportToController(ctx context.Context, client *http.Client, websocket *edgeWSReportClient, controller, token string, report NodeReport, version int) (edgeReportAck, int, error) {
	outbound := edgeReportForProtocolVersion(report, version)
	if websocket != nil {
		if ack, err := websocket.report(ctx, outbound); err == nil {
			return ack, version, nil
		}
	}
	ack, downgraded, err := edgeReportHTTP(ctx, client, controller+"/api/agent/report", token, outbound)
	if downgraded {
		version = 0
	}
	return ack, version, err
}

func edgeReportForProtocolVersion(report NodeReport, version int) NodeReport {
	if version >= agentRequestProtocolVersion {
		return report
	}
	legacy, _ := edgeReportWithoutProtocols(report)
	return legacy
}

func edgeReportWithoutProtocols(report NodeReport) (NodeReport, bool) {
	changed := len(report.UserIdentities) > 0
	if !changed {
		for _, event := range report.Events {
			if event.ClientProtocol != "" || event.UpstreamProtocol != "" || event.UserName != "" || event.UserID != "" || event.SourceKey != "" || event.SourceName != "" {
				changed = true
				break
			}
			for _, attempt := range event.UpstreamAttempts {
				if attempt.Protocol != "" {
					changed = true
					break
				}
			}
			if changed {
				break
			}
		}
	}
	if !changed {
		return report, false
	}
	report.UserIdentities = nil
	if len(report.Events) > 0 {
		events := make([]NodeRequestEvent, len(report.Events))
		copy(events, report.Events)
		for index := range events {
			events[index].ClientProtocol = ""
			events[index].UpstreamProtocol = ""
			events[index].UserName = ""
			events[index].UserID = ""
			events[index].SourceKey = ""
			events[index].SourceName = ""
			if len(events[index].UpstreamAttempts) > 0 {
				attempts := append([]RequestUpstreamAttempt(nil), events[index].UpstreamAttempts...)
				for attemptIndex := range attempts {
					attempts[attemptIndex].Protocol = ""
				}
				events[index].UpstreamAttempts = attempts
			}
		}
		report.Events = events
	}
	return report, true
}

func edgeReportHTTP(ctx context.Context, client *http.Client, endpoint, token string, report NodeReport) (edgeReportAck, bool, error) {
	var ack edgeReportAck
	err := edgeAPIRequest(ctx, client, http.MethodPost, endpoint, token, report, &ack)
	if err == nil {
		return ack, false, nil
	}
	var apiErr *edgeAPIError
	if !edgeReportSchemaRejected(err) {
		return edgeReportAck{}, false, err
	}
	// A Controller rollback can leave one generation of cached capabilities.
	// Retry only a rejected envelope, preserving the original sample sequence,
	// event IDs and unrelated protocol metadata. A modern Controller's more
	// specific validation errors are never treated as a downgrade.
	omittedCounters := len(report.NICCounters) != 0
	if omittedCounters {
		report.NICCounters = nil
		ack = edgeReportAck{}
		err = edgeAPIRequest(ctx, client, http.MethodPost, endpoint, token, report, &ack)
		if err == nil {
			ack.omitNICCounters = true
			return ack, false, nil
		}
	}
	if !edgeReportSchemaRejected(err) || !errors.As(err, &apiErr) || apiErr.RequestProtocolVersion >= agentRequestProtocolVersion {
		return edgeReportAck{}, false, err
	}
	legacy, changed := edgeReportWithoutProtocols(report)
	if !changed {
		return edgeReportAck{}, false, err
	}
	ack = edgeReportAck{}
	if retryErr := edgeAPIRequest(ctx, client, http.MethodPost, endpoint, token, legacy, &ack); retryErr != nil {
		return edgeReportAck{}, false, retryErr
	}
	ack.omitNICCounters = omittedCounters
	return ack, true, nil
}

func edgeReportSchemaRejected(err error) bool {
	var apiErr *edgeAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest && apiErr.Message == "invalid request" && apiErr.AgentState == ""
}
