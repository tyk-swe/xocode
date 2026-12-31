package keymap

import (
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
)

type ID string

const (
	AppQuit                ID = "app.quit"
	AppInterrupt           ID = "app.interrupt"
	CommandsOpen           ID = "commands.open"
	HelpOpen               ID = "help.open"
	Scratch                ID = "scratch.open"
	Snooze                 ID = "snooze.open"
	Unsnooze               ID = "unsnooze.open"
	Search                 ID = "search.open"
	Quote                  ID = "message.quote"
	MessageCopy            ID = "message.copy"
	TranscriptCopy         ID = "transcript.copy"
	ThreadExport           ID = "thread.export"
	ThreadImport           ID = "thread.import"
	PRsOpen                ID = "prs.open"
	IssuesOpen             ID = "issues.open"
	SchedulesOpen          ID = "schedules.open"
	ThreadNew              ID = "thread.new"
	ThreadWorktree         ID = "thread.new_worktree"
	ThreadRename           ID = "thread.rename"
	ThreadRetitle          ID = "thread.retitle"
	ThreadTags             ID = "thread.tags"
	ThreadPin              ID = "thread.pin"
	ThreadSettle           ID = "thread.settle"
	ThreadAutoSettle       ID = "thread.auto-settle"
	ThreadRestartSession   ID = "thread.restart-session"
	ThreadGoal             ID = "thread.goal"
	ThreadAddDir           ID = "thread.add-dir"
	ThreadDirs             ID = "thread.dirs"
	ThreadArchive          ID = "thread.archive"
	ThreadDelete           ID = "thread.delete"
	ThreadFork             ID = "thread.fork"
	ThreadSideChat         ID = "thread.side-chat"
	ThreadMergeBack        ID = "thread.merge-back"
	ThreadsOpen            ID = "threads.open"
	ThreadNext             ID = "thread.next"
	ThreadPrev             ID = "thread.previous"
	ThreadRecent           ID = "thread.recent"
	NavBack                ID = "navigation.back"
	NavForward             ID = "navigation.forward"
	ThreadWaiting          ID = "thread.waiting"
	OpenProject            ID = "open.open"
	ProjectAdd             ID = "project.add"
	ProjectInit            ID = "project.init"
	ThreadUndo             ID = "thread.undo"
	RunStop                ID = "run.stop"
	RunCancelResume        ID = "run.cancel-resume"
	RunSteer               ID = "run.steer"
	RunQueue               ID = "run.queue"
	RunRetry               ID = "run.retry"
	QueuePromote           ID = "queue.promote"
	QueueEdit              ID = "queue.edit"
	QueueCancel            ID = "queue.cancel"
	QueueResume            ID = "queue.resume"
	QueueOpen              ID = "queue.open"
	ModelsOpen             ID = "models.open"
	ModelsRefresh          ID = "models.refresh"
	ProvidersOpen          ID = "providers.open"
	ConnectOpen            ID = "connect.open"
	LoginOpen              ID = "login.open"
	DoctorOpen             ID = "doctor.open"
	TriageOpen             ID = "triage.open"
	EffortOpen             ID = "effort.open"
	EffortCycle            ID = "effort.cycle"
	SpeedSet               ID = "speed.set"
	PermissionsOpen        ID = "permissions.open"
	ToolApprovalsOpen      ID = "approvals.open"
	ModeSet                ID = "mode.set"
	ModeToggle             ID = "mode.toggle"
	DraftWorktree          ID = "draft.worktree"
	DiffOpen               ID = "diff.open"
	CheckpointsOpen        ID = "checkpoints.open"
	Rollback               ID = "rollback.open"
	Redo                   ID = "rollback.redo"
	TranscriptExpand       ID = "transcript.expand"
	TranscriptVisibility   ID = "transcript.visibility"
	TranscriptToggleBlock  ID = "transcript.toggle_block"
	TranscriptInspectBlock ID = "transcript.inspect_block"
	TranscriptPrevBlock    ID = "transcript.prev_block"
	TranscriptNextBlock    ID = "transcript.next_block"
	TranscriptPrevTurn     ID = "transcript.prev_turn"
	TranscriptNextTurn     ID = "transcript.next_turn"
	TranscriptFind         ID = "transcript.find"
	SidebarToggle          ID = "sidebar.toggle"
	SidebarScrollUp        ID = "sidebar.scroll_up"
	SidebarScrollDown      ID = "sidebar.scroll_down"
	ThemeSet               ID = "theme.set"
	StatusOpen             ID = "status.open"
	RulesOpen              ID = "rules.open"
	MCPOpen                ID = "mcp.open"
	UsageOpen              ID = "usage.open"
	ErrorsOpen             ID = "errors.open"
	RecoverOpen            ID = "recover.open"
	SubagentsOpen          ID = "subagents.open"
	WorkflowsOpen          ID = "workflows.open"
	StateRefresh           ID = "state.refresh"
	ShellOpen              ID = "shell.open"
	EditorOpen             ID = "editor.open"
	ComposerEditor         ID = "composer.editor"
	ExecCommand            ID = "exec.run"
	ScriptRun              ID = "script.run"
	Reconnect              ID = "connection.reconnect"
	InputStash             ID = "input.stash"
	InputHistory           ID = "input.history"
	InputAttach            ID = "input.attach"
	InputPasteImage        ID = "input.paste_image"
	InputPasteRaw          ID = "input.paste_raw"
	InputNewline           ID = "input.newline"
	InputAlternate         ID = "input.alternate"
	InputBackground        ID = "input.background"
	ScrollPageUp           ID = "transcript.page_up"
	ScrollPageDown         ID = "transcript.page_down"
	ScrollHalfUp           ID = "transcript.half_up"
	ScrollHalfDown         ID = "transcript.half_down"
	ScrollLineUp           ID = "transcript.line_up"
	ScrollLineDown         ID = "transcript.line_down"
	ScrollTop              ID = "transcript.top"
	ScrollBottom           ID = "transcript.bottom"
)

type Scope uint8

const (
	Global Scope = iota
	Composer
)

const LeaderKey = "ctrl+x"

const (
	CategoryThread = "Thread"
	CategoryPrompt = "Prompt"
	CategoryModel  = "Model"
	CategoryView   = "View"
	CategoryApp    = "App"
)

type Command struct {
	ID         ID
	Scope      Scope
	Category   string
	Title      string
	Keys       []string
	Leader     string
	Hint       string
	Slash      string
	Aliases    []string
	Args       string
	NeedsArgs  bool
	Hidden     bool
	Suggested  bool
	SearchOnly bool
}

func (c Command) Usage() string {
	if c.Slash == "" {
		return ""
	}
	if c.Args == "" {
		return "/" + c.Slash
	}
	return "/" + c.Slash + " " + c.Args
}

func (c Command) Shortcut() string {
	bindings := slices.Clone(c.Keys[:min(len(c.Keys), 2)])
	if c.Leader != "" {
		bindings = append(bindings, LeaderKey+" "+c.Leader)
	}
	return strings.Join(bindings, ", ")
}

var commands = []Command{
	{ID: Scratch, Category: CategoryThread, Title: "New scratch thread", Slash: "scratch", Args: "[title]", SearchOnly: true},
	{ID: Snooze, Category: CategoryThread, Title: "Snooze thread", Slash: "snooze", Args: "[time, duration, or reset]", SearchOnly: true},
	{ID: Unsnooze, Category: CategoryThread, Title: "Unsnooze thread", Slash: "unsnooze", Args: "", SearchOnly: true},
	{ID: Quote, Category: CategoryThread, Title: "Quote reply or plan", Slash: "quote", SearchOnly: true},
	{ID: MessageCopy, Category: CategoryThread, Title: "Copy reply", Slash: "copy", Args: "[all|pick|id|pr|ref]", SearchOnly: true},
	{ID: TranscriptCopy, Category: CategoryThread, Title: "Copy transcript", SearchOnly: true},
	{ID: ThreadExport, Category: CategoryThread, Title: "Export thread", Slash: "export", Args: "[path]", SearchOnly: true},
	{ID: ThreadImport, Category: CategoryThread, Title: "Import session", Slash: "import", Args: "[path]", SearchOnly: true},
	{ID: PRsOpen, Category: CategoryView, Title: "Pull requests", Slash: "prs", SearchOnly: true},
	{ID: IssuesOpen, Category: CategoryView, Title: "Issues", Slash: "issues", SearchOnly: true},
	{ID: SchedulesOpen, Category: CategoryView, Title: "Schedules", Slash: "schedules", SearchOnly: true},
	{ID: ThreadNew, Category: CategoryThread, Title: "New thread", Leader: "n", Hint: "new", Slash: "new", Args: "[title]", Suggested: true},
	{ID: ThreadWorktree, Category: CategoryThread, Title: "New thread in a worktree", Slash: "worktree", Args: "[branch] [base]", SearchOnly: true},
	{ID: ThreadsOpen, Category: CategoryThread, Title: "Switch thread or project", Keys: []string{"ctrl+o"}, Leader: "l", Hint: "threads", Slash: "threads", Aliases: []string{"sessions", "open", "search"}, Args: "[query]", Suggested: true},
	{ID: ThreadNext, Category: CategoryThread, Title: "Next thread", Keys: []string{"ctrl+tab", "alt+."}, SearchOnly: true},
	{ID: ThreadPrev, Category: CategoryThread, Title: "Previous thread", Keys: []string{"ctrl+shift+tab", "alt+,"}, SearchOnly: true},
	{ID: ThreadRecent, Category: CategoryThread, Title: "Switch to recent thread", Keys: []string{"alt+r"}, SearchOnly: true},
	{ID: NavBack, Category: CategoryThread, Title: "Navigate back", Keys: []string{"alt+-", "ctrl+alt+left"}, SearchOnly: true},
	{ID: NavForward, Category: CategoryThread, Title: "Navigate forward", Keys: []string{"alt+=", "ctrl+alt+right"}, SearchOnly: true},
	{ID: ThreadWaiting, Category: CategoryThread, Title: "Next waiting thread", Leader: "w", Hint: "waiting", Keys: []string{"alt+w"}},
	{ID: ProjectAdd, Category: CategoryThread, Title: "Add or relocate a project directory", Slash: "project", Args: "add [path] | relocate [path]", SearchOnly: true},
	{ID: ProjectInit, Category: CategoryThread, Title: "Initialize AGENTS.md project instructions", Slash: "init", Args: "[--force]", SearchOnly: true},
	{ID: ThreadRename, Category: CategoryThread, Title: "Rename thread", Leader: "R", Hint: "rename", Slash: "rename", Args: "[title]", SearchOnly: true},
	{ID: ThreadRetitle, Category: CategoryThread, Title: "Regenerate thread title", Slash: "retitle", SearchOnly: true},
	{ID: ThreadTags, Category: CategoryThread, Title: "Edit thread tags", Slash: "tags", Aliases: []string{"tag"}, Args: "[tag,...]", SearchOnly: true},
	{ID: ThreadPin, Category: CategoryThread, Title: "Pin or unpin thread", Slash: "pin", SearchOnly: true},
	{ID: ThreadSettle, Category: CategoryThread, Title: "Settle or reactivate thread", Slash: "settle", SearchOnly: true},
	{ID: ThreadAutoSettle, Category: CategoryThread, Title: "Toggle automatic settlement", Slash: "auto-settle", SearchOnly: true},
	{ID: ThreadRestartSession, Category: CategoryThread, Title: "Restart agent session", Slash: "restart-session", SearchOnly: true},
	{ID: ThreadGoal, Category: CategoryThread, Title: "Manage autonomous thread goal", Slash: "goal", Args: "[criteria|pause|resume|clear]", SearchOnly: true},
	{ID: ThreadAddDir, Category: CategoryThread, Title: "Add an external directory to this thread", Slash: "add-dir", Args: "<path>", NeedsArgs: true, SearchOnly: true},
	{ID: ThreadDirs, Category: CategoryThread, Title: "List or remove attached thread directories", Slash: "dirs", Args: "[remove <path>]", SearchOnly: true},
	{ID: ThreadArchive, Category: CategoryThread, Title: "Archive or unarchive thread", Slash: "archive", SearchOnly: true},
	{ID: ThreadDelete, Category: CategoryThread, Title: "Delete thread", Slash: "delete", SearchOnly: true},
	{ID: ThreadFork, Category: CategoryThread, Title: "Fork thread", Slash: "fork", Args: "[title]", SearchOnly: true},
	{ID: ThreadSideChat, Category: CategoryThread, Title: "Open side chat", Slash: "side", Aliases: []string{"side-chat", "sidechat"}, Args: "[new] [prompt]", SearchOnly: true},
	{ID: ThreadMergeBack, Category: CategoryThread, Title: "Merge this fork back into its parent", Slash: "merge-back", SearchOnly: true},
	{ID: ThreadUndo, Category: CategoryThread, Title: "Undo the last thread change", Keys: []string{"ctrl+z"}, Hidden: true},

	{ID: RunStop, Category: CategoryPrompt, Title: "Stop run", Slash: "stop", Args: "[reason]"},
	{ID: RunCancelResume, Category: CategoryPrompt, Title: "Cancel usage limit auto-resume", Slash: "cancel-resume", SearchOnly: true},
	{ID: RunSteer, Category: CategoryPrompt, Title: "Steer the running turn", Slash: "steer", Args: "<instruction>", NeedsArgs: true, Hidden: true},
	{ID: RunQueue, Category: CategoryPrompt, Title: "Queue a follow-up", Slash: "queue", Args: "<message>", NeedsArgs: true, Hidden: true},
	{ID: InputAlternate, Scope: Composer, Category: CategoryPrompt, Title: "Send as the other follow-up, steer or queue", Leader: "enter", Hint: "other follow-up", SearchOnly: true},
	{ID: InputBackground, Scope: Composer, Category: CategoryPrompt, Title: "Send in background or advance to next thread", Keys: []string{"ctrl+enter", "alt+n"}, SearchOnly: true},
	{ID: QueuePromote, Scope: Composer, Category: CategoryPrompt, Title: "Steer with the next queued prompt", Keys: []string{"alt+s"}, SearchOnly: true},
	{ID: QueueEdit, Scope: Composer, Category: CategoryPrompt, Title: "Edit the latest queued prompt", Keys: []string{"alt+up"}, SearchOnly: true},
	{ID: QueueCancel, Scope: Composer, Category: CategoryPrompt, Title: "Cancel the latest queued prompt", Keys: []string{"alt+x"}, SearchOnly: true},
	{ID: QueueResume, Category: CategoryPrompt, Title: "Resume the held queue", Slash: "resume", SearchOnly: true},
	{ID: QueueOpen, Category: CategoryPrompt, Title: "Manage queued prompts", Slash: "queued", SearchOnly: true},
	{ID: RunRetry, Category: CategoryPrompt, Title: "Retry the failed worktree or setup step", Slash: "retry", SearchOnly: true},
	{ID: InputStash, Scope: Composer, Category: CategoryPrompt, Title: "Stash or restore the draft", Keys: []string{"ctrl+s"}, SearchOnly: true},
	{ID: InputHistory, Scope: Composer, Category: CategoryPrompt, Title: "Search prompt history", Keys: []string{"ctrl+r"}, Slash: "history", Args: "[query]", SearchOnly: true},
	{ID: ComposerEditor, Scope: Composer, Category: CategoryPrompt, Title: "Edit prompt in external editor", Leader: "v", Hint: "editor", Keys: []string{"alt+e"}, Slash: "editor", Args: "[text]"},
	{ID: InputAttach, Scope: Composer, Category: CategoryPrompt, Title: "Attach a file or image", Slash: "attach", Args: "<path>", NeedsArgs: true, SearchOnly: true},
	{ID: InputPasteImage, Scope: Composer, Category: CategoryPrompt, Title: "Paste an image from the clipboard", Keys: []string{"ctrl+v", "alt+v"}, Slash: "paste-image", SearchOnly: true},
	{ID: InputPasteRaw, Scope: Composer, Category: CategoryPrompt, Title: "Paste last redacted secret as raw text", Keys: []string{"alt+u"}, SearchOnly: true},
	{ID: InputNewline, Scope: Composer, Category: CategoryPrompt, Title: "Insert a newline", Keys: []string{"shift+enter", "ctrl+j", "alt+enter"}, Hidden: true},

	{ID: ModelsOpen, Category: CategoryModel, Title: "Switch model", Leader: "m", Hint: "models", Slash: "models", Aliases: []string{"model"}, Args: "[model]", Suggested: true},
	{ID: ProvidersOpen, Category: CategoryModel, Title: "Switch provider", Slash: "provider", Args: "[instance] [model]", Hidden: true},
	{ID: ConnectOpen, Category: CategoryModel, Title: "Connect provider", Slash: "connect", SearchOnly: true},
	{ID: LoginOpen, Category: CategoryModel, Title: "Sign in to provider", Slash: "login", Aliases: []string{"auth"}, Args: "[provider]", SearchOnly: true},
	{ID: EffortCycle, Category: CategoryModel, Title: "Cycle reasoning effort", Keys: []string{"ctrl+t"}, SearchOnly: true},
	{ID: EffortOpen, Category: CategoryModel, Title: "Change reasoning effort", Slash: "effort", Args: "[level]"},
	{ID: SpeedSet, Category: CategoryModel, Title: "Change speed", Slash: "speed", Aliases: []string{"fast"}, Args: "[on|off]", SearchOnly: true},
	{ID: PermissionsOpen, Category: CategoryModel, Title: "Change permissions (runtime_mode)", Leader: "p", Hint: "permissions", Slash: "permissions", Args: "[mode]"},
	{ID: ToolApprovalsOpen, Category: CategoryView, Title: "Manage tool approvals", Slash: "approvals", Aliases: []string{"tool-approvals"}, SearchOnly: true},
	{ID: ModeSet, Category: CategoryModel, Title: "Switch interaction mode (interaction_mode)", Leader: "a", Hint: "mode", Slash: "mode", Args: "[mode]", SearchOnly: true},
	{ID: ModeToggle, Scope: Composer, Category: CategoryModel, Title: "Toggle plan interaction mode", Keys: []string{"shift+tab"}, Slash: "plan", Suggested: true},
	{ID: DraftWorktree, Category: CategoryModel, Title: "Toggle local or new worktree", SearchOnly: true},
	{ID: ModelsRefresh, Category: CategoryModel, Title: "Refresh provider models", SearchOnly: true},

	{ID: SidebarToggle, Category: CategoryView, Title: "Toggle sidebar", Leader: "b", Hint: "sidebar", SearchOnly: true},
	{ID: SidebarScrollUp, Category: CategoryView, Title: "Scroll sidebar up", Keys: []string{"alt+pgup", "alt+k"}, Hidden: true},
	{ID: SidebarScrollDown, Category: CategoryView, Title: "Scroll sidebar down", Keys: []string{"alt+pgdown", "alt+j"}, Hidden: true},
	{ID: ThemeSet, Category: CategoryView, Title: "Change theme", Slash: "theme", Args: "[auto|dark|light]", SearchOnly: true},
	{ID: StatusOpen, Category: CategoryView, Title: "View status", Leader: "s", Hint: "status", Slash: "status", Suggested: true},
	{ID: RulesOpen, Category: CategoryView, Title: "Inspect active instructions", Slash: "instructions", Aliases: []string{"rules", "memory"}, SearchOnly: true},
	{ID: MCPOpen, Category: CategoryView, Title: "Manage MCP servers", Slash: "mcp", SearchOnly: true},
	{ID: UsageOpen, Category: CategoryView, Title: "View usage and limits", Slash: "usage", Aliases: []string{"usage-limits", "limits"}},
	{ID: ErrorsOpen, Category: CategoryView, Title: "View recent errors", Slash: "errors", SearchOnly: true},
	{ID: RecoverOpen, Category: CategoryView, Title: "Recover failed background work", Slash: "recover", SearchOnly: true},
	{ID: DiffOpen, Category: CategoryView, Title: "View diff", Leader: "d", Hint: "diff", Slash: "diff", Args: "[checkpoint]", Suggested: true},
	{ID: CheckpointsOpen, Category: CategoryView, Title: "Show checkpoints", Slash: "checkpoints", Aliases: []string{"checkpoint", "timeline"}, SearchOnly: true},
	{ID: TranscriptExpand, Category: CategoryView, Title: "Expand or collapse tool output", Leader: "e", Hint: "details", SearchOnly: true},
	{ID: TranscriptVisibility, Category: CategoryView, Title: "Cycle tool-call visibility", Leader: "z", Hint: "visibility", Slash: "visibility", Aliases: []string{"zen"}, Args: "[show_all|hide_successful|hide_all|zen]", SearchOnly: true},
	{ID: TranscriptToggleBlock, Category: CategoryView, Title: "Toggle focused transcript block", Leader: "o", Hint: "block", Keys: []string{"alt+o"}},
	{ID: TranscriptInspectBlock, Category: CategoryView, Title: "Inspect focused transcript block", Keys: []string{"alt+i"}, SearchOnly: true},
	{ID: TranscriptPrevBlock, Category: CategoryView, Title: "Target previous transcript block", Keys: []string{"alt+["}, Hidden: true},
	{ID: TranscriptNextBlock, Category: CategoryView, Title: "Target next transcript block", Keys: []string{"alt+]"}, Hidden: true},
	{ID: TranscriptPrevTurn, Category: CategoryView, Title: "Jump to the previous prompt", Keys: []string{"ctrl+alt+up"}, SearchOnly: true},
	{ID: TranscriptNextTurn, Category: CategoryView, Title: "Jump to the next prompt", Keys: []string{"ctrl+alt+down"}, SearchOnly: true},
	{ID: TranscriptFind, Category: CategoryView, Title: "Find in thread", Keys: []string{"ctrl+f"}, Leader: "f", Hint: "find", Slash: "find", Args: "[query]"},
	{ID: Rollback, Category: CategoryView, Title: "Undo the last turn", Leader: "u", Hint: "undo", Slash: "undo", Aliases: []string{"rollback"}, Args: "[checkpoint]", SearchOnly: true},
	{ID: Redo, Category: CategoryView, Title: "Redo the last rollback", Leader: "r", Hint: "redo", Slash: "redo", SearchOnly: true},
	{ID: SubagentsOpen, Category: CategoryView, Title: "Show subagents", SearchOnly: true},
	{ID: WorkflowsOpen, Category: CategoryView, Title: "Show workflows", Slash: "workflows", Aliases: []string{"workflow"}, Args: "[resume|list|tools]", SearchOnly: true},
	{ID: ShellOpen, Category: CategoryView, Title: "Open workspace shell", Leader: "t", Hint: "shell", Slash: "shell", Args: "[new|list]", SearchOnly: true},
	{ID: EditorOpen, Category: CategoryView, Title: "Edit workspace file", Slash: "edit", Args: "[path]", SearchOnly: true},
	{ID: ExecCommand, Category: CategoryView, Title: "Run command in workspace", Slash: "exec", Args: "<command>", NeedsArgs: true, SearchOnly: true},
	{ID: ScriptRun, Category: CategoryView, Title: "Run project script", Slash: "run", Args: "[name]", SearchOnly: true},
	{ID: ScrollPageUp, Scope: Composer, Category: CategoryView, Title: "Scroll up a page", Keys: []string{"pgup"}, Hidden: true},
	{ID: ScrollPageDown, Scope: Composer, Category: CategoryView, Title: "Scroll down a page", Keys: []string{"pgdown"}, Hidden: true},
	{ID: ScrollHalfUp, Scope: Composer, Category: CategoryView, Title: "Scroll up half a page", Keys: []string{"ctrl+u"}, Hidden: true},
	{ID: ScrollHalfDown, Scope: Composer, Category: CategoryView, Title: "Scroll down half a page", Keys: []string{"ctrl+d"}, Hidden: true},
	{ID: ScrollLineUp, Scope: Composer, Category: CategoryView, Title: "Scroll up a line", Keys: []string{"ctrl+up"}, Hidden: true},
	{ID: ScrollLineDown, Scope: Composer, Category: CategoryView, Title: "Scroll down a line", Keys: []string{"ctrl+down"}, Hidden: true},
	{ID: ScrollTop, Scope: Composer, Category: CategoryView, Title: "Jump to the first message", Keys: []string{"ctrl+g", "home"}, Hidden: true},
	{ID: ScrollBottom, Scope: Composer, Category: CategoryView, Title: "Jump to the latest message", Keys: []string{"ctrl+alt+g", "end"}, Hidden: true},

	{ID: CommandsOpen, Category: CategoryApp, Title: "Show commands", Keys: []string{"ctrl+p"}, Hidden: true},
	{ID: DoctorOpen, Category: CategoryApp, Title: "Run doctor", Slash: "doctor", SearchOnly: true},
	{ID: TriageOpen, Category: CategoryApp, Title: "Start guided triage", Slash: "triage", SearchOnly: true},
	{ID: HelpOpen, Category: CategoryApp, Title: "Help", Keys: []string{"?"}, Slash: "help"},
	{ID: StateRefresh, Category: CategoryApp, Title: "Reload threads and workflows", SearchOnly: true},
	{ID: Reconnect, Category: CategoryApp, Title: "Reconnect to server", Slash: "reconnect", SearchOnly: true},
	{ID: AppInterrupt, Category: CategoryApp, Title: "Clear the draft, interrupt, or quit", Keys: []string{"ctrl+c"}, Hidden: true},
	{ID: AppQuit, Category: CategoryApp, Title: "Quit", Leader: "q", Hint: "quit", Slash: "quit", Aliases: []string{"exit"}},
}

type Context struct {
	ComposerEmpty bool
	DiffOpen      bool
	RunActive     bool
}

type Predicate uint8

const (
	PredComposerEmpty Predicate = iota + 1
	PredDiffOpen
	PredRunActive
)

type Term struct {
	Predicate Predicate
	Negated   bool
}

type WhenExpr struct {
	clauses [][]Term
}

var whenComposerEmpty = WhenExpr{clauses: [][]Term{{{Predicate: PredComposerEmpty}}}}

func ParseWhen(raw string) (WhenExpr, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return WhenExpr{}, nil
	}
	orParts := strings.Split(trimmed, "||")
	clauses := make([][]Term, 0, len(orParts))
	for _, orPart := range orParts {
		orTrimmed := strings.TrimSpace(orPart)
		if orTrimmed == "" {
			return WhenExpr{}, fmt.Errorf("empty clause in %q", raw)
		}
		andParts := strings.Split(orTrimmed, "&&")
		terms := make([]Term, 0, len(andParts))
		for _, andPart := range andParts {
			tok := strings.TrimSpace(andPart)
			if tok == "" {
				return WhenExpr{}, fmt.Errorf("empty term in %q", raw)
			}
			negated := false
			for strings.HasPrefix(tok, "!") {
				negated = !negated
				tok = strings.TrimSpace(tok[1:])
			}
			pred, ok := parsePredicate(tok)
			if !ok {
				return WhenExpr{}, fmt.Errorf("unknown predicate %q", tok)
			}
			terms = append(terms, Term{Predicate: pred, Negated: negated})
		}
		clauses = append(clauses, terms)
	}
	return WhenExpr{clauses: clauses}, nil
}

func parsePredicate(name string) (Predicate, bool) {
	switch name {
	case "composerEmpty":
		return PredComposerEmpty, true
	case "diffOpen":
		return PredDiffOpen, true
	case "runActive":
		return PredRunActive, true
	default:
		return 0, false
	}
}

func (w WhenExpr) IsZero() bool {
	return len(w.clauses) == 0
}

func (w WhenExpr) Matches(ctx Context) bool {
	if len(w.clauses) == 0 {
		return true
	}
	for _, clause := range w.clauses {
		if matchClause(clause, ctx) {
			return true
		}
	}
	return false
}

func (w WhenExpr) matchesWith(ctx Context, pred Predicate) bool {
	for _, clause := range w.clauses {
		if !matchClause(clause, ctx) {
			continue
		}
		if slices.Contains(clause, Term{Predicate: pred}) {
			return true
		}
	}
	return false
}

func matchClause(clause []Term, ctx Context) bool {
	for _, term := range clause {
		var val bool
		switch term.Predicate {
		case PredComposerEmpty:
			val = ctx.ComposerEmpty
		case PredDiffOpen:
			val = ctx.DiffOpen
		case PredRunActive:
			val = ctx.RunActive
		}
		if term.Negated {
			val = !val
		}
		if !val {
			return false
		}
	}
	return true
}

func (w WhenExpr) Equal(other WhenExpr) bool {
	return slices.EqualFunc(w.clauses, other.clauses, func(a, b []Term) bool {
		return slices.Equal(a, b)
	})
}

type Rule struct {
	Key     string
	Command ID
	When    string
	Unbind  bool
}

type Options struct {
	LeaderKey    string
	SendShortcut string
	Rules        []Rule
}

type keyBinding struct {
	command ID
	scope   Scope
	key     string
	when    WhenExpr
}

type leaderBinding struct {
	command ID
	key     string
	when    WhenExpr
}

type Registry struct {
	leaderKey string
	commands  []Command
	byID      map[ID]int
	keys      []keyBinding
	leaders   []leaderBinding
	preferKey map[ID]bool
}

var defaultRegistry = mustDefaultRegistry()

func mustDefaultRegistry() *Registry {
	reg, _ := NewRegistry(Options{})
	return reg
}

func DefaultRegistry() *Registry {
	return defaultRegistry
}

func NewRegistry(opts Options) (*Registry, []string) {
	var warnings []string

	leaderKey := LeaderKey
	if raw := strings.TrimSpace(opts.LeaderKey); raw != "" {
		normalized := normalizeKeyToken(raw)
		if validKeyToken(normalized) {
			leaderKey = normalized
		} else {
			warnings = append(warnings, fmt.Sprintf("invalid leader_key %q (using %s)", opts.LeaderKey, LeaderKey))
		}
	}

	cmds := make([]Command, len(commands))
	byID := make(map[ID]int, len(commands))
	for i, c := range commands {
		c.Keys = slices.Clone(c.Keys)
		c.Aliases = slices.Clone(c.Aliases)
		cmds[i] = c
		byID[c.ID] = i
	}

	if strings.EqualFold(strings.TrimSpace(opts.SendShortcut), "ctrl+enter") {
		for _, id := range []ID{InputNewline, InputBackground} {
			if idx, ok := byID[id]; ok {
				cmds[idx].Keys = slices.DeleteFunc(cmds[idx].Keys, func(k string) bool {
					return k == "ctrl+enter"
				})
			}
		}
	}

	var kbs []keyBinding
	var lbs []leaderBinding
	for _, c := range cmds {
		for _, k := range c.Keys {
			kbs = append(kbs, keyBinding{
				command: c.ID,
				scope:   c.Scope,
				key:     k,
				when:    defaultKeyWhen(c.ID, k),
			})
		}
		if c.Leader != "" {
			lbs = append(lbs, leaderBinding{
				command: c.ID,
				key:     c.Leader,
			})
		}
	}

	preferKey := map[ID]bool{ThreadWaiting: true}
	for _, rule := range opts.Rules {
		targetID := canonicalID(rule.Command)
		idx, ok := byID[targetID]
		if !ok {
			warnings = append(warnings, fmt.Sprintf("unknown keybinding command %q", rule.Command))
			continue
		}
		whenExpr, err := ParseWhen(rule.When)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("invalid when %q for %s: %v", rule.When, rule.Command, err))
			continue
		}
		cmd := cmds[idx]

		if rule.Unbind {
			if strings.TrimSpace(rule.Key) == "" {
				kbs = slices.DeleteFunc(kbs, func(b keyBinding) bool {
					return b.command == targetID && (whenExpr.IsZero() || b.when.Equal(whenExpr))
				})
				lbs = slices.DeleteFunc(lbs, func(b leaderBinding) bool {
					return b.command == targetID && (whenExpr.IsZero() || b.when.Equal(whenExpr))
				})
				continue
			}
			isLeader, parsedKey, ok := parseRuleKey(rule.Key, leaderKey)
			if !ok {
				warnings = append(warnings, fmt.Sprintf("invalid key %q for %s", rule.Key, rule.Command))
				continue
			}
			if isLeader {
				lbs = slices.DeleteFunc(lbs, func(b leaderBinding) bool {
					return b.command == targetID && b.key == parsedKey && (whenExpr.IsZero() || b.when.Equal(whenExpr))
				})
			} else {
				kbs = slices.DeleteFunc(kbs, func(b keyBinding) bool {
					return b.command == targetID && b.key == parsedKey && (whenExpr.IsZero() || b.when.Equal(whenExpr))
				})
			}
			continue
		}

		isLeader, parsedKey, ok := parseRuleKey(rule.Key, leaderKey)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("invalid key %q for %s", rule.Key, rule.Command))
			continue
		}
		if isLeader {
			lbs = slices.DeleteFunc(lbs, func(b leaderBinding) bool {
				return b.key == parsedKey && b.when.Equal(whenExpr)
			})
			lbs = append([]leaderBinding{{command: targetID, key: parsedKey, when: whenExpr}}, lbs...)
			preferKey[targetID] = false
		} else {
			kbs = slices.DeleteFunc(kbs, func(b keyBinding) bool {
				return b.scope == cmd.Scope && b.key == parsedKey && b.when.Equal(whenExpr)
			})
			kbs = append([]keyBinding{{command: targetID, scope: cmd.Scope, key: parsedKey, when: whenExpr}}, kbs...)
			preferKey[targetID] = true
		}
	}

	var shadowed []ID
	keptKeys := make([]keyBinding, 0, len(kbs))
	hasInterruptBinding := false
	for _, b := range kbs {
		if b.command == AppInterrupt {
			hasInterruptBinding = true
		}
		if b.key != leaderKey {
			keptKeys = append(keptKeys, b)
			continue
		}
		if b.command == AppInterrupt {
			keptKeys = append(keptKeys, b)
			if !slices.Contains(shadowed, b.command) {
				shadowed = append(shadowed, b.command)
				warnings = append(warnings, fmt.Sprintf("leader_key %q conflicts with %s", leaderKey, b.command))
			}
			continue
		}
		if !slices.Contains(shadowed, b.command) {
			shadowed = append(shadowed, b.command)
			warnings = append(warnings, fmt.Sprintf("leader_key %q shadows direct binding for %s", leaderKey, b.command))
		}
	}
	kbs = keptKeys
	if !hasInterruptBinding && leaderKey == "ctrl+c" {
		warnings = append(warnings, fmt.Sprintf("leader_key %q conflicts with %s fallback", leaderKey, AppInterrupt))
	}

	for i := range cmds {
		id := cmds[i].ID
		var keys []string
		for _, b := range kbs {
			if b.command == id && !slices.Contains(keys, b.key) {
				keys = append(keys, b.key)
			}
		}
		leader := ""
		for _, b := range lbs {
			if b.command == id {
				leader = b.key
				break
			}
		}
		cmds[i].Keys = keys
		cmds[i].Leader = leader
	}

	return &Registry{
		leaderKey: leaderKey,
		commands:  cmds,
		byID:      byID,
		keys:      kbs,
		leaders:   lbs,
		preferKey: preferKey,
	}, warnings
}

func defaultKeyWhen(id ID, key string) WhenExpr {
	switch {
	case id == ScrollHalfUp && key == "ctrl+u",
		id == ScrollHalfDown && key == "ctrl+d",
		id == ScrollTop && key == "home",
		id == ScrollBottom && key == "end",
		id == HelpOpen && key == "?":
		return whenComposerEmpty
	default:
		return WhenExpr{}
	}
}

func validKeyToken(tok string) bool {
	return config.ValidKeyToken(tok)
}

func normalizeKeyToken(s string) string {
	return config.NormalizeKeyToken(s)
}

func parseRuleKey(raw, leaderKey string) (bool, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, "", false
	}
	fields := strings.Fields(trimmed)
	switch len(fields) {
	case 1:
		k := normalizeKeyToken(fields[0])
		if !validKeyToken(k) {
			return false, "", false
		}
		return false, k, true
	case 2:
		prefix := normalizeKeyToken(fields[0])
		suffix := normalizeKeyToken(fields[1])
		if (prefix == "leader" || prefix == "<leader>" || prefix == leaderKey) && validKeyToken(suffix) {
			return true, suffix, true
		}
		return false, "", false
	default:
		return false, "", false
	}
}

func (r *Registry) LeaderKey() string {
	return r.leaderKey
}

func (r *Registry) Commands() []Command {
	out := make([]Command, len(r.commands))
	for i, c := range r.commands {
		c.Keys = slices.Clone(c.Keys)
		c.Aliases = slices.Clone(c.Aliases)
		out[i] = c
	}
	return out
}

func (r *Registry) All() iter.Seq[Command] {
	return slices.Values(r.commands)
}

func canonicalID(id ID) ID {
	switch id {
	case OpenProject, Search:
		return ThreadsOpen
	default:
		return id
	}
}

func (r *Registry) Command(id ID) (Command, bool) {
	idx, ok := r.byID[canonicalID(id)]
	if !ok {
		return Command{}, false
	}
	c := r.commands[idx]
	c.Keys = slices.Clone(c.Keys)
	c.Aliases = slices.Clone(c.Aliases)
	return c, true
}

func (r *Registry) ForKey(scope Scope, key string, ctx Context) (Command, bool) {
	for _, b := range r.keys {
		if b.scope == scope && b.key == key && b.when.Matches(ctx) {
			return r.Command(b.command)
		}
	}
	return Command{}, false
}

func (r *Registry) ForDiffKey(key string, ctx Context) (Command, bool) {
	if !ctx.DiffOpen {
		return Command{}, false
	}
	for _, b := range r.keys {
		if b.key == key && b.when.matchesWith(ctx, PredDiffOpen) {
			return r.Command(b.command)
		}
	}
	return Command{}, false
}

func (r *Registry) ForLeader(key string, ctx Context) (Command, bool) {
	if key == "" {
		return Command{}, false
	}
	for _, b := range r.leaders {
		if b.key == key && b.when.Matches(ctx) {
			return r.Command(b.command)
		}
	}
	return Command{}, false
}

func (r *Registry) ForSlash(name string) (Command, bool) {
	if name == "" {
		return Command{}, false
	}
	for _, c := range r.commands {
		if c.Slash == name || slices.Contains(c.Aliases, name) {
			return r.Command(c.ID)
		}
	}
	return Command{}, false
}

func (r *Registry) IsInterruptKey(key string) bool {
	hasBinding := false
	for _, b := range r.keys {
		if b.command != AppInterrupt {
			continue
		}
		hasBinding = true
		if b.key == key {
			return true
		}
	}
	return !hasBinding && key == "ctrl+c"
}

func (r *Registry) Shortcut(c Command) string {
	if r.preferKey[c.ID] && len(c.Keys) > 0 {
		return c.Keys[0]
	}
	switch {
	case c.Leader != "":
		return r.leaderKey + " " + c.Leader
	case len(c.Keys) > 0:
		return c.Keys[0]
	default:
		return ""
	}
}

func (r *Registry) ShortcutFor(id ID) string {
	c, ok := r.Command(id)
	if !ok {
		return ""
	}
	return r.Shortcut(c)
}

func (r *Registry) DisplayBindings(c Command) []string {
	bindings := slices.Clone(c.Keys[:min(len(c.Keys), 2)])
	if c.Leader != "" {
		bindings = append(bindings, r.leaderKey+" "+c.Leader)
	}
	return bindings
}

func Commands() []Command { return defaultRegistry.Commands() }

func All() iter.Seq[Command] { return defaultRegistry.All() }

func ForKey(scope Scope, key string) (Command, bool) {
	return defaultRegistry.ForKey(scope, key, Context{ComposerEmpty: true})
}

func ForLeader(key string) (Command, bool) {
	return defaultRegistry.ForLeader(key, Context{ComposerEmpty: true})
}

func ForSlash(name string) (Command, bool) {
	return defaultRegistry.ForSlash(name)
}

func IsBuiltinSlash(name string) bool {
	trimmed := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/"))
	if trimmed == "" {
		return false
	}
	if trimmed == "clear" {
		return true
	}
	_, ok := defaultRegistry.ForSlash(trimmed)
	return ok
}
