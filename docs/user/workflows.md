# Workflows

xocode supports resumable YAML workflows combining `shell`, `agent`, `ask`, and `wait` steps persisted step-by-step in SQLite.

## Discovery and naming

Place workflow definitions as `.yaml` or `.yml` files in `<project>/.xocode/workflows/` (project overrides) or `~/.xocode/workflows/` (global).

`xocode workflow run` treats its argument as a file path only when it ends in `.yaml` or `.yml`. Anything else is looked up by name among the discovered workflows, so a file in the current directory can never stand in for a named workflow.

## Example workflow YAML

```yaml
name: release-check
version: 1
description: Run tests, ask an agent to summarize changes, and gate release on human approval.
title: "Release check ({{.Inputs.target}})"

inputs:
  target:
    type: string
    default: "main"

steps:
  - id: test
    name: Run test suite
    type: shell
    cmd: "go test ./..."
    timeout: "5m"

  - id: review
    name: Agent release notes
    type: agent
    provider: claude
    prompt: |
      Tests passed with output:
      {{.Steps.test.Output}}

      Draft concise release notes for target {{.Inputs.target}}.

  - id: gate
    name: Human release approval
    type: ask
    title: "Approve release?"
    prompt: "Review agent summary:\n{{.Steps.review.Output}}"
    choices:
      - value: approve
        label: Approve and tag
      - value: cancel
        label: Abort release
        require_reason: true
    on_choice:
      approve: continue
      cancel: cancel

  - id: published
    name: Wait for the external publish job
    type: wait
    channel: "release-published-{{.Inputs.target}}"

  - id: announce
    name: Record approval
    type: shell
    when: '{{eq .Steps.gate.Choice "approve"}}'
    cmd: 'echo Release {{shellQuote .Steps.published.Value}} approved for {{shellQuote .Inputs.target}}'
```

A workflow takes `concurrency`, `pools`, `triggers`, `tags`, and `subject`. When active runs reach `concurrency`, new runs and signaled resumes are stored in `pending` state and drained in FIFO order as active runs finish, cancel, or recover on startup. An input takes `description` and `required`, and any step takes `description`, `retries`, and `pool`. Set `kind` on an ask step to filter pending questions in `xo_workflow`. A shell step takes `cwd` and `env` (and `command` as another name for `cmd`). An agent step takes `model`, `runtime_mode`, `interaction_mode`, `worktree`, `output_schema`, and `quiet`. A wait step takes `channel`, and its signal is available to later steps as `.Steps.<step>.Value` and `.Output`. An `on_choice` target is `continue`, `stop`, `cancel`, or the `id` of a later step.

## Running, answering, signaling, and withdrawing

```bash
xocode workflow run release-check --input target=v0.1.0
xocode workflow asks
xocode workflow answer <run-id> <ask-id> --choice approve --resume
xocode workflow signal --workflow release-check --channel release-published-v0.1.0 --value '"v0.1.0"'
xocode workflow withdraw <run-id> gate --reason "release window passed"
```

A signal wakes the step it names, or the oldest wait on that workflow and channel, and resumes the run (or queues it if the workflow is at its concurrency limit). When signaling a workflow and channel while no wait step is open yet, xocode buffers the signal in SQLite for 7 days and delivers it atomically when a matching wait step arrives. Expired buffered signals are purged automatically. A wait step takes any JSON value, and an ask step takes `{"choice":"approve","reason":"optional"}`. Withdrawing an ask ends it with an empty choice and the given reason, and the run carries on.

## Step resource pools

Declare named concurrency limits under `pools` on a workflow and attach steps with `pool`:

```yaml
name: deploy-pipeline
pools:
  gpu: 1
  staging:
    concurrency: 2
steps:
  - id: train
    type: shell
    pool: gpu
    cmd: "./scripts/train.sh"
```

Pool leases are persisted in SQLite and released when a step completes, fails, cancels, or recovers after a crash.

## Typed agent steps and quiet nudges

An agent step can declare `output_schema` (JSON Schema) so the agent submits validated JSON via `xo_submit_output`. Downstream steps receive the validated value in `.Steps.<step>.Value` and `.Output`.

Set `quiet` (for example `quiet: "5m"`) on an agent step to nudge a silent agent thread once per quiet threshold without interrupting active progress.

## Declarative triggers

Automatic runs are off by default. Review the workflows for your project, then run `xocode project config <project> --workflow-triggers` to approve the current definitions. Repeat the command after adding or editing a triggered workflow. Use `--workflow-triggers=false` to disable automatic runs. You can still run workflows manually.

Workflows can declare `triggers` for recurring schedules or forge issues and pull requests:

```yaml
name: triage
triggers:
  - type: schedule
    every: 15m
  - type: issue
    state: open
    labels: [triage]
  - type: pull_request
    state: open
    draft: false
```

`pr` is accepted as a shorthand for `pull_request`. Trigger runs use deterministic deduplication keys so restarts and repeated polls do not start duplicate runs. Trigger metadata is passed under `.Inputs.trigger`.

## Shared workflow store

The workflow store is shared across projects in one xocode home. Quote JSON values for the shell:

```bash
xocode workflow store set builds/latest '{"status":"ready"}'
xocode workflow store list --prefix builds/
xocode workflow store get builds/latest
xocode workflow store delete builds/latest
```

## Crash recovery and resume

If the server dies, the next server startup releases stale pool leases, marks interrupted runs as paused, purges expired buffered signals, and drains queued pending runs. Use `xocode workflow resume <run-id>` to continue a paused run from its interrupted step.

A resumed agent step reuses the answer when the step's own prompt, or a follow-up to it, already finished in its thread, and otherwise sends the prompt again in a new thread. A follow-up is the report of a task that the step's prompt or one of its follow-ups delegated, or a continuation after background work that finishes before any prompt you send to that thread yourself. Your own prompts and the tasks they delegate never count as the step's answer.

The commands a shell step started are stopped when the process running it dies, except on Windows, and an interrupted shell step runs again.

## HTTP hooks

A workflow that lists `hooks` can also be started over HTTP:

```yaml
name: on-push
hooks: [github]
steps:
  - id: triage
    type: agent
    prompt: 'Look at this {{index .Inputs.headers "x-github-event"}} event: {{.Inputs.body}}'
```

Hook listings (`xocode workflow hooks`) show names. Reveal a private URL explicitly with `xocode workflow hooks reveal <workflow> <hook>` or through the `hooks` action of the `xo_workflow` tool to get one URL per hook on the MCP server xocode runs on `127.0.0.1`.

A `POST` to that URL starts a run with the request's `headers` (names in lower case), raw `query` string, and `body` as inputs, and answers `202` with the `runId` once the run is stored. Hook tokens are persisted in SQLite so published URLs survive server restarts. Repeated deliveries carrying the same delivery header (such as `X-GitHub-Delivery`, `X-Request-Id`, `X-Webhook-Id`, or `Idempotency-Key`) deduplicate to the same run ID, and each hook is rate-limited to 60 runs per minute (returning HTTP `429` above the limit). Only agents in Full access outside Plan mode can list hooks, but a URL starts runs for anyone who has it, including an agent that reads it in another thread's transcript, so treat it like a password. Requests a web page sends from another site are refused, and bodies are limited to 1 MiB.
