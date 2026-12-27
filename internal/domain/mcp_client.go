package domain

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

type MCPScope string

const (
	MCPScopeGlobal  MCPScope = "global"
	MCPScopeProject MCPScope = "project"
	MCPScopeThread  MCPScope = "thread"
)

type MCPServerTarget struct {
	ProjectID ProjectID `json:"projectId,omitempty"`
	ThreadID  ThreadID  `json:"threadId,omitempty"`
}

func (t MCPServerTarget) Scope() MCPScope {
	if t.ThreadID != "" {
		return MCPScopeThread
	}
	if t.ProjectID != "" {
		return MCPScopeProject
	}
	return MCPScopeGlobal
}

type MCPOAuthStatus struct {
	Configured            bool       `json:"configured"`
	Authenticated         bool       `json:"authenticated"`
	ExpiresAt             *time.Time `json:"expiresAt,omitempty"`
	Expired               bool       `json:"expired,omitempty"`
	HasRefreshToken       bool       `json:"hasRefreshToken,omitempty"`
	ClientID              string     `json:"clientId,omitempty"`
	Scope                 string     `json:"scope,omitempty"`
	AuthorizationEndpoint string     `json:"authorizationEndpoint,omitempty"`
	TokenEndpoint         string     `json:"tokenEndpoint,omitempty"`
	Error                 string     `json:"error,omitempty"`
}

type MCPHealthStatus struct {
	OK            bool      `json:"ok"`
	CheckedAt     time.Time `json:"checkedAt"`
	LatencyMs     int64     `json:"latencyMs"`
	ServerName    string    `json:"serverName,omitempty"`
	ServerVersion string    `json:"serverVersion,omitempty"`
	ToolCount     int       `json:"toolCount,omitempty"`
	Error         string    `json:"error,omitempty"`
}

type MCPServerResolutionErrorView struct {
	Server    string    `json:"server"`
	Variable  string    `json:"variable,omitempty"`
	SecretRef SecretRef `json:"secretRef,omitempty"`
	Message   string    `json:"message"`
}

type MCPServerView struct {
	Name             string                         `json:"name"`
	Enabled          bool                           `json:"enabled"`
	DefinedIn        MCPScope                       `json:"definedIn"`
	OverriddenIn     []MCPScope                     `json:"overriddenIn,omitempty"`
	ScopeEnabled     map[MCPScope]bool              `json:"scopeEnabled,omitempty"`
	Transport        MCPServerTransport             `json:"transport"`
	OAuth            MCPOAuthStatus                 `json:"oauth"`
	ResolutionErrors []MCPServerResolutionErrorView `json:"resolutionErrors,omitempty"`
	Health           *MCPHealthStatus               `json:"health,omitempty"`
}

type MCPServerListResult struct {
	Scope            MCPScope                       `json:"scope"`
	Servers          []MCPServerView                `json:"servers"`
	ActiveCount      int                            `json:"activeCount"`
	ErrorCount       int                            `json:"errorCount"`
	ResolutionErrors []MCPServerResolutionErrorView `json:"resolutionErrors,omitempty"`
}

type MCPServerGetInput struct {
	Name   string          `json:"name"`
	Target MCPServerTarget `json:"target,omitempty"`
}

type MCPServerUpsertInput struct {
	Name         string              `json:"name"`
	ProjectID    ProjectID           `json:"projectId,omitempty"`
	Enabled      *bool               `json:"enabled,omitempty"`
	Transport    *MCPServerTransport `json:"transport,omitempty"`
	StoreSecrets bool                `json:"storeSecrets,omitempty"`
}

type MCPServerToggleInput struct {
	Name    string          `json:"name"`
	Target  MCPServerTarget `json:"target,omitempty"`
	Enabled bool            `json:"enabled"`
}

type MCPServerRemoveInput struct {
	Name   string          `json:"name"`
	Target MCPServerTarget `json:"target,omitempty"`
}

type MCPServerTestInput struct {
	Name      string          `json:"name"`
	Target    MCPServerTarget `json:"target,omitempty"`
	TimeoutMs int             `json:"timeoutMs,omitempty"`
}

type MCPOAuthStartInput struct {
	Name        string          `json:"name"`
	Target      MCPServerTarget `json:"target,omitempty"`
	Scopes      []string        `json:"scopes,omitempty"`
	RedirectURL string          `json:"redirectUrl,omitempty"`
	NoBrowser   bool            `json:"noBrowser,omitempty"`
}

type MCPOAuthStartResult struct {
	FlowID           string    `json:"flowId"`
	ServerName       string    `json:"serverName"`
	AuthorizationURL string    `json:"authorizationUrl"`
	CallbackURL      string    `json:"callbackUrl,omitempty"`
	State            string    `json:"state"`
	Instructions     string    `json:"instructions"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

type MCPOAuthCompleteInput struct {
	FlowID    string `json:"flowId"`
	Code      string `json:"code,omitempty"`
	State     string `json:"state,omitempty"`
	TimeoutMs int    `json:"timeoutMs,omitempty"`
}

type MCPOAuthCancelInput struct {
	FlowID string `json:"flowId"`
}

type MCPOAuthLogoutInput struct {
	Name   string          `json:"name"`
	Target MCPServerTarget `json:"target,omitempty"`
}

type MCPOAuthStatusInput struct {
	Name   string          `json:"name"`
	Target MCPServerTarget `json:"target,omitempty"`
}

func IsSensitiveMCPVariable(v MCPServerVariable) bool {
	return v.Sensitive || v.ValueRedacted || v.SecretRef != ""
}

func RedactMCPVariable(v MCPServerVariable) MCPServerVariable {
	if !IsSensitiveMCPVariable(v) {
		return v
	}
	v.Value = ""
	v.Sensitive = true
	v.ValueRedacted = true
	return v
}

func RedactMCPVariables(vars []MCPServerVariable) []MCPServerVariable {
	if len(vars) == 0 {
		return nil
	}
	out := make([]MCPServerVariable, len(vars))
	for i, v := range vars {
		out[i] = RedactMCPVariable(v)
	}
	return out
}

func RedactMCPOAuthConfig(oauth *MCPOAuthConfig) *MCPOAuthConfig {
	if oauth == nil {
		return nil
	}
	cp := &MCPOAuthConfig{
		ClientID: oauth.ClientID,
	}
	if oauth.ClientSecret != nil {
		secret := RedactMCPVariable(*oauth.ClientSecret)
		cp.ClientSecret = &secret
	}
	return cp
}

func RedactMCPServerTransport(tr MCPServerTransport) MCPServerTransport {
	return MCPServerTransport{
		Type:    tr.Type,
		Command: tr.Command,
		Args:    slices.Clone(tr.Args),
		Env:     RedactMCPVariables(tr.Env),
		URL:     tr.URL,
		Headers: RedactMCPVariables(tr.Headers),
		OAuth:   RedactMCPOAuthConfig(tr.OAuth),
	}
}

func RedactMCPVariableLiteral(v MCPServerVariable) MCPServerVariable {
	redacted := RedactMCPVariable(v)
	if redacted.Value != "" {
		redacted.Value = ""
		redacted.ValueRedacted = true
	}
	return redacted
}

func RedactMCPTransportLiterals(tr MCPServerTransport) MCPServerTransport {
	redacted := RedactMCPServerTransport(tr)
	for i, v := range redacted.Env {
		redacted.Env[i] = RedactMCPVariableLiteral(v)
	}
	for i, v := range redacted.Headers {
		redacted.Headers[i] = RedactMCPVariableLiteral(v)
	}
	if redacted.OAuth != nil && redacted.OAuth.ClientSecret != nil {
		secret := RedactMCPVariableLiteral(*redacted.OAuth.ClientSecret)
		redacted.OAuth.ClientSecret = &secret
	}
	return redacted
}

func RedactMCPServerConfig(cfg MCPServerConfig) MCPServerConfig {
	return MCPServerConfig{
		Enabled:   cfg.Enabled,
		Transport: RedactMCPServerTransport(cfg.Transport),
	}
}

func ValidateMCPServerTransport(tr MCPServerTransport) (MCPServerTransport, error) {
	typ := strings.ToLower(strings.TrimSpace(tr.Type))
	command := strings.TrimSpace(tr.Command)
	address := strings.TrimSpace(tr.URL)
	if typ == "" {
		switch {
		case command != "" && address == "":
			typ = "stdio"
		case address != "" && command == "":
			typ = "http"
		}
	}
	switch typ {
	case "stdio":
		if command == "" {
			return MCPServerTransport{}, fmt.Errorf("stdio MCP server requires a command")
		}
		if address != "" || len(tr.Headers) > 0 || tr.OAuth != nil {
			return MCPServerTransport{}, fmt.Errorf("stdio MCP server cannot set url, headers, or oauth")
		}
		if err := validateMCPVariables("env", tr.Env); err != nil {
			return MCPServerTransport{}, err
		}
		return MCPServerTransport{
			Type:    "stdio",
			Command: command,
			Args:    slices.Clone(tr.Args),
			Env:     slices.Clone(tr.Env),
		}, nil
	case "http":
		if command != "" || len(tr.Args) > 0 || len(tr.Env) > 0 {
			return MCPServerTransport{}, fmt.Errorf("http MCP server cannot set command, args, or env")
		}
		endpoint, err := url.Parse(address)
		if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return MCPServerTransport{}, fmt.Errorf("http MCP server requires an absolute http(s) URL without embedded credentials")
		}
		if err := validateMCPVariables("headers", tr.Headers); err != nil {
			return MCPServerTransport{}, err
		}
		var oauth *MCPOAuthConfig
		if tr.OAuth != nil {
			cp := *tr.OAuth
			cp.ClientID = strings.TrimSpace(cp.ClientID)
			if cp.ClientSecret != nil {
				sec := *cp.ClientSecret
				if strings.TrimSpace(sec.Name) == "" {
					sec.Name = "client_secret"
				}
				sec.Sensitive = true
				cp.ClientSecret = &sec
			}
			oauth = &cp
		}
		return MCPServerTransport{
			Type:    "http",
			URL:     address,
			Headers: slices.Clone(tr.Headers),
			OAuth:   oauth,
		}, nil
	default:
		return MCPServerTransport{}, fmt.Errorf("MCP server transport type must be \"stdio\" or \"http\" (got %q)", tr.Type)
	}
}

func validateMCPVariables(kind string, vars []MCPServerVariable) error {
	seen := make(map[string]struct{}, len(vars))
	for _, v := range vars {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			return fmt.Errorf("MCP %s variable name must not be empty", kind)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("duplicate MCP %s variable %q", kind, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}
