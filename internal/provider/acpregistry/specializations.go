package acpregistry

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	CopilotMetaKey         = "github.com/copilot"
	CopilotSessionEvent    = "github.com/copilot/sessionEvent"
	MistralVibeRateLimited = -31001
	MistralVibeRetryingExt = "_session/retrying"

	kimiReadChunkBytes = 65536
	kimiPollAttempts   = 40
	kimiPollInterval   = 50 * time.Millisecond
)

type AgentKind string

const (
	AgentKindGeneric        AgentKind = ""
	AgentKindClaude         AgentKind = "claude-acp"
	AgentKindCopilot        AgentKind = "github-copilot-cli"
	AgentKindDevin          AgentKind = "devin"
	AgentKindFactoryDroid   AgentKind = "factory-droid"
	AgentKindOmp            AgentKind = "omp"
	AgentKindOpenCode       AgentKind = "opencode"
	AgentKindKimi           AgentKind = "kimi-code"
	AgentKindMistralVibe    AgentKind = "mistral-vibe"
	AgentKindGLM            AgentKind = "glm-acp-agent"
	AgentKindAntigravityACP AgentKind = "antigravity-acp"
	AgentKindAntigravityCLI AgentKind = "antigravity-cli"
	AgentKindCommandCode    AgentKind = "command-code"
	AgentKindDeepSeek       AgentKind = "dsh"
	AgentKindHermes         AgentKind = "hermes-agent"
)

type AgentSpecialization struct {
	Kind                         AgentKind
	IsClaude                     bool
	IsCopilot                    bool
	IsDevin                      bool
	IsDroid                      bool
	IsOmp                        bool
	IsOpenCode                   bool
	IsKimi                       bool
	IsMistralVibe                bool
	IsGLM                        bool
	IsAntigravityACP             bool
	IsAntigravityCLI             bool
	IsCommandCode                bool
	IsDeepSeek                   bool
	PreferHTTPMCP                bool
	EnableACPMCP                 bool
	AllowTerminalCapability      bool
	AlwaysSetModel               bool
	AuthenticateEagerly          bool
	ResumeMethod                 string
	CancelBehavior               string
	ReportsPerTurnPromptUsage    bool
	FollowAgentWorkState         bool
	WakeOnDetachedRequest        bool
	ReplyEndsWithUsageUpdate     bool
	DeferMCPTools                string
	EnablePostSettleContinuation bool
	DeferFinalizeForBackground   bool
	ClientCapabilitiesMeta       map[string]any
	DefaultEnv                   map[string]string
}

var (
	antigravityCLIBinRe = regexp.MustCompile(`(?i)^(?:agy|antigravity)(?:\.(?:exe|cmd|bat))?$`)
	ompBinRe            = regexp.MustCompile(`(?i)^omp(?:\.(?:exe|cmd))?$`)
	opencodeBinRe       = regexp.MustCompile(`(?i)^opencode(?:-v2)?(?:\.(?:exe|cmd))?$`)
	copilotBinRe        = regexp.MustCompile(`(?i)^copilot(?:\.(?:exe|cmd))?$`)
	kimiBinRe           = regexp.MustCompile(`(?i)^kimi(?:\.(?:exe|cmd))?$`)
	claudeAcpBinRe      = regexp.MustCompile(`(?i)^claude-agent-acp(?:\.(?:exe|cmd))?$`)
	droidBinRe          = regexp.MustCompile(`(?i)^(?:factory-)?droid(?:\.(?:exe|cmd))?$`)
	glmBinRe            = regexp.MustCompile(`(?i)^glm(?:-acp-agent)?(?:\.(?:exe|cmd))?$`)
	vibeBinRe           = regexp.MustCompile(`(?i)^(?:mistral-)?vibe(?:-acp)?(?:\.(?:exe|cmd))?$`)
	commandCodeBinRe    = regexp.MustCompile(`(?i)^(?:cmdc|command-code|commandcode)(?:\.exe)?$`)
	commandCodeArgRes   = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:^|[\\/])node_modules[\\/]command-code[\\/]`),
		regexp.MustCompile(`(?i)(?:^|[\\/])command-code[\\/]dist[\\/](?:index|cli)\.mjs$`),
	}
	dshBinRe            = regexp.MustCompile(`(?i)^dsh(?:\.cmd|\.exe)?$`)
	droidQuestionIDRe   = regexp.MustCompile(`^question_[1-9]\d*$`)
	droidOptionConstRe  = regexp.MustCompile(`^(?:option_\d+|other)$`)
	qNumberIDRe         = regexp.MustCompile(`^q\d+$`)
	attachedSuffixRe    = regexp.MustCompile(`^\n\nAttached (?:image|file) "(?:\\.|[^"\\\r\n])*": "`)
	kimiNativeSessionRe = regexp.MustCompile(`^[\w-]+$`)
)

func IsUnpackingAgent(agentID string) bool {
	return strings.TrimSpace(agentID) == "antigravity-acp"
}

func IsHermesAgent(initResp *acp.InitializeResponse) bool {
	return initResp != nil && initResp.AgentInfo != nil && initResp.AgentInfo.Name == "hermes-agent"
}

func baseExecutableName(commandPath string) string {
	trimmed := strings.TrimSpace(commandPath)
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func PrefersHTTPMCPTransport(settings Settings) bool {
	norm := NormalizeSettings(settings)
	if norm.Source != SourceLocal {
		return false
	}
	exe := baseExecutableName(norm.CommandPath)
	if commandCodeBinRe.MatchString(exe) {
		return true
	}
	for _, arg := range norm.CommandArgs {
		for _, re := range commandCodeArgRes {
			if re.MatchString(arg) {
				return true
			}
		}
	}
	return false
}

func CopilotClientCapabilitiesMeta() map[string]any {
	return map[string]any{
		CopilotMetaKey: map[string]any{
			"events": []string{
				"subagent.started",
				"subagent.completed",
				"subagent.failed",
				"assistant.message_delta",
				"assistant.reasoning_delta",
				"session.compaction_complete",
				"assistant.turn_start",
				"assistant.idle",
				"tool.execution_start",
			},
		},
	}
}

func DevinClientCapabilitiesMeta() map[string]any {
	return map[string]any{
		"cognition.ai/subagentSupport": true,
		"cognition.ai/messageGrouping": true,
	}
}

func DetectSpecialization(settings Settings) AgentSpecialization {
	norm := NormalizeSettings(settings)
	registryAgentID := ""
	if norm.Source != SourceLocal {
		registryAgentID = norm.AgentID
	}
	localExe := ""
	if norm.Source == SourceLocal {
		localExe = baseExecutableName(norm.CommandPath)
	}

	spec := AgentSpecialization{
		CancelBehavior: acp.CancelBehaviorWaitForPrompt,
	}

	spec.IsDevin = registryAgentID == "devin"
	spec.IsAntigravityACP = registryAgentID == "antigravity-acp"
	spec.IsAntigravityCLI = norm.Source == SourceLocal && antigravityCLIBinRe.MatchString(localExe)
	spec.IsOmp = norm.Source == SourceLocal && ompBinRe.MatchString(localExe)
	spec.IsOpenCode = registryAgentID == "opencode" || registryAgentID == "opencode-v2" ||
		(norm.Source == SourceLocal && opencodeBinRe.MatchString(localExe))
	spec.IsCopilot = registryAgentID == "github-copilot-cli" ||
		(norm.Source == SourceLocal && copilotBinRe.MatchString(localExe))
	spec.IsKimi = registryAgentID == "kimi-code" ||
		(norm.Source == SourceLocal && kimiBinRe.MatchString(localExe))
	spec.IsClaude = registryAgentID == "claude-acp" ||
		(norm.Source == SourceLocal && claudeAcpBinRe.MatchString(localExe))
	spec.IsDroid = registryAgentID == "factory-droid" ||
		(norm.Source == SourceLocal && droidBinRe.MatchString(localExe))
	spec.IsGLM = registryAgentID == "glm-acp-agent" ||
		(norm.Source == SourceLocal && glmBinRe.MatchString(localExe))
	spec.IsMistralVibe = registryAgentID == "mistral-vibe" ||
		(norm.Source == SourceLocal && vibeBinRe.MatchString(localExe))
	spec.IsCommandCode = PrefersHTTPMCPTransport(norm)
	spec.IsDeepSeek = dshBinRe.MatchString(baseExecutableName(norm.CommandPath)) || registryAgentID == "dsh"

	switch {
	case spec.IsClaude:
		spec.Kind = AgentKindClaude
		spec.FollowAgentWorkState = true
		spec.DefaultEnv = map[string]string{
			"CLAUDE_AGENT_ACP_EXPERIMENTAL_V2": "1",
		}
	case spec.IsCopilot:
		spec.Kind = AgentKindCopilot
		spec.ClientCapabilitiesMeta = CopilotClientCapabilitiesMeta()
		spec.PreferHTTPMCP = true
		spec.DeferMCPTools = "true"
		spec.EnablePostSettleContinuation = true
		spec.AlwaysSetModel = true
	case spec.IsDevin:
		spec.Kind = AgentKindDevin
		spec.ClientCapabilitiesMeta = DevinClientCapabilitiesMeta()
		spec.AllowTerminalCapability = true
	case spec.IsDroid:
		spec.Kind = AgentKindFactoryDroid
	case spec.IsOmp:
		spec.Kind = AgentKindOmp
	case spec.IsOpenCode:
		spec.Kind = AgentKindOpenCode
	case spec.IsKimi:
		spec.Kind = AgentKindKimi
	case spec.IsMistralVibe:
		spec.Kind = AgentKindMistralVibe
	case spec.IsGLM:
		spec.Kind = AgentKindGLM
		spec.ReportsPerTurnPromptUsage = true
	case spec.IsAntigravityACP:
		spec.Kind = AgentKindAntigravityACP
	case spec.IsAntigravityCLI:
		spec.Kind = AgentKindAntigravityCLI
		spec.WakeOnDetachedRequest = true
		spec.ReplyEndsWithUsageUpdate = true
		spec.DeferMCPTools = "proxy"
		spec.EnablePostSettleContinuation = true
		spec.DeferFinalizeForBackground = true
	case spec.IsCommandCode:
		spec.Kind = AgentKindCommandCode
		spec.PreferHTTPMCP = true
	case spec.IsDeepSeek:
		spec.Kind = AgentKindDeepSeek
	}

	if spec.IsCommandCode {
		spec.PreferHTTPMCP = true
	}
	return spec
}

func ApplySpecializationEnv(env map[string]string, spec AgentSpecialization) map[string]string {
	if len(spec.DefaultEnv) == 0 {
		return env
	}
	out := cloneStringMap(env)
	for k, v := range spec.DefaultEnv {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out
}

func BuildMCPServers(tools *provider.ToolServer, agentCaps acp.AgentCapabilities, preferHTTP bool, enableACPMCP bool) []acp.MCPServer {
	if tools == nil {
		return []acp.MCPServer{}
	}
	mcpCaps := agentCaps.MCPCapabilities

	if enableACPMCP && mcpCaps != nil && mcpCaps.ACP {
		return []acp.MCPServer{{
			Type: "acp",
			Name: T3MCPServerName,
		}}
	}

	if tools.URL != "" && (preferHTTP || (mcpCaps != nil && mcpCaps.HTTP)) {
		srv := acp.MCPServer{
			Type: "http",
			Name: T3MCPServerName,
			URL:  tools.URL,
		}
		if tools.Token != "" {
			srv.Headers = []acp.HTTPHeader{{
				Name:  "Authorization",
				Value: "Bearer " + tools.Token,
			}}
		}
		return []acp.MCPServer{srv}
	}

	if len(tools.Bridge) == 0 {
		return []acp.MCPServer{}
	}
	return []acp.MCPServer{{
		Name:    T3MCPServerName,
		Command: tools.Bridge[0],
		Args:    append([]string(nil), tools.Bridge[1:]...),
		Env: []acp.EnvVariable{
			{Name: provider.ToolServerURLEnv, Value: tools.URL},
			{Name: provider.ToolServerTokenEnv, Value: tools.Token},
		},
	}}
}

type SubagentUpdate struct {
	NativeTaskID   string
	ChildSessionID string
	Prompt         string
	Title          string
	Model          string
	Status         domain.SubagentStatus
	Result         string
}

type SubagentSessionEvent struct {
	Type            string // "state" | "delegation"
	ChildSessionID  string
	ParentSessionID string
	DelegationID    string
	Prompt          string
	Status          domain.SubagentStatus
	Result          string
}

func asMap(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && m != nil
}

func IsClaudeProvisionalSubagentTool(tool acp.ToolCallState) bool {
	if tool.Name != "Agent" && tool.Name != "Task" {
		return false
	}
	if tool.Status == "failed" || tool.Status == "completed" {
		return false
	}
	in, ok := asMap(tool.RawInput)
	if !ok {
		return true
	}
	_, hasPrompt := in["prompt"].(string)
	return !hasPrompt
}

func ExtractClaudeSubagentUpdate(tool acp.ToolCallState, meta map[string]any) *SubagentUpdate {
	if tool.Name != "Agent" && tool.Name != "Task" {
		return nil
	}
	in, ok := asMap(tool.RawInput)
	if !ok {
		return nil
	}
	prompt, ok := in["prompt"].(string)
	if !ok {
		return nil
	}
	background, _ := in["run_in_background"].(bool)
	if !background {
		if cc, ok := asMap(meta["claudeCode"]); ok {
			if resp, ok := asMap(cc["toolResponse"]); ok {
				if isAsync, ok := resp["isAsync"].(bool); ok && isAsync {
					background = true
				}
			}
		}
	}
	status := domain.SubagentStatusRunning
	if tool.Status == "failed" {
		status = domain.SubagentStatusFailed
	} else if tool.Status == "completed" && !background {
		status = domain.SubagentStatusCompleted
	}
	title, _ := in["description"].(string)
	model, _ := in["model"].(string)
	return &SubagentUpdate{
		NativeTaskID: tool.ToolCallID,
		Prompt:       prompt,
		Title:        title,
		Model:        model,
		Status:       status,
	}
}

func ExtractClaudeSubagentSessionEvent(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) *SubagentSessionEvent {
	if upd == nil {
		return nil
	}
	switch upd.SessionUpdate {
	case "subagent_update":
		var payload struct {
			SessionID string `json:"sessionId"`
			State     struct {
				State      string `json:"state"`
				StopReason string `json:"stopReason"`
				Error      *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"state"`
		}
		if err := json.Unmarshal(notif.Update, &payload); err != nil || payload.SessionID == "" {
			return nil
		}
		unfinishedMsg := unfinishedStopMessage(payload.State.StopReason)
		status := domain.SubagentStatusCompleted
		switch {
		case payload.State.State == "running" || payload.State.State == "requires_action":
			status = domain.SubagentStatusRunning
		case payload.State.StopReason == "error" || unfinishedMsg != "":
			status = domain.SubagentStatusFailed
		case payload.State.StopReason == "cancelled" || payload.State.State == "unknown":
			status = domain.SubagentStatusCancelled
		}
		result := unfinishedMsg
		if payload.State.Error != nil && payload.State.Error.Message != "" {
			result = payload.State.Error.Message
		}
		return &SubagentSessionEvent{
			Type:            "state",
			ChildSessionID:  payload.SessionID,
			ParentSessionID: notif.SessionID,
			Status:          status,
			Result:          result,
		}
	case "session_message":
		var payload struct {
			MessageID       string `json:"messageId"`
			SenderSessionID string `json:"senderSessionId"`
			Content         []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(notif.Update, &payload); err != nil || payload.MessageID == "" {
			return nil
		}
		var parts []string
		for _, b := range payload.Content {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return &SubagentSessionEvent{
			Type:            "delegation",
			ChildSessionID:  notif.SessionID,
			ParentSessionID: payload.SenderSessionID,
			DelegationID:    payload.MessageID,
			Prompt:          strings.Join(parts, "\n"),
		}
	default:
		return nil
	}
}

func unfinishedStopMessage(stopReason string) string {
	switch stopReason {
	case string(acp.StopReasonMaxTokens):
		return "Stopped because the model reached the maximum output tokens."
	case string(acp.StopReasonMaxTurnRequests):
		return "Stopped because the agent reached the maximum turn requests."
	case string(acp.StopReasonRefusal):
		return "The model refused to continue."
	default:
		return ""
	}
}

var copilotLostSessionMarkers = []string{
	"session event delivery failed: session not found: ",
	"session lock unavailable during is_session_generation_current: acquisition timed out",
}

func IsCopilotLostSessionError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *acp.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != acp.ErrCodeInternalError {
		return false
	}
	candidates := []string{rpcErr.Message}
	if len(rpcErr.Data) > 0 {
		var data map[string]any
		if json.Unmarshal(rpcErr.Data, &data) == nil {
			if details, ok := data["details"].(string); ok {
				candidates = append(candidates, details)
			}
		}
	}
	for _, text := range candidates {
		for _, marker := range copilotLostSessionMarkers {
			if strings.Contains(text, marker) {
				return true
			}
		}
	}
	return false
}

func copilotChildSessionID(toolCallID string) string {
	return "copilot-task:" + toolCallID
}

type copilotToolIdentity struct {
	kind   string // "mcp" | "search"
	server string
	tool   string
}

type copilotDeltaAttr struct {
	kind string
	text string
	task string
}

type copilotSessionAttr struct {
	delta              *copilotDeltaAttr
	taskByAgentID      map[string]string
	toolIdentityByCall map[string]copilotToolIdentity
}

type CopilotCallbacks struct {
	OnSubagentFinished func(sessionID, childSessionID string, status domain.SubagentStatus, result string)
	OnSessionCompacted func(sessionID string)
	OnForegroundWork   func(sessionID string, state string)
}

type CopilotRouting struct {
	mu       sync.Mutex
	sessions map[string]*copilotSessionAttr
	cb       CopilotCallbacks
}

func NewCopilotRouting(cb CopilotCallbacks) *CopilotRouting {
	return &CopilotRouting{
		sessions: make(map[string]*copilotSessionAttr),
		cb:       cb,
	}
}

func (r *CopilotRouting) sessionLocked(sessionID string) *copilotSessionAttr {
	cur, ok := r.sessions[sessionID]
	if !ok {
		cur = &copilotSessionAttr{
			taskByAgentID:      make(map[string]string),
			toolIdentityByCall: make(map[string]copilotToolIdentity),
		}
		r.sessions[sessionID] = cur
	}
	return cur
}

func (r *CopilotRouting) releaseLocked(sessionID string, cur *copilotSessionAttr) {
	if cur.delta == nil && len(cur.taskByAgentID) == 0 && len(cur.toolIdentityByCall) == 0 {
		delete(r.sessions, sessionID)
	}
}

func (r *CopilotRouting) HandleExtNotification(method string, params json.RawMessage) bool {
	if method != CopilotSessionEvent {
		return false
	}
	var event struct {
		SessionID string         `json:"sessionId"`
		Type      string         `json:"type"`
		AgentID   string         `json:"agentId"`
		Data      map[string]any `json:"data"`
	}
	if err := json.Unmarshal(params, &event); err != nil {
		return true
	}
	data := event.Data
	if data == nil {
		data = map[string]any{}
	}

	switch event.Type {
	case "assistant.message_delta", "assistant.reasoning_delta":
		deltaContent, ok := data["deltaContent"].(string)
		if !ok {
			return true
		}
		r.mu.Lock()
		cur := r.sessionLocked(event.SessionID)
		task, _ := data["parentToolCallId"].(string)
		if task == "" && event.AgentID != "" {
			task = cur.taskByAgentID[event.AgentID]
		}
		cur.delta = &copilotDeltaAttr{kind: event.Type, text: deltaContent, task: task}
		r.mu.Unlock()

	case "subagent.started":
		if toolCallID, ok := data["toolCallId"].(string); ok && event.AgentID != "" {
			r.mu.Lock()
			r.sessionLocked(event.SessionID).taskByAgentID[event.AgentID] = toolCallID
			r.mu.Unlock()
		}

	case "tool.execution_start":
		if toolCallID, ok := data["toolCallId"].(string); ok {
			if id, has := extractCopilotToolIdentity(data); has {
				r.mu.Lock()
				r.sessionLocked(event.SessionID).toolIdentityByCall[toolCallID] = id
				r.mu.Unlock()
			}
		}

	case "subagent.completed", "subagent.failed":
		r.mu.Lock()
		if cur, ok := r.sessions[event.SessionID]; ok && event.AgentID != "" {
			delete(cur.taskByAgentID, event.AgentID)
			r.releaseLocked(event.SessionID, cur)
		}
		r.mu.Unlock()
		if toolCallID, ok := data["toolCallId"].(string); ok && r.cb.OnSubagentFinished != nil {
			status := domain.SubagentStatusCompleted
			if event.Type == "subagent.failed" {
				status = domain.SubagentStatusFailed
			}
			result, _ := data["error"].(string)
			r.cb.OnSubagentFinished(event.SessionID, copilotChildSessionID(toolCallID), status, result)
		}

	case "session.compaction_complete":
		success, _ := data["success"].(bool)
		outcome, hasOutcome := data["outcome"].(string)
		if event.AgentID == "" && success && (!hasOutcome || outcome == "applied") {
			if r.cb.OnSessionCompacted != nil {
				r.cb.OnSessionCompacted(event.SessionID)
			}
		}

	case "assistant.turn_start", "assistant.idle":
		aborted, _ := data["aborted"].(bool)
		if event.AgentID == "" && !aborted && r.cb.OnForegroundWork != nil {
			state := "running"
			if event.Type == "assistant.idle" {
				state = "idle"
			}
			r.cb.OnForegroundWork(event.SessionID, state)
		}
	}
	return true
}

func extractCopilotToolIdentity(data map[string]any) (copilotToolIdentity, bool) {
	server := strings.TrimSpace(stringField(data, "mcpServerName"))
	tool := strings.TrimSpace(stringField(data, "mcpToolName"))
	if server != "" && tool != "" {
		return copilotToolIdentity{kind: "mcp", server: server, tool: tool}, true
	}
	switch stringField(data, "toolName") {
	case "glob", "grep", "rg":
		return copilotToolIdentity{kind: "search"}, true
	}
	return copilotToolIdentity{}, false
}

func (r *CopilotRouting) TransformSessionUpdate(
	notif acp.SessionNotification,
	upd *acp.SessionUpdateEnvelope,
) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
	if upd == nil {
		return notif, nil
	}
	r.mu.Lock()
	cur, ok := r.sessions[notif.SessionID]
	if !ok {
		r.mu.Unlock()
		return notif, upd
	}

	var task string
	outUpd := *upd
	switch upd.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		delta := cur.delta
		cur.delta = nil
		r.releaseLocked(notif.SessionID, cur)
		expectedKind := "assistant.message_delta"
		if upd.SessionUpdate == "agent_thought_chunk" {
			expectedKind = "assistant.reasoning_delta"
		}
		if delta != nil && delta.kind == expectedKind && upd.Content != nil && upd.Content.Type == "text" && upd.Content.Text == delta.text {
			task = delta.task
		}

	case "tool_call", "tool_call_update":
		if cpMeta, ok := asMap(upd.Meta[CopilotMetaKey]); ok {
			if agentID, ok := cpMeta["agentId"].(string); ok {
				task = cur.taskByAgentID[agentID]
			}
		}
		if id, has := cur.toolIdentityByCall[upd.ToolCallID]; has {
			if upd.Status != nil && (*upd.Status == "completed" || *upd.Status == "failed") {
				delete(cur.toolIdentityByCall, upd.ToolCallID)
				r.releaseLocked(notif.SessionID, cur)
			}
			if id.kind == "search" {
				searchKind := "search"
				outUpd.Kind = &searchKind
			} else {
				metaCopy := make(map[string]any, len(upd.Meta)+2)
				for k, v := range upd.Meta {
					metaCopy[k] = v
				}
				metaCopy["serverId"] = id.server
				metaCopy["toolName"] = id.tool
				outUpd.Meta = metaCopy
			}
		}
	}
	r.mu.Unlock()

	outNotif := notif
	if task != "" {
		outNotif.SessionID = copilotChildSessionID(task)
	}
	return outNotif, &outUpd
}

func ExtractCopilotSubagentUpdate(tool acp.ToolCallState) *SubagentUpdate {
	in, ok := asMap(tool.RawInput)
	if !ok {
		return nil
	}
	if _, ok := in["agent_type"].(string); !ok {
		return nil
	}
	prompt, ok := in["prompt"].(string)
	if !ok {
		return nil
	}
	background := stringField(in, "mode") == "background"
	status := domain.SubagentStatusRunning
	if tool.Status == "failed" {
		status = domain.SubagentStatusFailed
	} else if tool.Status == "completed" && !background {
		status = domain.SubagentStatusCompleted
	}
	result := ""
	if status != domain.SubagentStatusRunning {
		if outMap, ok := asMap(tool.RawOutput); ok {
			result = stringField(outMap, "content")
		}
	}
	return &SubagentUpdate{
		NativeTaskID:   tool.ToolCallID,
		ChildSessionID: copilotChildSessionID(tool.ToolCallID),
		Prompt:         prompt,
		Title:          stringField(in, "description"),
		Model:          stringField(in, "model"),
		Status:         status,
		Result:         result,
	}
}

func NormalizeDevinSessionUpdate(
	notif acp.SessionNotification,
	upd *acp.SessionUpdateEnvelope,
) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
	if upd == nil {
		return notif, nil
	}
	outNotif := notif
	outUpd := *upd
	if ctxMeta, ok := asMap(upd.Meta["cognition.ai/subagent_context"]); ok {
		if parentAgentID, ok := ctxMeta["parentAgentId"].(string); ok && parentAgentID != "" && parentAgentID != "root" {
			outNotif.SessionID = parentAgentID
		}
	}
	if upd.SessionUpdate == "agent_message_chunk" || upd.SessionUpdate == "agent_thought_chunk" {
		if msgID, ok := upd.Meta["cognition.ai/streamingMessageId"].(string); ok && msgID != "" {
			outUpd.MessageID = msgID
		}
	}
	return outNotif, &outUpd
}

func NormalizeDevinToolCall(state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) *acp.ToolCallState {
	if state == nil || upd == nil {
		return state
	}
	name, _ := upd.Meta["cognition.ai/inferenceToolName"].(string)
	if name != "" && (state.Title == "" || state.Title == "Tool") {
		cp := *state
		cp.Title = name
		return &cp
	}
	return state
}

func ExtractDevinSubagentUpdate(meta map[string]any) *SubagentUpdate {
	if len(meta) == 0 {
		return nil
	}
	completed, hasCompleted := asMap(meta["cognition.ai/subagent_completed"])
	started, _ := asMap(meta["cognition.ai/subagent_started"])
	data := completed
	if data == nil {
		data = started
	}
	if data == nil {
		return nil
	}
	agentID, ok := data["agentId"].(string)
	if !ok || agentID == "" {
		return nil
	}
	status := domain.SubagentStatusRunning
	if hasCompleted {
		if success, ok := completed["success"].(bool); ok && !success {
			status = domain.SubagentStatusFailed
		} else {
			status = domain.SubagentStatusCompleted
		}
	}
	return &SubagentUpdate{
		NativeTaskID:   agentID,
		ChildSessionID: agentID,
		Prompt:         stringField(started, "task"),
		Title:          stringField(started, "title"),
		Model:          stringField(started, "model"),
		Status:         status,
		Result:         stringField(completed, "summary"),
	}
}

func DevinAnswerablePermissionOptions(req acp.RequestPermissionRequest) []acp.PermissionOption {
	out := make([]acp.PermissionOption, 0, len(req.Options))
	for _, opt := range req.Options {
		if strings.TrimSpace(opt.OptionID) == "plan_bypass" {
			continue
		}
		out = append(out, opt)
	}
	return out
}

func ExtractDroidElicitationForm(req acp.CreateElicitationRequest) *acp.ElicitationQuestionForm {
	if req.Mode != "form" {
		return nil
	}
	schema, ok := asMap(req.RequestedSchema)
	if !ok {
		return nil
	}
	props, ok := asMap(schema["properties"])
	if !ok {
		return nil
	}
	reqRaw, ok := schema["required"].([]any)
	if !ok {
		return nil
	}
	requiredSet := make(map[string]struct{}, len(reqRaw))
	for _, item := range reqRaw {
		s, ok := item.(string)
		if !ok {
			return nil
		}
		requiredSet[s] = struct{}{}
	}

	keys := sortedMapKeys(props)
	var questions []domain.UserInputQuestion
	for _, id := range keys {
		if !droidQuestionIDRe.MatchString(id) {
			continue
		}
		field, ok := asMap(props[id])
		if !ok {
			return nil
		}
		companion, ok := asMap(props[id+"_other"])
		if !ok || stringField(companion, "type") != "string" {
			return nil
		}
		if stringField(field, "type") != "string" {
			return nil
		}
		title := strings.TrimSpace(stringField(field, "title"))
		desc := strings.TrimSpace(stringField(field, "description"))
		if title == "" || desc == "" {
			return nil
		}
		oneOf, ok := field["oneOf"].([]any)
		if !ok {
			return nil
		}
		hasOther := false
		var options []domain.UserInputQuestionOption
		for _, entry := range oneOf {
			optObj, ok := asMap(entry)
			if !ok {
				return nil
			}
			constVal, ok := optObj["const"].(string)
			if !ok || !droidOptionConstRe.MatchString(constVal) {
				return nil
			}
			optTitle := strings.TrimSpace(stringField(optObj, "title"))
			if optTitle == "" {
				return nil
			}
			if constVal == "other" {
				hasOther = true
				continue
			}
			options = append(options, domain.UserInputQuestionOption{
				Label:       optTitle,
				Description: optTitle,
				Value:       constVal,
			})
		}
		if len(options) == 0 || !hasOther {
			return nil
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                id,
			Header:            title,
			Question:          desc,
			Options:           options,
			AllowCustomAnswer: true,
		})
	}

	if len(questions) == 0 || len(props) != len(questions)*2 || len(requiredSet) != len(questions) {
		return nil
	}
	for _, q := range questions {
		if _, ok := requiredSet[q.ID]; !ok {
			return nil
		}
	}

	return &acp.ElicitationQuestionForm{
		Questions: questions,
		Respond: func(answers domain.UserInputAnswers) acp.CreateElicitationResponse {
			content := make(map[string]any, len(questions)*2)
			for _, q := range questions {
				rawAns, exists := answers[q.ID]
				ans, ok := rawAns.(string)
				if !exists || !ok || strings.TrimSpace(ans) == "" {
					return acp.CreateElicitationResponse{Action: "cancel"}
				}
				if hasChoiceValue(q.Options, ans) {
					content[q.ID] = ans
					continue
				}
				text := ans
				if prefix, suffix, hasAttach := splitAttachmentSuffix(ans); hasAttach {
					if opt, matched := findChoiceOption(q.Options, prefix); matched {
						text = opt.Label + suffix
					}
				}
				content[q.ID] = "other"
				content[q.ID+"_other"] = text
			}
			return acp.CreateElicitationResponse{Action: "accept", Content: content}
		},
	}
}

func ExtractOmpElicitationForm(req acp.CreateElicitationRequest) *acp.ElicitationQuestionForm {
	if req.Mode != "form" {
		return nil
	}
	schema, ok := asMap(req.RequestedSchema)
	if !ok {
		return nil
	}
	props, ok := asMap(schema["properties"])
	if !ok {
		return nil
	}

	keys := sortedMapKeys(props)
	var questions []domain.UserInputQuestion
	for _, id := range keys {
		if !qNumberIDRe.MatchString(id) {
			continue
		}
		field, ok := asMap(props[id])
		if !ok || stringField(field, "type") != "string" {
			return nil
		}
		companion, ok := asMap(props[id+"__other"])
		if !ok || stringField(companion, "type") != "string" || stringField(companion, "title") != "Other (type your own)" {
			return nil
		}
		title := strings.TrimSpace(stringField(field, "title"))
		if title == "" {
			return nil
		}
		oneOf, ok := field["oneOf"].([]any)
		if !ok || len(oneOf) == 0 {
			return nil
		}
		options := make([]domain.UserInputQuestionOption, 0, len(oneOf))
		for _, entry := range oneOf {
			optObj, ok := asMap(entry)
			if !ok {
				return nil
			}
			constVal := strings.TrimSpace(stringField(optObj, "const"))
			optTitle := strings.TrimSpace(stringField(optObj, "title"))
			if constVal == "" || optTitle == "" {
				return nil
			}
			optDesc := strings.TrimSpace(stringField(optObj, "description"))
			if optDesc == "" {
				optDesc = optTitle
			}
			options = append(options, domain.UserInputQuestionOption{
				Label:       optTitle,
				Description: optDesc,
				Value:       constVal,
			})
		}
		header := strings.TrimSpace(stringField(field, "description"))
		if header == "" {
			header = "Question " + itoa(len(questions)+1)
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                id,
			Header:            header,
			Question:          title,
			Options:           options,
			AllowCustomAnswer: true,
		})
	}

	if len(questions) == 0 || len(props) != len(questions)*2 {
		return nil
	}
	return &acp.ElicitationQuestionForm{
		Questions: questions,
		Respond: func(answers domain.UserInputAnswers) acp.CreateElicitationResponse {
			content := make(map[string]any, len(questions))
			for _, q := range questions {
				rawAns, exists := answers[q.ID]
				if !exists {
					continue
				}
				ans, ok := rawAns.(string)
				if !ok || strings.TrimSpace(ans) == "" {
					return acp.CreateElicitationResponse{Action: "cancel"}
				}
				if hasChoiceValue(q.Options, ans) {
					content[q.ID] = ans
				} else {
					content[q.ID+"__other"] = ans
				}
			}
			return acp.CreateElicitationResponse{Action: "accept", Content: content}
		},
	}
}

func ExtractOpenCodeElicitationForm(req acp.CreateElicitationRequest) *acp.ElicitationQuestionForm {
	if req.Mode != "form" {
		return nil
	}
	schema, ok := asMap(req.RequestedSchema)
	if !ok {
		return nil
	}
	props, ok := asMap(schema["properties"])
	if !ok {
		return nil
	}

	const companionSuffix = "_custom"
	keys := sortedMapKeys(props)
	var questions []domain.UserInputQuestion
	withCompanion := make(map[string]struct{})
	choiceCount := 0

	for _, id := range keys {
		if !qNumberIDRe.MatchString(id) {
			if !strings.HasSuffix(id, companionSuffix) {
				return nil
			}
			owner := strings.TrimSuffix(id, companionSuffix)
			if !qNumberIDRe.MatchString(owner) {
				return nil
			}
			if _, exists := props[owner]; !exists {
				return nil
			}
			continue
		}
		companionRaw, hasCompanion := props[id+companionSuffix]
		if hasCompanion {
			companion, ok := asMap(companionRaw)
			if !ok || stringField(companion, "type") != "string" {
				return nil
			}
			compDesc := stringField(companion, "description")
			if compDesc != "Type your own answer" && compDesc != "Add your own answer" {
				return nil
			}
		}
		field, ok := asMap(props[id])
		if !ok || stringField(field, "type") != "string" {
			return nil
		}
		title := strings.TrimSpace(stringField(field, "title"))
		if title == "" {
			return nil
		}

		var options []domain.UserInputQuestionOption
		if oneOfRaw, hasOneOf := field["oneOf"]; hasOneOf {
			oneOf, ok := oneOfRaw.([]any)
			if !ok {
				return nil
			}
			for _, entry := range oneOf {
				optObj, ok := asMap(entry)
				if !ok {
					return nil
				}
				constVal, ok := optObj["const"].(string)
				if !ok {
					return nil
				}
				optTitle := strings.TrimSpace(stringField(optObj, "title"))
				if optTitle == "" {
					return nil
				}
				optDesc := strings.TrimSpace(stringField(optObj, "description"))
				if optDesc == "" {
					optDesc = optTitle
				}
				options = append(options, domain.UserInputQuestionOption{
					Label:       optTitle,
					Description: optDesc,
					Value:       constVal,
				})
			}
		} else {
			if _, hasEnum := field["enum"]; hasEnum {
				return nil
			}
			if _, hasAnyOf := field["anyOf"]; hasAnyOf {
				return nil
			}
			if _, hasItems := field["items"]; hasItems {
				return nil
			}
		}

		if len(options) > 0 {
			choiceCount++
		}
		if hasCompanion {
			withCompanion[id] = struct{}{}
		}
		questionText := strings.TrimSpace(stringField(field, "description"))
		if questionText == "" {
			questionText = title
		}
		questions = append(questions, domain.UserInputQuestion{
			ID:                id,
			Header:            title,
			Question:          questionText,
			Options:           options,
			AllowCustomAnswer: hasCompanion || len(options) == 0,
		})
	}

	if choiceCount == 0 {
		return nil
	}

	return &acp.ElicitationQuestionForm{
		Questions: questions,
		Respond: func(answers domain.UserInputAnswers) acp.CreateElicitationResponse {
			content := make(map[string]any, len(questions)*2)
			for _, q := range questions {
				rawAns, exists := answers[q.ID]
				if !exists {
					continue
				}
				ans, ok := rawAns.(string)
				if !ok {
					return acp.CreateElicitationResponse{Action: "cancel"}
				}
				if hasChoiceValue(q.Options, ans) {
					content[q.ID] = ans
					continue
				}
				if strings.TrimSpace(ans) == "" {
					return acp.CreateElicitationResponse{Action: "cancel"}
				}
				_, hasComp := withCompanion[q.ID]
				if hasComp {
					if prefix, suffix, hasAttach := splitAttachmentSuffix(ans); hasAttach {
						if opt, matched := findChoiceOption(q.Options, prefix); matched {
							content[q.ID] = prefix
							content[q.ID+companionSuffix] = opt.Label + suffix
							continue
						}
					}
					content[q.ID+companionSuffix] = ans
				} else if len(q.Options) == 0 {
					content[q.ID] = ans
				} else {
					return acp.CreateElicitationResponse{Action: "cancel"}
				}
			}
			return acp.CreateElicitationResponse{Action: "accept", Content: content}
		},
	}
}

type KimiTurnEnded struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"`
	Reason  string `json:"reason"`
	Error   *struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable *bool  `json:"retryable"`
	} `json:"error,omitempty"`
}

type KimiPromptWatcher struct {
	sessionsDir  string
	pollAttempts int
	pollInterval time.Duration
}

func NewKimiPromptWatcher(configuredHome string) *KimiPromptWatcher {
	base := strings.TrimSpace(configuredHome)
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, ".kimi-code")
		}
	}
	return &KimiPromptWatcher{
		sessionsDir:  filepath.Join(base, "sessions"),
		pollAttempts: kimiPollAttempts,
		pollInterval: kimiPollInterval,
	}
}

type KimiTurnCheck struct {
	watcher     *KimiPromptWatcher
	sessionID   string
	wirePath    string
	startOffset int64
}

func (w *KimiPromptWatcher) BeginTurn(sessionID string) *KimiTurnCheck {
	check := &KimiTurnCheck{watcher: w, sessionID: sessionID}
	if !kimiNativeSessionRe.MatchString(sessionID) {
		return check
	}
	if wire := w.findWireFile(sessionID); wire != "" {
		check.wirePath = wire
		if info, err := os.Stat(wire); err == nil {
			check.startOffset = info.Size()
		}
	}
	return check
}

func (w *KimiPromptWatcher) findWireFile(sessionID string) string {
	entries, err := os.ReadDir(w.sessionsDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		candidate := filepath.Join(w.sessionsDir, entry.Name(), sessionID, "agents", "main", "wire.jsonl")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func (c *KimiTurnCheck) Check(ctx context.Context, stopReason acp.StopReason) *domain.ProviderFailure {
	if c == nil || c.watcher == nil || stopReason != acp.StopReasonEndTurn || !kimiNativeSessionRe.MatchString(c.sessionID) {
		return nil
	}
	wire := c.wirePath
	if wire == "" {
		wire = c.watcher.findWireFile(c.sessionID)
		if wire == "" {
			return nil
		}
	}

	offset := c.startOffset
	attempts := c.watcher.pollAttempts
	if attempts <= 0 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		if ended, nextOffset, found := readKimiTurnEnded(wire, offset); found {
			return kimiTurnFailure(ended)
		} else {
			offset = nextOffset
		}
		if i+1 == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(c.watcher.pollInterval):
		}
	}
	return nil
}

func readKimiTurnEnded(wirePath string, startOffset int64) (KimiTurnEnded, int64, bool) {
	f, err := os.Open(wirePath)
	if err != nil {
		return KimiTurnEnded{}, startOffset, false
	}
	defer f.Close()

	if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
		return KimiTurnEnded{}, startOffset, false
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return KimiTurnEnded{}, startOffset, false
	}
	complete := bytesLastIndexByte(data, '\n') + 1
	if complete <= 0 {
		return KimiTurnEnded{}, startOffset, false
	}
	nextOffset := startOffset + int64(complete)
	var latest *KimiTurnEnded
	scanner := bufio.NewScanner(strings.NewReader(string(data[:complete])))
	buf := make([]byte, 0, kimiReadChunkBytes)
	scanner.Buffer(buf, 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, `"turn.ended"`) {
			continue
		}
		var rec KimiTurnEnded
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Type == "turn.ended" && rec.AgentID == "main" {
			cp := rec
			latest = &cp
		}
	}
	if latest == nil {
		return KimiTurnEnded{}, nextOffset, false
	}
	return *latest, nextOffset, true
}

func kimiTurnFailure(ended KimiTurnEnded) *domain.ProviderFailure {
	if ended.Reason != "failed" {
		return nil
	}
	msg := "Kimi stopped this turn because of an error."
	code := ""
	var retryable *bool
	if ended.Error != nil {
		if ended.Error.Message != "" {
			msg = ended.Error.Message
		}
		code = ended.Error.Code
		retryable = ended.Error.Retryable
	}
	class := domain.FailureClassProviderError
	switch code {
	case "provider.rate_limit":
		class = domain.FailureClassUsageLimit
	case "provider.connection_error":
		class = domain.FailureClassTransportError
	}
	return &domain.ProviderFailure{
		Class:     class,
		Message:   msg,
		Code:      code,
		Retryable: retryable,
	}
}

type MistralVibeRetryingNotice struct {
	SessionID string `json:"sessionId"`
	Category  string `json:"category"`
	Detail    string `json:"detail"`
}

func ParseMistralVibeRetryingNotification(params json.RawMessage) (MistralVibeRetryingNotice, *domain.ProviderFailure, bool) {
	var notice MistralVibeRetryingNotice
	if err := json.Unmarshal(params, &notice); err != nil {
		return MistralVibeRetryingNotice{}, nil, false
	}
	switch notice.Category {
	case "rate_limited", "server_error", "timed_out", "connection", "unknown":
	default:
		return MistralVibeRetryingNotice{}, nil, false
	}
	class := domain.FailureClassTransportError
	switch notice.Category {
	case "rate_limited":
		class = domain.FailureClassUsageLimit
	case "unknown":
		class = domain.FailureClassProviderError
	}
	retryable := true
	return notice, &domain.ProviderFailure{
		Class:     class,
		Message:   notice.Detail,
		Retryable: &retryable,
	}, true
}

func ClassifyPromptFailure(agentID string, err error, beforePrompt bool) *provider.AdapterError {
	if err == nil {
		return nil
	}
	var ae *provider.AdapterError
	if errors.As(err, &ae) {
		return ae
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		class := domain.FailureClassProviderError
		if agentID == "mistral-vibe" && rpcErr.Code == MistralVibeRateLimited {
			class = domain.FailureClassUsageLimit
		} else if rpcErr.Code == acp.ErrCodeAuthRequired {
			class = domain.FailureClassPermissionError
		}
		return &provider.AdapterError{
			Driver:              domain.DriverACPRegistry,
			Code:                itoa(rpcErr.Code),
			Class:               class,
			Message:             rpcErr.Message,
			RefusedBeforePrompt: beforePrompt,
			Err:                 err,
		}
	}
	return nil
}

func IsolateDeepSeekProbeHistory(commandPath string, spawn acp.ProcessSpec) (acp.ProcessSpec, func(), error) {
	noop := func() {}
	exe := baseExecutableName(commandPath)
	if exe == "" {
		exe = baseExecutableName(spawn.Command)
	}
	if !dshBinRe.MatchString(exe) {
		return spawn, noop, nil
	}

	sepIdx := -1
	for i, arg := range spawn.Args {
		if arg == "--" {
			sepIdx = i
			break
		}
	}
	launcherArgs := spawn.Args
	var tailArgs []string
	if sepIdx >= 0 {
		launcherArgs = spawn.Args[:sepIdx]
		tailArgs = spawn.Args[sepIdx:]
	}

	usesACPProfile := len(launcherArgs) > 0 && launcherArgs[0] == "acp"
	if !usesACPProfile {
		for i, arg := range launcherArgs {
			if arg == "--profile=acp" || (arg == "--profile" && i+1 < len(launcherArgs) && launcherArgs[i+1] == "acp") {
				usesACPProfile = true
				break
			}
		}
	}
	if !usesACPProfile {
		return spawn, noop, nil
	}

	tmpDir, err := os.MkdirTemp("", "t3-dsh-acp-probe-")
	if err != nil {
		return spawn, noop, &RegistryError{
			Reason:  ErrReasonProbeFailed,
			Message: "Could not prepare temporary history for the DeepSeek Harness probe.",
			Cause:   err,
		}
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	patchPath := filepath.Join(tmpDir, "probe.json")
	patchPayload := []map[string]any{
		{
			"id":     "session-persistence-jsonl",
			"config": map[string]any{"root": filepath.Join(tmpDir, "sessions")},
		},
		{
			"id":       "session-projection-cache",
			"disabled": true,
		},
	}
	patchBytes, err := json.Marshal(patchPayload)
	if err != nil {
		cleanup()
		return spawn, noop, &RegistryError{
			Reason:  ErrReasonProbeFailed,
			Message: "Could not prepare temporary history for the DeepSeek Harness probe.",
			Cause:   err,
		}
	}
	if err := os.WriteFile(patchPath, patchBytes, 0o600); err != nil {
		cleanup()
		return spawn, noop, &RegistryError{
			Reason:  ErrReasonProbeFailed,
			Message: "Could not prepare temporary history for the DeepSeek Harness probe.",
			Cause:   err,
		}
	}

	newArgs := make([]string, 0, len(spawn.Args)+2)
	newArgs = append(newArgs, launcherArgs...)
	newArgs = append(newArgs, "--patch", patchPath)
	newArgs = append(newArgs, tailArgs...)

	updated := spawn
	updated.Args = newArgs
	return updated, cleanup, nil
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func hasChoiceValue(options []domain.UserInputQuestionOption, val string) bool {
	_, ok := findChoiceOption(options, val)
	return ok
}

func findChoiceOption(options []domain.UserInputQuestionOption, val string) (domain.UserInputQuestionOption, bool) {
	for _, opt := range options {
		if opt.Value == val {
			return opt, true
		}
	}
	return domain.UserInputQuestionOption{}, false
}

func splitAttachmentSuffix(value string) (string, string, bool) {
	idx := strings.Index(value, "\n\n")
	if idx < 0 {
		return "", "", false
	}
	suffix := value[idx:]
	if !attachedSuffixRe.MatchString(suffix) {
		return "", "", false
	}
	return value[:idx], suffix, true
}

func bytesLastIndexByte(b []byte, c byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
