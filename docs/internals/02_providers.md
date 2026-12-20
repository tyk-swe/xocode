# Providers

Provider-specific protocols and quirks stay behind the `ProviderAdapter` contract in [`internal/provider/adapter.go`](../../internal/provider/adapter.go). Orchestration and clients read capability structs from [`internal/domain/capabilities.go`](../../internal/domain/capabilities.go) rather than branching on provider names.

## Honest capability reporting

Never fake unsupported permission modes or rollback semantics. If a provider cannot roll back its conversation, the adapter reports that capability as unsupported so coordinated rollback refuses before touching workspace files. If a provider cannot enforce a runtime mode natively, the adapter either reports only the modes it actually supports or enforces them transparently at the client boundary (such as generic ACP answering `session/request_permission`).

## Live model discovery and fallback catalogs

Built-in providers query installed CLIs for live model catalogs and option descriptors, then merge results with curated fallback catalogs and user-configured models via [`internal/provider/catalog.go`](../../internal/provider/catalog.go). Fallback entries enrich missing metadata (context window, aliases, descriptions, legacy flags) without replacing live-discovered defaults.

## Steering: live vs interrupt-and-restart

`TurnCapabilities.CanSteer()` distinguishes providers that support live in-turn steering from providers that steer by interrupting and restarting the turn within the same run. When steering by restart, the worker stops the running turn (terminating the provider process if it does not stop within the timeout) and starts it again with the steering message.

## Cross-driver handoffs

Switching providers or recovering from a lost native conversation uses [`internal/handoff/handoff.go`](../../internal/handoff/handoff.go) to build a bounded portable context handoff rather than assuming another driver can read a foreign session ID. The handoff waits for the next regular prompt so slash commands are sent alone.

## Local discovery and registry installs

Local coding agents on `PATH` are discovered passively without mutating `config.toml` ([`internal/config/local_providers.go`](../../internal/config/local_providers.go)). Explicit entries in `config.toml`, including disabled entries, always take precedence over discovered presets so users can opt out cleanly. Registry installs live in [`internal/acpregistry`](../../internal/acpregistry) and unpack native builds under `agents/<agent-id>/<version>` inside the xocode home directory.
