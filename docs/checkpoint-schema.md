# Checkpoint document schema

Checkpoints are ordinary Tracker documents. A checkpoint update is a new
document version, so `document_revisions` is the checkpoint history and the
change feed records each write. There is no checkpoint table and no migration.

## Document shape

| Field | Value |
| --- | --- |
| `kind` | `checkpoint` |
| `slug` | `checkpoints/<project>/<task-id>` (recommended; any slug is accepted) |
| `tags` | `checkpoint`, `project:<slug>`, `task:<task-id>` (recommended) |
| `metadata` | the structured object below |
| content | short human summary; may also be JSON or `Key: value` markdown for legacy readers |

## `tracker.checkpoint/v1`

All fields are optional except `task_id` and `status` for a usable checkpoint.

| Field | Type | Meaning |
| --- | --- | --- |
| `schema` | string | `tracker.checkpoint/v1` |
| `schema_version` | integer | `1` |
| `task_id` | string | Tracker task id this checkpoint belongs to |
| `project` | string | Project slug; used for grouping |
| `plan` | string | Plan document path/slug |
| `repo` | string | `owner/name` or URL |
| `branch` | string | Git branch |
| `pr` | string | Pull request URL or number |
| `commit` | string | Commit SHA (short or full) |
| `milestone` | string | Milestone/phase name |
| `depends_on` | string[] | Task ids or external refs this work waits on |
| `actor` | string | Agent/human that wrote the checkpoint |
| `session` | string | Agent session/run id |
| `status` | string | `running`, `blocked`, `interrupted`, `queued`, `done`, `failed`, `unknown` |
| `checkpoint_seq` | integer | Monotonic per task; defaults to the document version |
| `checkpoint_at` | RFC3339 | When the evidence was recorded |
| `evidence` | array | Strings or `{kind, ref, summary, at}` proofs |
| `tests` | array | Same shape as evidence, for test/verification results |
| `blocker` | string or object | `{code, summary, ref, since}`; presence means blocked |
| `next_action` | string | The single next step |
| `next_actor` | string | Who must act next: `you`, `reviewer`, or an agent name |
| `current_step` | string | What is happening now, or the reason for waiting |
| `summary` | string | Latest meaningful progress (what changed or was verified) |
| `files` | string[] | Files changed |
| `notes` | string | Free-form human note |

Example (fictional data):

```json
{
  "schema": "tracker.checkpoint/v1",
  "schema_version": 1,
  "task_id": "11111111-1111-4111-8111-111111111111",
  "project": "demo",
  "plan": "plans/demo.md",
  "repo": "example/demo",
  "branch": "feat/demo",
  "pr": "https://example.invalid/pull/7",
  "commit": "deadbee",
  "milestone": "M1",
  "depends_on": ["22222222-2222-4222-8222-222222222222"],
  "actor": "example-agent",
  "session": "ses_example",
  "status": "running",
  "checkpoint_seq": 3,
  "checkpoint_at": "2026-01-02T03:04:05Z",
  "evidence": [
    {"kind": "commit", "ref": "deadbee", "summary": "dashboard backend"},
    {"kind": "test", "summary": "go test ./... passes"}
  ],
  "blocker": null,
  "next_action": "wire the dashboard UI"
}
```

## Legacy compatibility

Readers accept, in addition to v1 metadata:

- a bare JSON object in the document body, or a fenced ```` ```json ```` block;
- markdown `Key: value` lines, optional bullets/headings, and values collected
  from following bullet lists (`Evidence:`, `Depends on:`, …);
- aliases such as `state`/`phase` for status, `task` for `task_id`,
  `blocked_by` for dependencies or blocker, `next`/`next_step` for the next
  action, `agent` for actor, `session_id` for session;
- task id discovery from a `task:<id>` tag or a UUID in the slug;
- task payload/result shapes with wrapper objects (`task`, `context`, `git`,
  `result`, …) and string/array/object evidence.

Unknown fields are ignored. A checkpoint without a task id is still listed as a
document but cannot be joined to a task; the dashboard reports a parse warning
instead of guessing.

## Status vocabulary

Declared checkpoint status is normalised:

| Input examples | Normalised |
| --- | --- |
| `running`, `in_progress`, `working`, `active` | `running` |
| `blocked`, `waiting`, `needs_input`, `paused` | `blocked` |
| `interrupted`, `crashed`, `aborted`, `cancelled` | `interrupted` |
| `awaiting_review`, `review`, `pending_review` | `awaiting_review` |
| `awaiting_approval`, `pending_approval`, `needs_approval` | `awaiting_approval` |
| `done`, `complete`, `success`, `merged` | `done` |
| `failed`, `error` | `failed` |
| `queued`, `open`, `pending`, `todo` | `queued` |
| anything unrecognised | `unknown` |

The dashboard's task status is derived from the native queue row, the latest
checkpoint, the task result and the claim expiry. See
[`agent-checkpoint-convention.md`](agent-checkpoint-convention.md).

`claimed` is deliberately **not** an alias for `running`. A checkpoint that
declares only "claimed" normalises to `unknown`, and a claimed task stays
`unknown` until there is a fresh running checkpoint.

`awaiting_review` and `awaiting_approval` are intentional waits, not staleness:
a reviewer or the user must act. A blocker code of `review`/`approval` maps to
the same states for old checkpoints, while every other blocker code remains a
genuine `blocked` condition. The dashboard exposes `next_actor`,
`current_step` and `summary` so a reader can tell what changed, what is
happening, what is next and who must act without opening the session.

### Superseded terminal failures

A checkpoint may record that an earlier failed task was resolved by other work:

```json
{
  "status": "done",
  "resolution": "superseded",
  "superseded_by": "44444444-4444-4444-8444-444444444444"
}
```

These are ordinary v1 metadata fields; no schema or migration changes. The
dashboard keeps the native `failed` row and its result/history untouched and
derives `superseded` only when all of the following hold: the row is natively
`failed`, the latest checkpoint is `done` with `resolution: superseded`, and
`superseded_by` names a different task that is visible in the same workspace
and derived `done`. Anything weaker (no resolution, a non-done checkpoint, a
missing/failed/unfinished replacement, or a replacement in another workspace)
stays `failed`. `superseded` is not `done`: it is terminal for next-action and
dependency purposes, it is filterable, and it produces no notification.

`checkpoint_at` is strongly recommended. If it is missing, the reader falls
back to the document's `updated_at` only for display/ordering and marks the
checkpoint `at_synthesized`; it cannot be used to prove freshness, because a
metadata-only patch also moves `updated_at`.

`checkpoint_seq` is likewise recommended. When it is missing, the document
version is used only within that document and the checkpoint is marked
`seq_synthesized`; the reader orders across documents by time instead.

The dashboard's "checkpoint documents" count is the number of checkpoint
documents, not the number of writes. A document's full history is its
`document_revisions` (shown as "Checkpoint revisions" in task drill-down).
