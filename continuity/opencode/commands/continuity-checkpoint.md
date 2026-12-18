---
description: Write an incremental continuity checkpoint with observed evidence
---

Write the next checkpoint for the current task using only observed evidence.

Run:

`node .opencode/continuity/bin/continuity.mjs checkpoint --status running --evidence "<what happened>" --test "<exact command -> outcome>" --next "<next action>"`

- Blocked: `--status blocked --blocker "<code>: <summary>"`
- Interrupted: `--status interrupted`
- Include commit SHAs, exact test commands and file paths when they exist.

Extra context: $ARGUMENTS
