package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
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
	target     domain.WorkspaceTarget
	kind       diffKind
	checkpoint domain.CheckpointID
	commit     string
}

type diffExpandKey struct {
	source     diffSource
	filePath   string
	contentRef string
}

type diffScreen struct {
	source           diffSource
	view             diffview.View
	loaded           bool
	truncated        bool
	failure          string
	revision         string
	requestID        uint64
	ignoreWhitespace bool
	searching        bool
	searchInput      textinput.Model
	pendingExpands   map[diffExpandKey]uint64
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
	ignoreWhitespace := false
	prevSplit := false
	view := diffview.New(m.palette)
	if m.diff != nil {
		ignoreWhitespace = m.diff.ignoreWhitespace
		prevSplit = m.diff.view.EffectiveSplit()
	}
	requestID := m.nextRevision()
	m.diff = &diffScreen{
		source:           source,
		view:             view,
		revision:         diffRevision(m.activeProj, source, m.vcsGen),
		requestID:        requestID,
		ignoreWhitespace: ignoreWhitespace,
	}
	m.bumpDomain(domainDiff)
	m.recalculateLayout()
	if prevSplit {
		toggled, _ := m.diff.view.ToggleSplit()
		m = m.withDiffView(toggled)
	}
	return m, m.loadDiffCmd(source, requestID, ignoreWhitespace)
}

func (m Model) closeDiff() Model {
	m.diff = nil
	m.bumpDomain(domainDiff)
	m.recalculateLayout()
	return m
}

func (m Model) loadDiffCmd(source diffSource, requestID uint64, ignoreWhitespace bool) tea.Cmd {
	threadID, target, workdir, base, git := m.activeThreadID, m.target(), m.activeWorkspaceDir(), m.baseBranch(), m.workspaceGit
	if source.target != (domain.WorkspaceTarget{}) {
		target = source.target
	}
	return m.backendCmd(func(ctx context.Context, b Backend) tea.Msg {
		result, err := fetchDiff(ctx, b, git, threadID, target, source, workdir, base, ignoreWhitespace)
		return diffLoadedMsg{threadID: threadID, source: source, requestID: requestID, diff: result, err: err}
	})
}

func fetchDiff(ctx context.Context, backend Backend, git WorkspaceGit, threadID domain.ThreadID, target domain.WorkspaceTarget, source diffSource, workdir, base string, ignoreWhitespace bool) (*checkpoint.DiffResult, error) {
	switch source.kind {
	case diffTurn:
		return backend.DiffCheckpoint(ctx, threadID, source.checkpoint, ignoreWhitespace)
	case diffAllTurns:
		return backend.DiffThread(ctx, threadID, ignoreWhitespace)
	case diffPR:
		if strings.TrimSpace(source.pr) == "" {
			return nil, errors.New("pull request reference unavailable")
		}
		res, err := backend.PullRequest(ctx, forge.PRRequest{
			Target:          target,
			Action:          "diff",
			PR:              source.pr,
			ExpectedHeadSHA: source.sha,
		})
		if err != nil {
			return nil, err
		}
		if res.PR == nil {
			return nil, errors.New("pull request diff unavailable")
		}
		if source.public && (res.PR.HeadSHA == "" || (source.sha != "" && res.PR.HeadSHA != source.sha)) {
			return nil, errors.New("The reviewed head changed, reopen the PR")
		}
		return &checkpoint.DiffResult{Patch: res.PR.DiffPatch}, nil
	}
	if workdir == "" {
		return nil, errors.New("this thread has no workspace directory")
	}
	var result checkpoint.DiffResult
	var err error
	switch source.kind {
	case diffBranch:
		result, err = git.BranchDiff(ctx, workdir, base, ignoreWhitespace)
	case diffCommit:
		result, err = git.CommitDiff(ctx, workdir, source.commit, ignoreWhitespace)
	default:
		result, err = git.UncommittedDiff(ctx, workdir, ignoreWhitespace)
	}
	return &result, err
}

func (m Model) applyDiff(msg diffLoadedMsg) (Model, tea.Cmd) {
	if m.diff == nil || msg.threadID != m.activeThreadID || msg.source != m.diff.source || msg.requestID != m.diff.requestID {
		return m, nil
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
		next.failure = formatError(err)
	}
	next.view = next.view.WithFiles(files)
	m.diff = &next
	var cmds []tea.Cmd
	if err == nil {
		for _, target := range next.view.FilesNeedingReload() {
			repoDir, repoPath, contentRef, ok := m.resolveExpandMeta(target)
			if !ok {
				continue
			}
			var cmd tea.Cmd
			m, cmd = m.dispatchDiffExpand(target.FilePath, repoDir, repoPath, contentRef, 0, diffview.ExpandAround, 0, true)
			cmds = append(cmds, cmd)
		}
	}
	m.bumpDomain(domainDiff)
	return m, tea.Batch(cmds...)
}

func (m Model) resolveExpandMeta(target diffview.ExpandTarget) (repoDir, repoPath, contentRef string, ok bool) {
	if m.diff == nil || m.diff.source.kind == diffPR || !target.CanExpand {
		return "", "", "", false
	}
	repoDir = cmp.Or(target.RepoDir, m.activeWorkspaceDir())
	repoPath = cmp.Or(target.RepoPath, target.FilePath)
	contentRef = target.ContentRef
	if repoDir == "" || repoPath == "" || contentRef == "" {
		return "", "", "", false
	}
	return repoDir, repoPath, contentRef, true
}

func (m Model) dispatchDiffExpand(filePath, repoDir, repoPath, contentRef string, hunkIdx int, dir diffview.ExpandDirection, count int, background bool) (Model, tea.Cmd) {
	next := *m.diff
	pending := maps.Clone(next.pendingExpands)
	if pending == nil {
		pending = make(map[diffExpandKey]uint64, 1)
	}
	expandID := m.nextRevision()
	key := diffExpandKey{source: next.source, filePath: filePath, contentRef: contentRef}
	pending[key] = expandID
	next.pendingExpands = pending
	m.diff = &next
	m.bumpDomain(domainDiff)

	threadID := m.activeThreadID
	source := next.source
	git := m.workspaceGit
	return m, m.backendCmd(func(ctx context.Context, _ Backend) tea.Msg {
		contents, err := git.ReadDiffFileContents(ctx, repoDir, contentRef, repoPath)
		return diffFileContentsMsg{
			threadID:   threadID,
			source:     source,
			expandID:   expandID,
			filePath:   filePath,
			contentRef: contentRef,
			hunkIdx:    hunkIdx,
			dir:        dir,
			count:      count,
			background: background,
			contents:   contents,
			err:        err,
		}
	})
}

func (m Model) expandDiffContext(expandAll bool) (Model, tea.Cmd) {
	if m.diff == nil || !m.diff.loaded || m.diff.failure != "" {
		return m, nil
	}
	target := m.diff.view.ExpandTarget()
	if !target.CanExpand {
		return m, m.setToast(toastInfo, "Context expansion is unavailable for this file")
	}
	dir := target.Direction
	count := diffview.DefaultExpandLines
	if expandAll {
		dir = diffview.ExpandAll
		count = 0
	}
	if target.HasLines {
		nextView, changed := m.diff.view.ExpandContext(target.FileIndex, target.HunkIndex, dir, count)
		if !changed {
			return m, nil
		}
		m = m.withDiffView(nextView)
		m.bumpDomain(domainDiff)
		return m, nil
	}
	repoDir, repoPath, contentRef, ok := m.resolveExpandMeta(target)
	if !ok {
		return m, m.setToast(toastInfo, "Context expansion is unavailable for this diff")
	}
	return m.dispatchDiffExpand(target.FilePath, repoDir, repoPath, contentRef, target.HunkIndex, dir, count, false)
}

func (m Model) applyDiffFileContents(msg diffFileContentsMsg) (Model, tea.Cmd) {
	if m.diff == nil || msg.threadID != m.activeThreadID || msg.source != m.diff.source {
		return m, nil
	}
	key := diffExpandKey{source: msg.source, filePath: msg.filePath, contentRef: msg.contentRef}
	expectedID, ok := m.diff.pendingExpands[key]
	if !ok || expectedID != msg.expandID {
		return m, nil
	}
	next := *m.diff
	pending := maps.Clone(next.pendingExpands)
	delete(pending, key)
	next.pendingExpands = pending
	m.diff = &next

	if msg.err != nil {
		m.bumpDomain(domainDiff)
		if msg.background {
			return m, nil
		}
		return m, m.setToast(toastError, formatErrorWithContext("Context expansion failed", msg.err))
	}
	fileIdx := next.view.FindFile(msg.filePath, msg.contentRef)
	if fileIdx < 0 {
		m.bumpDomain(domainDiff)
		return m, nil
	}
	if msg.contents.Binary || msg.contents.Truncated {
		m = m.withDiffView(next.view.DisableFileExpand(fileIdx))
		m.bumpDomain(domainDiff)
		if msg.background {
			return m, nil
		}
		return m, m.setToast(toastInfo, "Context expansion is unavailable for binary or large files")
	}
	if msg.background {
		m = m.withDiffView(next.view.WithReloadedFileLines(fileIdx, msg.contents.Lines))
		m.bumpDomain(domainDiff)
		return m, nil
	}
	view := next.view.WithFileLines(fileIdx, msg.contents.Lines)
	hunkIdx := msg.hunkIdx
	if files := view.Files(); fileIdx < len(files) && len(files[fileIdx].Hunks) > 0 {
		hunkIdx = min(max(hunkIdx, 0), len(files[fileIdx].Hunks)-1)
	}
	if expanded, ok := view.ExpandContext(fileIdx, hunkIdx, msg.dir, msg.count); ok {
		view = expanded
	}
	m = m.withDiffView(view)
	m.bumpDomain(domainDiff)
	return m, nil
}

func diffRevision(projection *domain.ThreadProjection, source diffSource, vcsGen uint64) string {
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
	return fmt.Sprintf("%s/%d/%d", latest, changes, vcsGen)
}

func (m Model) refreshDiff(force bool) (Model, tea.Cmd) {
	if m.diff == nil {
		return m, nil
	}
	revision := diffRevision(m.activeProj, m.diff.source, m.vcsGen)
	if !force && revision == m.diff.revision {
		return m, nil
	}
	next := *m.diff
	next.revision = revision
	next.requestID = m.nextRevision()
	m.diff = &next
	return m, m.loadDiffCmd(next.source, next.requestID, next.ignoreWhitespace)
}

func (m Model) withDiffView(view diffview.View) Model {
	next := *m.diff
	next.view = view
	m.diff = &next
	return m
}

func (m Model) retryDiff() (Model, tea.Cmd) {
	if m.diff == nil || (m.activeThreadID == "" && m.diff.source.kind != diffPR) {
		return m, nil
	}
	next := *m.diff
	next.loaded = false
	next.failure = ""
	next.pendingExpands = nil
	next.requestID = m.nextRevision()
	m.diff = &next
	return m, m.loadDiffCmd(next.source, next.requestID, next.ignoreWhitespace)
}

func (m Model) handleDiffKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.diff.searching {
		return m.handleDiffSearchKey(msg)
	}
	key := msg.String()
	switch key {
	case "/", "ctrl+f":
		next := *m.diff
		next.searching = true
		next.searchInput = ui.NewInput(m.palette, "Search diff…")
		if query, _, _ := next.view.SearchStatus(); query != "" {
			next.searchInput.SetValue(query)
			next.searchInput.CursorEnd()
		}
		next.searchInput.Focus()
		m.diff = &next
		return m, nil
	case "enter":
		if m.diff.view.HasSearch() {
			return m.withDiffView(m.diff.view.NextMatch()), nil
		}
		return m, nil
	case "shift+enter":
		if m.diff.view.HasSearch() {
			return m.withDiffView(m.diff.view.PrevMatch()), nil
		}
		return m, nil
	case "w":
		if m.diff.source.kind == diffPR {
			return m, m.setToast(toastInfo, "Whitespace toggle is unavailable for PR diffs")
		}
		next := *m.diff
		next.ignoreWhitespace = !next.ignoreWhitespace
		next.requestID = m.nextRevision()
		m.diff = &next
		return m, m.loadDiffCmd(next.source, next.requestID, next.ignoreWhitespace)
	case "c":
		return m.commentSelection()
	case "e":
		return m.editFeedback()
	case "P":
		return m.publishReview()
	case "esc":
		if m.diff.view.Selecting() {
			return m.withDiffView(m.diff.view.ClearSelection()), nil
		}
		if m.diff.view.HasSearch() {
			return m.withDiffView(m.diff.view.ClearSearch()), nil
		}
		return m.finishFeedback(), nil
	case "q":
		if m.diff.view.Selecting() {
			return m.withDiffView(m.diff.view.ClearSelection()), nil
		}
		return m.finishFeedback(), nil
	case "S":
		view, res := m.diff.view.ToggleSplit()
		m = m.withDiffView(view)
		switch res {
		case diffview.SplitTooNarrow:
			return m, m.setToast(toastInfo, fmt.Sprintf("Split view requires at least %d columns", diffview.SplitMinWidth))
		case diffview.SplitAutoHidList:
			return m, m.setToast(toastInfo, "File list hidden to fit split view")
		default:
			return m, nil
		}
	case "?":
		return m.openText("Diff shortcuts", dialog.Medium, Model.diffShortcutsBody), nil

	case "b":
		if !m.diff.view.CanShowList() {
			return m.openDiffFiles()
		}
	case "d":
		if m.diff.source.public {
			return m, m.setToast(toastError, "Close the PR review to change source")
		}
		return m.openDiffSources()
	case "o":
		return m.openDiffFile()
	case "R":
		return m.retryDiff()
	case "r":
		if cp, ok := m.findCheckpoint(m.diff.source.checkpoint); ok {
			return m.revertTurn(checkpointOrdinal(cp))
		}
		return m, nil
	case "x":
		return m.expandDiffContext(false)
	case "X":
		return m.expandDiffContext(true)
	}
	if view, ok := m.diff.view.Key(key); ok {
		return m.withDiffView(view), nil
	}
	if id, ok := m.binding(keymap.Global, key); ok {
		return m.run(id, SlashCommand{})
	}
	return m, nil
}

func (m Model) handleDiffSearchKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		next := *m.diff
		next.searching = false
		next.searchInput.Blur()
		next.view = next.view.ClearSearch()
		m.diff = &next
		return m, nil
	case "enter":
		next := *m.diff
		next.searching = false
		next.searchInput.Blur()
		m.diff = &next
		return m, nil
	case "shift+enter":
		return m.withDiffView(m.diff.view.PrevMatch()), nil
	case "ctrl+f":
		return m, nil
	}
	next := *m.diff
	prev := next.searchInput.Value()
	var cmd tea.Cmd
	next.searchInput, cmd = next.searchInput.Update(msg)
	if value := next.searchInput.Value(); value != prev {
		next.view = next.view.Search(value)
	}
	m.diff = &next
	return m, cmd
}

func (m Model) handleDiffPaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if !m.diff.searching {
		return m, nil
	}
	next := *m.diff
	prev := next.searchInput.Value()
	var cmd tea.Cmd
	next.searchInput, cmd = next.searchInput.Update(msg)
	if value := next.searchInput.Value(); value != prev {
		next.view = next.view.Search(value)
	}
	m.diff = &next
	return m, cmd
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

func (m Model) openDiffFiles() (Model, tea.Cmd) {
	return m.openList("Changed files", dialog.Medium, listSource{domains: domainDiff | domainTheme, items: Model.diffFileItems})
}

func (m Model) diffFileItems() []dialog.Item[intent] {
	if m.diff == nil {
		return nil
	}
	files := m.diff.view.Files()
	selected := m.diff.view.SelectedFile()
	items := make([]dialog.Item[intent], len(files))
	for i, file := range files {
		title := ui.Sanitize(file.Path)
		if file.PreviousPath != "" {
			title = ui.Sanitize(file.PreviousPath) + " -> " + title
		}
		letter, markerColor := diffFileStatus(m.palette, file.Status)
		fileIndex := i
		items[i] = dialog.Item[intent]{
			Key:         fmt.Sprintf("%d:%s", i, file.Path),
			Title:       title,
			Hint:        diffFileCounts(file),
			Marker:      letter,
			MarkerColor: markerColor,
			Current:     i == selected,
			Intent: func(m Model) (Model, tea.Cmd) {
				if m.diff == nil {
					return m, nil
				}
				return m.withDiffView(m.diff.view.SelectFile(fileIndex)), nil
			},
		}
	}
	return items
}

func diffFileStatus(palette ui.Palette, status checkpoint.FileChangeStatus) (string, color.Color) {
	switch status {
	case checkpoint.FileAdded:
		return "A", palette.Success
	case checkpoint.FileDeleted:
		return "D", palette.Error
	case checkpoint.FileRenamed:
		return "R", palette.Warning
	case checkpoint.FileCopied:
		return "C", palette.Warning
	default:
		return "M", palette.Warning
	}
}

func diffFileCounts(file diffview.File) string {
	switch {
	case file.Added > 0 && file.Removed > 0:
		return fmt.Sprintf("+%d -%d", file.Added, file.Removed)
	case file.Added > 0:
		return fmt.Sprintf("+%d", file.Added)
	case file.Removed > 0:
		return fmt.Sprintf("-%d", file.Removed)
	default:
		return ""
	}
}

func (m Model) openDiffSources() (Model, tea.Cmd) {
	m, cmd := m.openList("Diff source", dialog.Medium, listSource{domains: domainDiff | domainThreadProj | domainStatus, items: Model.diffSourceItems})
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
	if screen.ignoreWhitespace {
		totals = ui.Fg(palette.Secondary).Render("no ws") + "  " + totals
	}
	if screen.view.EffectiveSplit() {
		totals = ui.Fg(palette.Secondary).Render("split") + "  " + totals
	}
	if !screen.searching {
		if query, current, total := screen.view.SearchStatus(); query != "" {
			if total == 0 {
				totals = ui.Fg(palette.Error).Render("no matches") + "  " + totals
			} else {
				totals = ui.Fg(palette.Secondary).Render(fmt.Sprintf("%d/%d", current, total)) + "  " + totals
			}
		}
	}
	if screen.truncated {
		totals = ui.Fg(palette.Warning).Render("truncated") + "  " + totals
	}
	if len(screen.pendingExpands) > 0 {
		totals = ui.Fg(palette.Build).Render(ui.SpinnerFrame(m.scanFrame/2)+" expanding…") + "  " + totals
	}
	inner := max(m.width-2, 1)
	title := ui.Truncate(strong.Render("Diff")+muted.Render("  "+ui.Sanitize(m.diffTitle(screen.source))), inner)
	paneRect{x: 1, w: inner, h: 1}.draw(canvas, alignLeftRight(title, totals, inner), nil)

	body := paneRect{y: diffBodyTop, w: m.width, h: m.height - diffChromeRows}
	var note string
	switch {
	case !screen.loaded:
		note = ui.Fg(palette.Build).Render(ui.SpinnerFrame(m.scanFrame/2)) + " " + muted.Render("Loading diff…")
	case screen.failure != "":
		note = ui.Fg(palette.Error).Width(inner).Render(ui.SanitizeText(screen.failure)) +
			"\n\n" + keyHint(palette, "R", "retry")
	case files == 0:
		note = muted.Render("No changes")
	}
	if note != "" {
		paneRect{x: 1, y: body.y, w: inner, h: body.h}.draw(canvas, note, nil)
	} else {
		body.draw(canvas, screen.view.Render(), nil)
	}
	footer := m.diffHints(inner)
	if screen.searching {
		footer = m.diffSearchBar(inner)
	}
	paneRect{x: 1, y: m.height - 1, w: inner, h: 1}.draw(canvas, footer, nil)
}

func (m Model) diffSearchBar(width int) string {
	query, current, total := m.diff.view.SearchStatus()
	status := ""
	switch {
	case query == "":
	case total == 0:
		status = ui.Fg(m.palette.Error).Render("no matches")
	default:
		status = ui.Fg(m.palette.Secondary).Render(fmt.Sprintf("%d/%d", current, total))
	}
	hints := strings.Join([]string{
		keyHint(m.palette, "enter", "commit"),
		keyHint(m.palette, "shift+enter", "prev"),
		keyHint(m.palette, "esc", "cancel"),
	}, "  ")
	right := hints
	if status != "" {
		right = status + "   " + hints
	}
	prefix := ui.Fg(m.palette.Build).Bold(true).Render("/") + " "
	input := m.diff.searchInput
	input.SetWidth(max(width-lipgloss.Width(prefix)-lipgloss.Width(right)-2, 8))
	left := prefix + input.View()
	return alignLeftRight(left, right, width)
}

func (m Model) diffHints(width int) string {
	overflow := keyHint(m.palette, "?", "shortcuts")
	if m.diff.view.Selecting() {
		badge := ui.Fg(m.palette.Build).Bold(true).Render("SELECT")
		hints := [][2]string{{"j/k", "extend"}, {"c", "comment"}, {"v", "clear"}, {"esc", "cancel"}}
		parts := make([]string, 0, len(hints)+1)
		parts = append(parts, badge)
		for _, hint := range hints {
			parts = append(parts, keyHint(m.palette, hint[0], hint[1]))
		}
		return fitDiffHints(parts, overflow, width)
	}
	fileListLabel := "file list"
	if !m.diff.view.CanShowList() {
		fileListLabel = "files"
	}
	escLabel := "back"
	if m.diff.view.HasSearch() {
		escLabel = "clear"
	}
	splitLabel := "split"
	if m.diff.view.EffectiveSplit() {
		splitLabel = "unified"
	}
	hints := [][2]string{
		{"esc", escLabel},
		{"/", "search"},
		{"b", fileListLabel},
		{"j/k", "move"},
		{"v", "select"},
		{"S", splitLabel},
		{"c", "comment"},
		{"o", "open"},
	}
	if _, ok := m.findCheckpoint(m.diff.source.checkpoint); ok {
		hints = append(hints, [2]string{"r", "roll back"})
	}
	hints = append(hints,
		[2]string{"e", fmt.Sprintf("feedback (%d)", len(m.feedback()))},
		[2]string{"d", "source"},
	)
	if m.diff.failure != "" {
		hints = append([][2]string{{"R", "retry"}}, hints...)
	}
	if m.diff.source.public {
		hints = append([][2]string{{"P", "publish review"}}, hints...)
	}
	if m.diff.source.kind != diffPR {
		wsLabel := "hide ws"
		if m.diff.ignoreWhitespace {
			wsLabel = "show ws"
		}
		hints = append(hints, [2]string{"w", wsLabel})
	}
	if _, _, _, ok := m.resolveExpandMeta(m.diff.view.ExpandTarget()); ok {
		hints = append(hints, [2]string{"x", "expand"})
	}
	hints = append(hints, [2]string{"n/p", "file"}, [2]string{"]/[", "hunk"}, [2]string{"s", "single file"})
	parts := make([]string, len(hints))
	for i, hint := range hints {
		parts[i] = keyHint(m.palette, hint[0], hint[1])
	}
	return fitDiffHints(parts, overflow, width)
}

func fitDiffHints(parts []string, overflow string, width int) string {
	const sep = "  "
	sepWidth := lipgloss.Width(sep)
	joined := strings.Join(parts, sep)
	if lipgloss.Width(joined) <= width {
		return joined
	}
	overflowWidth := lipgloss.Width(overflow)
	if overflowWidth > width {
		return ui.Truncate(overflow, width)
	}
	var fitted []string
	used := 0
	for _, part := range parts {
		partWidth := lipgloss.Width(part)
		need := partWidth
		if len(fitted) > 0 {
			need += sepWidth
		}
		if used+need+sepWidth+overflowWidth > width {
			break
		}
		fitted = append(fitted, part)
		used += need
	}
	fitted = append(fitted, overflow)
	return strings.Join(fitted, sep)
}

type diffShortcutSection struct {
	title string
	rows  [][2]string
}

var diffShortcutSections = []diffShortcutSection{
	{
		title: "Navigation",
		rows: [][2]string{
			{"j/k, up/down", "Move cursor line by line"},
			{"pgup/pgdown", "Scroll a full page"},
			{"ctrl+u/ctrl+d", "Scroll half a page"},
			{"g/G, home/end", "Jump to top or bottom"},
			{"n/p", "Next or previous file"},
			{"]/[", "Next or previous hunk"},
		},
	},
	{
		title: "Search",
		rows: [][2]string{
			{"/, ctrl+f", "Search across files and hunks"},
			{"enter", "Commit search or next match"},
			{"shift+enter", "Step to previous match"},
			{"esc", "Cancel typing or clear search"},
		},
	},
	{
		title: "View & Files",
		rows: [][2]string{
			{"S", "Toggle split / unified (80+ cols)"},
			{"s", "Toggle single-file / all-files"},
			{"b", "Toggle file list or file picker"},
			{"w", "Toggle ignoring whitespace"},
			{"x/X", "Expand hunk or full file context"},
			{"d", "Switch diff source"},
			{"o", "Open file and line in editor"},
			{"R", "Retry loading diff"},
		},
	},
	{
		title: "Selection & Review",
		rows: [][2]string{
			{"v", "Start or clear line selection"},
			{"c", "Comment on selected lines"},
			{"e", "Edit or remove pending feedback"},
			{"P", "Publish public PR review"},
			{"r", "Roll back turn checkpoint"},
			{"esc, q", "Clear mode or close diff"},
			{"?", "Show diff shortcuts"},
		},
	},
}

func (m Model) diffShortcutsBody(width int) []string {
	const keyCol = 16
	heading := ui.Fg(m.palette.Muted).Bold(true)
	keys, description := ui.Fg(m.palette.Text), ui.Fg(m.palette.Muted)
	row := func(left, right string) string {
		padded := fmt.Sprintf("%-*s ", keyCol, left)
		return keys.Render(ui.Truncate(padded, width)) + description.Render(ui.Truncate(right, max(width-lipgloss.Width(padded), 0)))
	}
	var lines []string
	for i, section := range diffShortcutSections {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, heading.Render(section.title))
		for _, entry := range section.rows {
			lines = append(lines, row(entry[0], entry[1]))
		}
	}
	return lines
}
