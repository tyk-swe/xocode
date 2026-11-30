package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	EmptyPlanMarkdown = "# No plan written yet\n\n(The agent exited plan mode without writing a plan.)"

	defaultExitPlanCapturedFeedback = "The client captured your proposed plan. Stop here and wait for the user's feedback or implementation request in a later turn."

	taskCompletedPromptIDPrefix = "task-completed-"
)

var (
	canonicalHomeGrokSessionPathPattern     = regexp.MustCompile(`^(?:/home/[^/]+|/Users/[^/]+|[a-zA-Z]:/Users/[^/]+)/\.grok/sessions/(?:[^/]+/)+plan\.md$`)
	canonicalHomeGrokSessionPathPatternFold = regexp.MustCompile(`(?i)^(?:/home/[^/]+|/Users/[^/]+|[a-zA-Z]:/Users/[^/]+)/\.grok/sessions/(?:[^/]+/)+plan\.md$`)
	monitorStartAckPattern                  = regexp.MustCompile(`(?i)monitor started\s*\(\s*task\s+`)
)

type askUserQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Preview     string `json:"preview,omitempty"`
	ID          string `json:"id,omitempty"`
}

type askUserQuestion struct {
	ID          string                  `json:"id,omitempty"`
	Question    string                  `json:"question"`
	Options     []askUserQuestionOption `json:"options"`
	MultiSelect *bool                   `json:"multiSelect,omitempty"`
}

type askUserQuestionParams struct {
	SessionID  string            `json:"sessionId"`
	ToolCallID string            `json:"toolCallId"`
	Questions  []askUserQuestion `json:"questions"`
	Mode       string            `json:"mode"`
}

type wrappedAskUserQuestionParams struct {
	Method string                 `json:"method"`
	Params *askUserQuestionParams `json:"params"`
}

type askUserQuestionAnnotation struct {
	Preview string `json:"preview,omitempty"`
	Notes   string `json:"notes,omitempty"`
}

type askUserQuestionAcceptedResponse struct {
	Outcome     string                               `json:"outcome"`
	Answers     map[string][]string                  `json:"answers"`
	Annotations map[string]askUserQuestionAnnotation `json:"annotations,omitempty"`
}

type askUserQuestionCancelledResponse struct {
	Outcome string `json:"outcome"`
}

type exitPlanModeParams struct {
	SessionID   string  `json:"sessionId"`
	ToolCallID  string  `json:"toolCallId"`
	PlanContent *string `json:"planContent,omitempty"`
}

type wrappedExitPlanModeParams struct {
	Method string              `json:"method"`
	Params *exitPlanModeParams `json:"params"`
}

type ExitPlanModeResponse struct {
	Outcome  string `json:"outcome"`
	Feedback string `json:"feedback,omitempty"`
}

func MakeExitPlanModeCapturedResponse(feedback string) ExitPlanModeResponse {
	if strings.TrimSpace(feedback) == "" {
		feedback = defaultExitPlanCapturedFeedback
	}
	return ExitPlanModeResponse{
		Outcome:  "abandoned",
		Feedback: feedback,
	}
}

func IsTaskCompletedWakeNotification(notif acp.SessionNotification) bool {
	if notif.Meta == nil {
		return false
	}
	promptID, ok := notif.Meta["promptId"].(string)
	return ok && strings.HasPrefix(promptID, taskCompletedPromptIDPrefix)
}

func decodeAskUserQuestionParams(raw json.RawMessage) (*askUserQuestionParams, error) {
	var wrapped wrappedAskUserQuestionParams
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Params != nil &&
		(wrapped.Method == "x.ai/ask_user_question" || wrapped.Method == "_x.ai/ask_user_question") {
		return wrapped.Params, nil
	}
	var direct askUserQuestionParams
	if err := json.Unmarshal(raw, &direct); err != nil {
		return nil, err
	}
	if strings.TrimSpace(direct.SessionID) == "" || strings.TrimSpace(direct.ToolCallID) == "" {
		return nil, fmt.Errorf("missing sessionId or toolCallId in ask_user_question")
	}
	return &direct, nil
}

func decodeExitPlanModeParams(raw json.RawMessage) (*exitPlanModeParams, error) {
	var wrapped wrappedExitPlanModeParams
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Params != nil &&
		(wrapped.Method == "x.ai/exit_plan_mode" || wrapped.Method == "_x.ai/exit_plan_mode") {
		return wrapped.Params, nil
	}
	var direct exitPlanModeParams
	if err := json.Unmarshal(raw, &direct); err != nil {
		return nil, err
	}
	if strings.TrimSpace(direct.SessionID) == "" || strings.TrimSpace(direct.ToolCallID) == "" {
		return nil, fmt.Errorf("missing sessionId or toolCallId in exit_plan_mode")
	}
	return &direct, nil
}

func handleGrokExtRequest(
	ctx context.Context,
	s *acp.Session,
	method string,
	params json.RawMessage,
	fallbackPlan func(sessionID string) string,
) (any, bool, *acp.RPCError) {
	switch method {
	case "x.ai/ask_user_question", "_x.ai/ask_user_question":
		decoded, err := decodeAskUserQuestionParams(params)
		if err != nil {
			return nil, true, acp.NewRPCError(acp.ErrCodeInvalidParams, err.Error())
		}
		questions := make([]domain.UserInputQuestion, 0, len(decoded.Questions))
		for _, q := range decoded.Questions {
			id := q.ID
			if id == "" {
				id = q.Question
			}
			opts := make([]domain.UserInputQuestionOption, 0, max(1, len(q.Options)))
			if len(q.Options) == 0 {
				opts = append(opts, domain.UserInputQuestionOption{Label: "OK", Description: "Continue"})
			} else {
				for _, o := range q.Options {
					desc := o.Description
					if desc == "" {
						desc = o.Label
					}
					opts = append(opts, domain.UserInputQuestionOption{
						Label:       o.Label,
						Description: desc,
						Preview:     o.Preview,
					})
				}
			}
			questions = append(questions, domain.UserInputQuestion{
				ID:                id,
				Header:            "Question",
				Question:          q.Question,
				Options:           opts,
				MultiSelect:       q.MultiSelect != nil && *q.MultiSelect,
				AllowCustomAnswer: true,
			})
		}
		answers, status, reqErr := s.RequestUserInput(ctx, domain.RuntimeRequest{
			Kind:      domain.RequestKindUserInput,
			Questions: questions,
			NativeRequestRef: &domain.ProviderRef{
				Driver:   domain.DriverGrok,
				NativeID: decoded.ToolCallID,
				Strength: domain.NativeRefStrong,
			},
		})
		if reqErr != nil || status != domain.RuntimeRequestResolved {
			return askUserQuestionCancelledResponse{Outcome: "cancelled"}, true, nil
		}
		return buildAskUserQuestionResponse(decoded.Questions, answers), true, nil

	case "x.ai/exit_plan_mode", "_x.ai/exit_plan_mode":
		decoded, err := decodeExitPlanModeParams(params)
		if err != nil {
			return nil, true, acp.NewRPCError(acp.ErrCodeInvalidParams, err.Error())
		}
		markdown := ""
		if decoded.PlanContent != nil {
			markdown = strings.TrimSpace(*decoded.PlanContent)
		}
		if markdown == "" && fallbackPlan != nil {
			markdown = strings.TrimSpace(fallbackPlan(decoded.SessionID))
		}
		if markdown == "" {
			markdown = EmptyPlanMarkdown
		}
		emitCapturedProposedPlan(s, decoded.SessionID, markdown)
		return MakeExitPlanModeCapturedResponse(""), true, nil

	default:
		return nil, false, nil
	}
}

func emitCapturedProposedPlan(s *acp.Session, nativeSessionID, markdown string) {
	turnCtx, active := s.ActiveTurnContext()
	if !active || turnCtx.NativeSessionID != nativeSessionID {
		return
	}
	now := time.Now().UTC()
	runID := turnCtx.RunID
	ptID := turnCtx.ProviderThreadID
	turnID := turnCtx.ProviderTurnID
	nodeID := turnCtx.RootNodeID
	planID := domain.NewPlanID()
	itemID := domain.NewTurnItemID()

	s.Emit(provider.ProviderEvent{
		Type:             provider.EventPlanUpdated,
		ThreadID:         turnCtx.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Timestamp:        now,
		Plan: &domain.PlanArtifact{
			ID:       planID,
			ThreadID: turnCtx.ThreadID,
			RunID:    &runID,
			NodeID:   nodeID,
			Kind:     domain.PlanKindProposedPlan,
			Status:   domain.PlanStatusActive,
			Markdown: markdown,
		},
	})
	s.Emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turnCtx.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &ptID,
		ProviderTurnID:   &turnID,
		Timestamp:        now,
		TurnItem: &domain.TurnItem{
			ID:               itemID,
			Type:             domain.TurnItemProposedPlan,
			ThreadID:         turnCtx.ThreadID,
			RunID:            &runID,
			NodeID:           &nodeID,
			ProviderThreadID: &ptID,
			ProviderTurnID:   &turnID,
			Status:           domain.TurnItemStatusCompleted,
			PlanID:           &planID,
			Markdown:         markdown,
			UpdatedAt:        now,
		},
	})
}

func buildAskUserQuestionResponse(questions []askUserQuestion, answers domain.UserInputAnswers) askUserQuestionAcceptedResponse {
	outAnswers := make(map[string][]string, len(questions))
	outAnnotations := make(map[string]askUserQuestionAnnotation)

	for _, q := range questions {
		key := q.ID
		if key == "" {
			key = q.Question
		}
		rawAnswer, ok := answers[key]
		if !ok {
			rawAnswer, ok = answers[q.Question]
		}
		if !ok {
			continue
		}
		values := extractAnswerStrings(rawAnswer)
		isMulti := q.MultiSelect != nil && *q.MultiSelect
		if len(values) == 0 {
			if isMulti && isSliceValue(rawAnswer) {
				outAnswers[q.Question] = []string{}
			}
			continue
		}

		byLabel := make(map[string]askUserQuestionOption, len(q.Options))
		for _, opt := range q.Options {
			byLabel[opt.Label] = opt
		}

		var selected []string
		var notes []string
		var preview string
		for _, val := range values {
			if opt, matched := byLabel[val]; matched {
				selected = append(selected, opt.Label)
				if !isMulti && preview == "" && strings.TrimSpace(opt.Preview) != "" {
					preview = strings.TrimSpace(opt.Preview)
				}
			} else {
				notes = append(notes, val)
			}
		}
		if len(selected) == 0 {
			selected = []string{"Other"}
		}
		outAnswers[q.Question] = selected
		if preview != "" || len(notes) > 0 {
			outAnnotations[q.Question] = askUserQuestionAnnotation{
				Preview: preview,
				Notes:   strings.Join(notes, "\n"),
			}
		}
	}

	resp := askUserQuestionAcceptedResponse{
		Outcome: "accepted",
		Answers: outAnswers,
	}
	if len(outAnnotations) > 0 {
		resp.Annotations = outAnnotations
	}
	return resp
}

func extractAnswerStrings(v any) []string {
	switch raw := v.(type) {
	case string:
		if t := strings.TrimSpace(raw); t != "" {
			return []string{t}
		}
	case []string:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	}
	return nil
}

func isSliceValue(v any) bool {
	switch v.(type) {
	case []string, []any:
		return true
	default:
		return false
	}
}

func handleGrokExtNotification(s *acp.Session, method string, params json.RawMessage) bool {
	switch method {
	case "x.ai/session_notification", "_x.ai/session_notification", "_x.ai/session/update":
		var payload struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate  string  `json:"sessionUpdate"`
				ChildSessionID string  `json:"child_session_id"`
				Status         string  `json:"status"`
				Output         *string `json:"output"`
				Error          *string `json:"error"`
			} `json:"update"`
		}
		if err := json.Unmarshal(params, &payload); err != nil {
			return true
		}
		if payload.Update.SessionUpdate == "subagent_finished" && strings.TrimSpace(payload.Update.ChildSessionID) != "" {
			turnCtx, active := s.ActiveTurnContext()
			if !active {
				return true
			}
			var status domain.SubagentStatus
			var result string
			switch payload.Update.Status {
			case "completed":
				status = domain.SubagentStatusCompleted
				if payload.Update.Output != nil {
					result = strings.TrimSpace(*payload.Update.Output)
				}
			case "failed":
				status = domain.SubagentStatusFailed
				if payload.Update.Error != nil {
					result = strings.TrimSpace(*payload.Update.Error)
				}
			case "cancelled":
				status = domain.SubagentStatusCancelled
				if payload.Update.Error != nil {
					result = strings.TrimSpace(*payload.Update.Error)
				}
			default:
				return true
			}
			now := time.Now().UTC()
			runID := turnCtx.RunID
			ptID := turnCtx.ProviderThreadID
			turnID := turnCtx.ProviderTurnID
			s.Emit(provider.ProviderEvent{
				Type:             provider.EventSubagentUpdated,
				ThreadID:         turnCtx.ThreadID,
				RunID:            &runID,
				ProviderThreadID: &ptID,
				ProviderTurnID:   &turnID,
				Timestamp:        now,
				Subagent: &domain.Subagent{
					ID:                 domain.NewNodeID(),
					ThreadID:           turnCtx.ThreadID,
					RunID:              &runID,
					ParentNodeID:       turnCtx.RootNodeID,
					Origin:             domain.SubagentOriginProviderNative,
					CreatedBy:          domain.ActorAgent,
					Driver:             domain.DriverGrok,
					ProviderInstanceID: s.InstanceID(),
					NativeTaskRef: &domain.ProviderRef{
						Driver:   domain.DriverGrok,
						NativeID: strings.TrimSpace(payload.Update.ChildSessionID),
						Strength: domain.NativeRefStrong,
					},
					Status:      status,
					Result:      result,
					CompletedAt: &now,
					UpdatedAt:   now,
				},
			})
		}
		return true

	case "x.ai/task_backgrounded", "_x.ai/task_backgrounded",
		"x.ai/task_completed", "_x.ai/task_completed",
		"x.ai/session/prompt_complete", "_x.ai/session/prompt_complete":
		return true

	default:
		return false
	}
}

func NormalizeToolCallState(state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) *acp.ToolCallState {
	if state == nil {
		return nil
	}
	next := *state

	if rawMap, ok := next.RawInput.(map[string]any); ok {
		if upd != nil && upd.Meta != nil {
			if toolMeta, ok := upd.Meta["x.ai/tool"].(map[string]any); ok && toolMeta["name"] == "use_tool" {
				if toolName, ok := rawMap["tool_name"].(string); ok {
					if sep := strings.Index(toolName, "__"); sep > 0 && sep+2 < len(toolName) {
						args, _ := rawMap["tool_input"].(map[string]any)
						if args == nil {
							args = map[string]any{}
						}
						next.RawInput = map[string]any{
							"server":    toolName[:sep],
							"tool":      toolName[sep+2:],
							"arguments": args,
						}
					}
				}
			}
		}
	}

	if rawOut, ok := next.RawOutput.(map[string]any); ok && rawOut["type"] == "MCP" {
		if outObj, ok := rawOut["output"].(map[string]any); ok {
			if errText, ok := outObj["Error"].(string); ok {
				next.RawOutput = map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": errText}},
				}
				next.Output = acp.BoundToolOutput(errText)
			} else if okText, ok := outObj["OkayOutput"].(string); ok {
				next.RawOutput = map[string]any{
					"content": []map[string]any{{"type": "text", "text": okText}},
				}
				next.Output = acp.BoundToolOutput(okText)
			}
		}
	}

	if resolvedTitle := resolveToolTitle(&next); resolvedTitle != "" {
		next.Title = resolvedTitle
	}

	if rawOut, ok := next.RawOutput.(map[string]any); ok {
		outType, _ := rawOut["type"].(string)
		lowerType := strings.ToLower(strings.TrimSpace(outType))
		reportedRunning := next.Status == "in_progress" || next.Status == "pending"

		if lowerType == "bash" && !reportedRunning {
			if exitCode, found := extractExitCode(rawOut); found {
				if exitCode == 0 && strings.TrimSpace(next.Output) == "" {
					next.Status = "in_progress"
				} else if exitCode == 0 {
					next.Status = "completed"
				} else {
					next.Status = "failed"
				}
				return &next
			}
		}
		if outType == "BackgroundTaskStarted" {
			if taskID, _ := rawOut["task_id"].(string); strings.TrimSpace(taskID) != "" {
				next.Status = "in_progress"
				return &next
			}
		}
		if lowerType == "monitor" {
			next.Status = "in_progress"
			return &next
		}
	}

	if next.Status == "completed" && monitorStartAckPattern.MatchString(next.Output) {
		next.Status = "in_progress"
	}
	return &next
}

func resolveToolTitle(st *acp.ToolCallState) string {
	lowerTitle := strings.ToLower(strings.TrimSpace(st.Title))
	if lowerTitle != "" && lowerTitle != "tool" && lowerTitle != "tool call" && lowerTitle != "terminal" {
		return strings.TrimSpace(st.Title)
	}
	rawInput, _ := st.RawInput.(map[string]any)
	desc := ""
	variant := ""
	if rawInput != nil {
		if s, ok := rawInput["description"].(string); ok {
			desc = strings.TrimSpace(s)
		}
		if s, ok := rawInput["variant"].(string); ok {
			variant = strings.ToLower(strings.TrimSpace(s))
		}
	}
	if desc != "" {
		if variant == "monitor" && !strings.HasPrefix(strings.ToLower(desc), "monitor") {
			return "Monitor: " + desc
		}
		return desc
	}
	switch variant {
	case "monitor":
		return "Monitor"
	case "task", "cursortask", "spawn_subagent":
		return "Task"
	case "taskoutput", "task_output":
		return "Task output"
	}
	if variant != "" {
		return variant
	}
	cmd := strings.TrimSpace(st.Command)
	if cmd == "" && rawInput != nil {
		if s, ok := rawInput["command"].(string); ok {
			cmd = strings.TrimSpace(s)
		}
	}
	if cmd != "" {
		if len(cmd) <= 80 {
			return cmd
		}
		return cmd[:77] + "..."
	}
	return strings.TrimSpace(st.Title)
}

func extractExitCode(m map[string]any) (int, bool) {
	for _, key := range []string{"exit_code", "exitCode", "code"} {
		switch v := m[key].(type) {
		case float64:
			if v == float64(int(v)) {
				return int(v), true
			}
		case int:
			return v, true
		}
	}
	return 0, false
}

func IsPlanMarkdownPath(rawPath, homeDir string, env map[string]string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(rawPath), `\`, "/")
	if normalized == "" || strings.Contains(normalized, "/../") || strings.HasPrefix(normalized, "../") || strings.HasSuffix(normalized, "/..") {
		return false
	}
	win32 := runtime.GOOS == "windows"
	haystack := normalized
	if win32 {
		haystack = strings.ToLower(haystack)
	}
	if !strings.HasSuffix(haystack, "/plan.md") {
		return false
	}

	prefixes := make([]string, 0, 8)
	addPrefix := func(root string, nested bool) {
		r := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(root), `\`, "/"), "/")
		if r == "" {
			return
		}
		if nested {
			prefixes = append(prefixes, r+"/.grok/sessions/")
		} else {
			prefixes = append(prefixes, r+"/sessions/")
		}
	}
	addPrefix(homeDir, true)
	addPrefix("~", true)
	addPrefix(env["HOME"], true)
	addPrefix(env["USERPROFILE"], true)
	addPrefix("/tmp/mock-home", true)
	if grokHome := env["GROK_HOME"]; grokHome != "" {
		addPrefix(grokHome, false)
		addPrefix(grokHome, true)
	}

	for _, prefix := range prefixes {
		needle := prefix
		if win32 {
			needle = strings.ToLower(needle)
		}
		if strings.HasPrefix(haystack, needle) {
			rest := haystack[len(needle):]
			if rest != "plan.md" && strings.HasSuffix(rest, "plan.md") {
				return true
			}
		}
	}
	if win32 {
		return canonicalHomeGrokSessionPathPatternFold.MatchString(haystack)
	}
	return canonicalHomeGrokSessionPathPattern.MatchString(haystack)
}

func ExtractPlanMarkdownFromToolCall(state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope, homeDir string, env map[string]string) (string, bool) {
	if state == nil {
		return "", false
	}
	sawPlanWrite := false
	if rawInput, ok := state.RawInput.(map[string]any); ok {
		filePath, _ := rawInput["file_path"].(string)
		if filePath == "" {
			filePath, _ = rawInput["path"].(string)
		}
		if content, ok := rawInput["content"].(string); ok && IsPlanMarkdownPath(filePath, homeDir, env) {
			sawPlanWrite = true
			if trimmed := strings.TrimSpace(content); trimmed != "" {
				return trimmed, true
			}
		}
	}
	for _, diff := range state.Diffs {
		if IsPlanMarkdownPath(diff.Path, homeDir, env) {
			sawPlanWrite = true
			if trimmed := strings.TrimSpace(diff.NewText); trimmed != "" {
				return trimmed, true
			}
		}
	}
	if upd != nil {
		for _, item := range upd.ToolItems {
			if item.Type == "diff" && IsPlanMarkdownPath(item.Path, homeDir, env) {
				sawPlanWrite = true
				if trimmed := strings.TrimSpace(item.NewText); trimmed != "" {
					return trimmed, true
				}
			}
		}
	}
	if sawPlanWrite {
		return "", true
	}
	return "", false
}
