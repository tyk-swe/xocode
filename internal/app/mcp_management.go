package app

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/mcpdiscover"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func mcpScopeKey(projectID domain.ProjectID, name string, hasProjectTransport bool) string {
	if projectID != "" && hasProjectTransport {
		return "project:" + string(projectID) + ":" + name
	}
	return "global:" + name
}

func (a *App) summarizeMCPServer(name, scope, scopeKey string, cfg domain.MCPServerConfig) domain.MCPServerSummary {
	envKeys := make([]string, 0, len(cfg.Transport.Env))
	for _, v := range cfg.Transport.Env {
		envKeys = append(envKeys, v.Name)
	}
	slices.Sort(envKeys)
	headerKeys := make([]string, 0, len(cfg.Transport.Headers))
	for _, v := range cfg.Transport.Headers {
		headerKeys = append(headerKeys, v.Name)
	}
	slices.Sort(headerKeys)

	var oauthStatus domain.MCPOAuthStatus
	var gwStatus domain.MCPGatewayServerStatus
	if a.tools != nil {
		if broker := a.tools.OAuth(); broker != nil {
			oauthStatus = broker.Status(scopeKey, cfg.Transport.OAuth)
		}
		if gw := a.tools.Gateway(); gw != nil {
			gwStatus = gw.Status(scopeKey)
		}
	} else if cfg.Transport.OAuth != nil {
		oauthStatus = domain.MCPOAuthStatus{
			Configured: true,
			State:      domain.MCPOAuthStateRequired,
			ClientID:   cfg.Transport.OAuth.ClientID,
		}
	} else {
		oauthStatus = domain.MCPOAuthStatus{Configured: false, State: domain.MCPOAuthStateNone}
	}

	return domain.MCPServerSummary{
		Name:       name,
		Scope:      scope,
		Enabled:    cfg.Enabled,
		StartEager: cfg.StartEager,
		Type:       cfg.Transport.Type,
		Command:    cfg.Transport.Command,
		Args:       slices.Clone(cfg.Transport.Args),
		EnvKeys:    envKeys,
		URL:        cfg.Transport.URL,
		HeaderKeys: headerKeys,
		OAuth:      oauthStatus,
		Gateway:    gwStatus,
	}
}

func (a *App) ListMCPServers(ctx context.Context, projectID domain.ProjectID) ([]domain.MCPServerSummary, error) {
	cfg := a.Config()
	effective := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
	scopes := make(map[string]string, len(cfg.MCPServers))
	scopeKeys := make(map[string]string, len(cfg.MCPServers))
	for name, srv := range cfg.MCPServers {
		effective[name] = srv
		scopes[name] = "global"
		scopeKeys[name] = mcpScopeKey("", name, false)
	}
	if projectID != "" {
		proj, ok, err := a.store.Projects().Get(ctx, projectID, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("project %s not found", projectID)
		}
		for name, ov := range proj.MCPServerOverrides {
			base, exists := effective[name]
			if ov.Transport != nil {
				startEager := base.StartEager
				if ov.StartEager != nil {
					startEager = *ov.StartEager
				}
				effective[name] = domain.MCPServerConfig{
					Enabled:    ov.Enabled,
					StartEager: startEager,
					Transport:  *ov.Transport,
				}
				scopes[name] = "project"
				scopeKeys[name] = mcpScopeKey(projectID, name, true)
			} else if exists {
				base.Enabled = ov.Enabled
				if ov.StartEager != nil {
					base.StartEager = *ov.StartEager
				}
				effective[name] = base
				scopes[name] = "project"
				scopeKeys[name] = mcpScopeKey(projectID, name, false)
			}
		}
	}

	names := slices.Sorted(maps.Keys(effective))
	out := make([]domain.MCPServerSummary, 0, len(names))
	for _, name := range names {
		out = append(out, a.summarizeMCPServer(name, scopes[name], scopeKeys[name], effective[name]))
	}
	return out, nil
}

func (a *App) UpsertMCPServer(ctx context.Context, in domain.MCPServerUpsertInput) (domain.MCPServerSummary, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerSummary{}, err
	}

	buildConfig := func(existing domain.MCPServerConfig, exists bool) (domain.MCPServerConfig, error) {
		if in.Edit && !exists {
			return domain.MCPServerConfig{}, fmt.Errorf("MCP server %q not found", name)
		}
		if !in.Edit && exists {
			return domain.MCPServerConfig{}, fmt.Errorf("MCP server %q already exists (use edit to update)", name)
		}
		next := existing
		if !exists {
			next.Enabled = true
		}
		if in.Enabled != nil {
			next.Enabled = *in.Enabled
		}
		if in.StartEager != nil {
			next.StartEager = *in.StartEager
		}

		tr := next.Transport
		cmd := strings.TrimSpace(in.Command)
		rawURL := strings.TrimSpace(in.URL)
		if cmd != "" && rawURL != "" {
			return domain.MCPServerConfig{}, fmt.Errorf("specify either command or url, not both")
		}
		if cmd != "" {
			tr.Type = "stdio"
			tr.Command = cmd
			tr.URL = ""
			tr.Headers = nil
			tr.OAuth = nil
		} else if rawURL != "" {
			parsed, parseErr := url.Parse(rawURL)
			if parseErr != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return domain.MCPServerConfig{}, fmt.Errorf("invalid HTTP(S) URL %q", rawURL)
			}
			tr.Type = "http"
			tr.URL = rawURL
			tr.Command = ""
			tr.Args = nil
			tr.Env = nil
		} else if tr.Type == "" {
			return domain.MCPServerConfig{}, fmt.Errorf("a new MCP server requires --command or --url")
		}

		if in.ArgsSet || len(in.Args) > 0 {
			if tr.Type != "stdio" {
				return domain.MCPServerConfig{}, fmt.Errorf("args are only supported for stdio servers")
			}
			tr.Args = slices.Clone(in.Args)
		}

		if len(in.Env) > 0 || len(in.SecretEnv) > 0 {
			if tr.Type != "stdio" {
				return domain.MCPServerConfig{}, fmt.Errorf("env variables are only supported for stdio servers")
			}
			merged, mergeErr := a.mergeMCPVariables(ctx, tr.Env, in.Env, in.SecretEnv)
			if mergeErr != nil {
				return domain.MCPServerConfig{}, mergeErr
			}
			tr.Env = merged
		}

		if len(in.Headers) > 0 || len(in.SecretHeaders) > 0 {
			if tr.Type != "http" {
				return domain.MCPServerConfig{}, fmt.Errorf("headers are only supported for HTTP servers")
			}
			merged, mergeErr := a.mergeMCPVariables(ctx, tr.Headers, in.Headers, in.SecretHeaders)
			if mergeErr != nil {
				return domain.MCPServerConfig{}, mergeErr
			}
			tr.Headers = merged
		}

		if in.OAuthEnabled != nil || in.OAuthClientID != nil || in.OAuthClientSecret != nil {
			if tr.Type != "http" {
				return domain.MCPServerConfig{}, fmt.Errorf("OAuth is only supported for HTTP servers")
			}
			if in.OAuthEnabled != nil && !*in.OAuthEnabled {
				tr.OAuth = nil
			} else {
				oauth := tr.OAuth
				if oauth == nil {
					oauth = &domain.MCPOAuthConfig{}
				} else {
					cp := *oauth
					oauth = &cp
				}
				if in.OAuthClientID != nil {
					oauth.ClientID = strings.TrimSpace(*in.OAuthClientID)
				}
				if in.OAuthClientSecret != nil {
					secretVal := strings.TrimSpace(*in.OAuthClientSecret)
					if secretVal == "" {
						oauth.ClientSecret = nil
					} else {
						ref, putErr := a.secrets.Put(ctx, secretVal)
						if putErr != nil {
							return domain.MCPServerConfig{}, putErr
						}
						oauth.ClientSecret = &domain.MCPServerVariable{
							Name:      "client_secret",
							Sensitive: true,
							SecretRef: ref,
						}
					}
				}
				tr.OAuth = oauth
			}
		}

		next.Transport = tr
		return next, nil
	}

	if in.ProjectID != "" {
		var saved domain.MCPServerConfig
		var hadTransport bool
		_, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides)+1)
			maps.Copy(overrides, p.MCPServerOverrides)
			existing, exists := overrides[name]
			base := domain.MCPServerConfig{}
			if exists {
				base.Enabled = existing.Enabled
				if existing.StartEager != nil {
					base.StartEager = *existing.StartEager
				}
				if existing.Transport != nil {
					base.Transport = *existing.Transport
				}
			} else if globalSrv, hasGlobal := a.Config().MCPServers[name]; hasGlobal && in.Edit {
				base = globalSrv
				exists = true
			}
			built, buildErr := buildConfig(base, exists)
			if buildErr != nil {
				return buildErr
			}
			tr := built.Transport
			se := built.StartEager
			overrides[name] = domain.MCPServerProjectOverride{
				Enabled:    built.Enabled,
				StartEager: &se,
				Transport:  &tr,
			}
			p.MCPServerOverrides = overrides
			saved = built
			hadTransport = true
			return nil
		})
		if err != nil {
			return domain.MCPServerSummary{}, err
		}
		key := mcpScopeKey(in.ProjectID, name, hadTransport)
		if a.tools != nil && a.tools.Gateway() != nil {
			a.tools.Gateway().Invalidate(key)
		}
		return a.summarizeMCPServer(name, "project", key, saved), nil
	}

	var saved domain.MCPServerConfig
	_, err = a.UpdateConfig(func(cfg *config.Config) error {
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers)+1)
		maps.Copy(next, cfg.MCPServers)
		existing, exists := next[name]
		built, buildErr := buildConfig(existing, exists)
		if buildErr != nil {
			return buildErr
		}
		next[name] = built
		cfg.MCPServers = next
		saved = built
		return nil
	})
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	key := mcpScopeKey("", name, false)
	if a.tools != nil && a.tools.Gateway() != nil {
		a.tools.Gateway().Invalidate(key)
	}
	return a.summarizeMCPServer(name, "global", key, saved), nil
}

func (a *App) mergeMCPVariables(ctx context.Context, existing []domain.MCPServerVariable, plain, secret map[string]string) ([]domain.MCPServerVariable, error) {
	byName := make(map[string]domain.MCPServerVariable, len(existing)+len(plain)+len(secret))
	for _, v := range existing {
		byName[v.Name] = v
	}
	for k, v := range plain {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if secrets.IsSensitiveKey(key) && v != "" && !(strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}")) && a.secrets != nil {
			ref, err := a.secrets.Put(ctx, v)
			if err != nil {
				return nil, err
			}
			byName[key] = domain.MCPServerVariable{Name: key, Sensitive: true, SecretRef: ref}
			continue
		}
		byName[key] = domain.MCPServerVariable{Name: key, Value: v}
	}
	for k, v := range secret {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if a.secrets == nil {
			return nil, fmt.Errorf("secret store is unavailable")
		}
		ref, err := a.secrets.Put(ctx, v)
		if err != nil {
			return nil, err
		}
		byName[key] = domain.MCPServerVariable{Name: key, Sensitive: true, SecretRef: ref}
	}
	names := slices.Sorted(maps.Keys(byName))
	out := make([]domain.MCPServerVariable, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out, nil
}

func (a *App) ToggleMCPServer(ctx context.Context, in domain.MCPServerToggleInput) (domain.MCPServerSummary, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	if in.ProjectID != "" {
		cfg := a.Config()
		var saved domain.MCPServerConfig
		var scopeKey string
		_, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides)+1)
			maps.Copy(overrides, p.MCPServerOverrides)
			ov, hasOv := overrides[name]
			globalSrv, hasGlobal := cfg.MCPServers[name]
			if !hasOv && !hasGlobal {
				return fmt.Errorf("MCP server %q not found", name)
			}
			currentEnabled := globalSrv.Enabled
			currentEager := globalSrv.StartEager
			tr := globalSrv.Transport
			if hasOv {
				currentEnabled = ov.Enabled
				if ov.StartEager != nil {
					currentEager = *ov.StartEager
				}
				if ov.Transport != nil {
					tr = *ov.Transport
				}
			}
			nextEnabled := currentEnabled
			nextEager := currentEager
			if in.Enabled != nil {
				nextEnabled = *in.Enabled
			} else if in.StartEager == nil {
				nextEnabled = !currentEnabled
			}
			if in.StartEager != nil {
				nextEager = *in.StartEager
			}
			ov.Enabled = nextEnabled
			ov.StartEager = &nextEager
			overrides[name] = ov
			p.MCPServerOverrides = overrides
			saved = domain.MCPServerConfig{Enabled: nextEnabled, StartEager: nextEager, Transport: tr}
			scopeKey = mcpScopeKey(in.ProjectID, name, ov.Transport != nil)
			return nil
		})
		if err != nil {
			return domain.MCPServerSummary{}, err
		}
		if a.tools != nil && a.tools.Gateway() != nil {
			a.tools.Gateway().Invalidate(scopeKey)
		}
		return a.summarizeMCPServer(name, "project", scopeKey, saved), nil
	}

	var saved domain.MCPServerConfig
	_, err = a.UpdateConfig(func(cfg *config.Config) error {
		srv, ok := cfg.MCPServers[name]
		if !ok {
			return fmt.Errorf("MCP server %q not found", name)
		}
		if in.Enabled != nil {
			srv.Enabled = *in.Enabled
		} else if in.StartEager == nil {
			srv.Enabled = !srv.Enabled
		}
		if in.StartEager != nil {
			srv.StartEager = *in.StartEager
		}
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
		maps.Copy(next, cfg.MCPServers)
		next[name] = srv
		cfg.MCPServers = next
		saved = srv
		return nil
	})
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	scopeKey := mcpScopeKey("", name, false)
	if a.tools != nil && a.tools.Gateway() != nil {
		a.tools.Gateway().Invalidate(scopeKey)
	}
	return a.summarizeMCPServer(name, "global", scopeKey, saved), nil
}

func (a *App) RemoveMCPServer(ctx context.Context, in domain.MCPServerRemoveInput) (bool, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return false, err
	}
	if in.ProjectID != "" {
		removed := false
		hadTransport := false
		_, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
			ov, ok := p.MCPServerOverrides[name]
			if !ok {
				return nil
			}
			hadTransport = ov.Transport != nil
			overrides := make(map[string]domain.MCPServerProjectOverride, len(p.MCPServerOverrides))
			maps.Copy(overrides, p.MCPServerOverrides)
			delete(overrides, name)
			p.MCPServerOverrides = overrides
			removed = true
			return nil
		})
		if err != nil {
			return false, err
		}
		if removed && hadTransport && a.tools != nil {
			key := mcpScopeKey(in.ProjectID, name, true)
			if gw := a.tools.Gateway(); gw != nil {
				gw.Invalidate(key)
			}
			if broker := a.tools.OAuth(); broker != nil {
				_ = broker.Logout(key)
			}
		}
		return removed, nil
	}

	removed := false
	_, err = a.UpdateConfig(func(cfg *config.Config) error {
		if _, ok := cfg.MCPServers[name]; !ok {
			return nil
		}
		next := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
		maps.Copy(next, cfg.MCPServers)
		delete(next, name)
		cfg.MCPServers = next
		removed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if removed && a.tools != nil {
		key := mcpScopeKey("", name, false)
		if gw := a.tools.Gateway(); gw != nil {
			gw.Invalidate(key)
		}
		if broker := a.tools.OAuth(); broker != nil {
			_ = broker.Logout(key)
		}
	}
	return removed, nil
}

func (a *App) resolveOneMCPServer(ctx context.Context, projectID domain.ProjectID, name string) (domain.ResolvedMCPServer, string, error) {
	cfg := a.Config()
	var projPtr *domain.Project
	if projectID != "" {
		p, ok, err := a.store.Projects().Get(ctx, projectID, false)
		if err != nil {
			return domain.ResolvedMCPServer{}, "", err
		}
		if !ok {
			return domain.ResolvedMCPServer{}, "", fmt.Errorf("project %s not found", projectID)
		}
		projPtr = &p
	}
	overrides := &domain.ThreadToolOverrides{MCPServers: map[string]bool{name: true}}
	resolved := secrets.ResolveAgentTools(ctx, cfg, projPtr, overrides, a.secrets)
	for _, resErr := range resolved.Errors {
		if resErr.Server == name {
			return domain.ResolvedMCPServer{}, "", resErr
		}
	}
	for _, srv := range resolved.Servers {
		if srv.Name == name {
			return srv, srv.ScopeKey, nil
		}
	}
	return domain.ResolvedMCPServer{}, "", fmt.Errorf("MCP server %q not found", name)
}

func (a *App) MCPOAuthLogin(ctx context.Context, in domain.MCPOAuthLoginInput) (domain.MCPOAuthLoginResult, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPOAuthLoginResult{}, err
	}
	if a.tools == nil || a.tools.OAuth() == nil {
		return domain.MCPOAuthLoginResult{}, fmt.Errorf("MCP OAuth broker is unavailable")
	}
	srv, scopeKey, err := a.resolveOneMCPServer(ctx, in.ProjectID, name)
	if err != nil {
		return domain.MCPOAuthLoginResult{}, err
	}
	if srv.Type != "http" {
		return domain.MCPOAuthLoginResult{}, fmt.Errorf("MCP server %q is a %s server; OAuth requires an HTTP server", name, srv.Type)
	}
	if srv.OAuth == nil {
		enabled := true
		_, _ = a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
			ProjectID:    in.ProjectID,
			Name:         name,
			Edit:         true,
			OAuthEnabled: &enabled,
		})
		srv.OAuth = &domain.MCPOAuthConfig{}
	}
	start, err := a.tools.OAuth().StartLogin(ctx, scopeKey, srv, in.NoBrowser)
	if err != nil {
		return domain.MCPOAuthLoginResult{}, err
	}
	if !in.Wait {
		return domain.MCPOAuthLoginResult{
			Name:      name,
			AuthURL:   start.AuthURL,
			Completed: false,
			Status:    a.tools.OAuth().Status(scopeKey, srv.OAuth),
		}, nil
	}
	select {
	case <-ctx.Done():
		return domain.MCPOAuthLoginResult{}, ctx.Err()
	case outcome := <-start.Done:
		if outcome.Err != nil {
			return domain.MCPOAuthLoginResult{
				Name:      name,
				AuthURL:   start.AuthURL,
				Completed: false,
				Status:    outcome.Status,
			}, outcome.Err
		}
		if gw := a.tools.Gateway(); gw != nil {
			gw.Invalidate(scopeKey)
		}
		return domain.MCPOAuthLoginResult{
			Name:      name,
			AuthURL:   start.AuthURL,
			Completed: true,
			Status:    outcome.Status,
		}, nil
	}
}

func (a *App) MCPOAuthLogout(ctx context.Context, in domain.MCPOAuthLogoutInput) (domain.MCPServerSummary, error) {
	name, err := domain.ValidateMCPServerName(in.Name)
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	if a.tools == nil || a.tools.OAuth() == nil {
		return domain.MCPServerSummary{}, fmt.Errorf("MCP OAuth broker is unavailable")
	}
	_, scopeKey, err := a.resolveOneMCPServer(ctx, in.ProjectID, name)
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	if err := a.tools.OAuth().Logout(scopeKey); err != nil {
		return domain.MCPServerSummary{}, err
	}
	if gw := a.tools.Gateway(); gw != nil {
		gw.Invalidate(scopeKey)
	}
	servers, err := a.ListMCPServers(ctx, in.ProjectID)
	if err != nil {
		return domain.MCPServerSummary{}, err
	}
	for _, s := range servers {
		if s.Name == name {
			return s, nil
		}
	}
	return domain.MCPServerSummary{Name: name}, nil
}

func (a *App) DiscoverExternalMCPServers(ctx context.Context, projectID domain.ProjectID) ([]domain.DiscoveredMCPServer, error) {
	workspaceRoot := ""
	existing := map[string]bool{}
	for name := range a.Config().MCPServers {
		existing[name] = true
	}
	if projectID != "" {
		p, ok, err := a.store.Projects().Get(ctx, projectID, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("project %s not found", projectID)
		}
		workspaceRoot = p.WorkspaceRoot
		for name := range p.MCPServerOverrides {
			existing[name] = true
		}
	}
	userHome, _ := os.UserHomeDir()
	return mcpdiscover.Discover(mcpdiscover.Options{
		UserHomeDir:   userHome,
		WorkspaceRoot: workspaceRoot,
		ExistingNames: existing,
	}), nil
}

func (a *App) ImportExternalMCPServers(ctx context.Context, in domain.ImportExternalMCPInput) (domain.ImportExternalMCPResult, error) {
	discovered, err := a.DiscoverExternalMCPServers(ctx, in.ProjectID)
	if err != nil {
		return domain.ImportExternalMCPResult{}, err
	}

	var toImport []struct {
		entry      domain.DiscoveredMCPServer
		targetName string
	}
	if len(in.Selections) > 0 {
		for _, sel := range in.Selections {
			for _, item := range discovered {
				if sel.Source != "" && !strings.EqualFold(sel.Source, item.Source) {
					continue
				}
				if sel.SourcePath != "" && sel.SourcePath != item.SourcePath {
					continue
				}
				if sel.RawName != item.RawName && sel.RawName != item.Name {
					continue
				}
				target := item.Name
				if strings.TrimSpace(sel.TargetName) != "" {
					target = strings.TrimSpace(sel.TargetName)
				}
				toImport = append(toImport, struct {
					entry      domain.DiscoveredMCPServer
					targetName string
				}{entry: item, targetName: target})
				break
			}
		}
	} else {
		sourceFilter := strings.ToLower(strings.TrimSpace(in.Source))
		for _, item := range discovered {
			if sourceFilter != "" && sourceFilter != "all" && item.Source != sourceFilter {
				continue
			}
			if !in.All && item.AlreadyExists {
				continue
			}
			toImport = append(toImport, struct {
				entry      domain.DiscoveredMCPServer
				targetName string
			}{entry: item, targetName: item.Name})
		}
	}

	var result domain.ImportExternalMCPResult
	for _, candidate := range toImport {
		validName, nameErr := domain.ValidateMCPServerName(candidate.targetName)
		if nameErr != nil {
			result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %v", candidate.entry.RawName, nameErr))
			continue
		}
		if candidate.entry.AlreadyExists && !in.All && len(in.Selections) == 0 {
			result.Skipped = append(result.Skipped, fmt.Sprintf("%s: already exists", validName))
			continue
		}
		plainEnv := map[string]string{}
		secretEnv := map[string]string{}
		for _, v := range candidate.entry.Transport.Env {
			if raw, ok := candidate.entry.SecretValues["env:"+v.Name]; ok {
				secretEnv[v.Name] = raw
			} else if !v.ValueRedacted {
				plainEnv[v.Name] = v.Value
			}
		}
		plainHeaders := map[string]string{}
		secretHeaders := map[string]string{}
		for _, v := range candidate.entry.Transport.Headers {
			if raw, ok := candidate.entry.SecretValues["header:"+v.Name]; ok {
				secretHeaders[v.Name] = raw
			} else if !v.ValueRedacted {
				plainHeaders[v.Name] = v.Value
			}
		}
		enabled := true
		upsertIn := domain.MCPServerUpsertInput{
			ProjectID:     in.ProjectID,
			Name:          validName,
			Edit:          candidate.entry.AlreadyExists,
			Enabled:       &enabled,
			Command:       candidate.entry.Transport.Command,
			Args:          candidate.entry.Transport.Args,
			ArgsSet:       candidate.entry.Transport.Type == "stdio",
			Env:           plainEnv,
			SecretEnv:     secretEnv,
			URL:           candidate.entry.Transport.URL,
			Headers:       plainHeaders,
			SecretHeaders: secretHeaders,
		}
		summary, upErr := a.UpsertMCPServer(ctx, upsertIn)
		if upErr != nil {
			result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %v", validName, upErr))
			continue
		}
		result.Imported = append(result.Imported, summary)
	}
	return result, nil
}

func (a *App) ListSkills(ctx context.Context, projectID domain.ProjectID) ([]domain.SkillStatus, error) {
	cfg := a.Config()
	var projPtr *domain.Project
	workspaceRoot := ""
	if projectID != "" {
		p, ok, err := a.store.Projects().Get(ctx, projectID, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("project %s not found", projectID)
		}
		projPtr = &p
		workspaceRoot = p.WorkspaceRoot
	}
	userHome, _ := os.UserHomeDir()
	discovered := prompt.Skills(workspaceRoot, userHome, nil)
	effectiveDisabled := map[string]bool{}
	for _, s := range secrets.DisabledSkills(cfg, projPtr, nil) {
		effectiveDisabled[s] = true
	}
	globalDisabled := map[string]bool{}
	for _, s := range cfg.DisabledSkills {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			globalDisabled[trimmed] = true
		}
	}

	byName := map[string]domain.SkillStatus{}
	for _, sk := range discovered {
		st := domain.SkillStatus{
			Name:           sk.Name,
			Path:           sk.Path,
			Disabled:       effectiveDisabled[sk.Name],
			GlobalDisabled: globalDisabled[sk.Name],
		}
		if projPtr != nil {
			if ov, ok := projPtr.DisabledSkillsOverride[sk.Name]; ok {
				v := ov
				st.ProjectOverride = &v
			}
		}
		byName[sk.Name] = st
	}
	for name := range globalDisabled {
		if _, exists := byName[name]; !exists {
			st := domain.SkillStatus{
				Name:           name,
				Disabled:       effectiveDisabled[name],
				GlobalDisabled: true,
			}
			if projPtr != nil {
				if ov, ok := projPtr.DisabledSkillsOverride[name]; ok {
					v := ov
					st.ProjectOverride = &v
				}
			}
			byName[name] = st
		}
	}
	if projPtr != nil {
		for name, ov := range projPtr.DisabledSkillsOverride {
			if _, exists := byName[name]; !exists {
				v := ov
				byName[name] = domain.SkillStatus{
					Name:            name,
					Disabled:        effectiveDisabled[name],
					GlobalDisabled:  globalDisabled[name],
					ProjectOverride: &v,
				}
			}
		}
	}

	names := slices.Sorted(maps.Keys(byName))
	out := make([]domain.SkillStatus, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out, nil
}

func (a *App) SetSkillDisabled(ctx context.Context, in domain.SetSkillDisabledInput) (domain.SkillStatus, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.SkillStatus{}, fmt.Errorf("skill name is required")
	}
	if in.ProjectID != "" {
		_, err := a.engine.Projects.MutateProject(ctx, in.ProjectID, func(p *domain.Project) error {
			overrides := make(map[string]bool, len(p.DisabledSkillsOverride)+1)
			maps.Copy(overrides, p.DisabledSkillsOverride)
			overrides[name] = in.Disabled
			p.DisabledSkillsOverride = overrides
			return nil
		})
		if err != nil {
			return domain.SkillStatus{}, err
		}
	} else {
		_, err := a.UpdateConfig(func(cfg *config.Config) error {
			set := make(map[string]bool, len(cfg.DisabledSkills)+1)
			for _, s := range cfg.DisabledSkills {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					set[trimmed] = true
				}
			}
			if in.Disabled {
				set[name] = true
			} else {
				delete(set, name)
			}
			next := slices.Sorted(maps.Keys(set))
			cfg.DisabledSkills = next
			return nil
		})
		if err != nil {
			return domain.SkillStatus{}, err
		}
	}
	skills, err := a.ListSkills(ctx, in.ProjectID)
	if err != nil {
		return domain.SkillStatus{}, err
	}
	for _, s := range skills {
		if s.Name == name {
			return s, nil
		}
	}
	return domain.SkillStatus{Name: name, Disabled: in.Disabled}, nil
}
