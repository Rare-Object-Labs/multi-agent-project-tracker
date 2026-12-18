// Minimal Tracker MCP client over Streamable HTTP JSON-RPC.
// The bearer token is read at runtime from a file outside the repository and is
// never included in errors, output or metadata.

import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export function expandHome(value, home = os.homedir()) {
  if (typeof value !== "string" || value === "") return value;
  if (value === "~") return home;
  if (value.startsWith("~/") || value.startsWith("~\\")) return path.join(home, value.slice(2));
  return value;
}

export function readToken(file) {
  if (!file) throw new Error("a token file is required (set token_file or TRACKER_TOKEN_FILE)");
  const resolved = expandHome(file);
  const token = fs.readFileSync(resolved, "utf8").trim();
  if (!token) throw new Error(`token file is empty: ${resolved}`);
  return token;
}

export function mcpUrl(base) {
  const value = String(base ?? "").trim();
  if (!value) throw new Error("tracker_url is required");
  return value.endsWith("/mcp") ? value : `${value.replace(/\/+$/, "")}/mcp`;
}

export class McpClient {
  constructor({ url, token, actor, workspace, fetchImpl = globalThis.fetch }) {
    if (!url) throw new Error("url is required");
    if (!token) throw new Error("token is required");
    if (!actor) throw new Error("actor is required");
    if (workspace !== undefined && (typeof workspace !== "string" || !/^[a-z0-9][a-z0-9_-]{0,62}$/.test(workspace))) {
      throw new Error("workspace must be a valid Tracker workspace name");
    }
    this.url = url;
    this.token = token;
    this.actor = actor;
    this.workspace = workspace;
    this.fetchImpl = fetchImpl;
    this.nextId = 1;
  }

  async call(name, args = {}) {
    if (!name) throw new Error("tool name is required");
    const response = await this.fetchImpl(this.url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${this.token}`,
        "X-Actor": this.actor,
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: this.nextId++,
        method: "tools/call",
        params: { name, arguments: this.workspace === undefined ? args : { ...args, workspace: this.workspace } },
      }),
    });
    if (!response.ok) throw new Error(`MCP HTTP ${response.status} for ${name}`);
    const body = await response.json();
    if (body.error) throw new Error(`MCP error for ${name}: ${body.error.message ?? "unknown error"}`);
    const text = (body.result?.content ?? [])
      .filter((part) => part.type === "text")
      .map((part) => part.text)
      .join("\n");
    if (body.result?.isError) throw new Error(text || `MCP tool ${name} failed`);
    if (!text) return null;
    try {
      return JSON.parse(text);
    } catch {
      return text;
    }
  }
}
