// Opt-in project configuration for the continuity workflow.
// The presence of .opencode/continuity.json is what enables the workflow; no
// global or business-project configuration is touched.

import fs from "node:fs";
import path from "node:path";

export const DEFAULT_TOKEN_FILE = "~/.secrets/tracker-token";
export const CONFIG_RELATIVE_PATH = path.join(".opencode", "continuity.json");

export function configPath(directory) {
  return path.join(directory, CONFIG_RELATIVE_PATH);
}

// Actor precedence is explicit and scoped: CLI flag, then the continuity-only
// environment variable set by a project launcher, then project config.
export function resolveActor({ flag, env = {}, config = {} } = {}) {
  const value = flag || env.CONTINUITY_ACTOR || config.actor || env.TRACKER_ACTOR || "opencode-agent";
  return String(value).trim();
}

export function loadConfig(directory, env = process.env) {
  const file = configPath(directory);
  if (!fs.existsSync(file)) return null;
  let raw;
  try {
    raw = JSON.parse(fs.readFileSync(file, "utf8"));
  } catch (error) {
    throw new Error(`invalid ${CONFIG_RELATIVE_PATH}: ${error.message}`);
  }
  if (raw.enabled === false) return null;
  return {
    ...raw,
    enabled: true,
    tracker_url: raw.tracker_url || env.TRACKER_URL || "http://127.0.0.1:8770",
    token_file: raw.token_file || env.TRACKER_TOKEN_FILE || DEFAULT_TOKEN_FILE,
    actor: raw.actor || env.TRACKER_ACTOR || "opencode-agent",
    session: raw.session || env.OPENCODE_SESSION_ID || "",
  };
}
