package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type Backend struct {
	Store        *store.Store
	Registry     *provider.Registry
	Engine       *orchestrator.Engine
	Providers    func(context.Context) []provider.ProbeResult
	Workflows    *workflow.Runner
	Attachments  *attachment.Store
	Secrets      *secrets.Store
	Scheduler    *scheduler.Scheduler
	Forge        forge.Client
	Trackers     func(context.Context, domain.IssueTracker) (forge.IssueTracker, error)
	PRGuides     *forge.GuideRunner
	Config       func() config.Config
	UpdateConfig func(func(*config.Config) error) (config.Config, error)
}

func (b Backend) homeDir() string {
	if b.Config == nil {
		return ""
	}
	return b.Config().HomeDir
}

type pendingUpload struct {
	ID        string
	Name      string
	MediaType string
	Path      string
}

var implementation = &mcp.Implementation{Name: provider.ToolServerName, Version: "2"}

const instructions = "xocode orchestrates threads, sub-agents, worktrees, workflows, pull requests, issues, and scheduled tasks. Call orchestrator_capabilities before delegating work."

type registeredTool struct {
	name        string
	description string
	enabled     bool
	inputSchema any
	register    func(s *mcp.Server)
	callRaw     func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error)
}

type toolkitBuilder struct {
	backend  Backend
	scope    InvocationScope
	exposure *exposureTracker
	uploads  *uploadStore
	hooks    *hookStore
	tools    []registeredTool
}

func addTool[In, Out any](b *toolkitBuilder, name string, fn func(context.Context, In) (Out, error), enabled bool, annotations *mcp.ToolAnnotations, description string) {
	addTypedTool(b, &mcp.Tool{Name: name, Description: description, Annotations: annotations}, enabled, fn)
}

func addTypedTool[In, Out any](
	b *toolkitBuilder,
	tool *mcp.Tool,
	enabled bool,
	fn func(ctx context.Context, input In) (Out, error),
) {
	schema := tool.InputSchema
	if schema == nil {
		if inferred, err := jsonschema.For[In](nil); err == nil {
			schema = inferred
		}
	}
	b.tools = append(b.tools, registeredTool{
		name:        tool.Name,
		description: tool.Description,
		enabled:     enabled,
		inputSchema: schema,
		register: func(s *mcp.Server) {
			mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
				out, err := fn(ctx, input)
				if err != nil {
					var zero Out
					return errorToolResult(err), zero, nil
				}
				return nil, out, nil
			})
		},
		callRaw: func(ctx context.Context, raw json.RawMessage) (*mcp.CallToolResult, error) {
			var input In
			if len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &input); err != nil {
					return errorToolResult(failf(ErrCodeInvalidRequest, "invalid arguments for %s: %v", tool.Name, err)), nil
				}
			}
			out, err := fn(ctx, input)
			if err != nil {
				return errorToolResult(err), nil
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				return errorToolResult(err), nil
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
			}, nil
		},
	})
}

func readOnlyAnnotations() *mcp.ToolAnnotations {
	local := false
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &local}
}

func writeAnnotations(destructive bool) *mcp.ToolAnnotations {
	local := false
	return &mcp.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &local}
}

func openWorldAnnotations(readOnly, destructive bool) *mcp.ToolAnnotations {
	open := true
	return &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, OpenWorldHint: &open}
}

func (b *toolkitBuilder) buildAll() {
	b.registerOrchestratorTools()
	b.registerThreadTools()
	b.registerMessageSecretTools()
	b.registerProjectTools()
	b.registerWorktreeTools()
	b.registerWorkflowTools()
	b.registerAttachmentTools()
	b.registerEnvironmentTools()
	b.registerScheduleTools()
	b.registerPullRequestTools()
	b.registerIssueTools()
}

func (b *toolkitBuilder) searchableCatalog() []SearchableTool {
	out := make([]SearchableTool, 0, len(b.tools))
	for _, t := range b.tools {
		out = append(out, SearchableTool{
			Name:        t.name,
			Description: t.description,
			InputSchema: t.inputSchema,
			Enabled:     t.enabled,
		})
	}
	return out
}

type toolSearchInput struct {
	Query string `json:"query" jsonschema:"search by tool name or purpose"`
}

type toolSearchOutput struct {
	Tools []ListedTool `json:"tools"`
}

type toolCallInput struct {
	Name      string         `json:"name" jsonschema:"exact tool name from tool_search"`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"JSON object of tool arguments"`
}

func (input *toolCallInput) UnmarshalJSON(raw []byte) error {
	type fields toolCallInput
	return domain.UnmarshalWithNumbers(raw, (*fields)(input))
}

func newToolServer(backend Backend, scope InvocationScope, exposure *exposureTracker, uploads *uploadStore, hooks *hookStore, schemas *mcp.SchemaCache, request rpcTarget) *mcp.Server {
	server := mcp.NewServer(implementation, &mcp.ServerOptions{
		Instructions: instructions,
		SchemaCache:  schemas,
	})
	b := &toolkitBuilder{
		backend:  backend,
		scope:    scope,
		exposure: exposure,
		uploads:  uploads,
		hooks:    hooks,
	}
	b.buildAll()

	mode := scope.ExposureMode
	sessionKey := string(scope.SessionID)

	if mode == "deferred" || mode == "deferred-proxy" {
		mcp.AddTool(server, &mcp.Tool{
			Name:        ToolSearchName,
			Description: "Find xocode tools you do not have yet. If tool_call is available, pass it the returned tool's name and your arguments. Otherwise search loads the tools so you can call them by name.",
			Annotations: readOnlyAnnotations(),
		}, func(_ context.Context, _ *mcp.CallToolRequest, in toolSearchInput) (*mcp.CallToolResult, toolSearchOutput, error) {
			found := exposure.search(sessionKey, in.Query, mode, b.searchableCatalog())
			return nil, toolSearchOutput{Tools: found}, nil
		})
	}

	if mode == "deferred-proxy" {
		mcp.AddTool(server, &mcp.Tool{
			Name:        ToolCallName,
			Description: "Run a deferred xocode tool by name with its JSON arguments.",
			Annotations: openWorldAnnotations(false, true),
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in toolCallInput) (*mcp.CallToolResult, any, error) {
			idx := slices.IndexFunc(b.tools, func(t registeredTool) bool { return t.name == in.Name })
			if idx < 0 || !b.tools[idx].enabled {
				return errorToolResult(failf(ErrCodeCapabilityDenied, "tool %q is not available", in.Name)), nil, nil
			}
			var rawArgs json.RawMessage
			if in.Arguments != nil {
				encoded, err := json.Marshal(in.Arguments)
				if err != nil {
					return errorToolResult(failf(ErrCodeInvalidRequest, "invalid arguments: %v", err)), nil, nil
				}
				rawArgs = encoded
			}
			res, err := b.tools[idx].callRaw(ctx, rawArgs)
			return res, nil, err
		})
	}

	for _, t := range b.tools {
		if !t.enabled {
			continue
		}
		if request.listing() && !exposure.isListed(sessionKey, t.name, mode) {
			continue
		}
		if called := request.calledTool(); called != "" && called != t.name {
			continue
		}
		t.register(server)
	}
	return server
}

func (b *toolkitBuilder) projection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	if b.backend.Engine == nil {
		return domain.ThreadProjection{}, fail(ErrCodeOrchestrationError, "orchestrator engine is unavailable")
	}
	proj, found, err := b.backend.Engine.Threads.GetThreadProjection(ctx, threadID)
	if err != nil {
		return domain.ThreadProjection{}, mapOrchestratorError(err)
	}
	if !found || proj.Thread.DeletedAt != nil {
		return domain.ThreadProjection{}, failf(ErrCodeThreadNotFound, "thread %s was not found", threadID)
	}
	return proj, nil
}

func (b *toolkitBuilder) targetProjection(ctx context.Context, requested string) (domain.ThreadProjection, error) {
	id, err := b.targetThreadID(requested)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	return b.projection(ctx, id)
}

func (b *toolkitBuilder) targetThreadID(requested string) (domain.ThreadID, error) {
	if b.scope.IsSubagent {
		return b.ownThreadID(requested, "delegated child tasks")
	}
	if requested != "" {
		return domain.ThreadID(requested), nil
	}
	if b.scope.ThreadID == "" {
		return "", fail(ErrCodeThreadCredentialRequired, "threadId is required outside a thread")
	}
	return b.scope.ThreadID, nil
}

func (b *toolkitBuilder) ownThreadID(requested, actor string) (domain.ThreadID, error) {
	if err := requireThreadScope(b.scope, actor); err != nil {
		return "", err
	}
	if requested != "" && domain.ThreadID(requested) != b.scope.ThreadID {
		return "", failf(ErrCodeCapabilityDenied, "%s can only act on the calling thread", actor)
	}
	return b.scope.ThreadID, nil
}

func (b *toolkitBuilder) threadCwd(ctx context.Context, threadID domain.ThreadID) (string, error) {
	proj, err := b.projection(ctx, threadID)
	if err != nil {
		return "", err
	}
	if proj.Thread.WorktreePath != "" {
		return proj.Thread.WorktreePath, nil
	}
	project, ok, err := b.backend.Store.Projects().Get(ctx, proj.Thread.ProjectID, false)
	if err != nil {
		return "", mapOrchestratorError(err)
	}
	if !ok {
		return "", failf(ErrCodeOrchestrationError, "project %s not found", proj.Thread.ProjectID)
	}
	return project.WorkspaceRoot, nil
}

func optionalString[S ~string](value S) *S {
	if value == "" {
		return nil
	}
	return &value
}

func formatThreadLink(id domain.ThreadID) string {
	return fmt.Sprintf("xocode://thread/%s", id)
}
