package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

const (
	edgeCertificateRenewalTimeout = 3 * time.Minute
)

func edgeCertificateHost(routeDomain, nodeGUID string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(nodeGUID)))
	// Keep the per-node SAN outside the route wildcard's namespace. ACME
	// providers reject a request that contains both *.example.com and a
	// covered sibling such as edge-node.example.com as redundant.
	return "edge-" + hex.EncodeToString(digest[:6]) + ".edge." + strings.TrimSuffix(strings.ToLower(strings.TrimSpace(routeDomain)), ".")
}

func edgeCertificateIdentifiers(routeDomain, nodeGUID string) []string {
	wildcard := "*." + strings.TrimSuffix(strings.ToLower(strings.TrimSpace(routeDomain)), ".")
	return []string{wildcard, edgeCertificateHost(routeDomain, nodeGUID)}
}

func edgeCertificateRequired(node ControlNode) bool {
	return node.EnrolledAtMS > 0 && node.Enabled
}

func runPanelCertificateRenewalScheduler(ctx context.Context, db *DB, manager *panelCertificateManager, restart ...func()) {
	if db == nil || manager == nil {
		return
	}
	check := func() {
		panelCtx, panelCancel := context.WithTimeout(ctx, 5*time.Minute)
		recovered, renewErr := renewPanelCertificateIfDue(panelCtx, db, manager)
		panelCancel()
		if renewErr != nil && !errors.Is(renewErr, errCertificateIssuanceBusy) && !errors.Is(renewErr, context.Canceled) {
			log.Printf("[panel-certificate] automatic renewal failed: %v", renewErr)
		}
		if recovered && len(restart) > 0 && restart[0] != nil {
			restart[0]()
		}
		if !recovered {
			disabled, fallbackErr := disableExpiredPanelTLSIfNeeded(db, manager)
			if fallbackErr != nil {
				log.Printf("[panel-certificate] automatic HTTPS fallback failed: %v", fallbackErr)
			} else if disabled && len(restart) > 0 && restart[0] != nil {
				restart[0]()
			}
		}
		// Each node receives its own three-minute context inside
		// renewEdgeCertificatesIfDue. Do not impose a short batch deadline that
		// would cancel later nodes merely because an earlier node was slow.
		edgeErr := renewEdgeCertificatesIfDue(ctx, db, manager)
		if edgeErr != nil && !errors.Is(edgeErr, errCertificateIssuanceBusy) && !errors.Is(edgeErr, context.Canceled) {
			log.Printf("[edge-certificate] automatic renewal failed: %v", edgeErr)
		}
	}
	go check()
	ticker := time.NewTicker(panelCertificateRenewalInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			check()
		case <-ctx.Done():
			return
		}
	}
}

// renewEdgeCertificatesIfDue provisions an independent certificate/key pair
// for every enrolled node. A missing, expiring, invalid, or hostname-mismatched
// pair is replaced in its own generation directory without touching panel TLS.
func renewEdgeCertificatesIfDue(ctx context.Context, db *DB, manager *panelCertificateManager) error {
	if db == nil || manager == nil {
		return nil
	}
	settings, err := db.PanelSettings()
	if err != nil {
		return err
	}
	if !settings.Configured || strings.TrimSpace(settings.RouteDomain) == "" || jwtSecretEphemeral || strings.TrimSpace(settings.ACMEEmail) == "" || strings.TrimSpace(settings.ACMETokenCiphertext) == "" {
		return nil
	}
	if settings.ACMEStaging {
		// Staging issuance is an explicit test action. Never let the renewal
		// scheduler replace production panel or edge certificates with a chain
		// that normal clients do not trust.
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(settings.ACMEDNSProvider))
	if provider == "" {
		provider = "cloudflare"
	}
	if provider != "cloudflare" {
		return errors.New("automatic edge renewal supports Cloudflare DNS only")
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return errors.New("无法解密已保存的 DNS API Token")
	}
	nodes, err := db.listControlNodes(time.Now())
	if err != nil {
		return err
	}
	var failures []error
	for _, node := range nodes {
		if !edgeCertificateRequired(node) || strings.TrimSpace(node.GUID) == "" {
			continue
		}
		nodeCtx, cancel := context.WithTimeout(ctx, edgeCertificateRenewalTimeout)
		changed, ensureErr := ensureEdgeCertificateForNodeGuarded(nodeCtx, settings, token, manager, node, &db.nodeTLSMutationMu, func() error {
			return verifyEdgeCertificateNodeStillEnrolled(db, node)
		})
		cancel()
		if ensureErr != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node.Name, ensureErr))
			log.Printf("[edge-certificate] node %s renewal failed: %v", node.Name, ensureErr)
		} else if changed {
			if dirtyErr := db.markAgentConfigDirty(node.ID); dirtyErr != nil {
				failures = append(failures, fmt.Errorf("node %s mark config dirty: %w", node.Name, dirtyErr))
			}
		}
	}
	return errors.Join(failures...)
}

// ensureEdgeCertificateForNode provisions or renews exactly one enrolled
// node's certificate. A valid pair is reused, preventing an administrator
// retry or a scheduler tick from needlessly consuming ACME issuance quota.
func ensureEdgeCertificateForNode(ctx context.Context, settings PanelSettings, token string, manager *panelCertificateManager, node ControlNode) (bool, error) {
	return ensureEdgeCertificateForNodeGuarded(ctx, settings, token, manager, node, nil, nil)
}

func edgeCertificatePairReusable(certFile, keyFile, wildcard, uniqueHost string, trustedRoots *x509.CertPool) bool {
	certificatePairFilesMu.RLock()
	data, keyPEM, err, keyErr := readCertificatePairFilesLocked(certFile, keyFile)
	certificatePairFilesMu.RUnlock()
	if err != nil || keyErr != nil {
		return false
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return false
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	now := time.Now()
	if now.Before(certificate.NotBefore) || !now.Before(certificate.NotAfter) {
		return false
	}
	if int(time.Until(certificate.NotAfter).Hours()/24) <= int(panelCertificateRenewalWindow.Hours()/24) {
		return false
	}
	if !certificateHasExactDNSName(certificate, wildcard) {
		return false
	}
	if err := certificate.VerifyHostname(strings.TrimSpace(uniqueHost)); err != nil {
		return false
	}
	if _, err := tls.X509KeyPair(data, keyPEM); err != nil {
		return false
	}
	if err := verifyCertificateChainPEMForHost(data, uniqueHost, trustedRoots); err != nil {
		return false
	}
	return true
}

func ensureEdgeCertificateForNodeGuarded(ctx context.Context, settings PanelSettings, token string, manager *panelCertificateManager, node ControlNode, mutationMu *sync.Mutex, verify func() error) (bool, error) {
	if manager == nil || !edgeCertificateRequired(node) || strings.TrimSpace(node.GUID) == "" {
		return false, nil
	}
	if settings.ACMEStaging {
		return false, nil
	}
	certFile, keyFile, err := manager.nodeEdgeTLSPaths(node.GUID)
	if err != nil {
		return false, err
	}
	wildcard := wildcardDomainForSettings(settings)
	uniqueHost := edgeCertificateHost(settings.RouteDomain, node.GUID)
	isReusable := func() bool {
		return edgeCertificatePairReusable(certFile, keyFile, wildcard, uniqueHost, manager.trustedRoots)
	}
	if isReusable() {
		return false, nil
	}
	installed := false
	_, issueErr := manager.issueCloudflareForIdentifiersWithOptions(
		ctx,
		settings.ACMEEmail,
		token,
		settings.RouteDomain,
		edgeCertificateIdentifiers(settings.RouteDomain, node.GUID),
		settings.ACMEStaging,
		false,
		isReusable,
		func(issued *issuedPanelCertificate) error {
			if mutationMu != nil {
				mutationMu.Lock()
				defer mutationMu.Unlock()
			}
			if verify != nil {
				if verifyErr := verify(); verifyErr != nil {
					return verifyErr
				}
			}
			if installErr := installCertificatePairAtomic(certFile, keyFile, issued.certPEM, issued.keyPEM); installErr != nil {
				return installErr
			}
			installed = true
			return nil
		},
	)
	if issueErr != nil {
		return false, issueErr
	}
	if !installed {
		return false, nil
	}
	log.Printf("[edge-certificate] certificate provisioned for node %s (%s + %s)", node.Name, wildcard, uniqueHost)
	return true, nil
}

func verifyEdgeCertificateNodeStillEnrolled(db *DB, expected ControlNode) error {
	if db == nil || expected.ID <= 0 || strings.TrimSpace(expected.GUID) == "" {
		return errNodeNotFound
	}
	current, err := db.controlNodeByID(expected.ID, time.Now())
	if err != nil {
		return err
	}
	if current.GUID != expected.GUID || !current.Enabled || current.EnrolledAtMS <= 0 || current.agentTokenHash == "" {
		return errors.New("node is no longer enrolled")
	}
	return nil
}

func provisionEdgeCertificateForNode(ctx context.Context, db *DB, manager *panelCertificateManager, node ControlNode) error {
	if db == nil || manager == nil || !edgeCertificateRequired(node) {
		return nil
	}
	settings, err := db.PanelSettings()
	if err != nil {
		return err
	}
	if !settings.Configured || strings.TrimSpace(settings.RouteDomain) == "" || jwtSecretEphemeral || strings.TrimSpace(settings.ACMEEmail) == "" || strings.TrimSpace(settings.ACMETokenCiphertext) == "" {
		return nil
	}
	if settings.ACMEStaging {
		return nil
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return errors.New("无法解密已保存的 DNS API Token")
	}
	changed, err := ensureEdgeCertificateForNodeGuarded(ctx, settings, token, manager, node, &db.nodeTLSMutationMu, func() error {
		return verifyEdgeCertificateNodeStillEnrolled(db, node)
	})
	if err != nil || !changed {
		return err
	}
	return db.markAgentConfigDirty(node.ID)
}

// disableExpiredPanelTLSIfNeeded makes an expired certificate a recoverable
// configuration state. The certificate files are intentionally preserved;
// only the active database flag and marker are cleared before a restart.
func disableExpiredPanelTLSIfNeeded(db *DB, manager *panelCertificateManager) (bool, error) {
	if db == nil || manager == nil {
		return false, nil
	}
	settings, err := db.PanelSettings()
	if err != nil {
		return false, err
	}
	if !settings.Configured || settings.PanelDomain == "" || settings.RouteDomain == "" {
		return false, nil
	}
	if !settings.TLSEnabled {
		return false, nil
	}
	status := manager.status(settings, settings.PanelDomain, settings.RouteDomain, settings.ListenPort, settings.TLSEnabled)
	if status.Issuing || !status.Available {
		return false, nil
	}
	// Only fall back to plaintext HTTP when the installed certificate pair is
	// actually missing, expired, or corrupt/mismatched with its private key.
	// A time-valid, keypair-valid certificate that merely fails hostname match
	// (e.g. mid-migration domain edit) or public CA trust (e.g. operator-managed
	// private/self-signed PANEL_TLS_CERT_FILE) must keep HTTPS active.
	if status.Configured && status.certificateTimeValid && status.certificateKeyPairValid {
		return false, nil
	}
	if err := db.setPanelTLSExpiredFallback(); err != nil {
		return false, fmt.Errorf("disable expired panel TLS in settings: %w", err)
	}
	if err := manager.disable(); err != nil {
		return false, fmt.Errorf("disable expired panel TLS marker: %w", err)
	}
	log.Printf("[panel-certificate] configured panel certificate for %s is invalid or expired; HTTPS disabled and HTTP fallback requested", settings.PanelDomain)
	return true, nil
}

func renewPanelCertificateIfDue(ctx context.Context, db *DB, manager *panelCertificateManager) (bool, error) {
	settings, err := db.PanelSettings()
	if err != nil {
		return false, err
	}
	if !settings.Configured || settings.PanelDomain == "" || settings.RouteDomain == "" {
		return false, nil
	}
	if !settings.TLSEnabled && settings.TLSDisabledReason != panelTLSDisabledReasonExpiredFallback {
		return false, nil
	}
	if jwtSecretEphemeral || strings.TrimSpace(settings.ACMEEmail) == "" || strings.TrimSpace(settings.ACMETokenCiphertext) == "" {
		return false, nil
	}
	if settings.ACMEStaging {
		// Staging is an explicit verification mode.  The renewal scheduler must
		// never replace the active production certificate with a certificate
		// signed by the untrusted Let's Encrypt staging CA.
		return false, nil
	}
	status := manager.status(settings, settings.PanelDomain, settings.RouteDomain, settings.ListenPort, settings.TLSEnabled)
	if !certificateNeedsRenewal(status) {
		return false, nil
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return false, errors.New("无法解密已保存的 DNS API Token")
	}
	provider := strings.ToLower(strings.TrimSpace(settings.ACMEDNSProvider))
	if provider == "" {
		provider = "cloudflare"
	}
	if provider != "cloudflare" {
		return false, errors.New("自动续签暂仅支持 Cloudflare DNS")
	}
	recovered := !settings.TLSEnabled && settings.TLSDisabledReason == panelTLSDisabledReasonExpiredFallback
	if _, err := manager.issueCloudflareWithCommit(ctx, settings.ACMEEmail, token, settings.PanelDomain, settings.RouteDomain, false, func(issued *issuedPanelCertificate) error {
		backup, err := manager.backupInstalledFiles()
		if err != nil {
			return err
		}
		if err := manager.install(issued, true); err != nil {
			_ = manager.restoreInstalledFiles(backup)
			return err
		}
		if recovered {
			if err := db.SetPanelTLSEnabled(true); err != nil {
				_ = manager.restoreInstalledFiles(backup)
				return fmt.Errorf("re-enable panel TLS after renewal: %w", err)
			}
		}
		return nil
	}); err != nil {
		return false, err
	}
	log.Printf("[panel-certificate] panel certificate renewed for %s", settings.PanelDomain)
	return recovered, nil
}
