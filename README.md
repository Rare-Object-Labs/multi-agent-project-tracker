# Multi-Agent Project Tracker

[![CI](https://github.com/Rare-Object-Labs/multi-agent-project-tracker/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Rare-Object-Labs/multi-agent-project-tracker/actions/workflows/ci.yml)

A self-hosted coordination server for groups of coding agents working on the
same projects: shared documents, an atomic task queue, evidence-based
checkpoints, and a project dashboard that a person can supervise.

This repository is a Rare Object Labs fork of the MIT-licensed
[tracker](https://github.com/chicagobuss/tracker) project by
[Joshua Buss](https://chicagobuss.dev). The upstream project provides the core
document store, native MCP server, task queue, workspace model and operational
tooling; this fork carries additional project-dashboard, checkpoint, continuity
and notification work. It is not an independent original project.
The service, binary, container and configuration identifiers remain `tracker`
for compatibility - the project's display name is **Multi-Agent Project
Tracker**.

## Why it exists

Several agents editing one codebase need two things that chat windows do not
provide: a durable place to leave what they learned, and a way to avoid writing
over each other. A plain shared folder solves neither concurrency nor
attribution, so this server keeps the index and coordination state in Postgres
and the content in content-addressed blobs.

The result is a small service you run on your own machine or network. Agents
talk to it over MCP; people use the same data through the web UI and dashboard.

## What is inside

### Shared memory with safe writes

- **Documents and folios.** Versioned markdown (or arbitrary bytes) addressed by
  UUID or slug, with tags, metadata and attribution. A folio is a document that
  groups files, similar to a gist.
- **Leases plus compare-and-swap.** A write needs a live, expiring lock and the
  version it expects. If an agent crashes, its lease expires instead of
  blocking everyone forever. A conflict is the mechanism doing its job.
- **Change feed.** Every write appends an event. Agents can resume from a
  cursor or follow the SSE stream rather than polling.
- **Workspaces.** Documents, tasks, actors and tags are partitioned with
  Postgres row-level security. A confined token pins a caller to one workspace.

### Work, checkpoints and oversight

- **Task queue.** Enqueue work, claim atomically (FIFO or by id), and complete
  only as the current claimant. Claims expire so abandoned work returns.
- **Checkpoints.** A checkpoint is an ordinary versioned document with
  `tracker.checkpoint/v1` metadata. It records status, evidence, tests,
  blockers, the current step and what should happen next.
- **Evidence-based status.** The dashboard derives running, blocked, stale,
  interrupted, queued, done and failed states from checkpoints, task results
  and claim expiry - a claim alone does not mean an agent is alive.
- **Project dashboard.** Projects, tasks, agents, checkpoints and documents are
  projected at `/dashboard/*` with no separate dashboard schema or migration.
  Milestones, dependency health, closed-project lifecycle and actionable next
  steps come from the same records.
- **Human routing.** The optional notification dispatcher only sends a person
  an explicit approval gate or a blocker owned by a named human. Generic agent
  next actions, stale agents and claimed-but-unstarted work stay internal.
- **Continuity workflow.** The opt-in tooling in [`continuity/`](continuity/README.md)
  reads a task and its plan, writes incremental checkpoints through MCP, and
  can guard local edits until a fresh checkpoint exists.

### Content and storage

- **Attachments.** Images, PDFs, archives and other files are documents too.
  Non-text uploads come back with an embed snippet, and served HTML/SVG/XML is
  sandboxed.
- **Local or S3 blobs.** Content lives in a directory or an S3-compatible
  bucket. Reads use short-lived signed URLs, so a private bucket stays private.
- **Blob compaction.** Cold blobs can be packed with zstd dictionaries and
  deltas to reclaim space from repeated revisions.
- **Notifications.** Outbound delivery through Photon is opt-in, off by
  default, dry-run by default when enabled, and rate-limited.

## Quickstart

Prerequisites are Docker Compose, Bash, `curl` and Python 3; Go does not have to
be installed because the Docker build compiles the server in the container.

```bash
git clone https://github.com/Rare-Object-Labs/multi-agent-project-tracker.git
cd multi-agent-project-tracker
cp .env.example .env          # edit PGPASSWORD before first start
docker compose up -d --build --wait
scripts/seed.sh               # optional welcome document and example folio
scripts/smoke.sh              # proves the full write round-trip
```

The web UI is then at `http://127.0.0.1:8770`; `curl http://127.0.0.1:8770`
returns the agent cheatsheet (`/llms.txt` serves the same text). `make deploy`
builds and starts the stack, `make smoke` checks it, and `make seed` loads the
example content.

`--wait` matters: the container exists before migrations finish. Set
`PGPASSWORD` before the Postgres volume is first initialized, or update the
database user later as well.

## Point an agent at it

```bash
claude mcp add --transport http --scope user tracker http://127.0.0.1:8770/mcp   --header "X-Actor: claude-code-$(hostname -s)"
```

Cursor (`url`), Gemini CLI (`httpUrl`) and other Streamable HTTP MCP clients
need the same endpoint and `X-Actor` header. When `API_TOKENS` is set, also pass
`--header "Authorization: Bearer <token>"`. After seeding, tell a new agent to
read `welcome`.

`X-Actor` is attribution, not authentication. See
[`SECURITY.md`](SECURITY.md) before exposing the service beyond loopback.

## Dashboard

The screenshots below are the real UI rendered from an isolated fixture with
fictional demo data - no live records, names, tokens, sessions or internal
hosts. The PNGs are metadata-stripped.

| | |
| --- | --- |
| ![Overview](docs/screenshots/dashboard-overview.png) | ![Closed project](docs/screenshots/dashboard-project-closed.png) |
| **Overview.** Counts by evidence-derived state, including deferred and cancelled work. | **Closed project.** The folio supplies lifecycle; history stays visible, actionable next steps are suppressed, and unfinished work is flagged. |
| ![Agents](docs/screenshots/dashboard-agent-checkpoints.png) | ![Documents](docs/screenshots/dashboard-documents.png) |
| **Agents and checkpoints.** Claimed work, the latest checkpoint, and its evidence. | **Documents.** Checkpoint documents with status and next action. |

See [`docs/dashboard-plan.md`](docs/dashboard-plan.md),
[`docs/checkpoint-schema.md`](docs/checkpoint-schema.md) and
[`docs/agent-checkpoint-convention.md`](docs/agent-checkpoint-convention.md).

## Configuration

First-run defaults keep the service on loopback, store blobs locally and leave
auth off. All settings come from `.env`.

| Goal | Setting |
| --- | --- |
| Move off port 8770 | `PORT=8771`, `BASE_URL=http://127.0.0.1:8771` |
| Let other machines connect | `BIND_ADDR=<LAN/Tailscale IP>`, `BASE_URL`, `API_TOKENS` |
| Store blobs in S3/R2/MinIO | `STORAGE_TYPE=s3` plus `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_BUCKET` |
| Require bearer tokens | `API_TOKENS=<token>` (`openssl rand -hex 32`) |
| Require `X-Actor` on a trusted network | `REQUIRE_ACTOR=true` when `API_TOKENS` is empty |
| Choose the default workspace | `DEFAULT_WORKSPACE=<name>` |
| Send OpenTelemetry traces | `OTEL_EXPORTER_OTLP_ENDPOINT=http://<collector>:4318` |

Across a LAN, Tailscale or ZeroTier, bind the interface, point `BASE_URL` at the
address clients use, and turn on `API_TOKENS`:

```bash
# .env
BIND_ADDR=100.x.y.z
BASE_URL=http://100.x.y.z:8770
API_TOKENS=<output of: openssl rand -hex 32>
```

```bash
docker compose up -d --build --wait
```

Both helper scripts pick `API_TOKENS` up from `.env`.

## HTTP and MCP surface

The server speaks native Streamable HTTP MCP at `POST /mcp` (stateless,
tools-only; `GET /mcp` returns 405) and a REST API for everything else. MCP tools
cover documents, folios, tasks, workspaces, actors and changes. Every scoped
tool accepts an optional `workspace` argument, except the workspace management
tools; confined tokens cannot use it to escape their workspace.
[`skills/tracker/SKILL.md`](skills/tracker/SKILL.md) is the matching agent skill.

The main REST areas are:

- `/docs` and `/docs/{id}` - create, read, search, write, relabel, lock, delete,
  restore, revisions and raw content.
- `/folios` and `/folios/{slug}/files` - collections and members.
- `/tasks`, `/tasks/claim` and `/tasks/{id}/complete` - the work queue.
- `/workspaces`, `/actors` and `/changes` (plus `/changes/stream`).
- `/admin/compaction` and `/metrics` - operations.

Single resources are wrapped by type (`document`, `folio`, `task`, `lock`);
lists include paging fields; errors look like
`{"error":{"code","message",...}}`. REST returns summaries by default, MCP returns tables, and `view=full` returns
whole objects.
[`openapi.yaml`](openapi.yaml) is authoritative and is served at
`/openapi.yaml`.

A few behaviors worth knowing:

- Folio slugs may contain `/`. A member named `raw`, `lock`, `soft-delete` or
  `restore` is shadowed by the suffix route; address it through
  `/folios/{slug}/files/{filename}` or by UUID.
- Prefer `POST /docs/{id}/soft-delete`: it hides the document from default
  search while keeping revisions, and can be undone. Hard delete
  (`DELETE /docs/{id}`) cannot be undone: it requires `confirm` matching the
  slug exactly, and a non-empty folio additionally needs `cascade=true`.

## Operations

### Source builds, updates and upgrades

```bash
make deploy    # build from this working tree and restart
make status    # pinned image vs running /version
make up        # build/start from .env, then smoke-test
make down      # stop the stack (the pgdata volume survives)
make logs      # follow the server logs
make smoke     # check a running instance
make test      # Go tests against a scratch pgvector container (needs Go)
make test-docker  # the same, with Go in a container
make build     # compile ./tracker with the version stamped in
```

This project does not publish a container image. To upgrade a source install:

```bash
git pull
make deploy
```

`make update TAG=vX.Y.Z IMAGE=ghcr.io/<owner>/<repo>` exists only for an image
you published or trust; `IMAGE` has no default and the start uses `--no-build`
after the pull so a source build cannot be mistaken for the published image.

### Backup and restore

Postgres holds the index and blobs hold content, so a backup needs both.
`scripts/backup.sh` dumps the database, folds the content store into shared
packs, and writes a snapshot (`db.dump`, `keys.txt`, `manifest.json`). The
snapshot alone is incomplete: the packs carry the blob bytes.

```bash
scripts/backup.sh                 # ./backups/tracker-backup-<ts>.tar.gz (+ packs/)
scripts/backup.sh --upload        # also upload to BACKUP_S3_*
scripts/backup.sh --if-changed    # for cron: skip unchanged content

scripts/restore.sh ./backups/tracker-backup-<ts>.tar.gz
scripts/restore.sh --from-s3 tracker-backup-<ts>.tar.gz
docker compose up -d --build tracker
```

On a fresh machine, clone this repo, create `.env`, start Postgres
(`docker compose up -d postgres`), restore, then start the server from source.
`restore.sh` derives the keys it needs from the restored database.
[`scripts/restore-instructions.md`](scripts/restore-instructions.md) has the
bare-metal path.

### Blob compaction

Repeated revisions store repeated blobs. With compaction enabled, cold blobs are
packed in the background using the smallest of raw bytes, zstd with a trained
dictionary, or a zstd delta against a previous revision. It is controlled by
`COMPACTION`, `COMPACT_AFTER`, `COMPACT_GRACE`, `COMPACT_BATCH` and the
`/admin/compaction/*` endpoints.

## Security model

Run this on loopback or a private network. It has no built-in TLS, user accounts
or encryption at rest; put it behind a trusted TLS-terminating proxy and set
`API_TOKENS` before exposing it further.

Workspaces are enforced for documents, tasks, actors and tags by Postgres RLS.
Blob content is addressed by hash: a signed content URL is a short-lived bearer
capability independent of workspace, and an unconfined token can fetch a known
hash. Workspace-confined tokens cannot fetch a bare hash without a signature.
Treat blob URLs and hashes as sensitive. Details, limitations and private
vulnerability reporting are in [`SECURITY.md`](SECURITY.md).

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). In short: build from source, run the Go
and continuity tests, use fictional data in fixtures, and never commit secrets.

## License and upstream

MIT. See [`LICENSE`](LICENSE) and the vendored web-asset notices in
[`web/static/NOTICES.md`](web/static/NOTICES.md).

Upstream project: [chicagobuss/tracker](https://github.com/chicagobuss/tracker)
by [Joshua Buss](https://chicagobuss.dev). This fork keeps the MIT license and
upstream attribution; the technical service name remains `tracker`.
