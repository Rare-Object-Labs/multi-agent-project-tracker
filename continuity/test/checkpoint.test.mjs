import test from "node:test";
import assert from "node:assert/strict";
import {
  buildMetadata,
  checkpointSlug,
  checkpointTags,
  normalizeStatus,
  renderContent,
} from "../lib/checkpoint.mjs";

test("normalizes documented status aliases", () => {
  assert.equal(normalizeStatus("in_progress"), "running");
  assert.equal(normalizeStatus("needs_input"), "blocked");
  assert.equal(normalizeStatus("crashed"), "interrupted");
  assert.equal(normalizeStatus("merged"), "done");
  assert.equal(normalizeStatus("error"), "failed");
  assert.equal(normalizeStatus("todo"), "queued");
  assert.equal(normalizeStatus("claimed"), "unknown");
  assert.equal(normalizeStatus(undefined), "unknown");
});

test("builds the recommended slug and tags", () => {
  assert.equal(checkpointSlug("demo", "1111"), "checkpoints/demo/1111");
  assert.deepEqual(checkpointTags("demo", "1111"), ["checkpoint", "project:demo", "task:1111"]);
  assert.throws(() => checkpointSlug("", "1111"), /project/);
});

test("requires task_id, project and actor", () => {
  assert.throws(() => buildMetadata({ project: "p", actor: "a" }), /task_id/);
  assert.throws(() => buildMetadata({ task_id: "t", actor: "a" }), /project/);
  assert.throws(() => buildMetadata({ task_id: "t", project: "p" }), /actor/);
});

test("builds tracker.checkpoint/v1 metadata", () => {
  const metadata = buildMetadata({
    task_id: "t-1",
    project: "demo",
    actor: "opencode-agent",
    status: "in_progress",
    checkpoint_at: "2026-01-02T03:04:05Z",
    plan: "plans/demo.md",
    branch: "feat/demo",
    commit: "deadbee",
    evidence: ["read the plan", { kind: "test", summary: "node --test -> pass" }],
    tests: [{ kind: "test", summary: "node --test -> pass" }],
    next_action: "wire the UI",
  });
  assert.equal(metadata.schema, "tracker.checkpoint/v1");
  assert.equal(metadata.schema_version, 1);
  assert.equal(metadata.status, "running");
  assert.equal(metadata.checkpoint_seq, 1);
  assert.equal(metadata.commit, "deadbee");
  assert.equal(metadata.evidence[0].kind, "note");
  assert.equal(metadata.evidence[1].kind, "test");
  assert.equal(metadata.tests.length, 1);
  assert.equal(metadata.next_action, "wire the UI");
});

test("increments the sequence from the previous document version/metadata", () => {
  const first = buildMetadata({ task_id: "t", project: "p", actor: "a", checkpoint_at: "2026-01-01T00:00:00Z" });
  const fromMetadata = buildMetadata(
    { task_id: "t", project: "p", actor: "a" },
    { document: { version: 7, metadata: { ...first, checkpoint_seq: 7 } } },
  );
  assert.equal(fromMetadata.checkpoint_seq, 8);
  const fromVersion = buildMetadata(
    { task_id: "t", project: "p", actor: "a" },
    { document: { version: 3, metadata: {} } },
  );
  assert.equal(fromVersion.checkpoint_seq, 4);
});

test("does not fabricate evidence or tests", () => {
  const metadata = buildMetadata({ task_id: "t", project: "p", actor: "a" });
  assert.deepEqual(metadata.evidence, []);
  assert.deepEqual(metadata.tests, []);
  assert.equal(metadata.blocker, null);
});

test("renders a short human summary", () => {
  const metadata = buildMetadata({
    task_id: "t-1",
    project: "demo",
    actor: "opencode-agent",
    status: "running",
    checkpoint_at: "2026-01-02T03:04:05Z",
    evidence: ["read the plan"],
    next_action: "wire the UI",
  });
  const content = renderContent(metadata);
  assert.match(content, /checkpoint 1/);
  assert.match(content, /`running`/);
  assert.match(content, /read the plan/);
  assert.match(content, /wire the UI/);
});

test("carries progress, current step and next actor", () => {
  const metadata = buildMetadata({
    task_id: "t", project: "p", actor: "a",
    summary: "fixed the closed-project view",
    current_step: "running the dashboard tests",
    next_actor: "reviewer",
    next_action: "inspect the diff",
  });
  assert.equal(metadata.summary, "fixed the closed-project view");
  assert.equal(metadata.current_step, "running the dashboard tests");
  assert.equal(metadata.next_actor, "reviewer");
  const content = renderContent(metadata);
  assert.match(content, /fixed the closed-project view/);
  assert.match(content, /running the dashboard tests/);
  assert.match(content, /reviewer/);
});
