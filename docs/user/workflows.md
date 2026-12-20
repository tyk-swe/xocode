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

A workflow takes `concurrency`, `tags`, and `subject`. An input takes `description` and `required`, and any step takes `description` and `retries`. Set `kind` on an ask step to filter pending questions in `xo_workflow`. A shell step takes `cwd` and `env` (and `command` as another name for `cmd`). An agent step takes `model`, `runtime_mode`, `interaction_mode`, and `worktree`. A wait step takes `channel`, and its signal is available to later steps as `.Steps.<step>.Value` and `.Output`. An `on_choice` target is `continue`, `stop`, `cancel`, or the `id` of a later step.

## Running, answering, signaling, and withdrawing

```bash
xocode workflow run release-check --input target=v0.1.0
xocode workflow asks
xocode workflow answer <run-id> <ask-id> --choice approve --resume
xocode workflow signal --workflow release-check --channel release-published-v0.1.0 --value '"v0.1.0"'
xocode workflow withdraw <run-id> gate --reason "release window passed"
```

A signal wakes the step it names, or the oldest wait on that workflow and channel, and resumes the run. It fails when nothing is waiting. A wait step takes any JSON value, and an ask step takes `{"choice":"approve","reason":"optional"}`. Withdrawing an ask ends it with an empty choice and the given reason, and the run carries on.

## Shared workflow store

The workflow store is shared across projects in one xocode home. Quote JSON values for the shell:

```bash
xocode workflow store set builds/latest '{"status":"ready"}'
xocode workflow store list --prefix builds/
xocode workflow store get builds/latest
xocode workflow store delete builds/latest
```

## Crash recovery and resume

If the server dies, the next server startup marks the interrupted workflow as paused, and `xocode workflow resume <run-id>` continues from the interrupted step.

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

A `POST` to that URL starts a run with the request's `headers` (names in lower case), raw `query` string, and `body` as inputs, and answers `202` with the `runId` once the run is stored. Each URL holds a random secret that only the running xocode process knows, so the URLs change when xocode restarts. Only agents in Full access outside Plan mode can list them, but a URL starts runs for anyone who has it, including an agent that reads it in another thread's transcript, so treat it like a password. Requests a web page sends from another site are refused, and bodies are limited to 1 MiB.
