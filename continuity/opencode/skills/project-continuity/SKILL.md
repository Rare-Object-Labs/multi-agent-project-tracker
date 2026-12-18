---
name: Project continuity
description: Use for startup, incremental checkpoints and recovery on a Tracker task in a project that opts in with .opencode/continuity.json. Trigger when beginning or resuming work, after commits/tests/blockers, or before stopping.
---

# Project continuity

This project opts in through `.opencode/continuity.json`. Only use the Tracker
settings configured for this project; do not copy them into unrelated projects.

## Startup (before claiming or editing)

1. Read the assigned task with `get_task` and its plan document.
2. Read the latest checkpoint at `checkpoints/<project>/<task-id>` and the
   project/actor context.
3. Compare the checkpoint, claim expiry and actual Git state
   (`git status -sb`, `git log -1 --oneline`). A claim is not proof of life.
4. Claim only the task explicitly assigned to you.
5. Run:

   ```bash
   node .opencode/continuity/bin/continuity.mjs start --next "<first next action>"
   ```

   The local guard reads the actual checkpoint and blocks edits when it is
   missing, not `running`, stale (default 30 minutes) or older than the last
   test run. If a previous attempt was `interrupted` or `stale`, say what you
   verified in the evidence.

## During work

After each meaningful step (commit, test run, blocker, decision):

```bash
node .opencode/continuity/bin/continuity.mjs checkpoint \
  --status running \
  --evidence "commit abc1234: ..." \
  --test "node --test -> 22 pass" \
  --next "<single next step>"
```

- Use `--status blocked --blocker "<code>: <summary>"` only for a genuine unresolved dependency.
- Use `awaiting_review` when a reviewer must inspect finished work and
  `awaiting_approval` when the user must authorize a specific action; include
  the owner in `next_actor` and the wait reason in `current_step`.
- Every checkpoint should carry a meaningful `summary`, the session, and the exact verification evidence.
- Use exact commands and outcomes, not assertions.
- At least every half of the staleness window (default 15 minutes), and always
  before yielding.
- Never leave a stale `running` checkpoint when stopping.

## Recovery

Re-read the task and checkpoint, reconcile with Git, re-claim only if the claim
expired, then append a `running` checkpoint with a recovery note. Never reuse an
old claim as proof and never delete another actor's history.

## Stop without handoff

Do not complete the task and do not write a handoff prompt. Leave a durable
checkpoint with a high-level next action; the next agent reconstructs from
Tracker and Git:

```bash
node .opencode/continuity/bin/continuity.mjs stop \
  --status interrupted \
  --next "resume from the plan, task and Git state" \
  --note "<what is durably true>"
```

Then verify the checkpoint with `get_doc` and stop.

## Hygiene

No secrets, tokens, credentials, customer data or private URLs in checkpoints.
The token stays in the external file referenced by the config.
