# Testing

Keep tests fast, deterministic, and isolated so packages run safely in parallel under `go test -race -count=1 ./...`.

## Test harnesses and isolation

- Isolate filesystem and Git state inside `t.TempDir()`. Never touch `~/.xocode` or the user's real Git state.
- Use `internal/provider/mock` and the end-to-end orchestrator harness in [`internal/testkit`](../../internal/testkit) for cross-cutting journeys across commands, projections, outbox effects, checkpoints, and crash recovery.
- Put each test in the cheapest package that can catch the failure.

## What to assert

- Assert observable behavior and invariants, not internal structure or implementation details. A test should fail when behavior breaks by accident, not only when someone deliberately edits the same lines.
- Never pin facts the project does not own (such as a vendor price, third-party field, upstream default, or today's date) as literals without citing their source and date next to the assertion. Assert invariants our code guarantees instead.
- For bug fixes, add a focused regression test in the existing mapped test file for that package rather than creating a new test file. Create a new test file only for a new feature without a mapped test yet.

## Race safety and cross-platform builds

All tests must pass with `-race` and `-count=1`. CI also cross-compiles `darwin/arm64` and `windows/amd64` (see [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml)), so keep platform-specific process handling isolated behind build-tagged files.
