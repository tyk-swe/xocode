# Local server and diagnostics

Opening the TUI or using a command that needs the runtime automatically starts a background server for your xocode home. Multiple terminals can use the same home at once. Each home needs its own database.

After an upgrade, a large database can take several minutes to migrate. Local clients wait up to ten minutes for the same server. If `xocode server status` shows `Server starting or stopping`, give it time to finish. You can press `Ctrl+C` to stop waiting and reconnect later. `xocode server stop` and `xocode server restart` return an error until startup or shutdown has finished.

The server owns provider sessions, approvals, checkpoints, workflows, schedules, and PR watches. Closing the last terminal leaves it running.

## Waiting and detaching

`thread start` and `thread send` wait for the reply by default. They report pending approvals and questions on stderr, including how to answer from another terminal. A failed, interrupted, or held run returns an error.

Use `--wait=false` to return as soon as the server accepts the message. In a waiting CLI command, `Ctrl+C` detaches. Use `thread stop` or `workflow cancel` to stop work. The TUI keeps its own interrupt shortcut. Use `/quit` to leave the TUI while work continues.

## Managing the server

```bash
xocode server status
xocode server start
xocode server logs
xocode server stop
xocode server restart
xocode serve
```

- `server status` and `server logs` do not start a server.
- `serve` runs the server in the foreground and accepts `--host` (`127.0.0.1`, `lan`, `tailscale`, or an explicit IP/hostname), `--port`, `--tls-cert`, `--tls-key`, `--allow-origin`, `--tailscale-serve`, and `--tailscale-serve-port`.
- Automatic startup loads `~/.xocode/service.env` if present, then uses the launching shell's environment. After changing provider configuration or `service.env`, let active work finish and run `xocode server restart` or `xocode service restart`.
- Stop and restart affect every client of that home.

## OS background service

Install xocode as a user-level background service on Linux (systemd user unit), macOS (launchd LaunchAgent), or Windows (Task Scheduler):

```bash
xocode service install [--host 127.0.0.1|lan|tailscale] [--port 7420] [--tailscale-serve] [--tailscale-serve-port 443]
xocode service status
xocode service restart
xocode service protect
xocode service uninstall
```

`service install` writes a persistent `~/.xocode/service.env` file for API keys and `PATH` overrides, loaded automatically at server startup. `service protect` configures OOM protection (such as `OOMScoreAdjust=-500` on systemd) so the OS avoids killing the server under memory pressure.

While runs or pull request watches are active, the server inhibits OS idle sleep (`systemd-inhibit` on Linux, `caffeinate -i` on macOS). Disable keep-awake with `xocode config set diagnostics.keep_awake false`.

## Remote access, pairing, and linked environments

By default, the server listens on `127.0.0.1` with authenticated HTTP. Non-loopback listeners (`--host lan`, `--host tailscale`, or an explicit non-loopback IP) require TLS and scoped bearer authentication, and reject requests without valid credentials. When an origin allowlist is set, remote requests must also include an allowed `Origin` header. When no certificate is provided, the server generates a self-signed TLS certificate (or fetches a Tailscale certificate) and advertises its SHA-256 fingerprint.

Pass `--tailscale-serve` (and optionally `--tailscale-serve-port`, default `443`) to keep the xocode HTTP listener on `127.0.0.1` while managing a Tailscale Serve HTTPS proxy automatically. xocode verifies Tailscale readiness and HTTPS capability before publishing, refuses to overwrite live routes owned by other local apps, probes the published HTTPS URL for reachability and daemon identity, repairs dropped routes every 30 seconds, and removes only its own route on shutdown.

Create a scoped pairing token on the host server and link it from another machine:

```bash
# On the host machine
xocode pair --scope operate --label laptop
xocode pair list
xocode pair revoke <token-id>

# On the client machine
xocode environment link workstation --url https://host:7420 --token <token> --fingerprint <sha256>
xocode environment link devbox --ssh devbox
xocode environment list
xocode --env workstation thread list
xocode --env workstation
xocode environment unlink workstation
```

With `--ssh <target>` (a host or an alias from `~/.ssh/config`), no pairing token is needed. xocode connects over SSH, installs a matching xocode release on the remote machine if needed (checking its SHA-256), starts its server, and reaches it through an SSH tunnel. Use `--remote-home` for a different remote home and `--binary-url` to download the release from another location. A client that is not a published release has no matching download, so pass `--binary-url` pointing at your own archive and `checksums.txt` for it.

Supported scopes are `read-only` (inspect state and subscribe to live events), `operate` (run threads, workflows, and handoffs), and `full-access` (manage credentials, configuration, maintenance, and server shutdown).

Server and service management, local configuration, provider installation, and environment linking are local commands. They reject `--env` to prevent changes on the wrong machine.

## Security and authentication

Keep the home directory private. Its `run/server.json` contains the local server's access token, and `config.toml` stores hashed pairing tokens and linked peer credentials. Agent MCP sessions use a separate listener and separate credentials.

The first start after an upgrade migrates the database. Close older xocode processes before upgrading and use matching client and server versions.

## Startup crash recovery

On startup, process-bound outbox effects tied to dead provider child processes are retired rather than blindly re-sending prompts, while replay-safe effects (such as checkpoint capture and cleanup) are requeued and interrupted runs and requests are cleanly settled. Recovery only runs when no other xocode process is using the home.

The server also removes temporary files that an interrupted save left behind in the home, such as half-written copies of `config.toml`, `run/server.json`, drafts, prompt history, terminal logs, and MCP OAuth tokens. Only files at least an hour old are removed, so a save in progress from another process is never touched.

## Diagnostics, pruning, and tracing

The server keeps stored tool output by default. To prune settled outbox rows and oversized tool output on a schedule, set `diagnostics.prune_interval_hours` to a positive number and restart the server. The server also monitors host CPU load, memory, and disk usage. High resource pressure emits live server notices and appears in `xocode doctor`.

Run `xocode doctor` to inspect Git availability, configured providers, SQLite integrity, state counts, host resource health, background prune status, and orphan hidden Git checkpoint refs. Pass `--fix` to reclaim free database pages in small batches and prune stale outbox rows, orphan checkpoint refs and attachments, and stale worktrees. A database created before incremental vacuum was available needs a one-time `xocode doctor compact` with the server stopped. `xocode doctor signal --pid <pid> --start-time-ms <ms>` stops a stuck process that `xocode doctor` lists under the server, using the start time it printed so a reused PID is never signaled.

Inspect run and tool latency summaries or export OpenTelemetry spans over OTLP HTTP:

```bash
xocode trace summary
xocode trace summary --export --otlp-endpoint http://127.0.0.1:4318
```
