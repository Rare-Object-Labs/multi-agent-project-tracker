---
description: Stop mid-project with a durable checkpoint and no handoff prompt
---

Stop after a durable checkpoint. Do not complete the task and do not write a handoff prompt.

Run:

`node .opencode/continuity/bin/continuity.mjs stop --status interrupted --next "<high-level next action>" --note "<what is durably true>"`

Then verify the checkpoint document with Tracker `get_doc` and stop.

Extra context: $ARGUMENTS
