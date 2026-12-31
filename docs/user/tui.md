# Interactive TUI

Run `xocode [path]` to open Home for `[path]`, or for the current Git repository or registered project. Send a prompt to create a thread, press `Ctrl+X` then `L` to open a saved one, or press `Ctrl+P` to search every command.

![A finished thread with its transcript, context sidebar, and composer](../images/tui-thread.png)

## Workspace layout

The layout is adapted from [OpenCode](https://github.com/anomalyco/opencode), without tabs. Home is the draft for a new thread, and a searchable dialog switches between threads grouped by date or project, where you can pin, reorder, settle, archive, rename, and delete them. A pinned or active thread you move keeps its place across restarts, and `thread list` shows the same order.

![The thread switcher grouping threads that wait for approval above finished ones](../images/tui-switcher.png)

The transcript folds file reads and searches into one row, shows file edits as syntax-highlighted diffs and commands with the end of their output, and keeps a single todo list. Click a row to expand it, a turn footer to open its diff, or one of your prompts to revert or fork from it.

A sidebar shows context usage, cost, todos, modified files, subagents, and workflows. It docks beside the transcript on terminals wider than 120 columns. On narrower screens it opens over the transcript. Press `Esc` to close it before typing or pasting into the composer.

![A permission request for a shell command in place of the composer](../images/tui-approval.png)

Approvals, agent questions, and ready plans take the place of the composer until you answer them. Each thread’s unsent prompt and unfinished question answer, and the new-thread draft, are saved in the xocode home and restored when you reopen the TUI. Picking a prompt from history stashes the draft it replaces. The stash is shared across threads in this terminal until you quit. Press `Ctrl+S` to stash a prompt. With an empty composer, the same shortcut restores a single stash or lets you search and choose among several, newest first.

Type `/` to see common commands first, then keep typing to narrow the list. From `Ctrl+P`, choose Attach to enter a file path without clearing your prompt. Use the arrow keys to move past a file or paste label in one step. Sending expands the label to the full content or attaches the file.

![The full-screen diff viewer with a file list and syntax-highlighted changes](../images/tui-diff.png)

A full-screen diff viewer covers one turn, all turns, uncommitted changes, branch changes against the base, and recent commits. Models, reasoning effort, speed, permissions (`Supervised`, `Auto-accept edits`, `Auto`, `Full access`), and Build or Plan mode each have a small dialog that only offers what the provider supports.

Codex can ask a question while it keeps working. Answer to steer that turn or send a follow-up if the turn has finished. Dismissing the question sends nothing.

In the TUI, a successful revert restores the first removed prompt and its attached files to the composer. The old draft goes into the stash. The confirmation lists any missing attachments. The revert skips those files.

## Attachments

`thread start` and `thread send` take `--attach <path>`, which can be repeated and works without a prompt. In the TUI, pasting the absolute, `~/`, or `file://` path of an image, or of any other file outside the workspace, attaches it, and `/attach <path>` attaches any file by path. To attach a screenshot or image directly from the system clipboard without saving it first, press `Ctrl+V` or `Alt+V`, or run `/paste-image`. On `Ctrl+V`, when the clipboard holds text instead of an image, xocode falls back to normal text paste. When you edit a queued prompt, delete a file's label to remove it or paste a path or clipboard image to add another file. Editing the surrounding text keeps the files.

xocode keeps a private copy under `attachments` in its home directory, so the original can move or change afterwards. The copy is removed once no thread refers to it.

PNG, JPEG, GIF, and WebP images, recognized by their content, are sent to Claude Code, Codex, and ACP agents that accept images. Other files are passed to the agent by path. Claude Code can read exactly the files you attached without asking.

A message takes up to 100 attachments, with images up to 10 MiB each and 80 MiB in total, and other files up to 50 MiB each and 250 MiB in total.

## Prompt context and private feedback

In the composer, type `@` for files, directories, threads, projects, and models, `#` for pull requests, `$` for skill paths, and `:` for editable skill instructions. Choose with the arrow keys and `Tab` or `Enter`.

Use `@src/` or `--ref-file src/` to include up to 100 names from the directory, without reading the files inside. A plain file reference includes its path. Add a range before accepting a suggestion, as in `@src/main.go#L2-L5`, or use `--ref-file src/main.go#2-5` to include the numbered lines. Both ends are inclusive. Use `#L2` for one line or `#L2-` to start at line 2 and continue to the end. An en dash works in place of the hyphen, as in `#L2–L5`. Each range includes up to 500 lines.

From the CLI, both `thread start` and `thread send` accept these repeatable flags. Ordinary prompt text stays literal. Context becomes part of the message sent to the agent and appears in history.

| Flag | Context |
| --- | --- |
| `--ref-file <path>` | A file, line range, or directory, using an absolute path or one relative to the target workspace. |
| `--ref-thread <id-or-title>` | A stable link the agent can use to read history on demand. |
| `--ref-project <id-or-path>` | The project name and workspace path. |
| `--ref-model <provider/model>` | A model mention that leaves the active model unchanged. An unambiguous model name also works. |
| `--ref-pr <number-or-url>` | A linked or repository pull request URL. |
| `--skill <name>`, `--expand-skill <name>` | The local skill path or its instructions without frontmatter. Project skills take precedence over user skills. |
| `--quote <text>` | A quoted excerpt. |
| `--diff-comment <json>` | A private comment with the code at the specified lines. |

```sh
xocode thread send "$thread" "Review this change" --ref-file README.md \
  --diff-comment '{"source":"uncommitted","file":"README.md","side":"new","start":4,"end":6,"comment":"Explain the new default"}'
```

Choose `old` for deleted lines and `new` for added lines. The range includes both ends. Omit `end` for a single line. Sources include `uncommitted`, `branch` with an optional `base`, `commit` with a `commit` SHA, `pr` with a `pr` URL or number as a string, `thread` for all turns, and `turn` with a `checkpoint` ID. For a thread or turn diff in a new draft, include the source thread ID as `threadId`. Select lines present in the diff. Binary files and missing lines cannot be quoted.

## Keybindings

`Ctrl+X` is the leader key. Press it, let go, then press the second key within two seconds. Dialogs, prompts, and most labels also respond to the mouse.

| Keybinding | Action |
| --- | --- |
| `Ctrl+P` | Search every command |
| `Ctrl+O` or `Ctrl+X` `L` | Switch thread or project, or search conversations (busy runs collapse under `Working`, waiting threads stay in `Active`) |
| `Ctrl+X` `N` | Start a new thread |
| `Ctrl+F` or `Ctrl+X` `F` | Find in the thread (`Enter` / `Shift+Enter` step through matches, `Esc` closes) |
| `Ctrl+X` `R` | Redo the last rollback |
| `Ctrl+X` `Shift+R` | Rename the thread |
| `Ctrl+Tab` or `Alt+.` | Switch to the next thread |
| `Ctrl+Shift+Tab` or `Alt+,` | Switch to the previous thread |
| `Alt+R` | Toggle between the two most recently visited threads |
| `Alt+-` / `Alt+=` (or `Ctrl+Alt+Left` / `Ctrl+Alt+Right`) | Navigate back or forward in thread visit history |
| `Alt+W` or `Ctrl+X` `W` | Jump to the next thread waiting for approval or input |
| `Ctrl+X` `M` | Switch model |
| `Ctrl+X` `A` | Switch mode |
| `Ctrl+X` `P` | Change permissions |
| `Ctrl+X` `B` | Toggle the sidebar |
| `Ctrl+X` `D` | View the diff |
| `Ctrl+X` `S` | View provider and workspace status |
| `Ctrl+X` `E` | Expand or collapse tool output |
| `Ctrl+X` `Z` | Cycle tool-call visibility (`show_all`, `hide_successful`, `hide_all`, `zen`) |
| `Ctrl+X` `O` or `Alt+O` | Toggle the focused transcript block |
| `Alt+I` | Inspect the focused transcript block in a full-output viewer |
| `Ctrl+X` `T` | Attach to or open a persistent `$SHELL` terminal in the active thread workspace (`Ctrl+\` detaches while keeping processes running, `Alt+V` selects lines to attach to the prompt, `Alt+T` switches sessions) |
| `Ctrl+X` `V` or `Alt+E` | Edit the composer prompt in `$VISUAL` or `$EDITOR` |
| `Ctrl+X` `U` | Undo the last turn |
| `Ctrl+X` `Q` | Quit |
| `Shift+Tab` | Toggle between Build and Plan mode |
| `Ctrl+T` | Cycle reasoning effort |
| `Ctrl+R` | Search prompt history and load a previous prompt |
| `Ctrl+Z` | With an empty prompt, undo the last pin, settle, archive, snooze, or wake action within five seconds |
| `Enter` | Send the prompt |
| `Ctrl+Enter` or `Alt+N` | In a draft, start the thread in the background and stay in draft mode; in an existing thread, send and jump to the next actionable thread |
| `Ctrl+X` `Enter` | While a run is active, use the other follow-up action (steer or queue) |
| `Ctrl+J`, `Alt+Enter`, `Shift+Enter` | Insert a newline (`Shift+Enter` needs a terminal with extended keys) |
| `Esc` `Esc` | Interrupt the active run |
| `Ctrl+C` | Stash the prompt, then interrupt the run, then quit once idle |
| `Up` / `Down` | Recall earlier prompts (filtered by typed prefix when non-empty) |
| `Ctrl+S` | Stash or restore the prompt |
| `Ctrl+V` / `Alt+V` | Paste an image from the clipboard (`Ctrl+V` falls back to text paste) |
| `Alt+U` | Restore the last redacted secret paste as raw text |
| `Alt+S` / `Alt+Up` / `Alt+X` | Steer with, edit, or cancel a queued prompt |
| `PgUp` / `PgDn` | Scroll the transcript a page (`Ctrl+U` / `Ctrl+D` half a page, `Ctrl+Up` / `Ctrl+Down` a line) |
| `Ctrl+G` / `Ctrl+Alt+G` | Jump to the first or latest message (`Home` and `End` also work with an empty prompt) |
| `Ctrl+Alt+Up` / `Ctrl+Alt+Down` | Jump to the previous or next prompt in the thread |
| `?` | With an empty prompt, show help |

### Customizing keybindings

Configure the leader key, composer send shortcut, and command keybindings under `[tui]` in `~/.xocode/config.toml` or with `xocode config set tui.leader_key <key>` and `xocode config set tui.send_shortcut <enter|ctrl+enter>`.

```toml
[tui]
leader_key = "ctrl+a"
send_shortcut = "ctrl+enter"

[[tui.keybindings]]
key = "ctrl+p"
command = "commands.open"
unbind = true

[[tui.keybindings]]
key = "ctrl+k"
command = "commands.open"

[[tui.keybindings]]
key = "leader k"
command = "status.open"
when = "!diffOpen && composerEmpty"
```

When `send_shortcut` is `"ctrl+enter"`, plain `Enter` inserts a newline in the composer, `Ctrl+Enter` sends the prompt, and `Alt+N` remains available for background send or send-and-next. `when` expressions support `composerEmpty`, `diffOpen`, and `runActive` with `!`, `&&`, and `||`. Invalid keybinding rules show a startup warning and fall back to defaults, and `Ctrl+C` remains available as an interrupt fallback if `app.interrupt` is unassigned.

## Dialog, prompt, and diff keys

| Where | Keys |
| --- | --- |
| Search | Type to search conversations and thread names, `Alt+V` browse matching messages, `Enter` jump to a match, `Alt+P` filter to the current project, `Alt+A` show archived threads |
| Threads | `Alt+M` open actions to rename, edit tags, pin, settle, snooze, wake, archive, mark read or unread, or delete. `Shift+Up` / `Shift+Down` move when ungrouped with no search, `Alt+T` filter tags, `Alt+G` group by project, `Ctrl+Z` undo |
| Models | `Tab` / `Shift+Tab` switch provider, `Alt+S` favorite, `Ctrl+T` effort, `Ctrl+R` refresh. Opens on Favorites when you have any. Older models fold into a row at the end of each provider |
| Queued prompts | `Enter` edit, `Alt+S` steer now, `Alt+R` start now, `Alt+G` resume, `Shift+Up` / `Shift+Down` move, `Alt+X` twice to cancel |
| Permission request | `Left` / `Right` choose, `Enter` confirm, `Ctrl+F` full screen, `Esc` dismiss. If the request appears while you type, pause for half a second before choosing a number or confirming |
| Composer references | `@` files, directories, threads, projects and models, `#` pull requests, `$` skill paths, `:` editable skill instructions. Choose with the arrow keys and `Tab` or `Enter` |
| Help and long confirmations | `PgUp` / `PgDn` scroll through details without changing the selected action |
| Provider sign-in | In `/login`, `Ctrl+L` asks before signing out of the selected provider. This can also sign you out of its CLI. When a provider needs a browser or device code, a sign-in dialog stays open with the URL and code, and lets you open the browser, copy either value, or check the sign-in status. Methods that need an API key ask for it in a masked field and save it in the secret store |
| Multiline dialogs | `Enter` newline, `Ctrl+S` continue, `Esc` cancel |
| Diff feedback | Move with `j` or `k`, press `v` then move to extend, or click the first and last line. In split view, click or search the removed or added text to target that side. Press `c` to comment, `e` to edit or remove comments. Resizing the terminal keeps your selection in the same diff. Closing the diff with `Esc`, `q`, `Ctrl+C`, or `Ctrl+X` then `D` returns private comments to the composer. Quitting with a private diff open saves those comments with its thread draft |
| PR reviews | Open a public review draft from PR details, add comments and press `P` to publish. Confirm the target and SHA. Leaving the viewer keeps public comments separate from the agent draft |
| Workflows | `Alt+T` store, hooks, filters, signals and withdrawals, `Alt+G` resume, `Alt+X` twice to cancel |
| Diff viewer | `/` / `Ctrl+F` search (`Enter` commits search then steps to next match, `Shift+Enter` previous match, `Esc` clears highlights), `S` split view, `w` hide whitespace, `j` / `k` move, `Ctrl+D` / `Ctrl+U` half a page, `g` / `G` top or bottom, `n` / `p` file, `]` / `[` hunk, `s` single file, `b` file list, `o` open file in `$VISUAL` or `$EDITOR`, `d` source, `x` expand context, `X` expand all, `r` roll back a single-turn diff, `R` retry loading, `?` shortcuts, `q` or `Esc` close |

## Composer slash commands

| Slash Command | Description |
| --- | --- |
| `/clear` | Start a fresh provider session with your next prompt in this thread. `Esc` cancels before sending. Earlier messages and checkpoints stay visible |
| `/compact` | Compact the conversation when the provider supports it |
| `/scratch [title]` | Start a private scratch draft without a worktree |
| `/snooze [time]`, `/unsnooze` | Set or clear a thread snooze. `/snooze reset` snoozes until the usage limit resets |
| `/cancel-resume` | Cancel a pending usage-limit auto-resume without stopping the thread |
| `/quote` | Choose an assistant reply or plan and edit the quoted excerpt |
| `/copy [all\|pick\|id\|pr\|ref]` | Copy the latest assistant reply, pick a reply or plan, or copy the full Markdown transcript. `id` copies the thread ID, `pr` the linked pull request URL, and `ref` the pull request URL or, without one, the thread ID. Thread actions also offer **Copy thread ID** and **Copy pull request link** |
| `/export [path]` | Export the active thread to Markdown or portable JSON, or open the export dialog with format and sanitization options |
| `/import [path]` | Import an xocode JSON export, Claude Code JSONL transcript, or OpenCode JSON export into a new thread, or open the import dialog to pick the format and force a duplicate import |
| `/schedules` | Inspect, create, edit, run or delete scheduled tasks. Enter `webhook` in the Schedule field for a webhook task. Its URL is shown only once, and the task's Deliveries menu lists received calls |
| `/prs`, `/issues` | Search or manage pull requests, checks and issues in the active workspace |
| `/new [title]` | Start a new thread, optionally with a title |
| `/worktree [branch] [base]` | Start a new thread in an isolated Git worktree |
| `/threads [query]`, `/sessions`, `/open`, `/search [query]` | Switch thread or project, or search conversations |
| `/find [query]` | Find text inside the active thread transcript |
| `/project add [path]`, `/project relocate [path]` | Add a project directory or relocate the active project to a new path |
| `/init [--force]` | Initialize `AGENTS.md` project rules |
| `/rename [title]` | Rename the thread |
| `/retitle` | Regenerate thread title |
| `/tags [tag,...]`, `/tag` | Edit or set comma-separated tags on the active thread |
| `/history [query]` | Search saved prompt history |
| `/pin`, `/settle`, `/archive` | Pin, settle, or archive the thread |
| `/auto-settle` | Toggle whether the thread can settle automatically |
| `/restart-session` | Restart the idle thread's agent session so the next turn reloads its tools |
| `/goal [criteria\|pause\|resume\|clear]` | Set or manage an autonomous goal. Pausing or clearing interrupts an active goal turn and leaves a user-initiated turn running |
| `/add-dir <path>` | Add an external directory to this thread |
| `/dirs [remove <path>]` | List or remove attached thread directories |
| `/delete` | Delete the thread |
| `/fork [title]` | Fork the thread from its latest stable point |
| `/side [new] [prompt]`, `/side-chat`, `/sidechat` | Open or continue an ephemeral side chat without modifying the main thread. `new` starts a fresh one |
| `/merge-back` | Hand this fork's work to its parent thread |
| `/models [model-id]`, `/model` | Pick a model, or switch to the one you name |
| `/provider [instance] [model]` | Switch provider with a native or portable context handoff |
| `/connect` | Connect provider |
| `/login [provider]`, `/auth` | Sign in to provider |
| `/effort [level]` | Change reasoning effort |
| `/speed [on\|off]`, `/fast` | Change speed |
| `/permissions [mode]` | Change permissions (`runtime_mode`) |
| `/approvals`, `/tool-approvals` | Manage persisted tool approvals |
| `/mode [mode]` | Switch interaction mode (`build`, `plan`, or `default`), or set a permission mode |
| `/plan` | Toggle Plan mode |
| `/theme [auto\|dark\|light]` | Change theme |
| `/diff [checkpoint-id\|ordinal]` | View the diff |
| `/checkpoints`, `/checkpoint`, `/timeline` | Show checkpoints |
| `/visibility [show_all\|hide_successful\|hide_all\|zen]`, `/zen` | Cycle or set tool-call visibility in the transcript |
| `/undo [checkpoint-id\|ordinal]`, `/rollback` | Undo the last turn, or roll back to a checkpoint |
| `/redo` | Redo the last rollback |
| `/status` | View provider and workspace status |
| `/instructions`, `/rules`, `/memory` | Inspect active instruction sources |
| `/mcp` | Manage MCP servers |
| `/usage`, `/usage-limits`, `/limits` | View usage and limits |
| `/errors` | View recent errors |
| `/recover` | Inspect and recover failed background work |
| `/shell [new\|list]` | Attach to or create a persistent workspace terminal for the active thread, start a new one, or switch between running and exited sessions |
| `/editor [text]` | Edit a prompt in an external editor. Keep attachment labels to keep those files |
| `/edit [path]` | Open a fuzzy workspace file picker, or edit a specific file in `$VISUAL` or `$EDITOR` |
| `/exec <command>`, `!<command>` | Run a command in the active workspace, view bounded stdout, stderr, and exit code inline, and press `a` to attach output to the composer (escape a literal `!` with `\!`) |
| `/run [name]` | Run a project script in a new persistent terminal named after it, or pick one from a list. Scripts from an untrusted `xocode.toml` are not offered |
| `/workflows [resume\|list\|tools]`, `/workflow` | Open workflows or resume one |
| `/stop [reason]` | Interrupt the run or stop the thread |
| `/steer <instruction>` | Steer the running turn |
| `/queue <message>` | Queue a follow-up after the running turn |
| `/attach <path>` | Attach a file or image to the prompt |
| `/paste-image` | Paste an image from the clipboard into the prompt |
| `/resume` | Resume a held queue |
| `/queued` | Manage queued prompts |
| `/retry` | Retry the worktree creation or setup scripts that failed the first run |
| `/doctor` | Run doctor |
| `/triage` | Collect a redacted diagnostic bundle and launch guided triage |
| `/reconnect` | Reconnect to server |
| `/help` | Show shortcuts and commands |
| `/quit`, `/exit` | Quit xocode |

The TUI also accepts slash commands advertised by the active provider. Unknown commands stay in the composer for correction. During a turn, provider commands wait in the queue even when you choose steer. Promoting a queued command moves it to the front.

Custom commands are Markdown files in `.xocode/commands/`, `.claude/commands/`, or `.opencode/commands/` in the project, or in `~/.xocode/commands/`, `~/.claude/commands/`, or `~/.config/opencode/commands/`. The file name is the command name, and subfolders add a `folder:` prefix. Project commands win over user commands with the same name, and a file that shadows a built-in command is skipped. The file body is the prompt. `$ARGUMENTS` expands to everything typed after the command and `$1`, `$2`, and so on to single arguments, and without placeholders the arguments are appended. Optional YAML frontmatter takes `description`, `argument-hint`, `provider`, `model`, and `mode` (a Build or Plan mode or a permission mode), which apply unless you set them for that message.

When editing a queued prompt, use your send shortcut to save the text even if it starts with a slash. Finish or cancel the edit before editing another queued prompt or loading a different prompt from history or the stash. `Esc` discards the edit. `Ctrl+C` saves a nonempty edit to `/recover` so you can finish it later. Both leave the original message queued.
