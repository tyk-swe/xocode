package mcpserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Orchestrator interface {
	GetThreadProjection(context.Context, domain.ThreadID) (domain.ThreadProjection, bool, error)
	SpawnSubagent(context.Context, domain.DelegatedTaskRequestCommand) (orchestrator.SpawnSubagentResult, error)
	StopSubagent(context.Context, domain.SubagentStopCommand) (domain.CommandReceipt, error)
}

type Instance struct {
	ID     domain.ProviderInstanceID
	Driver domain.ProviderDriverKind
}

type Backend struct {
	Orchestrator Orchestrator
	Instances    []Instance
	Providers    func(context.Context) []provider.ProbeResult
}

var implementation = &mcp.Implementation{Name: provider.ToolServerName, Version: "1"}

const instructions = "xocode runs sub-agents for this thread. Delegate independent work with delegate_task. Each task runs in its own thread and its result comes back as a new message here"

type taskTools struct {
	backend Backend
	thread  domain.ThreadID
}

func newToolServer(backend Backend, thread domain.ThreadID, schemas *mcp.SchemaCache) *mcp.Server {
	server := mcp.NewServer(implementation, &mcp.ServerOptions{Instructions: instructions, SchemaCache: schemas})
	tools := taskTools{backend: backend, thread: thread}
	local := false
	reads := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &local}
	changes := &mcp.ToolAnnotations{DestructiveHint: &local, OpenWorldHint: &local}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "orchestrator_capabilities",
		Description: "List this thread's settings and the providers, models and permission modes that delegated tasks can use",
		Annotations: reads,
	}, tools.capabilities)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_task",
		Description: "Start a sub-agent on a task in its own thread and return at once. A new message in this thread reports when the task finishes, so do not poll for it. Only works while this thread is running a turn",
		Annotations: changes,
	}, tools.delegate)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "task_status",
		Description: "Read the status and result of a task this thread delegated",
		Annotations: reads,
	}, tools.status)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "task_cancel",
		Description: "Stop a task this thread delegated",
		Annotations: changes,
	}, tools.cancel)
	return server
}

type capabilitiesInput struct {
	Search string `json:"search,omitempty" jsonschema:"only list providers and models whose name contains this text"`
}

type threadSettings struct {
	ThreadID           domain.ThreadID           `json:"threadId"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model,omitempty"`
	RuntimeMode        domain.RuntimeMode        `json:"runtimeMode"`
	InteractionMode    domain.InteractionMode    `json:"interactionMode"`
}

type providerOption struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	DriverKind         domain.ProviderDriverKind `json:"driverKind"`
	Name               string                    `json:"name,omitempty"`
	Available          bool                      `json:"available"`
	DefaultModel       string                    `json:"defaultModel,omitempty"`
	Models             []string                  `json:"models"`
	RuntimeModes       []domain.RuntimeMode      `json:"runtimeModes"`
	PlanMode           bool                      `json:"planMode"`
}

type capabilitiesOutput struct {
	Thread          threadSettings   `json:"thread"`
	RunningTasks    int              `json:"runningTasks"`
	MaxRunningTasks int              `json:"maxRunningTasks"`
	Providers       []providerOption `json:"providers"`
}

func (t taskTools) projection(ctx context.Context, thread domain.ThreadID) (domain.ThreadProjection, error) {
	proj, found, err := t.backend.Orchestrator.GetThreadProjection(ctx, thread)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !found {
		return domain.ThreadProjection{}, fmt.Errorf("thread %s was not found", thread)
	}
	return proj, nil
}

func (t taskTools) capabilities(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input capabilitiesInput,
) (*mcp.CallToolResult, capabilitiesOutput, error) {
	proj, err := t.projection(ctx, t.thread)
	if err != nil {
		return nil, capabilitiesOutput{}, err
	}
	search := strings.ToLower(strings.TrimSpace(input.Search))
	options := []providerOption{}
	for _, probe := range t.backend.Providers(ctx) {
		if option, matches := describeProvider(probe, search); matches {
			options = append(options, option)
		}
	}
	slices.SortFunc(options, func(a, b providerOption) int {
		return cmp.Compare(a.ProviderInstanceID, b.ProviderInstanceID)
	})
	return nil, capabilitiesOutput{
		Thread: threadSettings{
			ThreadID:           proj.Thread.ID,
			ProviderInstanceID: proj.Thread.ProviderInstanceID,
			Model:              proj.Thread.ModelSelection.Model,
			RuntimeMode:        proj.Thread.RuntimeMode,
			InteractionMode:    proj.Thread.InteractionMode,
		},
		RunningTasks:    len(proj.RunningTasks()),
		MaxRunningTasks: orchestrator.MaxRunningDelegatedTasks,
		Providers:       options,
	}, nil
}

func describeProvider(probe provider.ProbeResult, search string) (providerOption, bool) {
	contains := func(values ...string) bool {
		return slices.ContainsFunc(values, func(value string) bool {
			return strings.Contains(strings.ToLower(value), search)
		})
	}
	whole := contains(string(probe.InstanceID), string(probe.Driver), probe.DisplayName)
	models := []string{}
	for _, model := range probe.Models {
		if whole || contains(model.ID, model.DisplayName) {
			models = append(models, model.ID)
		}
	}
	modes := slices.DeleteFunc([]domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}, func(mode domain.RuntimeMode) bool { return !probe.Capabilities.SupportsRuntimeMode(mode) })
	return providerOption{
		ProviderInstanceID: probe.InstanceID,
		DriverKind:         probe.Driver,
		Name:               probe.DisplayName,
		Available:          probe.Available,
		DefaultModel:       probe.DefaultModel,
		Models:             models,
		RuntimeModes:       modes,
		PlanMode:           probe.Capabilities.SupportsInteractionMode(domain.InteractionModePlan),
	}, whole || len(models) > 0
}

type delegateTarget struct {
	ProviderInstanceID string         `json:"providerInstanceId,omitempty" jsonschema:"provider instance listed by orchestrator_capabilities"`
	DriverKind         string         `json:"driverKind,omitempty" jsonschema:"claude, codex, antigravity, grok, fx, kiro, acp-registry, opencode, pi, muse, or acp, used when no instance is named"`
	Model              string         `json:"model,omitempty"`
	Options            map[string]any `json:"options,omitempty" jsonschema:"model options such as reasoning effort"`
}

type delegateInput struct {
	Task            string          `json:"task" jsonschema:"what the sub-agent should do, with all the context it needs"`
	Title           string          `json:"title,omitempty" jsonschema:"short name for the task"`
	Role            string          `json:"role,omitempty" jsonschema:"implementation, research, review, design, test or general"`
	Target          *delegateTarget `json:"target,omitempty" jsonschema:"provider and model, which default to this thread's"`
	Isolation       string          `json:"isolation,omitempty" jsonschema:"shared (default) works in this checkout, worktree gives the task its own git worktree from the current commit"`
	RuntimeMode     string          `json:"runtimeMode,omitempty" jsonschema:"inherit (default), approval-required, auto-accept-edits, auto or full-access, never above this thread's mode"`
	InteractionMode string          `json:"interactionMode,omitempty" jsonschema:"inherit (default), default or plan"`
	ClientRequestID string          `json:"clientRequestId,omitempty" jsonschema:"repeat the same value to retry a call without starting the task twice"`
}

type taskStarted struct {
	TaskID        domain.NodeID   `json:"taskId"`
	ChildThreadID domain.ThreadID `json:"childThreadId"`
	ChildRunID    domain.RunID    `json:"childRunId,omitempty"`
	Next          string          `json:"next"`
}

var taskRoles = []string{"implementation", "research", "review", "design", "test", "general"}

func (i delegateInput) prompt() (string, error) {
	task := strings.TrimSpace(i.Task)
	switch {
	case task == "":
		return "", errors.New("task must describe the work")
	case i.Role == "" || i.Role == "general":
		return task, nil
	case !slices.Contains(taskRoles, i.Role):
		return "", fmt.Errorf("role must be one of %s", strings.Join(taskRoles, ", "))
	}
	return fmt.Sprintf("Act as the %s sub-agent for this task.\n\n%s", i.Role, task), nil
}

func (i delegateInput) workspace() (*domain.WorkspaceStrategy, error) {
	switch i.Isolation {
	case "", "shared":
		return nil, nil
	case "worktree":
		return &domain.WorkspaceStrategy{Type: domain.WorkspaceStrategyWorktree}, nil
	}
	return nil, errors.New("isolation must be shared or worktree")
}

func (t taskTools) model(target *delegateTarget, parent domain.AppThread) (domain.ModelSelection, error) {
	if target == nil {
		return domain.ModelSelection{}, nil
	}
	selection := domain.ModelSelection{
		InstanceID: domain.ProviderInstanceID(target.ProviderInstanceID),
		Model:      target.Model,
		Options:    target.Options,
	}
	driver := domain.ProviderDriverKind(target.DriverKind)
	if selection.InstanceID != "" || driver == "" {
		return selection, nil
	}
	var candidates []domain.ProviderInstanceID
	for _, instance := range t.backend.Instances {
		if instance.Driver == driver {
			candidates = append(candidates, instance.ID)
		}
	}
	if len(candidates) == 0 {
		return domain.ModelSelection{}, fmt.Errorf("no provider uses the %q driver", driver)
	}
	selection.InstanceID = slices.Min(candidates)
	if slices.Contains(candidates, parent.ProviderInstanceID) {
		selection.InstanceID = parent.ProviderInstanceID
	}
	return selection, nil
}

func inherited(mode string) string {
	if mode == "inherit" {
		return ""
	}
	return mode
}

func commandID(kind string, thread domain.ThreadID, clientRequestID string) domain.CommandID {
	if clientRequestID == "" {
		return domain.NewCommandID()
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{kind, string(thread), clientRequestID}, "\x00")))
	return domain.CommandID("cmd_mcp_" + hex.EncodeToString(sum[:16]))
}

func (t taskTools) delegate(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input delegateInput,
) (*mcp.CallToolResult, taskStarted, error) {
	prompt, err := input.prompt()
	if err != nil {
		return nil, taskStarted{}, err
	}
	workspace, err := input.workspace()
	if err != nil {
		return nil, taskStarted{}, err
	}
	parent, err := t.projection(ctx, t.thread)
	if err != nil {
		return nil, taskStarted{}, err
	}
	model, err := t.model(input.Target, parent.Thread)
	if err != nil {
		return nil, taskStarted{}, err
	}
	spawned, err := t.backend.Orchestrator.SpawnSubagent(ctx, domain.DelegatedTaskRequestCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: commandID("delegate", t.thread, input.ClientRequestID),
			ThreadID:  t.thread,
			Type:      domain.CmdDelegatedTaskRequest,
		},
		ParentThreadID:  t.thread,
		Task:            prompt,
		Title:           strings.TrimSpace(input.Title),
		ModelSelection:  model,
		RuntimeMode:     domain.RuntimeMode(inherited(input.RuntimeMode)),
		InteractionMode: domain.InteractionMode(inherited(input.InteractionMode)),
		Workspace:       workspace,
		CreatedBy:       domain.ActorAgent,
		CreationSource:  domain.CreationSourceProvider,
	})
	if err != nil {
		return nil, taskStarted{}, err
	}
	return nil, taskStarted{
		TaskID:        spawned.SubagentID,
		ChildThreadID: spawned.ChildThreadID,
		ChildRunID:    spawned.ChildRunID,
		Next:          "A new message in this thread reports when the task finishes. Continue other work or end your turn",
	}, nil
}

type taskInput struct {
	TaskID string `json:"taskId" jsonschema:"id returned by delegate_task"`
}

type taskState struct {
	TaskID             domain.NodeID             `json:"taskId"`
	ChildThreadID      domain.ThreadID           `json:"childThreadId"`
	ChildRunID         domain.RunID              `json:"childRunId,omitempty"`
	Status             domain.SubagentStatus     `json:"status"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model,omitempty"`
	Summary            string                    `json:"summary,omitempty"`
	PendingApproval    bool                      `json:"pendingApproval"`
	PendingQuestion    bool                      `json:"pendingQuestion"`
	Next               string                    `json:"next"`
}

func (t taskTools) task(ctx context.Context, id string) (domain.Subagent, error) {
	parent, err := t.projection(ctx, t.thread)
	if err != nil {
		return domain.Subagent{}, err
	}
	i := slices.IndexFunc(parent.Subagents, func(sub domain.Subagent) bool {
		return string(sub.ID) == id && sub.Origin == domain.SubagentOriginAppOwned && sub.ChildThreadID != nil
	})
	if i < 0 {
		return domain.Subagent{}, fmt.Errorf("this thread has no delegated task %q", id)
	}
	return parent.Subagents[i], nil
}

func (t taskTools) state(ctx context.Context, id string) (taskState, error) {
	task, err := t.task(ctx, id)
	if err != nil {
		return taskState{}, err
	}
	child, err := t.projection(ctx, *task.ChildThreadID)
	if err != nil {
		return taskState{}, err
	}
	state := taskState{
		TaskID:             task.ID,
		ChildThreadID:      child.Thread.ID,
		Status:             task.Status,
		ProviderInstanceID: child.Thread.ProviderInstanceID,
		Model:              child.Thread.ModelSelection.Model,
		Summary:            task.Result,
	}
	if run, started := child.LatestStartedRun(); started {
		state.ChildRunID = run.ID
	}
	for _, request := range child.RuntimeRequests {
		if request.Status != domain.RuntimeRequestPending {
			continue
		}
		if request.Kind == domain.RequestKindUserInput {
			state.PendingQuestion = true
		} else {
			state.PendingApproval = true
		}
	}
	switch {
	case !task.IsRunningTask():
		state.Next = "The task is finished"
	case state.PendingApproval || state.PendingQuestion:
		state.Next = "The task is waiting for the user to answer a request. A new message in this thread reports when it finishes"
	default:
		state.Next = "The task is still running. A new message in this thread reports when it finishes, so do not poll for it"
	}
	return state, nil
}

func (t taskTools) status(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input taskInput,
) (*mcp.CallToolResult, taskState, error) {
	state, err := t.state(ctx, input.TaskID)
	return nil, state, err
}

func (t taskTools) cancel(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input taskInput,
) (*mcp.CallToolResult, taskState, error) {
	task, err := t.task(ctx, input.TaskID)
	if err != nil {
		return nil, taskState{}, err
	}
	if _, err := t.backend.Orchestrator.StopSubagent(ctx, domain.SubagentStopCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  t.thread,
			Type:      domain.CmdSubagentStop,
		},
		SubagentID: task.ID,
	}); err != nil {
		return nil, taskState{}, err
	}
	state, err := t.state(ctx, input.TaskID)
	return nil, state, err
}
