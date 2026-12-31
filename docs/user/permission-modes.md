# Permission modes

Permission modes control when an agent must ask for your approval before running commands or editing files. Set them per thread in the TUI with `Ctrl+X` `P` (or `/permissions`, `/mode`), or from the CLI with `xocode thread mode <thread-id> --mode <runtime-mode> --interaction <default|plan>` (or `xocode config set runtime_mode <mode>`). CLI flags, `config set`, and TUI `/mode` accept both canonical values and friendly aliases case-insensitively.

| Label | Canonical value | Accepted aliases | Behavior |
| --- | --- | --- | --- |
| **Supervised** | `approval-required` | `supervised`, `approval` | Requests approval for commands and file changes. |
| **Auto-accept edits** | `auto-accept-edits` | `auto-edits`, `auto-edit` | Approves workspace file edits automatically and asks for other actions. |
| **Auto** | `auto` | `auto` | Uses automatic review where the provider supports it. |
| **Full access** | `full-access` | `full` | Runs commands and edits without approval prompts. |

Build (`default`, alias `build`) and Plan (`plan`) interaction modes are separate from permission modes. Toggle them with `Shift+Tab` or `/plan`, or pass `--interaction build` or `--interaction plan` on the CLI.

## Declarative permission rules

You can define fine-grained `allow`, `ask`, and `deny` rules so routine commands run without repeated prompts while dangerous commands stay blocked across every provider that emits approval requests.

Add `[[permission_rules]]` entries to `~/.xocode/config.toml` (global) or a repository's `xocode.toml` (shared project defaults), or manage project and global rules interactively in `/permissions` (`Ctrl+X` `P`).

```toml
[[permission_rules]]
name = "allow-go-test"
action = "allow"
kind = "command"
command_prefix = "go test"

[[permission_rules]]
name = "deny-force-push"
action = "deny"
kind = "command"
command_prefix = "git push --force"
```

Each rule specifies an `action` (`allow`, `ask`, or `deny`) and one or more targets: `kind` (`command`, `file-read`, `file-change`, `mcp-elicitation`, or `dynamic_tool_call`), `command_prefix`, `tool` (glob), or `path` (glob with `**` support). Precedence is strict across merged project, global, and repository rules: `deny` overrides `ask`, and `ask` overrides `allow`.

- **Always allow**: Selecting **Always allow** in the permission dock saves a normalized project rule for future threads while approving the current session.
- **Shell safety**: Command-prefix `allow` rules parse shell tokens and never auto-approve redirections, subshells, or compound commands (`&&`, `||`, `;`, `|`) unless every segment matches an `allow` rule.
- **Repository trust**: `deny` and `ask` rules in `xocode.toml` apply immediately. `allow` rules in `xocode.toml` remain inactive until you trust the repository config hash with `xocode project trust`.
- **Plan mode and ceilings**: `allow` rules never bypass Plan mode for commands or file changes and always respect scheduled and cross-thread permission ceilings.

## When changes take effect

A permission or Build and Plan mode change takes effect on the next turn. Providers that cannot switch inside a live session get a new session that resumes the conversation. If you tighten permissions while a run is active, Claude Code applies the change right away, and other providers add a notice to the run so you can interrupt it.

## Provider differences

xocode only offers modes a provider actually supports and never fakes unsupported enforcement.

- **Claude Code**: Allowing a request for the session never writes persistent settings, and it cannot leave Plan mode or turn on Full access.
- **Codex**: In `Supervised` mode, Codex asks before every command and file change, and what you approve can write inside the project. Approved commands that run for more than a moment still cannot write outside it or reach the network. Plan mode stays read-only. Confirmation requests from Codex MCP servers show up as approvals, and requests that need typed input are cancelled with a notice.
- **Generic ACP**: Leaves the agent in whatever mode it starts in (switchable through its mode model option) and answers `session/request_permission` requests according to the thread's permission mode: Supervised prompts in the UI, Auto-accept edits approves workspace file changes and asks for the rest, and Auto and Full access approve automatically while reads and searches never wait.
- **fx**: Offers `Supervised` (`ask`), `Auto` (`auto`), and `Full access` (`full-access`), passed with `--permission-mode` on startup so a thread's mode does not change fx's own saved default.
- **Google Antigravity**: Uses the default mode for Supervised, selects `accept-edits` for Auto-accept edits, and starts `agy acp` with `--dangerously-skip-permissions` for Full access.
- **Pi**: Driven over Pi's native RPC protocol and supports all four permission modes (`Supervised`, `Auto-accept edits`, `Auto`, and `Full access`), Plan mode, and native command and file approval prompts.
- **Kiro**: Offers `Supervised`, which turns Kiro's Autopilot off so it asks before writes and commands, and `Full access`, which turns Autopilot on. See [Providers and ACP](./providers.md#agent-notes-and-permissions).
- **Cursor**: Offers `Supervised` (`ask`), `Auto` (`agent`), and `Full access` (`agent` started with `--force`).

## Actions requiring Full access outside Plan mode

Tools that act as you outside the agent's sandbox without an approval prompt only work for threads in Full access outside Plan mode. That covers:

- Opening, editing, reviewing, and merging pull requests, rerunning checks, and filing or changing issues.
- Cloning a repository, registering a project folder, and saving project scripts.
- Adding or changing MCP servers and changing the custom instructions every agent gets.
- Reading the URLs that start HTTP workflow runs.
- Starting a thread in an existing folder.
- Settling a thread whose project has `settle` scripts.
- Picking a model option that sets a provider's own permission mode, such as an ACP agent's mode.

A worktree handoff or a thread launched into a new worktree from any other thread skips the project's setup scripts, and Plan mode threads cannot hand off at all.

## Ceilings for schedules and cross-thread actions

When a scheduled task fires in a thread that has since been given more permissions than the task was saved with, that run fails with a note instead of starting. A prompt that waits behind a turn already running is checked again when it starts or is moved into the running turn, so raising the thread's permissions while it waits makes it fail the same way. If you raise the thread's permissions while a scheduled run is going, your own messages to that run are still delivered. Only a thread with at least the task's permissions can run, change, or delete a task.

An agent can only send a message to, edit a queued message in, or answer a question in another thread that has no more permissions than its own. A message it queues there is checked again when it starts, the same way as a scheduled prompt. Delegated child threads never have more permissions than their parent, and tighter parent permissions reach them automatically.
