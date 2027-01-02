package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/rpc"
)

const (
	defaultTailscaleServePort      = 443
	defaultTailscaleServeMountPath = "/"
	defaultTailscaleRepairInterval = 30 * time.Second
	tailscaleCommandTimeout        = 10 * time.Second
	tailscaleTCPProbeTimeout       = 500 * time.Millisecond
	tailscaleHTTPSProbeAttempts    = 3
	tailscaleHTTPSProbeRetryDelay  = 250 * time.Millisecond
	tailscaleHTTPSProbeTimeout     = 5 * time.Second
)

type TailscaleRunner func(ctx context.Context, args ...string) (stdout []byte, stderr []byte, err error)

type TailscaleTCPProbe func(ctx context.Context, addr string) bool

type TailscaleDiagnosticCode string

const (
	TailscaleDiagBinaryNotFound    TailscaleDiagnosticCode = "tailscale_binary_not_found"
	TailscaleDiagDaemonUnavailable TailscaleDiagnosticCode = "tailscale_daemon_unavailable"
	TailscaleDiagPermissionDenied  TailscaleDiagnosticCode = "tailscale_permission_denied"
	TailscaleDiagNeedsLogin        TailscaleDiagnosticCode = "tailscale_needs_login"
	TailscaleDiagStopped           TailscaleDiagnosticCode = "tailscale_stopped"
	TailscaleDiagNotRunning        TailscaleDiagnosticCode = "tailscale_not_running"
	TailscaleDiagDNSUnavailable    TailscaleDiagnosticCode = "tailscale_dns_unavailable"
	TailscaleDiagHTTPSDisabled     TailscaleDiagnosticCode = "tailscale_https_disabled"
	TailscaleDiagServeDisabled     TailscaleDiagnosticCode = "tailscale_serve_disabled"
	TailscaleDiagPortConflict      TailscaleDiagnosticCode = "tailscale_serve_port_conflict"
	TailscaleDiagProbeFailed       TailscaleDiagnosticCode = "tailscale_https_probe_failed"
	TailscaleDiagTimeout           TailscaleDiagnosticCode = "tailscale_command_timeout"
	TailscaleDiagInvalidOutput     TailscaleDiagnosticCode = "tailscale_invalid_output"
	TailscaleDiagUnsupportedCLI    TailscaleDiagnosticCode = "tailscale_unsupported_cli"
	TailscaleDiagCertFailed        TailscaleDiagnosticCode = "tailscale_cert_failed"
	TailscaleDiagNetworkError      TailscaleDiagnosticCode = "tailscale_network_error"
	TailscaleDiagCommandFailed     TailscaleDiagnosticCode = "tailscale_command_failed"
)

type TailscaleProbeCategory string

const (
	TailscaleProbeCategoryTimeout           TailscaleProbeCategory = "timeout"
	TailscaleProbeCategoryDNS               TailscaleProbeCategory = "dns"
	TailscaleProbeCategoryTLS               TailscaleProbeCategory = "tls"
	TailscaleProbeCategoryConnectionRefused TailscaleProbeCategory = "connection_refused"
	TailscaleProbeCategoryNetwork           TailscaleProbeCategory = "network"
)

type TailscaleHealthStatus string

const (
	TailscaleHealthHealthy  TailscaleHealthStatus = "healthy"
	TailscaleHealthDegraded TailscaleHealthStatus = "degraded"
	TailscaleHealthRepaired TailscaleHealthStatus = "repaired"
)

type TailscaleDiagnosticError struct {
	Code     TailscaleDiagnosticCode `json:"code"`
	Category TailscaleProbeCategory  `json:"category,omitempty"`
	Message  string                  `json:"message"`
	Hint     string                  `json:"hint,omitempty"`
}

func (e *TailscaleDiagnosticError) Error() string {
	msg := strings.TrimSpace(e.Message)
	hint := strings.TrimSpace(e.Hint)
	switch {
	case msg != "" && hint != "":
		return fmt.Sprintf("Tailscale Serve: %s. %s", strings.TrimSuffix(msg, "."), hint)
	case msg != "":
		return fmt.Sprintf("Tailscale Serve: %s", msg)
	case hint != "":
		return fmt.Sprintf("Tailscale Serve: %s", hint)
	default:
		return "Tailscale Serve failed"
	}
}

type TailscaleRouteHolder string

const (
	TailscaleRouteHolderNone  TailscaleRouteHolder = "none"
	TailscaleRouteHolderOurs  TailscaleRouteHolder = "ours"
	TailscaleRouteHolderDead  TailscaleRouteHolder = "dead"
	TailscaleRouteHolderOther TailscaleRouteHolder = "other"
)

type TailscaleStatus struct {
	BackendState string
	DNSName      string
	HTTPSEnabled bool
}

func defaultTailscaleRunner(ctx context.Context, args ...string) ([]byte, []byte, error) {
	path, err := exec.LookPath("tailscale")
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func defaultTailscaleTCPProbe(ctx context.Context, addr string) bool {
	dialer := net.Dialer{Timeout: tailscaleTCPProbeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func classifyTailscaleCLIError(err error, stderr []byte) *TailscaleDiagnosticError {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagBinaryNotFound,
			Message: "tailscale CLI was not found in PATH",
			Hint:    "Install Tailscale and ensure the tailscale binary is on your PATH",
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagTimeout,
			Message: "tailscale CLI command timed out",
			Hint:    "Check that tailscaled is responsive by running 'tailscale status'",
		}
	}
	lower := strings.ToLower(string(stderr))
	switch {
	case containsAny(lower,
		"failed to connect to local tailscaled",
		"failed to connect to tailscaled",
		"is tailscaled running",
		"tailscaled is not running",
		"tailscaled.sock",
		"connect: no such file",
		"connect: connection refused",
	):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagDaemonUnavailable,
			Message: "unable to connect to local tailscaled daemon",
			Hint:    "Start the tailscaled service and retry",
		}
	case containsAny(lower,
		"access denied",
		"permission denied",
		"must be run as root",
		"tailscale set --operator",
		"operator",
	):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagPermissionDenied,
			Message: "permission denied running tailscale command",
			Hint:    "Run 'sudo tailscale set --operator=$USER' or check your permissions",
		}
	case containsAny(lower,
		"not logged in",
		"needs login",
		"needs machine auth",
		"logged out",
		"node key expired",
		"run 'tailscale up'",
		"run \"tailscale up\"",
	):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagNeedsLogin,
			Message: "Tailscale is not logged in on this device",
			Hint:    "Run 'tailscale up' to authenticate",
		}
	case containsAny(lower,
		"tailscale is stopped",
		"backendstate: stopped",
		"state: stopped",
	):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagStopped,
			Message: "Tailscale is stopped on this device",
			Hint:    "Run 'tailscale up' to reconnect to your tailnet",
		}
	case containsAny(lower,
		"serve is not enabled",
		"not enabled on your tailnet",
		"serve config is not enabled",
		"funnel/serve not enabled",
	):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagServeDisabled,
			Message: "Tailscale Serve is not enabled on this tailnet",
			Hint:    "Enable Tailscale Serve in your tailnet admin console",
		}
	case strings.Contains(lower, "magicdns") && containsAny(lower, "not enabled", "disabled", "unavailable"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagDNSUnavailable,
			Message: "MagicDNS is not enabled on this tailnet",
			Hint:    "Enable MagicDNS in your tailnet admin console",
		}
	case strings.Contains(lower, "https") && containsAny(lower, "not enabled", "disabled", "enable https"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagHTTPSDisabled,
			Message: "HTTPS certificates are not enabled on this tailnet",
			Hint:    "Enable HTTPS certificates in your tailnet admin console",
		}
	case containsAny(lower, "address already in use", "already in use", "port conflict", "listener already exists"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagPortConflict,
			Message: "Tailscale Serve HTTPS port is already in use",
			Hint:    "Retry with --tailscale-serve-port <port> or free the conflicting route",
		}
	case containsAny(lower, "unknown flag", "flag provided but not defined", "unknown command", "unrecognized subcommand"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagUnsupportedCLI,
			Message: "installed tailscale CLI does not support the required Serve flags",
			Hint:    "Upgrade Tailscale to a recent version and retry",
		}
	case containsAny(lower, "acme", "too many certificates", "rate limit", "failed to get cert", "certificate error"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagCertFailed,
			Message: "Tailscale failed to provision an HTTPS certificate",
			Hint:    "Verify HTTPS certificates are enabled in your tailnet admin console and retry shortly",
		}
	case containsAny(lower, "network is unreachable", "no route to host", "i/o timeout", "temporary failure in name resolution"):
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagNetworkError,
			Message: "Tailscale CLI could not reach the tailnet control plane",
			Hint:    "Check network connectivity and run 'tailscale status'",
		}
	default:
		msg := "tailscale CLI command failed (raw output redacted)"
		if code, ok := extractExitCode(err); ok {
			msg = fmt.Sprintf("tailscale CLI exited with status %d (raw output redacted)", code)
		}
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagCommandFailed,
			Message: msg,
			Hint:    "Run 'tailscale status' and 'tailscale serve status' directly to inspect the full error",
		}
	}
}

func extractExitCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(err.Error()), "exit status "); ok {
		if code, convErr := strconv.Atoi(strings.TrimSpace(rest)); convErr == nil {
			return code, true
		}
	}
	return 0, false
}

func classifyHTTPSProbeError(err error) *TailscaleDiagnosticError {
	lower := ""
	if err != nil {
		lower = strings.ToLower(err.Error())
	}

	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) || containsAny(lower, "timeout", "timed out") {
		return &TailscaleDiagnosticError{
			Code:     TailscaleDiagProbeFailed,
			Category: TailscaleProbeCategoryTimeout,
			Message:  "HTTPS reachability probe timed out",
			Hint:     "Verify this device is connected to your tailnet and that the configured Tailscale Serve HTTPS port is reachable",
		}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) || containsAny(lower, "no such host", "name resolution", "lookup ") {
		return &TailscaleDiagnosticError{
			Code:     TailscaleDiagProbeFailed,
			Category: TailscaleProbeCategoryDNS,
			Message:  "DNS lookup failed for the Tailscale HTTPS endpoint",
			Hint:     "Verify MagicDNS is enabled and working on this device, then run 'tailscale status'",
		}
	}

	var unknownAuthErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalidErr x509.CertificateInvalidError
	var recordHeaderErr tls.RecordHeaderError
	var alertErr tls.AlertError
	if errors.As(err, &unknownAuthErr) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &certInvalidErr) ||
		errors.As(err, &recordHeaderErr) ||
		errors.As(err, &alertErr) ||
		containsAny(lower, "tls:", "x509:", "certificate", "handshake") {
		return &TailscaleDiagnosticError{
			Code:     TailscaleDiagProbeFailed,
			Category: TailscaleProbeCategoryTLS,
			Message:  "TLS handshake failed for the Tailscale HTTPS endpoint",
			Hint:     "Verify HTTPS certificates are enabled in your tailnet admin console and wait a moment for certificate provisioning",
		}
	}

	if errors.Is(err, syscall.ECONNREFUSED) || containsAny(lower, "connection refused") {
		return &TailscaleDiagnosticError{
			Code:     TailscaleDiagProbeFailed,
			Category: TailscaleProbeCategoryConnectionRefused,
			Message:  "connection refused by the Tailscale HTTPS endpoint",
			Hint:     "Check that tailscaled is running and 'tailscale serve status' shows the HTTPS route",
		}
	}

	return &TailscaleDiagnosticError{
		Code:     TailscaleDiagProbeFailed,
		Category: TailscaleProbeCategoryNetwork,
		Message:  "network error while reaching the Tailscale HTTPS endpoint",
		Hint:     "Check 'tailscale status' and 'tailscale serve status' to verify tailnet connectivity",
	}
}

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func parseTailscaleStatus(raw []byte) (TailscaleStatus, error) {
	var payload struct {
		BackendState string   `json:"BackendState"`
		CertDomains  []string `json:"CertDomains"`
		Self         struct {
			DNSName string                     `json:"DNSName"`
			CapMap  map[string]json.RawMessage `json:"CapMap"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return TailscaleStatus{}, &TailscaleDiagnosticError{
			Code:    TailscaleDiagInvalidOutput,
			Message: "unable to parse tailscale status JSON",
			Hint:    "Run 'tailscale status --json' to verify the tailscale CLI output",
		}
	}
	dnsName := normalizeTailscaleDNSName(payload.Self.DNSName)
	httpsEnabled := slices.ContainsFunc(payload.CertDomains, func(domain string) bool {
		return normalizeTailscaleDNSName(domain) == dnsName
	})
	for capKey := range payload.Self.CapMap {
		normalized := strings.ToLower(strings.TrimSpace(capKey))
		if normalized == "https" || normalized == "https://tailscale.com/cap/https" {
			httpsEnabled = true
			break
		}
	}
	return TailscaleStatus{
		BackendState: strings.TrimSpace(payload.BackendState),
		DNSName:      dnsName,
		HTTPSEnabled: httpsEnabled,
	}, nil
}

func verifyTailscaleStatus(st TailscaleStatus) error {
	switch strings.TrimSpace(st.BackendState) {
	case "Running":
	case "Stopped":
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagStopped,
			Message: "tailnet is stopped on this device",
			Hint:    "Run 'tailscale up' before starting managed Tailscale Serve",
		}
	case "NeedsLogin", "NeedsMachineAuth":
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagNeedsLogin,
			Message: "Tailscale requires authentication",
			Hint:    "Run 'tailscale up' to sign in",
		}
	default:
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagNotRunning,
			Message: "Tailscale daemon is not in Running state",
			Hint:    "Check 'tailscale status' and start Tailscale",
		}
	}
	if st.DNSName == "" {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagDNSUnavailable,
			Message: "Tailscale MagicDNS hostname is unavailable",
			Hint:    "Enable MagicDNS for this tailnet",
		}
	}
	if !st.HTTPSEnabled {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagHTTPSDisabled,
			Message: "HTTPS certificates are not enabled in Tailscale capabilities",
			Hint:    "Enable HTTPS in your tailnet admin console",
		}
	}
	return nil
}

func normalizeTailscaleDNSName(raw string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
}

type tailscaleServeStatusJSON struct {
	TCP map[string]struct {
		HTTPS      bool   `json:"HTTPS"`
		HTTP       bool   `json:"HTTP"`
		TCPForward string `json:"TCPForward"`
	} `json:"TCP"`
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
			Path  string `json:"Path"`
			Text  string `json:"Text"`
		} `json:"Handlers"`
	} `json:"Web"`
}

func classifyTailscaleServeHolder(
	ctx context.Context,
	raw []byte,
	dnsName string,
	servePort int,
	mountPath string,
	localPort int,
	probeTCP TailscaleTCPProbe,
) (TailscaleRouteHolder, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return TailscaleRouteHolderNone, nil
	}
	var status tailscaleServeStatusJSON
	if err := json.Unmarshal(trimmed, &status); err != nil {
		return "", &TailscaleDiagnosticError{
			Code:    TailscaleDiagInvalidOutput,
			Message: "unable to parse tailscale serve status JSON",
		}
	}

	portStr := strconv.Itoa(servePort)
	if tcpCfg, exists := status.TCP[portStr]; exists {
		if strings.TrimSpace(tcpCfg.TCPForward) != "" || (tcpCfg.HTTP && !tcpCfg.HTTPS) {
			return TailscaleRouteHolderOther, nil
		}
	}

	wantHost := normalizeTailscaleDNSName(dnsName)
	wantMount := normalizeMountPath(mountPath)
	for hostPort, webCfg := range status.Web {
		if !matchesServeHostPort(hostPort, wantHost, portStr) {
			continue
		}
		for pathKey, handler := range webCfg.Handlers {
			if normalizeMountPath(pathKey) != wantMount {
				continue
			}
			return classifyServeHandler(ctx, handler.Proxy, handler.Path, handler.Text, localPort, probeTCP), nil
		}
	}
	return TailscaleRouteHolderNone, nil
}

func normalizeMountPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || trimmed == "/" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

func matchesServeHostPort(hostPort, wantHost, wantPort string) bool {
	host, port, err := net.SplitHostPort(strings.TrimSpace(hostPort))
	if err != nil || port != wantPort {
		return false
	}
	normalized := normalizeTailscaleDNSName(host)
	return normalized == wantHost || normalized == "${ts_cert_domain}"
}

func classifyServeHandler(
	ctx context.Context,
	proxyRaw string,
	staticPath string,
	staticText string,
	localPort int,
	probeTCP TailscaleTCPProbe,
) TailscaleRouteHolder {
	proxy := strings.TrimSpace(proxyRaw)
	if proxy == "" {
		if strings.TrimSpace(staticPath) != "" || strings.TrimSpace(staticText) != "" {
			return TailscaleRouteHolderOther
		}
		return TailscaleRouteHolderNone
	}
	parsed, err := url.Parse(proxy)
	if err != nil || parsed.Host == "" {
		return TailscaleRouteHolderOther
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	host := parsed.Hostname()
	if !isLoopbackHost(host) {
		return TailscaleRouteHolderOther
	}
	targetPort, err := parseProxyPort(parsed, scheme)
	if err != nil {
		return TailscaleRouteHolderOther
	}
	targetPath := strings.TrimSpace(parsed.Path)
	if scheme == "http" && targetPort == localPort && (targetPath == "" || targetPath == "/") {
		return TailscaleRouteHolderOurs
	}
	probe := probeTCP
	if probe == nil {
		probe = defaultTailscaleTCPProbe
	}
	if probe(ctx, net.JoinHostPort(host, strconv.Itoa(targetPort))) {
		return TailscaleRouteHolderOther
	}
	return TailscaleRouteHolderDead
}

func parseProxyPort(u *url.URL, scheme string) (int, error) {
	if raw := u.Port(); raw != "" {
		p, err := strconv.Atoi(raw)
		if err != nil || p <= 0 || p > 65535 {
			return 0, fmt.Errorf("invalid port")
		}
		return p, nil
	}
	switch scheme {
	case "http":
		return 80, nil
	case "https", "https+insecure":
		return 443, nil
	default:
		return 0, fmt.Errorf("missing port")
	}
}

func formatTailscalePublicURL(dnsName string, servePort int) string {
	if servePort == defaultTailscaleServePort {
		return "https://" + dnsName
	}
	return fmt.Sprintf("https://%s:%d", dnsName, servePort)
}

type tailscaleServeManager struct {
	runner         TailscaleRunner
	probeTCP       TailscaleTCPProbe
	httpClient     *http.Client
	servePort      int
	mountPath      string
	localPort      int
	repairInterval time.Duration

	opSem chan struct{}

	stateMu       sync.Mutex
	enabled       bool
	dnsName       string
	publicURL     string
	routeHolder   TailscaleRouteHolder
	status        TailscaleHealthStatus
	lastCheckAt   time.Time
	lastHealthyAt time.Time
	lastErr       string
	lastErrCode   TailscaleDiagnosticCode
}

type tailscaleServeOptions struct {
	Runner         TailscaleRunner
	ProbeTCP       TailscaleTCPProbe
	HTTPClient     *http.Client
	ServePort      int
	MountPath      string
	LocalPort      int
	RepairInterval time.Duration
}

func newTailscaleServeManager(opts tailscaleServeOptions) *tailscaleServeManager {
	runner := opts.Runner
	if runner == nil {
		runner = defaultTailscaleRunner
	}
	probeTCP := opts.ProbeTCP
	if probeTCP == nil {
		probeTCP = defaultTailscaleTCPProbe
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: tailscaleHTTPSProbeTimeout,
		}
	}
	servePort := opts.ServePort
	if servePort == 0 {
		servePort = defaultTailscaleServePort
	}
	mountPath := opts.MountPath
	if mountPath == "" {
		mountPath = defaultTailscaleServeMountPath
	}
	repairInterval := opts.RepairInterval
	if repairInterval <= 0 {
		repairInterval = defaultTailscaleRepairInterval
	}
	return &tailscaleServeManager{
		runner:         runner,
		probeTCP:       probeTCP,
		httpClient:     httpClient,
		servePort:      servePort,
		mountPath:      mountPath,
		localPort:      opts.LocalPort,
		repairInterval: repairInterval,
		enabled:        true,
		opSem:          make(chan struct{}, 1),
	}
}

func (m *tailscaleServeManager) StatusSnapshot() *app.DoctorTailscaleServeStatus {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return &app.DoctorTailscaleServeStatus{
		Enabled:       m.enabled,
		Status:        string(m.status),
		PublicURL:     m.publicURL,
		ServePort:     m.servePort,
		RouteHolder:   string(m.routeHolder),
		LastCheckAt:   m.lastCheckAt,
		LastHealthyAt: m.lastHealthyAt,
		LastError:     m.lastErr,
		LastErrorCode: string(m.lastErrCode),
	}
}

func (m *tailscaleServeManager) recordRouteHealthy(dnsName string, status TailscaleHealthStatus) string {
	publicURL := formatTailscalePublicURL(dnsName, m.servePort)
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.dnsName = dnsName
	m.publicURL = publicURL
	m.routeHolder = TailscaleRouteHolderOurs
	m.setHealthyLocked(status)
	return publicURL
}

func (m *tailscaleServeManager) recordDegraded(knownHolder TailscaleRouteHolder, err error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if knownHolder != "" {
		m.routeHolder = knownHolder
	}
	m.setDegradedLocked(err)
}

func (m *tailscaleServeManager) recordProbe(probedURL string, err error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.publicURL != probedURL {
		return
	}
	if err != nil {
		m.setDegradedLocked(err)
		return
	}
	m.setHealthyLocked(TailscaleHealthHealthy)
}

func (m *tailscaleServeManager) setDegradedLocked(err error) {
	m.lastCheckAt = time.Now().UTC()
	m.status = TailscaleHealthDegraded
	if err == nil {
		m.lastErr = ""
		m.lastErrCode = ""
		return
	}
	m.lastErr = err.Error()
	var diagErr *TailscaleDiagnosticError
	if errors.As(err, &diagErr) {
		m.lastErrCode = diagErr.Code
	} else {
		m.lastErrCode = ""
	}
}

func (m *tailscaleServeManager) setHealthyLocked(status TailscaleHealthStatus) {
	now := time.Now().UTC()
	m.lastCheckAt = now
	m.lastHealthyAt = now
	m.status = status
	m.lastErr = ""
	m.lastErrCode = ""
}

func (m *tailscaleServeManager) acquireOp(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case m.opSem <- struct{}{}:
		return nil
	}
}

func (m *tailscaleServeManager) releaseOp() {
	<-m.opSem
}

func (m *tailscaleServeManager) readVerifiedStatus(ctx context.Context) (TailscaleStatus, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleCommandTimeout)
	defer cancel()
	stdout, stderr, err := m.runner(cmdCtx, "status", "--json")
	if err != nil {
		return TailscaleStatus{}, classifyTailscaleCLIError(err, stderr)
	}
	st, err := parseTailscaleStatus(stdout)
	if err != nil {
		return TailscaleStatus{}, err
	}
	if err := verifyTailscaleStatus(st); err != nil {
		return TailscaleStatus{}, err
	}
	return st, nil
}

func (m *tailscaleServeManager) readHolder(ctx context.Context, dnsName string) (TailscaleRouteHolder, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleCommandTimeout)
	defer cancel()
	stdout, stderr, err := m.runner(cmdCtx, "serve", "status", "--json")
	if err != nil {
		return "", classifyTailscaleCLIError(err, stderr)
	}
	return classifyTailscaleServeHolder(ctx, stdout, dnsName, m.servePort, m.mountPath, m.localPort, m.probeTCP)
}

func (m *tailscaleServeManager) applyRoute(ctx context.Context) error {
	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleCommandTimeout)
	defer cancel()
	target := fmt.Sprintf("http://127.0.0.1:%d", m.localPort)
	_, stderr, err := m.runner(
		cmdCtx,
		"serve",
		"--bg",
		fmt.Sprintf("--https=%d", m.servePort),
		"--set-path="+m.mountPath,
		target,
	)
	if err != nil {
		return classifyTailscaleCLIError(err, stderr)
	}
	return nil
}

func (m *tailscaleServeManager) disableRoute(ctx context.Context) error {
	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleCommandTimeout)
	defer cancel()
	_, stderr, err := m.runner(
		cmdCtx,
		"serve",
		fmt.Sprintf("--https=%d", m.servePort),
		"--set-path="+m.mountPath,
		"off",
	)
	if err != nil {
		return classifyTailscaleCLIError(err, stderr)
	}
	return nil
}

func portConflictError(message, hint string) *TailscaleDiagnosticError {
	return &TailscaleDiagnosticError{Code: TailscaleDiagPortConflict, Message: message, Hint: hint}
}

func (m *tailscaleServeManager) Enable(ctx context.Context) (string, error) {
	if err := m.acquireOp(ctx); err != nil {
		return "", err
	}
	defer m.releaseOp()

	st, err := m.readVerifiedStatus(ctx)
	if err != nil {
		m.recordDegraded("", err)
		return "", err
	}
	holder, err := m.readHolder(ctx, st.DNSName)
	if err != nil {
		m.recordDegraded("", err)
		return "", err
	}
	switch holder {
	case TailscaleRouteHolderOther:
		conflictErr := portConflictError(fmt.Sprintf("Tailscale Serve HTTPS port %d is already in use by another live service", m.servePort), "Retry with --tailscale-serve-port <port> or free the existing route")
		m.recordDegraded(holder, conflictErr)
		return "", conflictErr
	case TailscaleRouteHolderNone, TailscaleRouteHolderDead:
		if err := m.applyRoute(ctx); err != nil {
			m.recordDegraded(holder, err)
			return "", err
		}
	case TailscaleRouteHolderOurs:
	}
	return m.recordRouteHealthy(st.DNSName, TailscaleHealthHealthy), nil
}

func (m *tailscaleServeManager) ProbeHTTPS(
	ctx context.Context,
	localToken string,
	expectedEnvID domain.EnvironmentID,
	allowedOrigins []string,
) error {
	m.stateMu.Lock()
	publicURL := m.publicURL
	m.stateMu.Unlock()
	if publicURL == "" {
		probeErr := &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: "published Tailscale HTTPS URL is not initialized",
			Hint:    "Restart xocode with --tailscale-serve enabled",
		}
		m.recordDegraded("", probeErr)
		return probeErr
	}
	probeURL := fmt.Sprintf("%s/v%d/%s", strings.TrimSuffix(publicURL, "/"), rpc.Version, string(rpc.PeerInfo))
	var lastErr error
	for attempt := 0; attempt < tailscaleHTTPSProbeAttempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(tailscaleHTTPSProbeRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				timeoutErr := &TailscaleDiagnosticError{
					Code:     TailscaleDiagTimeout,
					Category: TailscaleProbeCategoryTimeout,
					Message:  "Tailscale HTTPS reachability probe timed out",
					Hint:     "Verify this device is connected to your tailnet and retry",
				}
				m.recordProbe(publicURL, timeoutErr)
				return timeoutErr
			case <-timer.C:
			}
		}
		if err := m.probeHTTPSOnce(ctx, probeURL, localToken, expectedEnvID, allowedOrigins); err == nil {
			m.recordProbe(publicURL, nil)
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: "published Tailscale HTTPS endpoint failed reachability verification",
			Hint:    "Run 'tailscale status' and 'tailscale serve status' to verify the HTTPS route",
		}
	}
	m.recordProbe(publicURL, lastErr)
	return lastErr
}

func (m *tailscaleServeManager) probeHTTPSOnce(
	ctx context.Context,
	probeURL string,
	localToken string,
	expectedEnvID domain.EnvironmentID,
	allowedOrigins []string,
) error {
	reqCtx, cancel := context.WithTimeout(ctx, tailscaleHTTPSProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, probeURL, strings.NewReader("{}"))
	if err != nil {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: "failed to construct Tailscale HTTPS probe request",
		}
	}
	req.Header.Set("Authorization", "Bearer "+localToken)
	req.Header.Set("Content-Type", "application/json")
	if len(allowedOrigins) > 0 {
		req.Header.Set("Origin", strings.TrimSpace(allowedOrigins[0]))
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return classifyHTTPSProbeError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: fmt.Sprintf("published Tailscale HTTPS endpoint returned unexpected HTTP status %d", resp.StatusCode),
			Hint:    "Check 'tailscale serve status' to confirm the route points to this xocode server",
		}
	}
	var out rpc.Response[app.PeerInfo]
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: "published Tailscale HTTPS endpoint returned invalid identity payload",
			Hint:    "Verify no other service is handling the configured Tailscale Serve HTTPS port",
		}
	}
	if out.Error != "" || out.Value.EnvironmentID == "" || out.Value.EnvironmentID != expectedEnvID {
		return &TailscaleDiagnosticError{
			Code:    TailscaleDiagProbeFailed,
			Message: "published Tailscale HTTPS endpoint did not match this xocode daemon identity",
			Hint:    "Check for another xocode instance or proxy using the same Tailscale Serve port",
		}
	}
	return nil
}

func (m *tailscaleServeManager) RunRepairLoop(ctx context.Context) {
	ticker := time.NewTicker(m.repairInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.repairOnce(ctx)
		}
	}
}

func (m *tailscaleServeManager) repairOnce(ctx context.Context) {
	if err := m.acquireOp(ctx); err != nil {
		return
	}
	defer m.releaseOp()

	st, err := m.readVerifiedStatus(ctx)
	if err != nil {
		m.recordDegraded("", err)
		log.Printf("tailscale serve repair skipped: %v", err)
		return
	}
	holder, err := m.readHolder(ctx, st.DNSName)
	if err != nil {
		m.recordDegraded("", err)
		log.Printf("tailscale serve repair status check failed: %v", err)
		return
	}
	switch holder {
	case TailscaleRouteHolderOurs:
		m.recordRouteHealthy(st.DNSName, TailscaleHealthHealthy)
		return
	case TailscaleRouteHolderOther:
		conflictErr := portConflictError(fmt.Sprintf("HTTPS port %d is now owned by another live service", m.servePort), "Restart xocode with --tailscale-serve-port <port> or free the conflicting route")
		m.recordDegraded(holder, conflictErr)
		log.Printf("tailscale serve repair skipped: %v", conflictErr)
		return
	case TailscaleRouteHolderNone, TailscaleRouteHolderDead:
		if err := m.applyRoute(ctx); err != nil {
			m.recordDegraded(holder, err)
			log.Printf("tailscale serve repair failed: %v", err)
			return
		}
		m.recordRouteHealthy(st.DNSName, TailscaleHealthRepaired)
		log.Printf("tailscale serve repaired HTTPS route on port %d", m.servePort)
	}
}

func (m *tailscaleServeManager) Teardown(ctx context.Context) error {
	if err := m.acquireOp(ctx); err != nil {
		return err
	}
	defer m.releaseOp()

	m.stateMu.Lock()
	dnsName := m.dnsName
	m.stateMu.Unlock()
	if dnsName == "" {
		return nil
	}
	holder, err := m.readHolder(ctx, dnsName)
	if err != nil {
		return err
	}
	if holder != TailscaleRouteHolderOurs {
		return nil
	}
	return m.disableRoute(ctx)
}
