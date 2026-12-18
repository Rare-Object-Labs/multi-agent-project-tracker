import test from "node:test";
import assert from "node:assert/strict";
import {
  afterTool,
  beforeEdit,
  decideEdit,
  initialState,
  isCheckpointCommand,
  isCheckpointTool,
  isTestCommand,
  isWriteLikeShell,
  parseCheckpointDoc,
} from "../opencode/plugins/continuity/guard.mjs";

test("recognizes test commands without matching ordinary text", () => {
  assert.equal(isTestCommand("node --test test/*.test.mjs"), true);
  assert.equal(isTestCommand("go test ./..."), true);
  assert.equal(isTestCommand("npm run test -- --watch=false"), true);
  assert.equal(isTestCommand("git status"), false);
  assert.equal(isTestCommand("echo 'node --test'"), false);
});

test("recognizes checkpoint commands and tools", () => {
  assert.equal(isCheckpointCommand("node bin/continuity.mjs start --next x"), true);
  assert.equal(isCheckpointCommand("continuity checkpoint --test 'node --test -> pass'"), true);
  assert.equal(isCheckpointCommand("git commit -m x"), false);
  assert.equal(isCheckpointTool("tracker_create_doc"), true);
  assert.equal(isCheckpointTool("read"), false);
});

test("blocks edits until a checkpoint has been written", () => {
  const state = initialState();
  assert.equal(beforeEdit(state).allow, false);
  afterTool(state, { command: "node bin/continuity.mjs start" });
  assert.equal(beforeEdit(state).allow, true);
});

test("a test run requires a new checkpoint before the next edit", () => {
  const state = initialState();
  afterTool(state, { command: "continuity start" });
  const { note } = afterTool(state, { command: "node --test" });
  assert.match(note, /Write a checkpoint/);
  assert.equal(beforeEdit(state).allow, false);
  afterTool(state, { command: "continuity checkpoint --test 'node --test -> pass'" });
  assert.equal(beforeEdit(state).allow, true);
});

test("unrelated tools do not unlock edits", () => {
  const state = initialState();
  afterTool(state, { tool: "read", command: "" });
  assert.equal(beforeEdit(state).allow, false);
});

const NOW = Date.parse("2026-01-02T03:04:05Z");
const FRESH = { seq: 5, status: "running", at: "2026-01-02T03:00:00Z", task_id: "t" };

test("denies edits when the checkpoint is missing", () => {
  const decision = decideEdit({ checkpoint: null, now: NOW });
  assert.equal(decision.allow, false);
  assert.equal(decision.reason, "missing");
  assert.match(decision.message, /No checkpoint/);
});

test("denies edits when the checkpoint is not running or has no timestamp", () => {
  assert.equal(decideEdit({ checkpoint: { ...FRESH, status: "done" }, now: NOW }).reason, "status");
  assert.equal(decideEdit({ checkpoint: { ...FRESH, status: "interrupted" }, now: NOW }).reason, "status");
  assert.equal(decideEdit({ checkpoint: { ...FRESH, at: "" }, now: NOW }).reason, "no-timestamp");
});

test("denies edits when the checkpoint is stale", () => {
  const decision = decideEdit({ checkpoint: { ...FRESH, at: "2026-01-02T01:00:00Z" }, now: NOW, staleAfterMs: 30 * 60 * 1000 });
  assert.equal(decision.allow, false);
  assert.equal(decision.reason, "stale");
});

test("allows edits only for a fresh running checkpoint", () => {
  const decision = decideEdit({ checkpoint: FRESH, now: NOW });
  assert.equal(decision.allow, true);
  assert.equal(decision.reason, "fresh");
});

test("requires a newer checkpoint after a test run", () => {
  const blocked = decideEdit({ checkpoint: FRESH, now: NOW, requiresNewAfterTest: true, seqAtLastTest: 5 });
  assert.equal(blocked.allow, false);
  assert.equal(blocked.reason, "test-not-checkpointed");
  const unblocked = decideEdit({ checkpoint: { ...FRESH, seq: 6 }, now: NOW, requiresNewAfterTest: true, seqAtLastTest: 5 });
  assert.equal(unblocked.allow, true);
});

test("parses the checkpoint document shape", () => {
  assert.equal(parseCheckpointDoc(null), null);
  const parsed = parseCheckpointDoc({
    document: {
      version: 4,
      metadata: { checkpoint_seq: 3, status: "running", checkpoint_at: "2026-01-02T03:00:00Z", task_id: "t" },
    },
  });
  assert.deepEqual(parsed, { seq: 3, status: "running", at: "2026-01-02T03:00:00Z", task_id: "t", version: 4 });
});

test("detects write-like shell commands but not read-only or redirect-only ones", () => {
  assert.equal(isWriteLikeShell("echo hi > out.txt"), true);
  assert.equal(isWriteLikeShell("rm -rf build"), true);
  assert.equal(isWriteLikeShell("git commit -m x"), true);
  assert.equal(isWriteLikeShell("Set-Content out.txt hi"), true);
  assert.equal(isWriteLikeShell("node --test"), false);
  assert.equal(isWriteLikeShell("git status"), false);
  assert.equal(isWriteLikeShell("cmd 2>&1"), false);
});
