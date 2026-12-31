package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/clipboard"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/transcript"
)

type (
	clipboardCopiedMsg struct {
		label   string
		chars   int
		hostErr error
	}
	threadExportedMsg struct {
		path string
		err  error
	}
	threadExportOverwriteMsg struct {
		path    string
		content string
	}
	linkedPullRequestMsg struct{ apply intent }
)

const copyUsage = "Usage: /copy [all|pick|id|pr|ref]"

func (m Model) copyCommand(sc SlashCommand) (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to copy from")
	}
	if len(sc.Args) == 0 {
		return m.copyLatestReply()
	}
	if len(sc.Args) > 1 {
		return m, m.setToast(toastError, copyUsage)
	}
	switch strings.ToLower(sc.Args[0]) {
	case "all":
		return m.copyTranscript()
	case "pick":
		return m.openCopyPicker()
	case "id":
		return m, m.copyToClipboard("thread ID", string(m.activeThreadID))
	case "pr":
		return m, m.copyPullRequestLink(m.activeThreadID, false)
	case "ref":
		return m, m.copyPullRequestLink(m.activeThreadID, true)
	default:
		return m, m.setToast(toastError, copyUsage)
	}
}

func (m Model) linkedPullRequestCmd(id domain.ThreadID, then func(Model, string, error) (Model, tea.Cmd)) tea.Cmd {
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		res, err := b.PullRequest(ctx, forge.PRRequest{Target: domain.WorkspaceTarget{ThreadID: id}, Action: "linked"})
		url := primaryPullRequestURL(res.Linked)
		return linkedPullRequestMsg{apply: func(m Model) (Model, tea.Cmd) { return then(m, url, err) }}
	})
}

func primaryPullRequestURL(prs []domain.ThreadLinkedPullRequest) string {
	if len(prs) == 0 {
		return ""
	}
	owned := slices.IndexFunc(prs, func(pr domain.ThreadLinkedPullRequest) bool { return pr.Source != domain.PRLinkAgent })
	return prs[max(owned, 0)].URL
}

func (m Model) copyPullRequestLink(id domain.ThreadID, orThreadID bool) tea.Cmd {
	return m.linkedPullRequestCmd(id, func(m Model, url string, err error) (Model, tea.Cmd) {
		switch {
		case err != nil:
			return m, m.setToast(toastError, formatError(err))
		case url != "":
			return m, m.copyToClipboard("pull request link", url)
		case orThreadID:
			return m, m.copyToClipboard("thread ID", string(id))
		default:
			return m, m.setToast(toastError, "No pull request is linked to this thread")
		}
	})
}

func (m Model) copyLatestReply() (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to copy from")
	}
	entries := transcript.Build(transcript.Source{
		Projection:   *m.activeProj,
		Root:         m.activeWorkspaceDir(),
		ProviderName: m.providerDisplayName,
		ModelName:    m.modelDisplayName,
	})
	for _, entry := range slices.Backward(entries) {
		reply, ok := entry.Block.(transcript.Reply)
		if !ok || strings.TrimSpace(reply.Text) == "" {
			continue
		}
		return m, m.copyToClipboard("reply", reply.Text)
	}
	return m, m.setToast(toastError, "No assistant reply to copy")
}

func (m Model) copyTranscript() (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to copy from")
	}
	md := export.Markdown(*m.activeProj, export.Options{Root: m.activeWorkspaceDir()})
	return m, m.copyToClipboard("transcript", md)
}

func (m Model) openCopyPicker() (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to copy from")
	}
	items := m.copyPickerItems()
	if len(items) == 0 {
		return m, m.setToast(toastError, "No transcript block to copy")
	}
	return m.openListWithItems("Copy transcript block", dialog.Large, listSource{
		domains: domainThreadProj | domainProviders,
		items:   Model.copyPickerItems,
	}, items)
}

func (m Model) copyPickerItems() []dialog.Item[intent] {
	if m.activeProj == nil {
		return nil
	}
	var items []dialog.Item[intent]
	entries := transcript.Build(transcript.Source{
		Projection:    *m.activeProj,
		Root:          m.activeWorkspaceDir(),
		ProviderName:  m.providerDisplayName,
		ModelName:     m.modelDisplayName,
		RetryDisabled: !m.defaultConfig.Defaults.UsageLimitRetryEnabled(),
		Now:           m.now(),
	})
	for _, entry := range slices.Backward(entries) {
		var useBlockTitle bool
		switch entry.Block.(type) {
		case transcript.Reply, transcript.Plan, transcript.Shell, transcript.Failure:
		case transcript.Tool, transcript.Subagent, transcript.Edit:
			useBlockTitle = true
		default:
			continue
		}
		blockTitle, label, text, ok := transcript.BlockText(entry.Block)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		preview := text
		if useBlockTitle && strings.TrimSpace(blockTitle) != "" {
			preview = blockTitle
		}
		lowerLabel := strings.ToLower(label)
		copiedText := text
		items = append(items, dialog.Item[intent]{
			Key:   entry.Key,
			Title: firstLinePreview(preview, 70),
			Hint:  label,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m, m.copyToClipboard(lowerLabel, copiedText)
			},
		})
	}
	return items
}

func (m Model) copyToClipboard(label, text string) tea.Cmd {
	writer := m.clipboardWriter
	if writer == nil {
		writer = clipboard.Write
	}
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	chars := utf8.RuneCountInString(text)
	hostCmd := func() tea.Msg {
		callCtx, cancel := context.WithTimeout(ctx, clipboard.DefaultTimeout)
		defer cancel()
		err := writer(callCtx, text)
		return clipboardCopiedMsg{label: label, chars: chars, hostErr: err}
	}
	return tea.Batch(tea.SetClipboard(text), hostCmd)
}

func (m Model) finishCopy(msg clipboardCopiedMsg) (Model, tea.Cmd) {
	if msg.hostErr != nil {
		return m, m.setToast(toastSuccess, fmt.Sprintf("Copied %s (%d chars) via terminal clipboard", msg.label, msg.chars))
	}
	return m, m.setToast(toastSuccess, fmt.Sprintf("Copied %s (%d chars)", msg.label, msg.chars))
}

func (m Model) exportCommand(sc SlashCommand) (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to export")
	}
	rawPath := strings.TrimSpace(sc.Raw)
	if rawPath == "" {
		return m.openExportDialog()
	}
	dest := m.resolveExportPath(rawPath)
	content := export.Markdown(*m.activeProj, export.Options{Root: m.activeWorkspaceDir()})
	return m, m.exportThreadCmd(dest, content, true)
}

func (m Model) openExportDialog() (Model, tea.Cmd) {
	if m.activeThreadID == "" || m.activeProj == nil {
		return m, m.setToast(toastError, "No active thread to export")
	}
	defaultPath := export.DefaultFilename(*m.activeProj)
	if dir := m.activeWorkspaceDir(); dir != "" {
		defaultPath = filepath.Join(dir, defaultPath)
	}
	proj := *m.activeProj
	root := m.activeWorkspaceDir()
	form, cmd := dialog.NewForm(m.palette, "Export thread", "export", []dialog.Field{
		{Label: "Path", Value: defaultPath, Placeholder: "thread.md", Required: true},
		{Label: "Include tool outputs", Value: "no", Choices: []string{"yes", "no"}, Placeholder: "yes or no"},
		{Label: "Include thoughts", Value: "no", Choices: []string{"yes", "no"}, Placeholder: "yes or no"},
	}, func(values []string) intent {
		return func(m Model) (Model, tea.Cmd) {
			dest := m.resolveExportPath(values[0])
			if dest == "" {
				return m, m.setToast(toastError, "Export path is required")
			}
			content := export.Markdown(proj, export.Options{
				IncludeTools:    strings.EqualFold(values[1], "yes"),
				IncludeThoughts: strings.EqualFold(values[2], "yes"),
				Root:            root,
			})
			return m, m.exportThreadCmd(dest, content, false)
		}
	})
	return m.pushDialog(form), cmd
}

func (m Model) openExportOverwriteConfirm(path, content string) (Model, tea.Cmd) {
	return m.openList("Overwrite existing file?", dialog.Medium, listSource{
		domains: domainStatic,
		note: func(Model) string {
			return fmt.Sprintf("%q already exists. Overwrite it?", path)
		},
		items: func(Model) []dialog.Item[intent] {
			return []dialog.Item[intent]{
				{Key: "cancel", Title: "Cancel", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
				{Key: "overwrite", Title: "Overwrite file", Intent: func(m Model) (Model, tea.Cmd) {
					return m, m.exportThreadCmd(path, content, true)
				}},
			}
		},
	})
}

func (m Model) exportThreadCmd(path, content string, allowOverwrite bool) tea.Cmd {
	return func() tea.Msg {
		if !allowOverwrite {
			if _, err := os.Stat(path); err == nil {
				return threadExportOverwriteMsg{path: path, content: content}
			}
		}
		err := os.WriteFile(path, []byte(content), 0o644)
		return threadExportedMsg{path: path, err: err}
	}
}

func (m Model) finishExport(msg threadExportedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.setToast(toastError, formatErrorWithContext("Export failed", msg.err))
	}
	return m, m.setToast(toastSuccess, "Exported thread to "+msg.path)
}

func (m Model) resolveExportPath(raw string) string {
	path := strings.TrimSpace(raw)
	if len(path) >= 2 && ((path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'')) {
		path = strings.TrimSpace(path[1 : len(path)-1])
	}
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "~/") && m.homeDir != "" {
		path = filepath.Join(m.homeDir, path[2:])
	}
	if !filepath.IsAbs(path) {
		if dir := m.activeWorkspaceDir(); dir != "" {
			path = filepath.Join(dir, path)
		}
	}
	return filepath.Clean(path)
}
