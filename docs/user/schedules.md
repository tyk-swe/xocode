# Schedules

Scheduled tasks run prompts on a recurring interval, once at a specific timestamp, or on selected weekdays. See [CLI reference](./cli.md#schedules) for full command flags.

## Creating and editing schedules

```bash
# Interval
xocode schedule create --prompt "Check CI health" --project . --schedule 2h

# One-shot RFC3339 timestamp
xocode schedule create --prompt "Cut release notes" --project . --schedule 2026-12-25T09:00:00Z

# Weekday schedule (Sunday is 0)
xocode schedule create --prompt "Morning triage" --project . \
  --at 09:00 --timezone Europe/Paris --weekdays 1,2,3,4,5
```

Timing flags also work on `xocode schedule edit <id>`. Pass `--gate-script <command>` to run a shell command in the task's workspace before each run. A non-zero exit skips that run and records the reason. Gate scripts need a task saved with Full access outside Plan mode, and an empty value on `edit` removes the gate. Inspect the next occurrence and last result with `xocode schedule show <id>`. You can also manage schedules inside the TUI with `/schedules`.

The server must be running when a schedule fires. Local webhook schedules listen on `/api/hooks/{hookId}/{token}` on the running server (supporting `GET`, `POST`, `PUT`, and `PATCH`, optional HMAC verification, payload filters, sliding-window rate limits, deduplication, and prompt templating). Create one with `--schedule webhook` to receive its one-time URL, and inspect recent deliveries with `xocode schedule deliveries <id>`.

## Bound and unbound tasks

A new task with `--thread` continues that thread unless you set `--bind=false`. Unbound tasks use worktrees in Git projects. `--fresh-session` starts a separate conversation. Its report stays visible in the thread. Unanswered asynchronous questions from that session close when it finishes. Your next ordinary message returns to the conversation you were having before the report.

## Permission ceilings

The task keeps its permission ceiling when you edit it. When a scheduled task fires in a thread that has since been given more permissions than the task was saved with, that run fails with a note instead of starting.

A prompt that waits behind a turn already running is checked again when it starts or is moved into the running turn, so raising the thread's permissions while it waits makes it fail the same way. If you raise the thread's permissions while a scheduled run is going, your own messages to that run are still delivered. Only a thread with at least the task's permissions can run, change, or delete a task, and a run that xocode was starting when it stopped shows as failed after the restart.
