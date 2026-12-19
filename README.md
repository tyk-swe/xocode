# xocode

**xocode** is a single-binary Go CLI and Bubble Tea TUI implementation of **T3 Code's Orchestrator V2**, bringing durable multi-thread coding-agent orchestration, hidden-ref Git checkpoints, Git worktrees, approvals, steering, forking, subagents, and durable YAML workflows directly to your terminal with one local server shared by all your terminals. The CLI, TUI and server ship in the same binary.

## Features & Architecture Highlights

- **Local Orchestrator V2 Server**
  - **Zero I/O in Command Decisions**: Per-thread locks, idempotent command receipts, and pure state transitions produce `(events, projections, outboxEffects)`.
  - **Atomic SQLite WAL Commits**: Domain events, materialized projections, command receipts, and outbox effects commit in a single SQLite transaction (`modernc.org/sqlite`, zero CGO).
  - **Per-Thread Ordered Effect Lanes**: Background `EffectWorker` processes provider turns, runtime request responses, checkpoint captures, and rollbacks strictly in FIFO order per thread.
  - **Honest Crash & Exit Recovery**: On startup, process-bound outbox effects tied to dead provider child processes are retired rather than blindly re-sending prompts, while replay-safe effects (such as checkpoint capture and cleanup) are requeued and interrupted runs and requests are cleanly settled. Recovery only runs when no other `xocode` process is using the home.
  - **Queued Follow-ups**: Only a completed run starts the next queued message. An interrupt, a failure, a restart, or a rollback holds the queue until you send another message, which joins the end, or you resume it or start one of its messages yourself. Starting a selected message runs it first and releases the remaining queue. Automatic notices keep their place by request time as you reorder your own messages. You can cancel a notice or resume the queue, but you cannot edit, move, steer or start a notice on its own.
  - **Steering by Restart**: A provider that cannot steer a running turn, such as generic ACP, is steered by restarting it. `/steer`, the other follow-up action, promoting a queued prompt, and `thread send --steer` interrupt the turn and start it again within the same run with your message, ending the provider process if it does not stop within 10 seconds. Ordinary follow-ups are still queued, and so is a steer sent before the turn has started.
  - **Archive and Settle**: Both need a thread with no active run, rollback, or delegated task. Archiving cancels queued messages and closes the thread's provider session, and an archived thread accepts no new work until you unarchive it. A background sweep also settles inactive finished threads, or threads whose pull request has merged or closed. A PR you link, a PR created in the thread, or a PR matched to its branch can trigger settlement, as can the rest of its stack. A PR the agent linked for context alone cannot. Open or unsynced links still block settlement on merge or close. Pinned threads, threads opted out with `thread auto-settle <thread-id> never`, and threads with queued work, pending requests, or awaited background work stay open. A snoozed thread is not settled for inactivity until its snooze ends. The sweep runs every minute while the server is running and uses the last known state of linked pull requests. `[settlement]` in `config.toml` sets `after_days` (default 7), `settle_on_pull_request_terminal` (default true) and `keep_threads_with_pull_requests` (default false). Project scripts marked `settle` run in a thread's own worktree whenever it settles, automatically or not, and never in the shared project folder. Their output and exit status appear in the thread transcript, and a script interrupted by shutdown runs again on the next start. An agent can only settle a thread whose project has settle scripts from Full access outside Plan mode.
- **Capability-Driven Providers & Live Model Discovery**
  - **Claude Code** (`claude` CLI bidirectional NDJSON `stream-json` stdio)
  - **Codex** (`codex app-server` JSON-RPC 2.0 stdio)
  - **Generic Strict ACP** (automatic discovery of [local coding agents](#local-coding-agents), custom commands in `~/.xocode/config.toml` and installs from the [ACP registry](https://agentclientprotocol.com/get-started/registry))
  - **fx**, **Google Antigravity** and **Pi** (ACP agents whose own permission modes xocode reports, and for fx and Antigravity switches to match the thread)
  - Live model discovery queries installed provider CLIs (`xocode provider models` and background discovery in the TUI) with curated fallback catalogs, reasoning effort descriptors, fast mode / service tier options, and custom configured models.
  - Honest degradation never fakes missing permission modes, rejects coordinated rollback before touching files if a provider cannot roll back its conversation, and falls back to bounded portable context handoffs across drivers.
  - A permission or Build and Plan mode change takes effect on the next turn. Providers that cannot switch inside a live session get a new session that resumes the conversation. If you tighten permissions while a run is active, Claude Code applies the change right away, and other providers add a notice to the run so you can interrupt it.
  - Allowing a Claude Code request for the session never writes persistent settings, and it cannot leave Plan mode or turn on full access.
  - Confirmation requests from Codex MCP servers show up as approvals. Requests that need typed input are cancelled with a notice.
  - In `Supervised` mode, Codex asks before every command and file change, and what you approve can write inside the project. Approved commands that run for more than a moment still cannot write outside it or reach the network. Plan mode stays read-only.
  - A provider switch hands the thread history to the new provider with your next prompt, and queued messages move to that provider too. Switching models within one provider keeps its conversation. A slash command is sent on its own, so the history waits for the next regular prompt.
  - If a provider no longer has a conversation, xocode starts a new one and hands it the thread history. Claude Code only reports this after receiving the prompt, so that run fails and your next message carries the history. Other resume errors fail the run and keep the conversation for another try.
- **Terminal workspace**
  - A layout adapted from [OpenCode](https://github.com/anomalyco/opencode), without tabs. Home is the draft for a new thread, and a searchable dialog switches between threads grouped by date or project, where you can pin, reorder, settle, archive, rename, and delete them. A pinned or active thread you move keeps its place across restarts, and `thread list` shows the same order.
  - The transcript folds file reads and searches into one row, shows file edits as syntax highlighted diffs and commands with the end of their output, and keeps a single todo list. Click a row to expand it, a turn footer to open its diff, or one of your prompts to revert or fork from it.
  - A sidebar shows context usage, cost, todos, modified files, subagents, and workflows. It docks beside the transcript on terminals wider than 120 columns and opens over it on narrower ones.
  - Approvals, agent questions, and ready plans take the place of the composer until you answer them. The composer completes `/` commands and `@` file paths, summarizes large pastes, keeps prompt history and a stash, and manages queued follow-ups.
  - A full screen diff viewer covers one turn, all turns, uncommitted changes, branch changes against the base, and recent commits.
  - Models, reasoning effort, speed, permissions (`Supervised`, `Auto-accept edits`, `Auto`, `Full access`), and Build or Plan mode each have a small dialog that only offers what the provider supports.
- **Merge Back**
  - `thread merge-back <fork-thread-id>`, or `/merge-back` inside a fork, hands the work done in the fork to its parent with the parent's next regular prompt. It covers the fork up to its latest completed run, or up to the run you pass with `--run`. Only the conversation moves, so no Git merge happens.
  - The parent must have no active run or queued message. Merging the same fork again replaces what is still waiting, and a different fork has to wait until the parent has received it. If you roll back the run that received it, it is sent again with your next prompt.
- **Attachments**
  - `thread start` and `thread send` take `--attach <path>`, which can be repeated and works without a prompt. In the TUI, pasting the absolute, `~/`, or `file://` path of an image, or of any other file outside the workspace, attaches it. When you edit a queued prompt, delete a file's label to remove it or paste a path to add another file. Editing the surrounding text keeps the files.
  - xocode keeps a private copy under `attachments` in its home directory, so the original can move or change afterwards. The copy is removed once no thread refers to it.
  - PNG, JPEG, GIF, and WebP images, recognized by their content, are sent to Claude Code, Codex, and ACP agents that accept images. Other files are passed to the agent by path. Claude Code can read exactly the files you attached without asking.
  - A message takes up to 100 attachments, with images up to 10 MiB each and 80 MiB in total, and other files up to 50 MiB each and 250 MiB in total.
- **Secrets and 1Password**
  - An agent asks for a token, password, or PIN with `request_secret`, which shows a masked card instead of a chat message, and the answer never enters the thread history. With `delivery: "secretRef"` xocode saves the value under `secrets` in its home and gives the agent a reference it can use in MCP server headers and environment variables. With `delivery: "file"` the agent gets a private file that is deleted after 24 hours.
  - Instead of the value, you can answer with a 1Password secret reference such as `op://vault/item/field` or `op://vault/item/section/field`. xocode then saves only the reference, never the value, and reads the value from 1Password each time it needs it, for example when a session starts an MCP server that uses it. A file delivery reads the value once to write the file. An MCP server in `config.toml` can name a reference directly with `secret_ref = "op://vault/item/field"`.
  - When `OP_CONNECT_HOST` and `OP_CONNECT_TOKEN` are set, xocode reads references from your 1Password Connect server and needs nothing else installed. Otherwise it runs `op read` from the 1Password CLI, which uses a service account when `OP_SERVICE_ACCOUNT_TOKEN` is set and your signed-in 1Password app otherwise. Names with characters other than letters, digits, spaces, `.`, `_` and `-` have to be written as IDs, and a read that takes longer than 45 seconds fails.
  - Agents inherit xocode's environment, so they can use the same service account or Connect token themselves. Give it access only to the vaults you are comfortable exposing to agents.
- **Pull Requests, Checks and Issues on GitHub, GitLab, Bitbucket, Azure DevOps and Forgejo**
  - The pull request, check and issue tools work on the host of the project's `origin` remote, or of the URL the agent passes. GitHub, including GitHub Enterprise, goes through `gh` and its login. GitLab, Bitbucket Cloud, Azure DevOps and Forgejo, including Codeberg, go through their REST APIs, so nothing else needs to be installed. A self-hosted GitLab or Forgejo instance is recognized by its version endpoint, and any other host stays on `gh`.
  - xocode never stores a host token. It reads the token from the variables the host's own CLI uses, and only when they name the same host: `GITLAB_TOKEN` with `GITLAB_HOST` for GitLab (a bare host means `https://`, and without `GITLAB_HOST` the token is for gitlab.com), `GITEA_TOKEN` with `GITEA_INSTANCE_URL` or `GITEA_CLI_HOST` for Forgejo, as `gt` reads them, and `AZURE_DEVOPS_EXT_PAT` for Azure DevOps on dev.azure.com, as `az devops` reads it. Bitbucket Cloud has no official CLI, so it uses `BITBUCKET_TOKEN`, an API token or access token. Otherwise xocode asks Git's credential helper for the login it keeps for that host, which is there once you have pushed over HTTPS with a token. A token is only sent to the host it belongs to, and for Azure DevOps on dev.azure.com also to its identity service at vssps.dev.azure.com to look up a reviewer.
  - Things a host cannot do return `capability_denied` and say why. On GitLab, the project's merge method decides between a merge commit and a fast-forward, so a rebase merge is refused, and an internal issue note needs at least the Planner role, since GitLab would otherwise post it publicly. Bitbucket Cloud removed its issue tracker, so the issue tools are refused there, and xocode does not read its CI logs or rerun its checks yet. On Forgejo, xocode does not read CI logs or rerun checks yet, and Forgejo has no API to resolve a review thread. Azure DevOps cannot return a pull request's diff or search pull requests by text, and only build policies can be rerun. Bitbucket Data Center is not supported yet.
- **Issues in Linear or Jira**
  - A project can keep its issues in a Linear team or a Jira Cloud project instead of its Git host. `xocode project tracker linear <project> --team ENG` reads a Linear personal API key from stdin, and `xocode project tracker jira <project> --site your-team.atlassian.net --project WEB --email you@example.com` reads a Jira API token from stdin. Jira API tokens created with scopes only work through Atlassian's gateway, which xocode does not use yet, so create one without scopes. Piping an `op://` reference instead stores only the reference, which is read from 1Password each time it is needed. xocode checks the key or token against the team or project before saving anything, and stores it in its secrets folder, never in `config.toml` or the project settings. `xocode project tracker clear <project>` goes back to the Git host and deletes the stored token, and removing the project deletes it too. Agents cannot change the tracker, and the project tools they get leave out the stored token's id.
  - With a tracker set, `list_issues`, `read_issue`, `create_issue`, `comment_on_issue` and `set_issue_state` work on that team or project, and `link_issue` takes keys like `ENG-123` and Linear or Jira issue URLs. Comments and state changes only go to issues in that team or project, and `read_issue` reads any issue the token can see. Pull requests and checks stay on the Git host. `set_issue_state` takes a workflow state by name, or `open` and `closed`, which leave an issue alone when it is already open or closed. Jira descriptions and comments are converted between Markdown and Atlassian Document Format. A Linear or Jira issue has one assignee, and neither tracker takes internal comments from xocode, so those requests return `capability_denied`.
- **Hidden-Ref Git Checkpoints & Worktrees**
  - Captures workspace snapshots into `refs/xocode/checkpoints/<thread-id>/<ordinal>` using an isolated temporary `GIT_INDEX_FILE` without mutating your Git index, stash, or branches. Snapshots and rollbacks leave xocode's settings file, saved secrets, attachments, runtime files, and state database alone, even when they sit inside the workspace or the workspace is the xocode home itself.
  - Supports isolated per-thread Git worktrees (`--worktree`), per-turn and full-thread unified diffs, and safe workspace-isolated coordinated rollbacks. Restoring files covers the whole Git worktree, so it is refused while another thread uses any directory in it, including a sibling project. Threads in their own Git worktree or in a nested repository do not count, and neither do threads whose folders are outside that worktree.
  - A thread started with a prompt in a new worktree creates the worktree and then runs the project's `setup` scripts before its first turn. The transcript shows each step with its output, and the status line shows which one is running. If either step fails, the run fails with the reason, and until another turn starts in the thread `thread retry <thread-id>` or `/retry` runs the failed step again and then the first turn. A retry reruns every setup script, including ones that passed before, so setup scripts should be safe to run more than once. Messages sent before the worktree exists wait for it. A thread started without a prompt creates its worktree right away and runs the setup scripts before its first turn.
  - A rollback to a point that the current provider conversation does not cover, such as one before a provider switch, starts a new conversation from the remaining history. Conversations on other providers that still hold the undone turns are not resumed.
  - A rollback that xocode stops while it restores files finishes on the next start. A rollback that cannot finish keeps every checkpoint and starts a new provider conversation from the full history, since the provider may already have rewound the old one.
- **Subagents & Durable Workflows**
  - Claude Code, Codex and compatible ACP agents get [agent tools](#agent-tools) from an MCP server that xocode runs on `127.0.0.1`. Top-level agents can delegate and manage their own tasks. A child can inspect its capabilities and work in its own thread. It cannot start a delegate, create another thread, schedule work or watch a PR.
  - Each provider session has its own token, which stops working when the session ends. Claude Code reads it from a private file in `~/.xocode/run`, Codex receives it in its thread settings, and ACP agents start `xocode mcp-bridge` with it in the environment. Any program running as your user that can read the token can call these tools for that thread.
  - Tools that act as you outside the agent's sandbox without an approval prompt only work for threads in Full access outside Plan mode. That covers opening, editing, reviewing and merging pull requests, rerunning checks, filing and changing issues, cloning a repository, registering a project folder, saving project scripts, adding or changing MCP servers, changing the custom instructions every agent gets, reading the URLs that start workflow runs, and starting a thread in an existing folder. A worktree handoff or a thread launched into a new worktree from any other thread skips the project's setup scripts, and Plan mode threads cannot hand off at all.
  - When a scheduled task fires in a thread that has since been given more permissions than the task was saved with, that run fails with a note instead of starting. A prompt that waits behind a turn already running is checked again when it starts or is moved into the running turn, so raising the thread's permissions while it waits makes it fail the same way. If you raise the thread's permissions while a scheduled run is going, your own messages to that run are still delivered. Only a thread with at least the task's permissions can run, change or delete a task, and a run that xocode was starting when it stopped shows as failed after the restart.
  - An agent can only send a message to, edit a queued message in, or answer a question in another thread that has no more permissions than its own. A message it queues there is checked again when it starts, the same way as a scheduled prompt. Picking a model option that sets the provider's own permission mode, such as an ACP agent's mode, also needs a thread in Full access outside Plan mode.
  - A delegated task runs in its own child thread, in the parent's checkout or in a worktree created from the parent's last commit. It never has more permissions than its parent and cannot delegate further. A thread can have 8 tasks running at a time.
  - The parent is told once when a task finishes, and continues from there. Interrupting or stopping the parent stops its tasks, tighter parent permissions reach them, and deleting the parent deletes their threads. Forks are kept. Rollback waits until the tasks have finished.
  - Finished tasks from the same parent turn share a queued notification until it starts. Asynchronous tasks default to `completionWake: "always"`. A task started with `mode: "wait"` defaults to `completionWake: "settled_only"`, so reading its result before the notification starts removes that task from the notification. The parent can change this later with `task_wake_policy`, and `task_cancel` drops the task from a notification that has not started. Canceling an active task also removes its parent’s queued follow-ups from the child thread. A result the parent read or dropped this way is not delivered again after a restart or rollback.
  - Waiting commands and workflow steps also wait for delegated tasks. In the terminal interface, the subagents dialog opens a task's thread, and a task that needs an approval or an answer is listed with the other threads.
  - Subagents that Claude Code and Codex start themselves appear in the transcript, the subagents dialog and `thread show` with their status and final report. xocode does not record their transcripts, their tool calls stay out of the parent's, and their approval requests name the subagent that is asking. One can keep running after its turn ends. Stopping the thread or interrupting a turn stops it, and waiting commands, workflow steps and rollback wait for it.
  - When Claude Code answers the result of background work after a turn has ended, xocode records the reply in a new run labelled "Continuing after background work finished". That run goes ahead of queued messages, follows the thread's current permissions and is included by waiting commands and workflow steps. If it fails, the queue is not held. When a provider tracks live background commands, an agent can call `xo_background_wait` with the IDs it needs. Waiting ends when those commands finish or their provider session closes. Background shell commands stop when the server exits. Outside Linux, force-quitting xocode can leave them running until they finish.
  - Resumable YAML workflows (`.yaml` or `.yml` files in `.xocode/workflows/` and `~/.xocode/workflows/`) combining `shell`, `agent`, and human `ask` approval gates persisted step-by-step in SQLite.

## Installation & Build

Requires **Go 1.26+** and `git` on your `PATH`.

```bash
# Install directly from GitHub into $GOPATH/bin
go install github.com/tyk-swe/xocode/cmd/xocode@latest

# Or build a local binary from a source checkout
go build -o xocode ./cmd/xocode
```

Verify installation and inspect configured providers, available CLIs, and discovered models:

```bash
xocode version
xocode config show
xocode provider list
xocode provider status
xocode provider models
```

## Quickstart

```bash
# 1. Launch the interactive TUI for the current Git repository (or pass a path)
xocode .

# 2. Or drive xocode headlessly from the CLI
xocode project add /path/to/repo
xocode thread start "Add unit tests for parser" --project /path/to/repo --provider claude --worktree
xocode thread list
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id>
```

## CLI Command Reference

Global flags available on every command:
- `--home <dir>`: Override the xocode home directory (default `$XOCODE_HOME` or `~/.xocode`).
- `--json`: Emit machine-readable JSON output.

### Local server

Opening the TUI or using a command that needs the runtime starts a background server for your xocode home. Multiple terminals can use the same home at once. Each home needs its own database. The server owns provider sessions, approvals, checkpoints, workflows, schedules and PR watches. Closing the last terminal leaves it running.

```sh
xocode thread start "Review the current branch" --wait=false
xocode thread list
xocode thread show <thread-id>
xocode thread stop <thread-id>
```

`thread start` and `thread send` wait for the reply by default. They report pending approvals and questions on stderr, including how to answer from another terminal. A failed, interrupted or held run returns an error. Use `--wait=false` to return as soon as the server accepts the message. In a waiting CLI command, Ctrl+C detaches. Use `thread stop` or `workflow cancel` to stop work. The TUI keeps its own interrupt shortcut. Use `/quit` to leave the TUI while work continues.

```sh
xocode server status
xocode server start
xocode server logs
xocode server stop
xocode server restart
xocode serve
```

`server status` and `server logs` do not start a server. `serve` runs it in the foreground. Automatic startup uses the launching shell's environment, including its PATH. After changing provider configuration or environment variables, let active work finish and run `xocode server restart` from the desired shell. Stop and restart affect every client of that home. Startup reconciles interrupted work without automatically resending prompts. There is no login or boot service installation.

Clients use authenticated HTTP on loopback. Keep the home directory private. Its `run/server.json` contains the current server's access token. Anyone with that token can control the server. Agent MCP sessions use a separate listener and separate credentials. The first start upgrades the database and retires the old terminal relay. Close older xocode processes before upgrading and use matching client and server versions.

### Interactive TUI

```text
xocode [path]
```

Opens Home for `[path]`, or for the current Git repository or registered project. Send a prompt to create a thread, press `Ctrl+X` then `L` to open a saved one, or press `Ctrl+P` to search every command.

### Projects

```text
xocode project add <path> [--title <name>]
xocode project list
xocode project remove <id-or-path>          (aliases: rm, delete)
```

### Threads

```text
xocode thread start [prompt|-] [--project <id|path> | --scratch] [--provider <id>] [--model <id>]
                               [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>] [--fast]
                               [--mode <runtime-mode>] [--interaction <default|plan>]
                               [--worktree] [--branch <name>] [--base <ref>]
                               [--title <title>] [--attach <path>]... [-f <file>]
                               [--wait=false | --output-only] [-q]
xocode thread send <thread-id> [message|-] [--model <id>]
                                           [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>]
                                           [--fast] [--steer | --queue]
                                           [--attach <path>]... [-f <file>]
                                           [--wait=false | --output-only] [-q]
xocode thread list [--project <id|path>] [--all]
xocode thread search <query> [--thread <id>] [--project <id|path>] [--archived] [--limit <n>] [--offset <n>]
xocode thread snooze <thread-id> --until <time-or-duration>
xocode thread unsnooze|read|unread <thread-id>
xocode thread show <thread-id>
xocode thread rename <thread-id> <title>
xocode thread move <thread-id> --project <id|path> [--directory <path>]
xocode thread mode <thread-id> [--mode <runtime-mode>] [--interaction <default|plan>]
xocode thread auto-settle <thread-id> <never|default>
xocode thread archive <thread-id>
xocode thread unarchive <thread-id>
xocode thread settle <thread-id>
xocode thread fork <thread-id> [--run <run-id> | --checkpoint <cp-id>]
                               [--provider <id>] [--model <id>] [--title <title>]
xocode thread merge-back <fork-thread-id> [--run <run-id>]
xocode thread switch-provider <thread-id> --provider <id> [--model <id>]
xocode thread stop <thread-id> [--reason <text>]
xocode thread retry <thread-id> [--output-only] [-q]
xocode thread approve <thread-id> <request-id> [--decision <accept|acceptForSession|acceptAlways|decline|cancel> | --option <index|label>]
                                               [--feedback <text>]
xocode thread answer <thread-id> <request-id> [--answers-json <json> | --answer k=v ...]
xocode thread delete <thread-id> [--force]  (alias: rm)
xocode thread queue list <thread-id>
xocode thread queue resume <thread-id>
xocode thread queue start <thread-id> <run-id>
xocode thread queue move <thread-id> <run-id> [--before <run-id>]
xocode thread queue cancel <thread-id> <run-id>
```

A prompt of `-`, or `-f -`, is read from stdin, and `-f <file>` reads it from a file. `--output-only` prints only the final reply, and `-q` hides progress updates.

`thread move` changes the thread's project and working directory metadata. It does not move files, so `--directory` must name an existing directory. The thread must not have unfinished work, and archived threads and delegated-task threads cannot move. xocode checks that the thread is still in the project and directory the caller saw, detaches the live provider session, and starts the next turn in the destination. When the working directory changes it also clears the branch, and the thread can no longer roll back to checkpoints taken in the old checkout.

Moving a thread to a project rooted at the folder it already works in, for example a worktree that later became a project of its own, keeps its branch because its working directory does not change.

Use `thread start --scratch` to give a thread its own private directory under `$XOCODE_HOME/scratch/`. Scratch projects stay out of project lists and pickers. They cannot use a worktree. Deleting the thread leaves its files on disk.

Search matches titles, branches, linked PRs, projects and message text in that order. Use `--thread` for individual message IDs and excerpts, newest first. Pass the returned `next` offset to read another page. Search ignores case, deleted threads, rolled back messages, subagents and workflow steps. Include the double quotes in the query for an exact phrase, as in `xocode thread search '"release notes"'`.

Snooze accepts an RFC3339 timestamp with a time zone or a duration such as `45m` or `2h30m`. A new approval request, question, failure or direct message wakes the thread early. Routine background updates and successful completions leave the timer running. Marking a thread unread persists until you open it or mark it read.

### Prompt context and private feedback

Both `thread start` and `thread send` accept these repeatable flags. Ordinary prompt text stays literal. Context becomes part of the message sent to the agent and appears in history.

| Flag | Context |
| --- | --- |
| `--ref-file <path>` | An absolute path or a file relative to the target workspace. |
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

Choose `old` for deleted lines and `new` for added lines. The range includes both ends. Omit `end` for a single line. Sources include `uncommitted`, `branch` with an optional `base`, `commit` with a `commit` SHA, `pr` with a `pr` URL or number as a string, `thread` for all turns and `turn` with a `checkpoint` ID. For a thread or turn diff in a new draft, include the source thread ID as `threadId`. Select lines present in the diff. Binary files and missing lines cannot be quoted.

### Checkpoints

```text
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id> [--checkpoint <id|ordinal>] [--full] [--stat]
xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal> [--force] [--no-files]
```

### Schedules

```text
xocode schedule list [--project <id-or-path> | --thread <id>]
xocode schedule show <id>
xocode schedule create --prompt <text> [--title <title>] [--project <id-or-path> | --thread <id>]
                       (--schedule <duration-or-time-or-json> | --at <HH:MM> [--timezone <zone>] [--weekdays <0-6,...>])
                       [--fresh-session] [--enabled=false] [--bind=false]
xocode schedule edit <id> [--prompt <text>] [--title <title>] [--schedule <value>] [--thread <id> | --bind=false] [--fresh-session=false]
xocode schedule enable|disable|run|delete <id>
```

Use `--schedule 2h` for an interval, an RFC3339 timestamp for a single run, or `--at 09:00 --timezone Europe/Paris --weekdays 1,2,3,4,5` for weekday mornings. Sunday is 0. Timing flags also work on edits. The server must be running when a schedule fires. Webhook schedules are unavailable.

A new task with `--thread` continues that thread unless you set `--bind=false`. Unbound tasks use worktrees in Git projects. `--fresh-session` starts with fresh provider context. The task keeps its permission ceiling when you edit it. Inspect the next occurrence and last result with `schedule show`.

### Pull requests, checks and issues

Use `--project <id-or-path>` or `--thread <id>` to select the workspace. The default is the registered project for the current directory. Linked items and watches require a thread. PRs accept a number or URL. Issues accept a key or URL and use the project's configured tracker. All commands support `--json`.

```text
xocode pr search [query] [--state <state>] [--limit <n>] [--cursor <n>]
xocode pr show <pr> [--include body,comments,threads,diff] [--cursor <n>]
xocode pr diff <pr>
xocode pr create --title <title> [--body <text>] [--head <branch>] [--base <branch>] [--draft] [--label <name>]
xocode pr update <pr> [--title <title>] [--body <text>] [--ready] [--state <state>] [--label <name>] [--remove-label <name>] [--reviewer <user>]
xocode pr comment <pr> --body <text> [--review-thread <id>]
xocode pr resolve|unresolve <pr> --review-thread <id>
xocode pr review <pr> --verdict <approve|request_changes|comment> [--body <text>] [--head-sha <sha>] [--comment <json>]...
xocode pr merge <pr> --head-sha <sha> [--method <method>] [--auto]
xocode pr linked --thread <id>
xocode pr link|unlink|unwatch <pr> --thread <id>
xocode pr watch <pr> --thread <id> [--until checks|merged]
xocode pr generate|guide <pr>
xocode pr checks list <pr> [--cursor <n>]
xocode pr checks logs <pr> [--check <name>] [--tail <lines>]
xocode pr checks rerun <pr> [--check <name>]
xocode issue search [query] [--state <state>] [--limit <n>] [--cursor <n>]
xocode issue show <issue>
xocode issue create --title <title> [--body <text>] [--label <name>] [--assignee <user>]
xocode issue comment <issue> --body <text> [--internal]
xocode issue transition <issue> --state <state>
xocode issue linked --thread <id>
xocode issue link|unlink <issue> --thread <id>
```

CLI writes run without a confirmation prompt. Use `pr show` to inspect the head SHA before approving, publishing inline comments or merging. Those operations require `--head-sha` and reject a stale commit. For a public review, pass a separate `--comment '{"path":"README.md","line":6,"startLine":4,"side":"RIGHT","body":"Explain the default"}'` for each excerpt. Use `LEFT` for the old side. For private agent feedback use `thread send --diff-comment`.

`pr linked` includes derived stack order. `pr generate` starts a review guide, and `pr guide` reads it and reports whether the reviewed head changed. Use `nextCursor` to continue a search. If the host's result limit is reached, narrow the query. Some hosts support only a subset of actions.

### Durable Workflows

```text
xocode workflow store list [--prefix <prefix>]
xocode workflow store get|delete <key>
xocode workflow store set <key> <json-value>
xocode workflow hooks [list] [--project <id|path>] [--reveal]
xocode workflow hooks reveal <workflow> <hook> [--project <id|path>]
xocode workflow defs [--project <id|path>]
xocode workflow run <name-or-yaml-path> [--project <id|path>] [--input k=v ...] [--key <dedupe-key>] [--tag <tag>] [--subject <text>]
xocode workflow list [--project <id|path>] [--status <status>] [--tag <tag>] [--subject <text>]
xocode workflow show <run-id>
xocode workflow asks [--run <run-id>] [--kind <kind>]
xocode workflow answer <run-id> <ask-id> [--choice <val>] [--reason <text>] [--text <text>] [--resume]
xocode workflow signal (--run <run-id> --wait <step> | --workflow <name> --channel <channel>) --value <json> [--project <id|path>]
xocode workflow withdraw <run-id> <ask-step> [--reason <text>]
xocode workflow resume <run-id>
xocode workflow cancel <run-id> [--reason <text>]
```

The workflow store is shared across projects in one xocode home. Quote JSON values for the shell, as in `xocode workflow store set builds/latest '{"status":"ready"}'`. Hook listings show names. Reveal a private URL explicitly when you need it. It expires when the server stops.

`workflow run` treats its argument as a file path only when it ends in `.yaml` or `.yml`. Anything else is looked up by name among the discovered workflows, so a file in the current directory can never stand in for a named workflow.

If the server dies, the next server startup marks the interrupted workflow as paused, and `workflow resume` continues from the interrupted step. A resumed agent step reuses the answer when the step's own prompt, or a follow-up to it, already finished in its thread, and otherwise sends the prompt again in a new thread. A follow-up is the report of a task that the step's prompt or one of its follow-ups delegated, or a continuation after background work that finishes before any prompt you send to that thread yourself. Your own prompts and the tasks they delegate never count as the step's answer. The commands a shell step started are stopped when the process running it dies, except on Windows, and an interrupted shell step runs again.

### Providers, Configuration & Diagnostics

```text
xocode provider list
xocode provider status
xocode provider models [provider-id] [--live=false]
xocode provider add-acp <id> --command <cmd> [--arg <arg> ...] [--display-name <name>]
                                             [--default-model <model>] [--model <id> ...]
                                             [--env K=V ...] [--workdir <dir>]
xocode provider registry
xocode provider install <agent-id>
xocode provider remove <id>                  (aliases: rm, delete)
xocode provider enable <id>
xocode provider disable <id>
xocode config show
xocode config init [--force]
xocode config set <key> <value>
xocode doctor [--fix]
xocode version
```

`provider models` runs live model discovery by default, and `--live=false` shows the fallback catalog without querying provider CLIs. `provider registry` lists the agents in the [ACP registry](https://agentclientprotocol.com/get-started/registry) and whether each one installs here as a native build, through `npx`, or through `uvx`. `provider install <agent-id>` adds one as an ACP provider named after its registry ID. A native build is downloaded over HTTPS, checked against the SHA-256 the registry lists when it lists one, and unpacked into `agents/<agent-id>/<version>` in the xocode home, which checkpoints and rollbacks leave alone. An npm or PyPI agent runs through `npx` or `uvx`, which must be on `PATH` and downloads the pinned version the first time the agent starts. Running `provider install` again moves the provider to the version the registry lists now and keeps the display name, models, default model, workdir, and environment values you set. Most agents also need you to sign in with their own CLI before they can start a session. `config set --help` lists the keys it accepts. `doctor` checks Git availability, configured providers, SQLite integrity, state counts, and orphan hidden Git checkpoint refs, and `--fix` repairs stale metadata and runs `VACUUM`.

## Interactive TUI Reference

### Keybindings

`Ctrl+X` is the leader key. Press it, let go, then press the second key within two seconds. Dialogs, prompts, and most labels also respond to the mouse.

| Keybinding | Action |
| --- | --- |
| `Ctrl+P` | Search every command |
| `Ctrl+O` | Open a thread or project |
| `Ctrl+X` `N` | Start a new thread |
| `Ctrl+X` `L` | Switch thread |
| `Ctrl+X` `M` | Switch model |
| `Ctrl+X` `A` | Switch mode |
| `Ctrl+X` `P` | Change permissions |
| `Ctrl+X` `B` | Toggle the sidebar |
| `Ctrl+X` `D` | View the diff |
| `Ctrl+X` `S` | View provider and workspace status |
| `Ctrl+X` `E` | Expand or collapse tool output |
| `Ctrl+X` `U` | Undo the last turn |
| `Ctrl+X` `Q` | Quit |
| `Shift+Tab` | Toggle between Build and Plan mode |
| `Ctrl+T` | Cycle reasoning effort |
| `Ctrl+R` | Rename the thread |
| `Ctrl+Z` | With an empty prompt, undo the last pin, settle, or archive change |
| `Enter` | Send the prompt |
| `Ctrl+X` `Enter` | While a run is active, use the other follow-up action (steer or queue) |
| `Ctrl+J`, `Alt+Enter`, `Shift+Enter`, `Ctrl+Enter` | Insert a newline (the last two need a terminal with extended keys) |
| `Esc` `Esc` | Interrupt the active run |
| `Ctrl+C` | Clear the prompt, then interrupt the run, then quit once idle |
| `Up` / `Down` | Recall earlier prompts |
| `Ctrl+S` | Stash or restore the prompt |
| `Alt+S` / `Alt+Up` / `Alt+X` | Steer with, edit, or cancel a queued prompt |
| `PgUp` / `PgDn` | Scroll the transcript a page (`Ctrl+U` / `Ctrl+D` half a page, `Ctrl+Up` / `Ctrl+Down` a line) |
| `Ctrl+G` / `Ctrl+Alt+G` | Jump to the first or latest message (`Home` and `End` also work with an empty prompt) |
| `?` | With an empty prompt, show help |

### Dialog, Prompt, and Diff Keys

| Where | Keys |
| --- | --- |
| Search | Type to search conversations and thread names, `Ctrl+F` browse messages in a thread, `Enter` jump to a match, `Alt+O` filter to the current project, `Ctrl+L` include archived threads |
| Threads | `Alt+U` mark unread, `Alt+R` mark read, `Alt+P` pin, `Shift+Up` / `Shift+Down` move, `Ctrl+R` rename, `Ctrl+D` twice to delete, `Ctrl+S` settle, `Alt+A` archive, `Ctrl+L` show archived, `Ctrl+G` group by project, `Ctrl+Z` undo |
| Models | `Tab` / `Shift+Tab` switch provider, `Ctrl+F` favorite, `Ctrl+T` effort, `Ctrl+R` refresh. Opens on Favorites when you have any. Older models fold into a row at the end of each provider |
| Queued prompts | `Enter` edit, `Ctrl+S` steer now, `Ctrl+G` start now, `Ctrl+R` resume, `Shift+Up` / `Shift+Down` move, `Ctrl+D` twice to cancel |
| Permission request | `Left` / `Right` choose, `Enter` confirm, `Ctrl+F` full screen, `Esc` dismiss. `Enter` is ignored for half a second after the request appears |
| Composer references | `@` files, threads, projects and models, `#` pull requests, `$` skill paths, `:` editable skill instructions. Choose with the arrow keys and `Tab` or `Enter` |
| Multiline dialogs | `Enter` newline, `Ctrl+S` continue, `Esc` cancel |
| Diff feedback | Move with `j` or `k`, press `v` then move to extend, or click the first and last line. Press `c` to comment, `e` to edit or remove comments. Close the diff to return private feedback to the composer |
| PR reviews | Open a public review draft from PR details, add comments and press `P` to publish. Confirm the target and SHA. Leaving the viewer keeps public comments separate from the agent draft |
| Workflows | `Ctrl+T` store, hooks, filters, signals and withdrawals, `Ctrl+R` resume, `Alt+X` twice to cancel |
| Diff viewer | `j` / `k` scroll, `Ctrl+D` / `Ctrl+U` half a page, `g` / `G` top or bottom, `n` / `p` file, `]` / `[` hunk, `s` single file, `b` file list, `d` source, `r` roll back a turn, `q` or `Esc` close |

### Composer Slash Commands

| Slash Command | Description |
| --- | --- |
| `/clear` | Start a fresh provider session with your next prompt in this thread. `Esc` cancels before sending. Earlier messages and checkpoints stay visible |
| `/compact` | Compact the conversation when the provider supports it |
| `/scratch [title]` | Start a private scratch draft without a worktree |
| `/search [query]` | Search thread metadata and conversation text |
| `/snooze [time]`, `/unsnooze` | Set or clear a thread snooze |
| `/quote` | Choose an assistant reply or plan and edit the quoted excerpt |
| `/schedules` | Inspect, create, edit, run or delete scheduled tasks |
| `/prs`, `/issues` | Search or manage pull requests, checks and issues in the active workspace |
| `/new [title]` | Start a new thread, optionally with a title |
| `/worktree [branch] [base]` | Start a new thread in an isolated Git worktree |
| `/threads`, `/sessions` | Switch thread |
| `/open` | Open a thread or project |
| `/project add [path]` | Add a project directory |
| `/rename [title]` | Rename the thread |
| `/pin`, `/settle`, `/archive` | Pin, settle, or archive the thread |
| `/auto-settle` | Toggle whether the thread can settle automatically |
| `/delete` | Delete the thread |
| `/fork [title]` | Fork the thread from its latest stable point |
| `/merge-back` | Hand this fork's work to its parent thread |
| `/models [model-id]`, `/model` | Pick a model, or switch to the one you name |
| `/provider [instance] [model]` | Switch provider with a native or portable context handoff |
| `/effort [level]` | Change reasoning effort |
| `/speed [on\|off]`, `/fast` | Change speed |
| `/permissions` | Change permissions |
| `/mode [mode]` | Switch mode, or set `supervised`, `auto-edits`, `auto`, `full`, `plan`, `build`, or `default` |
| `/plan` | Toggle Plan mode |
| `/diff [checkpoint-id\|ordinal]` | View the diff |
| `/checkpoints`, `/checkpoint`, `/timeline` | Show checkpoints |
| `/undo [checkpoint-id\|ordinal]`, `/rollback` | Undo the last turn, or roll back to a checkpoint |
| `/status` | View provider and workspace status |
| `/workflows [resume\|list\|tools]`, `/workflow` | Open workflows or resume one |
| `/stop [reason]` | Interrupt the run or stop the thread |
| `/steer <instruction>` | Steer the running turn |
| `/queue <message>` | Queue a follow-up after the running turn |
| `/attach <path>` | Attach a file or image to the prompt |
| `/resume` | Resume a held queue |
| `/retry` | Retry the worktree creation or setup scripts that failed the first run |
| `/help` | Show shortcuts and commands |
| `/quit`, `/exit` | Quit xocode |

The TUI also accepts slash commands advertised by the active provider. Unknown commands stay in the composer for correction. During a turn, provider commands wait in the queue even when you choose steer. Promoting a queued command moves it to the front. When editing a queued prompt, `Enter` saves the text even if it starts with a slash.

In the TUI, a successful revert restores the first removed prompt and its attached files to the composer. The old draft goes into the stash. If a saved attachment is missing, the revert stops before changing the conversation or workspace.

## New threads and follow-ups

The CLI and TUI use your explicit choices first, followed by project defaults, configured defaults and the provider’s defaults. When you leave the model unset and have no project or configured model default, an ACP agent chooses the model for its session. A new TUI draft starts fresh. Picking a model or changing permissions in one thread leaves the next draft’s defaults alone. If a provider cannot use the current permission or interaction mode, choose a compatible mode before switching.

Use `--worktree=false` or turn off the worktree in the draft to stay in the project checkout even when the project or configuration enables worktrees by default. An explicit `--fast=false` also overrides the saved speed setting.

Without a title, the thread starts with the first line of the prompt, up to 60 characters. With only attachments it uses the first filename. An empty thread starts as `New Thread`. A provider that supports title generation can replace this initial title after the first completed turn.

While a turn is running, `follow_up_behavior = "queue"` queues ordinary follow-ups. With `"steer"`, xocode steers when the provider supports live steering and queues otherwise. Use `/queue` or `/steer` in the TUI, or `thread send --queue` or `thread send --steer` in the CLI, to choose how to deliver one message.

## Agent tools

Ask the agent to check `orchestrator_capabilities` before it delegates. The reply includes the settings it would inherit, available modes, limits and reasons a provider cannot run a task. The short list keeps the current model, defaults, custom models and favorites. Search by provider, model or alias to find others. Use `refresh` after changing providers. Specify `target.providerInstanceId` to select an account when providers share a driver.

An ACP agent may see only a few tools at first. It can use `tool_search` with an exact name to get the full input schema, then pass `name` and `arguments` to `tool_call`. In deferred mode without a proxy, search adds matching tools to the list. The tools available depend on the thread, provider and connected services. In `xo_mcp_servers_read`, `servers` shows saved settings and `granted` names the user servers offered when the current session started. A provider may support only some transports.

### Getting a result from another thread

Use `delegate_task` for a separate assignment. The child gets the brief you write. Its parent receives a notice when the child needs an answer, and can use `xo_pending_request` with the child thread and request IDs to read the question and answer by question ID. Approvals and workflow questions stay with the user. A follow-up sent by the parent to a completed child with `xo_thread_send` returns a new `taskId` in the same child thread. Keep each task ID to retrieve its own result. A wait for a queued message promoted to steering follows the turn that received it. Without a run ID, `xo_thread_wait` skips held messages. `xo_queue` previews up to 1,000 characters and reads up to 16,000 characters per message. Check `truncated` before editing.

For a structured result in a new top-level thread, an agent can call `xo_thread_launch` with these arguments.

```json
{
  "title": "Check the API",
  "message": "Review the staged API changes and report your verdict.",
  "clientRequestId": "api-review-1",
  "outputSchema": {
    "type": "object",
    "required": ["verdict"],
    "properties": { "verdict": { "enum": ["ready", "revise"] } }
  }
}
```

The reviewer receives the schema and submits JSON text with `xo_submit_output`. Pass the returned `threadId` and `runId` to `xo_thread_wait` with `untilOutput` set to true. A submitted result can arrive before the turn finishes. Check `timedOut` and `outputMissing` separately. An `outputSchema` or `freshContext` on a message to a busy thread queues a separate turn.

To send files, call `xo_attachment_prepare_upload` for each file, POST the bytes before the upload URL expires and pass the returned IDs in `attachmentIds` on `xo_thread_launch` or `xo_thread_send_attachments`. The same thread can retry a rejected batch or discard a pending upload.

### Finding earlier work

`xo_thread_read` opens on the latest messages. Pass `earlierPosition` back as `beforePosition` for the previous page. Set `view` to `activity` for commands and file changes. Continue a long item with its `itemId` and `nextTextOffset` as `textOffset`.

`pull_request_read` filters out resolved review threads unless you set `includeResolved`. Use `nextCursor` for list pages and `nextDiffOffset` for patch text. A review guide uses the PR diff and records the head it reviewed. Check `stale` after a push. Providers without text generation get a diff outline.

When retrying a tool that accepts `clientRequestId`, keep that ID for the same operation in the same calling thread. Use a fresh ID for new work. Masked prompts reuse the previous response only within the current provider grant. For `xo_workflow`, use `idempotencyKey` when starting a run and `signalId` when waking a wait. That way a retried signal cannot advance another run waiting on the same channel.

## Configuration & Custom ACP Agents

Configuration is stored in `~/.xocode/config.toml` (overridable via `XOCODE_HOME` or `--home`), and you can inspect effective defaults and configured providers anytime with `xocode config show`. Built-in Claude Code and Codex providers automatically discover live model catalogs and option descriptors from installed CLIs (`xocode provider models`) while falling back to curated defaults and merging any custom `models` configured below. You can add custom strict ACP-compliant agents either via `xocode provider add-acp` or by editing `config.toml`. A provider `command` must be a command name found on `PATH` or an absolute path, and relative paths are never resolved against the project directory. `xocode provider add-acp` and `xocode config set providers.<id>.command` turn a relative command into an absolute path from the directory you run them in.:

```toml
# db_path = "/custom/path/state.db"  (optional, defaults to state.db in the home)

[defaults]
provider = "claude"
model = "claude-opus-5-5"
effort = "medium"
fast_mode = false
follow_up_behavior = "steer"
runtime_mode = "approval-required"
interaction_mode = "default"
use_worktree = false
auto_checkpoint = true
usage_limit_retry = true

[settlement]
after_days = 7
settle_on_pull_request_terminal = true
keep_threads_with_pull_requests = false

[providers.claude]
driver = "claude"
display_name = "Claude Code"
command = "claude"
default_model = "claude-opus-5-5"

[providers.codex]
driver = "codex"
display_name = "Codex"
command = "codex"
default_model = "gpt-6.2-sol"

[providers.my-acp-agent]
driver = "acp"
display_name = "My ACP Agent"
command = "my-acp-cli"
args = ["--stdio"]
default_model = "default"
models = ["custom-model-1"]
workdir = "/path/to/agent/dir"
enabled = true

[providers.my-acp-agent.env]
MY_AGENT_LOG = "warn"
```

### Local coding agents

Claude Code and Codex are built in. At startup the server also looks for these commands on its `PATH`. If you already have OpenCode, for example, run `xocode thread start --provider opencode` or press `Ctrl+X` then `M` and use `Tab` to select OpenCode. If an agent lists no models, choose **Use provider default** to let it pick one.

| Provider ID | Required commands |
| --- | --- |
| `antigravity-acp` | `agy` |
| `cursor` | `cursor-agent` |
| `fx` | `fx` |
| `gemini` | `gemini` |
| `github-copilot-cli` | `copilot` |
| `grok-build` | `grok` |
| `kiro` | `kiro-cli` |
| `muse-code` | `muse` |
| `opencode` | `opencode` |
| `pi-acp` | `pi` and `pi-acp` |

Discovery checks for executables without installing anything or writing to `config.toml`. A saved provider with the same ID or an ACP command pointing to the same executable takes precedence, even when disabled. Removing a custom entry can reveal the local provider again. Use `xocode provider disable opencode` to opt out or `xocode config set defaults.provider opencode` to make it your default.

`xocode config show` uses the running server's settings. When the server is stopped, it previews the settings and providers for your current shell. After installing a CLI or changing provider settings, let active work finish and run `xocode server restart` from the shell with the right `PATH`.

### Coding agents over ACP

Check an agent with `xocode provider status` and `xocode provider models <id>`, which says `source=live` when it reached the agent. For agents outside the list above, use `xocode provider install <agent-id>` or add a command to `config.toml`. An agent installed from the registry is not on your `PATH`, so run the sign-in commands below through the `command` path that `provider install` saved in `config.toml`. An agent that needs the client to sign it in takes `auth_method`, the ID of one of the sign-in methods it lists, which xocode sends right after the handshake. If the agent does not list that ID, the session fails with the IDs it does list. The generic `acp` driver leaves the agent in whatever mode it starts in (switchable through its mode model option) and answers `session/request_permission` requests according to the thread's permission mode: Supervised prompts in the UI, Auto-accept edits approves workspace file changes and asks for the rest, and Auto and Full access approve automatically while reads and searches never wait. The `fx`, `antigravity` and `pi` drivers know their agent's modes and offer only those. `fx` and `antigravity` also put the agent in the mode that matches the thread before its first turn, and the agent's mode setting is then no longer shown as a model option. ACP has no conversation rollback, so xocode refuses to roll back threads on these agents, though it still captures their checkpoints and diffs.

OpenCode installs with `xocode provider install opencode` and lists its models and its build and plan modes without signing in. Models from providers you set up in OpenCode need its own login.

Pi runs through the pi-acp bridge. `xocode provider install pi-acp` starts it with `npx` and saves it with the `pi` driver, and the bridge starts the `pi` coding agent, which must be on `PATH` (`npm install -g @earendil-works/pi-coding-agent`). Pi runs tools without asking for approval, so the `pi` driver offers only Full access, and a thread can move to Pi only from a provider that can run it in Full access first. pi-acp does not pass tool servers on to Pi, so Pi threads cannot use xocode's delegation tools.

Muse Code installs with `xocode provider install muse-code`, which also sets `MUSE_EXPERIMENTAL_ACP = "on"`. Sign in with `muse login` first, or it refuses to start a session.

Kiro installs with `xocode provider install kiro`. Sign in with `kiro-cli login` first, or it refuses to start a session. Kiro decides on its own which tools it runs without asking, and xocode cannot see or change that setting over ACP, so check it in Kiro before you rely on Supervised.

Cursor installs with `xocode provider install cursor`. Sign in with its `login` subcommand, then run `xocode config set providers.cursor.auth_method cursor_login` so xocode asks Cursor to use that login.

Google Antigravity installs with `xocode provider install antigravity-acp`, which saves it with the `antigravity` driver. Supervised uses the default mode. Auto-accept edits selects `accept-edits`. Full access starts `agy acp` with `--dangerously-skip-permissions`. To use a Gemini API key, set `auth_method = "gemini-api-key"` and put `GEMINI_API_KEY` in the provider's `env`.

fx is not in the ACP registry. Install it with the script at <https://fx.sh/setup.sh> and xocode will use the `fx` driver. Supervised runs its `ask` mode, Auto its `auto` mode, where fx's automatic safety review checks each action, and Full access its `full-access` mode. xocode passes the mode with `--permission-mode` when it starts fx, so a thread's mode does not become the default fx saves for its own sessions.

When Claude Code or Codex fails a run on a usage limit and reports when the limit resets, xocode sends "Continue where you left off." to that thread once the reset time passes, with the same model, permissions and output schema as the failed run. The reset time is read from the stored run, so this also happens after a restart, as long as it is less than a day past the reset. Archived and settled threads, delegated subagent and workflow step threads, and threads waiting on an approval or a question are skipped, and a reset time that had already passed when the run failed is ignored. Turn it off with `xocode config set defaults.usage_limit_retry false`.

## Example Durable Workflow YAML

Place workflow definitions as `.yaml` or `.yml` files in `<project>/.xocode/workflows/` (project overrides) or `~/.xocode/workflows/` (global):

```yaml
name: release-check
version: 1
description: Run tests, ask an agent to summarize changes, and gate release on human approval.
title: "Release check ({{.Inputs.target}})"

inputs:
  target:
    type: string
    default: "main"

steps:
  - id: test
    name: Run test suite
    type: shell
    cmd: "go test ./..."
    timeout: "5m"

  - id: review
    name: Agent release notes
    type: agent
    provider: claude
    prompt: |
      Tests passed with output:
      {{.Steps.test.Output}}

      Draft concise release notes for target {{.Inputs.target}}.

  - id: gate
    name: Human release approval
    type: ask
    title: "Approve release?"
    prompt: "Review agent summary:\n{{.Steps.review.Output}}"
    choices:
      - value: approve
        label: Approve and tag
      - value: cancel
        label: Abort release
        require_reason: true
    on_choice:
      approve: continue
      cancel: cancel

  - id: published
    name: Wait for the external publish job
    type: wait
    channel: "release-published-{{.Inputs.target}}"

  - id: announce
    name: Record approval
    type: shell
    when: '{{eq .Steps.gate.Choice "approve"}}'
    cmd: 'echo Release {{shellQuote .Steps.published.Value}} approved for {{shellQuote .Inputs.target}}'
```

A workflow takes `concurrency`, `tags` and `subject`. An input takes `description` and `required`, and any step takes `description` and `retries`. Set `kind` on an ask step to filter pending questions in `xo_workflow`. A shell step takes `cwd` and `env` (and `command` as another name for `cmd`). An agent step takes `model`, `runtime_mode`, `interaction_mode` and `worktree`. A wait step takes `channel`, and its signal is available to later steps as `.Steps.<step>.Value` and `.Output`. An `on_choice` target is `continue`, `stop`, `cancel`, or the `id` of a later step.

Run and resume across interruptions:

```bash
xocode workflow run release-check --input target=v0.1.0
xocode workflow asks
xocode workflow answer <run-id> <ask-id> --choice approve --resume
xocode workflow signal --workflow release-check --channel release-published-v0.1.0 --value '"v0.1.0"'
xocode workflow withdraw <run-id> gate --reason "release window passed"
```

A signal wakes the step it names, or the oldest wait on that workflow and channel, and resumes the run. It fails when nothing is waiting. A wait step takes any JSON value, and an ask step takes `{"choice":"approve","reason":"optional"}`. Withdrawing an ask ends it with an empty choice and the given reason, and the run carries on.

A workflow that lists `hooks` can also be started over HTTP:

```yaml
name: on-push
hooks: [github]
steps:
  - id: triage
    type: agent
    prompt: 'Look at this {{index .Inputs.headers "x-github-event"}} event: {{.Inputs.body}}'
```

Ask an agent for the workflow's hooks, which it reads with the `hooks` action of the `xo_workflow` tool, to get one URL per hook on the MCP server xocode runs on `127.0.0.1`. A `POST` to that URL starts a run with the request's `headers` (names in lower case), raw `query` string and `body` as inputs, and answers `202` with the `runId` once the run is stored. Each URL holds a random secret that only the running xocode process knows, so the URLs change when xocode restarts. Only agents in Full access outside Plan mode can list them, but a URL starts runs for anyone who has it, including an agent that reads it in another thread's transcript, so treat it like a password. Requests a web page sends from another site are refused, and bodies are limited to 1 MiB.

## Architecture Overview

```text
cmd/xocode/main.go          Thin binary entrypoint with SIGINT/SIGTERM handling
internal/server/            Local HTTP server and runtime lifecycle
internal/rpc/               Versioned request, response and event types
internal/client/            Server discovery, startup and subscriptions
internal/app/               Server runtime wiring, OrchestratorAgentRunner, TUIBackend, Doctor
internal/cli/               Cobra command tree and human/JSON formatters
internal/tui/               Bubble Tea terminal UI: transcript, composer, dialogs, prompts, diff viewer
internal/orchestrator/      Pure V2 command policy, EventSink, per-thread EffectWorker, Crash Recovery
internal/store/             Pure-Go SQLite WAL storage (events, projections, receipts, outbox, workflows)
internal/checkpoint/        Hidden-ref Git checkpoints (refs/xocode/checkpoints/...), diffs, rollback, worktrees
internal/handoff/           Fork & provider-switch strategy resolver and bounded portable context handoff
internal/workflow/          YAML workflow loader, template interpolation, durable step runner & ask gates
internal/provider/          ProviderAdapter interface, Registry, passive probes (claude, codex, acp with fx, antigravity and pi, mock)
internal/acpregistry/       ACP registry index, platform matching, and agent installs
internal/mcpserver/         Loopback MCP server and stdio bridge that give agents the delegation tools
internal/attachment/        Private copies of files and images attached to prompts
internal/proc/              Process-group handling for the Git and shell commands xocode runs
internal/config/            ~/.xocode/config.toml loader & atomic writer
internal/domain/            Core Orchestrator V2 IDs, entities, commands, events, projections, capabilities
internal/testkit/           Test harness for end-to-end orchestrator tests on the mock provider
```

## License & Attribution

`xocode` is licensed under [AGPL-3.0-only](LICENSE), including Section 13 source disclosure obligations for modified network deployments. The project owner reserves the right to change the license for future releases and to offer commercial or alternative licenses. See the [licensing policy](LICENSING.md) and [NOTICE](NOTICE) for full scope, trademark terms, and commercial licensing inquiries (`support@mail.tyk.sh`).

All contributions are governed by the [Contributor License Agreement](CLA.md), which grants the project owner sublicensing and relicensing rights while you retain copyright in your work. Contributors should read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request. Report vulnerabilities privately under the [security policy](SECURITY.md). Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).

`xocode` is a Go CLI/TUI port and adaptation of the Orchestrator V2 architecture, domain contracts, event/outbox/projection model, capability-driven provider adapter interfaces, hidden-ref checkpointing design, and durable workflow semantics from **T3 Code** (`Copyright (c) 2026 T3 Tools Inc.`, MIT License). See [NOTICE](NOTICE) for full attribution and the original MIT license notice.
