# Subagents and agent tools

Claude Code, Codex, and compatible ACP agents receive xocode's agent tools from an MCP server that xocode runs on `127.0.0.1`. Top-level agents can delegate and manage their own tasks. A child can inspect its capabilities and work in its own thread, but it cannot start a delegate, create another thread, schedule work, or watch a PR.

## Session credentials

Each provider session has its own token, which stops working when the session ends. Claude Code reads it from a private file in `~/.xocode/run`, Codex receives it in its thread settings, and ACP agents start `xocode mcp-bridge` with it in the environment. Any program running as your user that can read the token can call these tools for that thread.

Tools that act as you outside the agent's sandbox without an approval prompt require Full access outside Plan mode. See [Permission modes](./permission-modes.md#actions-requiring-full-access-outside-plan-mode) for the full list.

## Discovering capabilities and tools

Ask the agent to check `orchestrator_capabilities` before it delegates. The reply includes the settings it would inherit, available modes, limits, and reasons a provider cannot run a task. The short list keeps the current model, defaults, custom models, and favorites. Search by provider, model, or alias to find others, and use `refresh` after changing providers. Specify `target.providerInstanceId` to select an account when providers share a driver.

An ACP agent may see only a few tools at first. It can use `tool_search` with an exact name to get the full input schema, then pass `name` and `arguments` to `tool_call`. In deferred mode without a proxy, search adds matching tools to the list. The tools available depend on the thread, provider, and connected services. In `xo_mcp_servers_read`, `servers` shows saved settings and `granted` names the user servers offered when the current session started. A provider may support only some transports.

## Delegating tasks

Use `delegate_task` for a separate assignment. The child gets the brief you write and runs in its own child thread, either in the parent's checkout or in a worktree created from the parent's last commit. It never has more permissions than its parent and cannot delegate further. A thread can have 8 tasks running at a time.

- **Parent-child lifecycle**: The parent is told once when a task finishes and continues from there. Interrupting or stopping the parent stops its tasks, tighter parent permissions reach them, and deleting the parent deletes their threads. Forks are kept. Rollback waits until the tasks have finished.
- **Notifications and wake policy**: Finished tasks from the same parent turn share a queued notification until it starts. Asynchronous tasks default to `completionWake: "always"`. A task started with `mode: "wait"` defaults to `completionWake: "settled_only"`, so reading its result before the notification starts removes that task from the notification. The parent can change this later with `task_wake_policy`, and `task_cancel` drops the task from a notification that has not started. Canceling an active task also removes its parent's queued follow-ups from the child thread. A result the parent read or dropped this way is not delivered again after a restart or rollback.
- **Pending questions**: The parent receives a notice when the child needs an answer, and can use `xo_pending_request` with the child thread and request IDs to read the question and answer by question ID. Approvals and workflow questions stay with the user.
- **Follow-ups and waiting**: A follow-up sent by the parent to a completed child with `xo_thread_send` returns a new `taskId` in the same child thread. Keep each task ID to retrieve its own result. A wait for a queued message promoted to steering follows the turn that received it. Without a run ID, `xo_thread_wait` skips held messages.
- **Queue inspection**: `xo_queue` previews up to 1,000 characters and reads up to 16,000 characters per message. Check `truncated` before editing.

Waiting commands and workflow steps also wait for delegated tasks. In the TUI, the subagents dialog opens a task's thread, and a task that needs an approval or an answer is listed with the other threads.

## Native provider subagents and background work

Subagents that Claude Code and Codex start themselves appear in the transcript, the subagents dialog, and `thread show` with their status and final report. xocode does not record their transcripts, their tool calls stay out of the parent's, and their approval requests name the subagent that is asking. One can keep running after its turn ends. Stopping the thread or interrupting a turn stops it, and waiting commands, workflow steps, and rollback wait for it.

When Claude Code answers the result of background work after a turn has ended, xocode records the reply in a new run labelled "Continuing after background work finished". That run goes ahead of queued messages, follows the thread's current permissions, and is included by waiting commands and workflow steps. If it fails, the queue is not held.

When a provider tracks live background commands, an agent can call `xo_background_wait` with the IDs it needs. Waiting ends when those commands finish or their provider session closes. Background shell commands stop when the server exits. Outside Linux, force-quitting xocode can leave them running until they finish.

## Structured top-level launches and file uploads

For a structured result in a new top-level thread, an agent can call `xo_thread_launch` with an `outputSchema`:

```json
{
  "title": "Check the API",
  "message": "Review the staged API changes and report your verdict.",
  "clientRequestId": "api-review-1",
  "outputSchema": {
    "type": "object",
    "required": ["verdict"],
    "properties": { "verdict": { "enum": ["ready", "revise"] } }
  }
}
```

The reviewer receives the schema and submits JSON text with `xo_submit_output`. Pass the returned `threadId` and `runId` to `xo_thread_wait` with `untilOutput` set to true. A submitted result can arrive before the turn finishes. Check `timedOut` and `outputMissing` separately. An `outputSchema` or `freshContext` on a message to a busy thread queues a separate turn.

To send files, call `xo_attachment_prepare_upload` for each file, POST the bytes before the upload URL expires, and pass the returned IDs in `attachmentIds` on `xo_thread_launch` or `xo_thread_send_attachments`. The same thread can retry a rejected batch or discard a pending upload.

## Reading earlier work and idempotency

`xo_thread_read` opens on the latest messages. Pass `earlierPosition` back as `beforePosition` for the previous page. Set `view` to `activity` for commands and file changes. Continue a long item with its `itemId` and `nextTextOffset` as `textOffset`.

`pull_request_read` filters out resolved review threads unless you set `includeResolved`. Use `nextCursor` for list pages and `nextDiffOffset` for patch text. A review guide uses the PR diff and records the head it reviewed. Check `stale` after a push. Providers without text generation get a diff outline.

When retrying a tool that accepts `clientRequestId`, keep that ID for the same operation in the same calling thread. Use a fresh ID for new work. If an `xo_thread_launch` reply is lost, call `xo_thread_list` from the same thread or outside-agent token with the original `clientRequestId` to find the thread without starting anything. Pass the same project, or `allProjects: true` for a scratch launch. An empty list can mean the launch is still in flight. `xo_thread_list` with `archived: true` lists only archived threads. Masked prompts reuse the previous response only within the current provider grant. For `xo_workflow`, use `idempotencyKey` when starting a run and `signalId` when waking a wait. That way a retried signal cannot advance another run waiting on the same channel.
