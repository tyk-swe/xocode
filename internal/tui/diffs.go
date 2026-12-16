package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type diffKind uint8

const (
	diffAllTurns diffKind = iota
	diffTurn
	diffUncommitted
	diffBranch
	diffCommit

	diffPR
)

type diffSource struct {
	pr, sha    string
	public     bool
	kind       diffKind
	checkpoint domain.CheckpointID
	commit     string
}

type diffScreen struct {
	source    diffSource
	view      diffview.View
	loaded    bool
	truncated bool
	failure   string
	revision  string
	requestID uint64
}

const (
	diffBodyTop    = 2
	diffChromeRows = 3
	diffWheelLines = 3
)

func (m Model) turnCheckpoints() []domain.Checkpoint {
	if m.activeProj == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(m.activeProj.Checkpoints), func(cp domain.Checkpoint) bool {
		return cp.OrdinalWithinScope < 1
	})
}

func (m Model) defaultDiffSource() diffSource {
	if len(m.turnCheckpoints()) > 0 {
		return diffSource{kind: diffAllTurns}
	}
	return diffSource{kind: diffUncommitted}
}

func (m Model) findCheckpoint(id domain.CheckpointID) (domain.Checkpoint, bool) {
	checkpoints := m.turnCheckpoints()
	i := slices.IndexFunc(checkpoints, func(cp domain.Checkpoint) bool { return cp.ID == id })
	if i < 0 {
		return domain.Checkpoint{}, false
	}
	return checkpoints[i], true
}

func (m Model) showDiff(source diffSource) (Model, tea.Cmd) {
	if m.activeThreadID == "" {
		return m, nil
	}
	requestID := m.nextRevision()
	m.diff = &diffScreen{source: source, view: diffview.New(m.palette), revision: diffRevision(m.activeProj, source), requestID: requestID}
	m.recalculateLayout()
	return m, m.loadDiffCmd(source, requestID)
}

func (m Model) closeDiff() Model {
	m.diff = nil
	m.recalculateLayout()
	return m
}

func (m Model) loadDiffCmd(source diffSource, requestID uint64) tea.Cmd {
	threadID, workdir, base, git := m.activeThreadID, m.activeWorkspaceDir(), m.baseBranch(), m.workspaceGit
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		result, err := fetchDiff(ctx, b, git, threadID, source, workdir, base)
		return diffLoadedMsg{threadID: threadID, source: source, requestID: requestID, diff: result, err: err}
	})
}

func fetchDiff(ctx context.Context, backend Backend, git WorkspaceGit, threadID domain.ThreadID, source diffSource, workdir, base string) (*checkpoint.DiffResult, error) {
	switch source.kind {
	case diffTurn:
		return backend.DiffCheckpoint(ctx, threadID, source.checkpoint)
	case diffAllTurns:
		return backend.DiffThread(ctx, threadID)
	}
	if workdir == "" {
		return nil, errors.New("this thread has no workspace directory")
	}
	var result checkpoint.DiffResult
	var err error
	switch source.kind {
	case diffBranch:
		result, err = git.BranchDiff(ctx, workdir, base)
	case diffCommit:
		result, err = git.CommitDiff(ctx, workdir, source.commit)
	default:
		result, err = git.UncommittedDiff(ctx, workdir)
	}
	return &result, err
}

func (m Model) applyDiff(msg diffLoadedMsg) Model {
	if m.diff == nil || msg.threadID != m.activeThreadID || msg.source != m.diff.source || msg.requestID != m.diff.requestID {
		return m
	}
	next := *m.diff
	next.loaded, next.failure, next.truncated = true, "", false
	var files []diffview.File
	err := msg.err
	if err == nil && msg.diff != nil {
		files, err = diffview.Files(*msg.diff)
		next.truncated = msg.diff.Truncated
	}
	if err != nil {
		next.failure = err.Error()
	}
	next.view = next.view.WithFiles(files)
	m.diff = &next
	return m
}

func diffRevision(projection *domain.ThreadProjection, source diffSource) string {
	if projection == nil || source.kind == diffPR || source.kind == diffTurn || source.kind == diffCommit {
		return ""
	}
	var latest domain.CheckpointID
	if count := len(projection.Checkpoints); count > 0 {
		latest = projection.Checkpoints[count-1].ID
	}
	if source.kind == diffAllTurns {
		return string(latest)
	}
	changes := 0
	for _, item := range projection.TurnItems {
		mutating := item.Type == domain.TurnItemFileChange || item.Type == domain.TurnItemCommandExecution
		if mutating && item.Status == domain.TurnItemStatusCompleted {
			changes++
		}
	}
	return fmt.Sprintf("%s/%d", latest, changes)
}

func (m Model) refreshDiff() (Model, tea.Cmd) {
	if m.diff == nil {
		return m, nil
	}
	revision := diffRevision(m.activeProj, m.diff.source)
	if revision == m.diff.revision {
		return m, nil
	}
	next := *m.diff
	next.revision = revision
	next.requestID = m.nextRevision()
	m.diff = &next
	return m, m.loadDiffCmd(next.source, next.requestID)
}

func (m Model) withDiffView(view diffview.View) Model {
	next := *m.diff
	next.view = view
	m.diff = &next
	return m
}

func (m Model) handleDiffKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "c":
		return m.commentSelection()
	case "e":
		return m.editFeedback()
	case "P":
		return m.publishReview()
	case "esc", "q":
		if m.diff.view.Selecting() {
			return m.withDiffView(m.diff.view.ClearSelection()), nil
		}
		return m.finishFeedback(), nil

	case "d":
		if m.diff.source.public {
			return m, m.setToast(toastError, "Close the PR review to change source")
		}
		return m.openDiffSources()
	case "r":
		if cp, ok := m.findCheckpoint(m.diff.source.checkpoint); ok {
			return m.revertTurn(checkpointOrdinal(cp))
		}
		return m, nil
	}
	if view, ok := m.diff.view.Key(key); ok {
		return m.withDiffView(view), nil
	}
	if id, ok := m.binding(keymap.Global, key); ok {
		return m.run(id, SlashCommand{})
	}
	return m, nil
}

func (m Model) handleDiffMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if delta, ok := wheelStep(msg, diffWheelLines); ok {
		if cols := m.diff.view.ListColumns(); cols > 0 && msg.Mouse().X < cols {
			return m.withDiffView(m.diff.view.ScrollList(delta)), nil
		}
		return m.withDiffView(m.diff.view.Scroll(delta)), nil
	}
	if isLeftClick(msg) {
		mouse := msg.Mouse()
		return m.withDiffView(m.diff.view.Click(mouse.X, mouse.Y-diffBodyTop)), nil
	}
	return m, nil
}

func (m Model) openDiffSources() (Model, tea.Cmd) {
	m, cmd := m.openList("Diff source", dialog.Medium, listSource{items: Model.diffSourceItems})
	if workdir := m.activeWorkspaceDir(); workdir != "" {
		threadID, git, ctx := m.activeThreadID, m.workspaceGit, m.ctx
		cmd = tea.Batch(cmd, func() tea.Msg {
			commits, err := git.RecentCommits(ctx, workdir, 50)
			return commitsLoadedMsg{threadID: threadID, commits: commits, err: err}
		})
	}
	return m, cmd
}

func (m Model) diffSourceItems() []dialog.Item[intent] {
	item := func(category, title, hint string, source diffSource) dialog.Item[intent] {
		return dialog.Item[intent]{
			Key:      fmt.Sprintf("%d/%s/%s", source.kind, source.checkpoint, source.commit),
			Category: category,
			Title:    title,
			Hint:     hint,
			Current:  m.diff != nil && m.diff.source == source,
			Intent: func(m Model) (Model, tea.Cmd) {
				return m.showDiff(source)
			},
		}
	}
	checkpoints := m.turnCheckpoints()
	var items []dialog.Item[intent]
	if len(checkpoints) > 0 {
		items = append(items, item("Changes", "All turns", "", diffSource{kind: diffAllTurns}))
	}
	items = append(items,
		item("Changes", "Uncommitted changes", "", diffSource{kind: diffUncommitted}),
		item("Changes", m.diffTitle(diffSource{kind: diffBranch}), "", diffSource{kind: diffBranch}))
	for _, cp := range slices.Backward(checkpoints) {
		source := diffSource{kind: diffTurn, checkpoint: cp.ID}
		var hint string
		if totals := cp.FilesTotal; totals != nil {
			hint = fmt.Sprintf("+%d -%d", totals.Additions, totals.Deletions)
		}
		entry := item("Turns", m.diffTitle(source), hint, source)
		if cp.RunID != nil {
			entry.Description = firstLinePreview(promptOfRun(m.activeProj, *cp.RunID), dialog.Medium/2)
		}
		items = append(items, entry)
	}
	for _, commit := range m.commits {
		items = append(items, item("Commits", commit.Subject, commit.ShortSHA, diffSource{kind: diffCommit, commit: commit.SHA}))
	}
	return items
}

func (m Model) baseBranch() string {
	if status := m.git.status; status != nil {
		return status.BaseBranch
	}
	return ""
}

func (m Model) diffTitle(source diffSource) string {
	switch source.kind {
	case diffPR:
		return "PR " + source.pr + " " + source.sha
	case diffTurn:
		if cp, ok := m.findCheckpoint(source.checkpoint); ok {
			return fmt.Sprintf("Turn %d", cp.OrdinalWithinScope)
		}
		return "Turn"
	case diffUncommitted:
		return "Uncommitted changes"
	case diffBranch:
		if base := m.baseBranch(); base != "" {
			return "Branch changes since " + base
		}
		return "Branch changes"
	case diffCommit:
		return "Commit " + source.commit[:min(len(source.commit), 8)]
	default:
		return "All turns"
	}
}

func pluralize(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

func (m Model) drawDiff(canvas *lipgloss.Canvas) {
	screen := *m.diff
	palette := m.palette
	muted := ui.Fg(palette.Muted)
	strong := ui.Fg(palette.Text).Bold(true)
	files, added, removed := screen.view.Totals()
	totals := muted.Render(pluralize(files, "file")) + "  " +
		ui.Fg(palette.Diff.Added).Render(fmt.Sprintf("+%d", added)) + " " +
		ui.Fg(palette.Diff.Removed).Render(fmt.Sprintf("-%d", removed))
	if screen.truncated {
		totals = ui.Fg(palette.Warning).Render("truncated") + "  " + totals
	}
	inner := max(m.width-2, 1)
	title := ui.Truncate(strong.Render("Diff")+muted.Render("  "+ui.Sanitize(m.diffTitle(screen.source))), inner)
	paneRect{x: 1, w: inner, h: 1}.draw(canvas, alignLeftRight(title, totals, inner), nil)

	body := paneRect{y: diffBodyTop, w: m.width, h: m.height - diffChromeRows}
	var note string
	switch {
	case !screen.loaded:
		note = muted.Render("Loading diff…")
	case screen.failure != "":
		note = ui.Fg(palette.Error).Width(inner).Render(ui.Sanitize(screen.failure))
	case files == 0:
		note = muted.Render("No changes")
	}
	if note != "" {
		paneRect{x: 1, y: body.y, w: inner, h: body.h}.draw(canvas, note, nil)
	} else {
		body.draw(canvas, screen.view.Render(), nil)
	}
	paneRect{x: 1, y: m.height - 1, w: inner, h: 1}.draw(canvas, m.diffHints(inner), nil)
}

func (m Model) diffHints(width int) string {
	hints := [][2]string{{"esc", "back"}, {"v", "select"}, {"c", "comment"}, {"e", fmt.Sprintf("feedback (%d)", len(m.feedback()))}, {"d", "source"}}
	if m.diff.source.public {
		hints = append([][2]string{{"P", "publish review"}}, hints...)
	}
	if _, ok := m.findCheckpoint(m.diff.source.checkpoint); ok {
		hints = append(hints, [2]string{"r", "roll back"})
	}
	hints = append(hints, [2]string{"j/k", "scroll"}, [2]string{"n/p", "file"}, [2]string{"]/[", "hunk"},
		[2]string{"s", "single file"}, [2]string{"b", "file list"})
	parts := make([]string, len(hints))
	for i, hint := range hints {
		parts[i] = keyHint(m.palette, hint[0], hint[1])
	}
	return ui.Truncate(strings.Join(parts, "   "), width)
}
