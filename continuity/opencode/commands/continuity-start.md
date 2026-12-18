---
description: Claim the assigned task and write the first continuity checkpoint
---

Start continuity for the assigned task. Do not edit files yet.

1. Read `.opencode/continuity.json` and fetch the task and plan from Tracker.
2. If the task is unclaimed, claim it as the configured actor. Never claim work assigned to another agent.
3. Run:

   `node .opencode/continuity/bin/continuity.mjs start --next "<first next action>"`

4. Confirm the checkpoint was written. Only then begin work.

Extra context: $ARGUMENTS
