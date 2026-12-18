import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { loadConfig, resolveActor } from "../lib/config.mjs";

function projectWith(config) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-config-"));
  fs.mkdirSync(path.join(dir, ".opencode"));
  fs.writeFileSync(path.join(dir, ".opencode", "continuity.json"), JSON.stringify(config));
  return dir;
}

test("is disabled without the project marker", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-config-"));
  assert.equal(loadConfig(dir, {}), null);
});

test("applies safe defaults and keeps the token as a file reference", () => {
  const dir = projectWith({ project: "demo", task_id: "t-1" });
  const config = loadConfig(dir, {});
  assert.equal(config.enabled, true);
  assert.equal(config.actor, "opencode-agent");
  assert.equal(config.tracker_url, "http://127.0.0.1:8770");
  assert.equal(config.token_file, "~/.secrets/tracker-token");
  assert.equal(config.session, "");
});

test("environment overrides fill unset values", () => {
  const dir = projectWith({ project: "demo", task_id: "t-1", actor: "from-file" });
  const config = loadConfig(dir, {
    TRACKER_URL: "http://example:1234",
    TRACKER_TOKEN_FILE: "C:/secrets/token",
    TRACKER_ACTOR: "from-env",
    OPENCODE_SESSION_ID: "ses_test",
  });
  assert.equal(config.tracker_url, "http://example:1234");
  assert.equal(config.token_file, "C:/secrets/token");
  assert.equal(config.actor, "from-file");
  assert.equal(config.session, "ses_test");
});

test("an explicit enabled:false opts back out", () => {
  const dir = projectWith({ enabled: false, project: "demo", task_id: "t-1" });
  assert.equal(loadConfig(dir, {}), null);
});

test("invalid JSON is reported by path, not silently ignored", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-config-"));
  fs.mkdirSync(path.join(dir, ".opencode"));
  fs.writeFileSync(path.join(dir, ".opencode", "continuity.json"), "{ not json");
  assert.throws(() => loadConfig(dir, {}), /invalid .*continuity\.json/);
});

test("actor precedence is explicit and project-scoped", () => {
  assert.equal(
    resolveActor({ flag: "flag-home", env: { CONTINUITY_ACTOR: "codex-agent" }, config: { actor: "opencode-agent" } }),
    "flag-home",
  );
  assert.equal(resolveActor({ env: { CONTINUITY_ACTOR: "codex-agent" }, config: { actor: "opencode-agent" } }), "codex-agent");
  assert.equal(resolveActor({ env: {}, config: { actor: "opencode-agent" } }), "opencode-agent");
  assert.equal(resolveActor({ env: { TRACKER_ACTOR: "legacy" }, config: {} }), "legacy");
  assert.equal(resolveActor({}), "opencode-agent");
});
