// tracker.checkpoint/v1 metadata builder and renderer.
// Pure functions only: no network, no filesystem, no secrets.

export const SCHEMA = "tracker.checkpoint/v1";
export const SCHEMA_VERSION = 1;

const STATUS_ALIASES = new Map([
  ["running", "running"], ["in_progress", "running"], ["working", "running"], ["active", "running"],
  ["blocked", "blocked"], ["waiting", "blocked"], ["needs_input", "blocked"], ["paused", "blocked"],
  ["interrupted", "interrupted"], ["crashed", "interrupted"], ["aborted", "interrupted"], ["cancelled", "interrupted"],
  ["done", "done"], ["complete", "done"], ["success", "done"], ["merged", "done"],
  ["failed", "failed"], ["error", "failed"],
  ["queued", "queued"], ["open", "queued"], ["pending", "queued"], ["todo", "queued"],
]);

function requiredText(value, name) {
  if (typeof value !== "string" || value.trim() === "") {
    throw new Error(`${name} is required`);
  }
  return value.trim();
}

export function normalizeStatus(value) {
  if (typeof value !== "string") return "unknown";
  return STATUS_ALIASES.get(value.trim().toLowerCase()) ?? "unknown";
}

export function checkpointSlug(project, taskId) {
  return `checkpoints/${requiredText(project, "project")}/${requiredText(taskId, "task_id")}`;
}

export function checkpointTags(project, taskId) {
  return ["checkpoint", `project:${requiredText(project, "project")}`, `task:${requiredText(taskId, "task_id")}`];
}

function normalizeEvidence(items) {
  if (!Array.isArray(items)) return [];
  return items
    .filter((item) => item !== null && item !== undefined && item !== "")
    .map((item) => {
      if (typeof item === "string") return { kind: "note", summary: item };
      if (typeof item === "object") {
        const out = {};
        for (const key of ["kind", "ref", "summary", "at"]) {
          if (item[key] !== null && item[key] !== undefined) out[key] = String(item[key]);
        }
        if (!out.summary && out.ref) out.summary = out.ref;
        return Object.keys(out).length ? out : null;
      }
      return { kind: "note", summary: String(item) };
    })
    .filter(Boolean);
}

function normalizeBlocker(value) {
  if (value === null || value === undefined || value === "") return null;
  if (typeof value === "string") return { summary: value };
  if (typeof value === "object") return value;
  return { summary: String(value) };
}

export function utcNow(date = new Date()) {
  return date.toISOString().replace(/\.\d{3}Z$/, "Z");
}

export function buildMetadata(input, previous) {
  const taskId = requiredText(input.task_id, "task_id");
  const project = requiredText(input.project, "project");
  const actor = requiredText(input.actor, "actor");
  const previousSeq = Number(
    previous?.document?.metadata?.checkpoint_seq ??
    previous?.metadata?.checkpoint_seq ??
    previous?.document?.version ??
    previous?.version ??
    0,
  );
  const seq = Number.isInteger(input.checkpoint_seq) ? input.checkpoint_seq : previousSeq + 1;

  const metadata = {
    schema: SCHEMA,
    schema_version: SCHEMA_VERSION,
    task_id: taskId,
    project,
    status: normalizeStatus(input.status ?? "running"),
    checkpoint_seq: seq,
    checkpoint_at: input.checkpoint_at ?? utcNow(),
    actor,
    evidence: normalizeEvidence(input.evidence),
    tests: normalizeEvidence(input.tests),
    blocker: normalizeBlocker(input.blocker),
    next_action: input.next_action ? String(input.next_action) : "",
  };

  for (const key of ["plan", "repo", "branch", "commit", "pr", "milestone", "session", "notes", "next_actor", "current_step", "summary"]) {
    if (input[key] !== null && input[key] !== undefined && input[key] !== "") {
      metadata[key] = String(input[key]);
    }
  }
  if (Array.isArray(input.depends_on) && input.depends_on.length) {
    metadata.depends_on = input.depends_on.map(String);
  }
  if (Array.isArray(input.files) && input.files.length) {
    metadata.files = input.files.map(String);
  }
  return metadata;
}

export function renderContent(md) {
  const lines = [
    `# ${md.project} / ${md.task_id} - checkpoint ${md.checkpoint_seq}`,
    "",
    `- Status: \`${md.status}\` at ${md.checkpoint_at}`,
    `- Actor: ${md.actor}`,
  ];
  if (md.session) lines.push(`- Session: ${md.session}`);
  if (md.milestone) lines.push(`- Milestone: ${md.milestone}`);
  if (md.branch) lines.push(`- Branch: ${md.branch}`);
  if (md.commit) lines.push(`- Commit: ${md.commit}`);
  if (md.pr) lines.push(`- PR: ${md.pr}`);

  if (md.blocker) {
    const summary = typeof md.blocker === "string" ? md.blocker : (md.blocker.summary ?? JSON.stringify(md.blocker));
    lines.push(`- Blocker: ${summary}`);
  }
  if (md.evidence.length) {
    lines.push("", "## Evidence");
    for (const item of md.evidence) lines.push(`- ${item.kind ?? "note"}: ${item.summary ?? item.ref ?? ""}`);
  }
  if (md.tests.length) {
    lines.push("", "## Tests");
    for (const item of md.tests) lines.push(`- ${item.summary ?? item.ref ?? JSON.stringify(item)}`);
  }
  if (md.summary) {
    lines.push("", "## Progress", md.summary);
  }
  if (md.current_step) lines.push("", "## Current step", md.current_step);
  if (md.next_actor) lines.push("", "## Next actor", md.next_actor);
  lines.push("", "## Next action", md.next_action || "(none recorded)");
  return `${lines.join("\n")}\n`;
}
