This project is created and maintained by xodud (@tyk-swe on GitHub, @xodudrkd on Twitter/X, xodud on Discord)

Do not write comments unless they are any of:

- absolutely necessary to explain some very complex business logic (in which case, keep it concise and clear)
- used as an input for tools to read and act on. For example:
  - entries in `.git-blame-ignore-revs` saying which commit is excluded from git blame
  - a lint or type checker suppression with a concise reason when introducing a truly unavoidable violation
- a TODO or FIXME
  - Not great to have those, but if it's unavoidable, make sure to include a strong, concise reason for why it's there or, better yet, link to a GitHub issue for the follow-up work

Explanation: The point of this rule is to keep out AI slop comments. AI writes way too many and way too verbose comments. Code comments are, in a way, a violation of DRY code. You must update logic in two locations to change the code, and "hard to change" is literally the definition of tech debt. We should instead aim to write code that is intuitive and clear, even at a glance, to the reader, being both easy to maintain and high performance

Don't assume that the existing code is correct or the right way of doing things / good coding patterns. In fact, there can be bad coding practices, overly complex code, code smells, etc. If something doesn't look right, speak up. Feel free to break existing patterns or question weird existing code to make new code high quality, as in:

- correct
- secure
- performant
- readable
- easy to maintain/change
- modern

In descending order of importance

## Build and test commands

Run verification from the repository root with Go 1.26+ and `git` on `PATH`:

- Format check: `gofmt -l cmd internal`
- Static analysis: `go vet ./...`
- Full race-checked test suite: `go test -race -count=1 ./...`
- Build binary: `go build -o xocode ./cmd/xocode`

Keep tests fast, deterministic, and isolated on their own `t.TempDir()` state and mock provider (`internal/provider/mock`) so packages run safely in parallel. Put a test in the cheapest package that can catch the failure. When adding new features, add meaningful tests for them. Don't add tests that don't check anything substantial. I'd rather have no signal whether the code is working than tests that don't fail when code is broken. A kept test would fail before the feature was added and succeed only when the feature is fully working

Same thing for bug fixes. The tests should make it so that this specific bug can never happen again without failing tests (i.e., regression). A test file that nothing runs is a defect because nothing runs it

Never test structure or implementation details of code, only function of it. A test should catch a change that breaks behavior by accident. If the only way it can fail is someone deliberately undoing the change, don't write it

A test must only fail when project code changes. Never pin facts we don't own (a vendor's price, a third party's field, an upstream default, today's date) as literals or as "X must be absent". Assert the invariant our code guarantees instead, e.g. two rows agree, a value is within range, a field is derived from another. If an outside fact is truly load-bearing, cite its source and date next to the assertion so a reader can tell stale from broken

Match the existing test file and naming convention in the directory you touch. For bug fixes, extend the existing mapped test file rather than creating a new one. Only create a new test file for a new feature that has no mapped test yet, following that directory's naming convention. One focused regression test beats many shallow ones

## PRs, commits, and communication

When creating PRs, target the repository's current default branch for both internal and external / OSS contributions. Check it instead of assuming a branch name or relying on cached `origin/HEAD`

When writing a PR body, treat the comments and imperative instructions inside `.github/PULL_REQUEST_TEMPLATE.md`, if present, as rules to follow, not just layout. Agent harnesses may strip HTML comments from copies of that file injected into context, so read that template from disk before writing a PR body to make sure you see every comment rule. A section you have nothing to put in (Relevant issues, Affected release, Caveats, QA runbook, and so on) is removed entirely, heading included, never left as an empty title

Same applies for filing bug reports and feature requests, with the repository's bug report and feature request templates, respectively, if present

Never use test commands or the like as "Screenshots / Proof of Fix". We prefer running the affected functionality and showing both the command run and the output. The proof of fix should be exactly what the end user / customer would see / do. If it's a UI thing, or the main use case runs through an interactive terminal or agentic coding tool, drive that surface yourself and include before and after output or screenshots alongside reproduction steps so a reviewer can reproduce it

If you ever write any human-facing text (pull requests, issues, commit messages, discussion posts, github comments, release notes, docs, etc.), always follow these guidelines to sound less AI-y:

- don't use emojis, except for the robot emoji banner required by the `leaving-pr-comments` skill
- don't use "—". Don't use ";" or ":" unless it would be nonsensical not to. Instead, reach for ",", ".", conjunction words, etc. in descending order of preference: vary among them, weighted toward the front of the list, and skip "," where it would cause a comma splice or the sentence is getting long. Overusing any one of them also feels AI-y. A word cap does not penalize you for adding more sentences
- don't use the pattern "It's not X, it's Y", "You're not X, you're Y", etc.
- unless explicitly asked, don't use bulleted or numbered lists unless it would be nonsensical not to. Instead, prefer prose
- don't add a trailing "." at the end of paragraphs (just like this file). That means every paragraph, not just the last one (of the markdown file, PR description, GitHub comment, etc.). Rule of thumb: if you're adding new line(s) before the next sentence, don't add a ".". Exception is that docs should have trailing "."
- don't use →. Instead, prefer not to use arrows, and if need be, use -> instead
- use plain, simple, everyday engineering language: the common phrase engineers actually say over rare compact phrasing, in grammatically complete sentences. When explicitly asked to use bullets or ordered lists and structure legitimately helps the reader, prefer nested bullets (any depth is fine) over dense lines in a flat structure

Don't hesitate to use values in `.env` to get needed API keys and other secrets, as long as you never add them to conversation history, commit them, or include them in GitHub issues / PRs

When a lint gate fails, fix the violations the branch introduced

When a check saves its output to a log file, read or grep that log instead of re-running the multi-minute checks just to see a different slice

When a command is waiting for a concurrency slot, give it a long timeout and let it wait rather than killing it, retrying it, or assuming it hung. Don't change the number of slots or make it unlimited

If you're trying to create a new function that relies on untyped stuff, instead of adding more untyped values, just validate it in the caller and then pass the now typed variable in

If a lint check flags mutable data structures, refactor the code to follow functional programming best practices rather than introducing mutable data structures. For example, build values in one shot instead of seeding an empty collection and mutating it over time. Reach for a suppression only as a genuine last resort when an immutable rewrite is truly impossible, and always pair it with a real reason

Every lint or type suppression must name the exact rule and carry a reason comment

When referencing or running models (coding, QA'ing, writing docs, writing tests, etc.), use the latest model in that model family unless otherwise specified. Treat your training knowledge, memories, configs, and tests as stale, and determine the family's latest on the web

Do not add AI attribution to commit messages. Never put a `/` in a branch name. Follow the `file-pr`, `sol-loop`, and `leaving-pr-comments` skills for PR descriptions and GitHub comments. Do not create a new PR/branch off the existing PR to fix/add something that is related and could've just been committed directly to the existing PR's branch

When working on a PR, keep the PR description in sync with new commits being made

Do not put names of customers or customer company names in code, PR descriptions, issue bodies, etc. This means never mention literally any company name. Especially if you're about to say a sentence mentioning that the reason the PR exists was a feature/bug fix/etc. requested by a company. That's the indication that you should replace that company name with "the customer". e.g. not "Feature request from Acme (#1234)" but "Feature request from a customer (#1234)". The only exception is for publicly known providers or vendors only IF we're adding support for that provider/vendor in general and NOT if that PR or whatnot was a request by one of them, and they're actually one of our customers

## Coding conventions

Follow these coding conventions for new/updated code (a three-line fix in a legacy file shouldn't trigger huge drive-by refactors):

- Composition over inheritance
- Never-nester: early returns over deep nesting
- Don't throw. Model failures as values (One function maps error values to existing public exception contracts, where applicable)
- No mutation. Don't reassign variables, global or local. Prefer immutable data structures
  - Never rebind or mutate function parameters. If rebinding or in-place mutation is truly unavoidable, document the reason
- Use dependency injection
- Fully typed, where the language supports it. No untyped or coarse types. Every function parameter must be strongly typed
- Use tagged unions + match where supported
- No monster files or god objects
- No file sprawl: deliberate file and folder structure
- Standard over hand-rolled: use the Go standard library or an established permissive-licensed package where one exists. Where none does, follow industry standards instead of inventing local conventions
- API-fragmentation-aware: when logic must branch on which API surface produced or consumes data, proactively look for an existing shared helper before writing per-surface parsing in the new module. If none exists, add one instead of duplicating the same format-detection logic in every new module

Follow conventional commits for commit names and PR titles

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

Before requesting maintainer review, verify the current PR tip passes required CI and has acceptable reviews from any review bots configured for the PR. Inspect warnings and findings, fix actionable issues, and rerun the affected checks and reviewers after changes. Record evidence for any false positive or unavailable review. Never treat a pending or missing bot result as a pass. Do not raise a test budget or relax lint or type-checking limits to satisfy a check

Before adding complexity for a speculative or vanishingly unlikely race or security edge case, explain the concrete failure mode, likelihood, and complexity cost to the user and get their buy-in. Do not silently expand scope for theoretical robustness

This codebase is yours: what it's for and how it's built are your call, and you'll keep building on it

## Architecture rules

xocode ships a local background server, Go CLI and Bubble Tea TUI in one binary. Only the server opens the database and owns Orchestrator V2. Closing a client must leave accepted work running. Preserve these package boundaries and architectural invariants:

- `cmd/xocode`: thin entrypoint that handles signals and hands `cli` the function that starts `tui`. Never place business logic here
- `internal/server`, `internal/rpc` and `internal/client` own server lifetime, typed local RPC contracts and client connections respectively. Keep agent MCP access separate from the user API
- `internal/domain`: core IDs, entities, commands, events, projections, workflow types, and provider capabilities. Does zero I/O and imports only the Go standard library and `github.com/google/uuid`
- `internal/orchestrator`: pure command decision policy (the `Decide*` methods of `CommandPolicy`), `EventSink`, per-thread ordered `EffectWorker`, and startup crash recovery. Command decisions must perform zero I/O, run under per-thread locks, honor idempotent command receipts, and emit `(events, projections, outboxEffects)` deterministically
- `internal/store`: pure-Go SQLite WAL storage (`modernc.org/sqlite`, zero CGO). Domain events, materialized projections, command receipts, and outbox effects must commit together in a single atomic SQLite transaction. Schema migrations in `internal/store/migrations.go` are forward-only and sequential
- Per-thread ordered effect lanes: `EffectWorker` must execute outbox effects strictly in FIFO order per thread. On startup crash recovery, retire process-bound effects tied to dead provider child processes instead of blindly resending prompts, requeue only replay-safe effects (such as checkpoint capture and cleanup), and settle interrupted runs and runtime requests honestly
- `internal/checkpoint`: hidden-ref Git checkpoints (`refs/xocode/checkpoints/<thread-id>/<ordinal>`), diffs, coordinated rollbacks, and worktrees. Always stage snapshots via an isolated temporary `GIT_INDEX_FILE` and never mutate the user's Git index, stash, or active branches. Coordinated rollback must verify provider rollback capability before touching workspace files
- `internal/provider` and `internal/handoff`: capability-driven adapters (`claude`, `codex`, `acp`, `mock`). Never fake unsupported permission modes or rollback semantics. Use bounded portable context handoffs via `internal/handoff` when switching across incompatible drivers
- `internal/workflow`: YAML workflow loader, template interpolation, durable SQLite-backed step runner, and human ask gates
- `internal/config`: `~/.xocode/config.toml` loading and atomic writing
- `internal/app`: the single composition root that wires `store`, `orchestrator`, `provider`, `checkpoint`, `workflow`, `config`, `attachment`, and `mcpserver` together and implements the backend that `tui` renders. `internal/cli` (Cobra commands) and `internal/tui` (Bubble Tea UI) connect through `internal/client`. Avoid cross-importing `cli` and `tui` directly
- `internal/attachment`: private copies of files and images attached to prompts
- `internal/mcpserver`: loopback MCP server and stdio bridge that give provider sessions the delegation tools
- `internal/proc`: process-group handling shared by the Git and shell commands xocode runs
- `internal/testkit`: end-to-end orchestrator test harness on the mock provider
- Keep third-party Go dependencies permissive or weak file-level copyleft only (`Apache-2.0`, `BSD-2-Clause`, `BSD-3-Clause`, `ISC`, `MIT`, `MPL-2.0`, `Unicode-DFS-2016`, `Unicode-3.0`) and preserve the T3 Code MIT attribution in `NOTICE`

## Documentation

Keep `README.md` short as the landing page. Put end-user guides in `docs/user/`, architectural decisions, trust boundaries, invariants, and cross-cutting traps in `docs/internals/`, and maintainer runbooks in `docs/operations/`.

Most code changes do not need an internal documentation update. Update `docs/user/` only when user-facing behavior changes, and update `docs/internals/` only when a documented decision, trust boundary, or invariant changes.

Do not enumerate fields, constants, migration numbers, or file catalogs in `docs/internals/`. Link to source files instead. Keep `docs/user/` in the shipped product's voice without contributor tooling or internal package names. When documented behavior changes, rewrite or remove the affected text rather than appending another account.

## Agent skills

Skills live in `.agents/skills/` as the canonical copy, with `.claude/skills/` and `.devin/skills/` symlinking to it, and Codex, OpenCode and Muse Code reading `.agents/skills/` directly. Update lockfile skills with `npx skills@latest update`. `sol-loop` and `babysit-pr` are local forks of `t3dotgg/tstack` without lockfile entries (adding `@codex review` PR fallback, `chatgpt-codex-connector` support, and defaulting `pr-wait` to `--until green` because this repo has no review bots), so refresh them by hand from upstream and keep the local changes. Do not also install the Claude Code or Codex plugin for these skills, or every skill will appear twice in that harness
