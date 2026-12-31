# Providers and ACP

xocode drives coding-agent CLIs through capability-driven adapters. It never fakes unsupported permission modes or rollback semantics, and it falls back to bounded portable context handoffs when switching across drivers.

## Built-in providers

- **Claude Code** (`claude`): bidirectional NDJSON `stream-json` over stdio.
- **Codex** (`codex`): `codex app-server` JSON-RPC 2.0 over stdio.

Both built-in providers support live model discovery (`xocode provider models` and background discovery in the TUI) with curated fallback catalogs, reasoning effort descriptors, fast mode / service tier options, and custom configured models. Pass `--live=false` to inspect the fallback catalog without querying provider CLIs.

If the TUI reports a missing agent or a required sign-in, use `/models` to pick another agent, `/connect` to install one, or `/login` to sign in. Sending the draft checks the selected agent again. If setup is still required, the prompt remains available for correction without creating a failed thread.

## Local coding agents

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
| `pi` | `pi` |

Discovery checks for executables without installing anything or writing to `config.toml`. A saved provider with the same ID or an ACP command pointing to the same executable takes precedence, even when disabled. Removing a custom entry can reveal the local provider again. Use `xocode provider disable opencode` to opt out or `xocode config set defaults.provider opencode` to make it your default.

`xocode config show` uses the running server's settings. When the server is stopped, it previews the settings and providers for your current shell. After installing a CLI or changing provider settings, let active work finish and run `xocode server restart` from the shell with the right `PATH`.

## ACP registry installs

`xocode provider registry` lists the agents in the [ACP registry](https://agentclientprotocol.com/get-started/registry) and whether each one installs as a native build, through `npx`, or through `uvx`.

`xocode provider install claude`, `codex`, or `pi` installs that vendor CLI with `npm install -g` and configures it, and `xocode provider upgrade` upgrades it with Homebrew when Homebrew installed it. Any other ID adds a registry agent as an ACP provider named after its registry ID:

- A native build is downloaded over HTTPS, checked against the SHA-256 the registry lists when it lists one, and unpacked into `agents/<agent-id>/<version>` in the xocode home, which checkpoints and rollbacks leave alone.
- An npm or PyPI agent runs through `npx` or `uvx`, which must be on `PATH` and downloads the pinned version the first time the agent starts.
- Running `provider install` again moves the provider to the version the registry lists now and keeps the display name, models, default model, workdir, and environment values you set.

An agent installed from the registry is not on your `PATH`, so run sign-in commands through the `command` path that `provider install` saved in `config.toml`. Most agents need you to sign in with their own CLI before they can start a session.

An agent that needs the client to sign it in takes `auth_method`, the ID of one of the sign-in methods it lists, which xocode sends right after the handshake. If the agent does not list that ID, the session fails with the IDs it does list.

## Custom ACP commands

Check an agent with `xocode provider status` and `xocode provider models <id>`, which prints `source=live` when it reached the agent. Add a custom strict ACP-compliant agent with `xocode provider add-acp`:

```bash
xocode provider add-acp my-acp-agent \
  --command my-acp-cli \
  --arg --stdio \
  --display-name "My ACP Agent" \
  --default-model default \
  --model custom-model-1 \
  --agent-env MY_AGENT_LOG=warn \
  --workdir /path/to/agent/dir
```

A provider `command` must be a command name found on `PATH` or an absolute path. Relative paths are never resolved against the project directory. `xocode provider add-acp` and `xocode config set providers.<id>.command` turn a relative command into an absolute path from the directory you run them in.

## Agent notes and permissions

The generic `acp` driver leaves the agent in whatever mode it starts in (switchable through its mode model option) and answers `session/request_permission` requests according to the thread's permission mode: Supervised prompts in the UI, Auto-accept edits approves workspace file changes and asks for the rest, and Auto and Full access approve automatically while reads and searches never wait. The `cursor`, `fx`, `antigravity`, and `kiro` drivers know their agent's modes and offer only those, put the agent in the mode that matches the thread before its first turn, and hide the setting that controls it from the model options.

ACP has no conversation rollback, so xocode refuses to roll back threads on these agents, though it still captures their checkpoints and diffs.

- **OpenCode**: Installs with `xocode provider install opencode` and lists its models and its build and plan modes without signing in. Models from providers you set up in OpenCode need its own login.
- **Pi**: Discovered automatically when `pi` is on `PATH` and driven directly over Pi's native RPC protocol (no `pi-acp` bridge is required). You can also register custom Pi instances with `xocode provider add <id> --driver pi`. Native Pi supports all four permission modes (Supervised, Auto-accept edits, Auto, and Full access), Plan mode, command and file approval prompts, xocode's MCP delegation tools, conversation rollback, and thread forking. Sign in interactively with `xocode provider login pi` or TUI `/login`, which opens `pi` so you can authenticate and then refreshes Pi's status and models when you exit. To sign out or switch accounts, run `xocode provider logout pi` (or logout in `/login`) for instructions on signing out inside `pi` or updating `secret_env` values in `config.toml`.
- **Muse Code**: Installs with `xocode provider install muse-code`, which also sets `MUSE_EXPERIMENTAL_ACP = "on"`. Sign in with `muse login` first, or it refuses to start a session.
- **Kiro**: Installs with `xocode provider install kiro`. Sign in with `kiro-cli login` first, or it refuses to start a session. Supervised turns Kiro's Autopilot off, so every write and command asks for your approval, and Kiro can also ask you to review a turn's file changes before it ends. Kiro does not ask again for actions you have told it to always allow in that workspace. Full access turns Autopilot on and approves any request Kiro still sends. Auto and Auto-accept edits are not offered. Titles, commit messages, and other generated text also run with Autopilot off, so Kiro cannot use tools while writing them. Autopilot needs Kiro's v3 agent engine, which is the default. xocode refuses to send a prompt to a Kiro that runs v2 or otherwise does not offer the setting.
- **Cursor**: Installs with `xocode provider install cursor`. Sign in with its `login` subcommand, then run `xocode config set providers.cursor.auth_method cursor_login` so xocode asks Cursor to use that login.
- **Google Antigravity**: Installs with `xocode provider install antigravity-acp`, which saves it with the `antigravity` driver. Supervised uses the default mode, Auto-accept edits selects `accept-edits`, and Full access starts `agy acp` with `--dangerously-skip-permissions`. To use a Gemini API key, set `auth_method = "gemini-api-key"` and put `GEMINI_API_KEY` in the provider's `env`.
- **fx**: Not in the ACP registry. Install it with the script at <https://fx.sh/setup.sh> and xocode will use the `fx` driver. Supervised runs its `ask` mode, Auto its `auto` mode (where fx's automatic safety review checks each action), and Full access its `full-access` mode. xocode passes the mode with `--permission-mode` when it starts fx, so a thread's mode does not become the default fx saves for its own sessions.
