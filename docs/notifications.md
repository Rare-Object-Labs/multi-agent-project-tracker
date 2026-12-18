# Outbound notifications

Status: implemented, opt-in, off by default. Live Photon delivery has not been
verified; see [Verification status](#verification-status).

Tracker already derives task and agent state from evidence
([`docs/dashboard-plan.md`](dashboard-plan.md)). This feature projects the
actionable part of that state into a small event and delivers it through a
sink. It adds no tables, no migrations, no detector and no second source of
truth.

## What is notified, and who receives it

Not every attention state is a human request. The projection classifies each
event into an **audience**:

| Derived task state | Event | Audience | Human label |
| --- | --- | --- | --- |
| `awaiting_approval` (an explicit approval gate) | `task.awaiting_approval` | `human` | `DECISION REQUIRED` |
| `blocked` with an explicit human owner | `task.blocked` | `human` | `ACTION REQUIRED` (or `DECISION REQUIRED` for a decision blocker) |
| `blocked` owned by an agent, `unassigned` or unknown | `task.blocked` | `internal` | – |
| `failed` | `task.failed` | `internal` | – |
| `interrupted` (a terminal checkpoint was not recorded) | `task.interrupted` | `internal` | – |
| `stale` (freshness window passed) | `task.stale` | `internal` | – |
| `unknown` (no usable evidence) | `task.unknown` | `internal` | – |

Only `human` events reach the Photon sink. `internal` events are logged with
their routing reason and are never sent to a person; if a deployment wires an
internal consumer (for example `InternalSink`), it receives those events instead
of Photon. This keeps a claimed-but-unstarted task, a stale or failed agent, an
interrupted turn and an unknown owner in the dashboard and the operator log,
where they belong, without paging anyone.

Alerts are task-level: every affected task produces its own event, so an actor
that owns several sessions yields one alert per session rather than one opaque
agent aggregate. Queued, running, done, idle and routine `awaiting_review` work
is not notified. There is no separate agent alert because an agent's attention
state is derived from its claimed tasks, which already alert individually.

### Ownership

Ownership comes **only** from an explicit `next_actor` on the latest
checkpoint (the view also carries it as `next_actor`). A generic `next_action`
is context, never proof that a person is responsible. In particular:

- `next_actor` empty, `unassigned`, `unknown`, `nobody` or `tbd` → internal.
- an agent name (for example `my-agent`) → internal.
- `you`, `user`, `human`, `owner`, `me`, or a name listed in
  `NOTIFY_HUMAN_ACTORS`, or a `human:` / `user:` prefix → human.
- an `awaiting_approval` gate is a human decision by definition; the dashboard
  supplies `you` when the checkpoint names no approver.

A human message names the label, project, exact action or choice from the
checkpoint, why it is needed, the dashboard link (`/dashboard/tasks/<id>`) and
any reference. It never copies the task payload's generic `next_action`.

### Bounded escalation

A sustained agent-owned `blocked` incident can be promoted to exactly one
`ACTION REQUIRED` message after **both** `NOTIFY_ESCALATE_AFTER` and
`NOTIFY_ESCALATE_SCANS` are met. The escalation is remembered for that incident,
so later scans do not nag. Recovery forgets the incident; a recurrence starts
internal again. Set either variable to `0` to disable escalation entirely.
Only agent-owned blockers escalate — `failed`, `stale`, `interrupted`,
`unknown` and unknown-owner events stay internal.

## Behaviour

- **Opt-in.** `NOTIFY_ENABLED` defaults to `false`; no loop starts otherwise.
- **Dry-run by default even when enabled.** `NOTIFY_DRY_RUN` defaults to
  `true`, so enabling the loop logs instead of messaging. Live delivery needs
  `NOTIFY_DRY_RUN=false` *and* the Photon settings below.
- **Priming.** The first pass records existing problems without sending, so a
  restart does not replay every old blocker. `NOTIFY_INITIAL=true` sends the
  current set instead. Priming is per workspace.
- **De-duplication.** State is keyed by workspace + subject + status
  (`<workspace>\x00task:<id>:blocked`, `…:stale`, `…:awaiting_approval`). A
  repeated pass with the same material facts sends nothing. A changed blocker
  summary, status, audience, owner or action re-notifies as a new incident.
- **Recovery.** When a key disappears it is forgotten, so the same problem can
  notify again if it returns. Recovery in one workspace never erases another
  workspace's state.
- **Rate limit.** At most `NOTIFY_MAX_PER_WINDOW` human attempts in
  `NOTIFY_WINDOW`; extra events are deferred to a later pass, not dropped
  permanently. Internal events are not rate-limited. Failed attempts count, so
  a persistent failure cannot bypass the limit.
- **Failures.** A failed human send is retried with the same, header-safe
  delivery id, so Photon's idempotency key suppresses duplicates. An escalated
  send gets a new id so it is not suppressed by the earlier internal decision.
- **Read-only.** The loop scopes a workspace connection, calls the same
  read-only `buildDashboard` projection as `/dashboard/*`, and mutates nothing.


## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `NOTIFY_ENABLED` | `false` | Start the background dispatcher |
| `NOTIFY_DRY_RUN` | `true` | Log events instead of sending |
| `NOTIFY_WORKSPACE` | `DEFAULT_WORKSPACE` | Workspace to project |
| `NOTIFY_INTERVAL` | `1m` | How often to re-read the dashboard |
| `NOTIFY_INITIAL` | `false` | Send the existing set on the first pass |
| `NOTIFY_MAX_PER_WINDOW` | `5` | Attempt cap per window; `0` disables the cap |
| `NOTIFY_WINDOW` | `1h` | Rate-limit window |
| `NOTIFY_HUMAN_ACTORS` | – | Comma-separated explicit owner names that mean a person (for example a first name). Keep personal names out of the repository |
| `NOTIFY_ESCALATE_AFTER` | `1h` | Minimum age of an unchanged agent-owned blocker before one escalation; `0` disables |
| `NOTIFY_ESCALATE_SCANS` | `6` | Minimum scans of the same incident before escalation; `0` disables |
| `PHOTON_API_BASE` | `https://api.photon.codes` | Photon API origin |
| `PHOTON_PROJECT_ID` | – | Photon project id (`pho_prj_...`) |
| `PHOTON_SPACE_ID` | – | Photon space / conversation to post in (`pho_spc_...`) |
| `PHOTON_SENDER_ID` | – | Photon agent user that sends (`pho_usr_...`) |
| `PHOTON_API_KEY` | – | Project API key (`pho_sk_...`) with `project:write`; keep it in a secret store |

Live mode refuses to start if any required Photon value is missing or if an id
does not match Photon's documented format, naming the variable. Dry-run mode
needs none of them.

Use `PHOTON_API_KEY` for a project key. `PHOTON_API_TOKEN` is the CLI's
variable for account/service credentials; a project key must not be put there.

## Photon delivery

The Photon CLI can manage projects and channels but cannot send messages, so
the sink calls the API directly:

```
POST /v1/projects/{project}/messages
Authorization: Bearer <project API key>
Photon-Version: 2026-07-01
Idempotency-Key: <stable, hashed delivery id>
```

```json
{
  "content": {"type": "text", "format": "plain", "text": "[tracker] ..."},
  "senderId": "pho_usr_...",
  "spaceId": "pho_spc_..."
}
```

The body and the `Photon-Version` value match the documented
`sendMessage` operation. The idempotency header is a hash of the logical
delivery id: Photon only accepts visible ASCII (1–255 characters), while task
ids and agent names may contain spaces or unicode.

A `202 Accepted` means Photon persisted the message for asynchronous delivery;
it is **not** proof that the recipient saw it. The sink treats any 2xx as
accepted and logs a sanitized failure otherwise. Tokens, authorization headers
and full message bodies are never logged, and the configured token is redacted
from upstream error text. Outbound text is whitespace-collapsed, bounded to
1024 characters, and scrubs credential-shaped strings (bearer tokens, Photon,
GitHub, `sk-` and AWS keys, and `key=…`/`token: …` assignments) before delivery
or logging.

Do not commit Photon ids, tokens or channel handles. Configure them through the
deployment environment (for example an `.env` that is gitignored) and verify
with the Photon CLI's read-only commands before enabling live mode.

## iMessage onboarding (shared line)

A shared iMessage line is not an open outbound channel. To send a notification:

1. **Assign the recipient.** A shared-line assignment binds one person's phone
   number or iMessage email to an agent number. The CLI can create a phone
   assignment:

   ```bash
   photon project platform imessage assignment create \
     --phone-number <E.164> \
     --idempotency-key <unique-key> \
     --project <pho_prj_...> --json
   ```

   An iMessage email handle has to be assigned from the Photon dashboard; the
   CLI cannot create it. Creating an assignment is a mutation and uses plan
   capacity, so it needs explicit approval.
2. **Let the recipient start the conversation.** The assignment is `pending`
   until the person texts the agent number; then it becomes `received`. A
   shared line cannot send an unsolicited first message, cannot post in groups,
   and sends only to a peer who has messaged it since the assignment.
3. **Read the conversation ids.** From the inbound message, use `space.id` as
   `PHOTON_SPACE_ID` and `receivedBy.id` as `PHOTON_SENDER_ID` (plus the project
   id and project key).
4. **Send only after approval.** A live send is visible to the recipient, so
   set `NOTIFY_DRY_RUN=false` only for the approved test.

Costs, as of the Photon Beta documentation (verify with
`photon project billing overview --project <id> --json`):

- Free: no base fee and 25 shared iMessage assignments per project.
- Pro: $25/month with 100 shared assignments.
- Dedicated iMessage line: Business plan, $250 per line per month (not
  available on Free).
- iMessage sends have no per-message fee. SMS, MMS, voice and email are billed
  per use beyond plan allowances.

## Verification status

Read-only checks confirmed an authenticated Photon account and an iMessage
project in shared mode. At the time of review the project had no assignments,
no messages and no webhooks, so there was no space to send into. Consequently:

- the HTTP request shape, headers and idempotency behaviour are covered by a
  mock server only;
- no assignment was created, no recipient was onboarded and **no live message
  was sent**;
- live delivery is not verified until a recipient completes step 2 above and
  one approved send is observed end to end.

## Chief-compatible interface

`Notification` is a self-describing JSON event (`tracker.notification/v2`) and
`NotificationSink` is the delivery seam. The event carries `audience`
(`internal` | `human`), the optional human `label` and an `audience_reason` for
operators:

```go
type NotificationSink interface {
    SendNotification(context.Context, Notification) error
}
```

A future Chief/event consumer can implement the interface, or consume the same
struct from a queue, without changing the projection or de-duplication logic.
`LogSink` is the dry-run implementation; `PhotonSink` is the first real one and
is only given human events. An internal consumer implements the same interface
and receives `audience=internal` events.

## Limitations

- One workspace per process (`NOTIFY_WORKSPACE`); run another instance or
  extend the loop to iterate workspaces if needed.
- De-duplication and escalation state is in memory. A restart re-primes from
  the current dashboard, which avoids replay but forgets prior deliveries and
  restarts an escalation clock.
- No delivery receipt: `202` is acceptance, not confirmation.
- The loop needs database access at start-up; if the workspace is unknown it
  logs and retries on the next tick.
- A shared iMessage line requires a per-recipient assignment and an inbound
  message first, so notifications are replies into an existing conversation,
  not open outbound messages.
- Ownership quality depends on checkpoints setting `next_actor`. When they do
  not, the safe default is internal/dashboard, not a guessed human request.

## Verification

```bash
go test -run 'TestClaimedNoCheckpoint|TestBuildNotifications|TestAwaitingApproval|TestHumanOwned|TestUnknownAndUnassigned|TestAgentOwned|TestEscalation|TestDispatcher|TestPhotonSink|TestNotifyConfig|TestNotificationDeliveryID|TestSanitizeText' ./...
go test ./...
```

The tests use recording sinks, a mock HTTP server and the real dashboard
derivation. They reproduce the claimed-without-checkpoint incident, assert the
human sink stays empty while the internal event and dashboard warning remain,
and cover approval/decision, explicit human action, unknown owner, failed/stale
agents, bounded escalation, recovery, dedupe, repeated scans, workspace
separation and credential redaction. They never contact Photon or send a
message.

