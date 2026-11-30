package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

type AuthMethod string

const (
	AuthMethodOAuthPersonal AuthMethod = "oauth-personal"
	AuthMethodOAuthBusiness AuthMethod = "oauth-business"
	AuthMethodGeminiAPIKey  AuthMethod = "gemini-api-key"
	AuthMethodAgentPlatform AuthMethod = "agent-platform"
)

type AuthConfig struct {
	AuthMethod  AuthMethod
	APIKey      string
	GCPProject  string
	GCPLocation string
}

type AuthURLKind string

const (
	AuthURLKindLoopback AuthURLKind = "loopback"
	AuthURLKindCode     AuthURLKind = "code"
)

type AuthorizationURL struct {
	AuthorizationURL string
	RedirectURI      string
	State            string
}

const (
	codeRedirectURI         = "https://antigravity.google/oauth-callback"
	maxAuthorizationURLLen  = 16_384
	nativeCLINoBrowserError = "No browser is available here"
	callbackForwardTimeout  = 10 * time.Second
)

var (
	loopbackRedirectPattern = regexp.MustCompile(`^http://127\.0\.0\.1:[1-9][0-9]{0,4}/$`)
	loginCodePattern        = regexp.MustCompile(`^[\w./~-]+$`)
	whitespacePattern       = regexp.MustCompile(`\s`)
)

func normalizeAuthConfig(cfg AuthConfig) AuthConfig {
	method := AuthMethod(strings.TrimSpace(string(cfg.AuthMethod)))
	switch method {
	case AuthMethodOAuthPersonal, AuthMethodOAuthBusiness, AuthMethodGeminiAPIKey, AuthMethodAgentPlatform:
	default:
		method = AuthMethodOAuthPersonal
	}
	return AuthConfig{
		AuthMethod:  method,
		APIKey:      cfg.APIKey,
		GCPProject:  strings.TrimSpace(cfg.GCPProject),
		GCPLocation: strings.TrimSpace(cfg.GCPLocation),
	}
}

func AuthUsesBrowser(method AuthMethod) bool {
	return method == AuthMethodOAuthPersonal || method == AuthMethodOAuthBusiness
}

func AuthLabel(method AuthMethod) string {
	switch method {
	case AuthMethodOAuthBusiness:
		return "Gemini Enterprise"
	case AuthMethodGeminiAPIKey:
		return "Gemini API key"
	case AuthMethodAgentPlatform:
		return "Agent Platform"
	default:
		return "Google account"
	}
}

func AuthConfigIssue(cfg AuthConfig) string {
	cfg = normalizeAuthConfig(cfg)
	switch cfg.AuthMethod {
	case AuthMethodOAuthPersonal:
		return ""
	case AuthMethodOAuthBusiness:
		if cfg.GCPProject != "" && cfg.GCPLocation != "" {
			return ""
		}
		return "Gemini Enterprise needs a GCP project and location in the Antigravity provider settings."
	case AuthMethodGeminiAPIKey:
		if cfg.APIKey != "" {
			return ""
		}
		return "Enter a Gemini API key in the Antigravity provider settings."
	case AuthMethodAgentPlatform:
		if cfg.APIKey != "" || (cfg.GCPProject != "" && cfg.GCPLocation != "") {
			return ""
		}
		return "Agent Platform needs an API key, or a GCP project and location, in the Antigravity provider settings."
	default:
		return ""
	}
}

func IsSignInRequiredError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == acp.ErrCodeAuthRequired {
			return true
		}
		if rpcErr.Code == acp.ErrCodeInternalError && strings.HasPrefix(rpcErr.Message, nativeCLINoBrowserError) {
			return true
		}
	}
	return strings.Contains(err.Error(), SignInRequiredMessage)
}

func ParseAuthorizationURL(rawURL string, kind AuthURLKind) (AuthorizationURL, error) {
	if kind == "" {
		kind = AuthURLKindLoopback
	}
	invalid := errors.New("Antigravity returned an invalid Google sign-in URL.")
	if len(rawURL) > maxAuthorizationURLLen || whitespacePattern.MatchString(rawURL) {
		return AuthorizationURL{}, invalid
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return AuthorizationURL{}, invalid
	}
	expectedPath := "/o/oauth2/v2/auth"
	if kind == AuthURLKindCode {
		expectedPath = "/o/oauth2/auth"
	}
	if parsed.Scheme != "https" ||
		parsed.Host != "accounts.google.com" ||
		parsed.Path != expectedPath ||
		parsed.User != nil ||
		parsed.Fragment != "" {
		return AuthorizationURL{}, invalid
	}
	query := parsed.Query()
	states := query["state"]
	redirects := query["redirect_uri"]
	respTypes := query["response_type"]
	if len(states) != 1 || len(redirects) != 1 || len(respTypes) != 1 || respTypes[0] != "code" {
		return AuthorizationURL{}, invalid
	}
	state := states[0]
	redirectURI := redirects[0]
	if state == "" || len(state) > 512 || whitespacePattern.MatchString(state) {
		return AuthorizationURL{}, invalid
	}

	if kind == AuthURLKindCode {
		if redirectURI != codeRedirectURI {
			return AuthorizationURL{}, invalid
		}
		return AuthorizationURL{
			AuthorizationURL: rawURL,
			RedirectURI:      redirectURI,
			State:            state,
		}, nil
	}

	if !loopbackRedirectPattern.MatchString(redirectURI) {
		return AuthorizationURL{}, invalid
	}
	redirParsed, err := url.Parse(redirectURI)
	if err != nil {
		return AuthorizationURL{}, invalid
	}
	port, err := strconv.Atoi(redirParsed.Port())
	if err != nil || port < 1024 || port > 65535 {
		return AuthorizationURL{}, invalid
	}
	return AuthorizationURL{
		AuthorizationURL: rawURL,
		RedirectURI:      redirectURI,
		State:            state,
	}, nil
}

func LoginResponse(pending AuthorizationURL, response string) (string, bool) {
	value := strings.TrimSpace(response)
	if len(value) >= 1 && len(value) <= 2048 && loginCodePattern.MatchString(value) {
		return value, true
	}
	if len(value) > maxAuthorizationURLLen || whitespacePattern.MatchString(value) {
		return "", false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", false
	}
	originPath := parsed.Scheme + "://" + parsed.Host + parsed.Path
	if originPath != pending.RedirectURI || parsed.User != nil {
		return "", false
	}
	query := parsed.Query()
	states := query["state"]
	codes := query["code"]
	if len(states) != 1 || states[0] != pending.State || len(codes) != 1 || codes[0] == "" {
		return "", false
	}
	return value, true
}

func ValidateCallbackURL(pending AuthorizationURL, callbackURL string) (*url.URL, error) {
	if len(callbackURL) > maxAuthorizationURLLen {
		return nil, errors.New("The sign-in response URL is too long.")
	}
	callback, err := url.Parse(callbackURL)
	if err != nil || callback.Scheme == "" || callback.Host == "" {
		return nil, errors.New("Paste the complete redirect URL from the Google sign-in page.")
	}
	expected, err := url.Parse(pending.RedirectURI)
	if err != nil {
		return nil, errors.New("This redirect URL does not belong to the current sign-in.")
	}
	if callback.Scheme != "http" ||
		callback.Hostname() != "127.0.0.1" ||
		callback.Host != expected.Host ||
		callback.Path != expected.Path ||
		callback.User != nil ||
		callback.Fragment != "" {
		return nil, errors.New("This redirect URL does not belong to the current sign-in.")
	}
	query := callback.Query()
	states := query["state"]
	if len(states) != 1 || states[0] != pending.State {
		return nil, errors.New("This redirect URL does not belong to the current sign-in.")
	}
	codes := query["code"]
	errParams := query["error"]
	validCode := len(codes) == 1 && codes[0] != "" && len(errParams) == 0
	validErr := len(errParams) == 1 && errParams[0] != "" && len(codes) == 0
	if !validCode && !validErr {
		return nil, errors.New("The redirect URL must contain one Google sign-in response.")
	}
	issuers := query["iss"]
	if len(issuers) > 1 || (len(issuers) == 1 && issuers[0] != "https://accounts.google.com") {
		return nil, errors.New("The redirect URL is not a Google sign-in response.")
	}
	return callback, nil
}

func ForwardCallback(ctx context.Context, callback *url.URL) error {
	fwdCtx, cancel := context.WithTimeout(ctx, callbackForwardTimeout)
	defer cancel()

	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(fwdCtx, http.MethodGet, callback.String(), nil)
	if err != nil {
		return errors.New("Could not deliver the sign-in response. Start sign-in again.")
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(fwdCtx.Err(), context.DeadlineExceeded) {
			return errors.New("The sign-in response timed out. Start sign-in again.")
		}
		return errors.New("Could not deliver the sign-in response. Start sign-in again.")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("Could not deliver the sign-in response. Start sign-in again.")
	}
	return nil
}

type CodeLoginInput struct {
	ExecutablePath     string
	Profile            Profile
	Cwd                string
	BaseEnv            map[string]string
	Auth               AuthConfig
	OnAuthorizationURL func(AuthorizationURL)
}

type CodeLoginHandle struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	waitCh  chan error
	once    sync.Once
	pending AuthorizationURL
	mu      sync.Mutex
	hasURL  bool
}

func StartCodeLogin(ctx context.Context, input CodeLoginInput) (*CodeLoginHandle, error) {
	auth := normalizeAuthConfig(input.Auth)
	if auth.AuthMethod != AuthMethodOAuthPersonal {
		return nil, errors.New("code login is only used for oauth-personal authentication")
	}
	cwd := input.Cwd
	var tempDir string
	if cwd == "" {
		dir, err := os.MkdirTemp("", "t3-antigravity-login-*")
		if err != nil {
			return nil, fmt.Errorf("Could not create an Antigravity setup workspace: %w", err)
		}
		cwd = dir
		tempDir = dir
	}

	spawn := BuildSpawnSpec(input.ExecutablePath, input.Profile, cwd, input.BaseEnv, auth)
	env := make(map[string]string, len(spawn.Env))
	for k, v := range spawn.Env {
		upper := strings.ToUpper(k)
		if upper == "DISPLAY" || upper == "WAYLAND_DISPLAY" {
			continue
		}
		env[k] = v
	}

	args := append(append([]string(nil), spawn.Args...), "--login")
	cmd := exec.CommandContext(ctx, spawn.Command, args...)
	cmd.Dir = cwd
	cmd.Env = mapToEnvSlice(env)
	provider.IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("Could not start Antigravity sign-in: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("Could not start Antigravity sign-in: %w", err)
	}
	cmd.Stderr = io.Discard

	waitFn, err := provider.StartTerminatedWithParent(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("Could not start Antigravity sign-in: %w", err)
	}

	handle := &CodeLoginHandle{
		cmd:    cmd,
		stdin:  stdin,
		waitCh: make(chan error, 1),
	}

	go func() {
		defer func() {
			if tempDir != "" {
				_ = os.RemoveAll(tempDir)
			}
		}()
		var urlErr error
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "https://accounts.google.com/") {
				continue
			}
			parsed, err := ParseAuthorizationURL(line, AuthURLKindCode)
			if err != nil {
				urlErr = errors.New("Antigravity returned an invalid Google sign-in link.")
				break
			}
			handle.mu.Lock()
			handle.pending = parsed
			handle.hasURL = true
			handle.mu.Unlock()
			if input.OnAuthorizationURL != nil {
				input.OnAuthorizationURL(parsed)
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
		waitErr := waitFn()
		if urlErr != nil {
			handle.waitCh <- urlErr
			return
		}
		if waitErr != nil {
			handle.waitCh <- errors.New("Antigravity could not finish Google sign-in. Start sign-in again.")
			return
		}
		handle.waitCh <- nil
	}()

	return handle, nil
}

func (h *CodeLoginHandle) Submit(response string) error {
	h.mu.Lock()
	pending := h.pending
	hasURL := h.hasURL
	h.mu.Unlock()
	if !hasURL {
		return errors.New("Wait for the Google sign-in link before you send a code.")
	}
	valid, ok := LoginResponse(pending, response)
	if !ok {
		return errors.New("Paste the code from the Antigravity page, or that page's full URL.")
	}
	var writeErr error
	h.once.Do(func() {
		_, writeErr = io.WriteString(h.stdin, valid+"\n")
		_ = h.stdin.Close()
	})
	return writeErr
}

func (h *CodeLoginHandle) Wait(ctx context.Context) error {
	select {
	case err := <-h.waitCh:
		return err
	case <-ctx.Done():
		_ = h.Close()
		return ctx.Err()
	}
}

func (h *CodeLoginHandle) Close() error {
	_ = h.stdin.Close()
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	return nil
}

type LogoutInput struct {
	ExecutablePath string
	Profile        Profile
	Cwd            string
	BaseEnv        map[string]string
	Auth           AuthConfig
	ClientInfo     acp.Implementation
}

func Logout(ctx context.Context, input LogoutInput) error {
	cwd := input.Cwd
	var tempDir string
	if cwd == "" {
		dir, err := os.MkdirTemp("", "t3-antigravity-logout-*")
		if err != nil {
			return fmt.Errorf("create Antigravity logout workspace: %w", err)
		}
		cwd = dir
		tempDir = dir
		defer func() { _ = os.RemoveAll(tempDir) }()
	}

	spawn := BuildSpawnSpec(input.ExecutablePath, input.Profile, cwd, input.BaseEnv, input.Auth)
	tr, err := acp.SpawnTransport(ctx, spawn)
	if err != nil {
		return fmt.Errorf("start Antigravity for sign-out: %w", err)
	}
	defer func() { _ = tr.Close() }()
	tr.Start()

	info := input.ClientInfo
	if info.Name == "" {
		info = defaultClientInfo()
	}
	req := acp.ToNegotiatingInitializeRequest(info, &acp.ClientCapabilities{
		FS:       &acp.ClientFSCapabilities{ReadTextFile: false, WriteTextFile: false},
		Terminal: false,
	}, nil)

	var rawInit json.RawMessage
	if err := tr.Call(ctx, acp.MethodInitialize, req, &rawInit); err != nil {
		return fmt.Errorf("Antigravity sign-out initialize failed: %w", err)
	}
	if !RawInitializeSupportsLogout(rawInit) {
		return &provider.AdapterError{
			Driver:  domain.DriverAntigravity,
			Code:    "logout_unsupported",
			Class:   domain.FailureClassValidationError,
			Message: "This Antigravity version does not support sign-out. Update the provider.",
			Err:     provider.ErrUnsupported,
		}
	}
	if err := tr.Call(ctx, acp.MethodLogoutV1, map[string]any{}, nil); err != nil {
		return fmt.Errorf("Antigravity sign-out failed: %w", err)
	}
	return nil
}

type StderrAuthObserver struct {
	mu          sync.Mutex
	pending     string
	onAuthURL   func(AuthorizationURL)
	onSignInReq func()
}

func NewStderrAuthObserver(onAuthURL func(AuthorizationURL), onSignInReq func()) *StderrAuthObserver {
	return &StderrAuthObserver{
		onAuthURL:   onAuthURL,
		onSignInReq: onSignInReq,
	}
}

func (o *StderrAuthObserver) Feed(chunk string) {
	maxLineLen := max(len(AuthBrowserMarker), len(AuthStdoutPrefix)) + maxAuthorizationURLLen + 2
	o.mu.Lock()
	combined := o.pending + chunk
	lines := strings.Split(combined, "\n")
	o.pending = lines[len(lines)-1]
	if len(o.pending) > maxLineLen {
		o.pending = ""
	}
	lines = lines[:len(lines)-1]
	o.mu.Unlock()

	for _, line := range lines {
		msg := strings.TrimSuffix(line, "\r")
		if len(msg) > maxLineLen {
			continue
		}
		var rawURL string
		switch {
		case strings.HasPrefix(msg, AuthStdoutPrefix):
			rawURL = msg[len(AuthStdoutPrefix):]
		case strings.HasPrefix(msg, AuthBrowserMarker):
			var decoded string
			if err := json.Unmarshal([]byte(msg[len(AuthBrowserMarker):]), &decoded); err != nil {
				continue
			}
			rawURL = decoded
		default:
			continue
		}
		parsed, err := ParseAuthorizationURL(rawURL, AuthURLKindLoopback)
		if err != nil {
			continue
		}
		if o.onAuthURL != nil {
			o.onAuthURL(parsed)
		} else if o.onSignInReq != nil {
			o.onSignInReq()
		}
	}
}
