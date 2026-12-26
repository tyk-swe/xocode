# CLI reference

Global flags available on every command:

- `--home <dir>`: Override the xocode home directory (default `$XOCODE_HOME` or `~/.xocode`).
- `--json`: Emit machine-readable JSON output. Without `--json`, commands print concise human-readable summaries or tables, and pagination hints are written to stderr so stdout stays clean for piping.

Run `xocode --help` or `xocode <command> --help` for full flags.

## Interactive TUI

```text
xocode [path]
xocode -c | --continue [path]
xocode -r [thread-id] | --resume [thread-id]
```

Use `-c` or `--continue` to resume the most recently updated thread in the resolved project (falling back to Home draft mode when no threads exist). Use `-r <thread-id>` or `--resume <thread-id>` to jump directly into a specific thread, or bare `-r` / `--resume` (optionally with `[path]`) to open the interactive thread picker on startup.

See [Interactive TUI](./tui.md) for layout, keybindings, and slash commands.

## Local server

```text
xocode server status
xocode server start
xocode server logs
xocode server stop
xocode server restart
xocode serve
```

See [Local server and diagnostics](./server.md).

## Projects

```text
xocode project add <path> [--title <name>]
xocode project list
xocode project remove <id-or-path>          (aliases: rm, delete)
xocode project tracker linear <project> --team <key>
xocode project tracker jira <project> --site <site> --project <key> --email <email>
xocode project tracker clear <project>
```

See [Pull requests, checks and issues](./source-control.md#linear-and-jira-cloud-issue-trackers) for tracker token setup.

## Threads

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
xocode thread list [--project <id|path>] [--all | --archived]
xocode thread open <thread-id>
xocode thread search <query> [--thread <id>] [--project <id|path>] [--archived | --all] [--limit <n>] [--offset <n>]
xocode thread snooze <thread-id> --until <time-or-duration>
xocode thread unsnooze|read|unread <thread-id>
xocode thread show <thread-id>
xocode thread export <thread-id> [--format <markdown|md|json>] [--output <path>] [--include-tools] [--include-thoughts]
xocode thread rename <thread-id> <title>
xocode thread move <thread-id> --project <id|path> [--directory <path>]
xocode thread mode <thread-id> [--mode <runtime-mode>] [--interaction <default|plan>]
xocode thread auto-settle <thread-id> <never|default>
xocode thread archive <thread-id>
xocode thread unarchive <thread-id>
xocode thread settle <thread-id> [-q]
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
xocode thread queue resume <thread-id> [--wait=false | --output-only] [-q]
xocode thread queue start <thread-id> <run-id> [--wait=false | --output-only] [-q]
xocode thread queue move <thread-id> <run-id> [--before <run-id>]
xocode thread queue cancel <thread-id> <run-id>
```

When `thread start`, `thread send`, `thread retry`, `thread queue resume`, `thread queue start`, `workflow run`, `workflow resume`, `workflow signal`, `workflow withdraw`, or `workflow answer --resume` waits with `--json` and work blocks on an approval or question, the command exits with status 2 and prints JSON with `status` set to `needs_input` and the pending `request`. Use `request.threadId` and `request.id` to respond, including when a child thread or workflow step needs input. The server keeps the work alive. Without `--json`, the command streams progress to stderr, prints approval or answer instructions, and keeps waiting.

A prompt of `-`, or `-f -`, is read from stdin, and `-f <file>` reads it from a file. `--output-only` prints only the final reply, and `-q` hides progress updates and status lines on stderr. Mode flags (`--mode`, `--interaction`, and `config set runtime_mode` or `interaction_mode`) accept both canonical values and friendly labels case-insensitively (`supervised` or `approval`, `auto-edits` or `auto-edit`, `auto`, `full`, `build`, `plan`). Both `thread start` and `thread send` also accept the repeatable context flags (`--ref-file`, `--ref-thread`, `--ref-project`, `--ref-model`, `--ref-pr`, `--skill`, `--expand-skill`, `--quote`, `--diff-comment`) described in [Interactive TUI](./tui.md#prompt-context-and-private-feedback). See [Working with threads](./threads.md) for queueing, steering, merge-back, search, snooze, and settlement behavior.

## Checkpoints

```text
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id> [--checkpoint <id|ordinal>] [--full] [--stat]
xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal> [--force] [--no-files] [-q]
```

See [Checkpoints and worktrees](./checkpoints.md).

## Schedules

```text
xocode schedule list [--project <id-or-path> | --thread <id>]
xocode schedule show <id>
xocode schedule create --prompt <text> [--title <title>] [--project <id-or-path> | --thread <id>]
                       (--schedule <duration-or-time-or-json> | --at <HH:MM> [--timezone <zone>] [--weekdays <0-6,...>])
                       [--fresh-session] [--enabled=false] [--bind=false]
xocode schedule edit <id> [--prompt <text>] [--title <title>] [--schedule <value>] [--thread <id> | --bind=false] [--fresh-session=false]
xocode schedule enable|disable|run|delete <id>
```

See [Schedules](./schedules.md).

## Pull requests, checks and issues

Use `--project <id-or-path>` or `--thread <id>` to select the workspace. The default is the registered project for the current directory.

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

See [Pull requests, checks and issues](./source-control.md).

## Workflows

```text
xocode workflow store list [--prefix <prefix>]
xocode workflow store get|delete <key>
xocode workflow store set <key> <json-value>
xocode workflow hooks [list] [--project <id|path>] [--reveal]
xocode workflow hooks reveal <workflow> <hook> [--project <id|path>]
xocode workflow defs [--project <id|path>]
xocode workflow run <name-or-yaml-path> [--project <id|path>] [--input k=v ...] [--key <dedupe-key>] [--tag <tag>] [--subject <text>] [-q]
xocode workflow list [--project <id|path>] [--status <status>] [--tag <tag>] [--subject <text>]
xocode workflow show <run-id>
xocode workflow asks [--run <run-id>] [--kind <kind>]
xocode workflow answer <run-id> <ask-id> [--choice <val>] [--reason <text>] [--text <text>] [--resume] [-q]
xocode workflow signal (--run <run-id> --wait <step> | --workflow <name> --channel <channel>) --value <json> [--project <id|path>] [-q]
xocode workflow withdraw <run-id> <ask-step> [--reason <text>] [-q]
xocode workflow resume <run-id> [-q]
xocode workflow cancel <run-id> [--reason <text>]
```

Workflow execution commands stream step transitions and active thread tool progress to stderr unless `-q` or `--json` is passed. With `--json`, they follow the same exit status 2 `needs_input` contract as thread and queue commands when an agent step waits for approval or input.

See [Workflows](./workflows.md).

## Providers, configuration, and diagnostics

```text
xocode provider list
xocode provider status
xocode provider models [provider-id] [--live=false] [-q]
xocode provider add-acp <id> --command <cmd> [--arg <arg> ...] [--display-name <name>]
                                             [--default-model <model>] [--model <id> ...]
                                             [--agent-env K=V ...] [--workdir <dir>]
xocode provider registry
xocode provider install <agent-id> [-q]
xocode provider remove <id>                  (aliases: rm, delete)
xocode provider enable <id>
xocode provider disable <id>
xocode config show
xocode config init [--force]
xocode config set <key> <value>
xocode doctor [--fix]
xocode version
```

See [Providers and ACP](./providers.md), [Configuration](./configuration.md), and [Local server and diagnostics](./server.md).
