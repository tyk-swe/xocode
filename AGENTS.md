This project is created and maintained by xodud (@tyk-swe on GitHub, @xodudrkd on Twitter/X, xodud on Discord)

Do not write comments unless they are any of:

- absolutely necessary to explain some very complex business logic (in which case, keep it concise and clear)
- used as an input for tools to read and act on. For example:
  - entries in `.git-blame-ignore-revs` saying which commit is excluded from git blame
  - a lint or type checker suppression with a concise reason when introducing a truly unavoidable violation
- a TODO or FIXME
  - Not great to have those, but if it's unavoidable, make sure to include a strong, concise reason for why it's there or, better yet, link to a GitHub issue for the follow-up work

Explanation: The point of this rule is to keep out AI slop comments. AI writes way too many and way too verbose comments. Code comments are, in a way, a violation of DRY code. You must update logic in two locations to change the code, and "hard to change" is literally the definition of tech debt. We should instead aim to write code that is intuitive and clear, even at a glance, to the reader, being both easy to maintain and high performance

Don't assume that the existing code is correct or the right way of doing things / good coding patterns. In fact, there can be bad coding practices, overly complex code, or code smells. If something doesn't look right, speak up. Feel free to break existing patterns or question weird existing code to make new code high quality, as in:

- correct
- secure
- performant
- readable
- easy to maintain/change
- modern

In descending order of importance

## Build and test commands

Run verification from the repository root with Go 1.27+ and `git` on `PATH`:

- Format check: `gofmt -l cmd internal`
- Static analysis: `go vet ./...`
- Full race-checked test suite: `go test -race -count=1 ./...`
- Build binary: `go build -o xocode ./cmd/xocode`

Keep tests fast, deterministic, and isolated on their own `t.TempDir()` state and mock provider (`internal/provider/mock`) so packages run safely in parallel. When adding new features, add meaningful tests for them. Don't add tests that don't check anything substantial. I'd rather have no signal whether the code is working than tests that don't fail when code is broken. A kept test would fail before the feature was added and succeed only when the feature is fully working

Same thing for bug fixes. The tests should make it so that this specific bug can never happen again without failing tests (i.e., regression). Put a test in the cheapest package that can catch the failure

Never test structure or implementation details of code, only function of it. A test should catch a change that breaks behavior by accident. If the only way it can fail is someone deliberately undoing the change, don't write it

A test must only fail when project code changes. Never pin facts we don't own (a vendor's price, a third party's field, an upstream default, today's date) as literals or as "X must be absent". Assert the invariant our code guarantees instead, e.g. two rows agree, a value is within range, a field is derived from another. If an outside fact is truly load-bearing, cite its source and date next to the assertion so a reader can tell stale from broken

Match the existing test file and naming convention in the directory you touch. For bug fixes, extend the existing mapped test file rather than creating a new one. Only create a new test file for a new feature that has no mapped test yet, following that directory's naming convention. One focused regression test beats many shallow ones

## PRs, commits, and communication

When creating PRs, target the repository's current default branch for both internal and external / OSS contributions. Check it instead of assuming a branch name or relying on cached `origin/HEAD`

When writing a PR body, treat the comments and imperative instructions inside `.github/PULL_REQUEST_TEMPLATE.md`, if present, as rules to follow, not just layout. Agent harnesses may strip HTML comments from copies of that file injected into context, so read that template from disk before writing a PR body to make sure you see every comment rule. A section you have nothing to put in is removed entirely, heading included, never left as an empty title

Same applies for filing bug reports and feature requests, with the repository's templates if present

Never use test commands or the like as "Screenshots / Proof of Fix". Prefer running the affected functionality directly and showing both the command run and the output. The proof of fix should be what the end user would see or do

If you ever write any human-facing text (pull requests, issues, commit messages, discussion posts, github comments, release notes, docs, etc.), always follow these guidelines to sound less AI-y:

- don't use emojis
- don't use "—". Don't use ";" or ":" unless it would be nonsensical not to. Instead, reach for ",", ".", conjunction words, etc. in descending order of preference: vary among them, weighted toward the front of the list, and skip "," where it would cause a comma splice or the sentence is getting long. Overusing any one of them also feels AI-y
- don't use the pattern "It's not X, it's Y", "You're not X, you're Y", etc.
- unless explicitly asked, don't use bulleted or numbered lists unless it would be nonsensical not to. Instead, prefer prose
- don't add a trailing "." at the end of paragraphs (just like this file). That means every paragraph, not just the last one (of the markdown file, PR description, GitHub comment, etc.). Exception is that docs should have trailing "."
- don't use →. Instead, prefer not to use arrows, and if need be, use -> instead
- use plain, simple, everyday engineering language: the common phrase engineers actually say over rare compact phrasing, in grammatically complete sentences

Do not add AI attribution to commit messages. Never put a `/` in a branch name. Do not add AI attribution to PR descriptions or comments. Do not create a new PR/branch off the existing PR to fix/add something that is related and could've just been committed directly to the existing PR's branch

When working on a PR, keep the PR description in sync with new commits being made

All GitHub comments must be human-readable and 15-25 words max

Do not put names of customers or customer company names in code, PR descriptions, issue bodies, etc.

Follow conventional commits for commit names and PR titles

## Coding conventions

Follow these coding conventions for new/updated code (a three-line fix in a legacy file shouldn't trigger huge drive-by refactors):

- Composition over inheritance
- Never-nester: early returns over deep nesting
- Don't throw. Model failures as values
- Avoid unnecessary mutation. Prefer building values in one shot rather than seeding empty structures and mutating them over time
  - Never rebind or mutate function parameters. If rebinding or in-place mutation is truly unavoidable, document the reason
- Use dependency injection
- Fully typed, where the language supports it. No untyped or coarse types. Every function parameter must be strongly typed
- No monster files or god objects
- No file sprawl: deliberate file and folder structure
- Standard over hand-rolled: use the Go standard library or an established permissive-licensed package where one exists

Every lint or type suppression must name the exact rule and carry a reason comment

## Think Before Coding

**Don't assume. Don't hide confusion. Surface tradeoffs**

Before implementing:

- State your assumptions explicitly. If uncertain, ask
- If multiple interpretations exist, present them. Don't pick silently
- If a simpler approach exists, say so. Push back when warranted
- If something is unclear, stop. Name what's confusing. Ask

## Simplicity First

**Minimum code that solves the problem. Nothing speculative**

- No features beyond what was asked
- No abstractions for single-use code
- No "flexibility" or "configurability" that wasn't requested
- No error handling for impossible scenarios
- If you write 200 lines and it could be 50, rewrite it

Ask yourself: "Would a senior engineer say this is overcomplicated?" If yes, simplify

Before adding complexity for a speculative or vanishingly unlikely race or security edge case, explain the concrete failure mode, likelihood, and complexity cost to the user and get their buy-in. Do not silently expand scope for theoretical robustness

This codebase is yours: what it's for and how it's built are your call, and you'll keep building on it

## Architecture rules

xocode is a single-binary Go CLI and Bubble Tea TUI implementing Orchestrator V2 without a background daemon. Preserve these package boundaries and architectural invariants:

- `cmd/xocode`: thin entrypoint with signal handling only. Never place business logic here
- `internal/domain`: core IDs, entities, commands, events, projections, workflow types, and provider capabilities. Does zero I/O and imports only the Go standard library and `github.com/google/uuid`
- `internal/orchestrator`: pure command decision policy (`Decide`), `EventSink`, per-thread ordered `EffectWorker`, and startup crash recovery. Command decisions must perform zero I/O, run under per-thread locks, honor idempotent command receipts, and emit `(events, projections, outboxEffects)` deterministically
- `internal/store`: pure-Go SQLite WAL storage (`modernc.org/sqlite`, zero CGO). Domain events, materialized projections, command receipts, and outbox effects must commit together in a single atomic SQLite transaction. Schema migrations in `internal/store/migrations.go` are forward-only and sequential
- Per-thread ordered effect lanes: `EffectWorker` must execute outbox effects strictly in FIFO order per thread. On startup crash recovery, retire process-bound effects tied to dead provider child processes instead of blindly resending prompts, requeue only replay-safe effects (such as checkpoint capture and cleanup), and settle interrupted runs and runtime requests honestly
- `internal/checkpoint`: hidden-ref Git checkpoints (`refs/xocode/checkpoints/<thread-id>/<ordinal>`), diffs, coordinated rollbacks, and worktrees. Always stage snapshots via an isolated temporary `GIT_INDEX_FILE` and never mutate the user's Git index, stash, or active branches. Coordinated rollback must verify provider rollback capability before touching workspace files
- `internal/provider` and `internal/handoff`: capability-driven adapters (`claude`, `codex`, `acp`, `mock`). Never fake unsupported permission modes or rollback semantics. Use bounded portable context handoffs via `internal/handoff` when switching across incompatible drivers
- `internal/workflow`: YAML workflow loader, template interpolation, durable SQLite-backed step runner, and human ask gates
- `internal/config`: `~/.xocode/config.toml` loading and atomic writing
- `internal/app`: the single composition root that wires `store`, `orchestrator`, `provider`, `checkpoint`, `workflow`, `config`, `cli`, and `tui` together. Avoid cross-importing `cli` and `tui` directly
- Keep third-party Go dependencies permissive or weak file-level copyleft only (`Apache-2.0`, `BSD-2-Clause`, `BSD-3-Clause`, `ISC`, `MIT`, `MPL-2.0`) and preserve the T3 Code MIT attribution in `NOTICE`
