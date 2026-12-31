# xocode docs

## Using xocode

New to xocode? Start with the **[User Guide & Index](./user/README.md)** for how xocode works, prerequisites, expectations, and the complete directory of feature guides.

### Essentials

- [Install and setup](./user/install.md) · [Working with threads](./user/threads.md) · [Interactive TUI](./user/tui.md) · [Permission modes](./user/permission-modes.md) · [Checkpoints and worktrees](./user/checkpoints.md)

### Workspace and automation

- [Pull requests, checks and issues](./user/source-control.md) · [Subagents and agent tools](./user/subagents.md) · [Workflows](./user/workflows.md) · [Schedules](./user/schedules.md) · [Secrets and 1Password](./user/secrets.md)

### Configuration and operations

- [Configuration](./user/configuration.md) · [Local server and diagnostics](./user/server.md) · [CLI reference](./user/cli.md)

### Providers

[Providers and ACP](./user/providers.md)

---

## Working on xocode

Start with the [development runbook](./operations/00_development.md), [contribution policy](../CONTRIBUTING.md), and [documentation rules](../AGENTS.md#documentation).

Internal docs preserve architectural decisions, trust boundaries, invariants, and cross-cutting traps that the source alone does not explain. Most code changes do not need an internal documentation update.

### Internals (in reading order)

- [00 · Glossary](./internals/00_glossary.md)
- [01 · Architecture](./internals/01_architecture.md)
- [02 · Providers](./internals/02_providers.md)
- [03 · Checkpoints and workspaces](./internals/03_checkpoints.md)
- [04 · Testing](./internals/04_testing.md)

### Runbooks

- [00 · Development](./operations/00_development.md)
- [01 · Releases](./operations/01_releases.md)
