package mcpserver

import (
	"context"
	"encoding/json"
	"runtime"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerEnvironmentTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_environment_read",
		Description: "Read this xocode instance's identity, preferences, and current machine info. Providers and models: orchestrator_capabilities.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleEnvironmentRead)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_environment_preferences_update",
		Description: "Update environment-wide preferences. Caller outside plan mode only, and changing customInstructions, which every agent gets, needs a full-access caller. Omitted fields are unchanged; customInstructions: '' clears it.",
		Annotations: writeAnnotations(true),
	}, true, b.handleEnvironmentPreferencesUpdate)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_mcp_servers_read",
		Description: "List the MCP servers this environment gives agents, or with projectId that project's own entries. A secret shows as { stored: true }.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleMCPServersRead)

	addHostTool(b, &mcp.Tool{
		Name:        "xo_mcp_server_update",
		Description: "Add, replace, or remove (server: null) an MCP server this environment gives agents.",
		Annotations: writeAnnotations(true),
	}, true, b.handleMCPServerUpdate)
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
	NewWorktreesStartFromOrigin *bool   `json:"newWorktreesStartFromOrigin,omitempty"`
	CustomInstructions          *string `json:"customInstructions,omitempty"`
}

func (b *toolkitBuilder) updateConfig(fn func(*config.Config) error) (config.Config, error) {
	if b.backend.UpdateConfig != nil {
		return b.backend.UpdateConfig(fn)
	}
	if b.backend.Config == nil || b.backend.SaveConfig == nil {
		return config.Config{}, fail(ErrCodeOrchestrationError, "config persistence is unavailable")
	}
	cfg := b.backend.Config()
	if cfg.MCPServers != nil {
		cloned := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
		for k, v := range cfg.MCPServers {
			cloned[k] = v
		}
		cfg.MCPServers = cloned
	}
	if cfg.DisabledSkills != nil {
		cfg.DisabledSkills = slices.Clone(cfg.DisabledSkills)
	}
	if err := fn(&cfg); err != nil {
		return config.Config{}, err
	}
	if err := b.backend.SaveConfig(cfg); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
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
		if input.NewWorktreesStartFromOrigin != nil {
			cfg.NewWorktreesStartFromOrigin = *input.NewWorktreesStartFromOrigin
		}
		return nil
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{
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
		entry := map[string]any{"enabled": srv.Enabled}
		if srv.Transport.Type == "stdio" {
			entry["command"] = srv.Transport.Command
			entry["args"] = srv.Transport.Args
			if len(srv.Transport.Env) > 0 {
				env := make(map[string]any, len(srv.Transport.Env))
				for _, v := range srv.Transport.Env {
					if v.Sensitive || v.SecretRef != "" {
						env[v.Name] = map[string]bool{"stored": true}
					} else {
						env[v.Name] = v.Value
					}
				}
				entry["env"] = env
			}
		} else {
			entry["url"] = srv.Transport.URL
			if len(srv.Transport.Headers) > 0 {
				hdrs := make(map[string]any, len(srv.Transport.Headers))
				for _, v := range srv.Transport.Headers {
					if v.Sensitive || v.SecretRef != "" {
						hdrs[v.Name] = map[string]bool{"stored": true}
					} else {
						hdrs[v.Name] = v.Value
					}
				}
				entry["headers"] = hdrs
			}
		}
		out[name] = entry
	}
	return out
}

func (b *toolkitBuilder) handleMCPServersRead(ctx context.Context, input mcpServersReadInput) (any, error) {
	if input.ProjectID != "" {
		p, ok, err := b.backend.Engine.Store().Projects().Get(ctx, domain.ProjectID(input.ProjectID), false)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if !ok {
			return nil, failf(ErrCodeInvalidRequest, "project %q not found", input.ProjectID)
		}
		converted := make(map[string]domain.MCPServerConfig, len(p.MCPServerOverrides))
		for k, v := range p.MCPServerOverrides {
			var tr domain.MCPServerTransport
			if v.Transport != nil {
				tr = *v.Transport
			}
			converted[k] = domain.MCPServerConfig{Enabled: v.Enabled, Transport: tr}
		}
		return map[string]any{"servers": redactMCPServers(converted)}, nil
	}
	if b.backend.Config == nil {
		return nil, fail(ErrCodeOrchestrationError, "config is unavailable")
	}
	return map[string]any{"servers": redactMCPServers(b.backend.Config().MCPServers)}, nil
}

type mcpServerWriteSpec struct {
	Enabled *bool          `json:"enabled,omitempty"`
	Command string         `json:"command,omitempty"`
	Args    []string       `json:"args,omitempty"`
	Env     map[string]any `json:"env,omitempty"`
	URL     string         `json:"url,omitempty"`
	Headers map[string]any `json:"headers,omitempty"`
}

type mcpServerUpdateInput struct {
	ProjectID string              `json:"projectId,omitempty"`
	Name      string              `json:"name"`
	Server    *mcpServerWriteSpec `json:"server"`
}

func parseMCPVars(raw map[string]any) []domain.MCPServerVariable {
	if len(raw) == 0 {
		return nil
	}
	out := make([]domain.MCPServerVariable, 0, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, domain.MCPServerVariable{Name: k, Value: s})
			continue
		}
		if b, err := json.Marshal(v); err == nil {
			var ref struct {
				SecretRef domain.SecretRef `json:"secretRef"`
				Prefix    string           `json:"prefix"`
			}
			if err := json.Unmarshal(b, &ref); err == nil && ref.SecretRef != "" {
				out = append(out, domain.MCPServerVariable{Name: k, Sensitive: true, SecretRef: ref.SecretRef, Prefix: ref.Prefix})
			}
		}
	}
	return out
}

func (b *toolkitBuilder) handleMCPServerUpdate(ctx context.Context, input mcpServerUpdateInput) (any, error) {
	name, err := domain.ValidateMCPServerName(input.Name)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, err.Error())
	}
	if input.ProjectID != "" {
		p, ok, err := b.backend.Engine.Store().Projects().Get(ctx, domain.ProjectID(input.ProjectID), false)
		if err != nil {
			return nil, mapOrchestratorError(err)
		}
		if !ok {
			return nil, failf(ErrCodeInvalidRequest, "project %q not found", input.ProjectID)
		}
		if p.MCPServerOverrides == nil {
			p.MCPServerOverrides = make(map[string]domain.MCPServerProjectOverride)
		}
		if input.Server == nil {
			delete(p.MCPServerOverrides, name)
		} else {
			enabled := input.Server.Enabled == nil || *input.Server.Enabled
			ov := domain.MCPServerProjectOverride{Enabled: enabled}
			if strings.TrimSpace(input.Server.Command) != "" {
				tr := domain.MCPServerTransport{
					Type:    "stdio",
					Command: strings.TrimSpace(input.Server.Command),
					Args:    input.Server.Args,
					Env:     parseMCPVars(input.Server.Env),
				}
				ov.Transport = &tr
			} else if strings.TrimSpace(input.Server.URL) != "" {
				tr := domain.MCPServerTransport{
					Type:    "http",
					URL:     strings.TrimSpace(input.Server.URL),
					Headers: parseMCPVars(input.Server.Headers),
				}
				ov.Transport = &tr
			}
			p.MCPServerOverrides[name] = ov
		}
		if err := b.backend.Engine.UpdateProject(ctx, p); err != nil {
			return nil, mapOrchestratorError(err)
		}
		converted := make(map[string]domain.MCPServerConfig, len(p.MCPServerOverrides))
		for k, v := range p.MCPServerOverrides {
			var tr domain.MCPServerTransport
			if v.Transport != nil {
				tr = *v.Transport
			}
			converted[k] = domain.MCPServerConfig{Enabled: v.Enabled, Transport: tr}
		}
		return map[string]any{"servers": redactMCPServers(converted)}, nil
	}
	cfg, err := b.updateConfig(func(cfg *config.Config) error {
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers)+1)
		for k, v := range cfg.MCPServers {
			next[k] = v
		}
		if input.Server == nil {
			delete(next, name)
		} else {
			enabled := input.Server.Enabled == nil || *input.Server.Enabled
			tr := domain.MCPServerTransport{Type: "http", URL: strings.TrimSpace(input.Server.URL), Headers: parseMCPVars(input.Server.Headers)}
			if strings.TrimSpace(input.Server.Command) != "" {
				tr = domain.MCPServerTransport{
					Type:    "stdio",
					Command: strings.TrimSpace(input.Server.Command),
					Args:    input.Server.Args,
					Env:     parseMCPVars(input.Server.Env),
				}
			}
			next[name] = domain.MCPServerConfig{Enabled: enabled, Transport: tr}
		}
		cfg.MCPServers = next
		return nil
	})
	if err != nil {
		return nil, fail(ErrCodeOrchestrationError, err.Error())
	}
	return map[string]any{"servers": redactMCPServers(cfg.MCPServers)}, nil
}
