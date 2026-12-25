package keymap

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type ID string

const (
	AppQuit          ID = "app.quit"
	AppInterrupt     ID = "app.interrupt"
	CommandsOpen     ID = "commands.open"
	HelpOpen         ID = "help.open"
	Scratch          ID = "scratch.open"
	Snooze           ID = "snooze.open"
	Unsnooze         ID = "unsnooze.open"
	Search           ID = "search.open"
	Quote            ID = "message.quote"
	MessageCopy      ID = "message.copy"
	TranscriptCopy   ID = "transcript.copy"
	ThreadExport     ID = "thread.export"
	PRsOpen          ID = "prs.open"
	IssuesOpen       ID = "issues.open"
	SchedulesOpen    ID = "schedules.open"
	ThreadNew        ID = "thread.new"
	ThreadWorktree   ID = "thread.new_worktree"
	ThreadRename     ID = "thread.rename"
	ThreadRetitle    ID = "thread.retitle"
	ThreadPin        ID = "thread.pin"
	ThreadSettle     ID = "thread.settle"
	ThreadAutoSettle ID = "thread.auto-settle"
	ThreadArchive    ID = "thread.archive"
	ThreadDelete     ID = "thread.delete"
	ThreadFork       ID = "thread.fork"
	ThreadMergeBack  ID = "thread.merge-back"
	ThreadsOpen      ID = "threads.open"
	OpenProject      ID = "open.open"
	ProjectAdd       ID = "project.add"
	ThreadUndo       ID = "thread.undo"
	RunStop          ID = "run.stop"
	RunSteer         ID = "run.steer"
	RunQueue         ID = "run.queue"
	RunRetry         ID = "run.retry"
	QueuePromote     ID = "queue.promote"
	QueueEdit        ID = "queue.edit"
	QueueCancel      ID = "queue.cancel"
	QueueResume      ID = "queue.resume"
	QueueOpen        ID = "queue.open"
	ModelsOpen       ID = "models.open"
	ModelsRefresh    ID = "models.refresh"
	ProvidersOpen    ID = "providers.open"
	ConnectOpen      ID = "connect.open"
	DoctorOpen       ID = "doctor.open"
	EffortOpen       ID = "effort.open"
	EffortCycle      ID = "effort.cycle"
	SpeedSet         ID = "speed.set"
	PermissionsOpen  ID = "permissions.open"
	ModeSet          ID = "mode.set"
	ModeToggle       ID = "mode.toggle"
	DraftWorktree    ID = "draft.worktree"
	DiffOpen         ID = "diff.open"
	CheckpointsOpen  ID = "checkpoints.open"
	Rollback         ID = "rollback.open"
	TranscriptExpand ID = "transcript.expand"
	SidebarToggle    ID = "sidebar.toggle"
	ThemeSet         ID = "theme.set"
	StatusOpen       ID = "status.open"
	UsageOpen        ID = "usage.open"
	ErrorsOpen       ID = "errors.open"
	SubagentsOpen    ID = "subagents.open"
	WorkflowsOpen    ID = "workflows.open"
	StateRefresh     ID = "state.refresh"
	ShellOpen        ID = "shell.open"
	EditorOpen       ID = "editor.open"
	ComposerEditor   ID = "composer.editor"
	VimToggle        ID = "vim.toggle"
	ExecCommand      ID = "exec.run"
	Reconnect        ID = "connection.reconnect"
	InputStash       ID = "input.stash"
	InputAttach      ID = "input.attach"
	InputPasteImage  ID = "input.paste_image"
	InputNewline     ID = "input.newline"
	InputAlternate   ID = "input.alternate"
	ScrollPageUp     ID = "transcript.page_up"
	ScrollPageDown   ID = "transcript.page_down"
	ScrollHalfUp     ID = "transcript.half_up"
	ScrollHalfDown   ID = "transcript.half_down"
	ScrollLineUp     ID = "transcript.line_up"
	ScrollLineDown   ID = "transcript.line_down"
	ScrollTop        ID = "transcript.top"
	ScrollBottom     ID = "transcript.bottom"
)

type Scope uint8

const (
	Global Scope = iota
	Composer
)

func (s Scope) String() string {
	switch s {
	case Global:
		return "global"
	case Composer:
		return "composer"
	default:
		return fmt.Sprintf("scope(%d)", s)
	}
}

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

func (c Command) clone() Command {
	c.Keys = slices.Clone(c.Keys)
	c.Aliases = slices.Clone(c.Aliases)
	return c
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
	return c.ShortcutWithLeader(LeaderKey)
}

func (c Command) ShortcutWithLeader(leader string) string {
	switch {
	case c.Leader != "":
		return leader + " " + c.Leader
	case len(c.Keys) > 0:
		return c.Keys[0]
	default:
		return ""
	}
}

type BindingOverride struct {
	Disabled bool
	Keys     []string
}

type Overrides struct {
	Leader  string
	Actions map[ID]BindingOverride
}

type Registry struct {
	leader   string
	commands []Command
	byID     map[ID]int
	byKey    map[Scope]map[string]int
	byLeader map[string]int
	bySlash  map[string]int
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
	{ID: OpenProject, Category: CategoryThread, Title: "Open a thread or project", Keys: []string{"ctrl+o"}, Slash: "open", Suggested: true},
	{ID: ProjectAdd, Category: CategoryThread, Title: "Add a project directory", Slash: "project", Args: "add [path]"},
	{ID: ThreadRename, Category: CategoryThread, Title: "Rename thread", Keys: []string{"ctrl+r"}, Slash: "rename", Args: "[title]"},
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
	{ID: QueuePromote, Scope: Composer, Category: CategoryPrompt, Title: "Steer with the next queued prompt", Keys: []string{"alt+s"}},
	{ID: QueueEdit, Scope: Composer, Category: CategoryPrompt, Title: "Edit the latest queued prompt", Keys: []string{"alt+up"}},
	{ID: QueueCancel, Scope: Composer, Category: CategoryPrompt, Title: "Cancel the latest queued prompt", Keys: []string{"alt+x"}},
	{ID: QueueResume, Category: CategoryPrompt, Title: "Resume the held queue", Slash: "resume"},
	{ID: QueueOpen, Category: CategoryPrompt, Title: "Manage queued prompts", Slash: "queued"},
	{ID: RunRetry, Category: CategoryPrompt, Title: "Retry the failed worktree or setup step", Slash: "retry"},
	{ID: InputStash, Scope: Composer, Category: CategoryPrompt, Title: "Stash or restore the draft", Keys: []string{"ctrl+s"}},
	{ID: ComposerEditor, Scope: Composer, Category: CategoryPrompt, Title: "Edit prompt in external editor", Leader: "v", Hint: "editor", Keys: []string{"alt+e"}, Slash: "editor", Args: "[text]"},
	{ID: VimToggle, Category: CategoryPrompt, Title: "Toggle Vim mode", Slash: "vim"},
	{ID: InputAttach, Scope: Composer, Category: CategoryPrompt, Title: "Attach a file or image", Slash: "attach", Args: "<path>", NeedsArgs: true},
	{ID: InputPasteImage, Scope: Composer, Category: CategoryPrompt, Title: "Paste an image from the clipboard", Keys: []string{"ctrl+v", "alt+v"}, Slash: "paste-image"},
	{ID: InputNewline, Scope: Composer, Category: CategoryPrompt, Title: "Insert a newline", Keys: []string{"shift+enter", "ctrl+j", "ctrl+enter", "alt+enter"}, Hidden: true},

	{ID: ModelsOpen, Category: CategoryModel, Title: "Switch model", Leader: "m", Hint: "models", Slash: "models", Aliases: []string{"model"}, Args: "[model]", Suggested: true},
	{ID: ProvidersOpen, Category: CategoryModel, Title: "Switch provider", Slash: "provider", Args: "[instance] [model]", Hidden: true},
	{ID: ConnectOpen, Category: CategoryModel, Title: "Connect provider", Slash: "connect", Aliases: []string{"login", "auth"}},
	{ID: EffortCycle, Category: CategoryModel, Title: "Cycle reasoning effort", Keys: []string{"ctrl+t"}},
	{ID: EffortOpen, Category: CategoryModel, Title: "Change reasoning effort", Slash: "effort", Args: "[level]"},
	{ID: SpeedSet, Category: CategoryModel, Title: "Change speed", Slash: "speed", Aliases: []string{"fast"}, Args: "[on|off]"},
	{ID: PermissionsOpen, Category: CategoryModel, Title: "Change permissions", Leader: "p", Hint: "permissions", Slash: "permissions"},
	{ID: ModeSet, Category: CategoryModel, Title: "Switch mode", Leader: "a", Hint: "mode", Slash: "mode", Args: "[mode]"},
	{ID: ModeToggle, Scope: Composer, Category: CategoryModel, Title: "Toggle plan mode", Keys: []string{"shift+tab"}, Slash: "plan"},
	{ID: DraftWorktree, Category: CategoryModel, Title: "Toggle local or new worktree"},
	{ID: ModelsRefresh, Category: CategoryModel, Title: "Refresh provider models"},

	{ID: SidebarToggle, Category: CategoryView, Title: "Toggle sidebar", Leader: "b", Hint: "sidebar"},
	{ID: ThemeSet, Category: CategoryView, Title: "Change theme", Slash: "theme", Args: "[auto|dark|light]"},
	{ID: StatusOpen, Category: CategoryView, Title: "View status", Leader: "s", Hint: "status", Slash: "status"},
	{ID: UsageOpen, Category: CategoryView, Title: "View usage and limits", Slash: "usage", Aliases: []string{"usage-limits", "limits"}},
	{ID: ErrorsOpen, Category: CategoryView, Title: "View recent errors", Slash: "errors"},
	{ID: DiffOpen, Category: CategoryView, Title: "View diff", Leader: "d", Hint: "diff", Slash: "diff", Args: "[checkpoint]"},
	{ID: CheckpointsOpen, Category: CategoryView, Title: "Show checkpoints", Slash: "checkpoints", Aliases: []string{"checkpoint", "timeline"}},
	{ID: TranscriptExpand, Category: CategoryView, Title: "Expand or collapse tool output", Leader: "e", Hint: "details"},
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

var defaultRegistry = mustNewRegistry(Overrides{})

func mustNewRegistry(overrides Overrides) *Registry {
	reg, err := New(overrides)
	if err != nil {
		panic(fmt.Sprintf("invalid default keymap: %v", err))
	}
	return reg
}

func Default() *Registry { return defaultRegistry }

func New(overrides Overrides) (*Registry, error) {
	leader := LeaderKey
	if raw := strings.TrimSpace(overrides.Leader); raw != "" {
		normalized, err := NormalizeKey(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid tui.keybinds.leader %q: %w", overrides.Leader, err)
		}
		if normalized == "ctrl+c" {
			return nil, fmt.Errorf("invalid tui.keybinds.leader %q: ctrl+c is reserved for interrupt and quit", overrides.Leader)
		}
		leader = normalized
	}

	resolved := make([]Command, len(commands))
	byID := make(map[ID]int, len(commands))
	for i, cmd := range commands {
		resolved[i] = cmd.clone()
		byID[cmd.ID] = i
	}

	overrideIDs := make([]ID, 0, len(overrides.Actions))
	for id := range overrides.Actions {
		overrideIDs = append(overrideIDs, id)
	}
	slices.Sort(overrideIDs)

	for _, id := range overrideIDs {
		idx, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("unknown tui.keybinds action %q", id)
		}
		override := overrides.Actions[id]
		if override.Disabled || len(override.Keys) == 0 {
			resolved[idx].Keys = nil
			resolved[idx].Leader = ""
			continue
		}
		var directKeys []string
		var leaderSuffix string
		for _, raw := range override.Keys {
			trimmed := strings.TrimSpace(raw)
			if strings.EqualFold(trimmed, "none") {
				if len(override.Keys) > 1 {
					return nil, fmt.Errorf("invalid tui.keybinds.%s: %q cannot be combined with other keys", id, raw)
				}
				directKeys = nil
				leaderSuffix = ""
				break
			}
			key, isLeader, err := parseBinding(trimmed, leader)
			if err != nil {
				return nil, fmt.Errorf("invalid tui.keybinds.%s key %q: %w", id, raw, err)
			}
			if isLeader {
				if leaderSuffix != "" && leaderSuffix != key {
					return nil, fmt.Errorf("invalid tui.keybinds.%s: multiple leader chords (%q and %q) are not supported", id, leaderSuffix, key)
				}
				leaderSuffix = key
				continue
			}
			if id != AppInterrupt && key == "ctrl+c" {
				return nil, fmt.Errorf("invalid tui.keybinds.%s key %q: ctrl+c is reserved for interrupt and quit", id, raw)
			}
			if !slices.Contains(directKeys, key) {
				directKeys = append(directKeys, key)
			}
		}
		resolved[idx].Keys = directKeys
		resolved[idx].Leader = leaderSuffix
	}

	byKey := map[Scope]map[string]int{
		Global:   make(map[string]int),
		Composer: make(map[string]int),
	}
	byLeader := make(map[string]int)
	bySlash := make(map[string]int)

	for i, cmd := range resolved {
		for _, k := range cmd.Keys {
			if k == leader {
				return nil, fmt.Errorf("conflicting tui.keybinds: %q binds leader key %q", cmd.ID, leader)
			}
			if prevIdx, exists := byKey[cmd.Scope][k]; exists {
				return nil, fmt.Errorf("conflicting tui.keybinds in %s scope: %q and %q both bind %q", cmd.Scope, resolved[prevIdx].ID, cmd.ID, k)
			}
			byKey[cmd.Scope][k] = i
		}
		if cmd.Leader != "" {
			if prevIdx, exists := byLeader[cmd.Leader]; exists {
				return nil, fmt.Errorf("conflicting tui.keybinds leader chord %q: bound by both %q and %q", leader+" "+cmd.Leader, resolved[prevIdx].ID, cmd.ID)
			}
			byLeader[cmd.Leader] = i
		}
		if cmd.Slash != "" {
			bySlash[cmd.Slash] = i
			for _, alias := range cmd.Aliases {
				bySlash[alias] = i
			}
		}
	}

	return &Registry{
		leader:   leader,
		commands: resolved,
		byID:     byID,
		byKey:    byKey,
		byLeader: byLeader,
		bySlash:  bySlash,
	}, nil
}

func (r *Registry) LeaderKey() string {
	if r == nil {
		return LeaderKey
	}
	return r.leader
}

func (r *Registry) Commands() []Command {
	if r == nil {
		return defaultRegistry.Commands()
	}
	out := make([]Command, len(r.commands))
	for i, cmd := range r.commands {
		out[i] = cmd.clone()
	}
	return out
}

func (r *Registry) ByID(id ID) (Command, bool) {
	if r == nil {
		return defaultRegistry.ByID(id)
	}
	idx, ok := r.byID[id]
	if !ok {
		return Command{}, false
	}
	return r.commands[idx].clone(), true
}

func (r *Registry) ForKey(scope Scope, key string) (Command, bool) {
	if r == nil {
		return defaultRegistry.ForKey(scope, key)
	}
	idx, ok := r.byKey[scope][key]
	if !ok {
		return Command{}, false
	}
	return r.commands[idx].clone(), true
}

func (r *Registry) ForLeader(key string) (Command, bool) {
	if r == nil {
		return defaultRegistry.ForLeader(key)
	}
	if key == "" {
		return Command{}, false
	}
	idx, ok := r.byLeader[key]
	if !ok {
		return Command{}, false
	}
	return r.commands[idx].clone(), true
}

func (r *Registry) ForSlash(name string) (Command, bool) {
	if r == nil {
		return defaultRegistry.ForSlash(name)
	}
	if name == "" {
		return Command{}, false
	}
	idx, ok := r.bySlash[name]
	if !ok {
		return Command{}, false
	}
	return r.commands[idx].clone(), true
}

func (r *Registry) Shortcut(id ID) string {
	cmd, ok := r.ByID(id)
	if !ok {
		return ""
	}
	return r.ShortcutFor(cmd)
}

func (r *Registry) ShortcutFor(cmd Command) string {
	return cmd.ShortcutWithLeader(r.LeaderKey())
}

func (r *Registry) BindingsFor(cmd Command) []string {
	var out []string
	if cmd.Leader != "" {
		out = append(out, r.LeaderKey()+" "+cmd.Leader)
	}
	out = append(out, cmd.Keys...)
	return out
}

func Commands() []Command { return defaultRegistry.Commands() }

func ForKey(scope Scope, key string) (Command, bool) { return defaultRegistry.ForKey(scope, key) }

func ForLeader(key string) (Command, bool) { return defaultRegistry.ForLeader(key) }

func ForSlash(name string) (Command, bool) { return defaultRegistry.ForSlash(name) }

func parseBinding(raw, activeLeader string) (key string, isLeader bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, fmt.Errorf("key binding cannot be empty")
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"<leader>", "leader+", "leader "} {
		if strings.HasPrefix(lower, prefix) {
			suffix := strings.TrimSpace(trimmed[len(prefix):])
			norm, err := NormalizeKey(suffix)
			if err != nil {
				return "", false, err
			}
			return norm, true, nil
		}
	}
	if fields := strings.Fields(trimmed); len(fields) == 2 {
		first, err := NormalizeKey(fields[0])
		if err != nil {
			return "", false, err
		}
		if first != activeLeader && first != LeaderKey {
			return "", false, fmt.Errorf("expected leader %q before chord suffix %q", activeLeader, fields[1])
		}
		second, err := NormalizeKey(fields[1])
		if err != nil {
			return "", false, err
		}
		return second, true, nil
	} else if len(fields) > 2 {
		return "", false, fmt.Errorf("too many tokens in key binding")
	}
	norm, err := NormalizeKey(trimmed)
	if err != nil {
		return "", false, err
	}
	return norm, false, nil
}

var validModifiers = map[string]int{
	"ctrl":  0,
	"alt":   1,
	"shift": 2,
	"super": 3,
	"meta":  4,
}

var validNamedKeys = map[string]string{
	"enter":     "enter",
	"return":    "enter",
	"tab":       "tab",
	"esc":       "esc",
	"escape":    "esc",
	"space":     "space",
	"backspace": "backspace",
	"delete":    "delete",
	"del":       "delete",
	"insert":    "insert",
	"ins":       "insert",
	"up":        "up",
	"down":      "down",
	"left":      "left",
	"right":     "right",
	"home":      "home",
	"end":       "end",
	"pgup":      "pgup",
	"pageup":    "pgup",
	"pgdown":    "pgdown",
	"pagedown":  "pgdown",
}

func NormalizeKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty key")
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("unexpected whitespace in key")
	}
	if trimmed == "+" {
		return "+", nil
	}
	parts := strings.Split(trimmed, "+")
	if len(parts) == 1 {
		return normalizeBaseKey(parts[0], false)
	}
	seen := make(map[string]bool, len(parts)-1)
	mods := make([]string, 0, len(parts)-1)
	for _, part := range parts[:len(parts)-1] {
		mod := strings.ToLower(part)
		if _, ok := validModifiers[mod]; !ok {
			return "", fmt.Errorf("unknown modifier %q", part)
		}
		if seen[mod] {
			return "", fmt.Errorf("duplicate modifier %q", mod)
		}
		seen[mod] = true
		mods = append(mods, mod)
	}
	base, err := normalizeBaseKey(parts[len(parts)-1], true)
	if err != nil {
		return "", err
	}
	slices.SortFunc(mods, func(a, b string) int {
		return validModifiers[a] - validModifiers[b]
	})
	return strings.Join(append(mods, base), "+"), nil
}

func normalizeBaseKey(raw string, hasModifier bool) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("missing key name")
	}
	lower := strings.ToLower(raw)
	if canonical, ok := validNamedKeys[lower]; ok {
		return canonical, nil
	}
	if strings.HasPrefix(lower, "f") && len(lower) >= 2 {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= 20 {
			return lower, nil
		}
	}
	if utf8.RuneCountInString(raw) == 1 {
		r, _ := utf8.DecodeRuneInString(raw)
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("invalid key %q", raw)
		}
		if hasModifier {
			return strings.ToLower(raw), nil
		}
		return raw, nil
	}
	return "", fmt.Errorf("unknown key %q", raw)
}
