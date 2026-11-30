package muse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type MuseUsage struct {
	InputTokens      int  `json:"inputTokens"`
	OutputTokens     int  `json:"outputTokens"`
	CachedTokens     int  `json:"cachedTokens"`
	ReasoningTokens  int  `json:"reasoningTokens"`
	CacheReadTokens  *int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int `json:"cacheWriteTokens,omitempty"`
}

type MuseWorkflowChild struct {
	ChildID       string   `json:"childId"`
	Attempt       int      `json:"attempt"`
	Status        string   `json:"status"`
	Label         string   `json:"label,omitempty"`
	Terminal      string   `json:"terminal,omitempty"`
	DurationMs    *float64 `json:"durationMs,omitempty"`
	FailureKind   string   `json:"failureKind,omitempty"`
	FailureReason string   `json:"failureReason,omitempty"`
}

type MuseItemResult struct {
	Summary string `json:"summary"`
	Text    string `json:"text,omitempty"`
}

type MuseItem struct {
	EntryID        string              `json:"entryId,omitempty"`
	Children       []MuseWorkflowChild `json:"children,omitempty"`
	FinalSummary   string              `json:"finalSummary,omitempty"`
	ItemID         string              `json:"itemId"`
	Kind           string              `json:"kind"`
	Revision       int                 `json:"revision"`
	Status         string              `json:"status"`
	TurnID         string              `json:"turnId,omitempty"`
	Text           string              `json:"text,omitempty"`
	Summary        []string            `json:"summary,omitempty"`
	Tool           string              `json:"tool,omitempty"`
	Args           string              `json:"args,omitempty"`
	VisibleOutput  string              `json:"visibleOutput,omitempty"`
	Truncated      bool                `json:"truncated,omitempty"`
	FailureReason  string              `json:"failureReason,omitempty"`
	FallbackText   string              `json:"fallbackText,omitempty"`
	CommandText    string              `json:"commandText,omitempty"`
	ExitCode       *int                `json:"exitCode,omitempty"`
	DurationMs     *float64            `json:"durationMs,omitempty"`
	SubagentID     string              `json:"subagentId,omitempty"`
	ChildSessionID string              `json:"childSessionId,omitempty"`
	Objective      string              `json:"objective,omitempty"`
	Role           string              `json:"role,omitempty"`
	ControlStatus  string              `json:"controlStatus,omitempty"`
	Result         *MuseItemResult     `json:"result,omitempty"`
	Usage          *MuseUsage          `json:"usage,omitempty"`
	Outcome        string              `json:"outcome,omitempty"`
	Trigger        string              `json:"trigger,omitempty"`
	Reason         string              `json:"reason,omitempty"`
}

type MuseSessionResult struct {
	Session struct {
		SessionID    string  `json:"sessionId"`
		ModelID      *string `json:"modelId,omitempty"`
		ActiveTurnID *string `json:"activeTurnId,omitempty"`
	} `json:"session"`
	History *struct {
		Items      []MuseItem `json:"items"`
		NoneReason string     `json:"noneReason,omitempty"`
		Snapshot   *struct {
			SchemaVersion int `json:"schemaVersion,omitempty"`
			State         struct {
				Items []MuseItem `json:"items"`
			} `json:"state"`
		} `json:"snapshot,omitempty"`
	} `json:"history,omitempty"`
}

type MuseTurnStartResult struct {
	TurnID string `json:"turnId"`
}

type MuseApprovalRequirementID struct {
	ApprovalID  string `json:"approvalId"`
	SourceIndex int    `json:"sourceIndex"`
}

type MuseApprovalChoice struct {
	ChoiceID string `json:"choiceId"`
	Label    string `json:"label"`
	Decision string `json:"decision"`
	Scope    string `json:"scope"`
}

type MuseApprovalSubject struct {
	Kind    string `json:"kind"`
	Access  string `json:"access,omitempty"`
	Command string `json:"command,omitempty"`
	Path    string `json:"path,omitempty"`
	Host    string `json:"host,omitempty"`
	Target  string `json:"target,omitempty"`
}

type MuseApproval struct {
	ApprovalID     string `json:"approvalId"`
	ProtectedWrite bool   `json:"protectedWrite,omitempty"`
	JudgeEscalated bool   `json:"judgeEscalated,omitempty"`
	SessionID      string `json:"sessionId"`
	TurnID         string `json:"turnId,omitempty"`
	ItemID         string `json:"itemId,omitempty"`
	ToolName       string `json:"toolName,omitempty"`
	RawArgs        string `json:"rawArgs,omitempty"`
	SubagentOrigin *struct {
		SubagentID string `json:"subagentId"`
	} `json:"subagentOrigin,omitempty"`
	CurrentRequirementID MuseApprovalRequirementID `json:"currentRequirementId"`
	AvailableChoices     []MuseApprovalChoice      `json:"availableChoices"`
	Subject              MuseApprovalSubject       `json:"subject"`
}

type MuseUserInputOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type MuseUserInputSelection struct {
	Mode          string `json:"mode"` // "single" | "multiple"
	MinSelections *int   `json:"minSelections,omitempty"`
	MaxSelections *int   `json:"maxSelections,omitempty"`
}

type MuseUserInputQuestion struct {
	ID        string                 `json:"id"`
	Header    string                 `json:"header"`
	Question  string                 `json:"question"`
	Options   []MuseUserInputOption  `json:"options"`
	Selection MuseUserInputSelection `json:"selection"`
}

type MuseUserInput struct {
	UserInputID string                  `json:"userInputId"`
	SessionID   string                  `json:"sessionId"`
	TurnID      string                  `json:"turnId"`
	Questions   []MuseUserInputQuestion `json:"questions"`
}

type MuseTokenUsageEvent struct {
	TurnID       string    `json:"turnId"`
	PromptTokens int       `json:"promptTokens"`
	Usage        MuseUsage `json:"usage"`
}

type MuseContextUsage struct {
	UsedTokens   int  `json:"usedTokens"`
	WindowTokens *int `json:"windowTokens,omitempty"`
}

type MuseTodoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

type MuseTodoList struct {
	Items []MuseTodoItem `json:"items"`
}

type MuseTurnCompleted struct {
	TurnID   string `json:"turnId"`
	Terminal string `json:"terminal"`
	Reason   string `json:"reason,omitempty"`
	Error    *struct {
		Message string `json:"message"`
		Quota   *struct {
			ResetsAtMs float64 `json:"resetsAtMs"`
		} `json:"quota,omitempty"`
	} `json:"error,omitempty"`
	Usage *MuseUsage `json:"usage,omitempty"`
}

type MuseSubscriptionWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins float64 `json:"windowDurationMins,omitempty"`
	ResetsAtMs         float64 `json:"resetsAtMs"`
}

type MuseSubscriptionUsage struct {
	ObservedAtMs float64                `json:"observedAtMs"`
	Tier         string                 `json:"tier"`
	Window       MuseSubscriptionWindow `json:"window"`
	Weekly       MuseSubscriptionWindow `json:"weekly"`
}

type MuseRetryScheduled struct {
	TurnID       string  `json:"turnId"`
	Attempt      int     `json:"attempt"`
	NextAttempt  int     `json:"nextAttempt"`
	MaxAttempts  int     `json:"maxAttempts"`
	Reason       string  `json:"reason,omitempty"`
	ErrorKind    string  `json:"errorKind,omitempty"`
	HTTPStatus   *int    `json:"httpStatus,omitempty"`
	RetryDelayMs float64 `json:"retryDelayMs"`
	SourceRange  struct {
		First struct {
			ID string `json:"id"`
		} `json:"first"`
	} `json:"sourceRange"`
}

type MuseCompactResult struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type MuseItemEvent struct {
	Item MuseItem `json:"item"`
}

type MuseDelta struct {
	ItemID string `json:"itemId"`
	Delta  string `json:"delta"`
	Field  string `json:"field,omitempty"`
}

func MapApprovalDecision(choice MuseApprovalChoice) (domain.ApprovalDecision, bool) {
	switch choice.Decision {
	case "approved":
		return domain.ApprovalAccept, true
	case "approvedForSession":
		return domain.ApprovalAcceptForSession, true
	case "approvedPolicyAmendment":
		switch choice.Scope {
		case "session":
			return domain.ApprovalAcceptForSession, true
		case "localPersistent":
			return domain.ApprovalAcceptAlways, true
		default:
			return "", false
		}
	case "denied", "deniedPolicyAmendment":
		return domain.ApprovalDecline, true
	case "abort":
		return domain.ApprovalCancel, true
	default:
		return "", false
	}
}

func choiceRank(c MuseApprovalChoice) int {
	score := 4
	switch c.Scope {
	case "once":
		score = 0
	case "session":
		score = 2
	}
	if strings.HasSuffix(c.Decision, "PolicyAmendment") {
		score++
	}
	return score
}

func ResolveApprovalChoices(approval MuseApproval) map[domain.ApprovalDecision]MuseApprovalChoice {
	choices := make(map[domain.ApprovalDecision]MuseApprovalChoice)
	for _, c := range approval.AvailableChoices {
		dec, ok := MapApprovalDecision(c)
		if !ok {
			continue
		}
		if prev, exists := choices[dec]; !exists || choiceRank(c) < choiceRank(prev) {
			choices[dec] = c
		}
	}
	if _, hasDecline := choices[domain.ApprovalDecline]; !hasDecline {
		if abort, ok := choices[domain.ApprovalCancel]; ok {
			choices[domain.ApprovalDecline] = abort
		}
	}
	return choices
}

func ApprovalOptions(approval MuseApproval) []domain.ApprovalOption {
	choices := ResolveApprovalChoices(approval)
	declineID := ""
	if d, ok := choices[domain.ApprovalDecline]; ok {
		declineID = d.ChoiceID
	}
	order := []domain.ApprovalDecision{
		domain.ApprovalAccept,
		domain.ApprovalAcceptForSession,
		domain.ApprovalAcceptAlways,
		domain.ApprovalDecline,
		domain.ApprovalCancel,
	}
	var out []domain.ApprovalOption
	for _, dec := range order {
		c, ok := choices[dec]
		if !ok {
			continue
		}
		if dec == domain.ApprovalCancel && c.ChoiceID == declineID {
			continue
		}
		out = append(out, domain.ApprovalOption{
			Decision: dec,
			Label:    c.Label,
		})
	}
	return out
}

func ItemStatus(item MuseItem) domain.TurnItemStatus {
	if item.Status == "inProgress" {
		if item.Kind == "subagent" && item.ControlStatus == "resultReady" {
			return domain.TurnItemStatusCompleted
		}
		return domain.TurnItemStatusRunning
	}
	if item.Status == "cancelled" {
		return domain.TurnItemStatusCancelled
	}
	if item.Status == "completed" && !(item.Kind == "compaction" && item.Outcome != "" && item.Outcome != "compacted") {
		return domain.TurnItemStatusCompleted
	}
	return domain.TurnItemStatusFailed
}

var (
	shellToolPattern = regexp.MustCompile(`(?i)shell|bash|exec_command`)
	editToolPattern  = regexp.MustCompile(`(?i)write|edit|patch`)
	webToolPattern   = regexp.MustCompile(`(?i)web|browse|fetch`)
	status429Pattern = regexp.MustCompile(`\b429\b`)
	quotaTextPattern = regexp.MustCompile(`(?i)quota|usage limit`)
	namedResetRe     = regexp.MustCompile(`(?i)\bresets at (\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)
)

func ApplyToolPresentation(dst *domain.TurnItem, item MuseItem, status domain.TurnItemStatus) {
	var parsedArgs map[string]any
	if item.Args != "" {
		_ = json.Unmarshal([]byte(item.Args), &parsedArgs)
	}
	stringArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := parsedArgs[k].(string); ok {
				return v
			}
		}
		return ""
	}

	toolName := item.Tool
	if toolName == "" {
		toolName = item.Kind
	}
	title := toolName
	switch item.Kind {
	case "subagent":
		if item.Objective != "" {
			title = item.Objective
		} else if item.Role != "" {
			title = item.Role
		} else {
			title = "Muse agent"
		}
	case "workflow":
		if item.EntryID != "" {
			title = item.EntryID
		} else {
			title = "Workflow"
		}
	}

	detail := ""
	if status == domain.TurnItemStatusFailed {
		if item.FailureReason != "" {
			detail = item.FailureReason
		} else {
			detail = fmt.Sprintf("Muse reported %s.", item.Status)
		}
		title = title + ": " + detail
	}

	text := firstNonEmpty(
		item.VisibleOutput,
		resultSummary(item.Result),
		item.Text,
		strings.Join(item.Summary, "\n"),
		item.FinalSummary,
		item.FallbackText,
		item.Objective,
	)
	output := text
	if detail != "" {
		if text != "" {
			output = detail + "\n" + text
		} else {
			output = detail
		}
	}

	dst.Status = status
	dst.Title = title

	if item.Kind == "userShell" || shellToolPattern.MatchString(item.Tool) {
		dst.Type = domain.TurnItemCommandExecution
		dst.Command = firstNonEmpty(item.CommandText, stringArg("command", "cmd"), item.Args)
		dst.Input = parsedArgs
		dst.Output = output
		dst.ExitCode = item.ExitCode
		return
	}

	if item.Kind == "toolCall" && editToolPattern.MatchString(toolName) {
		fileName := strings.TrimSpace(stringArg("file_path", "path", "filePath"))
		if fileName != "" {
			dst.Type = domain.TurnItemFileChange
			dst.FileName = fileName
			dst.DiffStr = stringArg("diff", "patch", "diffStr")
			oldStr := stringArg("old_string", "old_str", "oldStr", "oldText")
			newStr := stringArg("new_string", "new_str", "newStr", "newText", "content")
			if oldStr != "" || newStr != "" {
				dst.Edits = []domain.TextEdit{{Path: fileName, Old: oldStr, New: newStr}}
			}
			return
		}
	}

	if item.Kind == "toolCall" && webToolPattern.MatchString(toolName) {
		dst.Type = domain.TurnItemWebSearch
		dst.Pattern = strings.TrimSpace(stringArg("query", "url", "pattern"))
		pageURL := strings.TrimSpace(stringArg("url"))
		if item.Tool == "web_search" && detail == "" && text != "" {
			var parsed struct {
				Results []domain.WebSearchResult `json:"results"`
			}
			if err := json.Unmarshal([]byte(text), &parsed); err == nil && len(parsed.Results) > 0 {
				dst.WebResults = parsed.Results
				return
			}
		}
		if output != "" {
			dst.WebResults = []domain.WebSearchResult{{URL: pageURL, Snippet: output}}
		}
		return
	}

	dst.Type = domain.TurnItemDynamicTool
	dst.ToolName = toolName
	if parsedArgs != nil {
		dst.Input = parsedArgs
	} else {
		dst.Input = item.Args
	}
	dst.Output = output
}

func resultSummary(r *MuseItemResult) string {
	if r == nil {
		return ""
	}
	return r.Summary
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func IsUsageLimitFailure(message string) bool {
	return message != "" && status429Pattern.MatchString(message) && quotaTextPattern.MatchString(message)
}

func UsageLimitResetAt(usage *MuseSubscriptionUsage, now time.Time, quotaResetMs *float64, message string) *time.Time {
	nowMs := float64(now.UnixMilli())
	var best float64
	consider := func(ms float64) {
		if ms > nowMs && ms > best {
			best = ms
		}
	}
	if usage != nil {
		if usage.Window.UsedPercent >= 100 {
			consider(usage.Window.ResetsAtMs)
		}
		if usage.Weekly.UsedPercent >= 100 {
			consider(usage.Weekly.ResetsAtMs)
		}
	}
	if quotaResetMs != nil {
		consider(*quotaResetMs)
	}
	if match := namedResetRe.FindStringSubmatch(message); len(match) == 2 {
		if parsed, err := time.Parse(time.RFC3339Nano, match[1]); err == nil {
			consider(float64(parsed.UnixMilli()))
		}
	}
	if best <= nowMs {
		return nil
	}
	t := time.UnixMilli(int64(best)).UTC()
	return &t
}

func ImageMIMETypeFromBytes(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	default:
		return ""
	}
}

const pullRequestLinkingInstructions = `<pull_request_linking>
Link each PR you create, take over, or push to: link_pull_request, or link_pull_requests for several, full URL, every stack layer, as your next call. Host tools don't link for you. If linking fails, say so. Skip PRs you only read or review and PRs named only as background. Call watch_pull_request when asked to monitor or babysit, or when work you were asked to do, such as a merge, still waits on checks or reviews, even after an earlier unwatch. Finish any needed branch update and push first, then watch and end your turn. Otherwise act now or hand back. Delegated children never watch, even if the brief says babysit. After PR work, a child's last line is: PR <full URL>, head <SHA>, checks and reviews <state>. Links and watches persist across pushes. For PR waits, no sleep, loops, gh --watch, Monitor or ScheduleWakeup. Before handback, call unwatch_pull_request on any PR you watch. When pull_request_* tools are listed, use them, not gh or cafe, to read, list, open, edit, review, reply on, close, or merge PRs, and ci_logs and ci_rerun for their checks. pull_request_create links for you.
If available, call link_issue for each issue you take on or file, even via CLI; skip issues you only read.
</pull_request_linking>`

func BuildRuntimeInstructions(model, reasoningEffort string) string {
	clean := func(s string) string {
		return strings.Join(strings.Fields(s), " ")
	}
	m := clean(model)
	effort := clean(reasoningEffort)
	modelInfo := ""
	if m != "" && m != "auto" && m != "default" {
		modelInfo = ", as " + m
	}
	effortInfo := ""
	if effort != "" {
		effortInfo = " with " + effort + " reasoning effort"
	}
	runtimeInfo := fmt.Sprintf("<runtime_info>In case you're asked: you are running in T3 Code through the Muse Code harness%s%s. No need to mention this otherwise. You can embed images, video, and audio using Markdown image syntax with absolute file paths. Link every other file you cite or produce by its absolute path, as in [http.ts:42](/abs/path/http.ts:42), so the user can open it in T3 Code's files viewer.</runtime_info>", modelInfo, effortInfo)
	return runtimeInfo + "\n\n" + pullRequestLinkingInstructions
}
