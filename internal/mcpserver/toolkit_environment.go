package mcpserver

import (
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"runtime"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerEnvironmentTools() {
	addTool(b, "xo_environment_read", (*toolkitBuilder).handleEnvironmentRead, alwaysEnabled, readOnlyAnnotations(),
		"Read this xocode instance's identity, preferences, and current machine info. Providers and models: orchestrator_capabilities.")
	addTool(b, "xo_environment_preferences_update", (*toolkitBuilder).handleEnvironmentPreferencesUpdate, alwaysEnabled, writeAnnotations(true),
		"Update environment-wide preferences. Caller outside plan mode only, and changing customInstructions, which every agent gets, needs a full-access caller. Omitted fields are unchanged; customInstructions: '' clears it.")
	addTool(b, "xo_mcp_servers_read", (*toolkitBuilder).handleMCPServersRead, alwaysEnabled, readOnlyAnnotations(),
		"Read saved environment or projectId overrides. granted lists the user servers offered when this session started. A provider can decline a transport. New settings apply on the next grant.")
	addHostTool(b, "xo_mcp_server_update", (*toolkitBuilder).handleMCPServerUpdate, alwaysEnabled, writeAnnotations(true),
		"Use a command with args and env, or an HTTP URL with headers. Pass server=null to remove. A project can override only enabled. Use {stored:true} to keep a private field on the same endpoint.")
	addTool(b, "xo_peer_links_list", (*toolkitBuilder).handlePeerLinksList, peerLinksEnabled, readOnlyAnnotations(),
		"List linked HTTP and SSH peer xocode environments, their reachability status, transport targets, and granted scope without exposing tokens. Pass probe=true to refresh reachability.")
	addHostTool(b, "xo_peer_link_add", (*toolkitBuilder).handlePeerLinkAdd, peerLinksEnabled, writeAnnotations(false),
		"Link a remote xocode server on this server via HTTP pairing token or SSH target, verifying reachability unless skipVerify=true.")
	addHostTool(b, "xo_peer_link_remove", (*toolkitBuilder).handlePeerLinkRemove, peerLinksEnabled, writeAnnotations(true),
		"Unlink an HTTP or SSH peer xocode server, closing any active SSH tunnel or revoking its remote pairing token and deleting local credentials.")
}

func (b *toolkitBuilder) handleEnvironmentRead(_ context.Context, _ emptyInput) (any, error) {
	if b.backend.Config == nil {
		return nil, fail(ErrCodeOrchestrationError, "config is unavailable")
	}
	cfg := b.backend.Config()
	return map[string]any{
		"environmentId": cfg.EnvironmentID,
		"label":         cfg.EnvironmentLabel,
		"serverVersion": "xocode-v2",
		"platform":      runtime.GOOS + "/" + runtime.GOARCH,
		"preferences": map[string]any{
			"newWorktreesStartFromOrigin": cfg.NewWorktreesStartFromOrigin,
			"customInstructions":          cfg.CustomInstructions,
			"followUpBehavior":            cfg.Defaults.FollowUpBehavior,
		},
		"machine": map[string]any{
			"cpuCount": runtime.NumCPU(),
		},
	}, nil
}

type envPrefsUpdateInput struct {
	FollowUpBehavior            *string `json:"followUpBehavior,omitempty" jsonschema:"Default delivery of a follow-up to an active thread."`
	NewWorktreesStartFromOrigin *bool   `json:"newWorktreesStartFromOrigin,omitempty"`
	CustomInstructions          *string `json:"customInstructions,omitempty"`
}

func (b *toolkitBuilder) updateConfig(fn func(*config.Config) error) (config.Config, error) {
	if b.backend.UpdateConfig == nil {
		return config.Config{}, fail(ErrCodeOrchestrationError, "config persistence is unavailable")
	}
	return b.backend.UpdateConfig(fn)
}

func (b *toolkitBuilder) handleEnvironmentPreferencesUpdate(ctx context.Context, input envPrefsUpdateInput) (any, error) {
	caller, err := requireFullOrDefaultCaller(ctx, b.backend, b.scope, "xo_environment_preferences_update")
	if err != nil {
		return nil, err
	}
	cfg, err := b.updateConfig(func(cfg *config.Config) error {
		if input.CustomInstructions != nil && *input.CustomInstructions != cfg.CustomInstructions {
			if err := assertHostAccess(caller.Thread, "xo_environment_preferences_update with new customInstructions"); err != nil {
				return err
			}
			cfg.CustomInstructions = *input.CustomInstructions
		}
		if input.FollowUpBehavior != nil {
			cfg.Defaults.FollowUpBehavior = *input.FollowUpBehavior
		}
		if input.NewWorktreesStartFromOrigin != nil {
			cfg.NewWorktreesStartFromOrigin = *input.NewWorktreesStartFromOrigin
			cfg.Explicit.StartFromOrigin = true
		}
		return nil
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
		"followUpBehavior":            cfg.Defaults.FollowUpBehavior,
		"newWorktreesStartFromOrigin": cfg.NewWorktreesStartFromOrigin,
		"customInstructions":          cfg.CustomInstructions,
	}, nil
}

type mcpServersReadInput struct {
	ProjectID string `json:"projectId,omitempty"`
}

func redactMCPServers(servers map[string]domain.MCPServerConfig) map[string]any {
	out := make(map[string]any, len(servers))
	for name, srv := range servers {
		tr := srv.Transport
		entry := map[string]any{"enabled": srv.Enabled}
		key, vars := "headers", tr.Headers
		if tr.Type == "stdio" {
			entry["command"], entry["args"] = tr.Command, tr.Args
			key, vars = "env", tr.Env
		} else if tr.Type == "http" {
			entry["url"] = tr.URL
		}
		if len(vars) > 0 {
			values := make(map[string]any, len(vars))
			for _, v := range vars {
				if domain.IsSensitiveMCPVariable(v) {
					values[v.Name] = map[string]bool{"stored": true}
				} else {
					values[v.Name] = v.Value
				}
			}
			entry[key] = values
		}
		out[name] = entry
	}
	return out
}

func (b *toolkitBuilder) handleMCPServersRead(ctx context.Context, input mcpServersReadInput) (any, error) {
	if input.ProjectID != "" {
		p, err := b.project(ctx, input.ProjectID)
		if err != nil {
			return nil, err
		}
		return b.projectServers(p), nil
	}
	if b.backend.Config == nil {
		return nil, fail(ErrCodeOrchestrationError, "config is unavailable")
	}
	return b.serverSettings(b.backend.Config().MCPServers), nil
}

type mcpVariable struct {
	Value     string           `json:"-"`
	SecretRef domain.SecretRef `json:"secretRef,omitempty"`
	Prefix    string           `json:"prefix,omitempty"`
	Stored    bool             `json:"stored,omitempty"`
}

func (v *mcpVariable) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &v.Value)
	}
	type fields mcpVariable
	return json.Unmarshal(raw, (*fields)(v))
}

type mcpServerWriteSpec struct {
	Enabled *bool                  `json:"enabled,omitempty"`
	Command string                 `json:"command,omitempty"`
	Args    []string               `json:"args,omitempty"`
	Env     map[string]mcpVariable `json:"env,omitempty"`
	URL     string                 `json:"url,omitempty"`
	Headers map[string]mcpVariable `json:"headers,omitempty"`
}

type mcpServerUpdateInput struct {
	ProjectID string              `json:"projectId,omitempty"`
	Name      string              `json:"name"`
	Server    *mcpServerWriteSpec `json:"server"`
}

func parseMCPVars(raw map[string]mcpVariable, existing []domain.MCPServerVariable) ([]domain.MCPServerVariable, error) {
	out := make([]domain.MCPServerVariable, 0, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		v := raw[name]
		if v.Stored {
			i := slices.IndexFunc(existing, func(previous domain.MCPServerVariable) bool {
				return previous.Name == name && (previous.SecretRef != "" || previous.Sensitive || previous.ValueRedacted)
			})
			if i < 0 {
				return nil, failf(ErrCodeInvalidRequest, "no stored value for %q at this endpoint", name)
			}
			out = append(out, existing[i])
			continue
		}
		out = append(out, domain.MCPServerVariable{Name: name, Value: v.Value, SecretRef: v.SecretRef, Prefix: v.Prefix, Sensitive: v.SecretRef != ""})
	}
	return out, nil
}

func (b *toolkitBuilder) handleMCPServerUpdate(ctx context.Context, input mcpServerUpdateInput) (any, error) {
	name, err := domain.ValidateMCPServerName(input.Name)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	if input.ProjectID != "" {
		initial, err := b.project(ctx, input.ProjectID)
		if err != nil {
			return nil, err
		}
		var validationErr error
		updated, err := b.backend.Engine.Projects.MutateProject(ctx, initial.ID, func(p *domain.Project) error {
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides)+1)
			maps.Copy(overrides, p.MCPServerOverrides)
			if input.Server == nil {
				delete(overrides, name)
			} else {
				previous := overrides[name]
				transport, err := input.Server.transport(previous.Transport)
				if err != nil {
					validationErr = err
					return err
				}
				overrides[name] = domain.MCPServerProjectOverride{
					Enabled:   input.Server.Enabled == nil || *input.Server.Enabled,
					Transport: transport,
				}
			}
			p.MCPServerOverrides = overrides
			return nil
		})
		if validationErr != nil {
			return nil, validationErr
		}
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		return b.projectServers(updated), nil
	}
	cfg, err := b.updateConfig(func(cfg *config.Config) error {
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers)+1)
		maps.Copy(next, cfg.MCPServers)
		if input.Server == nil {
			delete(next, name)
		} else {
			previous := next[name]
			transport, err := input.Server.transport(&previous.Transport)
			if err != nil {
				return err
			}
			if transport == nil || transport.Type == "" {
				return fail(ErrCodeInvalidRequest, "a new environment server needs a command or url")
			}
			next[name] = domain.MCPServerConfig{Enabled: input.Server.Enabled == nil || *input.Server.Enabled, Transport: *transport}
		}
		cfg.MCPServers = next
		return nil
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return b.serverSettings(cfg.MCPServers), nil
}

func (b *toolkitBuilder) serverSettings(servers map[string]domain.MCPServerConfig) map[string]any {
	out := map[string]any{"servers": redactMCPServers(servers), "granted": b.scope.GrantedServers}
	if len(b.scope.ServerErrors) > 0 {
		out["resolutionErrors"] = b.scope.ServerErrors
	}
	return out
}

func (b *toolkitBuilder) projectServers(p domain.Project) map[string]any {
	converted := make(map[string]domain.MCPServerConfig, len(p.MCPServerOverrides))
	for k, v := range p.MCPServerOverrides {
		var tr domain.MCPServerTransport
		if v.Transport != nil {
			tr = *v.Transport
		}
		converted[k] = domain.MCPServerConfig{Enabled: v.Enabled, Transport: tr}
	}
	return b.serverSettings(converted)
}

func (s mcpServerWriteSpec) transport(previous *domain.MCPServerTransport) (*domain.MCPServerTransport, error) {
	command, address := strings.TrimSpace(s.Command), strings.TrimSpace(s.URL)
	if command == "" && address == "" && s.Enabled != nil && len(s.Args)+len(s.Env)+len(s.Headers) == 0 {
		return previous, nil
	}
	if command != "" {
		if address != "" || len(s.Headers) > 0 {
			return nil, fail(ErrCodeInvalidRequest, "a command cannot have a URL or HTTP headers")
		}
		var existing []domain.MCPServerVariable
		if previous != nil && command == previous.Command && slices.Equal(s.Args, previous.Args) {
			existing = previous.Env
		}
		env, err := parseMCPVars(s.Env, existing)
		if err != nil {
			return nil, err
		}
		return &domain.MCPServerTransport{Type: "stdio", Command: command, Args: s.Args, Env: env}, nil
	}
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return nil, fail(ErrCodeInvalidRequest, "provide a command or an absolute HTTP(S) URL without embedded credentials")
	}
	if len(s.Args)+len(s.Env) > 0 {
		return nil, fail(ErrCodeInvalidRequest, "args and env require a command")
	}
	var existing []domain.MCPServerVariable
	var oauth *domain.MCPOAuthConfig
	if previous != nil && previous.URL == address {
		existing = previous.Headers
		oauth = previous.OAuth
	}
	headers, err := parseMCPVars(s.Headers, existing)
	if err != nil {
		return nil, err
	}
	return &domain.MCPServerTransport{Type: "http", URL: address, Headers: headers, OAuth: oauth}, nil
}

type peerLinksListInput struct {
	Probe bool `json:"probe,omitempty" jsonschema:"When true, probe each linked peer to refresh reachability status before returning."`
}

type peerLinksListOutput struct {
	LocalEnvironmentID domain.EnvironmentID `json:"localEnvironmentId,omitempty"`
	Peers              []domain.PeerLink    `json:"peers"`
}

func (b *toolkitBuilder) handlePeerLinksList(ctx context.Context, input peerLinksListInput) (peerLinksListOutput, error) {
	if b.scope.PeerForwarded {
		return peerLinksListOutput{}, fail(ErrCodeCapabilityDenied, "xo_peer_links_list is not available on forwarded peer requests")
	}
	if b.backend.PeerLinks == nil {
		return peerLinksListOutput{}, fail(ErrCodeOrchestrationError, "peer links are unavailable")
	}
	peers, err := b.backend.PeerLinks.ListPeerLinks(ctx, input.Probe)
	if err != nil {
		return peerLinksListOutput{}, mapOrchestratorError(err)
	}
	if peers == nil {
		peers = []domain.PeerLink{}
	}
	return peerLinksListOutput{
		LocalEnvironmentID: b.localEnvironmentID(),
		Peers:              peers,
	}, nil
}

type peerLinkAddInput struct {
	Name               string   `json:"name" jsonschema:"Unique alias for the linked peer environment."`
	SSHTarget          string   `json:"sshTarget,omitempty" jsonschema:"SSH target or ~/.ssh/config host alias for zero-config tunneled peer connection (mutually exclusive with url/candidateUrls/token)."`
	RemoteHome         string   `json:"remoteHome,omitempty" jsonschema:"Optional remote xocode home directory when linking via sshTarget (default ~/.xocode)."`
	BinaryURL          string   `json:"binaryUrl,omitempty" jsonschema:"Optional release base URL or archive URL override for remote SSH bootstrap."`
	URL                string   `json:"url,omitempty" jsonschema:"Single HTTP/HTTPS peer server URL (e.g. https://host:7420)."`
	CandidateURLs      []string `json:"candidateUrls,omitempty" jsonschema:"Ordered list of candidate HTTP/HTTPS peer server URLs to probe."`
	Token              string   `json:"token,omitempty" jsonschema:"Scoped pairing token issued by the remote xocode server (required for HTTP/HTTPS peers, omitted for sshTarget)."`
	Scope              string   `json:"scope,omitempty" jsonschema:"Optional expected scope (read-only, operate, full-access)."`
	TLSFingerprint     string   `json:"tlsFingerprint,omitempty" jsonschema:"Expected SHA-256 TLS certificate fingerprint."`
	InsecureSkipVerify bool     `json:"insecureSkipVerify,omitempty" jsonschema:"Skip TLS certificate verification when connecting to this peer."`
	SkipVerify         bool     `json:"skipVerify,omitempty" jsonschema:"Save peer link metadata without probing the remote server first."`
}

func (b *toolkitBuilder) handlePeerLinkAdd(ctx context.Context, input peerLinkAddInput) (domain.PeerLink, error) {
	if b.scope.PeerForwarded {
		return domain.PeerLink{}, fail(ErrCodeCapabilityDenied, "xo_peer_link_add is not available on forwarded peer requests")
	}
	if b.backend.PeerLinks == nil {
		return domain.PeerLink{}, fail(ErrCodeOrchestrationError, "peer links are unavailable")
	}
	candidates := make([]string, 0, len(input.CandidateURLs)+1)
	if trimmed := strings.TrimSpace(input.URL); trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	candidates = append(candidates, input.CandidateURLs...)
	transport := domain.PeerLinkTransportHTTP
	if strings.TrimSpace(input.SSHTarget) != "" {
		transport = domain.PeerLinkTransportSSH
	}
	link, err := b.backend.PeerLinks.AddPeerLink(ctx, domain.PeerLinkAddInput{
		Name:               input.Name,
		Transport:          transport,
		SSHTarget:          input.SSHTarget,
		RemoteHome:         input.RemoteHome,
		BinaryURL:          input.BinaryURL,
		CandidateURLs:      candidates,
		Token:              input.Token,
		Scope:              input.Scope,
		TLSFingerprint:     input.TLSFingerprint,
		InsecureSkipVerify: input.InsecureSkipVerify,
		SkipVerify:         input.SkipVerify,
	})
	if err != nil {
		return domain.PeerLink{}, fail(ErrCodeInvalidRequest, err.Error())
	}
	return link, nil
}

type peerLinkRemoveInput struct {
	EnvironmentID string `json:"environmentId,omitempty" jsonschema:"Target linked peer environment ID."`
	Name          string `json:"name,omitempty" jsonschema:"Target linked peer alias name."`
}

func (b *toolkitBuilder) handlePeerLinkRemove(ctx context.Context, input peerLinkRemoveInput) (domain.PeerLinkRemoveResult, error) {
	if b.scope.PeerForwarded {
		return domain.PeerLinkRemoveResult{}, fail(ErrCodeCapabilityDenied, "xo_peer_link_remove is not available on forwarded peer requests")
	}
	if b.backend.PeerLinks == nil {
		return domain.PeerLinkRemoveResult{}, fail(ErrCodeOrchestrationError, "peer links are unavailable")
	}
	identifier := strings.TrimSpace(input.EnvironmentID)
	if identifier == "" {
		identifier = strings.TrimSpace(input.Name)
	}
	if identifier == "" {
		return domain.PeerLinkRemoveResult{}, fail(ErrCodeInvalidRequest, "environmentId or name is required")
	}
	res, err := b.backend.PeerLinks.RemovePeerLink(ctx, identifier)
	if err != nil {
		return domain.PeerLinkRemoveResult{}, mapOrchestratorError(err)
	}
	if !res.Removed {
		return domain.PeerLinkRemoveResult{}, failf(ErrCodeInvalidRequest, "linked peer environment %q not found", identifier)
	}
	return res, nil
}
