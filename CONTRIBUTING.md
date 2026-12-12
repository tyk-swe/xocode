# Contributing

Install Go 1.26 or newer and ensure `git` is available on your `PATH`. Normal
builds use pure-Go SQLite (`modernc.org/sqlite`) with zero CGO dependencies.
Running the race detector (`go test -race -count=1 ./...`) requires a C compiler on the
host toolchain. Run commands from the repository root.

| Command | Purpose |
| --- | --- |
| `go build -o xocode ./cmd/xocode` | Build the local `xocode` binary |
| `go install ./cmd/xocode` | Install `xocode` into `$(go env GOPATH)/bin` |
| `gofmt -l cmd internal` | Check Go formatting without modifying files |
| `go vet ./...` | Run Go static checks across all packages |
| `go test -race -count=1 ./...` | Run the full test suite with the race detector and no cache |
| `go mod tidy` | Reconcile `go.mod` and `go.sum` after dependency changes |
| `./xocode doctor` | Inspect local environment, git availability, state DB, and configured providers |

## Local development

xocode stores its configuration (`config.toml`), durable SQLite WAL state
(`state.db`), and global workflow definitions under `~/.xocode` by default.
Override the state directory during development with `--home /tmp/xocode-dev`
or `XOCODE_HOME=/tmp/xocode-dev` so experiments never touch your personal state.

```sh
go build -o xocode ./cmd/xocode
./xocode --home /tmp/xocode-dev doctor
./xocode --home /tmp/xocode-dev .
```

SQLite schema migrations live in `internal/store/migrations.go`. Applied
migrations are immutable and new migrations are forward-only and sequential.
During 0.x, xocode makes no compatibility or upgrade promises for local
database or configuration formats, so breaking schema changes during
development may require starting with a fresh `--home` directory.

## Tests and changes

Keep package boundaries clean and place feature logic next to its owning
package. The repository is organized around a local Orchestrator V2 server.

- `cmd/xocode`: thin CLI/TUI binary entrypoint and signal handling.
- `internal/domain`: core IDs, entities, commands, events, projections, and provider capability contracts (zero I/O).
- `internal/orchestrator`: pure V2 command decision policy, event sink, per-thread ordered `EffectWorker`, and crash recovery.
- `internal/store`: pure-Go SQLite WAL persistence committing events, projections, command receipts, and outbox effects atomically.
- `internal/checkpoint`: hidden-ref Git checkpoints (`refs/xocode/checkpoints/...`), unified diffs, coordinated rollbacks, and Git worktrees.
- `internal/handoff`: fork and provider-switch strategy resolution and bounded portable context handoffs.
- `internal/provider`: `ProviderAdapter` contract, registry, passive probes, and drivers (`claude`, `codex`, `acp`, `mock`).
- `internal/workflow`: YAML workflow loader, template interpolation, durable step runner, and human ask gates.
- `internal/config`: `config.toml` loader and atomic writer.
- `internal/server`, `internal/client` and `internal/rpc` handle the local server, client connections and typed RPC contracts.
- `internal/app`: server runtime wiring, TUI backend, workflow agent runner, and `doctor` diagnostics.
- `internal/cli` and `internal/tui`: Cobra CLI commands and Bubble Tea interactive TUI.
- `internal/attachment`: private copies of files and images attached to prompts.
- `internal/mcpserver`: loopback MCP server and stdio bridge that give provider sessions the delegation tools.
- `internal/proc`: process-group handling shared by the Git and shell commands xocode runs.
- `internal/testkit`: deterministic end-to-end orchestrator test harness using the mock provider.

Run `gofmt -l cmd internal`, `go vet ./...`, and `go test -race -count=1 ./...`
before submitting a pull request. Place unit tests beside their package as
`*_test.go` and cross-cutting orchestrator journeys in `internal/testkit`.
Tests must isolate their filesystem and Git state with `t.TempDir()`, run
cleanly under `-race`, and assert observable behavior rather than internal
structure. Every bug fix should include a focused regression test in the
existing mapped test file.

Use conventional commit subjects (for example `feat: ...`, `fix: ...`,
`refactor: ...`) and name agent-created branches `tyk-{name}` without `/` in
the branch name. Follow the [PR template](.github/PULL_REQUEST_TEMPLATE.md) and
describe the problem, the resulting behavior, and the direct CLI or TUI
validation performed.

## Licensing and contributor agreement

All contributions to xocode are accepted under the
[Contributor License Agreement](CLA.md). You retain copyright ownership of your
contributions and grant xocode Maintainers (`tyk-swe`) a perpetual, irrevocable
copyright and patent license that includes the right to sublicense and
relicense contributions under alternative open-source, source-available, or
commercial licenses.

Before opening a pull request, read [CLA.md](CLA.md) and confirm acceptance in
the [PR template](.github/PULL_REQUEST_TEMPLATE.md). If you contribute as part
of your employment or on behalf of an organization, make sure you have
authority to grant those rights. Do not include third-party code or data unless
its license is explicitly documented and compatible with the dependency policy
below. See [LICENSING.md](LICENSING.md) for the full scope of `AGPL-3.0-only`
and [NOTICE](NOTICE) for third-party attribution, including the MIT notice for
T3 Code (`Copyright (c) 2026 T3 Tools Inc.`).

## Dependency policy

Use current stable Go dependencies and update them with `go get` followed by
`go mod tidy`, committing both `go.mod` and `go.sum`. Third-party Go
dependencies compiled into the binary must use permissive or weak file-level
copyleft licenses (`Apache-2.0`, `BSD-2-Clause`, `BSD-3-Clause`, `ISC`, `MIT`,
`MPL-2.0`, `Unicode-DFS-2016`, `Unicode-3.0`). Third-party strong-copyleft
dependencies (such as AGPL, GPL, or LGPL) are disallowed so the repository
remains eligible for future relicensing and commercial licensing.

## Security and community

Report suspected vulnerabilities privately under the
[security policy](SECURITY.md) rather than opening a public issue or pull
request. Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).
