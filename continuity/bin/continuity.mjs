#!/usr/bin/env node
// continuity: write tracker.checkpoint/v1 documents for one task.
//
//   continuity start [--next "..."] [--milestone ...] [--evidence ...]
//   continuity checkpoint [--status running] [--test "cmd -> pass"] [--evidence ...]
//   continuity stop [--status interrupted] [--next "..."] [--note "..."]
//   continuity show
//
// Configuration is opt-in per project in .opencode/continuity.json. The bearer
// token is read at runtime from token_file (outside the repository) and is never
// printed.

import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";
import { loadConfig, resolveActor } from "../lib/config.mjs";
import { McpClient, mcpUrl, readToken } from "../lib/mcp.mjs";
import { buildMetadata, checkpointSlug, checkpointTags, renderContent } from "../lib/checkpoint.mjs";

function parseFlags(argv) {
  const flags = { evidence: [], test: [] };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (!arg.startsWith("--")) continue;
    const key = arg.slice(2);
    const next = argv[i + 1];
    const value = next !== undefined && !next.startsWith("--") ? argv[(i += 1)] : "true";
    if (key === "evidence" || key === "test") flags[key].push(value);
    else flags[key] = value;
  }
  return flags;
}

function git(directory, args) {
  try {
    return execFileSync("git", args, {
      cwd: directory,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
  } catch {
    return "";
  }
}

function parseBlocker(value) {
  if (value === undefined || value === "true") return value === "true" ? { summary: "blocked" } : null;
  try {
    return JSON.parse(value);
  } catch {
    return value;
  }
}

function defaultStatus(command, explicit) {
  if (explicit) return explicit;
  if (command === "stop") return "interrupted";
  return "running";
}

export async function writeCheckpoint({ directory = process.cwd(), command, flags = {}, env = process.env } = {}) {
  const config = loadConfig(directory, env);
  if (!config) {
    throw new Error("continuity is not enabled here: create .opencode/continuity.json (see continuity/README.md)");
  }
  if (!config.project) throw new Error("continuity.json needs a project");
  if (!config.task_id) throw new Error("continuity.json needs a task_id");

  const actor = resolveActor({ flag: flags.actor, env, config });
  const client = new McpClient({
    url: mcpUrl(config.tracker_url),
    token: readToken(config.token_file),
    actor,
    workspace: config.workspace,
  });

  const slug = checkpointSlug(config.project, config.task_id);
  let previous = null;
  try {
    previous = await client.call("get_doc", { id: slug });
  } catch (error) {
    if (error.message !== "not found") throw error;
  }

  const status = defaultStatus(command, flags.status);
  const metadata = buildMetadata(
    {
      task_id: config.task_id,
      project: config.project,
      actor,
      session: config.session,
      plan: config.plan,
      repo: config.repo,
      milestone: flags.milestone ?? config.milestone,
      branch: flags.branch ?? git(directory, ["branch", "--show-current"]),
      commit: flags.commit ?? git(directory, ["rev-parse", "--short", "HEAD"]),
      pr: flags.pr ?? config.pr,
      depends_on: config.depends_on,
      status,
      next_action: flags.next ?? config.next_action ?? "",
      next_actor: flags["next-actor"] ?? flags.next_actor ?? config.next_actor,
      current_step: flags["current-step"] ?? flags.current_step,
      summary: flags.summary,
      evidence: flags.evidence,
      tests: flags.test,
      blocker: parseBlocker(flags.blocker),
      notes: flags.note,
    },
    previous,
  );

  const content = renderContent(metadata);
  const title = `${config.project} ${config.task_id.slice(0, 8)} checkpoint ${metadata.checkpoint_seq} (${metadata.status})`;
  let document;
  if (previous?.document) {
    await client.call("update_doc", {
      id: slug,
      content,
      reason: `${actor} checkpoint ${metadata.checkpoint_seq}`,
    });
    const tagged = await client.call("retag_doc", { id: slug, title, metadata });
    document = tagged?.document;
  } else {
    const created = await client.call("create_doc", {
      slug,
      title,
      kind: "checkpoint",
      tags: checkpointTags(config.project, config.task_id),
      metadata,
      content,
    });
    document = created?.document;
  }

  return { slug, version: document?.version, status: metadata.status, checkpoint_seq: metadata.checkpoint_seq };
}

async function show({ directory = process.cwd(), env = process.env } = {}) {
  const config = loadConfig(directory, env);
  if (!config) throw new Error("continuity is not enabled here: create .opencode/continuity.json");
  const client = new McpClient({
    url: mcpUrl(config.tracker_url),
    token: readToken(config.token_file),
    actor: resolveActor({ env, config }),
    workspace: config.workspace,
  });
  const doc = await client.call("get_doc", {
    id: checkpointSlug(config.project, config.task_id),
    include_content: true,
  });
  return doc;
}

export async function resume({ directory = process.cwd(), env = process.env, flags = {} } = {}) {
  const config = loadConfig(directory, env);
  if (!config) throw new Error("continuity is not enabled here: create .opencode/continuity.json");
  const client = new McpClient({
    url: mcpUrl(config.tracker_url),
    token: readToken(config.token_file),
    actor: resolveActor({ flag: flags.actor, env, config }),
    workspace: config.workspace,
  });
  const args = { id: config.task_id };
  if (flags.since !== undefined) args.since = flags.since;
  if (flags["max-chars"] !== undefined) args.max_chars = Number(flags["max-chars"]);
  if (flags["event-limit"] !== undefined) args.event_limit = Number(flags["event-limit"]);
  if (flags["max-bytes"] !== undefined) args.max_bytes = Number(flags["max-bytes"]);
  if (flags["include-plan"] !== undefined) args.include_plan = flags["include-plan"] !== "false";
  return client.call("resume_task", args);
}

function usage() {
  return [
    "usage: continuity <start|checkpoint|stop|show|resume> [--status ...] [--next ...]",
    "       [--evidence ...] [--test ...] [--milestone ...] [--note ...] [--blocker ...] [--actor ...]",
    "       [--summary ...] [--current-step ...] [--next-actor ...]",
    "       resume: [--include-plan] [--since <cursor>] [--max-chars N] [--max-bytes N] [--event-limit N]",
  ].join("\n");
}

async function main() {
  const [command, ...rest] = process.argv.slice(2);
  if (!command || command === "--help" || command === "-h") {
    console.log(usage());
    return;
  }
  const flags = parseFlags(rest);
  if (command === "show") {
    const doc = await show({});
    console.log(doc?.content ?? JSON.stringify(doc, null, 2));
    return;
  }
  if (command === "resume") {
    console.log(JSON.stringify(await resume({ flags })));
    return;
  }
  if (!["start", "checkpoint", "stop"].includes(command)) {
    console.error(usage());
    process.exitCode = 2;
    return;
  }
  const result = await writeCheckpoint({ command, flags });
  console.log(`checkpoint ${result.slug} v${result.version} seq=${result.checkpoint_seq} status=${result.status}`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
