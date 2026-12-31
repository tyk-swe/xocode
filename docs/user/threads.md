# Working with threads

Each conversation in xocode is a durable thread stored by the local server. Threads survive closing your terminal and restarting provider processes.

## New threads and defaults

The CLI and TUI use your explicit choices first, followed by project defaults, configured defaults, and the provider's defaults. When you leave the model unset and have no project or configured model default, an ACP agent chooses the model for its session. A new TUI draft starts fresh. Picking a model or changing permissions in one thread leaves the next draft's defaults alone. If a provider cannot use the current permission or interaction mode, choose a compatible mode before switching.

Use `--worktree=false` or turn off the worktree toggle in the draft to stay in the project checkout even when the project or configuration enables worktrees by default. An explicit `--fast=false` also overrides the saved speed setting.

Without a title, the thread starts with the first line of the prompt, up to 60 characters. With only attachments it uses the first filename. An empty thread starts as `New Thread`. A provider that supports title generation can replace this initial title after the first completed turn.

### Compare models

Repeat `--model` on `xocode thread start` to give the same prompt, attachments, and references to several models in a Git project. Each value is `[provider/]model`, and a provider prefix is only needed when more than one provider offers that model. Every model gets its own thread and worktree, titled `<title> (<model>)`, and the threads share a `models-…` tag so you can list them with `xocode thread list --tag <tag>`.

Because each thread needs a separate worktree and branch, you cannot combine several models with `--worktree=false`, `--branch`, or `--scratch`. By default the command waits for every thread and prints each result. With `--json` it prints an array with one entry per model. If one model fails, the others still run, the failure is reported, and the command exits with an error.

### Sharing a worktree

Use `xocode thread start --in-worktree <thread-id>` to start a fresh thread in another thread's Git worktree, for example to review or test its uncommitted changes without carrying over its conversation. The source thread must be in the same project and its worktree must exist. The new thread does not own the worktree, so deleting or settling it leaves the directory in place.

### Scratch threads

Use `xocode thread start --scratch` (or `/scratch [title]` in the TUI) to give a thread its own private directory under `$XOCODE_HOME/scratch/`. Scratch projects stay out of project lists and pickers and cannot use a worktree. Deleting the thread leaves its files on disk.

## Follow-ups, queueing, and steering

While a turn is running, `follow_up_behavior = "queue"` queues ordinary follow-ups. With `"steer"`, xocode steers when the provider supports live steering and queues otherwise. Use `/queue` or `/steer` in the TUI, or `thread send --queue` or `thread send --steer` in the CLI, to choose how to deliver one message.

### Queued follow-ups

A completed run starts the next queued message. Pausing or clearing an autonomous goal interrupts only its own turn and lets queued user messages proceed. Stopping a turn directly, a failure, a restart, or a rollback holds the queue until you send another message (which joins the end), resume the queue, or start one of its messages yourself. Starting a selected message runs it first and releases the remaining queue. Automatic notices keep their place by request time as you reorder your own messages. You can cancel a notice or resume the queue, but you cannot edit, move, steer, or start a notice on its own.

Canceling a queued message while editing it in the same terminal stashes the edit. Press `Ctrl+S` on an empty prompt to retrieve it. If the message starts or another client cancels it before you save, use `/recover` in the editing terminal to retrieve the failed edit as an unsent prompt. Review it before sending to avoid repeating work.

### Steering by restart

A provider that cannot steer a running turn, such as generic ACP, is steered by restarting it. `/steer`, the other follow-up action, promoting a queued prompt, and `thread send --steer` interrupt the turn and start it again within the same run with your message, ending the provider process if it does not stop within 10 seconds. Ordinary follow-ups are still queued, and so is a steer sent before the turn has started.

## Forking and merge-back

Use `xocode thread fork <thread-id>` (or `/fork [title]` in the TUI) to branch a thread from its latest stable point, a specific run (`--run`), or a checkpoint (`--checkpoint`). Forks stay listed independently and are not deleted when their parent is deleted.

`xocode thread merge-back <fork-thread-id>`, or `/merge-back` inside a fork, hands the work done in the fork to its parent with the parent's next regular prompt. It covers the fork up to its latest completed run, or up to the run you pass with `--run`. Only the conversation moves, so no Git merge happens.

The parent must have no active run or queued message. Merging the same fork again replaces what is still waiting, and a different fork has to wait until the parent has received it. If you roll back the run that received it, it is sent again with your next prompt.

## Moving threads

`xocode thread move <thread-id> --project <id|path> [--directory <path>]` changes the thread's project and working directory metadata. It does not move files, so `--directory` must name an existing directory. The thread must not have unfinished work, and archived threads and delegated-task threads cannot move.

xocode checks that the thread is still in the project and directory the caller saw, detaches the live provider session, and starts the next turn in the destination. When the working directory changes it also clears the branch, and the thread can no longer roll back to checkpoints taken in the old checkout. Moving a thread to a project rooted at the folder it already works in, for example a worktree that later became a project of its own, keeps its branch because its working directory does not change.

## Cross-machine handoff

`xocode thread handoff <thread-id> <peer-env> [--project <target>] [--worktree] [--branch <name>]` moves an idle thread to a linked peer xocode server. It bundles unpushed Git commits, uncommitted tracked changes, untracked, non-ignored regular files, and the thread's portable conversation history, then restores them on the peer environment so the next turn continues with full context.

Handoff refuses to export a thread with active runs, queued messages, pending requests, or running tasks, and refuses to apply Git state into a peer workspace that has uncommitted changes. It can fast-forward the current branch or create a new one. If the peer has its own commits, choose a new branch or pass `--worktree` to keep the original checkout intact.

## Switching providers and conversation recovery

After `/clear` starts a new conversation, later handoffs and portable forks carry only history from that conversation onward. Earlier messages remain visible in the transcript.

A provider switch (`xocode thread switch-provider <thread-id> --provider <id> [--model <id>]` or `/provider`) hands the thread history to the new provider with your next prompt, and queued messages move to that provider too. Switching models within one provider keeps its conversation. A slash command is sent on its own, so the history waits for the next regular prompt.

If a provider no longer has a conversation, xocode starts a new one and hands it the thread history. Claude Code only reports this after receiving the prompt, so that run fails and your next message carries the history. Other resume errors fail the run and keep the conversation for another try.

If a tool, MCP server, skill, or instruction change has not reached an idle thread, run `/restart-session` or `xocode thread restart-session <thread-id>` so that its next turn opens a new agent session and resumes the conversation when the provider supports it.

## Idle compaction and usage-limit retries

When a provider supports context compaction and reports prompt cache expiry (such as Claude Code), the server automatically compacts an idle, finished thread once its active context reaches 100,000 tokens and its prompt cache is within 2 minutes of expiring. Threads that are settled, archived, deleted, snoozed, waiting on pending requests or background work, or showing a proposed plan are skipped.

When Claude Code or Codex fails a run on a usage limit and reports when the limit resets, xocode sends "Continue where you left off." to that thread once the reset time passes, with the same model and output schema. The retry cannot use broader permissions than the failed run. The reset time is read from the stored run, so this also happens after a restart, as long as it is less than a day past the reset. Fresh scheduled sessions, archived and settled threads, delegated subagent and workflow step threads, and threads waiting on an approval or a question are skipped, and a reset time that had already passed when the run failed is ignored. Turn it off with `xocode config set defaults.usage_limit_retry false`.

The failed run in the transcript shows "Auto-resumes at" and the reset time while the retry is pending, and "Resets at" once it is cancelled or the thread is not eligible. Use `/cancel-resume` or `xocode thread cancel-resume <thread-id>` to cancel only that retry, which leaves queued messages and the goal as they are. `/stop` and `xocode thread stop <thread-id>` also cancel it, and additionally hold the queue and pause the goal. A cancelled retry stays cancelled across a server restart. `/snooze reset` snoozes the thread until the reset time.

## Searching, snoozing, and unread state

`xocode thread search <query>` matches titles, branches, linked PRs, projects, and message text in that order. Use `--thread` for individual message IDs and excerpts, newest first. Pass the returned `next` offset to read another page. Search ignores case, deleted threads, rolled back messages, subagents, and workflow steps. Include the double quotes in the query for an exact phrase, as in `xocode thread search '"release notes"'`.

`xocode thread snooze <thread-id> --until <time-or-duration>` accepts an RFC3339 timestamp with a time zone or a duration such as `45m` or `2h30m`. A new approval request, question, failure, or direct message wakes the thread early. Routine background updates and successful completions leave the timer running. In the TUI, use `Alt+M` in the thread switcher to snooze or wake the highlighted thread. Snoozed threads appear under **Snoozed** and stay out of thread cycling and send-and-next until they wake. Marking a thread unread with `thread unread` persists until you open it or mark it read.

## Archive and settlement

Run `xocode thread unsettle <thread-id>` to reactivate a settled thread without starting a turn.

Both archiving and settling require a thread with no active run, rollback, or delegated task. Archiving cancels queued messages and closes the provider session. The TUI asks for confirmation if work is queued. Unarchiving lets you send new work, but it cannot restore a canceled queue.

A background sweep runs every minute while the server is running and settles inactive finished threads, or threads whose pull request has merged or closed, using the last known state of linked pull requests:

- A PR you link, a PR created in the thread, or a PR matched to its branch can trigger settlement, as can the rest of its stack. A PR the agent linked for context alone cannot.
- Open or unsynced links still block settlement on merge or close.
- Pinned threads, threads opted out with `thread auto-settle <thread-id> never`, and threads with queued work, pending requests, or awaited background work stay open.
- A snoozed thread is not settled for inactivity until its snooze ends.

`[settlement]` in `config.toml` sets `after_days` (default `7`), `settle_on_pull_request_terminal` (default `true`), and `keep_threads_with_pull_requests` (default `false`).

Project scripts marked `settle` run in a thread's own worktree whenever it settles, automatically or not, and never in the shared project folder. Their output and exit status appear in the thread transcript, and a script interrupted by shutdown runs again on the next start. An agent can only settle a thread whose project has settle scripts from Full access outside Plan mode.
