package acpregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	MaxAuthMethods        = 32
	MaxProbeIDLength      = 128
	MaxProbeNameLength    = 160
	MaxProbeDescLength    = 1024
	MaxCommandLineLength  = 2048
	MaxErrorMessageLength = 500
	AuthDiscoveryTimeout  = 30 * time.Second
	AuthLogoutTimeout     = 60 * time.Second
)

type AuthMethodType string

const (
	AuthMethodAgent    AuthMethodType = "agent"
	AuthMethodEnvVar   AuthMethodType = "env_var"
	AuthMethodTerminal AuthMethodType = "terminal"
)

type ProbeAuthMethod struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Type        AuthMethodType    `json:"type"`
	Command     string            `json:"command,omitempty"`
	EnvVarNames []string          `json:"envVarNames,omitempty"`
	Link        string            `json:"link,omitempty"`
	Args        []string          `json:"-"`
	Env         map[string]string `json:"-"`
}

type URLAuthAction struct {
	ElicitationID string `json:"elicitationId"`
	URL           string `json:"url"`
	Message       string `json:"message"`
}

type AuthSpawnContext struct {
	Command string
	Args    []string
}

type TerminalLoginRequest struct {
	Command string
	Args    []string
	Cwd     string
	Env     map[string]string
}

type TerminalRunner func(ctx context.Context, req TerminalLoginRequest) error

type AuthFlowHandler struct {
	OnURLElicitation func(ctx context.Context, action URLAuthAction) (bool, error)
	RunTerminal      TerminalRunner
}

type SessionManagementCapabilities struct {
	CanList               bool `json:"canList"`
	CanLoad               bool `json:"canLoad"`
	CanResume             bool `json:"canResume"`
	CanLogout             bool `json:"canLogout"`
	CanDelete             bool `json:"canDelete"`
	CanConfigureProviders bool `json:"canConfigureProviders"`
}

type rawAuthMethod struct {
	ID          string           `json:"id,omitempty"`
	MethodID    string           `json:"methodId,omitempty"`
	Name        string           `json:"name"`
	Description *string          `json:"description,omitempty"`
	Type        string           `json:"type,omitempty"`
	Vars        []acp.AuthEnvVar `json:"vars,omitempty"`
	Link        string           `json:"link,omitempty"`
	Args        []string         `json:"args,omitempty"`
	Env         json.RawMessage  `json:"env,omitempty"`
}

func (m rawAuthMethod) effectiveID() string {
	if m.ID != "" {
		return m.ID
	}
	return m.MethodID
}

func (m rawAuthMethod) envMap() map[string]string {
	if len(m.Env) == 0 || string(m.Env) == "null" {
		return nil
	}
	var asMap map[string]string
	if err := json.Unmarshal(m.Env, &asMap); err == nil && len(asMap) > 0 {
		return asMap
	}
	var asList []acp.EnvVariable
	if err := json.Unmarshal(m.Env, &asList); err == nil && len(asList) > 0 {
		out := make(map[string]string, len(asList))
		for _, item := range asList {
			if item.Name != "" {
				out[item.Name] = item.Value
			}
		}
		return out
	}
	return nil
}

type initializedWireInfo struct {
	Parsed            *acp.InitializeResponse
	RawAuthMethods    []rawAuthMethod
	SessionManagement SessionManagementCapabilities
}

var shellSafeTokenRe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellDisplayToken(token string) string {
	if shellSafeTokenRe.MatchString(token) {
		return token
	}
	return "'" + strings.ReplaceAll(token, "'", `'\''`) + "'"
}

func formatTerminalAuthCommand(args []string, env map[string]string, spawn AuthSpawnContext) string {
	var parts []string
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, shellDisplayToken(env[k])))
		}
	}
	cmdTokens := make([]string, 0, 1+len(spawn.Args)+len(args))
	cmdTokens = append(cmdTokens, spawn.Command)
	cmdTokens = append(cmdTokens, spawn.Args...)
	cmdTokens = append(cmdTokens, args...)
	for _, tok := range cmdTokens {
		parts = append(parts, shellDisplayToken(tok))
	}
	joined := strings.Join(parts, " ")
	if len(joined) > MaxCommandLineLength {
		return ""
	}
	return joined
}

func NormalizeWebURL(raw string) string {
	if len(raw) == 0 || len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	return u.String()
}

func boundedText(value string, maxLen int) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen]
}

func boundedOpaque(value string, maxLen int) (string, bool) {
	if len(value) == 0 || value != strings.TrimSpace(value) || len(value) > maxLen {
		return "", false
	}
	return value, true
}

func NormalizeAuthMethods(methods []acp.AuthMethod, spawn *AuthSpawnContext) []ProbeAuthMethod {
	raw := make([]rawAuthMethod, 0, len(methods))
	for _, m := range methods {
		var envBytes json.RawMessage
		if len(m.Env) > 0 {
			envBytes, _ = json.Marshal(m.Env)
		}
		raw = append(raw, rawAuthMethod{
			ID:          m.ID,
			MethodID:    m.MethodID,
			Name:        m.Name,
			Description: m.Description,
			Type:        m.Type,
			Vars:        m.Vars,
			Link:        m.Link,
			Args:        m.Args,
			Env:         envBytes,
		})
	}
	return normalizeRawAuthMethods(raw, spawn)
}

func normalizeRawAuthMethods(methods []rawAuthMethod, spawn *AuthSpawnContext) []ProbeAuthMethod {
	out := make([]ProbeAuthMethod, 0, len(methods))
	for _, m := range methods {
		id, ok := boundedOpaque(m.effectiveID(), MaxProbeIDLength)
		if !ok {
			continue
		}
		typ := AuthMethodType(m.Type)
		if typ == "" {
			typ = AuthMethodAgent
		}
		switch typ {
		case AuthMethodAgent, AuthMethodEnvVar, AuthMethodTerminal:
		default:
			continue
		}

		name := boundedText(m.Name, MaxProbeNameLength)
		if name == "" {
			name = id
		}
		desc := ""
		if m.Description != nil {
			desc = boundedText(*m.Description, MaxProbeDescLength)
		}

		entry := ProbeAuthMethod{
			ID:          id,
			Name:        name,
			Description: desc,
			Type:        typ,
		}
		if typ == AuthMethodEnvVar {
			for _, v := range m.Vars {
				if vName, ok := boundedOpaque(v.Name, MaxProbeIDLength); ok {
					entry.EnvVarNames = append(entry.EnvVarNames, vName)
					if len(entry.EnvVarNames) == 16 {
						break
					}
				}
			}
			if link := NormalizeWebURL(m.Link); link != "" {
				entry.Link = link
			}
		}
		if typ == AuthMethodTerminal {
			entry.Args = append([]string(nil), m.Args...)
			entry.Env = m.envMap()
			if spawn != nil {
				entry.Command = formatTerminalAuthCommand(entry.Args, entry.Env, *spawn)
			}
		}

		out = append(out, entry)
		if len(out) == MaxAuthMethods {
			break
		}
	}
	return out
}

func initializeWire(
	ctx context.Context,
	transport *acp.Transport,
	clientInfo acp.Implementation,
	clientCaps *acp.ClientCapabilities,
) (*initializedWireInfo, error) {
	req := acp.ToNegotiatingInitializeRequest(clientInfo, clientCaps, nil)
	var raw json.RawMessage
	if err := transport.Call(ctx, acp.MethodInitialize, req, &raw); err != nil {
		return nil, err
	}
	parsed, err := acp.ParseInitializeResponse(normalizeInitializeAuthEnv(raw))
	if err != nil {
		return nil, err
	}
	var extra struct {
		AuthMethods       []rawAuthMethod `json:"authMethods,omitempty"`
		AgentCapabilities *struct {
			Auth *struct {
				Logout json.RawMessage `json:"logout,omitempty"`
			} `json:"auth,omitempty"`
			Providers json.RawMessage `json:"providers,omitempty"`
		} `json:"agentCapabilities,omitempty"`
		Capabilities *struct {
			Auth *struct {
				Logout json.RawMessage `json:"logout,omitempty"`
			} `json:"auth,omitempty"`
			Providers json.RawMessage `json:"providers,omitempty"`
		} `json:"capabilities,omitempty"`
	}
	_ = json.Unmarshal(raw, &extra)

	mgmt := SessionManagementCapabilities{}
	if parsed.AgentCapabilities != nil {
		mgmt.CanLoad = parsed.AgentCapabilities.LoadSession
		if sc := parsed.AgentCapabilities.SessionCapabilities; sc != nil {
			mgmt.CanList = sc.List != nil
			mgmt.CanResume = sc.Resume != nil
			mgmt.CanDelete = sc.Delete != nil
		}
	}
	if extra.AgentCapabilities != nil {
		if extra.AgentCapabilities.Auth != nil && rawJSONPresent(extra.AgentCapabilities.Auth.Logout) {
			mgmt.CanLogout = true
		}
		if rawJSONPresent(extra.AgentCapabilities.Providers) {
			mgmt.CanConfigureProviders = true
		}
	}
	if extra.Capabilities != nil {
		if extra.Capabilities.Auth != nil && rawJSONPresent(extra.Capabilities.Auth.Logout) {
			mgmt.CanLogout = true
		}
		if rawJSONPresent(extra.Capabilities.Providers) {
			mgmt.CanConfigureProviders = true
		}
	}
	return &initializedWireInfo{
		Parsed:            parsed,
		RawAuthMethods:    extra.AuthMethods,
		SessionManagement: mgmt,
	}, nil
}

func rawJSONPresent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "false"
}

func normalizeInitializeAuthEnv(raw json.RawMessage) json.RawMessage {
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		return raw
	}
	methods, ok := top["authMethods"].([]any)
	if !ok || len(methods) == 0 {
		return raw
	}
	changed := false
	for _, entry := range methods {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		envMap, ok := obj["env"].(map[string]any)
		if !ok {
			continue
		}
		keys := make([]string, 0, len(envMap))
		for k := range envMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		arr := make([]map[string]string, 0, len(keys))
		for _, k := range keys {
			if s, ok := envMap[k].(string); ok {
				arr = append(arr, map[string]string{"name": k, "value": s})
			}
		}
		obj["env"] = arr
		changed = true
	}
	if !changed {
		return raw
	}
	normalized, err := json.Marshal(top)
	if err != nil {
		return raw
	}
	return normalized
}

type AuthStateStore struct {
	filePath string
	binding  string

	mu            sync.Mutex
	authenticated bool
}

type storedAuthState struct {
	Binding       string `json:"binding"`
	Authenticated bool   `json:"authenticated"`
}

func NewAuthStateStore(cacheDir string, instanceID domain.ProviderInstanceID, settings Settings, env map[string]string) *AuthStateStore {
	idHash := sha256HexString([]byte(string(instanceID)))
	filePath := filepath.Join(cacheDir, fmt.Sprintf("acp-auth-%s.json", idHash))
	binding := computeAuthBinding(settings, env)
	store := &AuthStateStore{
		filePath: filePath,
		binding:  binding,
	}
	if data, err := os.ReadFile(filePath); err == nil {
		var saved storedAuthState
		if json.Unmarshal(data, &saved) == nil {
			if saved.Binding == binding {
				store.authenticated = saved.Authenticated
			} else {
				_ = store.persist(false)
			}
		}
	}
	return store
}

func computeAuthBinding(settings Settings, env map[string]string) string {
	norm := NormalizeSettings(settings)
	envKeys := make([]string, 0, len(env))
	for k := range env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	envPairs := make([][2]string, 0, len(envKeys))
	for _, k := range envKeys {
		envPairs = append(envPairs, [2]string{k, env[k]})
	}
	profileVars := []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "APPDATA", "LOCALAPPDATA"}
	profiles := make([]string, len(profileVars))
	for i, name := range profileVars {
		if v, ok := env[name]; ok {
			profiles[i] = v
		} else {
			profiles[i] = os.Getenv(name)
		}
	}
	payload := map[string]any{
		"agentId":      norm.AgentID,
		"commandPath":  norm.CommandPath,
		"distribution": norm.Distribution,
		"authMethodId": norm.AuthMethodID,
		"environment":  envPairs,
		"profiles":     profiles,
	}
	if norm.Source == SourceLocal {
		payload["source"] = "local"
		payload["commandArgs"] = norm.CommandArgs
	}
	b, _ := json.Marshal(payload)
	return sha256HexString(b)
}

func (s *AuthStateStore) Authenticated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authenticated
}

func (s *AuthStateStore) SetAuthenticated(v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authenticated = v
	return s.persist(v)
}

func (s *AuthStateStore) persist(authenticated bool) error {
	b, err := json.Marshal(storedAuthState{
		Binding:       s.binding,
		Authenticated: authenticated,
	})
	if err != nil {
		return err
	}
	return writeFileAtomically(s.filePath, b, 0o600)
}

type AuthManager struct {
	catalog    *Catalog
	stateStore *AuthStateStore
}

func NewAuthManager(catalog *Catalog, stateStore *AuthStateStore) *AuthManager {
	return &AuthManager{
		catalog:    catalog,
		stateStore: stateStore,
	}
}

func defaultTerminalRunner(ctx context.Context, req TerminalLoginRequest) error {
	cmd := exec.CommandContext(ctx, req.Command, req.Args...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	cmd.Env = envMapToSlice(req.Env)
	output, err := cmd.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(output))
		if len(tail) > MaxErrorMessageLength {
			tail = tail[len(tail)-MaxErrorMessageLength:]
		}
		if tail != "" {
			return fmt.Errorf("terminal login failed: %s: %w", tail, err)
		}
		return fmt.Errorf("terminal login failed: %w", err)
	}
	return nil
}

func authClientCapabilities(allowTerminal bool) *acp.ClientCapabilities {
	return &acp.ClientCapabilities{
		FS:       &acp.ClientFSCapabilities{ReadTextFile: false, WriteTextFile: false},
		Terminal: false,
		Auth:     &acp.ClientAuthCapabilities{Terminal: allowTerminal},
		Elicitation: &acp.ClientElicitationCapabilities{
			URL: map[string]any{},
		},
	}
}

func (m *AuthManager) DiscoverMethods(
	ctx context.Context,
	settings Settings,
	cwd string,
	env map[string]string,
	allowTerminal bool,
) ([]ProbeAuthMethod, error) {
	discCtx, cancel := context.WithTimeout(ctx, AuthDiscoveryTimeout)
	defer cancel()

	resolved, err := m.catalog.Resolve(discCtx, settings, cwd, env)
	if err != nil {
		return nil, err
	}
	if resolved.RuntimeTempDir != "" {
		defer os.RemoveAll(resolved.RuntimeTempDir)
	}

	transport, err := acp.SpawnTransport(discCtx, resolved.Spawn)
	if err != nil {
		return nil, &RegistryError{
			Reason:  ErrReasonProbeFailed,
			Message: "Could not start the selected ACP agent.",
			Cause:   err,
		}
	}
	defer transport.Close()
	transport.Start()

	info, err := initializeWire(
		discCtx,
		transport,
		acp.Implementation{Name: AuthClientName, Version: DefaultClientVersion},
		authClientCapabilities(allowTerminal),
	)
	if err != nil {
		return nil, &RegistryError{
			Reason:  ErrReasonProbeFailed,
			Message: "Could not discover this agent's sign-in methods.",
			Cause:   err,
		}
	}

	spawnCtx := &AuthSpawnContext{Command: resolved.Spawn.Command, Args: resolved.Spawn.Args}
	all := normalizeRawAuthMethods(info.RawAuthMethods, spawnCtx)
	filtered := make([]ProbeAuthMethod, 0, len(all))
	for _, method := range all {
		if method.Type == AuthMethodTerminal && !allowTerminal {
			continue
		}
		filtered = append(filtered, method)
	}
	return filtered, nil
}

func (m *AuthManager) Authenticate(
	ctx context.Context,
	settings Settings,
	cwd string,
	env map[string]string,
	methodID string,
	handler AuthFlowHandler,
) error {
	norm := NormalizeSettings(settings)
	resolved, err := m.catalog.Resolve(ctx, norm, cwd, env)
	if err != nil {
		return err
	}
	if resolved.RuntimeTempDir != "" {
		defer os.RemoveAll(resolved.RuntimeTempDir)
	}

	allowTerminal := handler.RunTerminal != nil
	transport, err := acp.SpawnTransport(ctx, resolved.Spawn)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonAuthenticationFailed,
			Message: "Could not start the selected ACP agent.",
			Cause:   err,
		}
	}
	closed := false
	closeTransport := func() {
		if !closed {
			closed = true
			_ = transport.Close()
		}
	}
	defer closeTransport()

	transport.SetHandlers(makeAuthURLElicitationHandler(handler.OnURLElicitation, nil), nil, nil)
	transport.Start()

	info, err := initializeWire(
		ctx,
		transport,
		acp.Implementation{Name: AuthClientName, Version: DefaultClientVersion},
		authClientCapabilities(allowTerminal),
	)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonAuthenticationFailed,
			Message: "Could not initialize the selected ACP agent.",
			Cause:   err,
		}
	}

	spawnCtx := &AuthSpawnContext{Command: resolved.Spawn.Command, Args: resolved.Spawn.Args}
	methods := normalizeRawAuthMethods(info.RawAuthMethods, spawnCtx)
	var chosen *ProbeAuthMethod
	for i := range methods {
		if methods[i].ID == methodID {
			chosen = &methods[i]
			break
		}
	}
	if chosen == nil {
		return &RegistryError{
			Reason:      ErrReasonAuthenticationFailed,
			Message:     "The agent no longer advertises this sign-in method.",
			AuthMethods: methods,
		}
	}

	switch chosen.Type {
	case AuthMethodTerminal:
		closeTransport()
		runner := handler.RunTerminal
		if runner == nil {
			runner = defaultTerminalRunner
		}
		termEnv := mergeStringMaps(resolved.Spawn.Env, chosen.Env)
		termArgs := make([]string, 0, len(resolved.Spawn.Args)+len(chosen.Args))
		termArgs = append(termArgs, resolved.Spawn.Args...)
		termArgs = append(termArgs, chosen.Args...)
		if err := runner(ctx, TerminalLoginRequest{
			Command: resolved.Spawn.Command,
			Args:    termArgs,
			Cwd:     cwd,
			Env:     termEnv,
		}); err != nil {
			return &RegistryError{
				Reason:  ErrReasonAuthenticationFailed,
				Message: "The provider login command did not finish successfully.",
				Cause:   err,
			}
		}

		verifyTransport, err := acp.SpawnTransport(ctx, resolved.Spawn)
		if err != nil {
			return &RegistryError{
				Reason:  ErrReasonAuthenticationFailed,
				Message: "Could not reconnect after terminal sign-in.",
				Cause:   err,
			}
		}
		defer verifyTransport.Close()
		verifyTransport.Start()
		verifyInfo, err := initializeWire(
			ctx,
			verifyTransport,
			acp.Implementation{Name: AuthClientName, Version: DefaultClientVersion},
			authClientCapabilities(allowTerminal),
		)
		if err != nil {
			return &RegistryError{
				Reason:  ErrReasonAuthenticationFailed,
				Message: "The provider could not initialize after terminal sign-in.",
				Cause:   err,
			}
		}
		if err := verifySessionCreation(ctx, verifyTransport, cwd, verifyInfo.SessionManagement.CanDelete); err != nil {
			return &RegistryError{
				Reason:  ErrReasonAuthenticationFailed,
				Message: "The provider could not create a session after terminal sign-in.",
				Cause:   err,
			}
		}

	case AuthMethodAgent:
		authReq := acp.AuthenticateRequest{MethodID: chosen.ID}
		if err := transport.Call(ctx, acp.MethodAuthenticate, authReq, nil); err != nil {
			return &RegistryError{
				Reason:      ErrReasonAuthenticationFailed,
				Message:     "The ACP agent could not complete sign-in.",
				AuthMethods: methods,
				Cause:       err,
			}
		}
		if err := verifySessionCreation(ctx, transport, cwd, info.SessionManagement.CanDelete); err != nil {
			return &RegistryError{
				Reason:      ErrReasonAuthenticationFailed,
				Message:     "The provider could not create a session after sign-in.",
				AuthMethods: methods,
				Cause:       err,
			}
		}

	case AuthMethodEnvVar:
		if err := verifySessionCreation(ctx, transport, cwd, info.SessionManagement.CanDelete); err != nil {
			return &RegistryError{
				Reason:      ErrReasonAuthenticationFailed,
				Message:     "The provider could not create a session with the configured environment variables.",
				AuthMethods: methods,
				Cause:       err,
			}
		}
	}

	if m.stateStore != nil {
		_ = m.stateStore.SetAuthenticated(true)
	}
	return nil
}

func (m *AuthManager) Logout(
	ctx context.Context,
	settings Settings,
	cwd string,
	env map[string]string,
) error {
	logoutCtx, cancel := context.WithTimeout(ctx, AuthLogoutTimeout)
	defer cancel()

	resolved, err := m.catalog.Resolve(logoutCtx, settings, cwd, env)
	if err != nil {
		return err
	}
	if resolved.RuntimeTempDir != "" {
		defer os.RemoveAll(resolved.RuntimeTempDir)
	}

	transport, err := acp.SpawnTransport(logoutCtx, resolved.Spawn)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonLogoutFailed,
			Message: "Could not start ACP agent for logout.",
			Cause:   err,
		}
	}
	defer transport.Close()
	transport.Start()

	info, err := initializeWire(
		logoutCtx,
		transport,
		acp.Implementation{Name: SessionManagerClientName, Version: DefaultClientVersion},
		authClientCapabilities(false),
	)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonLogoutFailed,
			Message: "Could not initialize ACP agent for logout.",
			Cause:   err,
		}
	}
	if !info.SessionManagement.CanLogout {
		return &RegistryError{
			Reason:  ErrReasonLogoutUnsupported,
			Message: "The ACP agent does not advertise logout.",
		}
	}

	method := acp.MethodLogoutV1
	if info.Parsed != nil && info.Parsed.ProtocolGeneration == acp.ProtocolVersionV2 {
		method = acp.MethodAuthLogout
	}
	if err := transport.Call(logoutCtx, method, map[string]any{}, nil); err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == acp.ErrCodeMethodNotFound {
			if method == acp.MethodAuthLogout {
				if fallbackErr := transport.Call(logoutCtx, acp.MethodLogoutV1, map[string]any{}, nil); fallbackErr == nil {
					if m.stateStore != nil {
						_ = m.stateStore.SetAuthenticated(false)
					}
					return nil
				}
			}
			return &RegistryError{
				Reason:  ErrReasonLogoutUnsupported,
				Message: "The ACP agent does not advertise logout.",
				Cause:   err,
			}
		}
		return &RegistryError{
			Reason:  ErrReasonLogoutFailed,
			Message: "This ACP agent could not sign out.",
			Cause:   err,
		}
	}
	if m.stateStore != nil {
		_ = m.stateStore.SetAuthenticated(false)
	}
	return nil
}

func verifySessionCreation(ctx context.Context, transport *acp.Transport, cwd string, canDelete bool) error {
	req := acp.NewSessionRequest{
		Cwd:        cwd,
		MCPServers: []acp.MCPServer{},
	}
	var resp acp.NewSessionResponse
	if err := transport.Call(ctx, acp.MethodSessionNew, req, &resp); err != nil {
		return err
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return errors.New("acp session/new returned empty sessionId")
	}
	if canDelete {
		delCtx, cancel := context.WithTimeout(context.Background(), ProbeSessionDeleteTimeout)
		defer cancel()
		_ = transport.Call(delCtx, acp.MethodSessionDelete, map[string]any{"sessionId": resp.SessionID}, nil)
	}
	return nil
}

func makeAuthURLElicitationHandler(
	onURL func(ctx context.Context, action URLAuthAction) (bool, error),
	onCaptured func(action URLAuthAction),
) acp.RequestHandler {
	return func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
		if method != acp.MethodElicitationCreate && method != acp.MethodSessionElicitation {
			return nil, acp.NewRPCError(acp.ErrCodeMethodNotFound, "method not supported during auth/probe")
		}
		var req acp.CreateElicitationRequest
		if err := json.Unmarshal(params, &req); err != nil || req.Mode != "url" {
			return acp.CreateElicitationResponse{Action: "decline"}, nil
		}
		u := NormalizeWebURL(req.URL)
		id, ok := boundedOpaque(req.ElicitationID, MaxProbeIDLength)
		if u == "" || !ok {
			return acp.CreateElicitationResponse{Action: "decline"}, nil
		}
		action := URLAuthAction{
			ElicitationID: id,
			URL:           u,
			Message:       boundedText(req.Message, MaxProbeDescLength),
		}
		if onCaptured != nil {
			onCaptured(action)
		}
		if onURL == nil {
			return acp.CreateElicitationResponse{Action: "decline"}, nil
		}
		accepted, err := onURL(ctx, action)
		if err != nil || !accepted {
			return acp.CreateElicitationResponse{Action: "decline"}, nil
		}
		return acp.CreateElicitationResponse{Action: "accept"}, nil
	}
}
