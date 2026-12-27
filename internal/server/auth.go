package server

import (
	"context"
	"crypto/subtle"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/rpc"
)

type authScopeContextKey struct{}
type authTokenIDContextKey struct{}

func withAuthScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, authScopeContextKey{}, scope)
}

func authScopeFromContext(ctx context.Context) string {
	scope, _ := ctx.Value(authScopeContextKey{}).(string)
	return scope
}

func withAuthTokenID(ctx context.Context, tokenID string) context.Context {
	return context.WithValue(ctx, authTokenIDContextKey{}, tokenID)
}

func authTokenIDFromContext(ctx context.Context) string {
	tokenID, _ := ctx.Value(authTokenIDContextKey{}).(string)
	return tokenID
}

func authorizeRequest(
	r *http.Request,
	localToken string,
	pairingTokens []config.PairingToken,
	allowedOrigins []string,
	remoteMode bool,
	allowPairing bool,
	versionPrefix string,
) (int, string, string, string) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if !originAllowed(origin, allowedOrigins) {
			return http.StatusForbidden, "origin not allowed", "", ""
		}
	} else if remoteMode && len(allowedOrigins) > 0 {
		return http.StatusForbidden, "missing origin", "", ""
	}

	authHeader := r.Header.Get("Authorization")
	rawToken, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok || rawToken == "" {
		return http.StatusUnauthorized, "unauthorized", "", ""
	}

	grantedScope := ""
	tokenID := ""
	if subtle.ConstantTimeCompare([]byte(rawToken), []byte(localToken)) == 1 {
		grantedScope = config.PairingScopeFullAccess
	} else {
		if !allowPairing {
			if strings.HasPrefix(rawToken, "xop_") {
				return http.StatusForbidden, "remote pairing tokens are disabled by managed policy", "", ""
			}
			return http.StatusUnauthorized, "unauthorized", "", ""
		}
		tokenHash := config.HashPairingToken(rawToken)
		now := time.Now().UTC()
		for _, pt := range pairingTokens {
			if pt.IsExpired(now) {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(tokenHash), []byte(pt.TokenHash)) == 1 {
				grantedScope = pt.Scope
				tokenID = pt.ID
				break
			}
		}
	}
	if grantedScope == "" {
		return http.StatusUnauthorized, "unauthorized", "", ""
	}

	methodName := strings.TrimPrefix(r.URL.Path, versionPrefix)
	methodName = strings.TrimPrefix(methodName, "/")
	required := requiredScopeForMethod(methodName)
	if !config.PairingScopeAllows(grantedScope, required) {
		return http.StatusForbidden, "insufficient token scope", "", ""
	}
	return http.StatusOK, "", grantedScope, tokenID
}

func originAllowed(origin string, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	return slices.ContainsFunc(allowed, func(a string) bool {
		return strings.EqualFold(strings.TrimSpace(a), origin)
	})
}

func requiredScopeForMethod(method string) string {
	switch method {
	case "status",
		"events",
		string(rpc.Config),
		string(rpc.PeerInfo),
		string(rpc.RevokeCurrentPairingToken),
		string(rpc.PeerMCPCall),
		string(rpc.ListProjects),
		string(rpc.ListThreads),
		string(rpc.GetThread),
		string(rpc.LoadSnapshot),
		string(rpc.DiffThread),
		string(rpc.DiffCheckpoint),
		string(rpc.InspectHealth),
		string(rpc.UsageLimits),
		string(rpc.UsageReport),
		string(rpc.ShowProject),
		string(rpc.Search),
		string(rpc.ProbeProvider),
		string(rpc.ProviderCatalog),
		string(rpc.ProbeProviders),
		string(rpc.DiscoverAllProviderModels),
		string(rpc.DiscoverProviderModelsFor),
		string(rpc.ListFavoriteModels),
		string(rpc.ListWorkflowRuns),
		string(rpc.WorkflowRun),
		string(rpc.OpenWorkflowAsks),
		string(rpc.FindWorkflowWait),
		string(rpc.ResolveProject),
		string(rpc.TraceSummary),
		string(rpc.ListMCPServers),
		string(rpc.GetMCPServer),
		string(rpc.GetMCPOAuthStatus),
		string(rpc.UIGetThread),
		string(rpc.UIDiffThread),
		string(rpc.UIDiffCheckpoint),
		string(rpc.UIListProviders),
		string(rpc.UIDiscoverProviderModels),
		string(rpc.UIListWorkflows),
		string(rpc.UIListWorkflowDefs),
		string(rpc.ListProjectToolApprovals),
		string(rpc.ListSessionToolApprovals):
		return config.PairingScopeReadOnly

	case string(rpc.EnsureProject),
		string(rpc.CreateThread),
		string(rpc.ForkThread),
		string(rpc.MoveThread),
		string(rpc.RegenerateThreadTitle),
		string(rpc.SendPrompt),
		string(rpc.SwitchProvider),
		string(rpc.WaitEffects),
		string(rpc.WaitForSentMessage),
		string(rpc.WaitThread),
		string(rpc.StartWorkflow),
		string(rpc.CancelWorkflow),
		string(rpc.ResumeWorkflow),
		string(rpc.SignalWorkflow),
		string(rpc.AnswerWorkflowAsk),
		string(rpc.WithdrawWorkflowAsk),
		string(rpc.ExportThreadHandoff),
		string(rpc.ImportThreadHandoff),
		string(rpc.UIAddProject),
		string(rpc.UICreateThread),
		string(rpc.UIForkThread),
		string(rpc.UISwitchProvider),
		string(rpc.UISendMessage),
		string(rpc.UIRespondRuntimeRequest),
		string(rpc.UIEditQueuedRun),
		string(rpc.UIWriteTempSecret),
		string(rpc.UIDeleteTempSecret),
		string(rpc.UIStartWorkflow),
		string(rpc.UICancelWorkflow),
		string(rpc.UIAnswerWorkflowAsk),
		string(rpc.UIResumeWorkflow):
		return config.PairingScopeOperate
	default:
		return config.PairingScopeFullAccess
	}
}
