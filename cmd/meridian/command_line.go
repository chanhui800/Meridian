package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func runCommandLine(args []string, input io.Reader, output io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "--agent-uninstall-helper":
		if !strings.EqualFold(strings.TrimSpace(buildMode), "agent") {
			return true, errors.New("Agent uninstall helper is available only in Agent builds")
		}
		return true, runAgentUninstallHelper(args[1:])
	case "--version", "-v":
		if len(args) != 1 {
			return true, errors.New("version command does not accept arguments")
		}
		_, err := fmt.Fprintln(output, appVersion)
		return true, err
	case "--build-mode":
		if len(args) != 1 {
			return true, errors.New("build-mode command does not accept arguments")
		}
		_, err := fmt.Fprintln(output, buildMode)
		return true, err
	case "--healthcheck":
		if len(args) != 1 {
			return true, errors.New("healthcheck command does not accept arguments")
		}
		return true, runHealthcheckCommand()
	case "--docker-update-takeover":
		if len(args) != 1 {
			return true, errors.New("docker-update-takeover command does not accept arguments")
		}
		return true, runDockerUpdateTakeoverCommand()
	case "admin":
		return true, runAdminCommand(args[1:], input, output)
	default:
		return false, nil
	}
}

func runHealthcheckCommand() error {
	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "/app/data/meridian.db"
	}
	return runHealthcheckForDatabase(dbPath)
}

// The effective domain comes from panel settings, which can supersede the
// environment. Keep the numeric port marker compatible with older helpers.
func writePanelHealthMarkers(dbPath, bind, domain string, port int) error {
	marker := panelPortMarkerPath(dbPath)
	if marker == "" {
		return nil
	}
	bind = strings.TrimSpace(bind)
	if ip := net.ParseIP(strings.Trim(bind, "[]")); ip != nil {
		bind = ip.String()
	}
	if err := writePrivateFileAtomic(filepath.Join(filepath.Dir(marker), "panel-health"), []byte(bind+"\n"+domain+"\n")); err != nil {
		return err
	}
	return writePrivateFileAtomic(marker, []byte(strconv.Itoa(port)+"\n"))
}

func panelHealthTargets(dbPath string) ([]string, string, error) {
	bind, domain := os.Getenv("PANEL_BIND_ADDR"), os.Getenv("PANEL_DOMAIN")
	// #nosec G703 G304 -- DB_PATH is an administrator-controlled local database location; this only reads the sibling panel-health marker written by Meridian itself.
	data, err := os.ReadFile(filepath.Join(filepath.Dir(dbPath), "panel-health"))
	if err == nil {
		parts := strings.Split(string(data), "\n")
		if len(parts) != 3 || parts[2] != "" {
			return nil, "", errors.New("invalid panel health marker")
		}
		bind, domain = parts[0], parts[1]
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	bind = strings.TrimSpace(bind)
	ip := net.ParseIP(strings.Trim(bind, "[]"))
	if bind == "" || (ip != nil && ip.IsUnspecified()) {
		return []string{"127.0.0.1", "::1"}, "", nil
	}
	if ip == nil {
		return nil, "", errors.New("invalid panel bind address")
	}
	if ip.IsLoopback() {
		return []string{ip.String()}, "", nil
	}
	// Never use a configured name for DNS resolution or probe a non-local IP.
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, "", err
	}
	for _, a := range addrs {
		var localIP net.IP
		switch addr := a.(type) {
		case *net.IPNet:
			localIP = addr.IP
		case *net.IPAddr:
			localIP = addr.IP
		}
		if localIP != nil && localIP.Equal(ip) {
			name, err := normalizePublicHost(domain)
			return []string{ip.String()}, name, err
		}
	}
	return nil, "", errors.New("panel listener address is not local")
}

func runHealthcheckForDatabase(dbPath string) error {
	markerPath := filepath.Join(filepath.Dir(dbPath), "panel-port")
	// #nosec G703 G304 -- DB_PATH is an administrator-controlled local database location; this only reads the sibling panel-port marker written by Meridian itself.
	marker, err := os.ReadFile(markerPath)
	if err != nil {
		return fmt.Errorf("read panel port: %w", err)
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(marker)))
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid panel port %q", strings.TrimSpace(string(marker)))
	}

	hosts, domain, err := panelHealthTargets(dbPath)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		// #nosec G402 -- local readiness only, including locally issued panel certificates.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	transport.TLSClientConfig.ServerName = domain
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   4 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var lastErr error
	for _, scheme := range []string{"https", "http"} {
		for _, host := range hosts {
			endpoint := fmt.Sprintf("%s://%s/api/auth/check", scheme, net.JoinHostPort(host, strconv.Itoa(port)))
			req, err := http.NewRequest(http.MethodGet, endpoint, nil)
			if err != nil {
				return err
			}
			if domain != "" {
				req.Host = net.JoinHostPort(domain, strconv.Itoa(port))
			}
			// #nosec G704 -- numeric local interface only; domain is used solely for Host and SNI.
			resp, requestErr := client.Do(req)
			if requestErr != nil {
				lastErr = requestErr
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			closeErr := resp.Body.Close()
			if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && closeErr == nil {
				return nil
			}
			lastErr = fmt.Errorf("%s returned HTTP %d", endpoint, resp.StatusCode)
		}
	}
	return fmt.Errorf("panel healthcheck failed: %w", lastErr)
}

func runAdminCommand(args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: meridian admin reset-password --db <path> --password-stdin | issue-panel-certificate | issue-edge-certificate | rotate-installation-identity")
	}
	if args[0] == "issue-edge-certificate" {
		if len(args) != 1 {
			return errors.New("issue-edge-certificate does not accept arguments")
		}
		return runIssueEdgeCertificateCommand(output)
	}
	if args[0] == "issue-panel-certificate" {
		if len(args) != 1 {
			return errors.New("issue-panel-certificate does not accept arguments")
		}
		return runIssuePanelCertificateCommand(output)
	}
	if args[0] == "rotate-installation-identity" {
		if len(args) != 1 {
			return errors.New("rotate-installation-identity does not accept arguments")
		}
		return runRotateInstallationIdentityCommand(output)
	}
	if args[0] != "reset-password" {
		return errors.New("usage: meridian admin reset-password --db <path> --password-stdin | issue-panel-certificate | issue-edge-certificate | rotate-installation-identity")
	}
	var dbPath string
	passwordStdin := false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--db":
			if dbPath != "" || i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("--db requires exactly one non-empty path")
			}
			dbPath = args[i+1]
			i++
		case "--password-stdin":
			if passwordStdin {
				return errors.New("--password-stdin may only be specified once")
			}
			passwordStdin = true
		default:
			return errors.New("unknown reset-password argument")
		}
	}
	if dbPath == "" || !passwordStdin {
		return errors.New("usage: meridian admin reset-password --db <path> --password-stdin")
	}

	password, err := readPasswordLine(input)
	if err != nil {
		return err
	}
	db, err := openDB(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if err := db.ResetAdminPassword(password); err != nil {
		return fmt.Errorf("reset administrator password: %w", err)
	}
	_, err = fmt.Fprintln(output, "administrator password updated")
	return err
}

// runRotateInstallationIdentityCommand gives this installation a new identity.
// A controller cloned from another controller's backup shares its predecessor's
// identity, which would let both installations claim the same Cloudflare DNS
// records. Disaster-recovery takeover keeps the restored identity; a clone runs
// this command instead. No secret material is printed.
//
// The target database must already exist. openDB migrates a missing file into a
// fresh schema, so without this check a forgotten DB_PATH would rotate the
// identity of a brand-new empty database and report success while the running
// installation kept its old one.
func runRotateInstallationIdentityCommand(output io.Writer) error {
	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "/app/data/meridian.db"
	}
	// #nosec G703 G304 -- dbPath is the administrator-controlled local database location from the DB_PATH environment variable; this only checks that the file the command is about to open already exists.
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("database %s does not exist; set DB_PATH to the installation's database", dbPath)
		}
		return err
	}
	db, err := openDB(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	value, err := db.rotateInstallationUUID()
	if err != nil {
		return fmt.Errorf("rotate installation identity: %w", err)
	}
	if _, err := fmt.Fprintln(output, "installation identity rotated"); err != nil {
		return err
	}
	// The running process caches the identity, so it must be restarted; the
	// warning about existing DNS records matters because rotating the identity
	// makes every record stamped with the previous one look foreign, and the
	// scheduler will then refuse to touch it.
	if _, err := fmt.Fprintln(output, "restart the panel to apply the new identity"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(output, "DNS records created under the previous identity keep their old marker and will be treated as foreign; delete them and let the scheduler re-create them"); err != nil {
		return err
	}
	// Only the length is reported: the identity scopes DNS ownership and is
	// not otherwise secret, but printing it would put an installation
	// fingerprint into logs and screen captures.
	_, err = fmt.Fprintf(output, "new identity length: %d\n", len(value))
	return err
}

// runIssuePanelCertificateCommand provisions the configured controller
// certificate from the encrypted Cloudflare credential in the local database.
// It is intended for recovery when an expired panel certificate prevents the
// HTTP API from starting; no credential material is printed.
func runIssuePanelCertificateCommand(output io.Writer) error {
	if jwtSecretEphemeral {
		return errors.New("JWT_SECRET is ephemeral; configure a persistent secret before issuing a panel certificate")
	}
	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "/app/data/meridian.db"
	}
	if err := validateTLSPathConfiguration(dbPath); err != nil {
		return fmt.Errorf("invalid TLS path configuration: %w", err)
	}
	db, err := openDB(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if err := migrateLegacyEdgeTLSState(db, dbPath); err != nil {
		return fmt.Errorf("migrate legacy Edge TLS state: %w", err)
	}
	settings, err := db.PanelSettings()
	if err != nil {
		return fmt.Errorf("read panel settings: %w", err)
	}
	if !settings.Configured || strings.TrimSpace(settings.PanelDomain) == "" || strings.TrimSpace(settings.RouteDomain) == "" || settings.ListenPort == 0 {
		return errors.New("panel settings are not configured")
	}
	if strings.TrimSpace(settings.ACMEEmail) == "" || strings.TrimSpace(settings.ACMETokenCiphertext) == "" {
		return errors.New("Cloudflare ACME credentials and panel settings are not configured")
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return fmt.Errorf("decrypt Cloudflare DNS token: %w", err)
	}
	manager := newPanelCertificateManager(dbPath, nil)
	manager.attachDB(db)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Recovery must always restore a publicly trusted production certificate.
	// The staging checkbox is an API test mode and must never be able to put a
	// staging chain into the active listener during recovery.
	if _, err := manager.issueCloudflareWithCommit(ctx, settings.ACMEEmail, token, settings.PanelDomain, settings.RouteDomain, false, func(issued *issuedPanelCertificate) error {
		backup, err := manager.backupInstalledFiles()
		if err != nil {
			return fmt.Errorf("backup existing panel certificate: %w", err)
		}
		if err := manager.install(issued, true); err != nil {
			_ = manager.restoreInstalledFiles(backup)
			return fmt.Errorf("install panel certificate: %w", err)
		}
		if settings.ACMEStaging {
			// A successful recovery is production issuance; clear the persisted test
			// flag so future renewal checks are not disabled indefinitely.
			if err := db.SavePanelACMECredentials(settings.ACMEEmail, settings.ACMEDNSProvider, settings.ACMETokenCiphertext, false); err != nil {
				_ = manager.restoreInstalledFiles(backup)
				return fmt.Errorf("clear ACME staging mode after recovery: %w", err)
			}
		}
		if _, _, err := db.SaveManagedPanelSettings(settings.PanelDomain, settings.RouteDomain, settings.ListenPort, true); err != nil {
			_ = manager.restoreInstalledFiles(backup)
			return fmt.Errorf("enable panel TLS after certificate issuance: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("issue panel certificate: %w", err)
	}
	_, err = fmt.Fprintf(output, "panel certificate installed successfully; restart the Meridian controller to apply it\n")
	return err
}

// runIssueEdgeCertificateCommand provisions a second wildcard certificate for
// Agent listeners without touching the panel certificate/key pair. It reads
// the already encrypted Cloudflare credential from the local database and
// only prints non-sensitive status to the caller.
func runIssueEdgeCertificateCommand(output io.Writer) error {
	if jwtSecretEphemeral {
		return errors.New("JWT_SECRET is ephemeral; configure a persistent secret before issuing an edge certificate")
	}
	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "/app/data/meridian.db"
	}
	if err := validateTLSPathConfiguration(dbPath); err != nil {
		return fmt.Errorf("invalid TLS path configuration: %w", err)
	}
	db, err := openDB(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if err := migrateLegacyEdgeTLSState(db, dbPath); err != nil {
		return fmt.Errorf("migrate legacy Edge TLS state: %w", err)
	}
	settings, err := db.PanelSettings()
	if err != nil {
		return fmt.Errorf("read panel settings: %w", err)
	}
	if !settings.Configured || strings.TrimSpace(settings.ACMEEmail) == "" || strings.TrimSpace(settings.ACMETokenCiphertext) == "" {
		return errors.New("Cloudflare ACME credentials and panel settings are not configured")
	}
	if settings.ACMEStaging {
		return errors.New("edge certificate issuance is disabled while ACME staging mode is enabled; disable staging mode first")
	}
	token, err := decryptPanelACMEToken(settings.ACMETokenCiphertext)
	if err != nil {
		return fmt.Errorf("decrypt Cloudflare DNS token: %w", err)
	}
	manager := newPanelCertificateManager(dbPath, nil)
	manager.attachDB(db)
	if manager == nil || strings.TrimSpace(manager.edgeCertFile) == "" || strings.TrimSpace(manager.edgeKeyFile) == "" {
		return errors.New("edge TLS certificate paths are unavailable")
	}
	nodes, err := db.listControlNodes(time.Now())
	if err != nil {
		return fmt.Errorf("list control nodes: %w", err)
	}
	if len(nodes) == 0 {
		return errors.New("no control nodes are enrolled")
	}
	required := 0
	for _, node := range nodes {
		if edgeCertificateRequired(node) && strings.TrimSpace(node.GUID) != "" {
			required++
		}
	}
	if required == 0 {
		return errors.New("no enabled enrolled control nodes require an edge certificate")
	}
	installed := 0
	var failures []error
	for _, node := range nodes {
		if !edgeCertificateRequired(node) || strings.TrimSpace(node.GUID) == "" {
			continue
		}
		nodeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		changed, ensureErr := ensureEdgeCertificateForNodeGuarded(nodeCtx, settings, token, manager, node, &db.nodeTLSMutationMu, func() error {
			return verifyEdgeCertificateNodeStillEnrolled(db, node)
		})
		cancel()
		if ensureErr != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node.Name, ensureErr))
			continue
		} else if changed {
			installed++
			if dirtyErr := db.markAgentConfigDirty(node.ID); dirtyErr != nil {
				failures = append(failures, fmt.Errorf("node %s mark config dirty: %w", node.Name, dirtyErr))
			}
		}
	}
	if err := errors.Join(failures...); err != nil {
		return fmt.Errorf("one or more edge certificate jobs failed: %w", err)
	}
	_, err = fmt.Fprintf(output, "edge certificates installed or renewed for %d node(s) for *.%s\n", installed, settings.RouteDomain)
	return err
}

func readPasswordLine(input io.Reader) (string, error) {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64), 74)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		return "", errors.New("password input is empty")
	}
	password := strings.TrimSuffix(scanner.Text(), "\r")
	if scanner.Scan() {
		return "", errors.New("password input must contain exactly one line")
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if err := validateAdminPassword(password); err != nil {
		return "", err
	}
	return password, nil
}

func panelListenAddress(bindAddress string, port int) (string, error) {
	bindAddress = strings.TrimSpace(bindAddress)
	if bindAddress == "" {
		bindAddress = "0.0.0.0"
	}
	ip := net.ParseIP(strings.Trim(bindAddress, "[]"))
	if ip == nil {
		return "", fmt.Errorf("PANEL_BIND_ADDR must be an IP address, got %q", bindAddress)
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("panel port must be between 1 and 65535, got %d", port)
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func panelTLSConfigFromEnv(dbPath string) (*tls.Config, bool, error) {
	return newPanelCertificateManager(dbPath, nil).tlsConfig(envBool("PANEL_TLS_ENABLED"))
}

func panelPortMarkerPath(dbPath string) string {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return ""
	}
	return filepath.Join(filepath.Dir(dbPath), "panel-port")
}
