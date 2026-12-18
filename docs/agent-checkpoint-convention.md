# Agent startup, checkpoint and recovery convention

This convention makes agent work legible without pretending that a claim is a
heartbeat. It uses only existing Tracker documents, tasks, actors and the change
feed.

## 1. Startup

Before claiming or editing:

1. Read the task and its plan (`GET /tasks/{id}`, then the plan document).
2. Read the latest checkpoint for the task:
   `GET /dashboard/tasks/{id}` or `GET /dashboard/checkpoints?task_id=<id>`.
3. Read the project context: `GET /dashboard/projects/<project>`.
4. Check the actor/agent view: `GET /dashboard/agents/<your-actor>`.
5. If a previous attempt was `interrupted` or `stale`, write a fresh checkpoint
   with `status: "running"` and a recovery note before doing work. Do not reuse
   an old claim as proof that anything is alive.

## 2. Checkpoint cadence

Write a checkpoint:

- when starting (claim + first evidence),
- after each meaningful step (commit, test run, blocker, decision),
- at least every `CHECKPOINT_STALE_AFTER / 2` while running (default: every
  15 minutes),
- before yielding, and on any status change.

Use one versioned document per task (`checkpoints/<project>/<task-id>`) and
`update_doc` so each checkpoint is a new version. Keep `checkpoint_seq`
monotonic (the document version is a safe fallback).

```jsonc
// metadata
{
  "schema": "tracker.checkpoint/v1",
  "schema_version": 1,
  "task_id": "<task-id>",
  "project": "<project>",
  "status": "running",              // running|awaiting_review|awaiting_approval|blocked|interrupted|queued|done|failed|unknown
  "checkpoint_seq": 4,
  "checkpoint_at": "2026-01-02T03:04:05Z",
  "actor": "<your-actor>",
  "session": "<session-id>",
  "repo": "owner/name",
  "plan": "plans/...",
  "branch": "...",
  "commit": "...",
  "pr": "...",
  "milestone": "...",
  "depends_on": ["..."],
  "evidence": [{"kind": "test", "summary": "go test ./... passes"}],
  "blocker": null,
  "summary": "what actually changed or was verified",
  "current_step": "what is happening now, or why you are waiting",
  "next_action": "...",
  "next_actor": "you|reviewer|agent-name"
}
```

Write `summary`, `current_step`, `next_action` and `next_actor` on every
checkpoint: they are what the dashboard shows at a glance. Before stopping, pick
an accurate status instead of leaving `running`:

- `awaiting_review` - work is finished and a named reviewer must inspect it;
- `awaiting_approval` - the user must authorize a specific action;
- `blocked` - a genuine unresolved dependency (keep its `blocker` code);
- `interrupted` - you are stopping mid-work;
- `done`/`failed` - the task itself reached a terminal result.

A `review` or `approval` blocker code is treated as the matching handoff for
backward compatibility; any other blocker code stays a genuine blocker.

REST: `POST /docs` once, then `PATCH /docs/{id}` to relabel metadata, or
`PUT /docs/{id}` with a lease + `If-Match` to rewrite content and metadata.
MCP: `create_doc`, then `update_doc` / `retag_doc` with the same `metadata`.
Always send `X-Actor`.

## 3. Evidence rules

A checkpoint is evidence, not an assertion. Prefer:

- commit SHAs, PR URLs, file paths;
- exact commands and their outcomes (`go test ./...` → pass);
- links to documents or artifacts;
- what was actually observed, separated from what is planned.

`claimed` is **not** proof of running. The dashboard derives:

| Evidence | Derived status |
| --- | --- |
| native `open` | `queued` |
| native `done` / `failed` | `done` / `failed` |
| claimed, no checkpoint | `unknown` |
| claimed + fresh running checkpoint | `running` |
| claimed + old checkpoint | `stale` |
| expired claim | `stale` |
| explicit blocker | `blocked` |
| explicit interrupted, or terminal result while still claimed | `interrupted` |

## 4. Blockers

Set `blocker` (`{code, summary, ref}`) and `status: "blocked"` as soon as work
cannot proceed. Include what you need and from whom. Clear the blocker in the
next checkpoint (`blocker: null`, `status: "running"`) with the resolution as
evidence. Do not leave a blocked task looking running.

## 5. Recovery

After a crash, timeout, context loss or handoff:

1. Re-read the task and latest checkpoint (`GET /dashboard/tasks/{id}`).
2. Compare the claim expiry, checkpoint age and git state.
3. If the claim is expired, re-claim it (`POST /tasks/{id}/claim`); this bumps
   `attempts` and writes a `task_claimed` event.
4. Write a checkpoint with `status: "running"`, `next_action`, and a note such
   as `recovered after expired claim; worktree clean; resuming from <commit>`.
5. If the previous evidence is contradictory, record `status: "interrupted"`
   first, then reconcile before resuming.

Never delete another actor's checkpoint history. Append a new version.

## 6. Completion

On completion, in one order:

1. Write the final checkpoint (`status: "done"` or `"failed"`, evidence, PR,
   commit, tests).2. Complete the task (`POST /tasks/{id}/complete` with `status` and `result`),
   as the current claimant.
3. If handing off, leave `next_action` pointing at the exact next document or
   command.

The task result should mirror the checkpoint's outcome:

```json
{"status":"done","summary":"...","commit":"...","pr":"...","tests":"...","evidence":["..."]}
```

## 7. Hygiene

- No secrets, tokens, credentials, customer data or private URLs in checkpoints.
- Keep the document body short and the metadata structured.
- Tag project documents `project:<slug>` so the dashboard can find them.
- Prefer `update_doc` (lease + CAS + release) over manual lock juggling.
