# Project continuity (opt-in)

A reusable, **opt-in, project-scoped** startup and incremental checkpoint
workflow for OpenCode agents working on Tracker tasks.

Nothing here activates globally: a project must contain
`.opencode/continuity.json`. Unrelated business projects keep their own
configuration and never inherit a personal Tracker setup.

## What it does

- **Startup**: read the task, its plan, the latest checkpoint, the project and
  the actor view before editing.
- **Incremental checkpoints**: one versioned `tracker.checkpoint/v1` document per
  task at `checkpoints/<project>/<task-id>`, written before work, after each
  meaningful step and before yielding.
- **Recovery**: a fresh `running` checkpoint after an `interrupted`/`stale`
  attempt; claims are never treated as proof of life.
- **Stop without handoff**: end mid-project with a durable checkpoint and a
  high-level `next_action`; the next agent reconstructs from Tracker + Git.
- **Local enforcement**: an OpenCode V2 plugin verifies the *actual* checkpoint
  through Tracker before file edits. It denies when the checkpoint is missing,
  not `running`, stale, or older than the last test run. It also inspects
  write-like shell commands. Projects without the opt-in marker are untouched.

## Enforcement evidence (OpenCode v2.4.2)

Proven with real `opencode run` sessions (free model, no paid Codex runs),
permission hook active:

| Case | Result |
| --- | --- |
| No checkpoint document | `write` denied: "No checkpoint found for this task" |
| Running checkpoint 121 min old | `write` denied: "Latest checkpoint is stale (121 minutes old)" |
| Fresh running checkpoint | `write` allowed; `hello.txt` created |
| Test ran, checkpoint unchanged | `write` denied: "Tests ran since the last checkpoint" |
| New checkpoint written (seq 2) | retry `write` allowed; file created |

The decision logic is also covered by unit tests. Remaining limitations: the
shell check is a heuristic (an unusual interpreter one-liner can still write
files), and the guard is a workflow guardrail, not a security boundary against a
deliberately malicious agent.

## Layout

```text
continuity/
├── bin/continuity.mjs          # CLI: start | checkpoint | stop | show
├── lib/                        # checkpoint metadata, MCP client, config
├── test/                       # node --test focused tests
├── codex/                      # project-scoped Codex actor launcher
└── opencode/
    ├── opencode.jsonc.example  # project-scoped config snippet
    ├── continuity.json.example
    ├── instructions/continuity.md
    ├── skills/project-continuity/SKILL.md
    ├── commands/continuity-*.md
    └── plugins/continuity/     # opt-in guard (index, guard, tracker)
```

## Install in one project (opt-in)

From the project root, with `$src` pointing at this directory:

```powershell
$src = 'C:/Code/Projects/APP-ProjectTracker/continuity'
$project = (Get-Location).Path
New-Item -ItemType Directory -Force "$project/.opencode/continuity","$project/.opencode/plugins","$project/.opencode/skills","$project/.opencode/commands" | Out-Null
Copy-Item -Recurse -Force "$src/bin","$src/lib" "$project/.opencode/continuity/"
Copy-Item -Recurse -Force "$src/opencode/plugins/continuity" "$project/.opencode/plugins/"
Copy-Item -Recurse -Force "$src/opencode/skills/project-continuity" "$project/.opencode/skills/"
Copy-Item -Force "$src/opencode/commands/"*.md "$project/.opencode/commands/"
Copy-Item -Force "$src/opencode/instructions/continuity.md" "$project/.opencode/continuity/instructions.md"
Copy-Item -Force "$src/opencode/continuity.json.example" "$project/.opencode/continuity.json"
```

Then:

1. Edit `.opencode/continuity.json` (project, task id, plan, repo, tracker URL).
2. Merge the `instructions` and `mcp.servers.tracker` entries from
   `opencode.jsonc.example` into the project's existing
   `.opencode/opencode.jsonc`. Inspect first; do not overwrite unrelated
   settings. Plugins under `.opencode/plugins/` are discovered automatically.
3. Set `tracker_url` to the Tracker instance actually configured for the
   project. `http://127.0.0.1:8770` only works on the Tracker host.

`.opencode/continuity.json` is the opt-in marker. Add it to `.gitignore` when the
task id is environment-specific; commit the example instead.

## Configuration

```json
{
  "enabled": true,
  "project": "my-project",
  "task_id": "00000000-0000-4000-8000-000000000000",
  "plan": "plans/my-project/plan.md",
  "repo": "owner/name",
  "milestone": "M1",
  "tracker_url": "http://127.0.0.1:8770",
  "token_file": "~/.secrets/tracker-token",
  "actor": "opencode-agent",
  "stale_after_minutes": 30
}
```

`token_file` is a path, never the token. Credentials stay outside the
repository. The OpenCode MCP config uses the equivalent
`"Authorization": "Bearer {file:~/.secrets/tracker-token}"` substitution.

For an unrestricted token, set `"workspace": "work"` in
`.opencode/continuity.json` to route checkpoint reads and writes and guard
lookups to `work`. Direct Tracker calls must select the same workspace. Add
`"X-Workspace": "work"` to the project MCP connection headers, or pass
`workspace: "work"` on each scoped Tracker call.

For a workspace-scoped token, use that same token in the project MCP connection
and `token_file`. Omit the workspace setting, header, and per-call argument.
Tracker rejects per-call workspace overrides for restricted tokens. Existing
projects with no workspace setting continue to use their token or server default.

## Usage

```bash
continuity start      --next "implement the first behavior"
continuity checkpoint --test "node --test -> 34 pass" --evidence "commit abc1234"
continuity stop       --status interrupted --next "resume from plan and Git state"
continuity show
continuity resume     --include-plan   # compact task resume context from the MCP resume_task tool
# optional: --since <cursor>, --max-chars N, --max-bytes N, --event-limit N
```

Each write is a new document version (Tracker MCP `update_doc` + `retag_doc` for
an existing checkpoint, `create_doc` for the first). `checkpoint_seq` is
monotonic. The CLI never prints the token.

Actor precedence is scoped and explicit: `--actor`, then `CONTINUITY_ACTOR`,
then project `continuity.json` `actor`, then legacy `TRACKER_ACTOR`, then
`opencode-agent`. See `codex/README.md` for future Codex attribution
(`codex-agent`) without rewriting historical records.

## Tests

```bash
cd continuity && npm test
```

The continuity suite runs in GitHub CI. It covers metadata normalization,
checkpoint sequence increments, MCP workspace selection and errors, opt-in
configuration and actor precedence, and guard decisions for missing, stale,
non-running, pre-test, and fresh checkpoints.

## Scope and non-goals

- No infrastructure, container, hosting or credential changes.
- No hidden automatic Tracker writes: the agent runs the CLI and records real
  evidence.
- The plugin enforces locally; it does not claim that a task is alive. The
  dashboard derives liveness from fresh checkpoints.
