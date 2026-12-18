// Self-contained Tracker reader for the continuity plugin.
// The bearer token is read at runtime from a file outside the repository and is
// never included in errors or output.

import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export function expandHome(value, home = os.homedir()) {
  if (typeof value !== "string" || value === "") return value;
  if (value === "~") return home;
  if (value.startsWith("~/") || value.startsWith("~\\")) return path.join(home, value.slice(2));
  return value;
}

export function readTokenFile(file) {
  if (!file) throw new Error("token_file is not configured");
  const token = fs.readFileSync(expandHome(file), "utf8").trim();
  if (!token) throw new Error("token file is empty");
  return token;
}

export function mcpUrl(base) {
  const value = String(base ?? "").trim();
  if (!value) throw new Error("tracker_url is not configured");
  return value.endsWith("/mcp") ? value : `${value.replace(/\/+$/, "")}/mcp`;
}

export async function fetchCheckpoint({
  trackerUrl,
  tokenFile,
  actor,
  workspace,
  slug,
  fetchImpl = globalThis.fetch,
}) {
  if (workspace !== undefined && (typeof workspace !== "string" || !/^[a-z0-9][a-z0-9_-]{0,62}$/.test(workspace))) {
    throw new Error("workspace must be a valid Tracker workspace name");
  }
  const token = readTokenFile(tokenFile);
  const response = await fetchImpl(mcpUrl(trackerUrl), {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${token}`,
      "X-Actor": actor,
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method: "tools/call",
      params: { name: "get_doc", arguments: workspace === undefined ? { id: slug } : { id: slug, workspace } },
    }),
  });
  if (!response.ok) throw new Error(`Tracker HTTP ${response.status}`);
  const body = await response.json();
  if (body.error) throw new Error(`Tracker error: ${body.error.message ?? "unknown"}`);
  const text = (body.result?.content ?? [])
    .filter((part) => part.type === "text")
    .map((part) => part.text)
    .join("\n");
  if (body.result?.isError) {
    if (text === "not found") return null;
    throw new Error(text || "Tracker tool error");
  }
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return null;
  }
}
