package keymap

import "slices"

type ID string

const (
	AppQuit               ID = "app.quit"
	AppInterrupt          ID = "app.interrupt"
	CommandsOpen          ID = "commands.open"
	HelpOpen              ID = "help.open"
	Scratch               ID = "scratch.open"
	Snooze                ID = "snooze.open"
	Unsnooze              ID = "unsnooze.open"
	Search                ID = "search.open"
	Quote                 ID = "message.quote"
	MessageCopy           ID = "message.copy"
	TranscriptCopy        ID = "transcript.copy"
	ThreadExport          ID = "thread.export"
	PRsOpen               ID = "prs.open"
	IssuesOpen            ID = "issues.open"
	SchedulesOpen         ID = "schedules.open"
	ThreadNew             ID = "thread.new"
	ThreadWorktree        ID = "thread.new_worktree"
	ThreadRename          ID = "thread.rename"
	ThreadRetitle         ID = "thread.retitle"
	ThreadPin             ID = "thread.pin"
	ThreadSettle          ID = "thread.settle"
	ThreadAutoSettle      ID = "thread.auto-settle"
	ThreadArchive         ID = "thread.archive"
	ThreadDelete          ID = "thread.delete"
	ThreadFork            ID = "thread.fork"
	ThreadMergeBack       ID = "thread.merge-back"
	ThreadsOpen           ID = "threads.open"
	ThreadNext            ID = "thread.next"
	ThreadPrev            ID = "thread.previous"
	ThreadRecent          ID = "thread.recent"
	NavBack               ID = "navigation.back"
	NavForward            ID = "navigation.forward"
	ThreadWaiting         ID = "thread.waiting"
	OpenProject           ID = "open.open"
	ProjectAdd            ID = "project.add"
	ProjectInit           ID = "project.init"
	ThreadUndo            ID = "thread.undo"
	RunStop               ID = "run.stop"
	RunSteer              ID = "run.steer"
	RunQueue              ID = "run.queue"
	RunRetry              ID = "run.retry"
	QueuePromote          ID = "queue.promote"
	QueueEdit             ID = "queue.edit"
	QueueCancel           ID = "queue.cancel"
	QueueResume           ID = "queue.resume"
	QueueOpen             ID = "queue.open"
	ModelsOpen            ID = "models.open"
	ModelsRefresh         ID = "models.refresh"
	ProvidersOpen         ID = "providers.open"
	ConnectOpen           ID = "connect.open"
	DoctorOpen            ID = "doctor.open"
	EffortOpen            ID = "effort.open"
	EffortCycle           ID = "effort.cycle"
	SpeedSet              ID = "speed.set"
	PermissionsOpen       ID = "permissions.open"
	ToolApprovalsOpen     ID = "approvals.open"
	ModeSet               ID = "mode.set"
	ModeToggle            ID = "mode.toggle"
	DraftWorktree         ID = "draft.worktree"
	DiffOpen              ID = "diff.open"
	CheckpointsOpen       ID = "checkpoints.open"
	Rollback              ID = "rollback.open"
	TranscriptExpand      ID = "transcript.expand"
	TranscriptToggleBlock ID = "transcript.toggle_block"
	TranscriptPrevBlock   ID = "transcript.prev_block"
	TranscriptNextBlock   ID = "transcript.next_block"
	SidebarToggle         ID = "sidebar.toggle"
	SidebarScrollUp       ID = "sidebar.scroll_up"
	SidebarScrollDown     ID = "sidebar.scroll_down"
	ThemeSet              ID = "theme.set"
	StatusOpen            ID = "status.open"
	RulesOpen             ID = "rules.open"
	UsageOpen             ID = "usage.open"
	ErrorsOpen            ID = "errors.open"
	SubagentsOpen         ID = "subagents.open"
	WorkflowsOpen         ID = "workflows.open"
	StateRefresh          ID = "state.refresh"
	ShellOpen             ID = "shell.open"
	EditorOpen            ID = "editor.open"
	ComposerEditor        ID = "composer.editor"
	ExecCommand           ID = "exec.run"
	Reconnect             ID = "connection.reconnect"
	InputStash            ID = "input.stash"
	InputHistory          ID = "input.history"
	InputAttach           ID = "input.attach"
	InputPasteImage       ID = "input.paste_image"
	InputNewline          ID = "input.newline"
	InputAlternate        ID = "input.alternate"
	InputBackground       ID = "input.background"
	ScrollPageUp          ID = "transcript.page_up"
	ScrollPageDown        ID = "transcript.page_down"
	ScrollHalfUp          ID = "transcript.half_up"
	ScrollHalfDown        ID = "transcript.half_down"
	ScrollLineUp          ID = "transcript.line_up"
	ScrollLineDown        ID = "transcript.line_down"
	ScrollTop             ID = "transcript.top"
	ScrollBottom          ID = "transcript.bottom"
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
	ID        ID
	Scope     Scope
	Category  string
	Title     string
	Keys      []string
	Leader    string
	Hint      string
	Slash     string
	Aliases   []string
	Args      string
	NeedsArgs bool
	Hidden    bool
	Suggested bool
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
	switch {
	case c.Leader != "":
		return LeaderKey + " " + c.Leader
	case len(c.Keys) > 0:
		return c.Keys[0]
	default:
		return ""
	}
}

var commands = []Command{
	{ID: Scratch, Category: CategoryThread, Title: "New scratch thread", Slash: "scratch", Args: "[title]"},
	{ID: Snooze, Category: CategoryThread, Title: "Snooze thread", Slash: "snooze", Args: "[time or duration]"},
	{ID: Unsnooze, Category: CategoryThread, Title: "Unsnooze thread", Slash: "unsnooze", Args: ""},
	{ID: Search, Category: CategoryThread, Title: "Search conversations", Slash: "search", Args: "[query]"},
	{ID: Quote, Category: CategoryThread, Title: "Quote reply or plan", Slash: "quote"},
	{ID: MessageCopy, Category: CategoryThread, Title: "Copy reply", Slash: "copy", Args: "[all|pick]"},
	{ID: TranscriptCopy, Category: CategoryThread, Title: "Copy transcript"},
	{ID: ThreadExport, Category: CategoryThread, Title: "Export thread", Slash: "export", Args: "[path]"},
	{ID: PRsOpen, Category: CategoryView, Title: "Pull requests", Slash: "prs"},
	{ID: IssuesOpen, Category: CategoryView, Title: "Issues", Slash: "issues"},
	{ID: SchedulesOpen, Category: CategoryView, Title: "Schedules", Slash: "schedules"},
	{ID: ThreadNew, Category: CategoryThread, Title: "New thread", Leader: "n", Hint: "new", Slash: "new", Args: "[title]", Suggested: true},
	{ID: ThreadWorktree, Category: CategoryThread, Title: "New thread in a worktree", Slash: "worktree", Args: "[branch] [base]"},
	{ID: ThreadsOpen, Category: CategoryThread, Title: "Switch thread", Leader: "l", Hint: "threads", Slash: "threads", Aliases: []string{"sessions"}, Suggested: true},
	{ID: ThreadNext, Category: CategoryThread, Title: "Next thread", Keys: []string{"ctrl+tab", "alt+."}},
	{ID: ThreadPrev, Category: CategoryThread, Title: "Previous thread", Keys: []string{"ctrl+shift+tab", "alt+,"}},
	{ID: ThreadRecent, Category: CategoryThread, Title: "Switch to recent thread", Keys: []string{"alt+r"}},
	{ID: NavBack, Category: CategoryThread, Title: "Navigate back", Keys: []string{"alt+-", "ctrl+alt+left"}},
	{ID: NavForward, Category: CategoryThread, Title: "Navigate forward", Keys: []string{"alt+=", "ctrl+alt+right"}},
	{ID: ThreadWaiting, Category: CategoryThread, Title: "Next waiting thread", Leader: "w", Hint: "waiting", Keys: []string{"alt+w"}},
	{ID: OpenProject, Category: CategoryThread, Title: "Open a thread or project", Keys: []string{"ctrl+o"}, Slash: "open", Suggested: true},
	{ID: ProjectAdd, Category: CategoryThread, Title: "Add a project directory", Slash: "project", Args: "add [path]"},
	{ID: ProjectInit, Category: CategoryThread, Title: "Initialize AGENTS.md project rules", Slash: "init", Args: "[--force]"},
	{ID: ThreadRename, Category: CategoryThread, Title: "Rename thread", Leader: "r", Hint: "rename", Slash: "rename", Args: "[title]"},
	{ID: ThreadRetitle, Category: CategoryThread, Title: "Regenerate thread title", Slash: "retitle"},
	{ID: ThreadPin, Category: CategoryThread, Title: "Pin or unpin thread", Slash: "pin"},
	{ID: ThreadSettle, Category: CategoryThread, Title: "Settle or reactivate thread", Slash: "settle"},
	{ID: ThreadAutoSettle, Category: CategoryThread, Title: "Toggle automatic settlement", Slash: "auto-settle"},
	{ID: ThreadArchive, Category: CategoryThread, Title: "Archive or unarchive thread", Slash: "archive"},
	{ID: ThreadDelete, Category: CategoryThread, Title: "Delete thread", Slash: "delete"},
	{ID: ThreadFork, Category: CategoryThread, Title: "Fork thread", Slash: "fork", Args: "[title]"},
	{ID: ThreadMergeBack, Category: CategoryThread, Title: "Merge this fork back into its parent", Slash: "merge-back"},
	{ID: ThreadUndo, Category: CategoryThread, Title: "Undo the last thread change", Keys: []string{"ctrl+z"}, Hidden: true},

	{ID: RunStop, Category: CategoryPrompt, Title: "Stop run", Slash: "stop", Args: "[reason]"},
	{ID: RunSteer, Category: CategoryPrompt, Title: "Steer the running turn", Slash: "steer", Args: "<instruction>", NeedsArgs: true, Hidden: true},
	{ID: RunQueue, Category: CategoryPrompt, Title: "Queue a follow-up", Slash: "queue", Args: "<message>", NeedsArgs: true, Hidden: true},
	{ID: InputAlternate, Scope: Composer, Category: CategoryPrompt, Title: "Send as the other follow-up, steer or queue", Leader: "enter", Hint: "other follow-up"},
	{ID: InputBackground, Scope: Composer, Category: CategoryPrompt, Title: "Send in background or advance to next thread", Keys: []string{"ctrl+enter", "alt+n"}},
	{ID: QueuePromote, Scope: Composer, Category: CategoryPrompt, Title: "Steer with the next queued prompt", Keys: []string{"alt+s"}},
	{ID: QueueEdit, Scope: Composer, Category: CategoryPrompt, Title: "Edit the latest queued prompt", Keys: []string{"alt+up"}},
	{ID: QueueCancel, Scope: Composer, Category: CategoryPrompt, Title: "Cancel the latest queued prompt", Keys: []string{"alt+x"}},
	{ID: QueueResume, Category: CategoryPrompt, Title: "Resume the held queue", Slash: "resume"},
	{ID: QueueOpen, Category: CategoryPrompt, Title: "Manage queued prompts", Slash: "queued"},
	{ID: RunRetry, Category: CategoryPrompt, Title: "Retry the failed worktree or setup step", Slash: "retry"},
	{ID: InputStash, Scope: Composer, Category: CategoryPrompt, Title: "Stash or restore the draft", Keys: []string{"ctrl+s"}},
	{ID: InputHistory, Scope: Composer, Category: CategoryPrompt, Title: "Search prompt history", Keys: []string{"ctrl+r"}, Slash: "history", Args: "[query]"},
	{ID: ComposerEditor, Scope: Composer, Category: CategoryPrompt, Title: "Edit prompt in external editor", Leader: "v", Hint: "editor", Keys: []string{"alt+e"}, Slash: "editor", Args: "[text]"},
	{ID: InputAttach, Scope: Composer, Category: CategoryPrompt, Title: "Attach a file or image", Slash: "attach", Args: "<path>", NeedsArgs: true},
	{ID: InputPasteImage, Scope: Composer, Category: CategoryPrompt, Title: "Paste an image from the clipboard", Keys: []string{"ctrl+v", "alt+v"}, Slash: "paste-image"},
	{ID: InputNewline, Scope: Composer, Category: CategoryPrompt, Title: "Insert a newline", Keys: []string{"shift+enter", "ctrl+j", "alt+enter"}, Hidden: true},

	{ID: ModelsOpen, Category: CategoryModel, Title: "Switch model", Leader: "m", Hint: "models", Slash: "models", Aliases: []string{"model"}, Args: "[model]", Suggested: true},
	{ID: ProvidersOpen, Category: CategoryModel, Title: "Switch provider", Slash: "provider", Args: "[instance] [model]", Hidden: true},
	{ID: ConnectOpen, Category: CategoryModel, Title: "Connect provider", Slash: "connect", Aliases: []string{"login", "auth"}},
	{ID: EffortCycle, Category: CategoryModel, Title: "Cycle reasoning effort", Keys: []string{"ctrl+t"}},
	{ID: EffortOpen, Category: CategoryModel, Title: "Change reasoning effort", Slash: "effort", Args: "[level]"},
	{ID: SpeedSet, Category: CategoryModel, Title: "Change speed", Slash: "speed", Aliases: []string{"fast"}, Args: "[on|off]"},
	{ID: PermissionsOpen, Category: CategoryModel, Title: "Change permissions", Leader: "p", Hint: "permissions", Slash: "permissions"},
	{ID: ToolApprovalsOpen, Category: CategoryView, Title: "Manage persisted tool approvals", Slash: "approvals", Aliases: []string{"tool-approvals"}},
	{ID: ModeSet, Category: CategoryModel, Title: "Switch mode", Leader: "a", Hint: "mode", Slash: "mode", Args: "[mode]"},
	{ID: ModeToggle, Scope: Composer, Category: CategoryModel, Title: "Toggle plan mode", Keys: []string{"shift+tab"}, Slash: "plan"},
	{ID: DraftWorktree, Category: CategoryModel, Title: "Toggle local or new worktree"},
	{ID: ModelsRefresh, Category: CategoryModel, Title: "Refresh provider models"},

	{ID: SidebarToggle, Category: CategoryView, Title: "Toggle sidebar", Leader: "b", Hint: "sidebar"},
	{ID: SidebarScrollUp, Category: CategoryView, Title: "Scroll sidebar up", Keys: []string{"alt+pgup", "alt+k"}, Hidden: true},
	{ID: SidebarScrollDown, Category: CategoryView, Title: "Scroll sidebar down", Keys: []string{"alt+pgdown", "alt+j"}, Hidden: true},
	{ID: ThemeSet, Category: CategoryView, Title: "Change theme", Slash: "theme", Args: "[auto|dark|light]"},
	{ID: StatusOpen, Category: CategoryView, Title: "View status", Leader: "s", Hint: "status", Slash: "status"},
	{ID: RulesOpen, Category: CategoryView, Title: "Inspect active instruction rules", Slash: "rules", Aliases: []string{"memory"}},
	{ID: UsageOpen, Category: CategoryView, Title: "View usage and limits", Slash: "usage", Aliases: []string{"usage-limits", "limits"}},
	{ID: ErrorsOpen, Category: CategoryView, Title: "View recent errors", Slash: "errors"},
	{ID: DiffOpen, Category: CategoryView, Title: "View diff", Leader: "d", Hint: "diff", Slash: "diff", Args: "[checkpoint]"},
	{ID: CheckpointsOpen, Category: CategoryView, Title: "Show checkpoints", Slash: "checkpoints", Aliases: []string{"checkpoint", "timeline"}},
	{ID: TranscriptExpand, Category: CategoryView, Title: "Expand or collapse tool output", Leader: "e", Hint: "details"},
	{ID: TranscriptToggleBlock, Category: CategoryView, Title: "Toggle focused transcript block", Leader: "o", Hint: "block", Keys: []string{"alt+o"}},
	{ID: TranscriptPrevBlock, Category: CategoryView, Title: "Target previous visible block", Keys: []string{"alt+["}, Hidden: true},
	{ID: TranscriptNextBlock, Category: CategoryView, Title: "Target next visible block", Keys: []string{"alt+]"}, Hidden: true},
	{ID: Rollback, Category: CategoryView, Title: "Undo the last turn", Leader: "u", Hint: "undo", Slash: "undo", Aliases: []string{"rollback"}, Args: "[checkpoint]"},
	{ID: SubagentsOpen, Category: CategoryView, Title: "Show subagents"},
	{ID: WorkflowsOpen, Category: CategoryView, Title: "Show workflows", Slash: "workflows", Aliases: []string{"workflow"}, Args: "[resume|list|tools]"},
	{ID: ShellOpen, Category: CategoryView, Title: "Open workspace shell", Leader: "t", Hint: "shell", Slash: "shell"},
	{ID: EditorOpen, Category: CategoryView, Title: "Edit workspace file", Slash: "edit", Args: "[path]"},
	{ID: ExecCommand, Category: CategoryView, Title: "Run command in workspace", Slash: "exec", Args: "<command>", NeedsArgs: true},
	{ID: ScrollPageUp, Scope: Composer, Category: CategoryView, Title: "Scroll up a page", Keys: []string{"pgup"}, Hidden: true},
	{ID: ScrollPageDown, Scope: Composer, Category: CategoryView, Title: "Scroll down a page", Keys: []string{"pgdown"}, Hidden: true},
	{ID: ScrollHalfUp, Scope: Composer, Category: CategoryView, Title: "Scroll up half a page", Keys: []string{"ctrl+u"}, Hidden: true},
	{ID: ScrollHalfDown, Scope: Composer, Category: CategoryView, Title: "Scroll down half a page", Keys: []string{"ctrl+d"}, Hidden: true},
	{ID: ScrollLineUp, Scope: Composer, Category: CategoryView, Title: "Scroll up a line", Keys: []string{"ctrl+up"}, Hidden: true},
	{ID: ScrollLineDown, Scope: Composer, Category: CategoryView, Title: "Scroll down a line", Keys: []string{"ctrl+down"}, Hidden: true},
	{ID: ScrollTop, Scope: Composer, Category: CategoryView, Title: "Jump to the first message", Keys: []string{"ctrl+g", "home"}, Hidden: true},
	{ID: ScrollBottom, Scope: Composer, Category: CategoryView, Title: "Jump to the latest message", Keys: []string{"ctrl+alt+g", "end"}, Hidden: true},

	{ID: CommandsOpen, Category: CategoryApp, Title: "Show commands", Keys: []string{"ctrl+p"}, Hidden: true},
	{ID: DoctorOpen, Category: CategoryApp, Title: "Run doctor", Slash: "doctor"},
	{ID: HelpOpen, Category: CategoryApp, Title: "Help", Keys: []string{"?"}, Slash: "help"},
	{ID: StateRefresh, Category: CategoryApp, Title: "Reload threads and workflows"},
	{ID: Reconnect, Category: CategoryApp, Title: "Reconnect to server", Slash: "reconnect"},
	{ID: AppInterrupt, Category: CategoryApp, Title: "Clear the draft, interrupt, or quit", Keys: []string{"ctrl+c"}, Hidden: true},
	{ID: AppQuit, Category: CategoryApp, Title: "Quit", Leader: "q", Hint: "quit", Slash: "quit", Aliases: []string{"exit"}},
}

func Commands() []Command { return slices.Clone(commands) }

func ForKey(scope Scope, key string) (Command, bool) {
	return find(func(c Command) bool { return c.Scope == scope && slices.Contains(c.Keys, key) })
}

func ForLeader(key string) (Command, bool) {
	if key == "" {
		return Command{}, false
	}
	return find(func(c Command) bool { return c.Leader == key })
}

func ForSlash(name string) (Command, bool) {
	if name == "" {
		return Command{}, false
	}
	return find(func(c Command) bool { return c.Slash == name || slices.Contains(c.Aliases, name) })
}

func find(match func(Command) bool) (Command, bool) {
	if i := slices.IndexFunc(commands, match); i >= 0 {
		return commands[i], true
	}
	return Command{}, false
}
