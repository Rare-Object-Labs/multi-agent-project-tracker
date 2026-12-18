# Project continuity

This project opts into the Tracker continuity workflow. It applies only here:
`.opencode/continuity.json` is the marker.

## Startup, before claiming or editing

1. Read the assigned task (`get_task`) and its plan document.
2. Read the latest checkpoint for the task (`checkpoints/<project>/<task-id>`).
3. Read the project context and the actor view.
4. Compare the checkpoint, claim expiry and actual Git state. A claim is not
   proof that anything is running.
5. If a previous attempt was `interrupted` or `stale`, write a fresh `running`
   checkpoint with a recovery note before doing work.
6. Run `continuity start` (or the `continuity-start` command) so the local guard
   permits edits. The guard reads the actual checkpoint and denies a missing,
   non-running, stale (default 30 minutes) or pre-test checkpoint.

## While working

Write a checkpoint:

- when starting (claim + first evidence),
- after each meaningful step (commit, test run, blocker, decision),
- at least every `CHECKPOINT_STALE_AFTER / 2` while running (default 15 minutes),
- before yielding and on every status change.

Use real evidence: exact commands and outcomes, commit SHAs, file paths, PR
links. Separate what was observed from what is planned.

Every checkpoint should also say what actually changed (`summary`), what is
happening now or why you are waiting (`current_step`), what is next and who owns
it (`next_action`, `next_actor`), and the session. Use `awaiting_review` or
`awaiting_approval` for human handoffs, `blocked` only for genuine unresolved
dependencies, and never leave a stale `running` checkpoint when stopping.

## Blockers and recovery

Set `status: "blocked"` and a `blocker` as soon as work cannot proceed; clear it
in the next checkpoint with the resolution as evidence. After a crash or
handoff, re-read the task and checkpoint, reconcile with Git, re-claim only if
the claim expired, and append a recovery checkpoint. Never delete another
actor's checkpoint history.

## Stopping

Checkpoint before stopping. Do not write a handoff prompt: the next agent
retrieves the plan, tasks, checkpoint and Git state itself. Keep `next_action`
high-level and point at the exact document or command when one is needed.

## Hygiene

No secrets, tokens, credentials, customer data or private URLs in checkpoints.
Keep the body short and the metadata structured. Always send `X-Actor`.
