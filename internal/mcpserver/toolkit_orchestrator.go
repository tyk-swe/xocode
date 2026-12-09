package mcpserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
)

const runningTaskNext = "Completion wakes this thread. Do not wait on it or poll it. Continue other work, and end your turn when none is left."

var taskRoles = []string{"implementation", "research", "review", "design", "test", "general"}

func (b *toolkitBuilder) registerOrchestratorTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "orchestrator_capabilities",
		Description: "List providers, models, options, and runtime modes for delegate_task. Short list. search finds others. Any catalog model works.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleCapabilities)

	addTypedTool(b, &mcp.Tool{
		Name:        "delegate_task",
		Description: "Start one child agent with only task. No parent history. Separate checkout or PR per child: isolation:'worktree'. Keep taskId for task_status, task_cancel, and task_wake_policy. No secrets in task.",
		Annotations: openWorldAnnotations(false, true),
	}, !b.scope.IsSubagent, b.handleDelegateTask)

	addTypedTool(b, &mcp.Tool{
		Name:        "task_status",
		Description: "Read one delegated task you started. Do not call it on a running task before its completion wakes you. workState: working, waiting_for_children, result_available. Reading a terminal result acknowledges it, which cancels a settled_only task's wake that has not started.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleTaskStatus)

	addTypedTool(b, &mcp.Tool{
		Name:        "task_cancel",
		Description: "Stop one delegated task by taskId. Stops its running and queued turns, its delegates, and its PR watches. A finished task keeps its result, and its wake is cancelled if it has not started.",
		Annotations: writeAnnotations(true),
	}, true, b.handleTaskCancel)

	addTypedTool(b, &mcp.Tool{
		Name:        "task_wake_policy",
		Description: "Change completionWake of one delegated task you started. settled_only: reading its result with task_status cancels its wake. always: it wakes this thread even then.",
		Annotations: writeAnnotations(false),
	}, true, b.handleTaskWakePolicy)

	addTypedTool(b, &mcp.Tool{
		Name:        "create_threads",
		Description: "Create 1 to 20 new top-level threads in this project.",
		Annotations: openWorldAnnotations(false, true),
	}, !b.scope.IsSubagent, b.handleCreateThreads)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_list",
		Description: "List threads in this project or across all projects, filtered by status, title, settled, snoozed, or includeSubagents.",
		Annotations: readOnlyAnnotations(),
	}, !b.scope.IsSubagent, b.handleThreadList)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_read",
		Description: "Read a thread's details, recent runs, and paged messages or activity timeline.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleThreadRead)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_update",
		Description: "Update a thread's title or tags, or set regenerateTitle to have its provider name it again from the conversation. Omit threadId for this thread.",
		Annotations: writeAnnotations(false),
	}, true, b.handleThreadUpdate)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_send",
		Description: "Send a message to a thread. Supports mode (auto, queue, steer, restart), freshContext, outputSchema, and clientRequestId.",
		Annotations: openWorldAnnotations(false, true),
	}, true, b.handleThreadSend)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_wait",
		Description: "Wait for a thread's run. No runId: latest. Idle: at once. On timeout, with next end your turn; without, call again.",
		Annotations: readOnlyAnnotations(),
	}, true, b.handleThreadWait)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_interrupt",
		Description: "Interrupt a top-level thread's running turn (or stop=true to stop the thread, force=true to end a provider that ignored the interrupt). For a delegate, use task_cancel.",
		Annotations: writeAnnotations(true),
	}, true, b.handleThreadInterrupt)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_background_wait",
		Description: "Keep thread Working for a background shell/Monitor: pass taskIds once started (not subagents, delegates, dev servers). waiting=false clears.",
		Annotations: writeAnnotations(false),
	}, b.scope.ThreadID != "", b.handleBackgroundWait)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_workflow_stop",
		Description: "Stop a running subagent/workflow coordinator in this thread without stopping the thread.",
		Annotations: writeAnnotations(true),
	}, true, b.handleWorkflowStop)
}

type capabilitiesInput struct {
	Search string `json:"search,omitempty" jsonschema:"Match model ids and labels. Replaces the short list."`
}

type capabilityModelOption struct {
	ID      string `json:"id"`
	Values  []any  `json:"values"`
	Default any    `json:"default,omitempty"`
}

type capabilityModel struct {
	ID       string                  `json:"id"`
	Label    string                  `json:"label,omitempty"`
	Options  []capabilityModelOption `json:"options,omitempty"`
	Favorite bool                    `json:"favorite,omitempty"`
}

type providerCapability struct {
	ProviderInstanceID           domain.ProviderInstanceID `json:"providerInstanceId"`
	DriverKind                   domain.ProviderDriverKind `json:"driverKind"`
	DisplayName                  string                    `json:"displayName,omitempty"`
	Models                       []capabilityModel         `json:"models"`
	OmittedModels                int                       `json:"omittedModels,omitempty"`
	RuntimeModes                 []domain.RuntimeMode      `json:"runtimeModes,omitempty"`
	CanRunChildTask              bool                      `json:"canRunChildTask"`
	CanRunCrossProviderChildTask bool                      `json:"canRunCrossProviderChildTask"`
	Constraints                  []string                  `json:"constraints"`
}

type capabilitiesFeatures struct {
	AppOwnedSubagents     bool `json:"appOwnedSubagents"`
	AsyncPolling          bool `json:"asyncPolling"`
	Cancellation          bool `json:"cancellation"`
	BatchThreadCreation   bool `json:"batchThreadCreation"`
	ThreadManagement      bool `json:"threadManagement"`
	IncrementalThreadRead bool `json:"incrementalThreadRead"`
	ScheduledTasks        bool `json:"scheduledTasks"`
	MaxBatchThreads       int  `json:"maxBatchThreads"`
}

type capabilitiesOutput struct {
	ParentThreadID              *domain.ThreadID           `json:"parentThreadId"`
	InheritedProviderInstanceID *domain.ProviderInstanceID `json:"inheritedProviderInstanceId"`
	InheritedModel              *string                    `json:"inheritedModel"`
	RuntimeMode                 domain.RuntimeMode         `json:"runtimeMode"`
	InteractionMode             domain.InteractionMode     `json:"interactionMode"`
	Providers                   []providerCapability       `json:"providers"`
	Features                    capabilitiesFeatures       `json:"features"`
}

func (b *toolkitBuilder) handleCapabilities(ctx context.Context, input capabilitiesInput) (capabilitiesOutput, error) {
	proj, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return capabilitiesOutput{}, err
	}
	search := strings.ToLower(strings.TrimSpace(input.Search))
	providers := []providerCapability{}
	if b.backend.Providers != nil {
		for _, probe := range b.backend.Providers(ctx) {
			capItem, matches := describeProviderCap(probe, search)
			if matches {
				providers = append(providers, capItem)
			}
		}
	}
	slices.SortFunc(providers, func(a, b providerCapability) int {
		return cmp.Compare(a.ProviderInstanceID, b.ProviderInstanceID)
	})
	tid := proj.Thread.ID
	pid := proj.Thread.ProviderInstanceID
	model := proj.Thread.ModelSelection.Model
	return capabilitiesOutput{
		ParentThreadID:              &tid,
		InheritedProviderInstanceID: &pid,
		InheritedModel:              &model,
		RuntimeMode:                 proj.Thread.RuntimeMode,
		InteractionMode:             proj.Thread.InteractionMode,
		Providers:                   providers,
		Features: capabilitiesFeatures{
			AppOwnedSubagents:     !b.scope.IsSubagent,
			AsyncPolling:          true,
			Cancellation:          true,
			BatchThreadCreation:   !b.scope.IsSubagent,
			ThreadManagement:      true,
			IncrementalThreadRead: true,
			ScheduledTasks:        b.backend.Scheduler != nil && !b.scope.IsSubagent,
			MaxBatchThreads:       20,
		},
	}, nil
}

func describeProviderCap(probe provider.ProbeResult, search string) (providerCapability, bool) {
	contains := func(values ...string) bool {
		if search == "" {
			return true
		}
		return slices.ContainsFunc(values, func(v string) bool {
			return strings.Contains(strings.ToLower(v), search)
		})
	}
	whole := contains(string(probe.InstanceID), string(probe.Driver), probe.DisplayName)
	models := make([]capabilityModel, 0, len(probe.Models))
	for _, m := range probe.Models {
		if !whole && !contains(m.ID, m.DisplayName) {
			continue
		}
		cm := capabilityModel{ID: m.ID}
		if m.DisplayName != "" && m.DisplayName != m.ID {
			cm.Label = m.DisplayName
		}
		for _, opt := range m.Options {
			vals := make([]any, 0, len(opt.Choices))
			var def any
			for _, ch := range opt.Choices {
				vals = append(vals, ch.ID)
				if ch.IsDefault {
					def = ch.ID
				}
			}
			if opt.Kind == provider.ModelOptionBoolean {
				vals = []any{false, true}
				def = opt.DefaultBool
			}
			cm.Options = append(cm.Options, capabilityModelOption{ID: opt.ID, Values: vals, Default: def})
		}
		models = append(models, cm)
	}
	modes := slices.DeleteFunc([]domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}, func(mode domain.RuntimeMode) bool { return !probe.Capabilities.SupportsRuntimeMode(mode) })

	return providerCapability{
		ProviderInstanceID:           probe.InstanceID,
		DriverKind:                   probe.Driver,
		DisplayName:                  probe.DisplayName,
		Models:                       models,
		RuntimeModes:                 modes,
		CanRunChildTask:              probe.Available,
		CanRunCrossProviderChildTask: probe.Available,
		Constraints:                  []string{},
	}, whole || len(models) > 0
}

type delegateTarget struct {
	ProviderInstanceID string `json:"providerInstanceId,omitempty"`
	DriverKind         string `json:"driverKind,omitempty"`
	Model              string `json:"model,omitempty"`
	Options            any    `json:"options,omitempty"`
}

type delegateTaskInput struct {
	Task            string `json:"task" jsonschema:"what the sub-agent should do, with all the context it needs"`
	Target          any    `json:"target,omitempty"`
	Title           string `json:"title,omitempty"`
	Role            string `json:"role,omitempty"`
	Isolation       string `json:"isolation,omitempty"`
	Mode            string `json:"mode,omitempty"`
	TimeoutMs       int    `json:"timeoutMs,omitempty"`
	ClientRequestID string `json:"clientRequestId,omitempty"`
	RuntimeMode     string `json:"runtimeMode,omitempty"`
	InteractionMode string `json:"interactionMode,omitempty"`
	CompletionWake  string `json:"completionWake,omitempty" jsonschema:"settled_only (default): its completion wakes this thread unless you read the result with task_status before that wake starts. always: it wakes this thread even then."`
}

type pendingApprovalSummary struct {
	RequestID domain.RuntimeRequestID `json:"requestId"`
	Kind      domain.RequestKind      `json:"kind"`
	RunID     *domain.RunID           `json:"runId,omitempty"`
}

type delegateTaskResult struct {
	TaskID                domain.NodeID             `json:"taskId"`
	ChildThreadID         *domain.ThreadID          `json:"childThreadId"`
	Link                  string                    `json:"link,omitempty"`
	ChildRunID            *domain.RunID             `json:"childRunId"`
	ChildNodeID           domain.NodeID             `json:"childNodeId"`
	Status                domain.SubagentStatus     `json:"status"`
	CompletionWake        domain.CompletionWake     `json:"completionWake"`
	WorkState             domain.SubagentWorkState  `json:"workState"`
	HasPendingChildRuns   bool                      `json:"hasPendingChildRuns"`
	LatestTerminalRunID   *domain.RunID             `json:"latestTerminalRunId"`
	LatestTerminalStatus  *domain.SubagentStatus    `json:"latestTerminalStatus"`
	LatestTerminalSummary *string                   `json:"latestTerminalSummary"`
	ProviderInstanceID    domain.ProviderInstanceID `json:"providerInstanceId"`
	Model                 *string                   `json:"model"`
	Summary               *string                   `json:"summary"`
	HasPendingQuestion    bool                      `json:"hasPendingQuestion"`
	PendingApproval       *pendingApprovalSummary   `json:"pendingApproval"`
	WaitTimedOut          bool                      `json:"waitTimedOut"`
	Next                  string                    `json:"next,omitempty"`
}

func parseTarget(rawAny any) (*delegateTarget, error) {
	if rawAny == nil {
		return nil, nil
	}
	var raw []byte
	if s, ok := rawAny.(string); ok {
		raw = []byte(s)
	} else {
		var err error
		raw, err = json.Marshal(rawAny)
		if err != nil {
			return nil, failf(ErrCodeInvalidRequest, "invalid target: %v", err)
		}
	}
	var t delegateTarget
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, failf(ErrCodeInvalidRequest, "invalid target: %v", err)
	}
	return &t, nil
}

func parseTargetOptions(rawAny any) (map[string]any, error) {
	if rawAny == nil {
		return nil, nil
	}
	raw, err := json.Marshal(rawAny)
	if err != nil {
		return nil, fail(ErrCodeInvalidRequest, "target.options must be an object or array of {id, value}")
	}
	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err == nil {
		return asMap, nil
	}
	var asList []struct {
		ID    string `json:"id"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal(raw, &asList); err == nil {
		out := make(map[string]any, len(asList))
		for _, item := range asList {
			out[item.ID] = item.Value
		}
		return out, nil
	}
	return nil, fail(ErrCodeInvalidRequest, "target.options must be an object or array of {id, value}")
}

func (b *toolkitBuilder) resolveTargetModel(ctx context.Context, target *delegateTarget, parent domain.AppThread) (domain.ModelSelection, error) {
	if target == nil {
		return domain.ModelSelection{}, nil
	}
	opts, err := parseTargetOptions(target.Options)
	if err != nil {
		return domain.ModelSelection{}, err
	}
	instance, err := b.targetInstance(domain.ProviderInstanceID(target.ProviderInstanceID), domain.ProviderDriverKind(target.DriverKind), parent)
	if err != nil {
		return domain.ModelSelection{}, err
	}
	if err := b.assertNoModeOptions(ctx, parent, cmp.Or(instance, parent.ProviderInstanceID), opts); err != nil {
		return domain.ModelSelection{}, err
	}
	return domain.ModelSelection{InstanceID: instance, Model: target.Model, Options: opts}, nil
}

func (b *toolkitBuilder) targetInstance(instance domain.ProviderInstanceID, driver domain.ProviderDriverKind, parent domain.AppThread) (domain.ProviderInstanceID, error) {
	if instance != "" || driver == "" {
		return instance, nil
	}
	var candidates []domain.ProviderInstanceID
	if b.backend.Engine != nil {
		for _, adapter := range b.backend.Engine.Registry().List() {
			if adapter.Driver() == driver {
				candidates = append(candidates, adapter.InstanceID())
			}
		}
	}
	if len(candidates) == 0 {
		return "", failf(ErrCodeProviderUnavailable, "no provider uses the %q driver", driver)
	}
	if slices.Contains(candidates, parent.ProviderInstanceID) {
		return parent.ProviderInstanceID, nil
	}
	return slices.Min(candidates), nil
}

func delegateCommandID(thread domain.ThreadID, clientRequestID string) domain.CommandID {
	if clientRequestID == "" {
		return domain.NewCommandID()
	}
	sum := sha256.Sum256([]byte("delegate\x00" + string(thread) + "\x00" + clientRequestID))
	return domain.CommandID("cmd_mcp_" + hex.EncodeToString(sum[:16]))
}

func inheritedMode(mode string) string {
	if mode == "inherit" {
		return ""
	}
	return mode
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
	target, err := parseTarget(input.Target)
	if err != nil {
		return delegateTaskResult{}, err
	}
	model, err := b.resolveTargetModel(ctx, target, parent.Thread)
	if err != nil {
		return delegateTaskResult{}, err
	}
	rm := domain.RuntimeMode(inheritedMode(input.RuntimeMode))
	im := domain.InteractionMode(inheritedMode(input.InteractionMode))
	if err := assertModeCeiling(parent.Thread, rm, im); err != nil {
		return delegateTaskResult{}, err
	}
	spawned, err := b.backend.Engine.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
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
		CompletionWake:  domain.CompletionWake(input.CompletionWake),
		CreatedBy:       domain.ActorAgent,
		CreationSource:  domain.CreationSourceProvider,
	})
	if err != nil {
		return delegateTaskResult{}, mapOrchestratorError(err)
	}
	timedOut := false
	if input.Mode == "wait" {
		timeout := time.Duration(clampPositiveInt(input.TimeoutMs, 30000, 45000)) * time.Millisecond
		timedOut, _ = b.backend.Engine.WaitForDelegatedTask(ctx, b.scope.ThreadID, spawned.SubagentID, timeout)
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
		WaitTimedOut:        timedOut,
	}
	if run, ok := child.LatestStartedRun(); ok {
		rid := run.ID
		res.ChildRunID = &rid
		if domain.IsRunTerminal(run.Status) {
			res.LatestTerminalRunID = &rid
			st := task.Status
			res.LatestTerminalStatus = &st
		}
	}
	if task.Result != "" {
		s := task.Result
		res.Summary = &s
		res.LatestTerminalSummary = &s
	}
	for _, req := range child.RuntimeRequests {
		if req.Status != domain.RuntimeRequestPending {
			continue
		}
		if req.Kind == domain.RequestKindUserInput {
			res.HasPendingQuestion = true
		} else if res.PendingApproval == nil {
			res.PendingApproval = &pendingApprovalSummary{
				RequestID: req.ID,
				Kind:      req.Kind,
				RunID:     req.RunID,
			}
		}
	}
	if task.IsRunningTask() {
		res.Next = runningTaskNext
	}
	return res, nil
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
			BaseCommand: domain.NewBaseCommand(b.scope.ThreadID, domain.CmdDelegatedTaskDispose),
			SubagentID:  task.ID,
		}); err != nil {
			return taskCancelOutput{}, mapOrchestratorError(err)
		}
		return taskCancelOutput{TaskID: task.ID, Status: string(task.Status)}, nil
	}
	if task.ChildThreadID != nil {
		_ = b.backend.Engine.Store().ThreadLinks().ClearWatchesForThread(ctx, *task.ChildThreadID)
	}
	if _, err := b.backend.Engine.Dispatch(ctx, domain.SubagentStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  b.scope.ThreadID,
			Type:      domain.CmdSubagentStop,
		},
		SubagentID: task.ID,
	}); err != nil {
		return taskCancelOutput{}, mapOrchestratorError(err)
	}
	return taskCancelOutput{TaskID: task.ID, Status: "cancel_requested"}, nil
}

type createThreadItem struct {
	Prompt          string `json:"prompt,omitempty"`
	Title           string `json:"title,omitempty"`
	Target          any    `json:"target,omitempty"`
	RuntimeMode     string `json:"runtimeMode,omitempty"`
	InteractionMode string `json:"interactionMode,omitempty"`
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
	if len(input.Threads) == 0 || len(input.Threads) > 20 {
		return createThreadsOutput{}, fail(ErrCodeInvalidRequest, "threads must contain between 1 and 20 items")
	}
	caller, err := b.projection(ctx, b.scope.ThreadID)
	if err != nil {
		return createThreadsOutput{}, err
	}
	out := make([]createdThreadSummary, 0, len(input.Threads))
	for i, item := range input.Threads {
		target, err := parseTarget(item.Target)
		if err != nil {
			return createThreadsOutput{}, err
		}
		model, err := b.resolveTargetModel(ctx, target, caller.Thread)
		if err != nil {
			return createThreadsOutput{}, err
		}
		if model.InstanceID == "" {
			model.InstanceID = caller.Thread.ProviderInstanceID
			if model.Model == "" {
				model.Model = caller.Thread.ModelSelection.Model
			}
			if len(model.Options) == 0 && model.Model == caller.Thread.ModelSelection.Model {
				model.Options = caller.Thread.ModelSelection.Options
			}
		}
		rm := cmp.Or(domain.RuntimeMode(inheritedMode(item.RuntimeMode)), caller.Thread.RuntimeMode)
		im := cmp.Or(domain.InteractionMode(inheritedMode(item.InteractionMode)), caller.Thread.InteractionMode)
		if err := assertModeCeiling(caller.Thread, rm, im); err != nil {
			return createThreadsOutput{}, err
		}
		var initial *domain.InitialMessageInput
		if prompt := strings.TrimSpace(item.Prompt); prompt != "" {
			initial = &domain.InitialMessageInput{MessageID: domain.NewMessageID(), Text: prompt}
		}
		cmdID := domain.NewCommandID()
		if input.ClientRequestID != "" {
			sum := sha256.Sum256([]byte(fmt.Sprintf("create_threads\x00%s\x00%s\x00%d", b.scope.ThreadID, input.ClientRequestID, i)))
			cmdID = domain.CommandID("cmd_mcp_" + hex.EncodeToString(sum[:16]))
		}
		proj, err := b.backend.Engine.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID:       cmdID,
			ProjectID:       caller.Thread.ProjectID,
			Title:           cmp.Or(strings.TrimSpace(item.Title), "New thread"),
			GenerateTitle:   strings.TrimSpace(item.Title) == "",
			ModelSelection:  model,
			RuntimeMode:     rm,
			InteractionMode: im,
			CreatedBy:       domain.ActorAgent,
			CreationSource:  domain.CreationSourceProvider,
			InitialMessage:  initial,
		})
		if err != nil {
			return createThreadsOutput{}, mapOrchestratorError(err)
		}
		status := "idle"
		var runID *domain.RunID
		if len(proj.Runs) > 0 {
			r := proj.Runs[len(proj.Runs)-1]
			id := r.ID
			runID = &id
			status = string(r.Status)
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
	Cursor           int      `json:"cursor,omitempty"`
	Limit            int      `json:"limit,omitempty"`
}

type threadListItem struct {
	ThreadID           domain.ThreadID           `json:"threadId"`
	ProjectID          domain.ProjectID          `json:"projectId"`
	Title              string                    `json:"title"`
	Link               string                    `json:"link"`
	Status             string                    `json:"status"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model"`
	RuntimeMode        domain.RuntimeMode        `json:"runtimeMode"`
	InteractionMode    domain.InteractionMode    `json:"interactionMode"`
	Settled            bool                      `json:"settled"`
	Snoozed            bool                      `json:"snoozed"`
	Pinned             bool                      `json:"pinned"`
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
	shells, err := b.backend.Engine.Store().Projections().ListShells(ctx, store.ThreadListFilter{
		ProjectID:        projectID,
		IncludeSubagents: input.IncludeSubagents,
	})
	if err != nil {
		return threadListOutput{}, mapOrchestratorError(err)
	}
	titleNeedle := strings.ToLower(strings.TrimSpace(input.TitleContains))
	filtered := make([]threadListItem, 0, len(shells))
	for _, sh := range shells {
		if titleNeedle != "" && !strings.Contains(strings.ToLower(sh.Title), titleNeedle) {
			continue
		}
		settled := sh.SettledAt != nil
		if input.Settled != nil && *input.Settled != settled {
			continue
		}
		snoozed := sh.SnoozedUntil != nil && sh.SnoozedUntil.After(time.Now().UTC())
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
			Link:               formatThreadLink(sh.ID),
			Status:             status,
			ProviderInstanceID: sh.ProviderInstanceID,
			Model:              sh.ModelSelection.Model,
			RuntimeMode:        sh.RuntimeMode,
			InteractionMode:    sh.InteractionMode,
			Settled:            settled,
			Snoozed:            snoozed,
			Pinned:             sh.PinnedAt != nil,
			CreatedAt:          sh.CreatedAt,
			UpdatedAt:          sh.UpdatedAt,
		})
	}
	total := len(filtered)
	limit := clampPositiveInt(input.Limit, 50, 100)
	start := min(max(input.Cursor, 0), total)
	end := min(start+limit, total)
	var nextCursor *int
	if end < total {
		nextCursor = &end
	}
	var pidPtr *domain.ProjectID
	if projectID != "" {
		pidPtr = &projectID
	}
	var curPtr *domain.ThreadID
	if b.scope.ThreadID != "" {
		tid := b.scope.ThreadID
		curPtr = &tid
	}
	return threadListOutput{
		ProjectID:       pidPtr,
		CurrentThreadID: curPtr,
		Threads:         filtered[start:end],
		NextCursor:      nextCursor,
		Total:           total,
	}, nil
}

type threadReadInput struct {
	ThreadID        string `json:"threadId"`
	ItemID          string `json:"itemId,omitempty"`
	TextOffset      int    `json:"textOffset,omitempty"`
	View            string `json:"view,omitempty"`
	AfterPosition   *int   `json:"afterPosition,omitempty"`
	BeforePosition  *int   `json:"beforePosition,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	RunLimit        int    `json:"runLimit,omitempty"`
	MaxCharsPerItem int    `json:"maxCharsPerItem,omitempty"`
}

type threadReadTimelineItem struct {
	Position       int                   `json:"position"`
	ItemID         domain.TurnItemID     `json:"itemId"`
	RunID          *domain.RunID         `json:"runId"`
	Type           string                `json:"type"`
	Status         domain.TurnItemStatus `json:"status"`
	Title          string                `json:"title,omitempty"`
	Text           string                `json:"text,omitempty"`
	TextTruncated  bool                  `json:"textTruncated"`
	NextTextOffset *int                  `json:"nextTextOffset,omitempty"`
	UpdatedAt      time.Time             `json:"updatedAt"`
}

type threadReadOutput struct {
	Thread       domain.AppThread         `json:"thread"`
	Link         string                   `json:"link"`
	RecentRuns   []domain.Run             `json:"recentRuns"`
	Items        []threadReadTimelineItem `json:"items"`
	NextPosition *int                     `json:"nextPosition"`
	HasMore      bool                     `json:"hasMore"`
}

func (b *toolkitBuilder) handleThreadRead(ctx context.Context, input threadReadInput) (threadReadOutput, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadReadOutput{}, err
	}
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return threadReadOutput{}, err
	}
	maxChars := clampPositiveInt(input.MaxCharsPerItem, 4000, 20000)
	limit := clampPositiveInt(input.Limit, 50, 100)
	runLimit := clampPositiveInt(input.RunLimit, 10, 50)

	runs := proj.Runs
	if len(runs) > runLimit {
		runs = runs[len(runs)-runLimit:]
	}

	items := make([]threadReadTimelineItem, 0, len(proj.TurnItems))
	for pos, item := range proj.TurnItems {
		if input.ItemID != "" && string(item.ID) != input.ItemID {
			continue
		}
		if input.View == "messages" && item.Type != domain.TurnItemUserMessage && item.Type != domain.TurnItemAssistantMessage && item.Type != domain.TurnItemSendToUser {
			continue
		}
		if input.AfterPosition != nil && pos <= *input.AfterPosition {
			continue
		}
		if input.BeforePosition != nil && pos >= *input.BeforePosition {
			continue
		}
		text := item.Text
		if text == "" {
			text = item.Output
		}
		offset := max(input.TextOffset, 0)
		if offset > len(text) {
			offset = len(text)
		}
		sliceText := text[offset:]
		truncated := false
		var nextOff *int
		if len(sliceText) > maxChars {
			sliceText = sliceText[:maxChars]
			truncated = true
			no := offset + maxChars
			nextOff = &no
		}
		items = append(items, threadReadTimelineItem{
			Position:       pos,
			ItemID:         item.ID,
			RunID:          item.RunID,
			Type:           string(item.Type),
			Status:         item.Status,
			Title:          item.Title,
			Text:           sliceText,
			TextTruncated:  truncated,
			NextTextOffset: nextOff,
			UpdatedAt:      item.UpdatedAt,
		})
		if len(items) >= limit {
			break
		}
	}
	var nextPos *int
	hasMore := false
	if len(items) > 0 {
		lastPos := items[len(items)-1].Position
		if lastPos+1 < len(proj.TurnItems) {
			hasMore = true
			nextPos = &lastPos
		}
	}
	return threadReadOutput{
		Thread:       proj.Thread,
		Link:         formatThreadLink(proj.Thread.ID),
		RecentRuns:   runs,
		Items:        items,
		NextPosition: nextPos,
		HasMore:      hasMore,
	}, nil
}

type threadUpdateInput struct {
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
	if input.Title != nil && input.RegenerateTitle {
		return threadUpdateOutput{}, fail(ErrCodeInvalidRequest, "set title or regenerateTitle, not both")
	}
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadUpdateOutput{}, err
	}
	if input.RegenerateTitle {
		regenerate := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadTitleRegenerate)}
		if _, err := b.backend.Engine.Dispatch(ctx, regenerate); err != nil {
			return threadUpdateOutput{}, mapOrchestratorError(err)
		}
		if err := b.backend.Engine.WaitForCommandEffects(ctx, regenerate.CommandID); err != nil {
			return threadUpdateOutput{}, err
		}
	}
	if input.Title != nil {
		if _, err := b.backend.Engine.Dispatch(ctx, domain.ThreadMetadataUpdateCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  tid,
				Type:      domain.CmdThreadMetadataUpdate,
			},
			Title: input.Title,
		}); err != nil {
			return threadUpdateOutput{}, mapOrchestratorError(err)
		}
	}
	if input.Tags != nil {
		if _, err := b.backend.Engine.UpdateThreadTags(ctx, tid, input.Tags); err != nil {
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
	mode, err := sendMode(input.Mode)
	if err != nil {
		return threadSendOutput{}, err
	}
	delivery := domain.DeliveryFor(mode)
	ceiling, err := b.callerCeiling(ctx, tid)
	if err != nil {
		return threadSendOutput{}, err
	}
	cmdID := domain.NewCommandID()
	if input.ClientRequestID != "" {
		sum := sha256.Sum256([]byte("send\x00" + string(tid) + "\x00" + input.ClientRequestID))
		cmdID = domain.CommandID("cmd_mcp_" + hex.EncodeToString(sum[:16]))
	}
	sender := b.scope.ThreadID
	var senderPtr *domain.ThreadID
	if sender != "" {
		senderPtr = &sender
	}
	res, err := b.backend.Engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: cmdID,
			ThreadID:  tid,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID:         domain.NewMessageID(),
		Text:              input.Message,
		DispatchMode:      delivery.DispatchMode,
		DeliveryIntent:    delivery.DeliveryIntent,
		ExplicitQueue:     delivery.ExplicitQueue,
		FreshContext:      input.FreshContext,
		OutputSchema:      input.OutputSchema,
		CreatedBy:         domain.ActorAgent,
		CreationSource:    domain.CreationSourceProvider,
		SenderThreadID:    senderPtr,
		PermissionCeiling: ceiling,
	})
	if err != nil {
		return threadSendOutput{}, mapOrchestratorError(err)
	}
	return threadSendOutput{
		ThreadID:  tid,
		Link:      formatThreadLink(tid),
		MessageID: res.MessageID,
		RunID:     res.RunID,
		Status:    b.runStatus(ctx, tid, res.RunID),
		Delivery:  sendOutcome(res.DispatchMode.Type),
	}, nil
}

func sendOutcome(mode domain.DispatchModeType) string {
	switch mode {
	case domain.DispatchQueueAfterActive:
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

type threadWaitOutput struct {
	ThreadID domain.ThreadID `json:"threadId"`
	RunID    *domain.RunID   `json:"runId"`
	Status   string          `json:"status"`
	TimedOut bool            `json:"timedOut"`
	Output   any             `json:"output,omitempty"`
}

func (b *toolkitBuilder) handleThreadWait(ctx context.Context, input threadWaitInput) (threadWaitOutput, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadWaitOutput{}, err
	}
	res, err := b.backend.Engine.WaitForThread(ctx, orchestrator.ThreadWaitOptions{
		ThreadID:                  tid,
		RunID:                     domain.RunID(input.RunID),
		Timeout:                   time.Duration(clampPositiveInt(input.TimeoutMs, 30000, 45000)) * time.Millisecond,
		UntilDelegatedWorkSettled: input.UntilDelegatedWorkSettled,
		UntilOutput:               input.UntilOutput,
	})
	if err != nil {
		return threadWaitOutput{}, mapOrchestratorError(err)
	}
	return threadWaitOutput{
		ThreadID: res.ThreadID,
		RunID:    res.RunID,
		Status:   res.Status,
		TimedOut: res.TimedOut,
		Output:   res.Output,
	}, nil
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
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return threadInterruptOutput{}, err
	}
	proj, err := b.projection(ctx, tid)
	if err != nil {
		return threadInterruptOutput{}, err
	}
	if proj.Thread.Lineage.IsDelegatedTask() {
		return threadInterruptOutput{}, fail(ErrCodeThreadNotInterruptible, "for a delegated child thread, use task_cancel")
	}
	if input.Stop {
		_ = b.backend.Engine.Store().ThreadLinks().ClearWatchesForThread(ctx, tid)
		if _, err := b.backend.Engine.Dispatch(ctx, domain.ThreadStopCommand{
			BaseCommand: domain.BaseCommand{
				CommandID: domain.NewCommandID(),
				ThreadID:  tid,
				Type:      domain.CmdThreadStop,
			},
			Reason:             input.Reason,
			StopDelegatedTasks: true,
		}); err != nil {
			return threadInterruptOutput{}, mapOrchestratorError(err)
		}
		return threadInterruptOutput{ThreadID: tid, Status: "interrupt_requested"}, nil
	}
	var runID domain.RunID
	if input.RunID != "" {
		runID = domain.RunID(input.RunID)
	} else {
		for _, r := range slices.Backward(proj.Runs) {
			if domain.IsRunActive(r.Status) {
				runID = r.ID
				break
			}
		}
	}
	if runID == "" {
		return threadInterruptOutput{ThreadID: tid, Status: "no_active_run"}, nil
	}
	if input.Force {
		if _, err := b.backend.Engine.Dispatch(ctx, domain.RunForceStopCommand{
			BaseCommand: domain.NewBaseCommand(tid, domain.CmdRunForceStop),
			RunID:       runID,
			Reason:      input.Reason,
		}); err != nil {
			return threadInterruptOutput{}, mapOrchestratorError(err)
		}
		return threadInterruptOutput{ThreadID: tid, RunID: &runID, Status: "force_stopped"}, nil
	}
	if _, err := b.backend.Engine.Dispatch(ctx, domain.RunInterruptCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Type:      domain.CmdRunInterrupt,
		},
		RunID:  runID,
		Reason: input.Reason,
	}); err != nil {
		return threadInterruptOutput{}, mapOrchestratorError(err)
	}
	return threadInterruptOutput{ThreadID: tid, RunID: &runID, Status: "interrupt_requested"}, nil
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
	if _, err := b.backend.Engine.SetBackgroundWait(ctx, b.scope.ThreadID, input.TaskIDs, waiting); err != nil {
		return backgroundWaitOutput{}, mapOrchestratorError(err)
	}
	return backgroundWaitOutput{ThreadID: b.scope.ThreadID, Waiting: waiting, TaskIDs: input.TaskIDs}, nil
}

type workflowStopInput struct {
	ThreadID   string `json:"threadId,omitempty"`
	SubagentID string `json:"subagentId"`
}

type workflowStopOutput struct {
	ThreadID   domain.ThreadID `json:"threadId"`
	SubagentID domain.NodeID   `json:"subagentId"`
	Stopped    bool            `json:"stopped"`
}

func (b *toolkitBuilder) handleWorkflowStop(ctx context.Context, input workflowStopInput) (workflowStopOutput, error) {
	tid, err := b.ownThreadID(input.ThreadID, "xo_workflow_stop")
	if err != nil {
		return workflowStopOutput{}, err
	}
	if _, err := b.backend.Engine.Dispatch(ctx, domain.SubagentStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Type:      domain.CmdSubagentStop,
		},
		SubagentID: domain.NodeID(input.SubagentID),
	}); err != nil {
		return workflowStopOutput{}, mapOrchestratorError(err)
	}
	return workflowStopOutput{ThreadID: tid, SubagentID: domain.NodeID(input.SubagentID), Stopped: true}, nil
}
