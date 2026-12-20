# Architecture

xocode ships a local background server, Go CLI, and Bubble Tea TUI in one binary. Only the server opens the SQLite database and owns Orchestrator V2. Closing a client must leave accepted work running.

## Ownership boundaries

- **Entrypoint (`cmd/xocode`)**: Thin binary entrypoint that handles signals and passes the TUI starter into the CLI. Do not place business logic here.
- **Server, RPC, and Client (`internal/server`, `internal/rpc`, `internal/client`)**: Own server lifetime, typed local RPC contracts, and client discovery/connections. Agent MCP traffic stays on a separate loopback listener with separate credentials from the user RPC API.
- **Domain (`internal/domain`)**: Core IDs, entities, commands, events, projections, workflow types, and provider capabilities. Performs zero I/O and imports only the Go standard library and `github.com/google/uuid`.
- **Orchestrator (`internal/orchestrator`)**: Pure command decision policy, event sink, per-thread ordered effect worker, and startup crash recovery.
- **Store (`internal/store`)**: Pure-Go SQLite WAL storage (`modernc.org/sqlite`, zero CGO). Schema migrations in [`internal/store/migrations.go`](../../internal/store/migrations.go) are forward-only and sequential.
- **Composition root (`internal/app`)**: The single package that wires store, orchestrator, providers, checkpoints, workflows, config, attachments, and MCP server together and implements the backend that `internal/tui` renders. `internal/cli` and `internal/tui` connect through `internal/client` and avoid importing each other directly.

## Durable intent and side effects

Orchestration state transitions are decided by pure `Decide*` methods in [`internal/orchestrator/policy.go`](../../internal/orchestrator/policy.go). Command decisions perform zero I/O, run under per-thread locks, honor idempotent command receipts, and return `(events, projections, outboxEffects)` deterministically.

[`internal/orchestrator/sink.go`](../../internal/orchestrator/sink.go) persists domain events, materialized projections, command receipts, and outbox effects together in a single atomic SQLite transaction via [`internal/store`](../../internal/store/store.go). A command acknowledgement therefore means intent committed, not that provider, checkpoint, or follow-up work finished. Never perform external I/O inside command decisions or inside a database transaction.

[`internal/orchestrator/worker.go`](../../internal/orchestrator/worker.go) executes outbox effects strictly in FIFO order per thread after commit and feeds outcomes back as commands.

## Startup crash recovery

[`internal/orchestrator/recovery.go`](../../internal/orchestrator/recovery.go) runs only when no other xocode process holds the home directory lock. On startup it:

- Retires process-bound outbox effects tied to dead provider child processes rather than blindly re-sending prompts.
- Requeues only replay-safe effects (such as checkpoint capture, cleanup, and interrupted rollback completion).
- Settles interrupted runs and runtime requests honestly.

## Turn completion and settlement

Turn completion and follow-up settlement work (checkpoints, diffs, PR sync) are separate milestones. Thread settlement is server-owned, and clients render persisted settlement state rather than deriving it from local clocks or PR caches.

## Trust boundaries

The user RPC listener authenticates clients with the token written to `run/server.json`. The MCP server in [`internal/mcpserver`](../../internal/mcpserver) issues per-session tokens tied to one thread and expires them when the session ends.

Tools that act outside the agent's sandbox without an approval prompt require Full access outside Plan mode. Scheduled runs, delegated child threads, and cross-thread agent actions enforce permission ceilings against the current thread state both when queued and when started, so raising a thread's permissions later cannot escalate previously queued work.

See the [glossary](./00_glossary.md) for shared terms and the [development runbook](../operations/00_development.md) for setup and checks.
