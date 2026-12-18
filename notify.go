package main

// Outbound notifications: an opt-in, read-only projection over the dashboard's
// derived evidence. The dashboard already decides which tasks and agents need
// attention; this file turns those states into a small JSON event, suppresses
// repeats, rate-limits bursts, and hands the event to a sink. Photon is the
// human sink. The Notification type and NotificationSink interface are
// deliberately sender-agnostic so a future Chief/event consumer can reuse them
// without depending on Photon.
//
// Not every attention state is a human request. A claimed task with no
// checkpoint, a stale agent, an interrupted turn or an unknown owner is an
// agent/continuity problem: it stays in the dashboard and in the internal log,
// and never becomes an SMS. Only an explicit approval gate or a blocked task
// with an explicit human owner is routed to the human sink. A sustained
// agent-owned blocker can escalate once, after a bounded number of scans and a
// configured age, rather than paging on every tick.
//
// This adds no tables, no migrations and no event source of its own. It also
// never sends on its own: NOTIFY_ENABLED turns the loop on, and NOTIFY_DRY_RUN
// defaults to true so a half-configured deployment logs instead of messaging.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	notificationSchema = "tracker.notification/v2"
	photonAPIVersion   = "2026-07-01"

	// maxNotificationText is a hard ceiling on the whole body. Individual
	// fields are already bounded; this stops a pathological combination from
	// producing an oversized chat message.
	maxNotificationText = 1024

	// AudienceInternal events stay in the dashboard/log. AudienceHuman events
	// are the only ones a chat sink may deliver.
	audienceInternal = "internal"
	audienceHuman    = "human"

	// Human-facing labels. A human message always starts with one of these so
	// the recipient can tell an action from an FYI at a glance.
	labelActionRequired   = "ACTION REQUIRED"
	labelDecisionRequired = "DECISION REQUIRED"
	// labelNoActionRequired is reserved for a meaningful, explicitly opted-in
	// FYI milestone. The current projection never sends an FYI: routine
	// progress stays internal.
	labelNoActionRequired = "NO ACTION REQUIRED"
)

// Notification is one actionable evidence problem, flattened for delivery.
// The key is stable for the problem (workspace + kind + subject) and the
// delivery id is stable for the logical send, so a retry can be de-duplicated
// upstream without looking like a new message.
type Notification struct {
	Schema       string `json:"schema"`
	Key          string `json:"key"`
	DeliveryID   string `json:"delivery_id,omitempty"`
	Kind         string `json:"kind"`     // task.blocked | task.failed | task.interrupted | task.stale | task.unknown | task.awaiting_approval
	Audience     string `json:"audience"` // internal | human
	Label        string `json:"label,omitempty"`
	Workspace    string `json:"workspace"`
	Project      string `json:"project,omitempty"`
	TaskID       string `json:"task_id,omitempty"`
	Agent        string `json:"agent,omitempty"`
	Owner        string `json:"owner,omitempty"`
	Status       string `json:"status"`
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	NextAction   string `json:"next_action,omitempty"`
	Why          string `json:"why,omitempty"`
	Ref          string `json:"ref,omitempty"`
	DashboardRef string `json:"dashboard_ref,omitempty"`
	BlockerCode  string `json:"blocker_code,omitempty"`
	Escalated    bool   `json:"escalated,omitempty"`

	// AudienceReason explains why an event is internal or human. It is logged
	// for operators but is not part of the human message body.
	AudienceReason string    `json:"audience_reason,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
}

// Text is the human-readable body a chat sink sends. It is single-line-ish and
// bounded so a long checkpoint summary cannot turn into an unbounded message.
func (n Notification) Text() string {
	if n.Audience == audienceHuman {
		return n.humanText()
	}
	var b strings.Builder
	b.WriteString("[tracker] ")
	b.WriteString(n.Status)
	if n.Project != "" {
		b.WriteString(" · ")
		b.WriteString(n.Project)
	}
	b.WriteString(": ")
	b.WriteString(sanitizeText(n.Title, 160))
	if n.Summary != "" {
		b.WriteString(" — ")
		b.WriteString(sanitizeText(n.Summary, 280))
	}
	if n.NextAction != "" {
		b.WriteString(" | next: ")
		b.WriteString(sanitizeText(n.NextAction, 160))
	}
	if n.Ref != "" {
		b.WriteString(" | ref: ")
		b.WriteString(sanitizeText(n.Ref, 160))
	}
	if n.Agent != "" {
		b.WriteString(" | agent: ")
		b.WriteString(sanitizeText(n.Agent, 80))
	}
	return sanitizeText(b.String(), maxNotificationText)
}

// humanText is the only shape that reaches Photon. It names the required
// action or decision, the project, the reason and a dashboard reference; it
// never copies a generic task-payload next_action.
func (n Notification) humanText() string {
	var b strings.Builder
	b.WriteString("[tracker] ")
	label := n.Label
	if label == "" {
		label = labelActionRequired
	}
	b.WriteString(label)
	b.WriteString(" — ")
	if n.Project != "" {
		b.WriteString(sanitizeText(n.Project, 80))
		b.WriteString(" — ")
	}
	b.WriteString(sanitizeText(n.Title, 160))
	if n.NextAction != "" {
		b.WriteString(" | action: ")
		b.WriteString(sanitizeText(n.NextAction, 220))
	}
	why := n.Why
	if why == "" {
		why = n.Summary
	}
	if why != "" {
		b.WriteString(" | why: ")
		b.WriteString(sanitizeText(why, 280))
	}
	if n.DashboardRef != "" {
		b.WriteString(" | dashboard: ")
		b.WriteString(sanitizeText(n.DashboardRef, 160))
	}
	if n.Ref != "" {
		b.WriteString(" | ref: ")
		b.WriteString(sanitizeText(n.Ref, 160))
	}
	if n.Owner != "" && !ownerIsUnknown(n.Owner) {
		b.WriteString(" | owner: ")
		b.WriteString(sanitizeText(n.Owner, 80))
	}
	if n.Escalated {
		b.WriteString(" | escalated after bounded retry")
	}
	return sanitizeText(b.String(), maxNotificationText)
}

// Credential-shaped strings can end up inside a task title, blocker summary or
// next action. Notifications leave the tracker, so scrub the obvious shapes
// before anything is delivered or logged.
var (
	credBearer   = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	credPhoton   = regexp.MustCompile(`\bpho_[a-z]+_[A-Za-z0-9]+`)
	credGitHub   = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,})`)
	credOpenAI   = regexp.MustCompile(`\bsk-[A-Za-z0-9]{16,}`)
	credAWS      = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	credAssigned = regexp.MustCompile(`(?i)\b(api[_-]?key|secret|password|passwd|token)\s*[:=]\s*\S+`)
)

func redactCredentials(s string) string {
	s = credBearer.ReplaceAllString(s, "Bearer [redacted]")
	s = credPhoton.ReplaceAllString(s, "[redacted]")
	s = credGitHub.ReplaceAllString(s, "[redacted]")
	s = credOpenAI.ReplaceAllString(s, "[redacted]")
	s = credAWS.ReplaceAllString(s, "[redacted]")
	s = credAssigned.ReplaceAllString(s, "[redacted]")
	return s
}

func sanitizeText(s string, max int) string {
	s = redactCredentials(s)
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 {
		// Truncate by rune, not byte: cutting a multi-byte character produces
		// invalid UTF-8, which some chat transports reject.
		r := []rune(s)
		if len(r) > max {
			s = string(r[:max]) + "…"
		}
	}
	return s
}

// NotificationSink delivers one event. A sink must not mutate the event.
type NotificationSink interface {
	SendNotification(context.Context, Notification) error
}

// LogSink is the dry-run sink: it records what would have been sent, without
// the body by default, so logs can be shared without leaking checkpoint text.
type LogSink struct {
	Logf func(string, ...any)
}

func (l LogSink) SendNotification(_ context.Context, n Notification) error {
	logf := l.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	logf("notification dry-run key=%s kind=%s audience=%s label=%s workspace=%s project=%s task=%s agent=%s owner=%s status=%s",
		n.Key, n.Kind, n.Audience, n.Label, n.Workspace, n.Project, n.TaskID, n.Agent, n.Owner, n.Status)
	return nil
}

// PhotonSink sends a text message through the Photon API. The CLI cannot send
// messages, so this is a direct HTTP call: POST /v1/projects/{id}/messages.
// A 202 means Photon persisted the message for asynchronous delivery; it is not
// proof of delivery.
type PhotonSink struct {
	BaseURL   string
	ProjectID string
	SpaceID   string
	SenderID  string
	Token     string
	Client    *http.Client
}

func NewPhotonSink(cfg Config) *PhotonSink {
	return &PhotonSink{
		BaseURL:   cfg.PhotonAPIBase,
		ProjectID: cfg.PhotonProjectID,
		SpaceID:   cfg.PhotonSpaceID,
		SenderID:  cfg.PhotonSenderID,
		Token:     cfg.PhotonAPIKey,
		Client:    &http.Client{Timeout: 10 * time.Second},
	}
}

func (p *PhotonSink) SendNotification(ctx context.Context, n Notification) error {
	body, err := json.Marshal(map[string]any{
		"content": map[string]any{
			"type":   "text",
			"format": "plain",
			"text":   n.Text(),
		},
		"senderId": p.SenderID,
		"spaceId":  p.SpaceID,
	})
	if err != nil {
		return fmt.Errorf("photon: encode message: %w", err)
	}
	endpoint := strings.TrimRight(p.BaseURL, "/") + "/v1/projects/" + url.PathEscape(p.ProjectID) + "/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("photon: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Photon-Version", photonAPIVersion)
	req.Header.Set("Idempotency-Key", notificationDeliveryID(n))

	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("photon: send: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		// Redact before truncating: a token that straddles the cut would
		// otherwise leak a prefix.
		detail = []byte(strings.ReplaceAll(string(detail), p.Token, "[redacted]"))
		return fmt.Errorf("photon: %s: %s", resp.Status, sanitizeText(string(detail), 240))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// notificationDeliveryID is a stable, header-safe token for one logical send.
// Photon requires 1-255 visible ASCII characters, while a logical key can
// contain spaces, unicode or arbitrary agent names, so hash it instead of
// passing the key through. A retry with the same Notification gets the same
// token and Photon suppresses the duplicate.
func notificationDeliveryID(n Notification) string {
	base := n.DeliveryID
	if base == "" {
		base = n.Workspace + "\x00" + n.Key + ":" + n.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
	sum := sha256.Sum256([]byte(base))
	return "tracker-" + hex.EncodeToString(sum[:16])
}

// defaultHumanActors are the explicit human-owner words understood without
// deployment configuration. A real identity (for example a first name) belongs
// in NOTIFY_HUMAN_ACTORS, not in the public repository.
var defaultHumanActors = map[string]bool{
	"you": true, "user": true, "human": true, "owner": true, "me": true,
}

func humanActorSet(extra []string) map[string]bool {
	set := make(map[string]bool, len(defaultHumanActors)+len(extra))
	for k := range defaultHumanActors {
		set[k] = true
	}
	for _, v := range extra {
		if k := normKey(v); k != "" {
			set[k] = true
		}
	}
	return set
}

func ownerIsUnknown(s string) bool {
	switch normKey(s) {
	case "", "unassigned", "none", "unknown", "nobody", "tbd", "null":
		return true
	default:
		return false
	}
}

// explicitHumanOwner is deliberately conservative: ownership comes only from
// the explicit next_actor field, never from a generic next_action. Unknown or
// unassigned ownership stays internal.
func explicitHumanOwner(owner string, humans map[string]bool) bool {
	if ownerIsUnknown(owner) {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(owner))
	if strings.HasPrefix(raw, "human:") || strings.HasPrefix(raw, "user:") {
		return true
	}
	if humans == nil {
		humans = defaultHumanActors
	}
	return humans[normKey(owner)]
}

func decisionBlockerCode(code string) bool {
	switch normKey(code) {
	case "approval", "awaitingapproval", "pendingapproval", "needsapproval",
		"authorization", "awaitingauthorization", "signoff", "decision", "choose", "choice":
		return true
	default:
		return false
	}
}

// notificationTaskKind classifies a derived task status. Only attention states
// are projected. Routine awaiting_review is not one: a task that is merely
// waiting for its ordinary review should not page anyone. Failed is included so
// a failed agent is visible internally; it is never a human request by itself.
func notificationTaskKind(status string) (string, bool) {
	switch status {
	case statusBlocked:
		return "task.blocked", true
	case statusFailed:
		return "task.failed", true
	case statusInterrupted:
		return "task.interrupted", true
	case statusStale:
		return "task.stale", true
	case statusUnknown:
		return "task.unknown", true
	case statusAwaitingApproval:
		return "task.awaiting_approval", true
	default:
		return "", false
	}
}

// notificationAudience is the ownership/routing decision. It returns the
// audience, optional human label, explicit owner, the exact action a human
// should take, the reason, and a short internal routing explanation.
func notificationAudience(t *TaskView, humans map[string]bool) (audience, label, owner, action, why, reason string) {
	owner = strings.TrimSpace(t.NextActor)
	cpAction := ""
	if t.LatestCheckpoint != nil {
		cpAction = strings.TrimSpace(t.LatestCheckpoint.NextAction)
	}
	why = strings.TrimSpace(t.StatusReason)
	// Prefer the checkpoint's explicit blocker summary over a derived reason.
	if t.LatestCheckpoint != nil && t.LatestCheckpoint.Blocker != nil && t.LatestCheckpoint.Blocker.Summary != "" {
		why = t.LatestCheckpoint.Blocker.Summary
	} else if t.Blocker != nil && t.Blocker.Summary != "" {
		why = t.Blocker.Summary
	}

	switch t.Status {
	case statusAwaitingApproval:
		// An approval gate is a human decision by definition. The dashboard
		// supplies "you" when the checkpoint did not name an approver.
		return audienceHuman, labelDecisionRequired, owner,
			firstNonEmpty(cpAction, "approve the requested action"), why,
			"explicit approval gate"
	case statusBlocked:
		if explicitHumanOwner(owner, humans) {
			label := labelActionRequired
			if (t.LatestCheckpoint != nil && t.LatestCheckpoint.Blocker != nil && decisionBlockerCode(t.LatestCheckpoint.Blocker.Code)) ||
				(t.Blocker != nil && decisionBlockerCode(t.Blocker.Code)) {
				label = labelDecisionRequired
			}
			return audienceHuman, label, owner,
				firstNonEmpty(cpAction, "resolve the blocker"), why,
				"explicit human owner"
		}
		if ownerIsUnknown(owner) {
			return audienceInternal, "", owner, cpAction, why, "unknown owner; dashboard only"
		}
		return audienceInternal, "", owner, cpAction, why, "agent-owned; dashboard only"
	case statusFailed:
		return audienceInternal, "", owner, cpAction, why, "agent-owned failure; dashboard only"
	case statusInterrupted:
		return audienceInternal, "", owner, cpAction, why, "agent-owned interruption; dashboard only"
	case statusStale:
		return audienceInternal, "", owner, cpAction, why, "agent-owned stale work; dashboard only"
	case statusUnknown:
		return audienceInternal, "", owner, cpAction, why, "agent-owned or unowned continuity gap; dashboard only"
	default:
		return audienceInternal, "", owner, cpAction, why, "routine; dashboard only"
	}
}

// buildNotifications projects a dashboard snapshot into events.
//
// Alerts are task-level. Each task in an attention state (blocked, failed,
// interrupted, stale, unknown, awaiting_approval) becomes its own event. The
// event carries an audience so the dispatcher can keep internal continuity
// problems away from the human sink while still logging them.
func buildNotifications(workspace string, snap *dashboardSnapshot) []Notification {
	return buildNotificationsWithPolicy(workspace, snap, nil)
}

func buildNotificationsWithPolicy(workspace string, snap *dashboardSnapshot, humans map[string]bool) []Notification {
	if snap == nil {
		return nil
	}
	now := snap.Now.UTC()
	out := make([]Notification, 0)

	for _, t := range snap.Tasks {
		if t == nil {
			continue
		}
		kind, ok := notificationTaskKind(t.Status)
		if !ok {
			continue
		}
		agent := t.Actor
		if agent == "" {
			agent = t.ClaimedBy
		}
		audience, label, owner, action, why, reason := notificationAudience(t, humans)
		next := action
		if audience == audienceInternal && t.Status != statusBlocked {
			// Internal context may include a payload next action; it is logged,
			// never sent to the human sink. Blocked internal events keep the
			// checkpoint action so an escalation cannot smuggle in payload text.
			next = firstNonEmpty(t.NextAction, action)
		}
		n := Notification{
			Schema:         notificationSchema,
			Key:            "task:" + t.ID + ":" + t.Status,
			Kind:           kind,
			Audience:       audience,
			Label:          label,
			Workspace:      workspace,
			Project:        t.Project,
			TaskID:         t.ID,
			Agent:          agent,
			Owner:          owner,
			Status:         t.Status,
			Title:          t.Title,
			Summary:        t.StatusReason,
			NextAction:     next,
			Why:            why,
			Ref:            t.PR,
			DashboardRef:   dashboardTaskRef(t.ID),
			AudienceReason: reason,
			OccurredAt:     now,
		}
		if t.Blocker != nil {
			n.BlockerCode = t.Blocker.Code
			if t.Blocker.Ref != "" {
				n.Ref = t.Blocker.Ref
			}
			if t.Blocker.Summary != "" {
				n.Summary = t.Blocker.Summary
			}
		}
		out = append(out, n)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return dedupeNotifications(out)
}

func dashboardTaskRef(id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	return "/dashboard/tasks/" + url.PathEscape(id)
}

func dedupeNotifications(in []Notification) []Notification {
	out := in[:0]
	seen := map[string]bool{}
	for _, n := range in {
		if seen[n.Key] {
			continue
		}
		seen[n.Key] = true
		out = append(out, n)
	}
	return out
}

// notificationDigest is the material fingerprint. A status, audience, owner or
// action change re-notifies; a dashboard refresh that changes only timestamps
// does not.
func notificationDigest(n Notification) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		n.Kind, n.Status, n.Audience, n.Label, n.Project, n.TaskID, n.Agent, n.Owner,
		n.Title, n.Summary, n.NextAction, n.Why, n.Ref, n.DashboardRef, n.BlockerCode,
	}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

type notificationSeen struct {
	// digest is the fingerprint of the *base* (internal) problem. Escalation is
	// tracked separately so promoting one incident does not look like a new
	// problem and restart its clock on the next scan.
	digest    string
	delivery  string
	delivered bool
	escalated bool
	firstSeen time.Time
	scans     int
}

// NotificationDispatcher owns the de-duplication, escalation and rate-limit
// state. It is safe for one goroutine; the server runs one loop per process.
type NotificationDispatcher struct {
	// Sink is the human sink (Photon in production). InternalSink is optional:
	// when set, internal events are also handed to it for tests or a future
	// internal consumer; otherwise they are only logged. Internal events never
	// reach Sink.
	Sink          NotificationSink
	InternalSink  NotificationSink
	Logf          func(string, ...any)
	Now           func() time.Time
	Interval      time.Duration
	MaxPerWindow  int
	Window        time.Duration
	NotifyInitial bool

	HumanActors   map[string]bool
	EscalateAfter time.Duration
	EscalateScans int

	primed map[string]bool
	seen   map[string]notificationSeen
	sent   []time.Time
}

func NewNotificationDispatcher(sink NotificationSink, cfg Config) *NotificationDispatcher {
	return &NotificationDispatcher{
		Sink:          sink,
		Logf:          func(string, ...any) {},
		Now:           func() time.Time { return time.Now().UTC() },
		Interval:      cfg.NotifyInterval,
		MaxPerWindow:  cfg.NotifyMaxPerWindow,
		Window:        cfg.NotifyWindow,
		NotifyInitial: cfg.NotifyInitial,
		HumanActors:   humanActorSet(cfg.NotifyHumanActors),
		EscalateAfter: cfg.NotifyEscalateAfter,
		EscalateScans: cfg.NotifyEscalateScans,
	}
}

func (d *NotificationDispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *NotificationDispatcher) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

func (d *NotificationDispatcher) allow(now time.Time) bool {
	if d.MaxPerWindow <= 0 || d.Window <= 0 {
		return true
	}
	cutoff := now.Add(-d.Window)
	kept := d.sent[:0]
	for _, at := range d.sent {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	d.sent = kept
	return len(d.sent) < d.MaxPerWindow
}

// shouldEscalate bounds exhaustion: an agent-owned blocker becomes a one-time
// human escalation only after both the scan count and the age threshold are met.
func (d *NotificationDispatcher) shouldEscalate(prev notificationSeen, now time.Time) bool {
	if d.EscalateAfter <= 0 || d.EscalateScans <= 0 {
		return false
	}
	if prev.firstSeen.IsZero() {
		return false
	}
	return prev.scans >= d.EscalateScans && now.Sub(prev.firstSeen) >= d.EscalateAfter
}

func (d *NotificationDispatcher) escalate(n Notification, age time.Duration, scans int) Notification {
	agentAction := strings.TrimSpace(n.NextAction)
	n.Audience = audienceHuman
	n.Label = labelActionRequired
	n.Escalated = true
	n.AudienceReason = fmt.Sprintf(
		"agent-owned blocker unresolved for %s across %d scans; automatic escalation",
		age.Round(time.Minute), scans)
	// The human action must be concrete and human-owned. Do not repeat the
	// agent's own blocked next step as if the human should perform it.
	n.NextAction = "Investigate the unresolved blocker or assign a human owner in Tracker"
	why := firstNonEmpty(n.Why, n.Summary)
	if agentAction != "" {
		why = firstNonEmpty(why, "agent-owned blocker unresolved") + "; agent was trying: " + agentAction
	}
	n.Why = why
	return n
}

func notificationSeenKey(workspace, key string) string {
	return workspace + "\x00" + key
}

func notificationSeenSuffix(seenKey string) (workspace, key string, ok bool) {
	i := strings.IndexByte(seenKey, 0)
	if i < 0 {
		return "", "", false
	}
	return seenKey[:i], seenKey[i+1:], true
}

// RunOnce reconciles the snapshot's actionable events with the in-memory state
// and delivers anything new. The first pass primes the state: by default it
// records existing problems without messaging, so a restart does not replay
// every old blocker. NOTIFY_INITIAL=true changes that.
//
// Internal events are logged (and optionally handed to InternalSink) but never
// go to Sink. Human events use Sink, the dedupe state and the rate limit. A key
// that disappears is forgotten, so the same problem can notify again if it
// returns. A failed human send leaves the entry un-delivered; the next pass
// retries with the same delivery id and the rate limit still applies. A
// sustained agent-owned blocker may be promoted to a single human escalation.
func (d *NotificationDispatcher) RunOnce(ctx context.Context, workspace string, snap *dashboardSnapshot) (sent, failed int) {
	if d.Sink == nil && d.InternalSink == nil {
		return 0, 0
	}
	if d.seen == nil {
		d.seen = map[string]notificationSeen{}
	}
	humans := d.HumanActors
	if humans == nil {
		humans = defaultHumanActors
	}
	notes := buildNotificationsWithPolicy(workspace, snap, humans)
	current := make(map[string]Notification, len(notes))
	for _, n := range notes {
		current[n.Key] = n
	}

	// Forget disappeared keys in this workspace only, so a second workspace
	// cannot erase another workspace's state.
	for seenKey := range d.seen {
		ws, key, ok := notificationSeenSuffix(seenKey)
		if !ok || ws != workspace {
			continue
		}
		if _, still := current[key]; !still {
			delete(d.seen, seenKey)
		}
	}

	now := d.now()
	if !d.primed[workspace] && !d.NotifyInitial {
		if d.primed == nil {
			d.primed = map[string]bool{}
		}
		d.primed[workspace] = true
		for key, n := range current {
			d.seen[notificationSeenKey(workspace, key)] = notificationSeen{
				digest: notificationDigest(n), delivered: true, firstSeen: now, scans: 1,
			}
		}
		if len(current) > 0 {
			d.logf("notifications: primed workspace=%s with %d existing actionable item(s); not sending", workspace, len(current))
		}
		return 0, 0
	}
	if d.primed == nil {
		d.primed = map[string]bool{}
	}
	d.primed[workspace] = true

	keys := make([]string, 0, len(current))
	for key := range current {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		n := current[key]
		seenKey := notificationSeenKey(workspace, key)
		prev, ok := d.seen[seenKey]
		digest := notificationDigest(n)
		if !ok || prev.digest != digest {
			// A new or materially changed problem starts a fresh incident: its
			// exhaustion clock, delivery attempt and any prior escalation reset.
			prev = notificationSeen{digest: digest, firstSeen: now}
		}
		if prev.firstSeen.IsZero() {
			prev.firstSeen = now
		}
		prev.scans++

		// Promote once, after a bounded age and scan count. The escalation is
		// remembered on the incident so later scans do not re-send the internal
		// event or escalate again; recovery (key disappearing) forgets it.
		// Unknown/unassigned owners stay internal: there is no human to page.
		if n.Audience == audienceInternal && n.Kind == "task.blocked" &&
			!ownerIsUnknown(n.Owner) && !prev.escalated && d.shouldEscalate(prev, now) {
			prev.escalated = true
			prev.delivered = false
			prev.delivery = ""
		}
		if prev.escalated {
			n = d.escalate(n, now.Sub(prev.firstSeen), prev.scans)
		}
		d.seen[seenKey] = prev

		if prev.delivered {
			continue
		}
		if prev.delivery == "" {
			prev.delivery = fmt.Sprintf("%s:%s:%s", workspace, key, now.Format("20060102T150405.000000000Z"))
		}
		d.seen[seenKey] = prev
		n.DeliveryID = prev.delivery

		if n.Audience == audienceInternal {
			if d.InternalSink != nil {
				if err := d.InternalSink.SendNotification(ctx, n); err != nil {
					failed++
					d.logf("notifications: internal delivery failed key=%s kind=%s: %v", key, n.Kind, err)
					continue
				}
			}
			prev.delivered = true
			d.seen[seenKey] = prev
			d.logf("notifications: internal key=%s kind=%s reason=%s workspace=%s project=%s task=%s agent=%s owner=%s status=%s",
				key, n.Kind, n.AudienceReason, n.Workspace, n.Project, n.TaskID, n.Agent, n.Owner, n.Status)
			continue
		}

		if !d.allow(now) {
			d.logf("notifications: rate limit reached (%d per %s); deferring key=%s", d.MaxPerWindow, d.Window, key)
			continue
		}
		if d.Sink == nil {
			d.logf("notifications: human event with no human sink configured key=%s label=%s", key, n.Label)
			continue
		}
		// Count the attempt, not just the success: a persistent failure must not
		// bypass the rate limit by retrying on every tick.
		d.sent = append(d.sent, now)
		if err := d.Sink.SendNotification(ctx, n); err != nil {
			failed++
			d.logf("notifications: human delivery failed key=%s kind=%s label=%s: %v", key, n.Kind, n.Label, err)
			continue
		}
		prev.delivered = true
		d.seen[seenKey] = prev
		sent++
		d.logf("notifications: human delivered key=%s kind=%s label=%s workspace=%s project=%s task=%s agent=%s owner=%s escalated=%t",
			key, n.Kind, n.Label, n.Workspace, n.Project, n.TaskID, n.Agent, n.Owner, n.Escalated)
	}
	return sent, failed
}

// runNotificationLoop is the opt-in background loop. Each pass scopes a
// connection to the configured workspace (RLS) and reuses the same read-only
// dashboard projection the HTTP surface serves.
func (s *Server) runNotificationLoop(ctx context.Context, d *NotificationDispatcher) {
	interval := d.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	s.runNotificationsOnce(ctx, d)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runNotificationsOnce(ctx, d)
		}
	}
}

func (s *Server) runNotificationsOnce(ctx context.Context, d *NotificationDispatcher) {
	workspace := s.cfg.NotifyWorkspace
	if workspace == "" {
		workspace = s.cfg.DefaultWorkspace
	}
	sctx, release, err := s.store.Scoped(ctx, workspace)
	if err != nil {
		d.logf("notifications: scope workspace=%s: %v", workspace, err)
		return
	}
	defer release()
	sctx = context.WithValue(sctx, reqWSKey{}, reqWS{name: workspace, confined: true})
	snap, err := s.buildDashboard(sctx)
	if err != nil {
		d.logf("notifications: build dashboard workspace=%s: %v", workspace, err)
		return
	}
	d.RunOnce(sctx, workspace, snap)
}
