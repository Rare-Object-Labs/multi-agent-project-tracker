import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import http from "node:http";
import { fetchCheckpoint, mcpUrl, readTokenFile } from "../opencode/plugins/continuity/tracker.mjs";
import guard from "../opencode/plugins/continuity/index.js";

function tokenFile(contents = "test-token\n") {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-plugin-"));
  const file = path.join(dir, "token");
  fs.writeFileSync(file, contents);
  return file;
}

async function serve(t, handler) {
  const server = http.createServer(handler);
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => server.close());
  return `http://127.0.0.1:${server.address().port}`;
}

test("normalizes the MCP URL and reads the token file", () => {
  assert.equal(mcpUrl("http://host:8770"), "http://host:8770/mcp");
  assert.equal(readTokenFile(tokenFile()), "test-token");
  assert.throws(() => readTokenFile(tokenFile("  \n")), /empty/);
});

test("returns the checkpoint document and sends actor and token", async (t) => {
  let seen;
  const base = await serve(t, (req, res) => {
    let body = "";
    req.on("data", (chunk) => (body += chunk));
    req.on("end", () => {
      seen = { auth: req.headers.authorization, actor: req.headers["x-actor"], body: JSON.parse(body) };
      res.setHeader("content-type", "application/json");
      res.end(
        JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          result: { content: [{ type: "text", text: JSON.stringify({ document: { version: 2, metadata: { status: "running" } } }) }] },
        }),
      );
    });
  });
  const doc = await fetchCheckpoint({
    trackerUrl: base,
    tokenFile: tokenFile(),
    actor: "opencode-agent",
    slug: "checkpoints/demo/t-1",
  });
  assert.equal(doc.document.version, 2);
  assert.equal(seen.auth, "Bearer test-token");
  assert.equal(seen.actor, "opencode-agent");
  assert.equal(seen.body.params.name, "get_doc");
  assert.deepEqual(seen.body.params.arguments, { id: "checkpoints/demo/t-1" });
});

test("looks up a checkpoint in the workspace set for the OpenCode guard", async (t) => {
  let args;
  const base = await serve(t, async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    args = request.params.arguments;
    const document = { metadata: { status: "running", checkpoint_at: new Date().toISOString() } };
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({
      jsonrpc: "2.0", id: request.id, result: { content: [{ type: "text", text: JSON.stringify({ document }) }] },
    }));
  });
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-guard-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  fs.mkdirSync(path.join(directory, ".opencode"));
  fs.writeFileSync(path.join(directory, ".opencode", "continuity.json"), JSON.stringify({
    project: "demo", task_id: "t-1", tracker_url: base, actor: "tester",
    workspace: "work", token_file: tokenFile(),
  }));
  let evaluate;
  await guard.setup({
    location: { directory },
    permission: { hook(name, callback) { assert.equal(name, "evaluate"); evaluate = callback; } },
  });
  const event = { action: "write", effect: "allow" };
  await evaluate(event);
  assert.deepEqual(args, { id: "checkpoints/demo/t-1", workspace: "work" });
  assert.equal(event.effect, "allow");
});

test("rejects an invalid workspace before contacting Tracker", async () => {
  await assert.rejects(
    () => fetchCheckpoint({ workspace: "", fetchImpl: () => assert.fail("unexpected request") }),
    /workspace/,
  );
});

test("maps a Tracker not-found error to null", async (t) => {
  const base = await serve(t, (req, res) => {
    req.resume();
    req.on("end", () => {
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ jsonrpc: "2.0", id: 1, result: { isError: true, content: [{ type: "text", text: "not found" }] } }));
    });
  });
  const doc = await fetchCheckpoint({ trackerUrl: base, tokenFile: tokenFile(), actor: "a", slug: "checkpoints/demo/missing" });
  assert.equal(doc, null);
});

test("surfaces other Tracker errors", async (t) => {
  const base = await serve(t, (req, res) => {
    req.resume();
    req.on("end", () => {
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ jsonrpc: "2.0", id: 1, result: { isError: true, content: [{ type: "text", text: "lease held" }] } }));
    });
  });
  await assert.rejects(
    () => fetchCheckpoint({ trackerUrl: base, tokenFile: tokenFile(), actor: "a", slug: "checkpoints/demo/t" }),
    /lease held/,
  );
});
