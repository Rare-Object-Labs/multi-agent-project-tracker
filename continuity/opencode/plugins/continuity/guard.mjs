// Pure enforcement logic for the continuity OpenCode plugin.
// Kept separate from the plugin entrypoint so it can be unit-tested without a
// running OpenCode server.

export const MUTATING_TOOLS = new Set(["edit", "write", "patch"]);

const TEST_COMMAND = /(^|[\s;&|])(go test|npm test|npm run test|node --test|pytest|cargo test|make test|dotnet test|bun test)([\s;&|]|$)/;
const CHECKPOINT_COMMAND = /(^|[\s;&|])(node\s+)?\S*continuity(\.mjs)?\s+(start|checkpoint|stop)([\s;&|]|$)/;
const CHECKPOINT_TOOL = /(create_doc|update_doc|retag_doc|add_folio_file)/;

// Shell commands that commonly write the working tree. Redirection is matched
// only when it is a real file redirect (not 2>&1 / >&2).
const WRITE_SHELL = new RegExp(
  [
    "(^|[\\s;&|])(rm|rmdir|del|erase|mv|move|cp|copy|mkdir|touch|chmod|chown|tee)([\\s;&|]|$)",
    "(?<![0-9&])>{1,2}(?!&)",
    "\\b(Set-Content|Add-Content|Out-File|Tee-Object|Clear-Content)\\b",
    "\\bsed\\s+-i\\b",
    "\\bgit\\s+(add|commit|push|merge|rebase|reset|checkout|switch|clean|stash)\\b",
    "\\bnpm\\s+(install|ci)\\b",
    "\\bgo\\s+(build|generate)\\b",
  ].join("|"),
  "i",
);

export function isTestCommand(command) {
  return TEST_COMMAND.test(String(command ?? ""));
}

export function isCheckpointCommand(command) {
  return CHECKPOINT_COMMAND.test(String(command ?? ""));
}

export function isCheckpointTool(tool) {
  return CHECKPOINT_TOOL.test(String(tool ?? ""));
}

export function isWriteLikeShell(command) {
  return WRITE_SHELL.test(String(command ?? ""));
}

export function initialState() {
  return { started: false, checkpointed: false, dirtySinceCheckpoint: false, lastEvent: null };
}

// Legacy in-memory state machine (kept for the simple guard tests).
export function beforeEdit(state) {
  if (!state.started || !state.checkpointed) {
    return {
      allow: false,
      message:
        "[continuity] No checkpoint yet in this session. Run `continuity start` (or the continuity-start command) before editing files.",
    };
  }
  if (state.dirtySinceCheckpoint) {
    return {
      allow: false,
      message:
        "[continuity] Tests ran since the last checkpoint. Run `continuity checkpoint` with the exact command and outcome before further edits.",
    };
  }
  return { allow: true, message: "" };
}

export function afterTool(state, { tool, command } = {}) {
  if (isCheckpointCommand(command) || isCheckpointTool(tool)) {
    state.started = true;
    state.checkpointed = true;
    state.dirtySinceCheckpoint = false;
    state.lastEvent = "checkpoint";
    return { note: "" };
  }
  if (isTestCommand(command)) {
    state.dirtySinceCheckpoint = true;
    state.lastEvent = "test";
    return {
      note: "[continuity] Test command finished. Write a checkpoint with the exact command and outcome before continuing.",
    };
  }
  state.lastEvent = tool ?? null;
  return { note: "" };
}

// Checkpoint-derived decision used by the plugin. A checkpoint is only usable
// as proof when it exists, is running, has a real timestamp, is fresh, and is
// newer than the last test run.
export function decideEdit({
  checkpoint,
  now = Date.now(),
  staleAfterMs = 30 * 60 * 1000,
  requiresNewAfterTest = false,
  seqAtLastTest = 0,
} = {}) {
  if (!checkpoint) {
    return {
      allow: false,
      reason: "missing",
      message:
        "[continuity] No checkpoint found for this task. Run the continuity start command before editing files.",
    };
  }
  const seq = Number(checkpoint.seq ?? 0);
  const status = String(checkpoint.status ?? "unknown");
  if (status !== "running") {
    return {
      allow: false,
      reason: "status",
      message: `[continuity] Latest checkpoint status is "${status}", not running. Write a fresh running checkpoint before editing.`,
    };
  }
  const at = Date.parse(String(checkpoint.at ?? ""));
  if (!Number.isFinite(at)) {
    return {
      allow: false,
      reason: "no-timestamp",
      message:
        "[continuity] Latest checkpoint has no usable checkpoint_at, so freshness cannot be proven. Write a new checkpoint.",
    };
  }
  const age = now - at;
  if (age > staleAfterMs) {
    return {
      allow: false,
      reason: "stale",
      message: `[continuity] Latest checkpoint is stale (${Math.round(age / 60000)} minutes old). Write a new checkpoint before editing.`,
    };
  }
  if (requiresNewAfterTest && seq <= Number(seqAtLastTest ?? 0)) {
    return {
      allow: false,
      reason: "test-not-checkpointed",
      message:
        "[continuity] Tests ran since the last checkpoint. Write a checkpoint with the exact test outcome before editing.",
    };
  }
  return { allow: true, reason: "fresh", message: "" };
}

export function parseCheckpointDoc(doc) {
  if (!doc || typeof doc !== "object") return null;
  const document = doc.document ?? doc;
  if (!document || typeof document !== "object") return null;
  const metadata = document.metadata ?? {};
  return {
    seq: Number(metadata.checkpoint_seq ?? document.version ?? 0),
    status: String(metadata.status ?? "unknown"),
    at: metadata.checkpoint_at ?? "",
    task_id: metadata.task_id ?? "",
    version: Number(document.version ?? 0),
  };
}
