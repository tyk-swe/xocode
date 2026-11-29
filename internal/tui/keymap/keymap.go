package keymap

import "slices"

type ID string

const (
	AppQuit          ID = "app.quit"
	AppInterrupt     ID = "app.interrupt"
	CommandsOpen     ID = "commands.open"
	HelpOpen         ID = "help.open"
	ThreadNew        ID = "thread.new"
	ThreadNewModal   ID = "thread.new_modal"
	ThreadWorktree   ID = "thread.new_worktree"
	ThreadRename     ID = "thread.rename"
	ThreadPin        ID = "thread.pin"
	ThreadSettle     ID = "thread.settle"
	ThreadFork       ID = "thread.fork"
	ThreadsOpen      ID = "threads.open"
	OpenProject      ID = "open.open"
	ThreadUndo       ID = "thread.undo"
	RunStop          ID = "run.stop"
	RunSteer         ID = "run.steer"
	RunQueue         ID = "run.queue"
	QueuePromote     ID = "queue.promote"
	QueueEdit        ID = "queue.edit"
	QueueCancel      ID = "queue.cancel"
	ModelsOpen       ID = "models.open"
	ModelsRefresh    ID = "models.refresh"
	ProvidersOpen    ID = "providers.open"
	EffortOpen       ID = "effort.open"
	EffortCycle      ID = "effort.cycle"
	SpeedSet         ID = "speed.set"
	PermissionsOpen  ID = "permissions.open"
	ModeSet          ID = "mode.set"
	ModeToggle       ID = "mode.toggle"
	DraftWorktree    ID = "draft.worktree"
	DiffToggle       ID = "diff.toggle"
	DiffMaximize     ID = "diff.maximize"
	DiffThread       ID = "diff.thread"
	Rollback         ID = "rollback.open"
	TranscriptExpand ID = "transcript.expand"
	ContextOpen      ID = "context.open"
	SubagentsOpen    ID = "subagents.open"
	WorkflowsOpen    ID = "workflows.open"
	StateRefresh     ID = "state.refresh"
	RequestFocus     ID = "request.focus"
	FocusNext        ID = "focus.next"
	FocusPrevious    ID = "focus.previous"
	InputStash       ID = "input.stash"
	InputNewline     ID = "input.newline"
	InputAlternate   ID = "input.alternate"
	ScrollPageUp     ID = "transcript.page_up"
	ScrollPageDown   ID = "transcript.page_down"
	ScrollTop        ID = "transcript.top"
	ScrollBottom     ID = "transcript.bottom"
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
	{ID: ThreadNew, Category: CategoryThread, Title: "New thread", Leader: "n", Hint: "new", Slash: "new", Args: "[title]", Suggested: true},
	{ID: ThreadNewModal, Category: CategoryThread, Title: "New thread with options", Slash: "new-modal", Args: "[title]"},
	{ID: ThreadWorktree, Category: CategoryThread, Title: "New thread in a worktree", Slash: "worktree", Args: "[branch]"},
	{ID: ThreadsOpen, Category: CategoryThread, Title: "Switch thread", Leader: "l", Hint: "threads", Slash: "threads", Aliases: []string{"sessions"}, Suggested: true},
	{ID: OpenProject, Category: CategoryThread, Title: "Open a thread or project", Keys: []string{"ctrl+o"}, Slash: "open", Suggested: true},
	{ID: ThreadRename, Category: CategoryThread, Title: "Rename thread", Keys: []string{"ctrl+r"}, Slash: "rename", Args: "[title]"},
	{ID: ThreadPin, Category: CategoryThread, Title: "Pin or unpin thread", Slash: "pin"},
	{ID: ThreadSettle, Category: CategoryThread, Title: "Settle or reactivate thread", Slash: "settle"},
	{ID: ThreadFork, Category: CategoryThread, Title: "Fork thread", Slash: "fork", Args: "[title]"},
	{ID: ThreadUndo, Category: CategoryThread, Title: "Undo the last thread change", Keys: []string{"ctrl+z"}, Hidden: true},

	{ID: RunStop, Category: CategoryPrompt, Title: "Stop run", Slash: "stop", Args: "[reason]"},
	{ID: RunSteer, Category: CategoryPrompt, Title: "Steer the running turn", Slash: "steer", Args: "<instruction>", NeedsArgs: true, Hidden: true},
	{ID: RunQueue, Category: CategoryPrompt, Title: "Queue a follow-up", Slash: "queue", Args: "<message>", NeedsArgs: true, Hidden: true},
	{ID: InputAlternate, Scope: Composer, Category: CategoryPrompt, Title: "Send as the other follow-up, steer or queue", Leader: "enter", Hint: "other follow-up"},
	{ID: QueuePromote, Scope: Composer, Category: CategoryPrompt, Title: "Steer with the oldest queued prompt", Keys: []string{"alt+s"}},
	{ID: QueueEdit, Scope: Composer, Category: CategoryPrompt, Title: "Edit the latest queued prompt", Keys: []string{"alt+up"}},
	{ID: QueueCancel, Scope: Composer, Category: CategoryPrompt, Title: "Cancel the latest queued prompt", Keys: []string{"alt+x"}},
	{ID: InputStash, Scope: Composer, Category: CategoryPrompt, Title: "Stash or restore the draft", Keys: []string{"ctrl+s"}},
	{ID: InputNewline, Scope: Composer, Category: CategoryPrompt, Title: "Insert a newline", Keys: []string{"shift+enter", "ctrl+j", "ctrl+enter", "alt+enter"}, Hidden: true},
	{ID: RequestFocus, Category: CategoryPrompt, Title: "Focus the pending request"},

	{ID: ModelsOpen, Category: CategoryModel, Title: "Switch model", Leader: "m", Hint: "models", Slash: "models", Aliases: []string{"model"}, Args: "[model]", Suggested: true},
	{ID: ProvidersOpen, Category: CategoryModel, Title: "Switch provider", Slash: "provider", Args: "[instance] [model]", Hidden: true},
	{ID: EffortCycle, Category: CategoryModel, Title: "Cycle reasoning effort", Keys: []string{"ctrl+t"}},
	{ID: EffortOpen, Category: CategoryModel, Title: "Change reasoning effort", Slash: "effort", Args: "[level]"},
	{ID: SpeedSet, Category: CategoryModel, Title: "Change speed", Slash: "speed", Aliases: []string{"fast"}, Args: "[on|off]"},
	{ID: PermissionsOpen, Category: CategoryModel, Title: "Change permissions", Leader: "p", Hint: "permissions", Slash: "permissions"},
	{ID: ModeSet, Category: CategoryModel, Title: "Switch mode", Leader: "a", Hint: "mode", Slash: "mode", Args: "[mode]"},
	{ID: ModeToggle, Scope: Composer, Category: CategoryModel, Title: "Toggle plan mode", Keys: []string{"shift+tab"}, Slash: "plan"},
	{ID: DraftWorktree, Category: CategoryModel, Title: "Toggle local or new worktree"},
	{ID: ModelsRefresh, Category: CategoryModel, Title: "Refresh provider models"},

	{ID: ContextOpen, Category: CategoryView, Title: "Show thread context", Leader: "b", Hint: "context"},
	{ID: DiffToggle, Category: CategoryView, Title: "Toggle diff panel", Leader: "d", Hint: "diff"},
	{ID: DiffThread, Category: CategoryView, Title: "View thread diff", Slash: "diff", Args: "[checkpoint]"},
	{ID: DiffMaximize, Category: CategoryView, Title: "Maximize or restore the diff panel"},
	{ID: TranscriptExpand, Category: CategoryView, Title: "Expand or collapse tool output", Leader: "e", Hint: "details"},
	{ID: Rollback, Category: CategoryView, Title: "Roll back to a checkpoint", Leader: "u", Hint: "undo", Slash: "undo", Aliases: []string{"rollback"}, Args: "[checkpoint]"},
	{ID: SubagentsOpen, Category: CategoryView, Title: "Show subagents"},
	{ID: WorkflowsOpen, Category: CategoryView, Title: "Show workflows", Slash: "workflows", Aliases: []string{"workflow"}, Args: "[resume|list]"},
	{ID: ScrollPageUp, Scope: Composer, Category: CategoryView, Title: "Scroll up a page", Keys: []string{"pgup"}, Hidden: true},
	{ID: ScrollPageDown, Scope: Composer, Category: CategoryView, Title: "Scroll down a page", Keys: []string{"pgdown"}, Hidden: true},
	{ID: ScrollTop, Scope: Composer, Category: CategoryView, Title: "Jump to the first message", Keys: []string{"ctrl+g", "home"}, Hidden: true},
	{ID: ScrollBottom, Scope: Composer, Category: CategoryView, Title: "Jump to the latest message", Keys: []string{"ctrl+alt+g", "end"}, Hidden: true},
	{ID: FocusNext, Category: CategoryView, Title: "Focus the next pane", Keys: []string{"f6"}, Hidden: true},
	{ID: FocusPrevious, Category: CategoryView, Title: "Focus the previous pane", Keys: []string{"shift+f6"}, Hidden: true},

	{ID: CommandsOpen, Category: CategoryApp, Title: "Show commands", Keys: []string{"ctrl+p"}, Hidden: true},
	{ID: HelpOpen, Category: CategoryApp, Title: "Help", Keys: []string{"?"}, Slash: "help"},
	{ID: StateRefresh, Category: CategoryApp, Title: "Reload threads and workflows"},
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
