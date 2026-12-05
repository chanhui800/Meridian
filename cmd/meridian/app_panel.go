package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	started := time.Now()
	snap, err := a.pm.TrafficSnapshot()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "dashboard unavailable")
		return
	}
	snap.PanelDomain = a.panelHost
	snap.PanelAccessURL = a.panelAccessURL()
	w.Header().Set("Server-Timing", "dashboard;dur="+formatTimingDuration(time.Since(started)))
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		logDashboardSlow("/api/dashboard", elapsed)
	}
	a.jsonOK(w, snap)
}

func (a *App) panelAccessURL() string {
	if a == nil || a.panelHost == "" {
		return ""
	}
	scheme := "http"
	defaultPort := 80
	if a.panelTLSEnabled {
		scheme = "https"
		defaultPort = 443
	}
	host := a.panelHost
	if a.panelListenPort != defaultPort {
		host = net.JoinHostPort(host, strconv.Itoa(a.panelListenPort))
	}
	return scheme + "://" + host
}

// GET /api/ingress-capabilities exposes only coarse deployment state so the
// site form can avoid proposing host-only mode when the backend must reject it.
func (a *App) handleIngressCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	a.jsonOK(w, map[string]interface{}{
		"app_version":                appVersion,
		"host_only_available":        hostOnlyIngressAvailable(a.panelBindLoopback, a.panelTLSEnabled, a.panelExternalProxyEnabled, a.trustedProxies),
		"path_ingress_available":     true,
		"panel_access_url":           a.panelAccessURL(),
		"route_domain":               a.routeDomain,
		"domain_prefix_available":    a.routeDomain != "",
		"panel_tls_enabled":          a.panelTLSEnabled,
		"panel_bind_loopback":        a.panelBindLoopback,
		"trusted_proxy_configured":   a.panelExternalProxyEnabled && len(a.trustedProxies) > 0,
		"upstream_headers_available": a.pm.UpstreamHeadersAvailable(),
		"max_playback_addresses":     maxPlaybackAddresses,
	})
}

func (a *App) handlePanelCertificate(w http.ResponseWriter, r *http.Request) {
	if a.panelCertificates == nil {
		a.jsonErr(w, http.StatusServiceUnavailable, "certificate management is unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Cache-Control", "no-store")
		settings, err := a.db.PanelSettings()
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "failed to read panel settings")
			return
		}
		a.jsonOK(w, a.panelCertificateStatus(settings))
	case http.MethodPost:
		a.handlePanelCertificateIssue(w, r)
	default:
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

type panelSettingsRequest struct {
	PanelDomain    string `json:"panel_domain"`
	PanelPrefix    string `json:"panel_prefix"`
	WildcardDomain string `json:"wildcard_domain"`
	ListenPort     int    `json:"listen_port"`
}

func (a *App) handlePanelSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req panelSettingsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	var managed PanelSettings
	var err error
	if strings.TrimSpace(req.PanelDomain) != "" {
		managed, err = normalizeManagedPanelDomain(req.PanelDomain, req.WildcardDomain)
	} else {
		managed, err = normalizeManagedPanelPrefix(req.PanelPrefix, req.WildcardDomain)
	}
	if err != nil {
		a.jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validatePanelListenPort(req.ListenPort); err != nil {
		a.jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	current, err := a.db.PanelSettings()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "failed to read panel settings")
		return
	}
	settings, migrated, err := a.db.SaveManagedPanelSettings(managed.PanelDomain, managed.RouteDomain, req.ListenPort, current.TLSEnabled)
	if err != nil {
		a.jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	status := a.panelCertificateStatus(settings)
	log.Printf("panel settings saved for %s and *.%s (migrated sites: %d, restart required: %t)", settings.PanelDomain, settings.RouteDomain, migrated, status.RestartRequired)
	a.jsonOK(w, status)
}

func (a *App) panelCertificateStatus(settings PanelSettings) panelCertificateStatus {
	status := a.panelCertificates.status(settings, a.panelHost, a.routeDomain, a.panelListenPort, a.panelTLSEnabled)
	status.ACMEEmail = settings.ACMEEmail
	status.ACMEDNSProvider = settings.ACMEDNSProvider
	status.ACMEStaging = settings.ACMEStaging
	status.AutoRenewEnabled = !jwtSecretEphemeral && !settings.ACMEStaging && settings.ACMEEmail != "" && settings.ACMETokenCiphertext != ""
	if settings.ACMETokenCiphertext == "" {
		return status
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		status.AutoRenewEnabled = false
		return status
	}
	status.DNSAPIToken = token
	return status
}

func (a *App) handlePanelCertificateIssue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Provider   string `json:"dns_provider"`
		Email      string `json:"email"`
		APIToken   string `json:"dns_api_token"`
		UseStaging bool   `json:"staging"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		a.jsonErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	settings, err := a.db.PanelSettings()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "failed to read panel settings")
		return
	}
	if !settings.Configured || settings.PanelDomain == "" || settings.RouteDomain == "" || settings.ListenPort == 0 {
		a.jsonErr(w, http.StatusConflict, "请先保存面板域名、节点泛域名和监听端口")
		return
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(settings.ACMEDNSProvider))
	}
	if provider == "" {
		provider = "cloudflare"
	}
	if provider != "cloudflare" {
		a.jsonErr(w, http.StatusBadRequest, "only Cloudflare DNS is currently supported")
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		email = settings.ACMEEmail
	}
	token := strings.TrimSpace(req.APIToken)
	if token == "" && settings.ACMETokenCiphertext != "" {
		var decryptErr error
		token, decryptErr = decryptPanelACMEToken(settings.ACMETokenCiphertext)
		if decryptErr != nil {
			a.jsonErr(w, http.StatusConflict, "已保存的 DNS API Token 无法解密，请重新填写后保存")
			return
		}
	}
	if jwtSecretEphemeral {
		a.jsonErr(w, http.StatusConflict, "当前 JWT_SECRET 不是持久密钥，无法安全保存自动续签凭据；请先配置稳定密钥")
		return
	}
	if err := validatePanelCertificateRequest(email, token); err != nil {
		a.jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ciphertext, err := encryptPanelACMEToken(token)
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "无法加密 DNS API Token")
		return
	}
	if req.UseStaging {
		// Let operators validate the ACME account and DNS-01 challenge without
		// ever replacing the live certificate, changing TLS enablement, or
		// overwriting saved production ACME credentials / flipping acme_staging.
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		if _, issueErr := a.panelCertificates.issueCloudflare(ctx, email, token, settings.PanelDomain, settings.RouteDomain, true); issueErr != nil {
			status := http.StatusBadGateway
			if errors.Is(issueErr, errCertificateIssuanceBusy) {
				status = http.StatusConflict
			}
			log.Printf("panel ACME staging request failed for %s: %v", settings.PanelDomain, issueErr)
			a.jsonErr(w, status, issueErr.Error())
			return
		}
		currentStatus := a.panelCertificateStatus(settings)
		currentStatus.StagingTested = true
		log.Printf("panel ACME staging certificate issued for %s; active TLS certificate and saved ACME credentials were left unchanged", settings.PanelDomain)
		a.jsonOK(w, currentStatus)
		return
	}
	currentStatus := a.panelCertificateStatus(settings)
	if certificateCanBeReused(currentStatus) {
		if err := a.db.SavePanelACMECredentials(email, provider, ciphertext, false); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "无法保存自动续签凭据")
			return
		}
		settings, err = a.db.PanelSettings()
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "failed to read panel settings")
			return
		}
		if !settings.TLSEnabled {
			settings, _, err = a.db.SaveManagedPanelSettings(settings.PanelDomain, settings.RouteDomain, settings.ListenPort, true)
			if err != nil {
				a.jsonErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		currentStatus = a.panelCertificateStatus(settings)
		currentStatus.CertificateReused = true
		a.jsonOK(w, currentStatus)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	var migrated int
	var commitErr error
	issued, err := a.panelCertificates.issueCloudflareWithCommit(ctx, email, token, settings.PanelDomain, settings.RouteDomain, false, func(issued *issuedPanelCertificate) error {
		backup, backupErr := a.panelCertificates.backupInstalledFiles()
		if backupErr != nil {
			commitErr = backupErr
			return backupErr
		}
		if installErr := a.panelCertificates.install(issued, false); installErr != nil {
			_ = a.panelCertificates.restoreInstalledFiles(backup)
			commitErr = installErr
			return installErr
		}
		if saveCredErr := a.db.SavePanelACMECredentials(email, provider, ciphertext, false); saveCredErr != nil {
			_ = a.panelCertificates.restoreInstalledFiles(backup)
			commitErr = fmt.Errorf("无法保存自动续签凭据: %w", saveCredErr)
			return commitErr
		}
		updatedSettings, migratedCount, saveErr := a.db.SaveManagedPanelSettings(settings.PanelDomain, settings.RouteDomain, settings.ListenPort, true)
		if saveErr != nil {
			_ = a.panelCertificates.restoreInstalledFiles(backup)
			commitErr = saveErr
			return saveErr
		}
		settings = updatedSettings
		migrated = migratedCount
		return nil
	})
	if err != nil {
		if commitErr != nil {
			a.jsonErr(w, http.StatusInternalServerError, commitErr.Error())
			return
		}
		status := http.StatusBadGateway
		if errors.Is(err, errCertificateIssuanceBusy) {
			status = http.StatusConflict
		} else if validateErr := validatePanelCertificateRequest(email, token); validateErr != nil {
			status = http.StatusBadRequest
		}
		log.Printf("panel certificate request failed for %s: %v", settings.PanelDomain, err)
		a.jsonErr(w, status, err.Error())
		return
	}
	status := a.panelCertificateStatus(settings)
	if !status.RestartRequired {
		a.panelCertificates.activate(issued)
	}
	log.Printf("panel certificate installed for %s (migrated sites: %d, restart required: %t)", settings.PanelDomain, migrated, status.RestartRequired)
	a.jsonOK(w, status)
}

func (a *App) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	settings, err := a.db.PanelSettings()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "failed to read panel settings")
		return
	}
	status := a.panelCertificateStatus(settings)
	if settings.PanelDomain == "" || settings.ListenPort == 0 {
		a.jsonErr(w, http.StatusConflict, "请先保存面板域名和监听端口")
		return
	}
	if settings.TLSEnabled && (!status.Configured || !status.CertificateMatchesConfiguredDomain || !status.CertificateValid) {
		a.jsonErr(w, http.StatusConflict, "面板证书与当前配置的面板域名不匹配，请先申请匹配的 TLS 证书")
		return
	}
	scheme := "http"
	defaultPort := 80
	if settings.TLSEnabled {
		scheme = "https"
		defaultPort = 443
	}
	host := settings.PanelDomain
	if settings.ListenPort != defaultPort {
		host = net.JoinHostPort(host, strconv.Itoa(settings.ListenPort))
	}
	a.jsonOK(w, map[string]interface{}{
		"restarting":   true,
		"redirect_url": scheme + "://" + host,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	a.requestRestart()
}
