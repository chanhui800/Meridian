package main

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type panelListenerSpec struct {
	network string
	address string
}

type panelListenerFailure struct {
	spec panelListenerSpec
	err  error
}

func newPanelHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		HTTP2:             http2ServerConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		// Shared-host site traffic can include long-running uploads. Header and
		// per-endpoint body limits protect the panel without imposing a 30-second
		// whole-request deadline on media traffic routed by Host.
		ReadTimeout:    0,
		WriteTimeout:   0, // no write timeout for streaming
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}
}

func panelListenerSpecs(bindAddress string, port int) ([]panelListenerSpec, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("panel port must be between 1 and 65535, got %d", port)
	}
	bindAddress = strings.TrimSpace(bindAddress)
	portText := strconv.Itoa(port)
	if bindAddress == "" || bindAddress == "0.0.0.0" || bindAddress == "::" {
		return []panelListenerSpec{
			{network: "tcp4", address: net.JoinHostPort("0.0.0.0", portText)},
			{network: "tcp6", address: net.JoinHostPort("::", portText)},
		}, nil
	}
	ip := net.ParseIP(bindAddress)
	if ip == nil {
		return nil, fmt.Errorf("PANEL_BIND_ADDR must be an IP address, got %q", bindAddress)
	}
	if ip.To4() != nil {
		return []panelListenerSpec{{network: "tcp4", address: net.JoinHostPort(bindAddress, portText)}}, nil
	}
	return []panelListenerSpec{{network: "tcp6", address: net.JoinHostPort(bindAddress, portText)}}, nil
}

func listenPanel(bindAddress string, port int) ([]net.Listener, []panelListenerFailure, error) {
	specs, err := panelListenerSpecs(bindAddress, port)
	if err != nil {
		return nil, nil, err
	}
	listeners := make([]net.Listener, 0, len(specs))
	failures := make([]panelListenerFailure, 0)
	for _, spec := range specs {
		listener, listenErr := net.Listen(spec.network, spec.address)
		if listenErr != nil {
			failures = append(failures, panelListenerFailure{spec: spec, err: listenErr})
			continue
		}
		listeners = append(listeners, listener)
	}
	if len(listeners) == 0 {
		if len(failures) == 0 {
			return nil, nil, fmt.Errorf("no panel listeners were configured")
		}
		return nil, failures, fmt.Errorf("all panel listeners failed: %v", failures[0].err)
	}
	return listeners, failures, nil
}
