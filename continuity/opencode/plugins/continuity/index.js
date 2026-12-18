// Opt-in OpenCode V2 plugin: verifies a fresh Tracker checkpoint before file
// edits. Projects without .opencode/continuity.json are untouched.
//
// Enforcement point: the permission "evaluate" hook runs after configured rules
// and before an action executes, and may change the effect to deny. The
// decision is derived from the actual checkpoint document, never from having
// merely seen a continuity command.

import fs from "node:fs";
import path from "node:path";
import { decideEdit, isCheckpointCommand, isTestCommand, isWriteLikeShell, parseCheckpointDoc } from "./guard.mjs";
import { fetchCheckpoint } from "./tracker.mjs";

const CACHE_MS = 3000;

function loadOptIn(directory) {
  try {
    const file = path.join(directory, ".opencode", "continuity.json");
    if (!fs.existsSync(file)) return null;
    const config = JSON.parse(fs.readFileSync(file, "utf8"));
    return config.enabled === false ? null : config;
  } catch {
    return null;
  }
}

function isEditAction(action) {
  return /^(edit|write|patch)$/i.test(String(action ?? ""));
}

export default {
  id: "continuity-guard",
  async setup(ctx) {
    const directory = ctx.location?.directory;
    const config = directory ? loadOptIn(directory) : null;
    if (!config || !config.project || !config.task_id) return;

    const slug = config.checkpoint_slug || `checkpoints/${config.project}/${config.task_id}`;
    const staleAfterMs = (Number(config.stale_after_minutes) || 30) * 60 * 1000;
    const sessions = new Map();
    const stateFor = (sessionID) => {
      const key = sessionID ?? "unknown";
      if (!sessions.has(key)) {
        sessions.set(key, { checkpoint: null, fetchedAt: 0, requiresNewAfterTest: false, seqAtLastTest: 0 });
      }
      return sessions.get(key);
    };

    const getCheckpoint = async (state, force = false) => {
      if (!force && state.fetchedAt && Date.now() - state.fetchedAt < CACHE_MS) return state.checkpoint;
      const doc = await fetchCheckpoint({
        trackerUrl: config.tracker_url,
        tokenFile: config.token_file,
        actor: config.actor,
        workspace: config.workspace,
        slug,
      });
      state.checkpoint = parseCheckpointDoc(doc);
      state.fetchedAt = Date.now();
      return state.checkpoint;
    };

    const evaluate = async (state) => {
      let checkpoint;
      try {
        checkpoint = await getCheckpoint(state);
      } catch (error) {
        return { allow: false, message: `[continuity] Cannot verify checkpoint: ${error.message}` };
      }
      const decision = decideEdit({
        checkpoint,
        staleAfterMs,
        requiresNewAfterTest: state.requiresNewAfterTest,
        seqAtLastTest: state.seqAtLastTest,
      });
      if (decision.allow && state.requiresNewAfterTest && (checkpoint?.seq ?? 0) > state.seqAtLastTest) {
        state.requiresNewAfterTest = false;
      }
      return decision;
    };

    await ctx.permission.hook("evaluate", async (event) => {
      const state = stateFor(event.sessionID);
      const resources = Array.isArray(event.resources) ? event.resources.map(String) : [];
      const text = resources.join(" ");
      const action = String(event.action ?? "");

      if (/^shell$/i.test(action)) {
        if (isCheckpointCommand(text)) {
          // Do not trust the command: the next edit re-reads the document. If
          // the command failed, the sequence will not have advanced.
          state.fetchedAt = 0;
          return;
        }
        if (isTestCommand(text)) {
          try {
            const checkpoint = await getCheckpoint(state, true);
            state.seqAtLastTest = checkpoint?.seq ?? 0;
          } catch {
            state.seqAtLastTest = 0;
          }
          state.requiresNewAfterTest = true;
          return;
        }
        if (isWriteLikeShell(text)) {
          const decision = await evaluate(state);
          if (!decision.allow) {
            event.effect = "deny";
            event.message = decision.message;
          }
        }
        return;
      }

      if (!isEditAction(action)) return;
      const decision = await evaluate(state);
      if (!decision.allow) {
        event.effect = "deny";
        event.message = decision.message;
      }
    });
  },
};
