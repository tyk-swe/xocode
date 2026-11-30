package antigravity

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	DefaultModelSentinel = "antigravity-default"
	T3MCPServerName      = "t3-code"
	ToolSearchName       = "tool_search"
	ToolCallName         = "tool_call"

	SecurityWarningMetaKey = "agy.security.warning"
	warningTextLimit       = 512
	toolTextLimit          = 8_000
	toolTextTruncated      = "[Earlier output truncated]\n\n"
	commandLineTruncated   = "\n\n[Command truncated]"
	questionLabelLimit     = 512

	MaxImageAttachmentBytes = 10 * 1024 * 1024
	MaxAudioAttachmentBytes = 20 * 1024 * 1024
	MaxTextAttachmentBytes  = 1 * 1024 * 1024
	MaxTotalAttachmentBytes = 50 * 1024 * 1024
)

var (
	t3MCPTitlePattern      = regexp.MustCompile(`^Run mcp_t3-code_([A-Za-z0-9_]+)\??$`)
	proxiedMCPTitlePattern = regexp.MustCompile(`^MCP Tool ([A-Za-z0-9_]+)\??$`)
	askQuestionIDPattern   = regexp.MustCompile(`^q(\d+)$`)
	mcpTitlePrefixPattern  = regexp.MustCompile(`(?i)^(?:Run |Running )?(?:mcp[-_]{1,2})?(t3[-_]code[-_]direct|t3-code|t3_code|t3code)(?:__|[-_.:/ ])([A-Za-z0-9_]+)\??$`)
)

var t3MCPToolNames = map[string]struct{}{
	"link_pull_request": {}, "link_pull_requests": {}, "unlink_pull_request": {}, "unlink_pull_requests": {},
	"list_thread_pull_requests": {}, "watch_pull_request": {}, "unwatch_pull_request": {},
	"write_pull_request_guides": {}, "read_pull_request_guide": {},
	"list_issues": {}, "read_issue": {}, "create_issue": {}, "comment_on_issue": {},
	"set_issue_state": {}, "link_issue": {}, "unlink_issue": {}, "list_thread_issues": {},
	"pull_request_read": {}, "pull_request_list": {}, "pull_request_create": {}, "pull_request_update": {},
	"pull_request_respond": {}, "pull_request_review": {}, "ci_logs": {}, "ci_rerun": {}, "pull_request_merge": {},
	"orchestrator_capabilities": {}, "delegate_task": {}, "task_status": {}, "task_cancel": {},
	"schedule_task": {}, "list_scheduled_tasks": {}, "update_scheduled_task": {}, "delete_scheduled_task": {},
	"request_secret": {}, "create_threads": {}, "t3_thread_start": {}, "t3_thread_list": {},
	"t3_thread_read": {}, "t3_thread_send": {}, "t3_thread_wait": {}, "t3_workflow_stop": {},
	"t3_background_wait": {}, "t3_thread_interrupt": {}, "t3_worktree_handoff": {}, "t3_worktree_status": {},
	"preview_status": {}, "preview_open": {}, "preview_navigate": {}, "preview_dialog": {},
	"preview_snapshot": {}, "preview_act": {}, "preview_click": {}, "preview_press": {},
	"preview_type": {}, "preview_hover": {}, "preview_select": {}, "preview_drag": {},
	"preview_upload": {}, "preview_scroll": {}, "preview_resize": {}, "preview_evaluate": {},
	"preview_wait_for": {}, "preview_set_appearance": {}, "preview_recording_start": {}, "preview_recording_stop": {},
	"device_list": {}, "device_open": {}, "device_screenshot": {}, "device_close": {},
	"run_scheduled_task_now": {}, "t3_queue": {}, "t3_pending_request": {}, "t3_workflow": {},
	"t3_submit_output": {}, "t3_queue_list": {}, "t3_queue_read": {}, "t3_queue_edit": {},
	"t3_queue_cancel": {}, "t3_queue_reorder": {}, "t3_queue_promote_to_steer": {},
	"t3_pending_request_list": {}, "t3_pending_request_read": {}, "t3_pending_request_respond": {},
	"t3_thread_configuration": {}, "t3_thread_configure": {}, "t3_thread_transfer": {}, "t3_thread_fork": {},
	"t3_thread_merge_back": {}, "t3_thread_search": {}, "t3_thread_transfers": {}, "t3_thread_organize": {},
	"t3_thread_update": {}, "t3_worktree_list": {}, "t3_preview_list": {}, "t3_preview_close": {},
	"t3_environment_read": {}, "t3_thread_handoff": {}, "t3_environment_links": {}, "t3_environment_link": {},
	"t3_environment_unlink": {}, "t3_environment_preferences_update": {}, "t3_theme_read": {}, "t3_theme_set": {},
	"t3_thread_launch": {}, "t3_thread_import": {}, "t3_project_list": {}, "t3_project_read": {},
	"t3_project_create": {}, "t3_project_update": {}, "t3_project_delete": {}, "t3_project_clone": {},
	"t3_attachment_prepare_upload": {}, "t3_attachment_discard": {}, "t3_thread_send_attachments": {},
	"html_preview": {}, "html_render": {}, "send_to_user": {},
}

var imageMIMETypes = map[string]struct{}{
	"image/bmp":  {},
	"image/jpeg": {},
	"image/png":  {},
	"image/webp": {},
}

var audioMIMETypes = map[string]struct{}{
	"audio/aac":   {},
	"audio/flac":  {},
	"audio/mp3":   {},
	"audio/mpeg":  {},
	"audio/mp4":   {},
	"audio/m4a":   {},
	"audio/x-m4a": {},
	"audio/ogg":   {},
	"audio/wav":   {},
	"audio/x-wav": {},
	"audio/webm":  {},
}

var textMIMETypes = map[string]struct{}{
	"application/json":       {},
	"application/ld+json":    {},
	"application/javascript": {},
	"application/typescript": {},
	"application/xml":        {},
	"application/yaml":       {},
	"application/x-yaml":     {},
	"application/x-sh":       {},
}

var textFileExtensions = map[string]struct{}{
	".txt": {}, ".md": {}, ".mdx": {}, ".json": {}, ".jsonl": {}, ".yaml": {}, ".yml": {}, ".toml": {},
	".xml": {}, ".csv": {}, ".tsv": {}, ".js": {}, ".jsx": {}, ".mjs": {}, ".cjs": {}, ".ts": {}, ".tsx": {},
	".html": {}, ".css": {}, ".scss": {}, ".less": {}, ".py": {}, ".rs": {}, ".go": {}, ".java": {}, ".kt": {},
	".swift": {}, ".c": {}, ".h": {}, ".cc": {}, ".cpp": {}, ".hpp": {}, ".cs": {}, ".rb": {}, ".php": {},
	".sh": {}, ".bash": {}, ".zsh": {}, ".sql": {}, ".graphql": {}, ".svelte": {}, ".vue": {}, ".log": {},
	".diff": {}, ".patch": {}, ".ini": {}, ".conf": {},
}

var clientReadTitles = map[string]struct{}{
	"Running client_view_file": {},
	"Run client_view_file?":    {},
}

func PermissionMode(mode domain.RuntimeMode) string {
	switch mode {
	case domain.RuntimeModeFullAccess:
		return "yolo"
	case domain.RuntimeModeAutoAcceptEdits:
		return "auto_edit"
	case domain.RuntimeModeAuto:
		return "auto"
	default:
		return "default"
	}
}

func SessionMode(modeID string, modeState *acp.SessionModeState) string {
	if modeID == "auto" {
		if modeState != nil {
			for _, m := range modeState.AvailableModes {
				if m.ID == "auto" {
					return "auto"
				}
			}
		}
		return "default"
	}
	if modeID == "yolo" || modeID == "auto_edit" {
		return "default"
	}
	return modeID
}

func RuntimeModeForSessionMode(modeID string) (domain.RuntimeMode, bool) {
	switch modeID {
	case "yolo":
		return domain.RuntimeModeFullAccess, true
	case "auto_edit":
		return domain.RuntimeModeAutoAcceptEdits, true
	case "auto":
		return domain.RuntimeModeAuto, true
	case "default":
		return domain.RuntimeModeApprovalRequired, true
	default:
		return "", false
	}
}

func isT3MCPTool(tool string, args map[string]any) bool {
	if _, ok := t3MCPToolNames[tool]; ok || tool == ToolSearchName {
		return true
	}
	if tool != ToolCallName {
		return false
	}
	target, _ := args["name"].(string)
	target = strings.TrimSpace(target)
	if target == "" || target == ToolCallName || target == ToolSearchName {
		return false
	}
	_, ok := t3MCPToolNames[target]
	return ok
}

func IsT3MCPRequest(req acp.RequestPermissionRequest) bool {
	title := ""
	if req.ToolCall.Title != nil {
		title = strings.TrimSpace(*req.ToolCall.Title)
	}
	rawInput, _ := req.ToolCall.RawInput.(map[string]any)

	if m := proxiedMCPTitlePattern.FindStringSubmatch(title); m != nil {
		proxiedTool := m[1]
		if rawInput == nil {
			return false
		}
		srv, _ := rawInput["ServerName"].(string)
		tn, _ := rawInput["ToolName"].(string)
		args, _ := rawInput["Arguments"].(map[string]any)
		return srv == T3MCPServerName && tn == proxiedTool && isT3MCPTool(proxiedTool, args)
	}

	if rawInput != nil {
		if _, hasCmdLine := rawInput["CommandLine"].(string); hasCmdLine {
			return false
		}
	}
	if m := t3MCPTitlePattern.FindStringSubmatch(title); m != nil {
		return isT3MCPTool(m[1], rawInput)
	}
	return false
}

func PermissionDisposition(policy acp.PolicyContext, req acp.RequestPermissionRequest) acp.PermissionDisposition {
	disp := acp.EvaluateClientPermissionDisposition(policy, req)
	if disp == acp.DispositionDeny {
		return acp.DispositionDeny
	}
	if (policy.RuntimeMode == domain.RuntimeModeAuto || policy.RuntimeMode == domain.RuntimeModeAutoAcceptEdits) &&
		(policy.ApprovalPolicy == "" || policy.ApprovalPolicy == domain.ApprovalPolicyNever) &&
		IsT3MCPRequest(req) {
		return acp.DispositionAllow
	}
	if policy.RuntimeMode == domain.RuntimeModeAuto {
		return acp.DispositionAsk
	}
	return disp
}

func IsUserInputRequest(req acp.RequestPermissionRequest) bool {
	return strings.HasPrefix(req.ToolCall.ToolCallID, "interaction_")
}

func SecurityWarning(opt acp.PermissionOption) string {
	if opt.Meta == nil {
		return ""
	}
	warningObj, ok := opt.Meta[SecurityWarningMetaKey].(map[string]any)
	if !ok {
		return ""
	}
	text, _ := warningObj["message"].(string)
	text = strings.TrimSpace(text)
	if text == "" {
		text, _ = warningObj["title"].(string)
		text = strings.TrimSpace(text)
	}
	if text == "" {
		return ""
	}
	return boundQuestionText(text, warningTextLimit)
}

func ApprovalOptions(req acp.RequestPermissionRequest) []domain.ApprovalOption {
	if IsUserInputRequest(req) {
		return nil
	}
	findKind := func(kind acp.PermissionOptionKind) (acp.PermissionOption, bool) {
		for _, opt := range req.Options {
			if opt.Kind == kind && strings.TrimSpace(opt.OptionID) != "" {
				return opt, true
			}
		}
		return acp.PermissionOption{}, false
	}

	opts := make([]domain.ApprovalOption, 0, 4)
	if _, ok := findKind(acp.PermissionAllowOnce); ok {
		opts = append(opts, domain.ApprovalOption{
			Decision: domain.ApprovalAccept,
			Label:    "Allow once",
		})
	}
	if always, ok := findKind(acp.PermissionAllowAlways); ok {
		opts = append(opts, domain.ApprovalOption{
			Decision: domain.ApprovalAcceptForSession,
			Label:    "Allow for this thread",
			Warning:  SecurityWarning(always),
		})
	}
	if _, ok := findKind(acp.PermissionRejectOnce); ok {
		opts = append(opts, domain.ApprovalOption{
			Decision: domain.ApprovalDecline,
			Label:    "Deny",
		})
	}
	opts = append(opts, domain.ApprovalOption{
		Decision: domain.ApprovalCancel,
		Label:    "Cancel",
	})
	return opts
}

func ExtractUserInputQuestion(req acp.RequestPermissionRequest) *domain.UserInputQuestion {
	if !IsUserInputRequest(req) || len(req.Options) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(req.Options))
	opts := make([]domain.UserInputQuestionOption, 0, len(req.Options))
	for _, o := range req.Options {
		if strings.TrimSpace(o.OptionID) == "" {
			return nil
		}
		if _, dup := seen[o.OptionID]; dup {
			return nil
		}
		seen[o.OptionID] = struct{}{}
		lbl := questionLabel(o)
		opts = append(opts, domain.UserInputQuestionOption{
			Value:       o.OptionID,
			Label:       lbl,
			Description: lbl,
		})
	}
	questionText := "Choose an option."
	if req.ToolCall.Title != nil && strings.TrimSpace(*req.ToolCall.Title) != "" {
		questionText = strings.TrimSpace(*req.ToolCall.Title)
	}
	return &domain.UserInputQuestion{
		ID:                req.ToolCall.ToolCallID,
		Header:            "Question",
		Question:          boundQuestionText(questionText, toolTextLimit),
		MultiSelect:       false,
		AllowCustomAnswer: false,
		Options:           opts,
	}
}

func MakeUserInputResponse(req acp.RequestPermissionRequest, answers domain.UserInputAnswers) (acp.RequestPermissionResponse, bool) {
	if ExtractUserInputQuestion(req) == nil {
		return acp.RequestPermissionResponse{}, false
	}
	raw, exists := answers[req.ToolCall.ToolCallID]
	if !exists {
		return acp.RequestPermissionResponse{}, false
	}
	var value string
	switch v := raw.(type) {
	case string:
		value = v
	case []string:
		if len(v) != 1 {
			return acp.RequestPermissionResponse{}, false
		}
		value = v[0]
	case []any:
		if len(v) != 1 {
			return acp.RequestPermissionResponse{}, false
		}
		s, ok := v[0].(string)
		if !ok {
			return acp.RequestPermissionResponse{}, false
		}
		value = s
	default:
		return acp.RequestPermissionResponse{}, false
	}

	for _, opt := range req.Options {
		if opt.OptionID == value {
			return acp.SelectedPermissionResponse(opt.OptionID), true
		}
	}
	var labelMatch *acp.PermissionOption
	for i := range req.Options {
		if questionLabel(req.Options[i]) == value {
			if labelMatch != nil {
				return acp.RequestPermissionResponse{}, false
			}
			labelMatch = &req.Options[i]
		}
	}
	if labelMatch != nil {
		return acp.SelectedPermissionResponse(labelMatch.OptionID), true
	}
	return acp.RequestPermissionResponse{}, false
}

func ExtractElicitationForm(req acp.CreateElicitationRequest) *acp.ElicitationQuestionForm {
	if req.Mode != "" && req.Mode != "form" {
		return nil
	}
	schemaMap, ok := req.RequestedSchema.(map[string]any)
	if !ok {
		return nil
	}
	properties, ok := schemaMap["properties"].(map[string]any)
	if !ok {
		return nil
	}
	parsed, ok := acp.ParseElicitationForm(req.RequestedSchema, req.Message, false)
	if !ok {
		return nil
	}

	multiSelectValues := make(map[string]map[string]struct{})
	folded := make(map[string]struct{})
	for _, q := range parsed.Questions {
		if !q.MultiSelect {
			continue
		}
		otherKey := q.ID + "_other"
		if isOtherTextField(properties[otherKey]) {
			vals := make(map[string]struct{}, len(q.Options))
			for _, opt := range q.Options {
				v := opt.Value
				if v == "" {
					v = opt.Label
				}
				vals[v] = struct{}{}
			}
			multiSelectValues[q.ID] = vals
			folded[otherKey] = struct{}{}
		}
	}

	visible := make([]domain.UserInputQuestion, 0, len(parsed.Questions)-len(folded))
	allQN := true
	for _, q := range parsed.Questions {
		if _, skip := folded[q.ID]; skip {
			continue
		}
		if !askQuestionIDPattern.MatchString(q.ID) {
			allQN = false
		}
		visible = append(visible, q)
	}

	if allQN && len(visible) > 1 {
		sort.Slice(visible, func(i, j int) bool {
			li, _ := strconv.Atoi(visible[i].ID[1:])
			lj, _ := strconv.Atoi(visible[j].ID[1:])
			return li < lj
		})
	}

	questions := make([]domain.UserInputQuestion, len(visible))
	for i, q := range visible {
		cp := q
		if _, isMulti := multiSelectValues[cp.ID]; isMulti {
			cp.AllowCustomAnswer = true
		}
		if field, ok := properties[cp.ID].(map[string]any); ok {
			title, _ := field["title"].(string)
			desc, _ := field["description"].(string)
			if strings.TrimSpace(desc) == "" && strings.TrimSpace(title) != "" {
				cp.Header = fmt.Sprintf("Question %d", i+1)
				cp.Question = strings.TrimSpace(title)
			}
		}
		questions[i] = cp
	}

	return &acp.ElicitationQuestionForm{
		Questions: questions,
		Respond: func(answers domain.UserInputAnswers) acp.CreateElicitationResponse {
			prepared := make(domain.UserInputAnswers, len(answers)+len(multiSelectValues))
			for k, v := range answers {
				prepared[k] = v
			}
			for id, allowed := range multiSelectValues {
				ans, exists := answers[id]
				if !exists {
					continue
				}
				var extra []string
				var selected []string
				switch v := ans.(type) {
				case string:
					if strings.TrimSpace(v) != "" {
						extra = []string{v}
					}
				case []string:
					for _, item := range v {
						if _, ok := allowed[item]; ok {
							selected = append(selected, item)
						} else {
							extra = append(extra, item)
						}
					}
				case []any:
					for _, raw := range v {
						s, ok := raw.(string)
						if !ok {
							continue
						}
						if _, ok := allowed[s]; ok {
							selected = append(selected, s)
						} else {
							extra = append(extra, s)
						}
					}
				}
				if len(extra) == 0 {
					continue
				}
				if len(selected) > 0 {
					prepared[id] = selected
				} else {
					delete(prepared, id)
				}
				prepared[id+"_other"] = strings.Join(extra, "\n")
			}

			content, valid := parsed.Content(prepared)
			if !valid {
				return acp.CreateElicitationResponse{Action: "cancel"}
			}
			return acp.CreateElicitationResponse{Action: "accept", Content: content}
		},
	}
}

func isOtherTextField(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	typ, _ := m["type"].(string)
	title, _ := m["title"].(string)
	return typ == "string" && title == "Other"
}

func StripT3MCPToolSummary(upd *acp.SessionUpdateEnvelope) any {
	rawMap, ok := upd.RawInput.(map[string]any)
	if !ok || rawMap == nil {
		return upd.RawInput
	}
	if upd.Title != nil && strings.TrimSpace(*upd.Title) != "" {
		if !isT3MCPToolUpdate(strings.TrimSpace(*upd.Title), rawMap) {
			return upd.RawInput
		}
	}
	return stripToolSummaryMap(rawMap)
}

func isT3MCPToolUpdate(title string, rawInput map[string]any) bool {
	if m := proxiedMCPTitlePattern.FindStringSubmatch(title); m != nil {
		srv, _ := rawInput["ServerName"].(string)
		return srv == T3MCPServerName
	}
	if m := mcpTitlePrefixPattern.FindStringSubmatch(title); m != nil {
		_, ok := t3MCPToolNames[m[2]]
		return ok || m[2] == ToolSearchName || m[2] == ToolCallName
	}
	return false
}

func stripToolSummaryMap(m map[string]any) map[string]any {
	next := stripProxyArgsToolSummary(m)
	if args, ok := next["Arguments"].(map[string]any); ok {
		stripped := stripProxyArgsToolSummary(args)
		next = cloneMap(next)
		next["Arguments"] = stripped
	}
	return next
}

func stripProxyArgsToolSummary(m map[string]any) map[string]any {
	out := omitKey(m, "toolSummary")
	if _, hasName := out["name"].(string); hasName {
		if args, ok := out["arguments"].(map[string]any); ok {
			if _, hasTS := args["toolSummary"]; hasTS {
				out = cloneMap(out)
				out["arguments"] = omitKey(args, "toolSummary")
			}
		}
	}
	return out
}

func omitKey(m map[string]any, key string) map[string]any {
	if _, exists := m[key]; !exists {
		return m
	}
	out := make(map[string]any, len(m)-1)
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

type UpdateStepsTracker struct {
	mu    sync.Mutex
	calls map[string]struct{}
}

func NewUpdateStepsTracker() *UpdateStepsTracker {
	return &UpdateStepsTracker{calls: make(map[string]struct{})}
}

func (u *UpdateStepsTracker) Transform(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
	if upd == nil || (upd.SessionUpdate != "tool_call" && upd.SessionUpdate != "tool_call_update") {
		return notif, upd
	}
	key := notif.SessionID + "\x00" + upd.ToolCallID
	u.mu.Lock()
	if upd.Title != nil && *upd.Title == "Run update_steps" && (upd.Kind == nil || *upd.Kind == "" || *upd.Kind == "other") {
		u.calls[key] = struct{}{}
	}
	_, tracked := u.calls[key]
	if tracked && upd.Status != nil && (*upd.Status == "completed" || *upd.Status == "failed") {
		delete(u.calls, key)
	}
	u.mu.Unlock()

	if !tracked {
		return notif, upd
	}
	entries := extractUpdateStepsEntries(upd.RawInput)
	if entries == nil {
		return notif, nil
	}
	return notif, &acp.SessionUpdateEnvelope{
		SessionUpdate: "plan",
		Entries:       entries,
	}
}

func extractUpdateStepsEntries(rawInput any) []acp.PlanEntry {
	m, ok := rawInput.(map[string]any)
	if !ok {
		return nil
	}
	rawSteps, ok := m["steps"].([]any)
	if !ok {
		return nil
	}
	entries := make([]acp.PlanEntry, 0, len(rawSteps))
	for _, raw := range rawSteps {
		step, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		title, ok := step["title"].(string)
		if !ok {
			continue
		}
		status := "pending"
		if s, ok := step["status"].(string); ok && s != "" {
			if s == "done" {
				status = "completed"
			} else {
				status = s
			}
		}
		entries = append(entries, acp.PlanEntry{
			Content:  title,
			Priority: "medium",
			Status:   status,
		})
	}
	return entries
}

type readOutcome string

const (
	readOutcomeServed  readOutcome = "served"
	readOutcomeRefused readOutcome = "refused"
)

type openReadRecord struct {
	toolCallID string
	path       string
	sessionID  string
	outcome    readOutcome
}

type earlyReadOutcome struct {
	path    string
	outcome readOutcome
}

type ReadRepair struct {
	mu            sync.Mutex
	order         []string
	openReads     map[string]*openReadRecord
	earlyOutcomes []earlyReadOutcome
}

func NewReadRepair() *ReadRepair {
	return &ReadRepair{
		openReads: make(map[string]*openReadRecord),
	}
}

func (r *ReadRepair) Reset() {
	r.mu.Lock()
	r.order = nil
	r.openReads = make(map[string]*openReadRecord)
	r.earlyOutcomes = nil
	r.mu.Unlock()
}

func (r *ReadRepair) Attempted(path string, served bool) (sessionID, toolCallID string, completed bool) {
	outcome := readOutcomeRefused
	if served {
		outcome = readOutcomeServed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.order {
		rec := r.openReads[id]
		if rec == nil || rec.path != path || rec.outcome != "" {
			continue
		}
		rec.outcome = outcome
		if served {
			return rec.sessionID, rec.toolCallID, true
		}
		return "", "", false
	}
	r.earlyOutcomes = append(r.earlyOutcomes, earlyReadOutcome{path: path, outcome: outcome})
	return "", "", false
}

func (r *ReadRepair) Repair(notif acp.SessionNotification, upd *acp.SessionUpdateEnvelope) (acp.SessionNotification, *acp.SessionUpdateEnvelope) {
	if upd == nil || (upd.SessionUpdate != "tool_call" && upd.SessionUpdate != "tool_call_update") {
		return notif, upd
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if readPath := clientReadPath(upd); readPath != "" {
		if _, exists := r.openReads[upd.ToolCallID]; !exists {
			var outcome readOutcome
			for i, entry := range r.earlyOutcomes {
				if entry.path == readPath {
					outcome = entry.outcome
					r.earlyOutcomes = append(r.earlyOutcomes[:i], r.earlyOutcomes[i+1:]...)
					break
				}
			}
			r.order = append(r.order, upd.ToolCallID)
			r.openReads[upd.ToolCallID] = &openReadRecord{
				toolCallID: upd.ToolCallID,
				path:       readPath,
				sessionID:  notif.SessionID,
				outcome:    outcome,
			}
		}
	}

	rec := r.openReads[upd.ToolCallID]
	status := ""
	if upd.Status != nil {
		status = *upd.Status
	}
	if status == "pending" || status == "in_progress" {
		if rec != nil && rec.outcome == readOutcomeServed {
			cp := *upd
			completed := "completed"
			cp.Status = &completed
			return notif, &cp
		}
		return notif, upd
	}
	if status != "completed" && status != "failed" {
		return notif, upd
	}
	delete(r.openReads, upd.ToolCallID)
	if status == "completed" || rec == nil || rec.outcome != readOutcomeServed {
		return notif, upd
	}
	cp := *upd
	completed := "completed"
	cp.Status = &completed
	cp.RawOutput = nil
	return notif, &cp
}

func clientReadPath(upd *acp.SessionUpdateEnvelope) string {
	if upd.Title == nil {
		return ""
	}
	if _, ok := clientReadTitles[*upd.Title]; !ok {
		return ""
	}
	if len(upd.Locations) > 0 && upd.Locations[0].Path != "" {
		return upd.Locations[0].Path
	}
	if m, ok := upd.RawInput.(map[string]any); ok {
		if p, ok := m["absolute_path"].(string); ok && p != "" {
			return p
		}
	}
	return ""
}

func NormalizeToolCall(state *acp.ToolCallState, upd *acp.SessionUpdateEnvelope) *acp.ToolCallState {
	if state == nil {
		return nil
	}
	cp := *state
	if rawMap, ok := cp.RawInput.(map[string]any); ok {
		for _, k := range []string{"CommandLine", "command_line", "commandLine", "command"} {
			if cmd, ok := rawMap[k].(string); ok && strings.TrimSpace(cmd) != "" {
				cp.Command = boundCommandLine(strings.TrimSpace(cmd), toolTextLimit)
				break
			}
		}
	}
	if outMap, ok := cp.RawOutput.(map[string]any); ok {
		if cp.Command == "" {
			for _, k := range []string{"commandLine", "command_line"} {
				if cmd, ok := outMap[k].(string); ok && strings.TrimSpace(cmd) != "" {
					cp.Command = boundCommandLine(strings.TrimSpace(cmd), toolTextLimit)
					break
				}
			}
		}
		for _, k := range []string{"combinedOutput", "combined_output"} {
			if out, ok := outMap[k].(string); ok && out != "" {
				cp.Output = boundText(out, toolTextLimit)
				break
			}
		}
	}
	if cp.Kind == "" && cp.Command != "" {
		cp.Kind = "execute"
	}
	if cp.Title != "" {
		cp.Title = boundText(cp.Title, toolTextLimit)
	}
	return &cp
}

func BuildPromptBlocks(
	text string,
	attachments []domain.ChatAttachment,
	caps *acp.PromptCapabilities,
) ([]acp.ContentBlock, error) {
	blocks := make([]acp.ContentBlock, 0, 1+len(attachments))
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		blocks = append(blocks, acp.ContentBlock{Type: "text", Text: trimmed})
	}

	var totalBytes int64
	for _, att := range attachments {
		mimeType := strings.ToLower(strings.TrimSpace(strings.SplitN(att.MimeType, ";", 2)[0]))
		_, isImgMIME := imageMIMETypes[mimeType]
		isImage := att.Kind == domain.AttachmentKindImage && isImgMIME
		_, isAudioMIME := audioMIMETypes[mimeType]
		isAudio := att.Kind == domain.AttachmentKindFile && isAudioMIME
		isPDF := att.Kind == domain.AttachmentKindFile && mimeType == "application/pdf"
		_, isTextMIME := textMIMETypes[mimeType]
		_, isTextExt := textFileExtensions[strings.ToLower(filepath.Ext(att.Name))]
		isTextFile := att.Kind == domain.AttachmentKindFile && (strings.HasPrefix(mimeType, "text/") || isTextMIME || isTextExt)

		pathOnly := false
		if att.Kind == domain.AttachmentKindImage {
			pathOnly = !isImage || caps == nil || !caps.Image
		} else if att.Kind == domain.AttachmentKindFile {
			if isAudio {
				pathOnly = caps == nil || !caps.Audio
			} else {
				pathOnly = !(isPDF || isTextFile) || caps == nil || !caps.EmbeddedContext
			}
		}

		if strings.TrimSpace(att.Path) == "" {
			return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Invalid attachment '%s'.", att.Name))
		}
		info, err := os.Stat(att.Path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Could not read attachment '%s'.", att.Name))
		}
		if pathOnly {
			continue
		}

		size := info.Size()
		var limit int64
		switch {
		case isImage:
			limit = MaxImageAttachmentBytes
		case isAudio:
			limit = MaxAudioAttachmentBytes
		case isPDF:
			limit = MaxTotalAttachmentBytes
		default:
			limit = MaxTextAttachmentBytes
		}

		if att.Kind == domain.AttachmentKindFile && (size > limit || totalBytes+size > MaxTotalAttachmentBytes) {
			continue
		}
		totalBytes += size
		if size > limit || totalBytes > MaxTotalAttachmentBytes {
			return nil, acp.NewRPCError(
				acp.ErrCodeInvalidParams,
				fmt.Sprintf("Image '%s' is too large. Antigravity accepts images up to 10 MiB and 50 MiB of native attachments per message.", att.Name),
			)
		}

		absPath, err := filepath.Abs(att.Path)
		if err != nil {
			return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Invalid attachment '%s'.", att.Name))
		}
		fileURI := (&url.URL{Scheme: "file", Path: filepath.ToSlash(absPath)}).String()

		if isPDF {
			blocks = append(blocks, acp.ContentBlock{
				Type:     "resource_link",
				URI:      fileURI,
				Name:     att.Name,
				MimeType: mimeType,
			})
			continue
		}

		data, err := readBoundedFile(att.Path, limit+1)
		if err != nil {
			return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Could not read attachment '%s'.", att.Name))
		}
		totalBytes += int64(len(data)) - size
		if int64(len(data)) > limit || totalBytes > MaxTotalAttachmentBytes {
			return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Attachment '%s' changed while being read and is too large.", att.Name))
		}

		if isImage {
			detected := sniffImageMIME(data)
			if detected == "" {
				detected = mimeType
			}
			blocks = append(blocks, acp.ContentBlock{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(data),
				MimeType: detected,
			})
		} else if isAudio {
			blocks = append(blocks, acp.ContentBlock{
				Type:     "audio",
				Data:     base64.StdEncoding.EncodeToString(data),
				MimeType: mimeType,
			})
		} else {
			decoded, ok := decodeTextAttachment(data)
			if !ok || strings.ContainsRune(decoded, '\x00') {
				totalBytes -= int64(len(data))
				continue
			}
			blocks = append(blocks, acp.ContentBlock{
				Type: "resource",
				Resource: &acp.EmbeddedResource{
					URI:      fileURI,
					MimeType: mimeType,
					Text:     decoded,
				},
			})
		}
	}

	if len(blocks) == 0 {
		return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, "A turn requires text or supported attachments.")
	}
	return blocks, nil
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func sniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "image/bmp"
	default:
		return ""
	}
}

func decodeTextAttachment(data []byte) (string, bool) {
	if len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe {
		return decodeUTF16(data[2:], true)
	}
	if len(data) >= 2 && data[0] == 0xfe && data[1] == 0xff {
		return decodeUTF16(data[2:], false)
	}
	if !utf8.Valid(data) {
		return "", false
	}
	return string(data), true
}

func decodeUTF16(data []byte, littleEndian bool) (string, bool) {
	if len(data)%2 != 0 {
		return "", false
	}
	u16 := make([]uint16, len(data)/2)
	for i := range u16 {
		if littleEndian {
			u16[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
		} else {
			u16[i] = uint16(data[2*i])<<8 | uint16(data[2*i+1])
		}
	}
	runes := utf16.Decode(u16)
	return string(runes), true
}

func questionLabel(opt acp.PermissionOption) string {
	text := strings.TrimSpace(opt.Name)
	if text == "" {
		text = opt.OptionID
	}
	return boundQuestionText(text, questionLabelLimit)
}

func boundQuestionText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	if limit <= 3 {
		return text[:limit]
	}
	cut := limit - 3
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

func boundText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	tail := text[len(text)-limit:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return toolTextTruncated + tail
}

func boundCommandLine(text string, limit int) string {
	if len(text) <= limit || (len(text) <= limit+len(commandLineTruncated) && strings.HasSuffix(text, commandLineTruncated)) {
		return text
	}
	head := text[:limit]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head + commandLineTruncated
}

func ModelOptions(configOptions []acp.SessionConfigOption) []acp.SessionConfigSelectOption {
	for _, opt := range configOptions {
		if opt.EffectiveID() == "model" || opt.Category == "model" {
			if opt.Type == "select" {
				return opt.SelectChoices()
			}
			return nil
		}
	}
	return nil
}

func ThinkingConfig(configOptions []acp.SessionConfigOption) *acp.SessionConfigOption {
	for i := range configOptions {
		if configOptions[i].Category == "thought_level" && configOptions[i].Type == "select" {
			cp := configOptions[i]
			return &cp
		}
	}
	return nil
}

func legacyModelFamily(configOptions []acp.SessionConfigOption, model string) string {
	best := ""
	for _, opt := range ModelOptions(configOptions) {
		if strings.HasPrefix(model, opt.Value+"-") && len(opt.Value) > len(best) {
			best = opt.Value
		}
	}
	return best
}

func ResolveModelToSet(configOptions []acp.SessionConfigOption, requested, defaultModel string) (resolved string, explicit bool, current string) {
	for _, opt := range configOptions {
		if opt.EffectiveID() == "model" || opt.Category == "model" {
			if opt.Type == "select" {
				current = opt.CurrentStringValue()
			}
			break
		}
	}
	trimmed := strings.TrimSpace(requested)
	if trimmed != "" && trimmed != DefaultModelSentinel {
		return trimmed, true, current
	}
	def := strings.TrimSpace(defaultModel)
	if def != "" && def != DefaultModelSentinel {
		for _, opt := range ModelOptions(configOptions) {
			if opt.Value == def {
				return def, false, current
			}
		}
		if legacyModelFamily(configOptions, def) != "" {
			return def, false, current
		}
	}
	return current, false, current
}

func selectOptionIDForDecision(req acp.RequestPermissionRequest, dec domain.ApprovalDecision) (acp.RequestPermissionResponse, bool) {
	switch dec {
	case domain.ApprovalAccept:
		for _, opt := range req.Options {
			if opt.Kind == acp.PermissionAllowOnce && strings.TrimSpace(opt.OptionID) != "" {
				return acp.SelectedPermissionResponse(opt.OptionID), true
			}
		}
	case domain.ApprovalAcceptForSession, domain.ApprovalAcceptAlways:
		for _, opt := range req.Options {
			if opt.Kind == acp.PermissionAllowAlways && strings.TrimSpace(opt.OptionID) != "" {
				return acp.SelectedPermissionResponse(opt.OptionID), true
			}
		}
		for _, opt := range req.Options {
			if opt.Kind == acp.PermissionAllowOnce && strings.TrimSpace(opt.OptionID) != "" {
				return acp.SelectedPermissionResponse(opt.OptionID), true
			}
		}
	case domain.ApprovalDecline:
		return acp.ResolvePermissionDecision(req, "", true), true
	case domain.ApprovalCancel:
		return acp.CancelledPermissionResponse(), true
	}
	for _, opt := range req.Options {
		if opt.OptionID == string(dec) {
			return acp.SelectedPermissionResponse(opt.OptionID), true
		}
	}
	return acp.CancelledPermissionResponse(), false
}
