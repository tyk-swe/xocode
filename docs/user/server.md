# Local server and diagnostics

Opening the TUI or using a command that needs the runtime automatically starts a background server for your xocode home. Multiple terminals can use the same home at once. Each home needs its own database.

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
- `serve` runs the server in the foreground.
- Automatic startup uses the launching shell's environment, including its `PATH`. After changing provider configuration or environment variables, let active work finish and run `xocode server restart` from the desired shell.
- Stop and restart affect every client of that home.
- There is no login or boot service installation.

## Security and authentication

Clients use authenticated HTTP on loopback. Keep the home directory private. Its `run/server.json` contains the current server's access token, and anyone with that token can control the server. Agent MCP sessions use a separate listener and separate credentials.

The first start upgrades the database and retires the old terminal relay. Close older xocode processes before upgrading and use matching client and server versions.

## Startup crash recovery

On startup, process-bound outbox effects tied to dead provider child processes are retired rather than blindly re-sending prompts, while replay-safe effects (such as checkpoint capture and cleanup) are requeued and interrupted runs and requests are cleanly settled. Recovery only runs when no other xocode process is using the home.

## Diagnostics

Run `xocode doctor` to inspect Git availability, configured providers, SQLite integrity, state counts, and orphan hidden Git checkpoint refs. Pass `--fix` to run SQLite `VACUUM` and prune stale outbox rows, orphan checkpoint refs, and stale worktrees.
