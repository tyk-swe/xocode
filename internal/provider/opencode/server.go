package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Generation string

const (
	GenerationV1 Generation = "v1"
	GenerationV2 Generation = "v2"
)

const (
	openCodeUsername     = "opencode"
	versionProbeTimeout  = 10 * time.Second
	serverProbeTimeout   = 5 * time.Second
	serverStartTimeout   = 30 * time.Second
	serverStopGrace      = 2 * time.Second
	sqliteBusyMaxRetries = 3
	sqliteBusyRetryDelay = 250 * time.Millisecond
)

var (
	semverRe          = regexp.MustCompile(`(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)`)
	serverListeningRe = regexp.MustCompile(`(?i)server listening on\s+(https?://\S+)`)
	sqliteBusyRe      = regexp.MustCompile(`(?i)SQLITE_BUSY|database is locked`)
)

type ProbedVersion struct {
	Generation Generation
	Version    string
}

func ClassifyVersion(raw string) (ProbedVersion, bool) {
	m := semverRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 2 {
		return ProbedVersion{}, false
	}
	ver := m[1]
	majorStr, _, ok := strings.Cut(ver, ".")
	if !ok {
		return ProbedVersion{}, false
	}
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return ProbedVersion{}, false
	}
	gen := GenerationV1
	if major >= 2 {
		gen = GenerationV2
	}
	return ProbedVersion{Generation: gen, Version: ver}, true
}

func BasicAuthHeader(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(openCodeUsername+":"+password))
}

func generateRandomPassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate opencode server password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func ProbeBinaryVersion(ctx context.Context, binary string, extraEnv []string) (ProbedVersion, error) {
	if strings.TrimSpace(binary) == "" {
		binary = "opencode"
	}
	probeCtx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, binary, "--version")
	cmd.Env = mergeProcessEnv(os.Environ(), extraEnv)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return ProbedVersion{}, fmt.Errorf("OpenCode CLI version probe timed out after %ds", int(versionProbeTimeout/time.Second))
		}
		return ProbedVersion{}, fmt.Errorf("run %s --version: %w", binary, err)
	}
	probed, ok := ClassifyVersion(string(out))
	if !ok {
		return ProbedVersion{}, errors.New("unable to determine OpenCode version from `opencode --version` output")
	}
	return probed, nil
}

func ProbeServerURL(ctx context.Context, httpClient *http.Client, serverURL, password string) (ProbedVersion, error) {
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ProbedVersion{}, errors.New("the OpenCode server URL is not a valid http:// or https:// URL")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: serverProbeTimeout}
	}
	probeCtx, cancel := context.WithTimeout(ctx, serverProbeTimeout)
	defer cancel()

	base := strings.TrimRight(parsed.String(), "/")
	paths := []string{"/api/info", "/global/health"}
	for _, p := range paths {
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+p, nil)
		if err != nil {
			return ProbedVersion{}, errors.New("could not reach the OpenCode server")
		}
		if password != "" {
			req.Header.Set("Authorization", BasicAuthHeader(password))
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
				return ProbedVersion{}, errors.New("timed out while checking the OpenCode server version")
			}
			return ProbedVersion{}, errors.New("couldn't reach the OpenCode server")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return ProbedVersion{}, errors.New("401 Unauthorized: the OpenCode server rejected the password")
		}
		ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		if resp.StatusCode != http.StatusOK || ct != "application/json" {
			continue
		}
		if p == "/api/info" {
			var info struct {
				Version string `json:"version"`
				PID     *int   `json:"pid"`
			}
			if json.Unmarshal(body, &info) == nil && info.Version != "" && info.PID != nil {
				if probed, ok := ClassifyVersion(info.Version); ok {
					return probed, nil
				}
			}
		} else {
			var health struct {
				Healthy bool   `json:"healthy"`
				Version string `json:"version"`
			}
			if json.Unmarshal(body, &health) == nil && health.Healthy && health.Version != "" {
				if probed, ok := ClassifyVersion(health.Version); ok {
					return probed, nil
				}
			}
		}
	}
	return ProbedVersion{}, errors.New("the server did not identify itself as OpenCode")
}

func ResolveCompat(probed ProbedVersion) provider.CompatibilityAdvisory {
	if adv := provider.ResolveCompatibility(domain.DriverOpenCode, probed.Version); adv != nil {
		return *adv
	}
	return provider.CompatibilityAdvisory{Status: provider.CompatibilityUnknown}
}

func BuildServerEnv(base []string, extra []string, gen Generation, password string) []string {
	merged := mergeProcessEnv(base, extra)
	out := make([]string, 0, len(merged)+2)
	hasConfigContent := false
	for _, kv := range merged {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if gen == GenerationV2 {
			if upper == "OPENCODE_SERVER_PASSWORD" || upper == "OPENCODE_PASSWORD" {
				continue
			}
		} else {
			if upper == "OPENCODE_SERVER_PASSWORD" {
				continue
			}
			if upper == "OPENCODE_CONFIG_CONTENT" {
				hasConfigContent = true
			}
		}
		out = append(out, kv)
	}
	if gen == GenerationV2 {
		out = append(out, "OPENCODE_PASSWORD="+password)
	} else {
		out = append(out, "OPENCODE_SERVER_PASSWORD="+password)
		if !hasConfigContent {
			out = append(out, "OPENCODE_CONFIG_CONTENT={}")
		}
	}
	return out
}

func mergeProcessEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return append([]string(nil), base...)
	}
	index := make(map[string]int, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		index[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range extra {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if idx, exists := index[k]; exists {
			out[idx] = kv
		} else {
			index[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate loopback port: %w", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok || addr.Port <= 0 {
		return 0, errors.New("allocate loopback port: unexpected address")
	}
	return addr.Port, nil
}

type ManagedServer struct {
	URL        string
	Password   string
	Generation Generation
	Version    string
	External   bool

	cmd      *exec.Cmd
	exitCh   chan struct{}
	exitErr  error
	stopOnce sync.Once
}

func (s *ManagedServer) IsAlive() bool {
	if s == nil {
		return false
	}
	if s.External {
		return true
	}
	select {
	case <-s.exitCh:
		return false
	default:
		return true
	}
}

func (s *ManagedServer) Done() <-chan struct{} {
	if s == nil || s.exitCh == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.exitCh
}

func (s *ManagedServer) Stop() error {
	if s == nil || s.External || s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		pid := s.cmd.Process.Pid
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
		}
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-s.exitCh:
			return
		case <-time.After(serverStopGrace):
		}
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = s.cmd.Process.Kill()
		<-s.exitCh
	})
	return nil
}

func StartManagedServer(
	ctx context.Context,
	httpClient *http.Client,
	binary string,
	cwd string,
	extraArgs []string,
	extraEnv []string,
	gen Generation,
	configuredPassword string,
) (*ManagedServer, error) {
	if strings.TrimSpace(binary) == "" {
		binary = "opencode"
	}
	password := configuredPassword
	if password == "" {
		var err error
		password, err = generateRandomPassword()
		if err != nil {
			return nil, err
		}
	}

	var lastErr error
	for attempt := 0; attempt < sqliteBusyMaxRetries; attempt++ {
		srv, retryable, err := startManagedServerOnce(ctx, httpClient, binary, cwd, extraArgs, extraEnv, gen, password)
		if err == nil {
			return srv, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sqliteBusyRetryDelay):
		}
	}
	return nil, lastErr
}

func startManagedServerOnce(
	ctx context.Context,
	httpClient *http.Client,
	binary string,
	cwd string,
	extraArgs []string,
	extraEnv []string,
	gen Generation,
	password string,
) (*ManagedServer, bool, error) {
	port, err := allocateLoopbackPort()
	if err != nil {
		return nil, false, err
	}
	args := make([]string, 0, len(extraArgs)+3)
	args = append(args, extraArgs...)
	args = append(args, "serve", "--hostname=127.0.0.1", fmt.Sprintf("--port=%d", port))

	cmd := exec.Command(binary, args...)
	if strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
	}
	cmd.Env = BuildServerEnv(os.Environ(), extraEnv, gen, password)
	provider.IsolateProcessGroup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, fmt.Errorf("opencode stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, false, fmt.Errorf("opencode stderr pipe: %w", err)
	}
	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		return nil, false, fmt.Errorf("spawn opencode server: %w", err)
	}

	srv := &ManagedServer{
		Password:   password,
		Generation: gen,
		cmd:        cmd,
		exitCh:     make(chan struct{}),
	}

	var stderrBuf bytes.Buffer
	var stderrMu sync.Mutex
	urlCh := make(chan string, 1)

	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if m := serverListeningRe.FindStringSubmatch(line); len(m) >= 2 {
				select {
				case urlCh <- strings.TrimRight(m[1], "/"):
				default:
				}
			}
		}
	}()

	go func() {
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			stderrMu.Lock()
			if stderrBuf.Len() < 8192 {
				stderrBuf.WriteString(line)
				stderrBuf.WriteByte('\n')
			}
			stderrMu.Unlock()
			if m := serverListeningRe.FindStringSubmatch(line); len(m) >= 2 {
				select {
				case urlCh <- strings.TrimRight(m[1], "/"):
				default:
				}
			}
		}
	}()

	go func() {
		srv.exitErr = waitFn()
		close(srv.exitCh)
	}()

	startTimer := time.NewTimer(serverStartTimeout)
	defer startTimer.Stop()

	var serverURL string
	select {
	case serverURL = <-urlCh:
	case <-srv.exitCh:
		stderrMu.Lock()
		errText := strings.TrimSpace(stderrBuf.String())
		stderrMu.Unlock()
		retryable := sqliteBusyRe.MatchString(errText)
		return nil, retryable, fmt.Errorf("opencode server exited before startup completed: %w (%s)", srv.exitErr, errText)
	case <-startTimer.C:
		_ = srv.Stop()
		return nil, false, fmt.Errorf("timed out waiting for opencode server start after %s", serverStartTimeout)
	case <-ctx.Done():
		_ = srv.Stop()
		return nil, false, ctx.Err()
	}

	probed, err := ProbeServerURL(ctx, httpClient, serverURL, password)
	if err != nil {
		_ = srv.Stop()
		return nil, false, err
	}
	srv.URL = serverURL
	srv.Generation = probed.Generation
	srv.Version = probed.Version
	return srv, false, nil
}
