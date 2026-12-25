package provider

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	CodexAdditionalContextValueMaxBytes = 4000
	DefaultMaxInstructionBytes          = 32 * 1024
)

type InstructionKind string

const (
	InstructionKindGlobal         InstructionKind = "global"
	InstructionKindRepoInline     InstructionKind = "repo_inline"
	InstructionKindRepoGlob       InstructionKind = "repo_glob"
	InstructionKindAgentsMD       InstructionKind = "agents_md"
	InstructionKindAgentsOverride InstructionKind = "agents_override_md"
	InstructionKindClaudeMD       InstructionKind = "claude_md"
)

type InstructionSource struct {
	Tier      string
	Kind      InstructionKind
	Label     string
	Path      string
	Content   string
	Truncated bool
}

func (s InstructionSource) IsNativeForDriver(driver domain.ProviderDriverKind) bool {
	switch driver {
	case domain.DriverClaude:
		return s.Kind == InstructionKindClaudeMD
	case domain.DriverCodex:
		return s.Kind == InstructionKindAgentsMD || s.Kind == InstructionKindAgentsOverride
	default:
		return false
	}
}

type InstructionBundle struct {
	Sources  []InstructionSource
	MaxBytes int
}

type RenderedInstructions struct {
	Text          string
	TotalBytes    int
	IncludedBytes int
	MaxBytes      int
	Truncated     bool
}

func (b InstructionBundle) RenderDetailsForDriver(driver domain.ProviderDriverKind) RenderedInstructions {
	maxBytes := b.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxInstructionBytes
	}
	if len(b.Sources) == 0 {
		return RenderedInstructions{MaxBytes: maxBytes}
	}

	var sections []string
	anySourceTruncated := false
	for _, src := range b.Sources {
		if src.IsNativeForDriver(driver) {
			continue
		}
		body := strings.TrimSpace(src.Content)
		if body == "" {
			continue
		}
		if src.Truncated {
			anySourceTruncated = true
		}
		if label := strings.TrimSpace(src.Label); label != "" {
			sections = append(sections, fmt.Sprintf("## Instructions (%s)\n\n%s", label, body))
		} else {
			sections = append(sections, body)
		}
	}
	if len(sections) == 0 {
		return RenderedInstructions{MaxBytes: maxBytes}
	}

	combined := strings.Join(sections, "\n\n")
	if len(combined) <= maxBytes {
		return RenderedInstructions{
			Text:          combined,
			TotalBytes:    len(combined),
			IncludedBytes: len(combined),
			MaxBytes:      maxBytes,
			Truncated:     anySourceTruncated,
		}
	}

	notice := fmt.Sprintf("\n\n[Instructions truncated at %d bytes (%d bytes total across %d sources).]", maxBytes, len(combined), len(sections))
	budget := maxBytes - len(notice)
	if budget <= 0 {
		trimmed := truncateUTF8Bytes(strings.TrimLeft(notice, "\n"), maxBytes)
		return RenderedInstructions{
			Text:          trimmed,
			TotalBytes:    len(combined),
			IncludedBytes: len(trimmed),
			MaxBytes:      maxBytes,
			Truncated:     true,
		}
	}
	rendered := strings.TrimRight(truncateUTF8Bytes(combined, budget), " \t\r\n") + notice
	return RenderedInstructions{
		Text:          rendered,
		TotalBytes:    len(combined),
		IncludedBytes: len(rendered),
		MaxBytes:      maxBytes,
		Truncated:     true,
	}
}

func (b InstructionBundle) RenderForDriver(driver domain.ProviderDriverKind) string {
	return b.RenderDetailsForDriver(driver).Text
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

const PullRequestLinkingInstructions = `<pull_request_linking>
Link each PR you create, take over, or push to: link_pull_request, or link_pull_requests for several, full URL, every stack layer, as your next call. Host tools don't link for you. If linking fails, say so. Skip PRs you only read or review and PRs named only as background. Call watch_pull_request when asked to monitor or babysit, or when work you were asked to do, such as a merge, still waits on checks or reviews, even after an earlier unwatch. Finish any needed branch update and push first, then watch and end your turn. Otherwise act now or hand back. Delegated children never watch, even if the brief says babysit. After PR work, a child's last line is: PR <full URL>, head <SHA>, checks and reviews <state>. Links and watches persist across pushes. For PR waits, no sleep, loops, gh --watch, Monitor or ScheduleWakeup. Before handback, call unwatch_pull_request on any PR you watch. When pull_request_* tools are listed, use them, not the host CLI such as gh or glab, to read or list PRs, and ci_logs for their checks. In a full-access thread outside plan mode, also use them to open, edit, review, reply on, close, or merge PRs, and ci_rerun for checks. Elsewhere those writes and the issue writes refuse, so use the host CLI and the user approves each one. pull_request_create links for you.
If available, call link_issue for each issue you take on or file, even via CLI; skip issues you only read.
</pull_request_linking>`

const ClaudeBackgroundWaitInstructions = `
### Background work you wait on

To wait for a background command or Monitor you started (tests, a build), call ` + "`xo_background_wait`" + ` with ` + "`taskIds: [\"<id>\"]`" + ` before ending your turn. Do not mark work you leave running, or PRs. Load deferred tools with ToolSearch first.`

const ClaudeSendToUserInstructions = `
### Text the user must read mid-turn

Text you write before a tool call may reach the user only as a one-line summary. When the user must read something in full before your turn ends, such as a draft, a code block, or what a question you're about to ask refers to, send it with ` + "`send_to_user`" + `. Put everything else in your final reply.`

const acpDeferredProxyInstructions = "Deferred xocode tools: only core orchestration tools, `tool_search`, and `tool_call` are declared directly. Use `tool_search` for tools available to this thread and `tool_call({ name, arguments })` to run them. Search by exact name for a missing schema."

const acpMCPFallbackInstructions = "ACP fallback: if the xocode tools are absent and `XOCODE_ACP_MCP_BIN` is present, call them through the terminal: `\"$XOCODE_ACP_MCP_BIN\" acp-mcp-call orchestrator_capabilities '{}'`."

const acpDefaultModeInstructions = `## xocode interaction mode: Default

Prefer making reasonable assumptions and carrying out the user's request. Ask a concise question only when a missing user decision would materially change the result. Treat this mode as active until xocode supplies a different interaction-mode instruction.`

const acpPlanModeInstructions = `## xocode interaction mode: Plan

Investigate with read-only actions and do not edit files or otherwise execute the implementation. Resolve discoverable facts before asking questions. When the requirements are decision complete, return a concrete implementation plan and do not start implementing it. Treat this mode as active until xocode supplies a different interaction-mode instruction.`

func OrchestrationSections(nativeSubagents bool) []string {
	subagentRule := "Use `delegate_task` for subagents, including when the child uses your provider and model. Set `isolation:\"worktree\"` for a separate checkout."
	if nativeSubagents {
		subagentRule = "Subagents: use your native tool when the child uses your provider, a model it offers and no settings beyond yours (Claude `Agent`, `run_in_background:false`; Codex `spawn_agent`, then wait). Use `delegate_task` for another provider's model, user-asked settings, work beyond your native agent slots, a separate checkout (`isolation:\"worktree\"`), or `delegate_task` by name. Background agent: `delegate_task`, never a background `Agent`."
	}
	return []string{
		fmt.Sprintf(`## xocode orchestration

Ordinary coding tasks need no xocode tools.

- %s Workflow only when asked.
- Call `+"`orchestrator_capabilities`"+` once per thread, before the first `+"`delegate_task`"+`. Again only after an error or a user-named provider change. Settings go in `+"`target.options`"+`. Provider or model unavailable: say so. Never switch unasked or fall back to native tools, Workflow or CLIs. Never make a child's checkout in the shell or in `+"`task`"+`.
- For an independent review or re-check use `+"`delegate_task`"+` with the brief, findings and objections. If the user wants the same reviewer, follow up in that delegate's thread with `+"`xo_thread_send`"+` or use the native follow-up tool for a native reviewer. Give an isolated reviewer a reachable commit or a patch including relevant uncommitted and new files. Fix small review findings yourself; start no delegate for them. When told to proceed without a delegate, or to run fewer, `+"`task_cancel`"+` the extras. Start no replacement.
- Follow a running delegate's `+"`next`"+`. Don't poll it (`+"`task_status`"+`, `+"`sleep`"+`, watchers, Monitor, ScheduleWakeup). Stop a delegate run you replace or no longer need with `+"`task_cancel`"+`, never `+"`xo_thread_interrupt`"+` on a `+"`childThreadId`"+`.
- As a subagent or child, do the work yourself. Start no subagents unless your task says to.`, subagentRule),
		`- ` + "`xo_thread_launch`" + ` and ` + "`create_threads`" + ` make new top-level threads, only when the user asks for a new thread. "Subagent", "delegate", and "parallel" never mean one. Worktree thread: set ` + "`workspaceStrategy`" + `. Honor a requested base. Otherwise independent work uses the default branch as ` + "`remote/branch`" + ` with ` + "`startFromOrigin:true`" + `; with no remote, use the local default. Required unpublished commits and dependent work use their local base. Shell worktrees don't bind it, and no checkout setup in its prompt. No ` + "`workspaceStrategy`" + `: project root, not your worktree.
- Given a thread id, ` + "`xo_thread_read`" + ` it before you answer about it. Use the same tool to recover earlier messages after compaction. Include the returned thread link when referring to another thread. Asked to settle a thread, this one too: ` + "`xo_thread_organize`" + `.
- A login, token, PIN, pairing code or sudo password only the user can give: call ` + "`request_secret`" + `, not a chat ask. Not for access you have. Sudo: if ` + "`sudo -n <cmd>`" + ` needs a password, use ` + "`delivery: \"file\"`" + ` and run ` + "`sudo -S -p '' <cmd> < \"$file\"`" + `. Asked only to schedule: ` + "`schedule_task`" + ` without running its prompt.
- Adding or changing an MCP server for xocode's agents: ` + "`xo_mcp_server_update`" + `, never settings.json.
- xocode tools may load late. Try the name once before you call it absent.`,
	}
}

func AgentInstructions(nativeSubagents, child bool) []string {
	if child {
		return []string{"You are a delegated child. Work only on your brief. Use your own thread for questions. Report the result, unresolved work and any PR URL, head and check status to the parent. The parent manages further delegation, scheduling and PR watches."}
	}
	return OrchestrationSections(nativeSubagents)
}

type RuntimeInstructionInfo struct {
	Harness             string
	Model               string
	ModelName           string
	ReasoningEffort     string
	PullRequestLinking  bool
	ProjectInstructions string
	CustomInstructions  string
}

func BuildRuntimeInstructions(info RuntimeInstructionInfo) string {
	harness := singleLine(info.Harness)
	model := singleLine(info.Model)
	modelName := singleLine(info.ModelName)
	effort := singleLine(info.ReasoningEffort)

	modelLabel := model
	if modelName != "" && modelName != model {
		modelLabel = fmt.Sprintf("%s (model slug: %s)", modelName, model)
	}
	modelInfo := ""
	if model != "" && model != "auto" && model != "default" {
		modelInfo = ", as " + modelLabel
	}
	effortInfo := ""
	if effort != "" {
		effortInfo = " with " + effort + " reasoning effort"
	}
	runtimeInfo := fmt.Sprintf("<runtime_info>In case you're asked: you are running in xocode through the %s harness%s%s. No need to mention this otherwise. Link files you cite or produce by their absolute path.</runtime_info>",
		harness, modelInfo, effortInfo)

	parts := []string{runtimeInfo}
	if info.PullRequestLinking {
		parts = append(parts, PullRequestLinkingInstructions)
	}
	if project := strings.TrimSpace(info.ProjectInstructions); project != "" {
		parts = append(parts, project)
	}
	if custom := strings.TrimSpace(info.CustomInstructions); custom != "" {
		parts = append(parts, custom)
	}
	return strings.Join(parts, "\n\n")
}

type ACPInstructionState struct {
	InteractionMode     domain.InteractionMode
	HasMCP              bool
	ExposureMode        string
	ForgeAvailable      bool
	IsSubagent          bool
	ProjectInstructions string
	CustomInstructions  string
	Model               string
}

func ACPPromptWithInstructions(prompt string, state ACPInstructionState, prev *ACPInstructionState) string {
	if strings.HasPrefix(strings.TrimLeft(prompt, " \t\r\n"), "/") {
		return prompt
	}
	if prev != nil && *prev == state {
		return prompt
	}
	modeBlock := acpDefaultModeInstructions
	if state.InteractionMode == domain.InteractionModePlan {
		modeBlock = acpPlanModeInstructions
	}
	parts := []string{modeBlock}
	if state.HasMCP {
		parts = append(parts, AgentInstructions(false, state.IsSubagent)...)
		parts = append(parts, BuildRuntimeInstructions(RuntimeInstructionInfo{
			Harness: "ACP", Model: state.Model, ProjectInstructions: state.ProjectInstructions, CustomInstructions: state.CustomInstructions,
			PullRequestLinking: state.ForgeAvailable,
		}))
		if state.ExposureMode == "deferred-proxy" {
			parts = append(parts, acpDeferredProxyInstructions)
		}
		parts = append(parts, acpMCPFallbackInstructions)
	}
	return fmt.Sprintf("<xocode_instructions>\n%s\n</xocode_instructions>\n\n<user_request>\n%s\n</user_request>",
		strings.Join(parts, "\n\n"), prompt)
}

func singleLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}
