# Development

## Prerequisites

Install **Go 1.26+** and ensure `git` is available on your `PATH`. Normal builds use pure-Go SQLite (`modernc.org/sqlite`) with zero CGO dependencies. Running the race detector (`go test -race -count=1 ./...`) requires a C compiler on the host toolchain.

## Verification commands

Run all commands from the repository root:

| Command | Purpose |
| --- | --- |
| `gofmt -l cmd internal` | Check Go formatting without modifying files |
| `go vet ./...` | Run Go static analysis across all packages |
| `go test -race -count=1 ./...` | Run the full test suite with the race detector and no cache |
| `go build -o xocode ./cmd/xocode` | Build the local `xocode` binary |
| `GOOS=darwin GOARCH=arm64 go build ./...` | Cross-compile check for macOS arm64 |
| `GOOS=windows GOARCH=amd64 go build ./...` | Cross-compile check for Windows amd64 |
| `go mod tidy` | Reconcile `go.mod` and `go.sum` after dependency changes |

These match the required CI checks in [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml).

## Local dev instance

Always isolate development state from your personal `~/.xocode` directory using `--home` or `XOCODE_HOME`:

```bash
go build -o xocode ./cmd/xocode
./xocode --home /tmp/xocode-dev doctor
./xocode --home /tmp/xocode-dev .
```

To run the server in the foreground and watch logs directly, use `./xocode --home /tmp/xocode-dev serve`. For a background server, inspect its log with `./xocode --home /tmp/xocode-dev server logs`.

## SQLite schema migrations

Schema migrations live in [`internal/store/migrations.go`](../../internal/store/migrations.go). Applied migrations are immutable, and new migrations are forward-only and sequential. During 0.x, breaking schema changes during development may require starting with a fresh `--home` directory.
