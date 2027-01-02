package tui

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dock"
)

const (
	maxNotificationTitleRunes = 80
	maxNotificationBodyRunes  = 200
	maxOSC9PayloadRunes       = 200
	defaultNotificationTitle  = "xocode"
)

type notificationState struct {
	hydrated bool
	seen     map[string]struct{}
}

func (n notificationState) hasSeen(key string) bool {
	if key == "" {
		return true
	}
	_, ok := n.seen[key]
	return ok
}

func (n notificationState) withSeen(keys ...string) notificationState {
	if len(keys) == 0 {
		return n
	}
	next := maps.Clone(n.seen)
	if next == nil {
		next = make(map[string]struct{}, len(keys))
	}
	for _, key := range keys {
		if key != "" {
			next[key] = struct{}{}
		}
	}
	n.seen = next
	return n
}

func (n notificationState) seedShells(shells []domain.ThreadShell) notificationState {
	keys := make([]string, 0, len(shells)*2)
	for i := range shells {
		keys = append(keys, shellNotificationKeys(shells[i])...)
	}
	seeded := n.withSeen(keys...)
	seeded.hydrated = true
	return seeded
}

func (n notificationState) seedShell(shell domain.ThreadShell) notificationState {
	return n.withSeen(shellNotificationKeys(shell)...)
}

func shellNotificationKeys(shell domain.ThreadShell) []string {
	var keys []string
	if shell.PendingRuntimeRequest != nil && shell.PendingRuntimeRequest.ID != "" {
		keys = append(keys, requestNotificationKey(shell.PendingRuntimeRequest.ID))
	}
	if shell.ActiveRunID == nil && shell.ActiveBackgroundWaitCount == 0 && shell.LatestRunID != nil {
		if shell.Status == domain.ShellStatusFailed {
			keys = append(keys, runNotificationKey("failed", shell.ID, *shell.LatestRunID))
		}
		if shell.InteractionMode == domain.InteractionModePlan && shell.HasActionablePlan && shell.QueuedRunCount == 0 {
			keys = append(keys, planNotificationKey(shell.ID, *shell.LatestRunID))
		}
		if shell.Status == domain.ShellStatusCompleted {
			keys = append(keys, runNotificationKey("completed", shell.ID, *shell.LatestRunID))
		}
	}
	return keys
}

func requestNotificationKey(id domain.RuntimeRequestID) string {
	if id == "" {
		return ""
	}
	return "request:" + string(id)
}

func runNotificationKey(outcome string, threadID domain.ThreadID, runID domain.RunID) string {
	if threadID == "" || runID == "" {
		return ""
	}
	return "run:" + outcome + ":" + string(threadID) + ":" + string(runID)
}

func planNotificationKey(threadID domain.ThreadID, runID domain.RunID) string {
	if threadID == "" || runID == "" {
		return ""
	}
	return "plan:" + string(threadID) + ":" + string(runID)
}

func (n notificationState) observeShell(shell domain.ThreadShell, hidden map[domain.ThreadID]struct{}, cfg config.NotificationsConfig, focused bool, getenv func(string) string) (notificationState, tea.Cmd) {
	if !n.hydrated {
		return n.seedShell(shell), nil
	}
	if shell.DeletedAt != nil || shell.ArchivedAt != nil {
		return n, nil
	}
	if _, isHidden := hidden[shell.ID]; isHidden {
		return n.seedShell(shell), nil
	}
	title := cmp.Or(strings.TrimSpace(shell.Title), defaultNotificationTitle)

	if req := shell.PendingRuntimeRequest; req != nil && req.ID != "" {
		key := requestNotificationKey(req.ID)
		if !n.hasSeen(key) {
			n = n.withSeen(key)
			if cfg.EffectiveOnPrompt() {
				return n, emitNotificationCmd(cfg, focused, getenv, title, requestNotificationBody(req.Kind, req.Prompt))
			}
		}
		return n, nil
	}

	if shell.ActiveRunID != nil || shell.ActiveBackgroundWaitCount > 0 || shell.LatestRunID == nil {
		return n, nil
	}

	if shell.Status == domain.ShellStatusFailed {
		key := runNotificationKey("failed", shell.ID, *shell.LatestRunID)
		if !n.hasSeen(key) {
			n = n.withSeen(key)
			if cfg.EffectiveOnFailure() {
				body := "Run failed"
				if detail := strings.TrimSpace(shell.LastError); detail != "" {
					body = "Run failed: " + detail
				}
				return n, emitNotificationCmd(cfg, focused, getenv, title, body)
			}
		}
		return n, nil
	}

	if shell.InteractionMode == domain.InteractionModePlan && shell.HasActionablePlan && shell.QueuedRunCount == 0 {
		planKey := planNotificationKey(shell.ID, *shell.LatestRunID)
		completeKey := runNotificationKey("completed", shell.ID, *shell.LatestRunID)
		if !n.hasSeen(planKey) {
			if cfg.EffectiveOnPrompt() {
				n = n.withSeen(planKey, completeKey)
				return n, emitNotificationCmd(cfg, focused, getenv, title, "Plan ready for review")
			}
			n = n.withSeen(planKey)
		}
	}

	if shell.Status == domain.ShellStatusCompleted {
		key := runNotificationKey("completed", shell.ID, *shell.LatestRunID)
		if !n.hasSeen(key) {
			n = n.withSeen(key)
			if cfg.EffectiveOnComplete() {
				return n, emitNotificationCmd(cfg, focused, getenv, title, "Run completed")
			}
		}
	}

	return n, nil
}

func (n notificationState) observePrompt(proj *domain.ThreadProjection, prompt dock.Prompt, hidden map[domain.ThreadID]struct{}, cfg config.NotificationsConfig, focused bool, getenv func(string) string) (notificationState, tea.Cmd) {
	if !n.hydrated || proj == nil || prompt == nil {
		return n, nil
	}
	if _, isHidden := hidden[proj.Thread.ID]; isHidden {
		switch prompt.(type) {
		case dock.Permission, dock.Question, dock.Secret:
			return n.withSeen(requestNotificationKey(domain.RuntimeRequestID(prompt.Key()))), nil
		case dock.Plan:
			shell := domain.BuildThreadShell(*proj)
			if shell.LatestRunID != nil {
				return n.withSeen(planNotificationKey(proj.Thread.ID, *shell.LatestRunID), runNotificationKey("completed", proj.Thread.ID, *shell.LatestRunID)), nil
			}
		}
		return n, nil
	}
	title := cmp.Or(strings.TrimSpace(proj.Thread.Title), defaultNotificationTitle)

	switch prompt.(type) {
	case dock.Permission, dock.Question, dock.Secret:
		reqID := domain.RuntimeRequestID(prompt.Key())
		key := requestNotificationKey(reqID)
		if n.hasSeen(key) {
			return n, nil
		}
		n = n.withSeen(key)
		if !cfg.EffectiveOnPrompt() {
			return n, nil
		}
		kind, text := findRuntimeRequestSummary(proj.RuntimeRequests, reqID, prompt)
		return n, emitNotificationCmd(cfg, focused, getenv, title, requestNotificationBody(kind, text))
	case dock.Plan:
		shell := domain.BuildThreadShell(*proj)
		if shell.LatestRunID == nil {
			return n, nil
		}
		planKey := planNotificationKey(proj.Thread.ID, *shell.LatestRunID)
		completeKey := runNotificationKey("completed", proj.Thread.ID, *shell.LatestRunID)
		if n.hasSeen(planKey) {
			return n, nil
		}
		n = n.withSeen(planKey, completeKey)
		if !cfg.EffectiveOnPrompt() {
			return n, nil
		}
		return n, emitNotificationCmd(cfg, focused, getenv, title, "Plan ready for review")
	default:
		return n, nil
	}
}

func findRuntimeRequestSummary(requests []domain.RuntimeRequest, id domain.RuntimeRequestID, prompt dock.Prompt) (domain.RequestKind, string) {
	for i := range requests {
		if requests[i].ID == id {
			return requests[i].Kind, requests[i].Prompt
		}
	}
	switch prompt.(type) {
	case dock.Question:
		return domain.RequestKindUserInput, ""
	case dock.Secret:
		return domain.RequestKindSecret, ""
	default:
		return domain.RequestKindPermission, ""
	}
}

func requestNotificationBody(kind domain.RequestKind, promptText string) string {
	prefix := "Approval required"
	switch kind {
	case domain.RequestKindUserInput:
		prefix = "Question"
	case domain.RequestKindSecret:
		prefix = "Secret required"
	}
	if detail := strings.TrimSpace(promptText); detail != "" {
		return prefix + ": " + detail
	}
	if kind == domain.RequestKindUserInput {
		return "Waiting for your answer"
	}
	return prefix
}

func emitNotificationCmd(cfg config.NotificationsConfig, focused bool, getenv func(string) string, title, body string) tea.Cmd {
	if !cfg.IsEnabled() {
		return nil
	}
	if cfg.EffectiveOnlyWhenUnfocused() && focused {
		return nil
	}
	method := resolveNotificationMethod(cfg.EffectiveMethod(), getenv)
	if method == config.NotificationMethodOff {
		return nil
	}
	wrapTmux := cfg.EffectiveTmuxPassthrough() && insideTmux(getenv)
	seq := formatNotificationSequence(method, title, body, wrapTmux)
	if seq == "" {
		return nil
	}
	return tea.Raw(seq)
}

func resolveNotificationMethod(configured config.NotificationMethod, getenv func(string) string) config.NotificationMethod {
	if configured == "" || configured == config.NotificationMethodAuto {
		return detectNotificationMethod(getenv)
	}
	return configured
}

func detectNotificationMethod(getenv func(string) string) config.NotificationMethod {
	if getenv == nil {
		return config.NotificationMethodBEL
	}
	for _, envKey := range []string{"TERM_PROGRAM", "LC_TERMINAL"} {
		if isOSC9TerminalName(getenv(envKey)) {
			return config.NotificationMethodOSC9
		}
	}
	for _, envKey := range []string{
		"GHOSTTY_RESOURCES_DIR",
		"GHOSTTY_BIN_DIR",
		"ITERM_SESSION_ID",
		"KITTY_WINDOW_ID",
		"KITTY_PID",
		"WEZTERM_EXECUTABLE",
		"WEZTERM_PANE",
		"WARP_IS_LOCAL_SHELL_SESSION",
	} {
		if strings.TrimSpace(getenv(envKey)) != "" {
			return config.NotificationMethodOSC9
		}
	}
	term := strings.ToLower(strings.TrimSpace(getenv("TERM")))
	if strings.Contains(term, "ghostty") || strings.Contains(term, "kitty") || strings.Contains(term, "wezterm") {
		return config.NotificationMethodOSC9
	}
	return config.NotificationMethodBEL
}

func isOSC9TerminalName(name string) bool {
	return slices.Contains([]string{"ghostty", "iterm.app", "iterm2", "kitty", "warp", "warpterminal", "wezterm"}, strings.ToLower(strings.TrimSpace(name)))
}

func insideTmux(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	return strings.TrimSpace(getenv("TMUX")) != "" || strings.EqualFold(strings.TrimSpace(getenv("TERM_PROGRAM")), "tmux")
}

func formatNotificationSequence(method config.NotificationMethod, title, body string, wrapTmux bool) string {
	switch method {
	case config.NotificationMethodOff:
		return ""
	case config.NotificationMethodBEL:
		return "\x07"
	case config.NotificationMethodOSC9:
		cleanTitle := sanitizeNotificationText(title, maxNotificationTitleRunes)
		cleanBody := sanitizeNotificationText(body, maxNotificationBodyRunes)
		payload := cleanBody
		if cleanTitle != "" && cleanBody != "" {
			payload = cleanTitle + ": " + cleanBody
		} else if cleanTitle != "" {
			payload = cleanTitle
		}
		payload = truncateRunes(payload, maxOSC9PayloadRunes)
		if payload == "" {
			return ""
		}
		return maybeWrapTmux("\x1b]9;"+payload+"\x07", wrapTmux)
	case config.NotificationMethodOSC777:
		cleanTitle := sanitizeNotificationText(title, maxNotificationTitleRunes)
		cleanTitle = strings.TrimSpace(strings.ReplaceAll(cleanTitle, ";", ","))
		if cleanTitle == "" {
			cleanTitle = defaultNotificationTitle
		}
		cleanBody := sanitizeNotificationText(body, maxNotificationBodyRunes)
		if cleanBody == "" {
			return ""
		}
		return maybeWrapTmux("\x1b]777;notify;"+cleanTitle+";"+cleanBody+"\x07", wrapTmux)
	default:
		return ""
	}
}

func maybeWrapTmux(seq string, wrap bool) string {
	if !wrap {
		return seq
	}
	return wrapTmuxDCS(seq)
}

func wrapTmuxDCS(seq string) string {
	return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
}

func sanitizeNotificationText(s string, maxRunes int) string {
	stripped := ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(stripped))
	lastSpace := false
	for _, r := range stripped {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == ' ':
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	count := 0
	for i := range s {
		if count == maxRunes-1 {
			return strings.TrimRight(s[:i], " ") + "…"
		}
		count++
	}
	return s
}
