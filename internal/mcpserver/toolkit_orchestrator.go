package mcpserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

const runningTaskNext = "Completion wakes this thread. Do not wait on it or poll it. Continue other work, and end your turn when none is left."

var taskRoles = []string{"implementation", "research", "review", "design", "test", "general"}

func (b *toolkitBuilder) registerOrchestratorTools() {
	addTool(b, "orchestrator_capabilities", (*toolkitBuilder).handleCapabilities, alwaysEnabled, readOnlyAnnotations(),
		"Check available providers, allowed modes and inherited settings before delegating. Search the full catalog for omitted models. Refresh after changing provider settings.")
	addThreadTool(b, "delegate_task", (*toolkitBuilder).handleDelegateTask, notSubagent, openWorldAnnotations(false, true),
		"Start one child agent with only task. No parent history. Separate checkout or PR per child: isolation:'worktree'. Keep taskId for task_status, task_cancel, and task_wake_policy. No secrets in task.")
	addThreadTool(b, "task_status", (*toolkitBuilder).handleTaskStatus, alwaysEnabled, writeAnnotations(false),
		"Read one delegated task you started. Do not call it on a running task before its completion wakes you. workState: working, waiting_for_children, result_available. Reading a terminal result acknowledges it, which cancels a settled_only task's wake that has not started.")
	addThreadTool(b, "task_cancel", (*toolkitBuilder).handleTaskCancel, alwaysEnabled, writeAnnotations(true),
		"Stop one delegated task by taskId. Stops its running and queued turns, its delegates, and its PR watches. A finished task keeps its result, and its wake is cancelled if it has not started.")
	addThreadTool(b, "task_wake_policy", (*toolkitBuilder).handleTaskWakePolicy, alwaysEnabled, writeAnnotations(false),
		"Change completionWake of one delegated task you started. settled_only: reading its result with task_status cancels its wake. always: it wakes this thread even then.")
	addThreadTool(b, "create_threads", (*toolkitBuilder).handleCreateThreads, notSubagent, openWorldAnnotations(false, true),
		"Create 1 to 20 new top-level threads in this project.")
	addTool(b, "xo_thread_list", (*toolkitBuilder).handleThreadList, notSubagent, readOnlyAnnotations(),
		"List threads in this project or across all projects, filtered by status, title, settled, snoozed, or includeSubagents. archived=true lists only archived threads. clientRequestId finds only your xo_thread_launch with that ID. A miss may still be in flight.")
	addTool(b, "xo_thread_read", (*toolkitBuilder).handleThreadRead, alwaysEnabled, readOnlyAnnotations(),
		"Read the latest messages by default. For older ones pass beforePosition=earlierPosition. Read forward from afterPosition=-1, then nextPosition. Use activity for commands and file changes. To continue cut text pass itemId and textOffset=nextTextOffset.")
	addTool(b, "xo_thread_update", (*toolkitBuilder).handleThreadUpdate, alwaysEnabled, writeAnnotations(false),
		"Rename with title, replace tags (an empty list clears them), or use action=regenerate_title for a provider-generated title. Omit threadId for this thread.")
	addTool(b, "xo_thread_send", (*toolkitBuilder).handleThreadSend, alwaysEnabled, openWorldAnnotations(false, true),
		"Message a thread. Omit mode to honor follow-up preferences. A follow-up to your completed child starts another tracked task in the same thread. Keep the returned taskId.")
	addTool(b, "xo_thread_wait", (*toolkitBuilder).handleThreadWait, alwaysEnabled, readOnlyAnnotations(),
		"Wait for the specified run or the latest run in a thread. Returns immediately if idle. Set untilOutput to return when output arrives or the run ends. outputMissing means a requested result never arrived. On timeout, follow next when present.")
	addTool(b, "xo_thread_interrupt", (*toolkitBuilder).handleThreadInterrupt, alwaysEnabled, writeAnnotations(true),
		"Interrupt a top-level thread's running turn (or stop=true to stop the thread, force=true to end a provider that ignored the interrupt). For a delegate, use task_cancel.")
	addThreadTool(b, "xo_background_wait", (*toolkitBuilder).handleBackgroundWait, hasBackgroundWait, writeAnnotations(false),
		"Keep thread Working for a background shell/Monitor: pass taskIds once started (not subagents, delegates, dev servers). waiting=false clears.")
	addTool(b, "xo_workflow_stop", (*toolkitBuilder).handleWorkflowStop, alwaysEnabled, writeAnnotations(true),
		"Cancel a project workflow by runId or request cancellation of your own delegated task by subagentId. Leave the calling thread running.")
}

type delegateTarget struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId,omitempty" jsonschema:"Instance ID returned by orchestrator_capabilities. Omit to inherit."`
	DriverKind         domain.ProviderDriverKind `json:"driverKind,omitempty" jsonschema:"Use providerInstanceId when more than one instance has this driver."`
	Model              string                    `json:"model,omitempty"`
	Options            targetOptions             `json:"options,omitempty"`
}

type delegateTaskInput struct {
	Task            string          `json:"task" jsonschema:"what the sub-agent should do, with all the context it needs"`
	Target          *delegateTarget `json:"target,omitempty"`
	Title           string          `json:"title,omitempty"`
	Role            string          `json:"role,omitempty"`
	Isolation       string          `json:"isolation,omitempty" jsonschema:"Default shared. A worktree starts at the parent commit without local edits."`
	Mode            string          `json:"mode,omitempty" jsonschema:"Default async. Use wait only if this turn needs the result. Questions and approvals end a wait."`
	TimeoutMs       int             `json:"timeoutMs,omitempty"`
	ClientRequestID string          `json:"clientRequestId,omitempty"`
	RuntimeMode     string          `json:"runtimeMode,omitempty"`
	InteractionMode string          `json:"interactionMode,omitempty"`
	CompletionWake  string          `json:"completionWake,omitempty" jsonschema:"Async defaults to always. Wait defaults to settled_only, where reading the result cancels a pending wake."`
}

type pendingApprovalSummary struct {
	RequestID domain.RuntimeRequestID `json:"requestId"`
	Kind      domain.RequestKind      `json:"kind"`
	RunID     *domain.RunID           `json:"runId,omitempty"`
}

type delegateTaskResult struct {
	TaskID                    domain.NodeID             `json:"taskId"`
	ChildThreadID             *domain.ThreadID          `json:"childThreadId"`
	Link                      string                    `json:"link,omitempty"`
	ChildRunID                *domain.RunID             `json:"childRunId"`
	ChildNodeID               domain.NodeID             `json:"childNodeId"`
	Status                    domain.SubagentStatus     `json:"status"`
	CompletionWake            domain.CompletionWake     `json:"completionWake"`
	WorkState                 domain.SubagentWorkState  `json:"workState"`
	HasPendingChildRuns       bool                      `json:"hasPendingChildRuns"`
	LatestTerminalRunID       *domain.RunID             `json:"latestTerminalRunId"`
	LatestTerminalStatus      *domain.SubagentStatus    `json:"latestTerminalStatus"`
	LatestTerminalSummary     *string                   `json:"latestTerminalSummary"`
	ProviderInstanceID        domain.ProviderInstanceID `json:"providerInstanceId"`
	Model                     *string                   `json:"model"`
	Summary                   *string                   `json:"summary"`
	ExecutedModel             string                    `json:"executedModel,omitempty"`
	Options                   map[string]any            `json:"options,omitempty"`
	PendingQuestionRequestIDs []domain.RuntimeRequestID `json:"pendingQuestionRequestIds,omitempty"`
	HasPendingQuestion        bool                      `json:"hasPendingQuestion"`
	PendingApproval           *pendingApprovalSummary   `json:"pendingApproval"`
	WaitTimedOut              bool                      `json:"waitTimedOut"`
	Next                      string                    `json:"next,omitempty"`
}

type targetOptions map[string]any

func (o *targetOptions) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '[' {
		type option struct {
			ID    string `json:"id"`
			Value any    `json:"value"`
		}
		entries, err := domain.DecodeJSONWithNumbers[[]option](raw)
		if err != nil {
			return err
		}
		values := make(targetOptions, len(entries))
		for _, entry := range entries {
			if _, ok := values[entry.ID]; ok {
				return fmt.Errorf("duplicate target option %q", entry.ID)
			}
			values[entry.ID] = entry.Value
		}
		*o = values
		return nil
	}
	return domain.UnmarshalWithNumbers(raw, (*map[string]any)(o))
}

func (b *toolkitBuilder) resolveTargetModel(ctx context.Context, target *delegateTarget, parent domain.AppThread) (domain.ModelSelection, error) {
	if target == nil {
		return domain.ModelSelection{}, nil
	}
	opts := target.Options
	instance, err := b.targetInstance(target.ProviderInstanceID, target.DriverKind, parent)
	if err != nil {
		return domain.ModelSelection{}, err
	}
	requested := domain.ModelSelection{InstanceID: instance, Model: target.Model, Options: opts}
	if err := b.checkModelOptions(ctx, parent, orchestrator.InheritModelSelection(requested, parent.ModelSelection), opts); err != nil {
		return domain.ModelSelection{}, err
	}
	return requested, nil
}

func (b *toolkitBuilder) targetInstance(instance domain.ProviderInstanceID, driver domain.ProviderDriverKind, parent domain.AppThread) (domain.ProviderInstanceID, error) {
	if instance != "" {
		adapter, ok := b.backend.Registry.Get(instance)
		if !ok {
			return "", failf(ErrCodeProviderUnavailable, "provider %q is not registered", instance)
		}
		if driver != "" && driver != adapter.Driver() {
			return "", failf(ErrCodeInvalidRequest, "provider %q uses driver %q, not %q", instance, adapter.Driver(), driver)
		}
		return instance, nil
	}
	if driver == "" {
		return "", nil
	}
	var candidates []domain.ProviderInstanceID
	for _, adapter := range b.backend.Registry.List() {
		if adapter.Driver() == driver {
			candidates = append(candidates, adapter.InstanceID())
		}
	}
	if len(candidates) == 0 {
		return "", failf(ErrCodeProviderUnavailable, "no provider uses the %q driver", driver)
	}
	if slices.Contains(candidates, parent.ProviderInstanceID) {
		return parent.ProviderInstanceID, nil
	}
	if len(candidates) > 1 {
		return "", failf(ErrCodeTargetRequired, "multiple providers use %q. Specify a providerInstanceId from orchestrator_capabilities", driver)
	}
	return candidates[0], nil
}

func commandIDFor(parts ...string) domain.CommandID {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return domain.CommandID("cmd_mcp_" + hex.EncodeToString(sum[:16]))
}

func (b *toolkitBuilder) commandForRequest(thread domain.ThreadID, kind domain.CommandType, request string) domain.BaseCommand {
	if request == "" {
		return domain.NewBaseCommand(thread, kind)
	}
	return domain.BaseCommand{ThreadID: thread, Type: kind, CommandID: commandIDFor(string(kind), string(b.scope.ThreadID), string(thread), request)}
}

func delegateCommandID(thread domain.ThreadID, clientRequestID string) domain.CommandID {
	if clientRequestID == "" {
		return domain.NewCommandID()
	}
	return commandIDFor("delegate", string(thread), clientRequestID)
}

func inheritedMode(mode string) string {
	if mode == "inherit" {
		return ""
	}
	return mode
}

func clampMilliseconds(value, defaultVal, maxVal int) time.Duration {
	return time.Duration(clampPositiveInt(value, defaultVal, maxVal)) * time.Millisecond
}

func (b *toolkitBuilder) assertThreadCeiling(ctx context.Context, tid domain.ThreadID) error {
	_, err := b.callerCeiling(ctx, tid)
	return err
}

func (b *toolkitBuilder) ceilingThread(ctx context.Context, requested string) (domain.ThreadID, error) {
	tid, err := b.targetThreadID(requested)
	if err != nil {
		return "", err
	}
	return tid, b.assertThreadCeiling(ctx, tid)
}

func (b *toolkitBuilder) handleDelegateTask(ctx context.Context, input delegateTaskInput) (delegateTaskResult, error) {
	if err := forbidSubagent(b.scope, "delegate_task"); err != nil {
		return delegateTaskResult{}, err
	}
	task := strings.TrimSpace(input.Task)
	if task == "" {
		return delegateTaskResult{}, fail(ErrCodeInvalidRequest, "task must describe the work")
	}
	if input.Role != "" && input.Role != "general" {
		if !slices.Contains(taskRoles, input.Role) {
			return delegateTaskResult{}, failf(ErrCodeInvalidRequest, "role must be one of %s", strings.Join(taskRoles, ", "))
		}
		task = fmt.Sprintf("Act as the %s sub-agent for this task.\n\n%s", input.Role, task)
	}
	var ws *domain.WorkspaceStrategy
	switch input.Isolation {
	case "", "shared":
	case "worktree":
		ws = &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree}
	default:
		return delegateTaskResult{}, fail(ErrCodeInvalidRequest, "isolation must be shared or worktree")
	}
	parent, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return delegateTaskResult{}, err
	}
	model, err := b.resolveTargetModel(ctx, input.Target, parent.Thread)
	if err != nil {
		return delegateTaskResult{}, err
	}
	rm := domain.RuntimeMode(inheritedMode(input.RuntimeMode))
	im := domain.InteractionMode(inheritedMode(input.InteractionMode))
	if err := assertModeCeiling(parent.Thread, rm, im); err != nil {
		return delegateTaskResult{}, err
	}
	wake := domain.CompletionWake(input.CompletionWake)
	if wake == "" && input.Mode != "wait" {
		wake = domain.CompletionWakeAlways
	}
	spawned, err := b.backend.Engine.Delegation.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: delegateCommandID(b.scope.ThreadID, input.ClientRequestID),
			ThreadID:  b.scope.ThreadID,
			Type:      domain.CmdDelegatedTaskRequest,
		},
		ParentThreadID:  b.scope.ThreadID,
		Task:            task,
		Title:           strings.TrimSpace(input.Title),
		ModelSelection:  model,
		RuntimeMode:     rm,
		InteractionMode: im,
		Workspace:       ws,
		CompletionWake:  wake,
		CreatedBy:       domain.ActorAgent,
		CreationSource:  domain.CreationSourceProvider,
	})
	if err != nil {
		return delegateTaskResult{}, mapOrchestratorError(err)
	}
	timedOut := false
	if input.Mode == "wait" {
		timedOut, err = b.backend.Engine.Delegation.WaitForDelegatedTask(ctx, b.scope.ThreadID, spawned.SubagentID, clampMilliseconds(input.TimeoutMs, 30000, 45000))
		if err != nil {
			return delegateTaskResult{}, mapOrchestratorError(err)
		}
	}
	return b.buildTaskResult(ctx, spawned.SubagentID, timedOut)
}

func (b *toolkitBuilder) buildTaskResult(ctx context.Context, taskID domain.NodeID, timedOut bool) (delegateTaskResult, error) {
	parent, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return delegateTaskResult{}, err
	}
	idx := slices.IndexFunc(parent.Subagents, func(s domain.Subagent) bool {
		return s.ID == taskID && s.Origin == domain.SubagentOriginAppOwned && s.ChildThreadID != nil
	})
	if idx < 0 {
		return delegateTaskResult{}, failf(ErrCodeTaskNotFound, "this thread has no delegated task %q", taskID)
	}
	task := parent.Subagents[idx]
	child, err := b.projection(ctx, *task.ChildThreadID)
	if err != nil {
		return delegateTaskResult{}, err
	}
	workState, hasPendingChildren := orchestrator.ComputeSubagentWorkState(task, &child)
	if !task.IsRunningTask() {
		if _, err := b.backend.Engine.Dispatch(ctx, domain.DelegatedTaskAcknowledgeCommand{
			BaseCommand: domain.NewBaseCommand(b.scope.ThreadID, domain.CmdDelegatedTaskAcknowledge),
			SubagentID:  task.ID,
		}); err != nil {
			return delegateTaskResult{}, mapOrchestratorError(err)
		}
	}
	childID := child.Thread.ID
	model := child.Thread.ModelSelection.Model
	res := delegateTaskResult{
		TaskID:              task.ID,
		ChildThreadID:       &childID,
		Link:                formatThreadLink(childID),
		ChildNodeID:         task.ID,
		Status:              task.Status,
		CompletionWake:      task.CompletionWake,
		WorkState:           workState,
		HasPendingChildRuns: hasPendingChildren,
		ProviderInstanceID:  child.Thread.ProviderInstanceID,
		Model:               &model,
		Options:             child.Thread.ModelSelection.Options,
		WaitTimedOut:        timedOut,
	}
	if run, ok := taskRun(task, child); ok {
		res.ProviderInstanceID = run.ProviderInstanceID
		res.Options = run.ModelSelection.Options
		res.Model = &run.ModelSelection.Model
		rid := run.ID
		res.ChildRunID = &rid
		res.ExecutedModel = run.ExecutedModel
		if domain.IsRunTerminal(run.Status) {
			res.LatestTerminalRunID = &rid
			st := orchestrator.MapRunToSubagentStatus(run.Status)
			res.LatestTerminalStatus = &st
		}
	}
	if task.Result != "" {
		s := task.Result
		res.Summary = &s
		res.LatestTerminalSummary = &s
	}
	if !task.IsRunningTask() {
		return res, nil
	}
	for _, req := range child.RuntimeRequests {
		if req.Status != domain.RuntimeRequestPending {
			continue
		}
		if req.Kind == domain.RequestKindUserInput {
			res.HasPendingQuestion = true
			res.PendingQuestionRequestIDs = append(res.PendingQuestionRequestIDs, req.ID)
		} else if res.PendingApproval == nil {
			res.PendingApproval = &pendingApprovalSummary{
				RequestID: req.ID,
				Kind:      req.Kind,
				RunID:     req.RunID,
			}
		}
	}
	switch {
	case res.HasPendingQuestion:
		res.Next = "Read the question with xo_pending_request using childThreadId and the requestId. Respond when you know the answer, otherwise ask the user."
	case res.PendingApproval != nil:
		res.Next = "The child is waiting for the user. Do not approve for them or poll."
	case task.IsRunningTask():
		res.Next = runningTaskNext
	}
	return res, nil
}

func taskRun(task domain.Subagent, child domain.ThreadProjection) (domain.Run, bool) {
	if task.IsRunningTask() {
		return child.LatestStartedRun()
	}
	for _, run := range slices.Backward(child.Runs) {
		if task.ChildRunID != "" {
			if task.ChildRunID == run.ID {
				return run, true
			}
			continue
		}
		if run.Started() && (task.CompletedAt == nil || run.RequestedAt.Before(*task.CompletedAt)) {
			return run, true
		}
	}
	return domain.Run{}, false
}

type taskStatusInput struct {
	TaskID string `json:"taskId"`
}

func (b *toolkitBuilder) handleTaskStatus(ctx context.Context, input taskStatusInput) (delegateTaskResult, error) {
	return b.buildTaskResult(ctx, domain.NodeID(input.TaskID), false)
}

type taskWakePolicyInput struct {
	TaskID         string `json:"taskId"`
	CompletionWake string `json:"completionWake" jsonschema:"settled_only or always"`
}

type taskWakePolicyOutput struct {
	TaskID         domain.NodeID         `json:"taskId"`
	CompletionWake domain.CompletionWake `json:"completionWake"`
}

func (b *toolkitBuilder) handleTaskWakePolicy(ctx context.Context, input taskWakePolicyInput) (taskWakePolicyOutput, error) {
	wake := domain.CompletionWake(input.CompletionWake)
	if _, err := b.backend.Engine.Dispatch(ctx, domain.DelegatedTaskWakePolicyCommand{
		BaseCommand:    domain.NewBaseCommand(b.scope.ThreadID, domain.CmdDelegatedTaskWakePolicy),
		SubagentID:     domain.NodeID(input.TaskID),
		CompletionWake: wake,
	}); err != nil {
		return taskWakePolicyOutput{}, mapOrchestratorError(err)
	}
	return taskWakePolicyOutput{TaskID: domain.NodeID(input.TaskID), CompletionWake: wake}, nil
}

type taskCancelInput struct {
	TaskID          string `json:"taskId"`
	Reason          string `json:"reason,omitempty"`
	ClientRequestID string `json:"clientRequestId,omitempty"`
}

type taskCancelOutput struct {
	TaskID domain.NodeID `json:"taskId"`
	Status string        `json:"status"`
}

func (b *toolkitBuilder) handleTaskCancel(ctx context.Context, input taskCancelInput) (taskCancelOutput, error) {
	parent, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return taskCancelOutput{}, err
	}
	idx := slices.IndexFunc(parent.Subagents, func(s domain.Subagent) bool {
		return string(s.ID) == input.TaskID && s.Origin == domain.SubagentOriginAppOwned
	})
	if idx < 0 {
		return taskCancelOutput{}, failf(ErrCodeTaskNotFound, "this thread has no delegated task %q", input.TaskID)
	}
	task := parent.Subagents[idx]
	if !task.IsRunningTask() {
		if _, err := b.backend.Engine.Dispatch(ctx, domain.DelegatedTaskDisposeCommand{
			BaseCommand: b.commandForRequest(b.scope.ThreadID, domain.CmdDelegatedTaskDispose, input.ClientRequestID),
			SubagentID:  task.ID,
		}); err != nil {
			return taskCancelOutput{}, mapOrchestratorError(err)
		}
		return taskCancelOutput{TaskID: task.ID, Status: string(task.Status)}, nil
	}
	if task.ChildThreadID != nil {
		if err := b.backend.Store.ThreadLinks().ClearWatchesForThread(ctx, *task.ChildThreadID); err != nil {
			return taskCancelOutput{}, mapOrchestratorError(err)
		}
	}
	if _, err := b.backend.Engine.Dispatch(ctx, domain.SubagentStopCommand{
		BaseCommand: b.commandForRequest(b.scope.ThreadID, domain.CmdSubagentStop, input.ClientRequestID),
		Reason:      input.Reason,
		SubagentID:  task.ID,
	}); err != nil {
		return taskCancelOutput{}, mapOrchestratorError(err)
	}
	return taskCancelOutput{TaskID: task.ID, Status: "cancel_requested"}, nil
}

type createThreadItem struct {
	Prompt          string          `json:"prompt,omitempty"`
	Title           string          `json:"title,omitempty"`
	Target          *delegateTarget `json:"target,omitempty"`
	RuntimeMode     string          `json:"runtimeMode,omitempty"`
	InteractionMode string          `json:"interactionMode,omitempty"`
}

type createThreadsInput struct {
	Threads         []createThreadItem `json:"threads"`
	ClientRequestID string             `json:"clientRequestId,omitempty"`
}

type createdThreadSummary struct {
	ThreadID           domain.ThreadID           `json:"threadId"`
	Link               string                    `json:"link"`
	RunID              *domain.RunID             `json:"runId"`
	Status             string                    `json:"status"`
	Title              string                    `json:"title"`
	CreatedBy          domain.Actor              `json:"createdBy"`
	CreationSource     domain.CreationSource     `json:"creationSource"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model"`
}

type createThreadsOutput struct {
	Threads []createdThreadSummary `json:"threads"`
}

func (b *toolkitBuilder) handleCreateThreads(ctx context.Context, input createThreadsInput) (createThreadsOutput, error) {
	if len(input.Threads) == 0 || len(input.Threads) > maxBatchThreads {
		return createThreadsOutput{}, fail(ErrCodeInvalidRequest, "threads must contain between 1 and 20 items")
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return createThreadsOutput{}, err
	}
	requests := make([]orchestrator.CreateThreadInput, len(input.Threads))
	for i, item := range input.Threads {
		model, err := b.resolveTargetModel(ctx, item.Target, caller.Thread)
		if err != nil {
			return createThreadsOutput{}, err
		}
		selection := orchestrator.InheritModelSelection(model, caller.Thread.ModelSelection)
		rm := cmp.Or(domain.RuntimeMode(inheritedMode(item.RuntimeMode)), caller.Thread.RuntimeMode)
		im := cmp.Or(domain.InteractionMode(inheritedMode(item.InteractionMode)), caller.Thread.InteractionMode)
		if _, err := b.checkNewThread(caller.Thread, selection, rm, im); err != nil {
			return createThreadsOutput{}, err
		}
		var initial *domain.InitialMessageInput
		if prompt := strings.TrimSpace(item.Prompt); prompt != "" {
			initial = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: prompt}
		}
		cmdID := domain.NewCommandID()
		if input.ClientRequestID != "" {
			cmdID = commandIDFor("create_threads", string(b.scope.ThreadID), input.ClientRequestID, strconv.Itoa(i))
		}
		requests[i] = orchestrator.CreateThreadInput{
			CommandID:       cmdID,
			ProjectID:       caller.Thread.ProjectID,
			Title:           cmp.Or(strings.TrimSpace(item.Title), "New thread"),
			GenerateTitle:   strings.TrimSpace(item.Title) == "",
			ModelSelection:  selection,
			RuntimeMode:     rm,
			InteractionMode: im,
			WorktreePath:    caller.Thread.WorktreePath,
			Branch:          caller.Thread.Branch,
			CreatedBy:       domain.ActorAgent,
			CreationSource:  domain.CreationSourceProvider,
			InitialMessage:  initial,
		}
	}
	out := make([]createdThreadSummary, 0, len(requests))
	for _, request := range requests {
		proj, err := b.backend.Engine.Threads.CreateThread(ctx, request)
		if err != nil {
			return createThreadsOutput{}, mapOrchestratorError(err)
		}
		status := "idle"
		var runID *domain.RunID
		if request.InitialMessage != nil && len(proj.Runs) > 0 {
			runID = &proj.Runs[0].ID
			status = string(proj.Runs[0].Status)
		}
		out = append(out, createdThreadSummary{
			ThreadID:           proj.Thread.ID,
			Link:               formatThreadLink(proj.Thread.ID),
			RunID:              runID,
			Status:             status,
			Title:              proj.Thread.Title,
			CreatedBy:          proj.Thread.CreatedBy,
			CreationSource:     proj.Thread.CreationSource,
			ProviderInstanceID: proj.Thread.ProviderInstanceID,
			Model:              proj.Thread.ModelSelection.Model,
		})
	}
	return createThreadsOutput{Threads: out}, nil
}

type threadListInput struct {
	ProjectID        string   `json:"projectId,omitempty"`
	AllProjects      bool     `json:"allProjects,omitempty"`
	Statuses         []string `json:"statuses,omitempty"`
	TitleContains    string   `json:"titleContains,omitempty"`
	Settled          *bool    `json:"settled,omitempty"`
	Snoozed          *bool    `json:"snoozed,omitempty"`
	IncludeSubagents bool     `json:"includeSubagents,omitempty"`
	Archived         bool     `json:"archived,omitempty"`
	ClientRequestID  string   `json:"clientRequestId,omitempty"`
	Cursor           int      `json:"cursor,omitempty"`
	Limit            int      `json:"limit,omitempty"`
}

type threadListItem struct {
	Tags               []string                  `json:"tags,omitempty"`
	ThreadID           domain.ThreadID           `json:"threadId"`
	ProjectID          domain.ProjectID          `json:"projectId"`
	Title              string                    `json:"title"`
	Link               string                    `json:"link"`
	Status             string                    `json:"status"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model"`
	RuntimeMode        domain.RuntimeMode        `json:"runtimeMode"`
	InteractionMode    domain.InteractionMode    `json:"interactionMode"`
	Branch             string                    `json:"branch,omitempty"`
	WorktreePath       string                    `json:"worktreePath,omitempty"`
	ActiveRunID        *domain.RunID             `json:"activeRunId,omitempty"`
	ParentThreadID     *domain.ThreadID          `json:"parentThreadId,omitempty"`
	NeedsInput         bool                      `json:"needsInput,omitempty"`
	QueuedRunCount     int                       `json:"queuedRunCount,omitempty"`
	Settled            bool                      `json:"settled"`
	Snoozed            bool                      `json:"snoozed"`
	Pinned             bool                      `json:"pinned"`
	ArchivedAt         *time.Time                `json:"archivedAt,omitempty"`
	CreatedAt          time.Time                 `json:"createdAt"`
	UpdatedAt          time.Time                 `json:"updatedAt"`
}

type threadListOutput struct {
	ProjectID       *domain.ProjectID `json:"projectId"`
	CurrentThreadID *domain.ThreadID  `json:"currentThreadId"`
	Threads         []threadListItem  `json:"threads"`
	NextCursor      *int              `json:"nextCursor"`
	Total           int               `json:"total"`
}

func (b *toolkitBuilder) handleThreadList(ctx context.Context, input threadListInput) (threadListOutput, error) {
	var projectID domain.ProjectID
	if !input.AllProjects {
		if input.ProjectID != "" {
			projectID = domain.ProjectID(input.ProjectID)
		} else {
			projectID = b.scope.ProjectID
		}
	}
	filter := store.ThreadListFilter{
		ProjectID:        projectID,
		IncludeSubagents: input.IncludeSubagents,
		IncludeArchived:  input.Archived,
	}
	if requestID := strings.TrimSpace(input.ClientRequestID); requestID != "" {
		launched, found, err := b.launchedThreadID(ctx, requestID)
		if err != nil {
			return threadListOutput{}, err
		}
		if !found {
			return threadListOutput{ProjectID: optionalString(projectID), CurrentThreadID: optionalString(b.scope.ThreadID), Threads: []threadListItem{}}, nil
		}
		filter.ThreadID = launched
	}
	shells, err := b.backend.Store.Projections().ListShells(ctx, filter)
	if err != nil {
		return threadListOutput{}, mapOrchestratorError(err)
	}
	titleNeedle := strings.ToLower(strings.TrimSpace(input.TitleContains))
	filtered := make([]threadListItem, 0, len(shells))
	for _, sh := range shells {
		if input.Archived && sh.ArchivedAt == nil {
			continue
		}
		if titleNeedle != "" && !strings.Contains(strings.ToLower(sh.Title), titleNeedle) {
			continue
		}
		settled := sh.SettledAt != nil
		if input.Settled != nil && *input.Settled != settled {
			continue
		}
		snoozed := sh.IsSnoozed(time.Now())
		if input.Snoozed != nil && *input.Snoozed != snoozed {
			continue
		}
		status := cmp.Or(string(sh.Status), "idle")
		if len(input.Statuses) > 0 && !slices.Contains(input.Statuses, status) {
			continue
		}
		filtered = append(filtered, threadListItem{
			ThreadID:           sh.ID,
			ProjectID:          sh.ProjectID,
			Title:              sh.Title,
			Tags:               sh.Tags,
			Link:               formatThreadLink(sh.ID),
			Status:             status,
			ProviderInstanceID: sh.ProviderInstanceID,
			Model:              sh.ModelSelection.Model,
			RuntimeMode:        sh.RuntimeMode,
			InteractionMode:    sh.InteractionMode,
			Branch:             sh.Branch, WorktreePath: sh.WorktreePath, ActiveRunID: sh.ActiveRunID,
			ParentThreadID: sh.Lineage.ParentThreadID, NeedsInput: sh.PendingRuntimeRequest != nil, QueuedRunCount: sh.QueuedRunCount,
			Settled:    settled,
			Snoozed:    snoozed,
			Pinned:     sh.PinnedAt != nil,
			ArchivedAt: sh.ArchivedAt,
			CreatedAt:  sh.CreatedAt,
			UpdatedAt:  sh.UpdatedAt,
		})
	}
	total := len(filtered)
	start, end, nextCursor := pageBounds(len(filtered), input.Cursor, input.Limit)
	return threadListOutput{
		ProjectID:       optionalString(projectID),
		CurrentThreadID: optionalString(b.scope.ThreadID),
		Threads:         filtered[start:end],
		NextCursor:      nextCursor,
		Total:           total,
	}, nil
}

type threadUpdateInput struct {
	Action          string   `json:"action,omitempty"`
	ClientRequestID string   `json:"clientRequestId,omitempty"`
	ThreadID        string   `json:"threadId,omitempty"`
	Title           *string  `json:"title,omitempty"`
	RegenerateTitle bool     `json:"regenerateTitle,omitempty"`
	Tags            []string `json:"tags,omitempty"`
}

type threadUpdateOutput struct {
	ThreadID domain.ThreadID `json:"threadId"`
	Title    string          `json:"title"`
	Tags     []string        `json:"tags,omitempty"`
}

func (b *toolkitBuilder) handleThreadUpdate(ctx context.Context, input threadUpdateInput) (threadUpdateOutput, error) {
	regenerateTitle := input.RegenerateTitle || input.Action == "regenerate_title"
	if input.Action == "rename" && input.Title == nil {
		return threadUpdateOutput{}, fail(ErrCodeInvalidRequest, "rename requires title")
	}
	if input.Title == nil && input.Tags == nil && !regenerateTitle {
		return threadUpdateOutput{}, fail(ErrCodeInvalidRequest, "pass title, tags, or action=regenerate_title")
	}
	if input.Title != nil && regenerateTitle {
		return threadUpdateOutput{}, fail(ErrCodeInvalidRequest, "set title or regenerateTitle, not both")
	}
	tid, err := b.ceilingThread(ctx, input.ThreadID)
	if err != nil {
		return threadUpdateOutput{}, err
	}
	if regenerateTitle {
		regenerate := domain.ThreadTitleRegenerateCommand{BaseCommand: b.commandForRequest(tid, domain.CmdThreadTitleRegenerate, input.ClientRequestID)}
		if _, err := b.backend.Engine.Dispatch(ctx, regenerate); err != nil {
			return threadUpdateOutput{}, mapOrchestratorError(err)
		}
		if err := b.backend.Engine.WaitForCommandEffects(ctx, regenerate.CommandID); err != nil {
			return threadUpdateOutput{}, err
		}
	}
	if input.Title != nil || input.Tags != nil {
		if _, err := b.backend.Engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
			BaseCommand: b.commandForRequest(tid, domain.CmdThreadMetadataUpdate, input.ClientRequestID),
			Title:       input.Title, Tags: input.Tags,
		}); err != nil {
			return threadUpdateOutput{}, mapOrchestratorError(err)
		}
	}
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return threadUpdateOutput{}, err
	}
	return threadUpdateOutput{ThreadID: tid, Title: proj.Thread.Title, Tags: proj.Thread.Tags}, nil
}

type threadSendInput struct {
	ThreadID        string         `json:"threadId"`
	Message         string         `json:"message"`
	Mode            string         `json:"mode,omitempty"`
	FreshContext    bool           `json:"freshContext,omitempty"`
	OutputSchema    map[string]any `json:"outputSchema,omitempty"`
	ClientRequestID string         `json:"clientRequestId,omitempty"`
}

type threadSendOutput struct {
	TaskID    *domain.NodeID   `json:"taskId,omitempty"`
	ThreadID  domain.ThreadID  `json:"threadId"`
	Link      string           `json:"link"`
	MessageID domain.MessageID `json:"messageId"`
	RunID     *domain.RunID    `json:"runId"`
	Status    string           `json:"status"`
	Delivery  string           `json:"delivery"`
}

func (b *toolkitBuilder) handleThreadSend(ctx context.Context, input threadSendInput) (threadSendOutput, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadSendOutput{}, err
	}
	if strings.TrimSpace(input.Message) == "" {
		return threadSendOutput{}, fail(ErrCodeInvalidRequest, "message must not be empty")
	}
	requestedMode := input.Mode
	if requestedMode == "" && b.backend.Config != nil && b.backend.Config().Defaults.FollowUpBehavior == config.FollowUpBehaviorQueue {
		requestedMode = "queue"
	}
	mode, err := sendMode(requestedMode)
	if err != nil {
		return threadSendOutput{}, err
	}
	delivery := domain.DeliveryFor(mode)
	ceiling, err := b.callerCeiling(ctx, tid)
	if err != nil {
		return threadSendOutput{}, err
	}
	res, err := b.backend.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:       b.commandForRequest(tid, domain.CmdMessageDispatch, input.ClientRequestID),
		MessageID:         domain.NewMessageID(),
		Text:              input.Message,
		DispatchMode:      delivery.DispatchMode,
		DeliveryIntent:    delivery.DeliveryIntent,
		ExplicitQueue:     delivery.ExplicitQueue,
		FreshContext:      input.FreshContext,
		OutputSchema:      input.OutputSchema,
		CreatedBy:         domain.ActorAgent,
		CreationSource:    domain.CreationSourceProvider,
		SenderThreadID:    optionalString(b.scope.ThreadID),
		PermissionCeiling: ceiling,
	})
	if err != nil {
		return threadSendOutput{}, mapOrchestratorError(err)
	}
	return threadSendOutput{
		ThreadID:  tid,
		Link:      formatThreadLink(tid),
		MessageID: res.MessageID,
		TaskID:    res.TaskID,
		RunID:     res.RunID,
		Status:    b.runStatus(ctx, tid, res.RunID),
		Delivery:  sendOutcome(res.DispatchMode.Type),
	}, nil
}

func sendOutcome(mode domain.DispatchModeType) string {
	switch mode {
	case domain.DispatchQueueAfterActive, domain.DispatchDeferStart:
		return "queued"
	case domain.DispatchSteerActive:
		return "steered"
	case domain.DispatchRestartActive:
		return "restarted"
	default:
		return "started"
	}
}

func sendMode(mode string) (domain.DispatchModeType, error) {
	switch mode {
	case "", "auto":
		return domain.DispatchStartImmediately, nil
	case "queue":
		return domain.DispatchQueueAfterActive, nil
	case "steer":
		return domain.DispatchSteerActive, nil
	case "restart":
		return domain.DispatchRestartActive, nil
	}
	return "", failf(ErrCodeInvalidRequest, "unknown mode %q, use auto, queue, steer, or restart", mode)
}

func (b *toolkitBuilder) runStatus(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID) string {
	if runID == nil {
		return ""
	}
	proj, err := b.projection(ctx, threadID)
	if err != nil {
		return ""
	}
	idx := slices.IndexFunc(proj.Runs, func(r domain.Run) bool { return r.ID == *runID })
	if idx < 0 {
		return ""
	}
	return string(proj.Runs[idx].Status)
}

type threadWaitInput struct {
	ThreadID                  string `json:"threadId"`
	RunID                     string `json:"runId,omitempty"`
	TimeoutMs                 int    `json:"timeoutMs,omitempty"`
	UntilDelegatedWorkSettled bool   `json:"untilDelegatedWorkSettled,omitempty"`
	UntilOutput               bool   `json:"untilOutput,omitempty"`
}

type waitedRun struct {
	RunID  domain.RunID     `json:"runId"`
	Status domain.RunStatus `json:"status"`
}

type threadWaitOutput struct {
	ThreadID      domain.ThreadID `json:"threadId"`
	RunID         *domain.RunID   `json:"runId"`
	Status        string          `json:"status"`
	TimedOut      bool            `json:"timedOut"`
	Output        any             `json:"output,omitempty"`
	OutputMissing bool            `json:"outputMissing,omitempty"`
	ResultRun     *waitedRun      `json:"resultRun,omitempty"`
	Next          string          `json:"next,omitempty"`
}

func (b *toolkitBuilder) handleThreadWait(ctx context.Context, input threadWaitInput) (threadWaitOutput, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadWaitOutput{}, err
	}
	res, err := b.backend.Engine.Threads.WaitForThread(ctx, orchestrator.ThreadWaitOptions{
		ThreadID:                  tid,
		RunID:                     domain.RunID(input.RunID),
		Timeout:                   clampMilliseconds(input.TimeoutMs, 30000, 45000),
		UntilDelegatedWorkSettled: input.UntilDelegatedWorkSettled,
		UntilOutput:               input.UntilOutput,
	})
	if errors.Is(err, orchestrator.ErrThreadNotFound) {
		return threadWaitOutput{}, b.threadNotFound(ctx, tid)
	}
	if err != nil {
		return threadWaitOutput{}, mapOrchestratorError(err)
	}
	result := threadWaitOutput{
		ThreadID: res.ThreadID, RunID: res.RunID, Status: res.Status, TimedOut: res.TimedOut,
		OutputMissing: res.OutputRequested && res.Output == nil && domain.IsRunTerminal(domain.RunStatus(res.Status)),
	}
	if res.Output != nil {
		result.Output = res.Output.Value
		if res.Output.Value == nil {
			result.Output = json.RawMessage("null")
		}
	}
	if res.ResultRun != nil {
		result.ResultRun = &waitedRun{RunID: res.ResultRun.ID, Status: res.ResultRun.Status}
	}
	if res.TimedOut && tid != b.scope.ThreadID {
		child, err := b.projection(ctx, tid)
		if err != nil {
			return threadWaitOutput{}, err
		}
		if child.Thread.Lineage.IsDelegatedTask() && child.Thread.Lineage.ParentThreadID != nil && *child.Thread.Lineage.ParentThreadID == b.scope.ThreadID &&
			!slices.ContainsFunc(child.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.Status == domain.RuntimeRequestPending }) {
			result.Next = runningTaskNext
		}
	}
	return result, nil
}

type threadInterruptInput struct {
	ThreadID        string `json:"threadId"`
	RunID           string `json:"runId,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Stop            bool   `json:"stop,omitempty"`
	Force           bool   `json:"force,omitempty"`
	ClientRequestID string `json:"clientRequestId,omitempty"`
}

type threadInterruptOutput struct {
	ThreadID domain.ThreadID `json:"threadId"`
	RunID    *domain.RunID   `json:"runId"`
	Status   string          `json:"status"`
}

func (b *toolkitBuilder) handleThreadInterrupt(ctx context.Context, input threadInterruptInput) (threadInterruptOutput, error) {
	proj, err := b.targetProjection(ctx, input.ThreadID)
	if err != nil {
		return threadInterruptOutput{}, err
	}
	tid := proj.Thread.ID
	if proj.Thread.Lineage.IsDelegatedTask() {
		return threadInterruptOutput{}, fail(ErrCodeThreadNotInterruptible, "for a delegated child thread, use task_cancel")
	}
	if err := b.assertThreadCeiling(ctx, tid); err != nil {
		return threadInterruptOutput{}, err
	}
	if input.Stop && (input.Force || input.RunID != "") {
		return threadInterruptOutput{}, fail(ErrCodeInvalidRequest, "stop applies to the whole thread. Omit runId and force")
	}
	kind := domain.CmdRunInterrupt
	if input.Stop {
		kind = domain.CmdThreadStop
	} else if input.Force {
		kind = domain.CmdRunForceStop
	}
	command := b.commandForRequest(tid, kind, input.ClientRequestID)
	if input.ClientRequestID != "" {
		receipt, found, err := b.backend.Store.Receipts().GetByCommandID(ctx, command.CommandID)
		if err != nil {
			return threadInterruptOutput{}, mapOrchestratorError(err)
		}
		if found && receipt.Status == domain.ReceiptAccepted {
			return threadInterruptOutput{ThreadID: tid, Status: "already_requested"}, nil
		}
	}
	if input.Stop {
		if err := b.backend.Store.ThreadLinks().ClearWatchesForThread(ctx, tid); err != nil {
			return threadInterruptOutput{}, mapOrchestratorError(err)
		}
		if _, err := b.backend.Engine.Dispatch(ctx, domain.ThreadStopCommand{
			BaseCommand:        command,
			Reason:             input.Reason,
			StopDelegatedTasks: true,
		}); err != nil {
			return threadInterruptOutput{}, mapOrchestratorError(err)
		}
		return threadInterruptOutput{ThreadID: tid, Status: "interrupt_requested"}, nil
	}
	active := (orchestrator.CommandPolicy{}).ActiveRun(&proj)
	if input.RunID != "" && (active == nil || active.ID != domain.RunID(input.RunID)) {
		return threadInterruptOutput{}, failf(ErrCodeThreadNotInterruptible, "run %s is not active on this thread", input.RunID)
	}
	if active == nil {
		return threadInterruptOutput{ThreadID: tid, Status: "no_active_run"}, nil
	}
	runID, status := active.ID, "interrupt_requested"
	if input.Force {
		status = "force_stopped"
		_, err = b.backend.Engine.Dispatch(ctx, domain.RunForceStopCommand{BaseCommand: command, RunID: runID, Reason: input.Reason})
	} else {
		_, err = b.backend.Engine.Dispatch(ctx, domain.RunInterruptCommand{BaseCommand: command, RunID: runID, Reason: input.Reason})
	}
	if err != nil {
		return threadInterruptOutput{}, mapOrchestratorError(err)
	}
	return threadInterruptOutput{ThreadID: tid, RunID: &runID, Status: status}, nil
}

type backgroundWaitInput struct {
	TaskIDs []string `json:"taskIds"`
	Waiting *bool    `json:"waiting,omitempty"`
}

type backgroundWaitOutput struct {
	ThreadID domain.ThreadID `json:"threadId"`
	Waiting  bool            `json:"waiting"`
	TaskIDs  []string        `json:"taskIds"`
}

func (b *toolkitBuilder) handleBackgroundWait(ctx context.Context, input backgroundWaitInput) (backgroundWaitOutput, error) {
	if err := requireThreadScope(b.scope, "xo_background_wait"); err != nil {
		return backgroundWaitOutput{}, err
	}
	if len(input.TaskIDs) == 0 {
		return backgroundWaitOutput{}, fail(ErrCodeInvalidRequest, "taskIds must not be empty")
	}
	waiting := input.Waiting == nil || *input.Waiting
	if _, err := b.backend.Engine.Runs.SetProviderBackgroundWait(ctx, b.scope.ThreadID, b.scope.SessionID, input.TaskIDs, waiting); err != nil {
		return backgroundWaitOutput{}, mapOrchestratorError(err)
	}
	return backgroundWaitOutput{ThreadID: b.scope.ThreadID, Waiting: waiting, TaskIDs: input.TaskIDs}, nil
}

type workflowStopInput struct {
	ThreadID   string `json:"threadId,omitempty"`
	SubagentID string `json:"subagentId,omitempty"`
	RunID      string `json:"runId,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type workflowStopOutput struct {
	ThreadID   domain.ThreadID      `json:"threadId"`
	SubagentID domain.NodeID        `json:"subagentId,omitempty"`
	RunID      domain.WorkflowRunID `json:"runId,omitempty"`
	Status     string               `json:"status"`
	Stopped    bool                 `json:"stopped"`
}

func (b *toolkitBuilder) handleWorkflowStop(ctx context.Context, input workflowStopInput) (workflowStopOutput, error) {
	tid, err := b.ownThreadID(input.ThreadID, "xo_workflow_stop")
	if err != nil {
		return workflowStopOutput{}, err
	}
	if (input.RunID == "") == (input.SubagentID == "") {
		return workflowStopOutput{}, fail(ErrCodeInvalidRequest, "pass either runId or subagentId")
	}
	if input.RunID != "" {
		runner, err := b.workflowRunner("xo_workflow_stop")
		if err != nil {
			return workflowStopOutput{}, err
		}
		existing, err := b.projectRun(ctx, domain.WorkflowRunID(input.RunID))
		if err != nil {
			return workflowStopOutput{}, err
		}
		run, err := runner.Cancel(ctx, existing.ID, input.Reason)
		if err != nil {
			return workflowStopOutput{}, err
		}
		return workflowStopOutput{ThreadID: tid, RunID: run.ID, Stopped: domain.IsWorkflowRunTerminal(run.Status), Status: string(run.Status)}, nil
	}
	task, err := b.handleTaskCancel(ctx, taskCancelInput{TaskID: input.SubagentID, Reason: input.Reason})
	if err != nil {
		return workflowStopOutput{}, err
	}
	return workflowStopOutput{ThreadID: tid, SubagentID: task.TaskID, Stopped: task.Status != "cancel_requested", Status: task.Status}, nil
}
