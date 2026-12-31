# CLI reference

Global flags available on every command:

- `--home <dir>`: Override the xocode home directory (default `$XOCODE_HOME` or `~/.xocode`).
- `--env <name>`: Connect to a linked remote peer environment instead of the local server.
- `--json`: Emit machine-readable JSON output. Without `--json`, commands print concise human-readable summaries or tables, and pagination hints are written to stderr so stdout stays clean for piping.
- `--debug`: Include raw technical details in error output.

Run `xocode --help` or `xocode <command> --help` for full flags.

## Interactive TUI

```text
xocode [path|prompt] [-p <prompt> | -f <file>] [-C <dir>]
                     [--provider <id>] [-m|--model <id>]
                     [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>] [--fast]
                     [--permissions|--mode <runtime-mode>] [--interaction <default|plan>]
                     [--worktree] [--branch <name>] [--base <ref>] [--scratch]
                     [--attach <path>]... [--add-dir <dir>]...
xocode -c | --continue [path] [-C <dir>]
xocode -r [thread-id] | --resume [thread-id] [-C <dir>]
```

Pass a prompt like `xocode "Explain the tests"` or use `-f`/`--file` to start a thread and open it in the TUI. Use `-p`/`--prompt` for a single word or text that looks like a command or path. Attaching a file with `--attach` also starts a thread.

Without a prompt or attachment, session overrides apply only to the first draft, even when you send it in the background. Use `-C`/`--cd` or a positional directory path to target another project directory.

Use `-c` or `--continue` to resume the most recently updated thread in the resolved project (falling back to Home draft mode when no threads exist). Use `-r <thread-id>` or `--resume <thread-id>` to jump directly into a specific thread, or bare `-r` / `--resume` (optionally with `[path]` or `-C <dir>`) to open the interactive thread picker on startup.

See [Interactive TUI](./tui.md) for layout, keybindings, and slash commands.

To compare models, repeat `--model` on `thread start` as `[provider/]model`, for example `xocode thread start "Fix the flaky test" --model claude/<model> --model codex/<model>`. Each model gets its own thread and Git worktree. See [Working with threads](./threads.md#compare-models).

## Local server, services, and remote environments

```text
xocode server status
xocode server start
xocode server logs
xocode server stop
xocode server restart
xocode serve [--host <host>] [--port <port>] [--tls-cert <path>] [--tls-key <path>] [--allow-origin <origin>]...
             [--tailscale-serve] [--tailscale-serve-port <port>]
xocode service install|protect [--host <host>] [--port <port>] [--tailscale-serve] [--tailscale-serve-port <port>]
                               [--platform <linux|darwin|windows>] [--service-dir <dir>] [--no-activate]
xocode service status|restart|uninstall [--platform <linux|darwin|windows>] [--service-dir <dir>] [--no-activate]
xocode pair [--scope <read-only|operate|full-access>] [--label <text>] [--ttl <duration>] [--url <url>]
xocode pair list
xocode pair revoke <token-id>
xocode environment link <name> (--url <url>... --token <token> [--fingerprint <sha256>] [--scope <scope>] [--insecure] [--no-verify] | --ssh <target> [--remote-home <dir>] [--binary-url <url>])  (alias: env)
xocode environment list [--probe]
xocode environment probe <name-or-env-id>
xocode environment unlink <name-or-env-id>
xocode trace summary [--project <id-or-path>] [--thread <id>] [--since <duration>] [--export] [--otlp-endpoint <url>]
```

See [Local server and diagnostics](./server.md).

## Projects

```text
xocode project add <path> [--title <name>] [--track <path>]... [--ignore-repo <pattern>]...
                          [--worktree-base <dir>] [--worktree-branch-template <tmpl>]
                          [--worktree-submodules <none|init|recursive>] [--worktree-sparse-patterns <path>]
                          [--worktree-layout-hook <cmd>] [--worktree-cleanup-enabled]
                          [--worktree-cleanup-inactive-days <n>] [--worktree-cleanup-settled]
                          [--worktree-cleanup-merged-pr] [--worktree-cleanup-protect-dirty]
xocode project init [path] [--force]
xocode project list
xocode project show [id-or-path]
xocode project set <id-or-path> [--title <name>] [--provider <id>] [--model <id> | --clear-model]  (alias: config)
                                [--use-worktree | --clear-use-worktree]
                                [--start-from-origin | --clear-start-from-origin]
                                [--auto-pull | --clear-auto-pull]
                                [--track <path>]... [--untrack <path>]...
                                [--ignore-repo <pattern>]... [--unignore-repo <pattern>]...
                                [--workflow-triggers] [--worktree-base <dir>] [--worktree-branch-template <tmpl>]
                                [--worktree-submodules <none|init|recursive>] [--worktree-sparse-patterns <path>]
                                [--worktree-layout-hook <cmd>] [--worktree-cleanup-enabled]
                                [--worktree-cleanup-inactive-days <n>] [--worktree-cleanup-settled]
                                [--worktree-cleanup-merged-pr] [--worktree-cleanup-protect-dirty]
xocode project relocate <id-or-path> <new-path> [--expect-missing-root <path>]
xocode project trust [id-or-path] [--revoke]
xocode project script list [id-or-path]                     (alias: ls)
xocode project script add <id-or-path> --name <name> --command <cmd> [--setup] [--settle] [--async] [--stop-on-settle] [--replace]
xocode project script remove <id-or-path> <name>            (aliases: rm, delete)
xocode project remove <id-or-path>                          (aliases: rm, delete)
xocode project tracker list [id-or-path]
xocode project tracker linear <project> --team <key> [--additional-scope <key>]...
xocode project tracker jira <project> --site <site> --project <key> --email <email> [--additional-scope <key>]...
xocode project tracker remove <project> [--kind <linear|jira>] [--site <site>] [--scope <key>]
xocode project tracker clear <project>
```

See [Pull requests, checks and issues](./source-control.md#linear-and-jira-cloud-issue-trackers) for tracker token setup.

## Threads

```text
xocode thread start [prompt|-] [--project <id|path> | --scratch] [--provider <id>] [--model <id>]
                               [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>] [--fast]
                               [--permissions <runtime-mode>] [--interaction <default|plan>]
                               [--worktree] [--branch <name>] [--base <ref>]
                               [--in-worktree <thread-id>] [--add-dir <dir>]...
                               [--title <title>] [--attach <path>]... [-f <file>]
                               [--wait=false | --output-only] [-q]
xocode thread send <thread-id> [message|-] [--model <id>]
                                           [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>]
                                           [--fast] [--steer | --queue] [--fresh]
                                           [--attach <path>]... [-f <file>]
                                           [--wait=false | --output-only] [-q]
xocode thread list [--project <id|path>] [--all | --archived] [--tag <name>]... [--hide-tag <name>]...
xocode thread sessions [--provider <id>] [--project <id|path>] [--cwd <dir>]
xocode thread import <native-session-id> --provider <id> [--project <id|path>] [--cwd <dir>] [--title <title>] [--model <id>] [--mode <runtime-mode>] [--interaction <default|plan>]
xocode thread import --file <path|url|-> [--from <auto|xocode|claude|opencode>] [--force] [--project <id|path>] [--provider <id>] [--title <title>] [--model <id>] [--mode <runtime-mode>] [--interaction <default|plan>]
xocode thread open <thread-id>
xocode thread search <query> [--thread <id>] [--project <id|path>] [--archived | --all] [--limit <n>] [--offset <n>]
xocode thread snooze <thread-id>... --until <time-or-duration>
xocode thread unsnooze|read|unread <thread-id>...
xocode thread show <thread-id>
xocode thread export <thread-id> [--format <markdown|md|json>] [--output <path>] [--include-tools] [--include-thoughts] [--sanitize]
xocode thread rename <thread-id> <title>
xocode thread tag <thread-id> [tag...] [--add <tag>]... [--remove <tag>]... [--clear]
xocode thread move <thread-id> --project <id|path> [--directory <path>]
xocode thread handoff <thread-id> <peer-env> [--project <id|title>] [--worktree] [--branch <name>]
xocode thread mode <thread-id> [--permissions <runtime-mode>] [--interaction <default|plan>]
xocode thread configure <thread-id> [--provider <id>] [--model <id>]
                                    [--effort <none|minimal|low|medium|high|xhigh|max|ultra|ultrathink>] [--fast]
xocode thread auto-settle <thread-id> <never|default>
xocode thread archive <thread-id>...
xocode thread unarchive <thread-id>...
xocode thread settle <thread-id>... [-q]
xocode thread unsettle <thread-id>
xocode thread fork <thread-id> [--run <run-id> | --checkpoint <cp-id>]
                               [--provider <id>] [--model <id>] [--title <title>]
xocode thread merge-back <fork-thread-id> [--run <run-id>]
xocode thread switch-provider <thread-id> --provider <id> [--model <id>]
xocode thread stop <thread-id> [--reason <text>] [--force]
xocode thread cancel-resume <thread-id>
xocode thread restart-session <thread-id>
xocode thread retry <thread-id> [--output-only] [-q]
xocode thread approve <thread-id> <request-id> [--decision <accept|acceptForSession|acceptAlways|decline|cancel> | --option <index|label>]
                                               [--feedback <text>]
xocode thread answer <thread-id> <request-id> [--answers-json <json> | --answer k=v ...]
xocode thread delete <thread-id>... [--force]  (alias: rm)
xocode thread queue list <thread-id>
xocode thread queue resume <thread-id> [--wait=false | --output-only] [-q]
xocode thread queue start <thread-id> <run-id> [--wait=false | --output-only] [-q]
xocode thread queue move <thread-id> <run-id> [--before <run-id>]
xocode thread queue cancel <thread-id> <run-id>
```

Pass `--in-worktree <thread-id>` to `thread start` to work in that thread's [worktree](./threads.md#sharing-a-worktree). The new thread joins the source thread's project, and the flag cannot be combined with `--worktree`, `--branch`, `--base`, `--scratch`, or several `--model` values.

To capture the new thread ID in a script, use `id=$(xocode thread start --project . --wait=false -q)`. With `--json`, the command still returns the thread and projection.

Use `xocode thread send "$id" --fresh "Start a new review"` to begin a new provider conversation in the same thread. Earlier messages stay visible. A fresh prompt waits for an active turn to finish. Answer pending questions first and omit `--steer`.

Run `xocode thread show <thread-id>` to review a pending request from another terminal. It prints the full prompt, the reason when available, and the commands you can use to respond.

`xocode thread show` also says who sent each message, for example `[user] (user via cli)` or `[user] (agent via provider from <thread-id>)` for a message another thread sent. With `--json`, each message has `createdBy` (`user`, `agent`, or `system`), `creationSource` (`tui`, `cli`, `provider`, `workflow`, or `system`), and `senderThreadId` when another thread sent it. Schedules, goals, and other automatic follow-ups use `system`.

`xocode thread configure <thread-id>` prints the thread's provider, model, and model options. With `--model`, `--effort`, or `--fast`, it saves them right away for the thread's next turn, and a running turn keeps its model. `--provider` with a different provider switches the thread like `thread switch-provider`, which a running turn blocks.

When `thread start`, `thread send`, `thread retry`, `thread queue resume`, `thread queue start`, `workflow run`, `workflow resume`, `workflow signal`, `workflow withdraw`, or `workflow answer --resume` waits with `--json` and work blocks on an approval or question, the command exits with status 2 and prints JSON with `status` set to `needs_input` and the pending `request`. Use `request.threadId` and `request.id` to respond, including when a child thread or workflow step needs input. The server keeps the work alive. Without `--json`, the command streams progress to stderr, prints approval or answer instructions, and keeps waiting.

A prompt of `-`, or `-f -`, is read from stdin, and `-f <file>` reads it from a file. `--output-only` prints only the final reply, and `-q` hides progress updates and status lines on stderr. Mode flags (`--permissions` or its alias `--mode`, `--interaction`, and `config set runtime_mode` or `interaction_mode`) accept both canonical values and friendly labels case-insensitively (`supervised` or `approval`, `auto-edits` or `auto-edit`, `auto`, `full`, `build`, `plan`). Both `thread start` and `thread send` also accept the repeatable context flags (`--ref-file`, `--ref-thread`, `--ref-project`, `--ref-model`, `--ref-pr`, `--skill`, `--expand-skill`, `--quote`, `--diff-comment`) described in [Interactive TUI](./tui.md#prompt-context-and-private-feedback). See [Working with threads](./threads.md) for queueing, steering, merge-back, search, snooze, and settlement behavior.

## Checkpoints

```text
xocode checkpoint list <thread-id>
xocode checkpoint diff <thread-id> [--checkpoint <id|ordinal>] [--full] [--stat]
xocode checkpoint rollback <thread-id> <checkpoint-id|ordinal> [--force] [--no-files | --files-only] [-q]
xocode checkpoint redo <thread-id> [--force] [-q]
```

See [Checkpoints and worktrees](./checkpoints.md).

## Schedules

```text
xocode schedule list [--project <id-or-path> | --thread <id>]
xocode schedule show <id>
xocode schedule deliveries <id> [--limit <n>]
xocode schedule create --prompt <text> [--title <title>] [--project <id-or-path> | --thread <id>]
                       (--schedule <duration-or-time-or-webhook-or-json> | --at <HH:MM> [--timezone <zone>] [--weekdays <0-6,...>])
                       [--fresh-session] [--enabled=false] [--bind=false] [--gate-script <cmd>]
                       [--webhook-methods <GET,POST,PUT,PATCH>] [--webhook-secret <secret>] [--webhook-hmac-header <name>]
                       [--webhook-rate-limit <n>] [--webhook-rate-window <sec>] [--webhook-dedupe-window <sec>] [--webhook-prompt-template <tmpl>]
xocode schedule edit <id> [--prompt <text>] [--title <title>] [--schedule <value> | --at <HH:MM> [--timezone <zone>] [--weekdays <0-6,...>]]
                          [--thread <id> | --bind=false] [--fresh-session=false] [--enabled=false] [--gate-script <cmd>]
                          [--webhook-* flags as on create]
xocode schedule enable|disable|run|delete <id>
```

See [Schedules](./schedules.md).

## Pull requests, checks and issues

Use `--project <id-or-path>` or `--thread <id>` to select the workspace. The default is the registered project for the current directory.

```text
xocode pr search [query] [--state <state>] [--limit <n>] [--cursor <n>]
xocode pr show <pr> [--include body,comments,threads,diff] [--limit <n>] [--cursor <n>]
xocode pr diff <pr>
xocode pr checkout <number-or-url> [--branch <branch>] [--title <title>] [--force-sync]
xocode pr create (--title <title> [--body <text>] | --generate) [--head <branch>] [--base <branch>] [--draft] [--label <name>]
xocode pr update <pr> [--title <title>] [--body <text>] [--base <branch>] [--ready] [--state <state>] [--label <name>] [--remove-label <name>] [--reviewer <user>]
xocode pr comment <pr> --body <text> [--review-thread <id>]
xocode pr resolve|unresolve <pr> --review-thread <id>
xocode pr review <pr> --verdict <approve|request_changes|comment> [--body <text>] [--head-sha <sha>] [--comment <json>]...
xocode pr merge|merge-stack <pr> --head-sha <sha> [--method <method>] [--auto]
xocode pr rebase-stack <pr> --head-sha <sha>
xocode pr linked --thread <id>
xocode pr link|unlink|unwatch <pr> --thread <id>
xocode pr watch <pr> --thread <id> [--until checks|merged]
xocode pr generate|guide <pr>
xocode pr checks list <pr> [--limit <n>] [--cursor <n>]
xocode pr checks logs <pr> [--check <name>] [--tail <lines>]
xocode pr checks rerun <pr> [--check <name>]
xocode issue search [query] [--state <state>] [--tracker <name>] [--scope <key>] [--limit <n>] [--cursor <n>]
xocode issue show <issue> [--tracker <name>] [--scope <key>]
xocode issue create --title <title> [--body <text>] [--label <name>] [--assignee <user>] [--tracker <name>] [--scope <key>]
xocode issue edit <issue> [--title <title>] [--body <text>] [--label <name>] [--assignee <user>] [--tracker <name>] [--scope <key>]  (alias: update)
xocode issue comment <issue> --body <text> [--internal] [--tracker <name>] [--scope <key>]
xocode issue transition <issue> --state <state> [--tracker <name>] [--scope <key>]
xocode issue linked --thread <id>
xocode issue link <issue> --thread <id> [--tracker <name>] [--scope <key>]
xocode issue unlink <issue> --thread <id>
xocode git run [commit|commit_push|commit_push_pr] [--branch <branch>] [--auto-branch] [-m <message>] [--base <base>] [--title <title>] [--body <body>] [--draft] [--label <name>] [--allow-push-hooks] [--allow-base-push]
xocode git commit-message [--staged] [--project <id-or-path> | --thread <id>]       (aliases: commit-msg, commit)
xocode git branch-name [description] [--project <id-or-path> | --thread <id>]       (alias: branch)
xocode git pr-copy [--base <branch>] [--head <ref>] [--project <id-or-path> | --thread <id>]
```

`xocode pr merge-stack` merges a stack of pull requests from the bottom up, and `xocode pr rebase-stack` rebases the remote stack branches from the bottom up. Like `pr merge`, both require the reviewed `--head-sha`.

By default, `xocode git run` stages all changes, commits them, pushes the branch, and opens a pull request. Choose `commit` or `commit_push` to stop earlier. Review local push hooks before retrying with `--allow-push-hooks`.

Use `xocode pr checkout` to open a pull request in a dedicated thread worktree. Run the command again to fast-forward a clean checkout or sync after a remote force-push, and pass `--force-sync` to reset a clean worktree that has local commits. Both actions are available in the TUI under `/prs`.

See [Pull requests, checks and issues](./source-control.md).

## Workflows

```text
xocode workflow store list [--prefix <prefix>]
xocode workflow store get|delete <key>
xocode workflow store set <key> <json-value>
xocode workflow webhooks [list] [--project <id|path>] [--reveal]  (alias: hooks)
xocode workflow webhooks reveal <workflow> <webhook> [--project <id|path>]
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

## MCP servers and tool approvals

```text
xocode mcp add <name> [--transport <stdio|http>] [--command <cmd>] [--arg <arg>]... [--url <url>]
                      [--project <id-or-path>] [--env K=V]... [--env-secret K=V]... [--env-secret-ref K=REF]...
                      [--header K=V]... [--header-secret K=V]... [--header-secret-ref K=REF]... [--header-prefix K=PREFIX]...
                      [--oauth] [--oauth-client-id <id>] [--oauth-client-secret <secret> | --oauth-client-secret-ref <ref>]
                      [--disabled] [-- <command-args>...]
xocode mcp import [--from <claude|codex|all>] [--project <id-or-path>] [--dry-run]
xocode mcp list [--project <id-or-path> | --thread <id>]
xocode mcp get <name> [--project <id-or-path> | --thread <id>]
xocode mcp remove <name> [--project <id-or-path> | --thread <id>]           (alias: rm)
xocode mcp enable|disable <name> [--project <id-or-path> | --thread <id>]
xocode mcp test <name> [--project <id-or-path> | --thread <id>] [--timeout <duration>]
xocode mcp auth login <name> [--project <id-or-path> | --thread <id>] [--scope <scope>]... [--redirect-url <url>]
                             [--no-browser] [--code <code>] [--flow <id>] [--state <state>] [--timeout <duration>]
xocode mcp auth logout|status <name> [--project <id-or-path> | --thread <id>]
xocode mcp url
xocode mcp token create [--scope <read-only|workspace-write|full-access>] [--label <text>] [--days <n>]
xocode mcp token list [--all]
xocode mcp token revoke <token-id>
xocode mcp approval list [--project <id-or-path>] [--provider <id>]         (alias: approvals)
xocode mcp approval revoke <tool-name> --provider <id> [--project <id-or-path>]
xocode mcp approval reset [--project <id-or-path>] [--provider <id>]
```

`xocode mcp import` copies MCP servers you already set up in Claude Code and Codex. It reads `.claude.json` from `$CLAUDE_CONFIG_DIR`, your home directory and any configured Claude `config_dir`, and `config.toml` from `$CODEX_HOME` or `~/.codex`, on the machine where you run the command. With `--project`, the servers are added to that project only, and Claude servers come from the project's `.mcp.json` instead of your user configuration. Use `--dry-run` to preview the result.

Environment variable and header values are saved in the xocode secret store, never as plain text in `config.toml`. Names that already exist are left unchanged. A server is also skipped, with the reason shown, when it relies on `${VAR}` expansion, host environment variables or a working directory, or when its command, arguments or URL appear to contain a credential. Add those by hand with `xocode mcp add`.

## Providers, usage, configuration, and diagnostics

```text
xocode provider list
xocode provider status
xocode provider models [provider-id] [--live=false] [-q]
xocode provider add <id> --driver <claude|codex|pi|acp> [--command <cmd>] [--arg <arg> ...] [--display-name <name>]
                                                       [--default-model <model>] [--model <id> ...] [--workdir <dir>]
                                                       [--config-dir <dir>] [--shadow-home <dir>] [--auth-method <id>]
                                                       [--env K=V ...] [--secret-env K=V|K=op://... ...]
xocode provider add-acp <id> --command <cmd> [--arg <arg> ...] [--display-name <name>]
                                             [--default-model <model>] [--model <id> ...]
                                             [--agent-env K=V ...] [--workdir <dir>]
xocode provider registry
xocode provider install <agent-id> [-q]
xocode provider updates
xocode provider upgrade [agent-id] [--all] [-q]
xocode provider login <id> [--method <id>] [--save-method=false]
xocode provider logout <id>
xocode provider remove <id>                  (aliases: rm, delete)
xocode provider enable <id>
xocode provider disable <id>
xocode usage limits [--provider <id>]
xocode usage tokens [--window <24h|7d|30d|90d>] [--project <id-or-path>] [--provider <id>]
xocode usage cost [--window <24h|7d|30d|90d>] [--project <id-or-path>] [--provider <id>]
xocode config show
xocode config get <key>
xocode config init [--force]
xocode config set <key> <value>
xocode policy status
xocode policy validate <path>
xocode doctor [--fix]
xocode doctor compact [--temp-dir <path>]
xocode doctor signal --pid <pid> --start-time-ms <ms> [--signal <SIGTERM|SIGKILL>]
xocode triage [--agent <cli>] [--bundle-only]
xocode completion <bash|zsh|fish|powershell>
xocode version
```

`xocode completion` generates shell completion scripts with dynamic completions for thread IDs, projects, providers, models, configuration keys, linked environments, and mode flags. See [Providers and ACP](./providers.md), [Configuration](./configuration.md), [Install and setup](./install.md#shell-completion), and [Local server and diagnostics](./server.md).
