import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import http from "node:http";
import { McpClient, expandHome, mcpUrl, readToken } from "../lib/mcp.mjs";
import { resume, writeCheckpoint } from "../bin/continuity.mjs";

test("expands only a leading home reference", () => {
  assert.equal(expandHome("~/a/b", "/home/me"), path.join("/home/me", "a/b"));
  assert.equal(expandHome("/abs/path", "/home/me"), "/abs/path");
  assert.equal(expandHome("relative", "/home/me"), "relative");
});

test("normalizes the MCP endpoint once", () => {
  assert.equal(mcpUrl("http://host:8770"), "http://host:8770/mcp");
  assert.equal(mcpUrl("http://host:8770/"), "http://host:8770/mcp");
  assert.equal(mcpUrl("http://host:8770/mcp"), "http://host:8770/mcp");
  assert.throws(() => mcpUrl(""), /tracker_url/);
});

test("reads and trims a token file, rejecting empty values", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-token-"));
  const file = path.join(dir, "token");
  fs.writeFileSync(file, "  abc123\n");
  assert.equal(readToken(file), "abc123");
  fs.writeFileSync(file, " \n");
  assert.throws(() => readToken(file), /empty/);
});

test("sends the actor and token headers and parses the text result", async (t) => {
  let seen;
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (chunk) => (body += chunk));
    req.on("end", () => {
      seen = { auth: req.headers.authorization, actor: req.headers["x-actor"], body: JSON.parse(body) };
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ jsonrpc: "2.0", id: 1, result: { content: [{ type: "text", text: JSON.stringify({ ok: true }) }] } }));
    });
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => server.close());
  const { port } = server.address();

  const client = new McpClient({ url: `http://127.0.0.1:${port}/mcp`, token: "test-token", actor: "tester" });
  const result = await client.call("get_task", { id: "x" });
  assert.deepEqual(result, { ok: true });
  assert.equal(seen.auth, "Bearer test-token");
  assert.equal(seen.actor, "tester");
  assert.equal(seen.body.params.name, "get_task");
  assert.deepEqual(seen.body.params.arguments, { id: "x" });
});

test("routes each checkpoint read and write to the project workspace", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-workspace-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const tokenFile = path.join(directory, "token");
  fs.writeFileSync(tokenFile, "test-token");
  const calls = [];
  let document;
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const { id, params } = JSON.parse(body);
    calls.push([params.name, params.arguments.workspace]);
    const missing = params.name === "get_doc" && !document;
    if (params.name === "create_doc" || params.name === "retag_doc") {
      document = { version: (document?.version ?? 0) + 1, metadata: params.arguments.metadata };
    }
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({
      jsonrpc: "2.0",
      id,
      result: { isError: missing, content: [{ type: "text", text: missing ? "not found" : JSON.stringify({ document }) }] },
    }));
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => server.close());
  const { port } = server.address();
  const config = {
    project: "demo",
    task_id: "t-1",
    workspace: "work",
    tracker_url: "http://127.0.0.1:" + port,
    token_file: tokenFile,
  };
  fs.mkdirSync(path.join(directory, ".opencode"));
  fs.writeFileSync(path.join(directory, ".opencode", "continuity.json"), JSON.stringify(config));

  const flags = { branch: "main", commit: "abc1234" };
  assert.equal((await writeCheckpoint({ directory, command: "start", flags })).checkpoint_seq, 1);
  assert.equal((await writeCheckpoint({ directory, command: "checkpoint", flags })).checkpoint_seq, 2);
  assert.deepEqual(calls, [
    ["get_doc", "work"], ["create_doc", "work"], ["get_doc", "work"],
    ["update_doc", "work"], ["retag_doc", "work"],
  ]);
});

test("rejects blank workspace configuration instead of using the default", () => {
  assert.throws(() => new McpClient({ url: "http://host/mcp", token: "t", actor: "a", workspace: "" }), /workspace/);
});

test("surfaces tool errors without hiding the message", async (t) => {
  const server = http.createServer((req, res) => {
    req.resume();
    req.on("end", () => {
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ jsonrpc: "2.0", id: 1, result: { isError: true, content: [{ type: "text", text: "not found" }] } }));
    });
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => server.close());
  const { port } = server.address();
  const client = new McpClient({ url: `http://127.0.0.1:${port}/mcp`, token: "t", actor: "a" });
  await assert.rejects(() => client.call("get_doc", { id: "missing" }), /not found/);
});

test("resume asks for compact task context in the project workspace", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "continuity-resume-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const tokenFile = path.join(directory, "token");
  fs.writeFileSync(tokenFile, "test-token");
  let seen;
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const { id, params } = JSON.parse(body);
    seen = { name: params.name, args: params.arguments, actor: req.headers["x-actor"] };
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({
      jsonrpc: "2.0",
      id,
      result: { content: [{ type: "text", text: JSON.stringify({ schema: "tracker.resume/v1", task: { id: "t-1" } }) }] },
    }));
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => server.close());
  const { port } = server.address();
  fs.mkdirSync(path.join(directory, ".opencode"));
  fs.writeFileSync(path.join(directory, ".opencode", "continuity.json"), JSON.stringify({
    project: "demo", task_id: "t-1", workspace: "work",
    tracker_url: "http://127.0.0.1:" + port, token_file: tokenFile,
  }));

  const out = await resume({ directory, flags: { since: "ws:hash:1:2", "max-chars": "500", "max-bytes": "4096", "include-plan": "true", actor: "codex-agent" } });
  assert.equal(out.schema, "tracker.resume/v1");
  assert.equal(seen.name, "resume_task");
  assert.equal(seen.actor, "codex-agent", "the --actor flag must win over the configured actor");
  assert.deepEqual(seen.args, { id: "t-1", since: "ws:hash:1:2", max_chars: 500, max_bytes: 4096, include_plan: true, workspace: "work" });
});
