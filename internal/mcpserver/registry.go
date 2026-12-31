package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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
	"github.com/tyk-swe/xocode/internal/textgen"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type Backend struct {
	Store            *store.Store
	Registry         *provider.Registry
	Engine           *orchestrator.Engine
	Providers        func(context.Context) []provider.ProbeResult
	RefreshProviders func(context.Context) []provider.ProbeResult
	Workflows        *workflow.Runner
	Attachments      *attachment.Store
	Secrets          *secrets.Store
	Scheduler        *scheduler.Scheduler
	Forge            forge.Client
	Trackers         func(context.Context, domain.IssueTracker) (forge.IssueTracker, error)
	PRGuides         *forge.GuideRunner
	TextGen          *textgen.Service
	Config           func() config.Config
	UpdateConfig     func(func(*config.Config) error) (config.Config, error)
	PeerLinks        PeerLinkService
}

func (b Backend) homeDir() string {
	if b.Config == nil {
		return ""
	}
	return b.Config().HomeDir
}

type pendingUpload struct {
	uploadInfo
	ID        string
	ExpiresAt time.Time
	Owner     domain.ThreadID
	SessionID domain.ProviderSessionID
	Path      string
}

var implementation = &mcp.Implementation{Name: provider.ToolServerName, Version: "2"}

const instructions = "xocode orchestrates threads, sub-agents, worktrees, workflows, pull requests, issues, and scheduled tasks. Call orchestrator_capabilities before delegating work."

type toolEnableFunc func(InvocationScope, Backend) bool

func alwaysEnabled(InvocationScope, Backend) bool             { return true }
func notSubagent(scope InvocationScope, _ Backend) bool       { return !scope.IsSubagent }
func hasThreadScope(scope InvocationScope, _ Backend) bool    { return scope.ThreadID != "" }
func hasBackgroundWait(scope InvocationScope, _ Backend) bool { return scope.BackgroundWait }
func hasForge(scope InvocationScope, backend Backend) bool {
	return backend.Forge != nil && scope.ForgeAvailable
}
func hasIssues(scope InvocationScope, backend Backend) bool {
	return backend.Forge != nil && scope.ForgeAvailable || scope.IssueTracker
}
func peerLinksEnabled(scope InvocationScope, backend Backend) bool {
	return backend.PeerLinks != nil && !scope.PeerForwarded
}

type registeredTool struct {
	*mcp.Tool
	enabled    toolEnableFunc
	threadOnly bool
	hostOnly   bool
	contract   func(forwardable bool) (toolContract, error)
	call       func(b *toolkitBuilder, ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error)
}

func (t registeredTool) isEnabled(scope InvocationScope, backend Backend) bool {
	return t.enabled == nil || t.enabled(scope, backend)
}

type toolCatalog struct {
	tools  []registeredTool
	byName map[string]registeredTool
}

func newToolCatalog(contracts map[string]toolContract) *toolCatalog {
	catalog := &toolCatalog{}
	b := &toolkitBuilder{
		contracts: contracts,
		catalog:   catalog,
	}
	b.buildAll()
	catalog.tools = b.tools
	catalog.byName = make(map[string]registeredTool, len(b.tools))
	for _, t := range b.tools {
		catalog.byName[t.Name] = t
	}
	return catalog
}

func (c *toolCatalog) searchable(scope InvocationScope, backend Backend) []SearchableTool {
	out := make([]SearchableTool, 0, len(c.tools))
	for _, t := range c.tools {
		out = append(out, SearchableTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
			Enabled:     t.isEnabled(scope, backend) && scope.allowsTool(t) == nil,
		})
	}
	return out
}

type toolkitBuilder struct {
	backend   Backend
	scope     InvocationScope
	contracts map[string]toolContract
	catalog   *toolCatalog
	uploads   *uploadStore
	hooks     *hookStore
	approvals *sessionApprovalCache
	tools     []registeredTool
}

func addTool[In, Out any](b *toolkitBuilder, name string, fn func(*toolkitBuilder, context.Context, In) (Out, error), enabled toolEnableFunc, annotations *mcp.ToolAnnotations, description string) {
	addTypedTool(b, &mcp.Tool{Name: name, Description: description, Annotations: annotations}, enabled, fn)
}

func addTypedTool[In, Out any](
	b *toolkitBuilder,
	tool *mcp.Tool,
	enabled toolEnableFunc,
	fn func(b *toolkitBuilder, ctx context.Context, input In) (Out, error),
) {
	addTypedToolWithApproval(b, tool, enabled, false, fn)
}

func addTypedToolWithApproval[In, Out any](
	b *toolkitBuilder,
	tool *mcp.Tool,
	enabled toolEnableFunc,
	skipApproval bool,
	fn func(b *toolkitBuilder, ctx context.Context, input In) (Out, error),
) {
	contract, ok := b.contracts[tool.Name]
	if !ok {
		b.tools = append(b.tools, registeredTool{Tool: tool, contract: contractFor[In, Out]})
		return
	}
	declared := *tool
	declared.InputSchema = contract.input
	if tool.Name == "xo_background_wait" || tool.Name == "request_secret" {
		declared.Meta = mcp.Meta{"anthropic/alwaysLoad": true}
	}
	if contract.output != nil {
		declared.OutputSchema = contract.output
	}
	toolIdx := len(b.tools)
	catalog := b.catalog
	call := func(b *toolkitBuilder, ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		rawArgs := req.Params.Arguments
		if tool.Name != "xo_peer_link_remove" {
			if targetEnvID, strippedArgs, hasEnvID, parseErr := extractEnvironmentID(rawArgs); parseErr != nil {
				res := errorToolResult(failf(ErrCodeInvalidRequest, "%s: %v", tool.Name, parseErr))
				recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
				return res, nil
			} else if hasEnvID && targetEnvID != "" {
				if targetEnvID != string(b.localEnvironmentID()) {
					res, err := b.forwardToolCall(ctx, catalog.tools[toolIdx], targetEnvID, strippedArgs)
					recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
					return res, err
				}
				rawArgs = strippedArgs
			}
		}
		in, err := decodeArguments[In](tool.Name, contract, rawArgs)
		if err != nil {
			res := errorToolResult(failf(ErrCodeInvalidRequest, "%s: %v", tool.Name, err))
			recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
			return res, nil
		}
		if !skipApproval {
			if err := b.requireToolApproval(ctx, &declared, rawArgs); err != nil {
				res := errorToolResult(err)
				recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
				return res, nil
			}
		}
		out, err := fn(b, ctx, in)
		if err != nil {
			res := errorToolResult(err)
			recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
			return res, nil
		}
		encoded, err := json.Marshal(out)
		if err != nil {
			res := errorToolResult(err)
			recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
			return res, nil
		}
		res := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
			StructuredContent: json.RawMessage(encoded),
		}
		recordToolResult(b.scope.outputs, tool.Name, req.Params.Arguments, res)
		return res, nil
	}
	b.tools = append(b.tools, registeredTool{Tool: &declared, enabled: enabled, call: call})
}

func recordToolResult(cache *provider.ToolOutputCache, toolName string, rawArgs json.RawMessage, res *mcp.CallToolResult) {
	if cache == nil || res == nil {
		return
	}
	var out string
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok && text.Text != "" {
			if out != "" {
				out += "\n"
			}
			out += text.Text
		}
	}
	if out == "" && res.StructuredContent != nil {
		if encoded, err := json.Marshal(res.StructuredContent); err == nil {
			out = string(encoded)
		}
	}
	cache.Record(toolName, rawArgs, out)
}

func decodeArguments[In any](name string, contract toolContract, raw json.RawMessage) (In, error) {
	var zero In
	input := raw
	if len(raw) == 0 || string(raw) == "null" {
		input = json.RawMessage("{}")
	}
	args, err := domain.DecodeJSONWithNumbers[map[string]any](input)
	if err != nil {
		return zero, err
	}
	key := "target"
	rows := []map[string]any{args}
	switch name {
	case "schedule_task":
		key = "schedule"
	case "create_threads":
		rows = nil
		items, _ := args["threads"].([]any)
		for _, item := range items {
			if entry, ok := item.(map[string]any); ok {
				rows = append(rows, entry)
			}
		}
	case "delegate_task":
	default:
		rows = nil
	}
	changed := false
	if _, hasSummary := args["toolSummary"]; hasSummary {
		if contract.input == nil || contract.input.Properties["toolSummary"] == nil {
			delete(args, "toolSummary")
			changed = true
		}
	}
	for _, row := range rows {
		if text, ok := row[key].(string); ok {
			nested, err := domain.DecodeJSONWithNumbers[map[string]any]([]byte(text))
			if err != nil || nested == nil {
				return zero, fmt.Errorf("%s must be a JSON object", key)
			}
			row[key] = nested
			changed = true
		}
	}
	if err := contract.check.Validate(args); err != nil {
		return zero, err
	}
	if changed {
		encoded, err := json.Marshal(args)
		if err != nil {
			return zero, err
		}
		return domain.DecodeJSONWithNumbers[In](encoded)
	}
	return domain.DecodeJSONWithNumbers[In](input)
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

func exposureSessionKey(scope InvocationScope) string {
	if scope.isExternal() {
		return "external\x00" + string(scope.ExternalTokenID) + "\x00" + string(scope.ExternalScope)
	}
	return string(scope.SessionID) + "\x00" + string(scope.ThreadID)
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

func newSharedToolServer(backend Backend, catalog *toolCatalog, exposure *exposureTracker, uploads *uploadStore, hooks *hookStore, approvals *sessionApprovalCache, external bool) *mcp.Server {
	serverOpts := &mcp.ServerOptions{
		Instructions: instructions,
	}
	if external {
		caps := &mcp.ServerCapabilities{}
		caps.AddExtension(eventsExtensionName, map[string]any{
			"endpoint":     eventsBasePath,
			"transports":   []string{"poll", "sse", "webhook"},
			"leaseSeconds": int(defaultEventLeaseDuration.Seconds()),
			"bufferSize":   maxEventBufferSize,
		})
		serverOpts.Capabilities = caps
	}
	server := mcp.NewServer(implementation, serverOpts)

	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolSearchName,
		Description: "Find xocode tools you do not have yet. If tool_call is available, pass it the returned tool's name and your arguments. Otherwise search loads the tools so you can call them by name.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in toolSearchInput) (*mcp.CallToolResult, toolSearchOutput, error) {
		scope, _ := ctx.Value(callerKey{}).(InvocationScope)
		found := exposure.search(exposureSessionKey(scope), in.Query, scope.ExposureMode, catalog.searchable(scope, backend))
		return nil, toolSearchOutput{Tools: found}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolCallName,
		Description: "Run a deferred xocode tool by name with its JSON arguments.",
		Annotations: openWorldAnnotations(false, true),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in toolCallInput) (*mcp.CallToolResult, any, error) {
		scope, _ := ctx.Value(callerKey{}).(InvocationScope)
		if in.Name == ToolSearchName || in.Name == ToolCallName {
			res := errorToolResult(failf(ErrCodeInvalidRequest, "call %s directly instead of through %s", in.Name, ToolCallName))
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
			return res, nil, nil
		}
		reg, ok := catalog.byName[in.Name]
		if !ok {
			res := errorToolResult(failf(ErrCodeCapabilityDenied, "tool %q is not available", in.Name))
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
			return res, nil, nil
		}
		if denyErr := scope.allowsTool(reg); denyErr != nil {
			res := errorToolResult(denyErr)
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
			return res, nil, nil
		}
		if !reg.isEnabled(scope, backend) {
			res := errorToolResult(failf(ErrCodeCapabilityDenied, "tool %q is not available", in.Name))
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
			return res, nil, nil
		}
		rawArgs, err := json.Marshal(in.Arguments)
		if err != nil {
			res := errorToolResult(failf(ErrCodeInvalidRequest, "invalid arguments: %v", err))
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
			return res, nil, nil
		}
		b := &toolkitBuilder{
			backend:   backend,
			scope:     scope,
			uploads:   uploads,
			hooks:     hooks,
			approvals: approvals,
		}
		res, err := reg.call(b, ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: in.Name, Arguments: rawArgs}})
		if err == nil {
			recordToolResult(scope.outputs, ToolCallName, req.Params.Arguments, res)
		}
		return res, nil, err
	})

	for _, t := range catalog.tools {
		tool := t
		server.AddTool(tool.Tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			scope, _ := ctx.Value(callerKey{}).(InvocationScope)
			b := &toolkitBuilder{
				backend:   backend,
				scope:     scope,
				uploads:   uploads,
				hooks:     hooks,
				approvals: approvals,
			}
			return tool.call(b, ctx, req)
		})
	}

	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			scope, hasScope := ctx.Value(callerKey{}).(InvocationScope)
			if method == "tools/call" && hasScope {
				if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq.Params != nil {
					name := callReq.Params.Name
					mode := scope.ExposureMode
					switch name {
					case ToolSearchName:
						if mode != "deferred" && mode != "deferred-proxy" {
							return nil, &jsonrpc.Error{
								Code:    jsonrpc.CodeInvalidParams,
								Message: fmt.Sprintf("unknown tool %q", name),
							}
						}
					case ToolCallName:
						if mode != "deferred-proxy" {
							return nil, &jsonrpc.Error{
								Code:    jsonrpc.CodeInvalidParams,
								Message: fmt.Sprintf("unknown tool %q", name),
							}
						}
					default:
						if reg, ok := catalog.byName[name]; ok {
							if scope.isExternal() {
								if denyErr := scope.allowsTool(reg); denyErr != nil {
									return errorToolResult(denyErr), nil
								}
							}
							if !reg.isEnabled(scope, backend) {
								return nil, &jsonrpc.Error{
									Code:    jsonrpc.CodeInvalidParams,
									Message: fmt.Sprintf("unknown tool %q", name),
								}
							}
						}
					}
				}
			}
			res, err := next(ctx, method, req)
			if err != nil || method != "tools/list" || !hasScope {
				return res, err
			}
			if listRes, ok := res.(*mcp.ListToolsResult); ok {
				mode := scope.ExposureMode
				sessionKey := exposureSessionKey(scope)
				filtered := make([]*mcp.Tool, 0, len(listRes.Tools))
				for _, tool := range listRes.Tools {
					switch tool.Name {
					case ToolSearchName:
						if mode == "deferred" || mode == "deferred-proxy" {
							filtered = append(filtered, tool)
						}
					case ToolCallName:
						if mode == "deferred-proxy" {
							filtered = append(filtered, tool)
						}
					default:
						reg, ok := catalog.byName[tool.Name]
						if !ok {
							continue
						}
						if scope.isExternal() && scope.allowsTool(reg) != nil {
							continue
						}
						if !reg.isEnabled(scope, backend) {
							continue
						}
						if (mode == "deferred" || mode == "deferred-proxy") && !exposure.isListed(sessionKey, tool.Name, mode) {
							continue
						}
						filtered = append(filtered, tool)
					}
				}
				listRes.Tools = filtered
			}
			return res, nil
		}
	})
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
		return domain.ThreadProjection{}, b.threadNotFound(ctx, threadID)
	}
	return proj, nil
}

func (b *toolkitBuilder) threadNotFound(ctx context.Context, requested domain.ThreadID) error {
	suggested := b.suggestedThreadID(ctx, requested)
	if suggested == "" {
		return failf(ErrCodeThreadNotFound, "thread %s was not found", requested)
	}
	return failf(ErrCodeThreadNotFound, "thread %s was not found. Did you mean %s?", requested, suggested)
}

func (b *toolkitBuilder) suggestedThreadID(ctx context.Context, requested domain.ThreadID) domain.ThreadID {
	raw := string(requested)
	var candidate domain.ThreadID
	switch {
	case strings.HasPrefix(raw, "nod_"):
		candidate = b.taskChildThreadID(ctx, domain.NodeID(raw))
	case raw != "" && !strings.HasPrefix(raw, "thr_"):
		candidate = domain.ThreadID("thr_" + raw)
	}
	if candidate == "" {
		return ""
	}
	proj, found, err := b.backend.Engine.Threads.GetThreadProjection(ctx, candidate)
	if err != nil || !found || proj.Thread.DeletedAt != nil {
		return ""
	}
	return candidate
}

func (b *toolkitBuilder) taskChildThreadID(ctx context.Context, task domain.NodeID) domain.ThreadID {
	if b.scope.ThreadID == "" {
		return ""
	}
	parent, found, err := b.backend.Engine.Threads.GetThreadProjection(ctx, b.scope.ThreadID)
	if err != nil || !found {
		return ""
	}
	for _, sub := range parent.Subagents {
		if sub.ID == task && sub.ChildThreadID != nil {
			return *sub.ChildThreadID
		}
	}
	return ""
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
	return id.Link()
}
