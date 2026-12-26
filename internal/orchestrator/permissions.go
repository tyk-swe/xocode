package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type PermissionRuleManager interface {
	ResolvePermissionRules(ctx context.Context, projectID domain.ProjectID) ([]domain.ResolvedPermissionRule, string, error)
	SavePermissionRule(ctx context.Context, projectID domain.ProjectID, rule domain.PermissionRule) (domain.PermissionRuleTier, error)
}

const permissionApplyTimeout = 10 * time.Second

type permissionOutcome int

const (
	permissionUnchanged permissionOutcome = iota
	permissionApplied
	permissionDeferred
	permissionFailed
)

func (m *SessionManager) TightenPermissions(
	ctx context.Context,
	threadID domain.ThreadID,
	runtimeMode domain.RuntimeMode,
	interactionMode domain.InteractionMode,
) permissionOutcome {
	m.mu.RLock()
	ms := m.byThread[threadID]
	var current provider.RuntimePolicy
	shared := false
	if ms != nil {
		current = ms.policy
		shared = len(ms.refThreads) > 1
	}
	m.mu.RUnlock()
	if ms == nil {
		return permissionUnchanged
	}
	target := current
	target.RuntimeMode = domain.StricterRuntimeMode(current.RuntimeMode, runtimeMode)
	if interactionMode == domain.InteractionModePlan {
		target.InteractionMode = interactionMode
	}
	if target.RuntimeMode == current.RuntimeMode && target.InteractionMode == current.InteractionMode {
		return permissionUnchanged
	}
	if shared {
		return permissionDeferred
	}
	if err := ms.handle.ApplyRuntimePolicy(ctx, target); errors.Is(err, provider.ErrUnsupported) {
		return permissionDeferred
	} else if err != nil {
		return permissionFailed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ms.policy.RuntimeMode = domain.StricterRuntimeMode(ms.policy.RuntimeMode, target.RuntimeMode)
	if target.InteractionMode == domain.InteractionModePlan {
		ms.policy.InteractionMode = domain.InteractionModePlan
	}
	return permissionApplied
}

func withinPermissionCeiling(thread domain.AppThread, ceiling *domain.PermissionCeiling) error {
	if ceiling == nil || !domain.TightensPermissions(thread.RuntimeMode, ceiling.RuntimeMode, thread.InteractionMode, ceiling.InteractionMode) {
		return nil
	}
	return fmt.Errorf("%w: thread %s now runs as %s in %s mode, above the %s in %s mode this message was sent with",
		ErrCommandRejected, thread.ID, thread.RuntimeMode, thread.InteractionMode, ceiling.RuntimeMode, ceiling.InteractionMode)
}

func (p CommandPolicy) tighteningEffects(
	cmdID domain.CommandID,
	before domain.AppThread,
	proj *domain.ThreadProjection,
) []domain.PendingOutboxEffect {
	run := p.workingRun(proj)
	if run == nil || !domain.TightensPermissions(
		before.RuntimeMode, proj.Thread.RuntimeMode,
		before.InteractionMode, proj.Thread.InteractionMode,
	) {
		return nil
	}
	return []domain.PendingOutboxEffect{{
		ID:        domain.EffectID(deterministicPrefixedID("eff", cmdID, proj.Thread.ID, "permissions")),
		CommandID: cmdID,
		ThreadID:  proj.Thread.ID,
		Request:   domain.OutboxEffectRequest{Type: domain.EffectProviderApplyPermissionMode, RunID: &run.ID},
	}}
}

func (p CommandPolicy) workingRun(proj *domain.ThreadProjection) *domain.Run {
	if active := p.ActiveRun(proj); active != nil && active.Status != domain.RunStatusWaiting {
		return active
	}
	for _, sub := range runningNativeSubagents(proj) {
		if sub.RunID != nil {
			return findRun(proj, *sub.RunID)
		}
	}
	return nil
}

func (w *Runtime) handleApplyPermissionMode(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || eff.Request.RunID == nil {
		return err
	}
	working := w.policy.workingRun(&proj)
	if working == nil || working.ID != *eff.Request.RunID {
		return nil
	}
	applyCtx, cancel := context.WithTimeout(ctx, permissionApplyTimeout)
	defer cancel()
	outcome := w.sessions.TightenPermissions(applyCtx, eff.ThreadID, proj.Thread.RuntimeMode, proj.Thread.InteractionMode)
	if outcome == permissionUnchanged {
		return nil
	}
	cmdID := domain.CommandID("cmd_permissions_" + string(eff.ID))
	_, err = w.amendThread(ctx, eff.ThreadID, cmdID, domain.CmdThreadRuntimeModeSet,
		func(change *threadChange) error {
			run := findRun(change.proj, *eff.Request.RunID)
			if run == nil {
				return nil
			}
			return change.emitItem(permissionNotice(change, *run, outcome))
		})
	return err
}

func permissionNotice(change *threadChange, run domain.Run, outcome permissionOutcome) domain.TurnItem {
	target, remedy := "the running turn", "Interrupt the run to apply them now"
	if domain.IsRunTerminal(run.Status) || run.Status == domain.RunStatusWaiting {
		target, remedy = "the background subagents", "Stop the thread to end them"
	}
	level, text := "warning", "Tighter permissions apply from the next turn. "+remedy
	switch outcome {
	case permissionApplied:
		level, text = "info", "Tighter permissions now apply to "+target
	case permissionFailed:
		text = "Tighter permissions could not be applied to " + target + ". " + remedy
	}
	return domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    change.proj.Thread.ID,
		RunID:       &run.ID,
		NodeID:      run.RootNodeID,
		Status:      domain.TurnItemStatusCompleted,
		Text:        text,
		NoticeLevel: level,
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &change.now,
		UpdatedAt:   change.now,
	}
}

func looseningNotice(change *threadChange, run domain.Run) domain.TurnItem {
	target := "The running turn keeps stricter permissions"
	if domain.IsRunTerminal(run.Status) || run.Status == domain.RunStatusWaiting {
		target = "The background subagents keep stricter permissions"
	}
	return domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    change.proj.Thread.ID,
		RunID:       &run.ID,
		NodeID:      run.RootNodeID,
		Status:      domain.TurnItemStatusCompleted,
		Text:        "Looser permissions apply from the next turn. " + target,
		NoticeLevel: "info",
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &change.now,
		UpdatedAt:   change.now,
	}
}
func isRuleEvaluatedRequestKind(kind domain.RequestKind) bool {
	switch kind {
	case domain.RequestKindCommand,
		domain.RequestKindFileRead,
		domain.RequestKindFileChange,
		domain.RequestKindMCPElicitation,
		domain.RequestKindDynamicToolCall,
		domain.RequestKindPermission:
		return true
	default:
		return false
	}
}

func findRequestToolItem(proj *domain.ThreadProjection, req domain.RuntimeRequest) *domain.TurnItem {
	if proj == nil || req.ToolItemID == nil || *req.ToolItemID == "" {
		return nil
	}
	if i := slices.IndexFunc(proj.TurnItems, func(it domain.TurnItem) bool { return it.ID == *req.ToolItemID }); i >= 0 {
		item := proj.TurnItems[i]
		return &item
	}
	return nil
}

func extractPermissionEvalInput(proj *domain.ThreadProjection, req domain.RuntimeRequest, workspaceRoot string) domain.PermissionEvalInput {
	input := domain.PermissionEvalInput{
		Kind:          req.Kind,
		WorkspaceRoot: workspaceRoot,
	}
	if proj != nil && strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		input.WorkspaceRoot = proj.Thread.WorktreePath
	}
	item := findRequestToolItem(proj, req)
	if item != nil {
		input.Command = strings.TrimSpace(item.Command)
		input.ToolName = strings.TrimSpace(item.ToolName)
		if p := strings.TrimSpace(item.FileName); p != "" {
			input.FilePaths = append(input.FilePaths, p)
		}
		for _, fc := range item.FileChanges {
			if p := strings.TrimSpace(fc.Path); p != "" {
				input.FilePaths = append(input.FilePaths, p)
			}
			if p := strings.TrimSpace(fc.OldPath); p != "" {
				input.FilePaths = append(input.FilePaths, p)
			}
		}
		for _, ed := range item.Edits {
			if p := strings.TrimSpace(ed.Path); p != "" {
				input.FilePaths = append(input.FilePaths, p)
			}
		}
	}
	if input.Command == "" && req.Kind == domain.RequestKindCommand {
		input.Command = domain.ExtractCommandFromPrompt(req.Prompt)
	}
	return input
}

func evaluateRuntimeRequestRules(
	change *threadChange,
	req domain.RuntimeRequest,
	rules []domain.ResolvedPermissionRule,
	workspaceRoot string,
) (domain.PermissionEvalResult, bool) {
	if !isRuleEvaluatedRequestKind(req.Kind) || len(rules) == 0 {
		return domain.PermissionEvalResult{}, false
	}
	input := extractPermissionEvalInput(change.proj, req, workspaceRoot)
	res := domain.EvaluatePermissionRules(input, rules)
	if !res.Matched {
		return domain.PermissionEvalResult{}, false
	}
	if res.Action == domain.PermissionRuleAllow {
		if !allowRulePermittedByThreadPolicy(change.proj, req) {
			return domain.PermissionEvalResult{}, false
		}
	}
	return res, true
}

func allowRulePermittedByThreadPolicy(proj *domain.ThreadProjection, req domain.RuntimeRequest) bool {
	if proj == nil {
		return false
	}
	if proj.Thread.InteractionMode == domain.InteractionModePlan && req.Kind != domain.RequestKindFileRead {
		return false
	}
	var run *domain.Run
	if req.RunID != nil {
		run = findRun(proj, *req.RunID)
	}
	if run == nil {
		run = CommandPolicy{}.ActiveRun(proj)
	}
	if run != nil && run.PermissionCeiling != nil {
		if run.PermissionCeiling.InteractionMode == domain.InteractionModePlan && req.Kind != domain.RequestKindFileRead {
			return false
		}
		if run.PermissionCeiling.RuntimeMode == domain.RuntimeModeApprovalRequired {
			return false
		}
		if withinPermissionCeiling(proj.Thread, run.PermissionCeiling) != nil {
			return false
		}
	}
	return true
}

func permissionRuleNotice(change *threadChange, req domain.RuntimeRequest, level, text string) domain.TurnItem {
	nodeID := req.NodeID
	var nodePtr *domain.NodeID
	if nodeID != "" {
		nodePtr = &nodeID
	}
	return domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    change.proj.Thread.ID,
		RunID:       req.RunID,
		NodeID:      nodePtr,
		Status:      domain.TurnItemStatusCompleted,
		Text:        text,
		NoticeLevel: level,
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &change.now,
		UpdatedAt:   change.now,
	}
}

func (e *Runtime) EnforceAllowedRuntimeMode(
	ctx context.Context,
	threadID domain.ThreadID,
	adapter provider.ProviderAdapter,
	runID *domain.RunID,
) (domain.RuntimeMode, bool, error) {
	caps := adapter.Capabilities()
	modeAllowed := func(mode domain.RuntimeMode) bool {
		return caps.SupportsRuntimeMode(mode) && e.policy.AllowsRuntimeMode(mode)
	}
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, threadID)
	if err != nil || !ok {
		return "", false, err
	}
	if modeAllowed(proj.Thread.RuntimeMode) {
		return proj.Thread.RuntimeMode, false, nil
	}
	fallback := domain.RuntimeModeApprovalRequired
	if !modeAllowed(fallback) {
		for _, candidate := range caps.RuntimePolicy.SupportedRuntimeModes {
			if e.policy.AllowsRuntimeMode(candidate) {
				fallback = candidate
				break
			}
		}
	}
	resolved := proj.Thread.RuntimeMode
	downgraded := false
	err = e.updateThread(ctx, threadID, func(change *threadChange) error {
		current := change.proj.Thread.RuntimeMode
		if modeAllowed(current) {
			resolved = current
			return nil
		}
		if err := change.emit(domain.EventThreadRuntimeModeUpdated, ThreadRuntimeModeUpdatedPayload{RuntimeMode: fallback}, runID, nil); err != nil {
			return err
		}
		var nodeID *domain.NodeID
		if runID != nil {
			if run := findRun(change.proj, *runID); run != nil {
				nodeID = run.RootNodeID
			}
		}
		policyOwner := adapter.DisplayName()
		if !e.policy.AllowsRuntimeMode(current) {
			policyOwner = "managed"
		}
		if err := change.emitItem(runtimeModeDowngradedNotice(change, current, fallback, policyOwner, runID, nodeID)); err != nil {
			return err
		}
		resolved = fallback
		downgraded = true
		return nil
	})
	if err != nil {
		return proj.Thread.RuntimeMode, false, err
	}
	return resolved, downgraded, nil
}

func runtimeModeDowngradedNotice(
	change *threadChange,
	from, to domain.RuntimeMode,
	providerName string,
	runID *domain.RunID,
	nodeID *domain.NodeID,
) domain.TurnItem {
	text := fmt.Sprintf(
		"Runtime mode downgraded from %s to %s because %s policy disallows %s",
		domain.RuntimeModeInfoFor(from).Label,
		domain.RuntimeModeInfoFor(to).Label,
		providerName,
		domain.RuntimeModeInfoFor(from).Label,
	)
	return domain.TurnItem{
		ID:          domain.TurnItemID(change.id("itm")),
		Type:        domain.TurnItemSystemNotice,
		ThreadID:    change.proj.Thread.ID,
		RunID:       runID,
		NodeID:      nodeID,
		Status:      domain.TurnItemStatusCompleted,
		Text:        text,
		NoticeLevel: "warning",
		CreatedBy:   domain.ActorSystem,
		CompletedAt: &change.now,
		UpdatedAt:   change.now,
	}
}
