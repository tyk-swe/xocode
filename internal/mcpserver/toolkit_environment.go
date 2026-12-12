package mcpserver

import (
	"context"
	"encoding/json"
	"maps"
	"runtime"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerEnvironmentTools() {
	addTool(b, "xo_environment_read", b.handleEnvironmentRead, true, readOnlyAnnotations(),
		"Read this xocode instance's identity, preferences, and current machine info. Providers and models: orchestrator_capabilities.")
	addTool(b, "xo_environment_preferences_update", b.handleEnvironmentPreferencesUpdate, true, writeAnnotations(true),
		"Update environment-wide preferences. Caller outside plan mode only, and changing customInstructions, which every agent gets, needs a full-access caller. Omitted fields are unchanged; customInstructions: '' clears it.")
	addTool(b, "xo_mcp_servers_read", b.handleMCPServersRead, true, readOnlyAnnotations(),
		"List the MCP servers this environment gives agents, or with projectId that project's own entries. A secret shows as { stored: true }.")
	addHostTool(b, "xo_mcp_server_update", b.handleMCPServerUpdate, true, writeAnnotations(true),
		"Add, replace, or remove (server: null) an MCP server this environment gives agents.")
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
		tr := srv.Transport
		entry := map[string]any{"enabled": srv.Enabled}
		key, vars := "headers", tr.Headers
		if tr.Type == "stdio" {
			entry["command"], entry["args"] = tr.Command, tr.Args
			key, vars = "env", tr.Env
		} else {
			entry["url"] = tr.URL
		}
		if len(vars) > 0 {
			values := make(map[string]any, len(vars))
			for _, v := range vars {
				if v.Sensitive || v.SecretRef != "" {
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
		return projectServers(p), nil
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
		p, err := b.project(ctx, input.ProjectID)
		if err != nil {
			return nil, err
		}
		if p.MCPServerOverrides == nil {
			p.MCPServerOverrides = make(map[string]domain.MCPServerProjectOverride)
		}
		if input.Server == nil {
			delete(p.MCPServerOverrides, name)
		} else {
			server := input.Server.config()
			override := domain.MCPServerProjectOverride{Enabled: server.Enabled}
			if server.Transport.Command != "" || server.Transport.URL != "" {
				override.Transport = &server.Transport
			}
			p.MCPServerOverrides[name] = override
		}
		if err := b.backend.Engine.Projects.UpdateProject(ctx, p); err != nil {
			return nil, mapOrchestratorError(err)
		}
		return projectServers(p), nil
	}
	cfg, err := b.updateConfig(func(cfg *config.Config) error {
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers)+1)
		maps.Copy(next, cfg.MCPServers)
		if input.Server == nil {
			delete(next, name)
		} else {
			next[name] = input.Server.config()
		}
		cfg.MCPServers = next
		return nil
	})
	if err != nil {
		return nil, fail(ErrCodeOrchestrationError, err.Error())
	}
	return map[string]any{"servers": redactMCPServers(cfg.MCPServers)}, nil
}

func projectServers(p domain.Project) map[string]any {
	converted := make(map[string]domain.MCPServerConfig, len(p.MCPServerOverrides))
	for k, v := range p.MCPServerOverrides {
		var tr domain.MCPServerTransport
		if v.Transport != nil {
			tr = *v.Transport
		}
		converted[k] = domain.MCPServerConfig{Enabled: v.Enabled, Transport: tr}
	}
	return map[string]any{"servers": redactMCPServers(converted)}
}

func (s mcpServerWriteSpec) config() domain.MCPServerConfig {
	enabled := s.Enabled == nil || *s.Enabled
	if command := strings.TrimSpace(s.Command); command != "" {
		return domain.MCPServerConfig{Enabled: enabled, Transport: domain.MCPServerTransport{Type: "stdio", Command: command, Args: s.Args, Env: parseMCPVars(s.Env)}}
	}
	return domain.MCPServerConfig{Enabled: enabled, Transport: domain.MCPServerTransport{Type: "http", URL: strings.TrimSpace(s.URL), Headers: parseMCPVars(s.Headers)}}
}
