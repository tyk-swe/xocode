package codex

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type LaunchOptions struct {
	Binary    string
	Args      []string
	ExtraArgs []string
	CWD       string
	Env       []string
	ExactEnv  bool
}

type RPCID struct {
	Raw json.RawMessage
}

func IntRPCID(n int64) RPCID {
	return RPCID{Raw: json.RawMessage(strconv.FormatInt(n, 10))}
}

func (id RPCID) IsValid() bool {
	trimmed := strings.TrimSpace(string(id.Raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		return json.Unmarshal(id.Raw, &s) == nil
	}
	var n float64
	return json.Unmarshal(id.Raw, &n) == nil
}

func (id RPCID) Key() string {
	trimmed := strings.TrimSpace(string(id.Raw))
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(id.Raw, &s); err == nil {
			return s
		}
	}
	return trimmed
}

func (id RPCID) MarshalJSON() ([]byte, error) {
	if len(id.Raw) == 0 {
		return []byte("null"), nil
	}
	return id.Raw, nil
}

func (id *RPCID) UnmarshalJSON(data []byte) error {
	id.Raw = append([]byte(nil), data...)
	return nil
}

type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) rejectsMethod(method string) bool {
	return e.Code == -32601 || e.Code == -32600 && strings.Contains(e.Message, "unknown variant `"+method+"`")
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex json-rpc error (%d): %s", e.Code, e.Message)
}

type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      *RPCID          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (m *RPCMessage) IsRequest() bool {
	return m != nil && m.Method != "" && m.ID != nil && m.ID.IsValid()
}

func (m *RPCMessage) IsNotification() bool {
	return m != nil && m.Method != "" && (m.ID == nil || !m.ID.IsValid())
}

func (m *RPCMessage) IsResponse() bool {
	return m != nil && m.Method == "" && m.ID != nil && m.ID.IsValid()
}

type OutgoingRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      RPCID  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type OutgoingNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type OutgoingResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      RPCID     `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *RPCError `json:"error,omitempty"`
}

type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type InitializeCapabilities struct {
	ExperimentalAPI           bool     `json:"experimentalApi,omitempty"`
	OptOutNotificationMethods []string `json:"optOutNotificationMethods,omitempty"`
}

type InitializeParams struct {
	ClientInfo   ClientInfo              `json:"clientInfo"`
	Capabilities *InitializeCapabilities `json:"capabilities,omitempty"`
}

type InitializeResult struct {
	CodexHome      string `json:"codexHome,omitempty"`
	PlatformFamily string `json:"platformFamily,omitempty"`
	PlatformOS     string `json:"platformOs,omitempty"`
	UserAgent      string `json:"userAgent,omitempty"`
}

type ModelListParams struct {
	IncludeHidden bool    `json:"includeHidden"`
	Cursor        *string `json:"cursor,omitempty"`
	Limit         int     `json:"limit,omitempty"`
}

type ModelReasoningEffortOption struct {
	ReasoningEffort string `json:"reasoningEffort"`
	Description     string `json:"description,omitempty"`
}

type ModelServiceTierOption struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ModelListItem struct {
	ID                        string                       `json:"id"`
	Model                     string                       `json:"model"`
	DisplayName               string                       `json:"displayName,omitempty"`
	Description               string                       `json:"description,omitempty"`
	Hidden                    bool                         `json:"hidden,omitempty"`
	IsDefault                 bool                         `json:"isDefault,omitempty"`
	DefaultReasoningEffort    string                       `json:"defaultReasoningEffort,omitempty"`
	SupportedReasoningEfforts []ModelReasoningEffortOption `json:"supportedReasoningEfforts,omitempty"`
	DefaultServiceTier        string                       `json:"defaultServiceTier,omitempty"`
	ServiceTiers              []ModelServiceTierOption     `json:"serviceTiers,omitempty"`
	AdditionalSpeedTiers      []string                     `json:"additionalSpeedTiers,omitempty"`
}

type ModelListResult struct {
	Data       []ModelListItem `json:"data"`
	NextCursor *string         `json:"nextCursor,omitempty"`
}

type ThreadStartParams struct {
	Model                 string         `json:"model,omitempty"`
	CWD                   string         `json:"cwd,omitempty"`
	ApprovalPolicy        any            `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer     string         `json:"approvalsReviewer,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	ServiceTier           string         `json:"serviceTier,omitempty"`
	BaseInstructions      string         `json:"baseInstructions,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	Ephemeral             *bool          `json:"ephemeral,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
}

type ThreadTurnSnapshot struct {
	ID    string       `json:"id"`
	Items []ThreadItem `json:"items,omitempty"`
}

type ThreadInfo struct {
	ID        string               `json:"id"`
	CWD       string               `json:"cwd,omitempty"`
	Model     string               `json:"model,omitempty"`
	CreatedAt int64                `json:"createdAt,omitempty"`
	UpdatedAt int64                `json:"updatedAt,omitempty"`
	Turns     []ThreadTurnSnapshot `json:"turns,omitempty"`
}

type ThreadStartResult struct {
	Thread          ThreadInfo `json:"thread"`
	Model           string     `json:"model,omitempty"`
	ServiceTier     string     `json:"serviceTier,omitempty"`
	ReasoningEffort string     `json:"reasoningEffort,omitempty"`
}

type ThreadResumeResult = ThreadStartResult
type ThreadForkResult = ThreadStartResult

type ThreadResumeParams struct {
	ThreadID          string         `json:"threadId"`
	Model             string         `json:"model,omitempty"`
	CWD               string         `json:"cwd,omitempty"`
	ApprovalPolicy    any            `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer string         `json:"approvalsReviewer,omitempty"`
	Sandbox           string         `json:"sandbox,omitempty"`
	ServiceTier       string         `json:"serviceTier,omitempty"`
	ExcludeTurns      *bool          `json:"excludeTurns,omitempty"`
	Config            map[string]any `json:"config,omitempty"`
}

type ThreadForkParams struct {
	ThreadID          string         `json:"threadId"`
	LastTurnID        string         `json:"lastTurnId,omitempty"`
	ExcludeTurns      *bool          `json:"excludeTurns,omitempty"`
	Model             string         `json:"model,omitempty"`
	CWD               string         `json:"cwd,omitempty"`
	ApprovalPolicy    any            `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer string         `json:"approvalsReviewer,omitempty"`
	Sandbox           string         `json:"sandbox,omitempty"`
	ServiceTier       string         `json:"serviceTier,omitempty"`
	Config            map[string]any `json:"config,omitempty"`
}

type ThreadRollbackParams struct {
	ThreadID string `json:"threadId"`
	NumTurns int    `json:"numTurns"`
}

type ThreadRevertParams struct {
	ThreadID     string `json:"threadId"`
	BeforeTurnID string `json:"beforeTurnId"`
}

type ThreadTurnsListParams struct {
	ThreadID      string  `json:"threadId"`
	Cursor        *string `json:"cursor,omitempty"`
	Limit         int     `json:"limit,omitempty"`
	SortDirection string  `json:"sortDirection,omitempty"`
	ItemsView     string  `json:"itemsView,omitempty"`
}

type ThreadTurnSummary struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
}

type ThreadTurnsListResult struct {
	Data       []ThreadTurnSummary `json:"data"`
	NextCursor *string             `json:"nextCursor,omitempty"`
}

type UserInputItem struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
	URL  string `json:"url,omitempty"`
}

type CollaborationMode struct {
	Mode     string         `json:"mode"`
	Settings map[string]any `json:"settings,omitempty"`
}

type AdditionalContextEntry struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

type TurnStartParams struct {
	ThreadID          string                            `json:"threadId"`
	Input             []UserInputItem                   `json:"input"`
	AdditionalContext map[string]AdditionalContextEntry `json:"additionalContext,omitempty"`
	Model             string                            `json:"model,omitempty"`
	CWD               string                            `json:"cwd,omitempty"`
	ApprovalPolicy    any                               `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer string                            `json:"approvalsReviewer,omitempty"`
	SandboxPolicy     any                               `json:"sandboxPolicy,omitempty"`
	Effort            string                            `json:"effort,omitempty"`
	ServiceTier       string                            `json:"serviceTier,omitempty"`
	Summary           string                            `json:"summary,omitempty"`
	CollaborationMode *CollaborationMode                `json:"collaborationMode,omitempty"`
}

type TurnErrorPayload struct {
	Message           string          `json:"message"`
	AdditionalDetails string          `json:"additionalDetails,omitempty"`
	CodexErrorInfo    json.RawMessage `json:"codexErrorInfo,omitempty"`
}

type TurnObject struct {
	ID        string            `json:"id"`
	Status    string            `json:"status,omitempty"`
	StartedAt *int64            `json:"startedAt,omitempty"`
	Error     *TurnErrorPayload `json:"error,omitempty"`
}

type TurnStartResult struct {
	Turn TurnObject `json:"turn"`
}

type TurnSteerParams struct {
	ThreadID       string          `json:"threadId"`
	ExpectedTurnID string          `json:"expectedTurnId"`
	Input          []UserInputItem `json:"input"`
}

type TurnSteerResult struct {
	TurnID string `json:"turnId"`
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type TurnStartedNotification struct {
	ThreadID string     `json:"threadId"`
	Turn     TurnObject `json:"turn"`
}

type TurnCompletedNotification = TurnStartedNotification

type PatchChangeKind struct {
	Type     string `json:"type"`
	MovePath string `json:"move_path,omitempty"`
}

type FileUpdateChange struct {
	Path string          `json:"path"`
	Kind PatchChangeKind `json:"kind"`
	Diff string          `json:"diff"`
}

type McpToolCallError struct {
	Message string `json:"message"`
}

type MessageQuestion struct {
	Title   string   `json:"title"`
	Options []string `json:"options,omitempty"`
}

type ThreadItem struct {
	Delivery          string                      `json:"delivery,omitempty"`
	Questions         []MessageQuestion           `json:"questions,omitempty"`
	ID                string                      `json:"id"`
	Type              string                      `json:"type"`
	Status            string                      `json:"status,omitempty"`
	Text              string                      `json:"text,omitempty"`
	Summary           []string                    `json:"summary,omitempty"`
	Content           json.RawMessage             `json:"content,omitempty"`
	Command           string                      `json:"command,omitempty"`
	CWD               string                      `json:"cwd,omitempty"`
	AggregatedOutput  string                      `json:"aggregatedOutput,omitempty"`
	ExitCode          *int                        `json:"exitCode,omitempty"`
	DurationMS        *int64                      `json:"durationMs,omitempty"`
	Changes           []FileUpdateChange          `json:"changes,omitempty"`
	Server            string                      `json:"server,omitempty"`
	Tool              string                      `json:"tool,omitempty"`
	Namespace         string                      `json:"namespace,omitempty"`
	Arguments         json.RawMessage             `json:"arguments,omitempty"`
	Result            json.RawMessage             `json:"result,omitempty"`
	Error             *McpToolCallError           `json:"error,omitempty"`
	ContentItems      json.RawMessage             `json:"contentItems,omitempty"`
	Success           *bool                       `json:"success,omitempty"`
	CommandActions    []CommandAction             `json:"commandActions,omitempty"`
	Phase             string                      `json:"phase,omitempty"`
	Kind              string                      `json:"kind,omitempty"`
	AgentThreadID     string                      `json:"agentThreadId,omitempty"`
	AgentPath         string                      `json:"agentPath,omitempty"`
	Model             string                      `json:"model,omitempty"`
	Prompt            string                      `json:"prompt,omitempty"`
	ReceiverThreadIDs []string                    `json:"receiverThreadIds,omitempty"`
	AgentsStates      map[string]CollabAgentState `json:"agentsStates,omitempty"`
	Query             string                      `json:"query,omitempty"`
	Action            json.RawMessage             `json:"action,omitempty"`
	Results           json.RawMessage             `json:"results,omitempty"`
	Path              string                      `json:"path,omitempty"`
	SavedPath         string                      `json:"savedPath,omitempty"`
	RevisedPrompt     string                      `json:"revisedPrompt,omitempty"`
	Failure           json.RawMessage             `json:"failure,omitempty"`
}

type CollabAgentState struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type CommandAction struct {
	Type  string `json:"type"`
	Path  string `json:"path,omitempty"`
	Query string `json:"query,omitempty"`
}

type ItemNotification struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     ThreadItem `json:"item"`
}

type TextDeltaNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	SummaryIndex int    `json:"summaryIndex,omitempty"`
	ContentIndex int    `json:"contentIndex,omitempty"`
}

type TurnPlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

type TurnPlanUpdatedNotification struct {
	ThreadID    string         `json:"threadId"`
	TurnID      string         `json:"turnId"`
	Explanation string         `json:"explanation,omitempty"`
	Plan        []TurnPlanStep `json:"plan"`
}

type TokenUsageCounts struct {
	TotalTokens           int64 `json:"totalTokens"`
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
}

type ThreadTokenUsage struct {
	Last               TokenUsageCounts `json:"last"`
	Total              TokenUsageCounts `json:"total"`
	ModelContextWindow *int64           `json:"modelContextWindow,omitempty"`
}

type ThreadTokenUsageUpdatedNotification struct {
	ThreadID   string           `json:"threadId"`
	TurnID     string           `json:"turnId"`
	TokenUsage ThreadTokenUsage `json:"tokenUsage"`
}

type RateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	ResetsAt           *int64  `json:"resetsAt,omitempty"`
	WindowDurationMins *int64  `json:"windowDurationMins,omitempty"`
}

type RateLimitSnapshot struct {
	LimitID              string           `json:"limitId,omitempty"`
	PlanType             string           `json:"planType,omitempty"`
	RateLimitReachedType string           `json:"rateLimitReachedType,omitempty"`
	Primary              *RateLimitWindow `json:"primary,omitempty"`
	Secondary            *RateLimitWindow `json:"secondary,omitempty"`
}

type AccountRateLimitsUpdatedNotification struct {
	RateLimits RateLimitSnapshot `json:"rateLimits"`
}

type ErrorNotification struct {
	ThreadID  string           `json:"threadId,omitempty"`
	TurnID    string           `json:"turnId,omitempty"`
	WillRetry bool             `json:"willRetry"`
	Error     TurnErrorPayload `json:"error"`
}

type ServerRequestResolvedNotification struct {
	RequestID RPCID `json:"requestId"`
}

type NetworkApprovalContext struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
}

type CommandExecutionRequestApprovalParams struct {
	ThreadID               string                  `json:"threadId"`
	TurnID                 string                  `json:"turnId"`
	ItemID                 string                  `json:"itemId"`
	ApprovalID             string                  `json:"approvalId,omitempty"`
	Command                string                  `json:"command,omitempty"`
	CWD                    string                  `json:"cwd,omitempty"`
	Reason                 string                  `json:"reason,omitempty"`
	NetworkApprovalContext *NetworkApprovalContext `json:"networkApprovalContext,omitempty"`
	AdditionalPermissions  json.RawMessage         `json:"additionalPermissions,omitempty"`
}

type ApprovalDecisionResponse struct {
	Decision any `json:"decision"`
}

type FileChangeRequestApprovalParams struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	ItemID    string `json:"itemId"`
	GrantRoot string `json:"grantRoot,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type FileSystemSpecialPath struct {
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
	Subpath string `json:"subpath,omitempty"`
}

func (s FileSystemSpecialPath) Display() string {
	if p := strings.TrimSpace(s.Path); p != "" {
		return p
	}
	kind := strings.TrimSpace(s.Kind)
	sub := strings.TrimLeft(strings.TrimSpace(s.Subpath), "/")
	if kind != "" && sub != "" {
		return kind + "/" + sub
	}
	return cmp.Or(kind, sub)
}

type FileSystemPath struct {
	Type    string                 `json:"type"`
	Path    string                 `json:"path,omitempty"`
	Pattern string                 `json:"pattern,omitempty"`
	Value   *FileSystemSpecialPath `json:"value,omitempty"`
}

func (p FileSystemPath) Display() string {
	switch {
	case strings.TrimSpace(p.Path) != "":
		return strings.TrimSpace(p.Path)
	case strings.TrimSpace(p.Pattern) != "":
		return strings.TrimSpace(p.Pattern)
	case p.Value != nil && p.Value.Display() != "":
		return p.Value.Display()
	default:
		return strings.TrimSpace(p.Type)
	}
}

type FileSystemSandboxEntry struct {
	Access string         `json:"access"`
	Path   FileSystemPath `json:"path"`
}

type FileSystemPermissions struct {
	Entries          []FileSystemSandboxEntry `json:"entries,omitempty"`
	GlobScanMaxDepth *int                     `json:"globScanMaxDepth,omitempty"`
	Read             []string                 `json:"read,omitempty"`
	Write            []string                 `json:"write,omitempty"`
}

type NetworkPermissions struct {
	Enabled bool `json:"enabled,omitempty"`
}

type PermissionProfile struct {
	FileSystem *FileSystemPermissions `json:"fileSystem,omitempty"`
	Network    *NetworkPermissions    `json:"network,omitempty"`
}

type PermissionsRequestApprovalParams struct {
	ThreadID    string          `json:"threadId"`
	TurnID      string          `json:"turnId"`
	ItemID      string          `json:"itemId"`
	Reason      string          `json:"reason,omitempty"`
	Permissions json.RawMessage `json:"permissions"`
}

type PermissionsRequestApprovalResponse struct {
	Permissions PermissionProfile `json:"permissions"`
	Scope       string            `json:"scope"`
}

type UserInputQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type UserInputQuestion struct {
	ID       string                    `json:"id"`
	Header   string                    `json:"header,omitempty"`
	Question string                    `json:"question"`
	IsOther  bool                      `json:"isOther,omitempty"`
	IsSecret bool                      `json:"isSecret,omitempty"`
	Options  []UserInputQuestionOption `json:"options,omitempty"`
}

type ToolRequestUserInputParams struct {
	ThreadID   string              `json:"threadId"`
	TurnID     string              `json:"turnId"`
	ItemID     string              `json:"itemId"`
	IsBlocking bool                `json:"isBlocking,omitempty"`
	Questions  []UserInputQuestion `json:"questions"`
}

type ToolUserInputAnswer struct {
	Answers []string `json:"answers"`
}

type ToolRequestUserInputResponse struct {
	Answers map[string]ToolUserInputAnswer `json:"answers"`
}

type LegacyExecCommandApprovalParams struct {
	ConversationID string   `json:"conversationId"`
	CallID         string   `json:"callId"`
	ApprovalID     string   `json:"approvalId,omitempty"`
	Command        []string `json:"command"`
	CWD            string   `json:"cwd,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

type LegacyApplyPatchApprovalParams struct {
	ConversationID string `json:"conversationId"`
	CallID         string `json:"callId"`
	GrantRoot      string `json:"grantRoot,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

func FormatCommandApprovalPrompt(command, cwd string, netCtx *NetworkApprovalContext, extra PermissionProfile) string {
	var lines []string
	if netCtx != nil {
		lines = append(lines, fmt.Sprintf("network %s %s", netCtx.Protocol, netCtx.Host))
	}
	if granted := FormatPermissionsApprovalPrompt(extra); granted != "" {
		for _, grant := range strings.Split(granted, "\n") {
			lines = append(lines, "also grants "+grant)
		}
	}
	if c := strings.TrimSpace(command); c != "" {
		lines = append(lines, c)
	}
	if d := strings.TrimSpace(cwd); d != "" {
		lines = append(lines, "cwd "+d)
	}
	return strings.Join(lines, "\n")
}

func FormatFileChangeApprovalPrompt(grantRoot string, changes []FileUpdateChange) string {
	lines := make([]string, 0, len(changes)+1)
	if r := strings.TrimSpace(grantRoot); r != "" {
		lines = append(lines, "write "+r)
	}
	for _, ch := range changes {
		if ch.Kind.Type == "update" && ch.Kind.MovePath != "" {
			lines = append(lines, fmt.Sprintf("%s %s -> %s", ch.Kind.Type, ch.Path, ch.Kind.MovePath))
		} else {
			lines = append(lines, fmt.Sprintf("%s %s", ch.Kind.Type, ch.Path))
		}
	}
	return strings.Join(lines, "\n")
}

func FormatPermissionsApprovalPrompt(perms PermissionProfile) string {
	var lines []string
	if perms.FileSystem != nil {
		for _, e := range perms.FileSystem.Entries {
			target := e.Path.Display()
			access := strings.TrimSpace(e.Access)
			switch {
			case access != "" && target != "":
				lines = append(lines, access+" "+target)
			case target != "":
				lines = append(lines, target)
			case access != "":
				lines = append(lines, access)
			}
		}
		for _, p := range perms.FileSystem.Read {
			lines = append(lines, "read "+p)
		}
		for _, p := range perms.FileSystem.Write {
			lines = append(lines, "write "+p)
		}
	}
	if perms.Network != nil && perms.Network.Enabled {
		lines = append(lines, "network")
	}
	return strings.Join(lines, "\n")
}

func FormatMultiFilePatch(changes []FileUpdateChange) string {
	var b strings.Builder
	for _, ch := range changes {
		oldPath, newPath := ch.Path, ch.Path
		if ch.Kind.Type == "update" && ch.Kind.MovePath != "" {
			newPath = ch.Kind.MovePath
		}
		gitHeader := fmt.Sprintf("diff --git %q %q\n", "a/"+oldPath, "b/"+newPath)
		var section string
		switch {
		case ch.Kind.Type == "update" && strings.HasPrefix(ch.Diff, "diff --git "):
			section = ch.Diff
		case ch.Kind.Type == "update" && strings.HasPrefix(ch.Diff, "--- "):
			section = gitHeader + ch.Diff
		default:
			hunks := ch.Diff
			if ch.Kind.Type != "update" {
				hunks = formatSingleSidedHunk(ch.Diff, ch.Kind.Type == "add")
			}
			before, after := fmt.Sprintf("%q", "a/"+oldPath), fmt.Sprintf("%q", "b/"+newPath)
			if ch.Kind.Type == "add" {
				before = "/dev/null"
			}
			if ch.Kind.Type == "delete" {
				after = "/dev/null"
			}
			section = fmt.Sprintf("%s--- %s\n+++ %s\n%s", gitHeader, before, after, hunks)
		}
		b.WriteString(section)
		if !strings.HasSuffix(section, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func formatSingleSidedHunk(diff string, added bool) string {
	lines := strings.Split(diff, "\n")
	hasFinalNL := strings.HasSuffix(diff, "\n")
	if hasFinalNL && len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	rng := fmt.Sprintf("1,%d", len(lines))
	prefix, hdr := "-", fmt.Sprintf("@@ -%s +0,0 @@\n", rng)
	if added {
		prefix, hdr = "+", fmt.Sprintf("@@ -0,0 +%s @@\n", rng)
	}
	var hb strings.Builder
	hb.WriteString(hdr)
	for _, l := range lines {
		hb.WriteString(prefix)
		hb.WriteString(l)
		hb.WriteByte('\n')
	}
	if !hasFinalNL {
		hb.WriteString("\\ No newline at end of file\n")
	}
	return hb.String()
}

type FailureClassification struct {
	Class     string
	Code      string
	Message   string
	Retryable bool
	ResetAt   *time.Time
}

func ParseCodexErrorInfo(raw json.RawMessage) (code string, httpStatus int) {
	if len(raw) == 0 {
		return "", 0
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, 0
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return "", 0
	}
	for k, v := range obj {
		code = k
		var detail struct {
			HTTPStatusCode *int `json:"httpStatusCode"`
		}
		if json.Unmarshal(v, &detail) == nil && detail.HTTPStatusCode != nil {
			httpStatus = *detail.HTTPStatusCode
		}
		break
	}
	return code, httpStatus
}

func MergeRateLimits(prev *RateLimitSnapshot, upd RateLimitSnapshot) *RateLimitSnapshot {
	if upd.LimitID != "" && upd.LimitID != "codex" {
		return prev
	}
	if prev == nil {
		cp := upd
		return &cp
	}
	merged := *prev
	if upd.LimitID != "" {
		merged.LimitID = upd.LimitID
	}
	if upd.PlanType != "" {
		merged.PlanType = upd.PlanType
	}
	if upd.RateLimitReachedType != "" {
		merged.RateLimitReachedType = upd.RateLimitReachedType
	}
	if upd.Primary != nil {
		merged.Primary = upd.Primary
	}
	if upd.Secondary != nil {
		merged.Secondary = upd.Secondary
	}
	return &merged
}

func UsageLimitResetAt(snap *RateLimitSnapshot) *time.Time {
	if snap == nil {
		return nil
	}
	var latest *time.Time
	for _, w := range []*RateLimitWindow{snap.Primary, snap.Secondary} {
		if w == nil || w.UsedPercent < 100 || w.ResetsAt == nil || *w.ResetsAt <= 0 {
			continue
		}
		t := time.Unix(*w.ResetsAt, 0).UTC()
		if latest == nil || t.After(*latest) {
			latest = &t
		}
	}
	return latest
}

var codexResetTextRe = regexp.MustCompile(`[Tt]ry again at (?:([A-Z][a-z]{2}) (\d{1,2})(?:st|nd|rd|th), (\d{4}) )?(\d{1,2}):(\d{2}) ([AP]M)\.`)

var shortMonths = map[string]time.Month{
	"Jan": time.January, "Feb": time.February, "Mar": time.March,
	"Apr": time.April, "May": time.May, "Jun": time.June,
	"Jul": time.July, "Aug": time.August, "Sep": time.September,
	"Oct": time.October, "Nov": time.November, "Dec": time.December,
}

func ParseCodexResetText(message string, failedAt time.Time, loc *time.Location) *time.Time {
	m := codexResetTextRe.FindStringSubmatch(message)
	if len(m) == 0 {
		return nil
	}
	if loc == nil {
		loc = time.Local
	}
	localFail := failedAt.In(loc)
	year, month, day := localFail.Year(), localFail.Month(), localFail.Day()
	if m[1] != "" {
		mon, ok := shortMonths[m[1]]
		if !ok {
			return nil
		}
		d, err1 := strconv.Atoi(m[2])
		y, err2 := strconv.Atoi(m[3])
		if err1 != nil || err2 != nil {
			return nil
		}
		year, month, day = y, mon, d
	}
	hour, err1 := strconv.Atoi(m[4])
	minute, err2 := strconv.Atoi(m[5])
	if err1 != nil || err2 != nil {
		return nil
	}
	hour = hour % 12
	if m[6] == "PM" {
		hour += 12
	}
	// Codex omits seconds, so advance by 1 minute so resumption never fires early.
	reset := time.Date(year, month, day, hour, minute, 0, 0, loc).Add(time.Minute).UTC()
	if !reset.After(failedAt.UTC()) {
		return nil
	}
	return &reset
}

func ClassifyTurnError(errPayload *TurnErrorPayload, failedAt time.Time, snap *RateLimitSnapshot) FailureClassification {
	if errPayload == nil {
		return FailureClassification{Class: "provider_error", Message: "Codex turn failed."}
	}
	code, httpStatus := ParseCodexErrorInfo(errPayload.CodexErrorInfo)
	msg := strings.TrimSpace(errPayload.AdditionalDetails)
	if msg == "" {
		msg = strings.TrimSpace(errPayload.Message)
	}
	if msg == "" {
		msg = "Codex turn failed."
	}

	lower := strings.ToLower(msg + " " + errPayload.Message)
	isAuthError := httpStatus == 401 || code == "unauthorized" ||
		provider.ContainsAny(lower, "unauthorized", "invalid_api_key", "invalid api key", "not logged in", "please sign in", "codex login")
	isUsageLimit := httpStatus == 429 || code == "usageLimitExceeded" || code == "rateLimitExceeded" ||
		provider.ContainsAny(lower,
			"usage limit", "rate limit",
			"subscription sharing usage limit",
			"subscription_sharing_usage_limit_exceeded",
			"subscription_sharing_workplace_individual_usage_limit_exceeded",
		)

	class := string(domain.FailureClassProviderError)
	switch {
	case isAuthError:
		class = string(domain.FailureClassPermissionError)
		if !provider.ContainsAny(lower, "codex login", "openai_api_key") {
			msg += " (run `codex login` or check OPENAI_API_KEY)"
		}
	case isUsageLimit:
		class = string(domain.FailureClassUsageLimit)
	case httpStatus == 0 && (code == "responseStreamDisconnected" || code == "responseStreamConnectionFailed" || code == "httpConnectionFailed"):
		class = string(domain.FailureClassTransportError)
	}

	var resetAt *time.Time
	if class == string(domain.FailureClassUsageLimit) {
		resetAt = UsageLimitResetAt(snap)
		if resetAt == nil {
			resetAt = ParseCodexResetText(msg, failedAt, time.Local)
		}
	}

	return FailureClassification{
		Class:     class,
		Code:      code,
		Message:   msg,
		Retryable: !isAuthError && (class == string(domain.FailureClassUsageLimit) || class == string(domain.FailureClassTransportError)),
		ResetAt:   resetAt,
	}
}
