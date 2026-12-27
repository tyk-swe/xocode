package app

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/mcpserver"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	MCPBridgeCommand  = "mcp-bridge"
	ACPMCPCallCommand = "acp-mcp-call"
)

func newToolServer(homeDir string, mcpCfg config.ExternalMCPConfig) (*mcpserver.Server, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the xocode executable: %w", err)
	}
	return mcpserver.New(mcpserver.Config{
		RunDir:             filepath.Join(homeDir, config.RunDirName),
		Bridge:             []string{executable, MCPBridgeCommand},
		ExternalAddr:       mcpCfg.ListenAddr(),
		AllowLocalWebhooks: mcpCfg.AllowLocalWebhooks,
	}), nil
}

func (a *App) ExternalMCPURL() string {
	if a.tools == nil {
		return ""
	}
	return a.tools.ExternalURL()
}

func (a *App) CreateExternalMCPToken(ctx context.Context, label string, scope domain.ExternalMCPScope, ttl time.Duration) (domain.ExternalMCPTokenCreateResult, error) {
	if !a.Config().ManagedPolicy.AllowsExternalMCP() {
		return domain.ExternalMCPTokenCreateResult{}, fmt.Errorf("%w: external MCP gateway is disabled by managed policy (mcp.allow_external = false)", config.ErrPolicyViolation)
	}
	if !domain.ValidExternalMCPScope(scope) {
		return domain.ExternalMCPTokenCreateResult{}, fmt.Errorf("invalid MCP scope %q", scope)
	}
	if ttl <= 0 {
		ttl = domain.DefaultExternalMCPTokenTTL
	}
	now := time.Now().UTC()
	tok := domain.ExternalMCPToken{
		ID:        domain.NewExternalMCPTokenID(),
		Label:     strings.TrimSpace(label),
		Scope:     scope,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	secret := "xo_mcp_" + rand.Text()
	if err := a.store.MCPTokens().Create(ctx, tok, secret); err != nil {
		return domain.ExternalMCPTokenCreateResult{}, err
	}
	return domain.ExternalMCPTokenCreateResult{Token: tok, Secret: secret}, nil
}

func (a *App) ListExternalMCPTokens(ctx context.Context, includeRevoked bool) ([]domain.ExternalMCPToken, error) {
	return a.store.MCPTokens().List(ctx, includeRevoked)
}

func (a *App) RevokeExternalMCPToken(ctx context.Context, id domain.ExternalMCPTokenID) (bool, error) {
	if a.tools != nil {
		return a.tools.RevokeExternalToken(ctx, id)
	}
	return a.store.MCPTokens().Revoke(ctx, id, time.Now().UTC())
}

func (a *App) ListProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.ProjectToolApproval, error) {
	return a.store.ToolApprovals().List(ctx, projectID, providerID)
}

func (a *App) ListSessionToolApprovals(_ context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) ([]domain.SessionToolApproval, error) {
	if a.tools == nil {
		return nil, nil
	}
	return a.tools.ListSessionToolApprovals(projectID, providerID), nil
}

func (a *App) RevokeSessionToolApproval(_ context.Context, sessionID domain.ProviderSessionID, toolName string) (bool, error) {
	if a.tools == nil {
		return false, nil
	}
	return a.tools.RevokeSessionToolApproval(sessionID, toolName), nil
}

func (a *App) RevokeProjectToolApproval(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID, toolName string) (bool, error) {
	revoked, err := a.store.ToolApprovals().Revoke(ctx, projectID, providerID, toolName)
	if err != nil {
		return false, err
	}
	if a.tools != nil {
		a.tools.InvalidateToolApproval(projectID, providerID, toolName)
	}
	return revoked, nil
}

func (a *App) ResetProjectToolApprovals(ctx context.Context, projectID domain.ProjectID, providerID domain.ProviderInstanceID) (int64, error) {
	count, err := a.store.ToolApprovals().ResetAll(ctx, projectID, providerID)
	if err != nil {
		return 0, err
	}
	if a.tools != nil {
		a.tools.ResetToolApprovals(projectID, providerID)
	}
	return count, nil
}

func (a *App) serveTools() error {
	return a.tools.Serve(mcpserver.Backend{
		Engine: a.engine, Store: a.store, Registry: a.registry,
		Providers:        a.CachedProviderModels,
		RefreshProviders: a.refreshProviderModels,
		Workflows:        a.workflows,
		Attachments:      &a.attachments,
		Secrets:          a.secrets,
		Scheduler:        a.scheduler,
		Forge:            a.forgeClient,
		Trackers: func(ctx context.Context, tracker domain.IssueTracker) (forge.IssueTracker, error) {
			return a.openTracker(ctx, tracker)
		},
		PRGuides:     a.prGuides,
		TextGen:      a.textGen,
		Config:       a.Config,
		UpdateConfig: a.UpdateConfig,
		PeerLinks:    a,
	})
}

func BridgeAgentTools(ctx context.Context, getenv func(string) string, in io.ReadCloser, out io.WriteCloser) error {
	server := provider.ToolServer{
		URL:          getenv(provider.ToolServerURLEnv),
		Token:        getenv(provider.ToolServerTokenEnv),
		ExposureMode: getenv(provider.ToolExposureEnv),
	}
	if server.URL == "" || server.Token == "" {
		return fmt.Errorf("%s is started by xocode for a coding agent and needs %s and %s",
			MCPBridgeCommand, provider.ToolServerURLEnv, provider.ToolServerTokenEnv)
	}
	return mcpserver.Bridge(ctx, server, in, out)
}

func CallAgentTool(ctx context.Context, getenv func(string) string, toolName, argsJSON string) (string, error) {
	server := provider.ToolServer{
		URL:          getenv(provider.ToolServerURLEnv),
		Token:        getenv(provider.ToolServerTokenEnv),
		ExposureMode: getenv(provider.ToolExposureEnv),
	}
	if server.URL == "" || server.Token == "" {
		return "", fmt.Errorf("%s is started by xocode for a coding agent and needs %s and %s",
			ACPMCPCallCommand, provider.ToolServerURLEnv, provider.ToolServerTokenEnv)
	}
	return mcpserver.CallOnce(ctx, server, toolName, argsJSON)
}
