package orchestrator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

const hookOutputLimit = 64 * 1024

type hookDecisionKind string

const (
	hookDecisionAsk   hookDecisionKind = "ask"
	hookDecisionAllow hookDecisionKind = "allow"
	hookDecisionDeny  hookDecisionKind = "deny"
	hookDecisionError hookDecisionKind = "error"
)

type hookPayload struct {
	Event            domain.LifecycleHookEvent `json:"event"`
	ThreadID         domain.ThreadID           `json:"thread_id"`
	RunID            string                    `json:"run_id,omitempty"`
	ProviderDriver   domain.ProviderDriverKind `json:"provider_driver,omitempty"`
	Cwd              string                    `json:"cwd"`
	ToolName         string                    `json:"tool_name,omitempty"`
	ToolItemID       string                    `json:"tool_item_id,omitempty"`
	ToolType         domain.TurnItemType       `json:"tool_type,omitempty"`
	Command          string                    `json:"command,omitempty"`
	FilePaths        []string                  `json:"file_paths,omitempty"`
	Input            any                       `json:"input,omitempty"`
	Output           string                    `json:"output,omitempty"`
	ExitCode         *int                      `json:"exit_code,omitempty"`
	Status           string                    `json:"status,omitempty"`
	RequestID        string                    `json:"request_id,omitempty"`
	RequestKind      domain.RequestKind        `json:"request_kind,omitempty"`
	PermissionPrompt string                    `json:"permission_prompt,omitempty"`
	Reason           string                    `json:"reason,omitempty"`
}

type hookJSONDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Feedback string `json:"feedback"`
	Message  string `json:"message"`
}

type hookExecutionResult struct {
	hook     config.ResolvedHook
	status   domain.TurnItemStatus
	exitCode *int
	output   string
	decision hookDecisionKind
	reason   string
}

type resolvedHookSet struct {
	hooks         []config.ResolvedHook
	untrustedRepo bool
	repoHash      string
	project       domain.Project
}

func isToolTurnItem(itemType domain.TurnItemType) bool {
	switch itemType {
	case domain.TurnItemFileChange,
		domain.TurnItemCommandExecution,
		domain.TurnItemFileRead,
		domain.TurnItemFileSearch,
		domain.TurnItemWebSearch,
		domain.TurnItemDynamicTool:
		return true
	default:
		return false
	}
}

func isTerminalTurnItemStatus(status domain.TurnItemStatus) bool {
	return status == domain.TurnItemStatusCompleted || status == domain.TurnItemStatusFailed
}

func isPermissionRequestKind(kind domain.RequestKind) bool {
	return kind != domain.RequestKindUserInput && kind != domain.RequestKindSecret
}

type repoHookCacheEntry struct {
	workspaceRoot   string
	exists          bool
	modTimeUnix     int64
	size            int64
	events          uint8
	loadErrNoticeID domain.TurnItemID
}

func hookEventBit(ev domain.LifecycleHookEvent) uint8 {
	switch ev {
	case domain.HookEventPreToolUse:
		return 1 << 0
	case domain.HookEventPostToolUse:
		return 1 << 1
	case domain.HookEventPermissionRequest:
		return 1 << 2
	case domain.HookEventStop:
		return 1 << 3
	default:
		return 0
	}
}

func (c repoHookCacheEntry) hasEvent(ev domain.LifecycleHookEvent) bool {
	return c.events&hookEventBit(ev) != 0
}

func hookConfigErrorNoticeID(err error) domain.TurnItemID {
	sum := config.HashBytes([]byte(err.Error()))
	if len(sum) > 12 {
		sum = sum[:12]
	}
	return domain.TurnItemID("hook_cfg_err_" + sum)
}

func hasTurnItem(items []domain.TurnItem, id domain.TurnItemID) bool {
	return slices.ContainsFunc(items, func(it domain.TurnItem) bool { return it.ID == id })
}

func (e *Runtime) hasHooksForEvent(ctx context.Context, proj *domain.ThreadProjection, ev domain.LifecycleHookEvent) bool {
	if e.globalHooks != nil {
		for _, h := range e.globalHooks() {
			if config.NormalizeHook(h).Event == ev {
				return true
			}
		}
	}
	if proj == nil || proj.Thread.ProjectID == "" {
		return false
	}

	projectID := proj.Thread.ProjectID
	e.repoHookCacheMu.Lock()
	entry, cached := e.repoHookCache[projectID]
	e.repoHookCacheMu.Unlock()

	workspaceRoot := entry.workspaceRoot
	if !cached {
		project, found, err := e.store.Projects().Get(ctx, projectID, true)
		if err != nil || !found || strings.TrimSpace(project.WorkspaceRoot) == "" {
			return false
		}
		workspaceRoot = project.WorkspaceRoot
	}

	info, statErr := os.Stat(config.RepoConfigPath(workspaceRoot))
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			if !cached || entry.exists {
				e.storeRepoHookCache(projectID, repoHookCacheEntry{workspaceRoot: workspaceRoot})
			}
			return false
		}
		return !hasTurnItem(proj.TurnItems, hookConfigErrorNoticeID(statErr))
	}

	modUnix := info.ModTime().UnixNano()
	size := info.Size()
	if !cached || !entry.exists || entry.modTimeUnix != modUnix || entry.size != size {
		repoCfg, _, repoFound, loadErr := config.LoadRepoConfig(workspaceRoot)
		updated := repoHookCacheEntry{
			workspaceRoot: workspaceRoot,
			exists:        true,
			modTimeUnix:   modUnix,
			size:          size,
		}
		if loadErr != nil {
			updated.loadErrNoticeID = hookConfigErrorNoticeID(loadErr)
		} else if repoFound {
			for _, h := range repoCfg.Hooks {
				updated.events |= hookEventBit(h.Event)
			}
		}
		e.storeRepoHookCache(projectID, updated)
		entry = updated
	}

	if entry.hasEvent(ev) {
		return true
	}
	return entry.loadErrNoticeID != "" && !hasTurnItem(proj.TurnItems, entry.loadErrNoticeID)
}

func (e *Runtime) storeRepoHookCache(projectID domain.ProjectID, entry repoHookCacheEntry) {
	e.repoHookCacheMu.Lock()
	defer e.repoHookCacheMu.Unlock()
	if e.repoHookCache == nil {
		e.repoHookCache = make(map[domain.ProjectID]repoHookCacheEntry)
	}
	e.repoHookCache[projectID] = entry
}

func (e *Runtime) resolveHooksForEvent(ctx context.Context, projectID domain.ProjectID, ev domain.LifecycleHookEvent) (resolvedHookSet, error) {
	var set resolvedHookSet
	if e.globalHooks != nil {
		for _, h := range e.globalHooks() {
			norm := config.NormalizeHook(h)
			if norm.Event == ev {
				set.hooks = append(set.hooks, config.ResolvedHook{HookConfig: norm, Source: config.TierGlobal})
			}
		}
	}
	if projectID == "" {
		return set, nil
	}
	project, found, err := e.store.Projects().Get(ctx, projectID, true)
	if err != nil || !found {
		return set, err
	}
	set.project = project
	if strings.TrimSpace(project.WorkspaceRoot) == "" {
		return set, nil
	}
	repoCfg, repoHash, repoFound, err := config.LoadRepoConfig(project.WorkspaceRoot)
	if err != nil {
		return set, err
	}
	if !repoFound || len(repoCfg.Hooks) == 0 {
		return set, nil
	}
	trusted := repoHash == "" || (project.TrustedRepoScripts != nil && project.TrustedRepoScripts.ScriptsHash == repoHash)
	if !trusted {
		set.untrustedRepo = true
		set.repoHash = repoHash
		return set, nil
	}
	for _, h := range repoCfg.Hooks {
		norm := config.NormalizeHook(h)
		if norm.Event == ev {
			set.hooks = append(set.hooks, config.ResolvedHook{HookConfig: norm, Source: config.TierRepo})
		}
	}
	return set, nil
}

func (e *Runtime) handleLifecycleHookRun(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := e.threadsService.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil {
		return err
	}
	cwd, cwdErr := e.workspacesService.resolveThreadCwd(ctx, proj)
	if cwdErr != nil {
		_ = e.recordHookNotice(ctx, eff.ThreadID, eff.Request.RunID,
			domain.TurnItemID(fmt.Sprintf("hook_cwd_err_%s", eff.ID)),
			"error",
			fmt.Sprintf("Failed to resolve workspace directory for %s hooks: %v", eff.Request.HookEvent, cwdErr),
		)
		if eff.Request.HookEvent == domain.HookEventStop {
			return e.completeStopHookRun(ctx, eff, proj.Thread.ID)
		}
		return nil
	}
	driver := e.resolveThreadDriver(proj)
	hookSet, err := e.resolveHooksForEvent(ctx, proj.Thread.ProjectID, eff.Request.HookEvent)
	if err != nil {
		noticeID := hookConfigErrorNoticeID(err)
		if !hasTurnItem(proj.TurnItems, noticeID) {
			_ = e.recordHookNotice(ctx, eff.ThreadID, eff.Request.RunID,
				noticeID,
				"error",
				fmt.Sprintf("Failed to load repository hooks from %s: %v", config.RepoConfigFileName, err),
			)
		}
	}
	if hookSet.untrustedRepo {
		noticeHash := hookSet.repoHash
		if len(noticeHash) > 12 {
			noticeHash = noticeHash[:12]
		}
		noticeID := domain.TurnItemID(fmt.Sprintf("hook_untrusted_%s", noticeHash))
		if !hasTurnItem(proj.TurnItems, noticeID) {
			msg := fmt.Sprintf(
				"Repository hooks in %s are untrusted for project %q and were skipped. Review %s and run `xocode project trust %s` to approve.",
				config.RepoConfigFileName, hookSet.project.Title, config.RepoConfigPath(hookSet.project.WorkspaceRoot), hookSet.project.ID,
			)
			if err := e.recordHookNotice(ctx, eff.ThreadID, eff.Request.RunID, noticeID, "warning", msg); err != nil && eff.Request.HookEvent != domain.HookEventStop {
				return err
			}
		}
	}

	switch eff.Request.HookEvent {
	case domain.HookEventPermissionRequest:
		return e.runPermissionRequestHooks(ctx, eff, proj, cwd, driver, hookSet.hooks)
	case domain.HookEventPreToolUse:
		return e.runPreToolUseHooks(ctx, eff, proj, cwd, driver, hookSet.hooks)
	case domain.HookEventPostToolUse:
		return e.runPostToolUseHooks(ctx, eff, proj, cwd, driver, hookSet.hooks)
	case domain.HookEventStop:
		return e.runStopHooks(ctx, eff, proj, cwd, driver, hookSet.hooks)
	default:
		return nil
	}
}

func (e *Runtime) resolveThreadDriver(proj domain.ThreadProjection) domain.ProviderDriverKind {
	if adapter, err := e.registry.MustGet(proj.Thread.ProviderInstanceID); err == nil {
		return adapter.Driver()
	}
	for _, ps := range slices.Backward(proj.ProviderSessions) {
		if ps.Driver != "" {
			return ps.Driver
		}
	}
	return ""
}

func (e *Runtime) runPermissionRequestHooks(
	ctx context.Context,
	eff domain.OutboxEffect,
	proj domain.ThreadProjection,
	cwd string,
	driver domain.ProviderDriverKind,
	hooks []config.ResolvedHook,
) error {
	if eff.Request.RequestID == nil || len(hooks) == 0 {
		return nil
	}
	req := findByID(proj.RuntimeRequests, *eff.Request.RequestID, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID })
	if req == nil || req.Status != domain.RuntimeRequestPending {
		return nil
	}

	var linkedTool *domain.TurnItem
	if req.ToolItemID != nil {
		linkedTool = findByID(proj.TurnItems, *req.ToolItemID, func(it domain.TurnItem) domain.TurnItemID { return it.ID })
	}
	reqItem := findByID(proj.TurnItems, domain.TurnItemID("reqitem_"+string(req.ID)), func(it domain.TurnItem) domain.TurnItemID { return it.ID })

	payload := buildPermissionHookPayload(proj.Thread.ID, req, linkedTool, reqItem, cwd, driver)
	candidates := permissionMatcherCandidates(req, linkedTool, reqItem)
	results := e.executeMatchingHooks(ctx, eff, proj.Thread.ID, req.RunID, cwd, hooks, candidates, payload)
	if len(results) == 0 {
		return nil
	}

	return e.applyPermissionHookResults(ctx, eff, *req, results, true)
}

func (e *Runtime) hasMatchingPermissionHooks(
	ctx context.Context,
	proj domain.ThreadProjection,
	req *domain.RuntimeRequest,
	linkedTool *domain.TurnItem,
) bool {
	permSet, err := e.resolveHooksForEvent(ctx, proj.Thread.ProjectID, domain.HookEventPermissionRequest)
	if err != nil || len(permSet.hooks) == 0 {
		return false
	}
	reqItem := findByID(proj.TurnItems, domain.TurnItemID("reqitem_"+string(req.ID)), func(it domain.TurnItem) domain.TurnItemID { return it.ID })
	candidates := permissionMatcherCandidates(req, linkedTool, reqItem)
	for _, h := range permSet.hooks {
		if hookMatches(h.Matcher, candidates) {
			return true
		}
	}
	return false
}

func (e *Runtime) runPreToolUseHooks(
	ctx context.Context,
	eff domain.OutboxEffect,
	proj domain.ThreadProjection,
	cwd string,
	driver domain.ProviderDriverKind,
	hooks []config.ResolvedHook,
) error {
	if eff.Request.TurnItemID == nil || len(hooks) == 0 {
		return nil
	}
	item := findByID(proj.TurnItems, *eff.Request.TurnItemID, func(it domain.TurnItem) domain.TurnItemID { return it.ID })
	if item == nil {
		return nil
	}

	payload := buildToolHookPayload(domain.HookEventPreToolUse, proj.Thread.ID, *item, cwd, driver)
	candidates := toolMatcherCandidates(*item)
	results := e.executeMatchingHooks(ctx, eff, proj.Thread.ID, item.RunID, cwd, hooks, candidates, payload)
	if len(results) == 0 {
		return nil
	}

	var linkedReq *domain.RuntimeRequest
	for i := range proj.RuntimeRequests {
		r := &proj.RuntimeRequests[i]
		if r.Status == domain.RuntimeRequestPending && r.ToolItemID != nil && *r.ToolItemID == item.ID && isPermissionRequestKind(r.Kind) {
			linkedReq = r
			break
		}
	}
	if linkedReq != nil {
		allowAutoApprove := !e.hasMatchingPermissionHooks(ctx, proj, linkedReq, item)
		return e.applyPermissionHookResults(ctx, eff, *linkedReq, results, allowAutoApprove)
	}

	for idx, res := range results {
		if res.decision == hookDecisionDeny || (res.decision == hookDecisionError && res.hook.Blocking) {
			reason := cmp.Or(strings.TrimSpace(res.reason), strings.TrimSpace(res.output), "hook denied tool execution")
			msg := fmt.Sprintf(
				"PreToolUse hook %q ran in audit-only mode because the provider does not pause before unprompted tool execution: %s",
				res.hook.Name, reason,
			)
			if err := e.recordHookNotice(ctx, proj.Thread.ID, item.RunID,
				domain.TurnItemID(fmt.Sprintf("hook_audit_%s_%d", eff.ID, idx)),
				"warning", msg,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Runtime) runPostToolUseHooks(
	ctx context.Context,
	eff domain.OutboxEffect,
	proj domain.ThreadProjection,
	cwd string,
	driver domain.ProviderDriverKind,
	hooks []config.ResolvedHook,
) error {
	if eff.Request.TurnItemID == nil || len(hooks) == 0 {
		return nil
	}
	item := findByID(proj.TurnItems, *eff.Request.TurnItemID, func(it domain.TurnItem) domain.TurnItemID { return it.ID })
	if item == nil {
		return nil
	}
	payload := buildToolHookPayload(domain.HookEventPostToolUse, proj.Thread.ID, *item, cwd, driver)
	candidates := toolMatcherCandidates(*item)
	_ = e.executeMatchingHooks(ctx, eff, proj.Thread.ID, item.RunID, cwd, hooks, candidates, payload)
	return nil
}

func (e *Runtime) runStopHooks(
	ctx context.Context,
	eff domain.OutboxEffect,
	proj domain.ThreadProjection,
	cwd string,
	driver domain.ProviderDriverKind,
	hooks []config.ResolvedHook,
) error {
	var runID domain.RunID
	if eff.Request.RunID != nil {
		runID = *eff.Request.RunID
	}
	payload := hookPayload{
		Event:          domain.HookEventStop,
		ThreadID:       proj.Thread.ID,
		RunID:          string(runID),
		ProviderDriver: driver,
		Cwd:            cwd,
		Status:         string(domain.RunStatusCompleted),
		Reason:         eff.Request.Reason,
	}
	results := e.executeMatchingHooks(ctx, eff, proj.Thread.ID, eff.Request.RunID, cwd, hooks, nil, payload)

	var blockReason string
	var blockedHook string
	for _, res := range results {
		if res.decision == hookDecisionDeny || (res.decision == hookDecisionError && res.hook.Blocking) {
			blockedHook = res.hook.Name
			blockReason = cmp.Or(strings.TrimSpace(res.reason), strings.TrimSpace(res.output), fmt.Sprintf("Stop hook %q failed", res.hook.Name))
			break
		}
	}

	if blockedHook != "" {
		msg := fmt.Sprintf("Stop hook %q blocked turn completion: %s", blockedHook, blockReason)
		_ = e.recordHookNotice(ctx, proj.Thread.ID, eff.Request.RunID,
			domain.TurnItemID(fmt.Sprintf("hook_stop_block_%s", eff.ID)),
			"error", msg,
		)
		if runID != "" {
			cmdID := domain.CommandID(fmt.Sprintf("cmd_hook_stop_fail_%s", eff.ID))
			_, err := e.amendThread(ctx, proj.Thread.ID, cmdID, domain.CmdLifecycleHookRecord, func(change *threadChange) error {
				if change.proj.Thread.DeletedAt != nil {
					return nil
				}
				run := findRun(change.proj, runID)
				if run == nil || domain.IsRunTerminal(run.Status) {
					return nil
				}
				if eff.Request.HookContinueCheckpoint {
					rid := runID
					change.addEffect(domain.CommandID(fmt.Sprintf("cmd_cp_after_%s", rid)), domain.OutboxEffectRequest{
						Type:  domain.EffectCheckpointCapture,
						RunID: &rid,
					})
				}
				retryable := false
				return e.policy.concludeRun(change, runID, runOutcome{
					status: domain.RunStatusFailed,
					reason: msg,
					failure: &domain.ProviderFailure{
						Class:     domain.FailureClassValidationError,
						Message:   msg,
						Retryable: &retryable,
					},
				})
			})
			return err
		}
		return nil
	}

	return e.completeStopHookRun(ctx, eff, proj.Thread.ID)
}

func (e *Runtime) completeStopHookRun(ctx context.Context, eff domain.OutboxEffect, threadID domain.ThreadID) error {
	if eff.Request.RunID == nil || *eff.Request.RunID == "" {
		return nil
	}
	runID := *eff.Request.RunID
	cmdID := domain.CommandID(fmt.Sprintf("cmd_hook_stop_pass_%s", eff.ID))
	_, err := e.amendThread(ctx, threadID, cmdID, domain.CmdLifecycleHookRecord, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		run := findRun(change.proj, runID)
		if run == nil || domain.IsRunTerminal(run.Status) {
			return nil
		}
		if eff.Request.HookContinueCheckpoint {
			rid := runID
			change.addEffect(domain.CommandID(fmt.Sprintf("cmd_cp_after_%s", rid)), domain.OutboxEffectRequest{
				Type:  domain.EffectCheckpointCapture,
				RunID: &rid,
			})
			return nil
		}
		return e.policy.concludeRun(change, runID, runOutcome{
			status: domain.RunStatusCompleted,
			reason: eff.Request.Reason,
		})
	})
	return err
}

func (e *Runtime) executeMatchingHooks(
	ctx context.Context,
	eff domain.OutboxEffect,
	threadID domain.ThreadID,
	runID *domain.RunID,
	cwd string,
	hooks []config.ResolvedHook,
	candidates []string,
	payload hookPayload,
) []hookExecutionResult {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	var results []hookExecutionResult
	for idx, h := range hooks {
		if !hookMatches(h.Matcher, candidates) {
			continue
		}
		res := runLifecycleHook(ctx, cwd, h, payloadBytes)
		results = append(results, res)
		_ = e.recordHookExecution(ctx, threadID, runID, eff.ID, idx, res)
		if res.decision == hookDecisionDeny && (h.Event == domain.HookEventPermissionRequest || h.Event == domain.HookEventStop) {
			break
		}
	}
	return results
}

func (e *Runtime) applyPermissionHookResults(
	ctx context.Context,
	eff domain.OutboxEffect,
	req domain.RuntimeRequest,
	results []hookExecutionResult,
	allowAutoApprove bool,
) error {
	var (
		allowHook  string
		denyHook   string
		denyReason string
	)
	for _, res := range results {
		if res.decision == hookDecisionDeny || (res.decision == hookDecisionError && res.hook.Blocking) {
			denyHook = res.hook.Name
			denyReason = cmp.Or(strings.TrimSpace(res.reason), strings.TrimSpace(res.output), fmt.Sprintf("Denied by hook %q", res.hook.Name))
			break
		}
		if res.decision == hookDecisionAllow && allowHook == "" {
			allowHook = res.hook.Name
		}
	}

	if denyHook != "" {
		notice := fmt.Sprintf("Permission request denied by hook %q: %s", denyHook, denyReason)
		if err := e.recordHookNotice(ctx, req.ThreadID, req.RunID,
			domain.TurnItemID(fmt.Sprintf("hook_perm_deny_%s", eff.ID)),
			"warning", notice,
		); err != nil {
			return err
		}
		decision := domain.ApprovalDecline
		_, err := e.dispatch(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_hook_resp_%s", eff.ID)),
				ThreadID:  req.ThreadID,
				Type:      domain.CmdRuntimeRequestRespond,
			},
			RequestID: req.ID,
			Decision:  &decision,
			Feedback:  denyReason,
		})
		if errors.Is(err, ErrCommandRejected) || errors.Is(err, ErrRuntimeRequestNotFound) {
			return nil
		}
		return err
	}

	if allowHook != "" && allowAutoApprove {
		notice := fmt.Sprintf("Permission request approved by hook %q", allowHook)
		if err := e.recordHookNotice(ctx, req.ThreadID, req.RunID,
			domain.TurnItemID(fmt.Sprintf("hook_perm_allow_%s", eff.ID)),
			"info", notice,
		); err != nil {
			return err
		}
		decision := domain.ApprovalAccept
		_, err := e.dispatch(ctx, domain.RuntimeRequestRespondCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.CommandID(fmt.Sprintf("cmd_hook_resp_%s", eff.ID)),
				ThreadID:  req.ThreadID,
				Type:      domain.CmdRuntimeRequestRespond,
			},
			RequestID: req.ID,
			Decision:  &decision,
		})
		if errors.Is(err, ErrCommandRejected) || errors.Is(err, ErrRuntimeRequestNotFound) {
			return nil
		}
		return err
	}

	return nil
}

func (e *Runtime) recordHookExecution(
	ctx context.Context,
	threadID domain.ThreadID,
	runID *domain.RunID,
	effectID domain.EffectID,
	index int,
	res hookExecutionResult,
) error {
	cmdID := domain.CommandID(fmt.Sprintf("cmd_hook_exec_%s_%d", effectID, index))
	_, err := e.amendThread(ctx, threadID, cmdID, domain.CmdLifecycleHookRecord, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		item := domain.TurnItem{
			ID:          domain.TurnItemID(fmt.Sprintf("hook_%s_%d", effectID, index)),
			Type:        domain.TurnItemCommandExecution,
			ThreadID:    threadID,
			RunID:       runID,
			Status:      res.status,
			Title:       fmt.Sprintf("Hook [%s]: %s", res.hook.Event, res.hook.Name),
			Command:     res.hook.Command,
			Output:      res.output,
			ExitCode:    res.exitCode,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		}
		return change.emitItem(item)
	})
	return err
}

func (e *Runtime) recordHookNotice(
	ctx context.Context,
	threadID domain.ThreadID,
	runID *domain.RunID,
	itemID domain.TurnItemID,
	level string,
	text string,
) error {
	cmdID := domain.CommandID(fmt.Sprintf("cmd_hook_notice_%s", itemID))
	_, err := e.amendThread(ctx, threadID, cmdID, domain.CmdLifecycleHookRecord, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		return change.emitItem(domain.TurnItem{
			ID:          itemID,
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    threadID,
			RunID:       runID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        text,
			NoticeLevel: level,
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		})
	})
	return err
}

func runLifecycleHook(ctx context.Context, cwd string, hook config.ResolvedHook, payloadBytes []byte) hookExecutionResult {
	timeout := hook.EffectiveTimeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/C"
	}
	cmd := exec.CommandContext(runCtx, shell, flag, hook.Command)
	cmd.Dir = cwd
	cmd.Stdin = bytes.NewReader(payloadBytes)
	stdoutBuf := &proc.CappedBuffer{Limit: hookOutputLimit}
	stderrBuf := &proc.CappedBuffer{Limit: hookOutputLimit}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := proc.RunTiedToOwner(cmd)
	stdout := capOutput(stdoutBuf.String(), hookOutputLimit)
	stderr := capOutput(stderrBuf.String(), hookOutputLimit)
	combined := capOutput(combineStreams(stdout, stderr), hookOutputLimit)

	status, exitCode, output := hookProcessResult(combined, runErr, runCtx.Err(), timeout)
	decision, reason := parseHookDecision(stdout, stderr, exitCode, runErr, runCtx.Err(), timeout)

	return hookExecutionResult{
		hook:     hook,
		status:   status,
		exitCode: exitCode,
		output:   output,
		decision: decision,
		reason:   reason,
	}
}

func combineStreams(stdout, stderr string) string {
	switch {
	case stdout == "":
		return stderr
	case stderr == "":
		return stdout
	case strings.HasSuffix(stdout, "\n"):
		return stdout + stderr
	default:
		return stdout + "\n" + stderr
	}
}

func capOutput(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	trimmed := s
	if len(trimmed) > limit {
		trimmed = trimmed[:limit]
	}
	if len(trimmed) == 0 {
		return trimmed
	}
	i := len(trimmed) - 1
	for i > 0 && !utf8.RuneStart(trimmed[i]) && len(trimmed)-i < utf8.UTFMax {
		i--
	}
	if utf8.RuneStart(trimmed[i]) && !utf8.FullRuneInString(trimmed[i:]) {
		return trimmed[:i]
	}
	return trimmed
}

func hookProcessResult(output string, runErr, deadline error, timeout time.Duration) (domain.TurnItemStatus, *int, string) {
	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		return domain.TurnItemStatusCompleted, new(0), output
	case errors.Is(deadline, context.DeadlineExceeded):
		return domain.TurnItemStatusFailed, nil, capOutput(withLine(output, fmt.Sprintf("timed out after %s", timeout)), hookOutputLimit)
	case errors.As(runErr, &exitErr):
		return domain.TurnItemStatusFailed, new(exitErr.ExitCode()), output
	default:
		return domain.TurnItemStatusFailed, nil, capOutput(withLine(output, runErr.Error()), hookOutputLimit)
	}
}

func parseHookDecision(stdout, stderr string, exitCode *int, runErr, deadline error, timeout time.Duration) (hookDecisionKind, string) {
	if errors.Is(deadline, context.DeadlineExceeded) {
		return hookDecisionError, fmt.Sprintf("timed out after %s", timeout)
	}

	var parsed hookJSONDecision
	hasJSON := false
	trimmed := strings.TrimSpace(stdout)
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			hasJSON = true
		}
	}
	jsonReason := cmp.Or(strings.TrimSpace(parsed.Reason), strings.TrimSpace(parsed.Feedback), strings.TrimSpace(parsed.Message))

	if runErr == nil {
		if !hasJSON {
			return hookDecisionAsk, ""
		}
		switch strings.ToLower(strings.TrimSpace(parsed.Decision)) {
		case "allow", "approve":
			return hookDecisionAllow, jsonReason
		case "deny", "block":
			return hookDecisionDeny, jsonReason
		case "ask", "prompt", "":
			return hookDecisionAsk, jsonReason
		default:
			return hookDecisionAsk, jsonReason
		}
	}

	if exitCode != nil && *exitCode == 2 {
		reason := cmp.Or(jsonReason, strings.TrimSpace(stderr), trimmed, "blocked by hook (exit code 2)")
		return hookDecisionDeny, reason
	}

	reason := cmp.Or(jsonReason, strings.TrimSpace(stderr), trimmed, runErr.Error())
	return hookDecisionError, reason
}

func buildToolHookPayload(ev domain.LifecycleHookEvent, threadID domain.ThreadID, item domain.TurnItem, cwd string, driver domain.ProviderDriverKind) hookPayload {
	var runID string
	if item.RunID != nil {
		runID = string(*item.RunID)
	}
	payload := hookPayload{
		Event:          ev,
		ThreadID:       threadID,
		RunID:          runID,
		ProviderDriver: driver,
		Cwd:            cwd,
		ToolName:       item.ToolName,
		ToolItemID:     string(item.ID),
		ToolType:       item.Type,
		Command:        item.Command,
		FilePaths:      collectItemFilePaths(item),
		Input:          item.Input,
		Status:         string(item.Status),
	}
	if ev == domain.HookEventPostToolUse {
		payload.Output = item.Output
		payload.ExitCode = item.ExitCode
	}
	return payload
}

func buildPermissionHookPayload(
	threadID domain.ThreadID,
	req *domain.RuntimeRequest,
	linkedTool *domain.TurnItem,
	reqItem *domain.TurnItem,
	cwd string,
	driver domain.ProviderDriverKind,
) hookPayload {
	var runID string
	if req.RunID != nil {
		runID = string(*req.RunID)
	}
	payload := hookPayload{
		Event:            domain.HookEventPermissionRequest,
		ThreadID:         threadID,
		RunID:            runID,
		ProviderDriver:   driver,
		Cwd:              cwd,
		RequestID:        string(req.ID),
		RequestKind:      req.Kind,
		PermissionPrompt: req.Prompt,
		Reason:           req.Reason,
		Status:           string(req.Status),
	}
	if req.ToolItemID != nil {
		payload.ToolItemID = string(*req.ToolItemID)
	}
	if reqItem != nil && reqItem.ToolName != "" {
		payload.ToolName = reqItem.ToolName
	}
	if linkedTool != nil {
		payload.ToolName = cmp.Or(linkedTool.ToolName, payload.ToolName)
		payload.ToolType = linkedTool.Type
		payload.Command = linkedTool.Command
		payload.FilePaths = collectItemFilePaths(*linkedTool)
		payload.Input = linkedTool.Input
	}
	return payload
}

func collectItemFilePaths(item domain.TurnItem) []string {
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	add(item.FileName)
	for _, fc := range item.FileChanges {
		add(fc.Path)
		add(fc.OldPath)
	}
	for _, ed := range item.Edits {
		add(ed.Path)
	}
	return paths
}

func toolMatcherCandidates(item domain.TurnItem) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(item.ToolName)
	add(string(item.Type))
	add(item.Command)
	if fields := strings.Fields(item.Command); len(fields) > 0 {
		add(fields[0])
	}
	for _, p := range collectItemFilePaths(item) {
		add(p)
		add(filepath.Base(p))
	}
	return out
}

func permissionMatcherCandidates(req *domain.RuntimeRequest, linkedTool *domain.TurnItem, reqItem *domain.TurnItem) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(string(req.Kind))
	add(req.Prompt)
	if reqItem != nil {
		add(reqItem.ToolName)
	}
	if linkedTool != nil {
		for _, c := range toolMatcherCandidates(*linkedTool) {
			add(c)
		}
	}
	return out
}

func hookMatches(matcher string, candidates []string) bool {
	pattern := strings.TrimSpace(matcher)
	if pattern == "" || pattern == "*" {
		return true
	}
	lowerPattern := strings.ToLower(pattern)
	for _, c := range candidates {
		if c == pattern || strings.EqualFold(c, pattern) {
			return true
		}
		if matched, err := path.Match(pattern, c); err == nil && matched {
			return true
		}
		if matched, err := path.Match(lowerPattern, strings.ToLower(c)); err == nil && matched {
			return true
		}
	}
	return false
}
