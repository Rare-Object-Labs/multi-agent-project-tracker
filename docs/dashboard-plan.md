# Project dashboard plan

Status: implemented in this branch. This document is the repo-side plan; the
delegated Tracker task/plan documents could not be read because the Tracker API
in this environment rejected the available token (401).

## Goal

Give humans and agents one evidence-based view of projects, tasks, agents and
documents without adding a second source of truth. The dashboard is a
read-only projection over the data Tracker already stores:

- documents (including versioned checkpoint documents),
- the task queue (payload, result, native status, claims),
- actors,
- the change feed.

## Non-goals

- No new tables, columns, indexes or migrations.
- No deployment in this change. A deploy needs a verified backup and a tested
  rollback first (see "Rollout" below).
- No secrets, tokens, customer data or real project data in the repository.
- No dependency on organisation-level CI secrets.

## Architecture

```
checkpoint docs ─┐
task payload/result ├─► dashboard.go (normalise + derive) ─► dashboard_http.go (REST)
actors ─┤                                                   └► web/index.html (UI)
change feed ─┘
```

`dashboard.go` is pure projection/parsing logic plus two bounded read-only
event queries. `dashboard_http.go` exposes it under `/dashboard/*` through the
same `auth` middleware (bearer token, actor, workspace RLS) as every other
route. The embedded UI gains a `📊 dashboard` entry and a hash route
`#/dashboard/...`; document links still open the normal doc viewer.

Known limitation: every request rebuilds the projection (tasks, checkpoint
docs, actors, recent events). That is intentional for correctness and fine at
personal-workspace scale; a short-lived cache is a later optimisation, not a
correctness requirement.

## Checkpoint model

Checkpoints are ordinary documents:

- `kind=checkpoint`
- tags: `checkpoint`, `project:<slug>`, `task:<task-id>` (recommended)
- slug: `checkpoints/<project>/<task-id>` (one versioned doc per task), or any
  slug for legacy docs
- `metadata` carries the structured payload; the document body is the human
  summary. Every update creates a new document version, so history is free.

The schema is versioned (`tracker.checkpoint/v1`) and documented in
[`checkpoint-schema.md`](checkpoint-schema.md). Legacy checkpoints are read from
metadata or from markdown/JSON content and normalised into the same shape.
There is no schema migration because there is no schema.

## Status trust model

Native task status is not enough:

- `open` → `queued`
- `done` / `failed` → `done` / `failed`
- `claimed` is a reservation, **not proof of running**
- a fresh running checkpoint is required for `running`
- an explicit blocker → `blocked`
- an explicit interrupted checkpoint, or a terminal result/checkpoint on a
  still-claimed row → `interrupted`
- an expired claim, or an old checkpoint → `stale`
- claimed with no usable evidence → `unknown`
- a failed row whose canonical checkpoint explicitly says
  `resolution: superseded` → `superseded`, but only when that checkpoint is
  `done` and its `superseded_by` task is present in the same workspace and
  derived `done`. The raw failed row, result and checkpoint history are kept;
  any weaker evidence stays `failed`.

The thresholds are `TASK_CLAIM_TTL` (default `1h`) and
`CHECKPOINT_STALE_AFTER` (default `30m`).

## API

All routes are `GET`, workspace-scoped and auth-wrapped:

- `/dashboard/overview`
- `/dashboard/projects` and `/dashboard/projects/{project}`
- `/dashboard/tasks` and `/dashboard/tasks/{id}`
- `/dashboard/agents` and `/dashboard/agents/{name}`
- `/dashboard/documents`
- `/dashboard/checkpoints`

Filters are limited to known query parameters; unknown parameters return 400,
matching the change-feed API.

## UI

Overview, Projects, Tasks, Agents and Documents tabs, with drill-down into a
project, task or agent. Tables show derived status, native status, project,
actor/session, latest checkpoint age, blocker and next action. Checkpoint
documents link to the existing document viewer for revision history.

## Tests

- Unit: checkpoint metadata v1, legacy markdown, legacy JSON fence, nested task
  payloads, duplicate markdown keys, and the full derived-status matrix
  (including "claimed without checkpoint is unknown").
- DB-backed: real REST handlers against the throwaway Postgres from
  `scripts/test.sh`, covering running → blocked transitions and the
  stale/unknown distinction.

## Rollout

Not deployed by this change. Before deploying:

1. Take and verify a Tracker backup (`scripts/backup.sh`).
2. Test restore into a scratch database and verify document/task/event counts.
3. Build the image from the reviewed commit and run the smoke test.
4. Keep the previous image tag pinned so rollback is a one-line image change.

## Open blockers

- Tracker API access: the configured endpoint answered `healthz`, but the
  available bearer token returned 401, so the delegated plan/task could not be
  read and checkpoints could not be written there.
- Docker was not running in the authoring environment, so DB-backed tests were
  compiled but skipped; they run under `scripts/test.sh --docker` in CI.
