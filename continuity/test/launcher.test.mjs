import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const launcherDirectory = fileURLToPath(new URL("../codex/", import.meta.url));
const posix = process.platform !== "win32";

function stubEnvironment(t) {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-launcher-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  fs.writeFileSync(
    path.join(directory, "codex"),
    '#!/bin/sh\nprintf "%s\\n" "$CONTINUITY_ACTOR" "$TRACKER_TOKEN_FILE" "$@"\nexit 7\n',
    { mode: 0o755 },
  );
  const env = { ...process.env, HOME: directory, PATH: directory + path.delimiter + process.env.PATH };
  delete env.TRACKER_TOKEN_FILE;
  return env;
}

test("the POSIX launcher runs directly and forwards its scoped actor, arguments and exit code", { skip: !posix }, (t) => {
  const env = stubEnvironment(t);
  const result = spawnSync(path.join(launcherDirectory, "codex-agent.sh"), ["--cd", "example project"], {
    env, encoding: "utf8",
  });
  assert.ifError(result.error);
  assert.equal(result.status, 7, result.stderr);
  assert.deepEqual(result.stdout.trimEnd().split("\n"), [
    "codex-agent", path.join(env.HOME, ".secrets", "tracker-token"), "--cd", "example project",
  ]);
});

test("the PowerShell launcher preserves a configured token path and forwards arguments", { skip: !posix }, (t) => {
  const env = stubEnvironment(t);
  env.TRACKER_TOKEN_FILE = path.join(env.HOME, "scoped-token");
  const result = spawnSync("pwsh", [
    "-NoProfile", "-File", path.join(launcherDirectory, "codex-agent.ps1"), "--cd", "example project",
  ], { env, encoding: "utf8" });
  if (result.error?.code === "ENOENT" && !process.env.GITHUB_ACTIONS) return t.skip("PowerShell is unavailable");
  assert.ifError(result.error);
  assert.equal(result.status, 7, result.stderr);
  assert.deepEqual(result.stdout.trimEnd().split("\n"), [
    "codex-agent", env.TRACKER_TOKEN_FILE, "--cd", "example project",
  ]);
});
