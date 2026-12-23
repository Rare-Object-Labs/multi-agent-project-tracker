package main

// Dashboard: a read-only projection over the existing documents, tasks,
// actors and change feed. It deliberately adds no tables and no migrations:
// checkpoints are ordinary versioned documents whose metadata (or legacy
// markdown/JSON content) carries a versioned, self-describing payload.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	dashboardSchema    = "tracker.dashboard/v1"
	checkpointSchemaV1 = "tracker.checkpoint/v1"
	checkpointKind     = "checkpoint"
	checkpointTag      = "checkpoint"
)

// Derived task states. These are evidence-based answers, not the native queue
// status: a claimed row alone never proves that an agent is running.
const (
	statusQueued      = "queued"
	statusRunning     = "running"
	statusBlocked     = "blocked"
	statusInterrupted = "interrupted"
	statusStale       = "stale"
	statusUnknown     = "unknown"
	statusDone        = "done"
	statusFailed      = "failed"
	statusDeferred    = "deferred"
	statusCancelled   = "cancelled"
	statusIdle        = "idle"
	// statusSuperseded is a native failure whose canonical checkpoint explicitly
	// says it was superseded by a verified completed replacement. It is not a
	// success: the raw failed row, result and failure history are preserved.
	statusSuperseded = "superseded"
)

// Manual handoff states, kept in their own block so the existing constants keep
// their formatting.
const (
	statusAwaitingReview   = "awaiting_review"
	statusAwaitingApproval = "awaiting_approval"
)

var statusOrder = map[string]int{
	statusBlocked: 0, statusAwaitingApproval: 1, statusAwaitingReview: 2,
	statusInterrupted: 3, statusStale: 4, statusUnknown: 5, statusRunning: 6,
	statusQueued: 7, statusFailed: 8, statusSuperseded: 9, statusDeferred: 10,
	statusCancelled: 11, statusDone: 12, statusIdle: 13,
}

var taskStatuses = map[string]bool{
	statusQueued: true, statusRunning: true, statusBlocked: true,
	statusInterrupted: true, statusStale: true, statusUnknown: true,
	statusDone: true, statusFailed: true, statusDeferred: true, statusCancelled: true,
	statusAwaitingReview: true, statusAwaitingApproval: true, statusSuperseded: true,
}

var uuidRe = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// DashboardEvidence is a normalised proof item. Legacy checkpoints may carry a
// bare string, a URL, or an object; all of those become one of these.
type DashboardEvidence struct {
	Kind    string     `json:"kind"`
	Ref     string     `json:"ref,omitempty"`
	Summary string     `json:"summary,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

// DashboardBlocker is an explicit reason a task cannot progress. Its presence
// is what makes a derived status "blocked".
type DashboardBlocker struct {
	Code    string     `json:"code,omitempty"`
	Summary string     `json:"summary"`
	Ref     string     `json:"ref,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
}

// Checkpoint is the normalised form of one checkpoint document version.
type Checkpoint struct {
	Schema         string              `json:"schema"`
	SchemaVersion  int                 `json:"schema_version"`
	TaskID         string              `json:"task_id,omitempty"`
	TaskIDFromTag  bool                `json:"task_id_from_tag,omitempty"`
	Project        string              `json:"project,omitempty"`
	Plan           string              `json:"plan,omitempty"`
	Repo           string              `json:"repo,omitempty"`
	Branch         string              `json:"branch,omitempty"`
	PR             string              `json:"pr,omitempty"`
	Commit         string              `json:"commit,omitempty"`
	Milestone      string              `json:"milestone,omitempty"`
	DependsOn      []string            `json:"depends_on,omitempty"`
	Actor          string              `json:"actor,omitempty"`
	Session        string              `json:"session,omitempty"`
	RawStatus      string              `json:"raw_status,omitempty"`
	Status         string              `json:"status"`
	Seq            int                 `json:"checkpoint_seq"`
	SeqSynthesized bool                `json:"seq_synthesized,omitempty"`
	At             time.Time           `json:"checkpoint_at"`
	AtSynthesized  bool                `json:"at_synthesized,omitempty"`
	Evidence       []DashboardEvidence `json:"evidence,omitempty"`
	Tests          []DashboardEvidence `json:"tests,omitempty"`
	Blocker        *DashboardBlocker   `json:"blocker,omitempty"`
	// Resolution is an explicit checkpoint verdict such as "superseded". It is
	// metadata on the existing checkpoint document, not a schema change.
	Resolution    string    `json:"resolution,omitempty"`
	SupersededBy  string    `json:"superseded_by,omitempty"`
	NextAction    string    `json:"next_action,omitempty"`
	NextActor     string    `json:"next_actor,omitempty"`
	CurrentStep   string    `json:"current_step,omitempty"`
	Summary       string    `json:"summary,omitempty"`
	Files         []string  `json:"files,omitempty"`
	Notes         string    `json:"notes,omitempty"`
	DocID         string    `json:"doc_id,omitempty"`
	DocSlug       string    `json:"doc_slug,omitempty"`
	DocVersion    int       `json:"doc_version,omitempty"`
	DocUpdatedAt  time.Time `json:"doc_updated_at,omitempty"`
	Legacy        bool      `json:"legacy,omitempty"`
	ParseWarnings []string  `json:"parse_warnings,omitempty"`
}

// TaskView joins a task row with its latest checkpoint and the structured bits
// of its payload/result. Raw payload and result stay attached for drill-down.
type TaskView struct {
	ID               string              `json:"id"`
	Title            string              `json:"title"`
	NativeStatus     string              `json:"native_status"`
	Status           string              `json:"status"`
	StatusReason     string              `json:"status_reason"`
	StatusSource     string              `json:"status_source"`
	Project          string              `json:"project"`
	Plan             string              `json:"plan,omitempty"`
	Repo             string              `json:"repo,omitempty"`
	Branch           string              `json:"branch,omitempty"`
	PR               string              `json:"pr,omitempty"`
	Commit           string              `json:"commit,omitempty"`
	Milestone        string              `json:"milestone,omitempty"`
	DependsOn        []string            `json:"depends_on,omitempty"`
	Actor            string              `json:"actor,omitempty"`
	Session          string              `json:"session,omitempty"`
	ClaimedBy        string              `json:"claimed_by,omitempty"`
	ClaimedAt        *time.Time          `json:"claimed_at,omitempty"`
	ClaimExpiresAt   *time.Time          `json:"claim_expires_at,omitempty"`
	ClaimExpired     bool                `json:"claim_expired"`
	Attempts         int                 `json:"attempts"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
	LatestCheckpoint *Checkpoint         `json:"latest_checkpoint,omitempty"`
	CheckpointCount  int                 `json:"checkpoint_count"`
	Evidence         []DashboardEvidence `json:"evidence,omitempty"`
	Blocker          *DashboardBlocker   `json:"blocker,omitempty"`
	Resolution       string              `json:"resolution,omitempty"`
	SupersededBy     string              `json:"superseded_by,omitempty"`
	NextAction       string              `json:"next_action,omitempty"`
	NextActor        string              `json:"next_actor,omitempty"`
	CurrentStep      string              `json:"current_step,omitempty"`
	Summary          string              `json:"summary,omitempty"`
	ResultStatus     string              `json:"result_status,omitempty"`
	Payload          json.RawMessage     `json:"payload,omitempty"`
	Result           json.RawMessage     `json:"result,omitempty"`
	Warnings         []string            `json:"warnings,omitempty"`
}

// ProjectSummary groups tasks and checkpoints by project name.
type ProjectSummary struct {
	Name               string         `json:"name"`
	TaskCount          int            `json:"task_count"`
	CheckpointCount    int            `json:"checkpoint_count"`
	StatusCounts       map[string]int `json:"status_counts"`
	Milestones         []Milestone    `json:"milestones"`
	Agents             []string       `json:"agents"`
	BlockerCount       int            `json:"blocker_count"`
	LatestCheckpointAt *time.Time     `json:"latest_checkpoint_at,omitempty"`
	LatestActivityAt   *time.Time     `json:"latest_activity_at,omitempty"`
	NextActions        []string       `json:"next_actions,omitempty"`
	Closed             bool           `json:"closed"`
	Status             string         `json:"status"`
	ClosedOn           string         `json:"closed_on,omitempty"`
	Closeout           string         `json:"closeout,omitempty"`
	UnfinishedCount    int            `json:"unfinished_count,omitempty"`
	Warnings           []string       `json:"warnings,omitempty"`
}

// projectClosure is the explicit folio-level lifecycle state for a project.
type projectClosure struct {
	Closed   bool
	ClosedOn string
	Closeout string
}

// Milestone is a named slice of a project (from checkpoint/task metadata).
type Milestone struct {
	Name         string         `json:"name"`
	TaskCount    int            `json:"task_count"`
	StatusCounts map[string]int `json:"status_counts"`
	TaskIDs      []string       `json:"task_ids"`
}

// DependencyEdge is a task -> prerequisite edge, with both derived states so a
// dashboard can show whether the blocker is actually finished.
type DependencyEdge struct {
	TaskID          string `json:"task_id"`
	TaskTitle       string `json:"task_title,omitempty"`
	TaskStatus      string `json:"task_status"`
	DependsOn       string `json:"depends_on"`
	DependsOnTitle  string `json:"depends_on_title,omitempty"`
	DependsOnStatus string `json:"depends_on_status,omitempty"`
	Resolved        bool   `json:"resolved"`
}

// AgentSummary is an actor/session view assembled from actors, claims and
// checkpoints. Status uses the same evidence rules as tasks.
type AgentSummary struct {
	Name             string         `json:"name"`
	FirstSeen        *time.Time     `json:"first_seen,omitempty"`
	LastSeen         *time.Time     `json:"last_seen,omitempty"`
	ActionCount      int64          `json:"action_count"`
	Status           string         `json:"status"`
	StatusReason     string         `json:"status_reason"`
	Sessions         []string       `json:"sessions,omitempty"`
	CheckpointCount  int            `json:"checkpoint_count"`
	LatestCheckpoint *Checkpoint    `json:"latest_checkpoint,omitempty"`
	ClaimedTaskIDs   []string       `json:"claimed_task_ids,omitempty"`
	TaskStatusCounts map[string]int `json:"task_status_counts"`
	BlockerCount     int            `json:"blocker_count"`
}

// CheckpointRevision is one historical version of a checkpoint document. The
// document itself is the current checkpoint; revisions are the history.
type CheckpointRevision struct {
	DocID     string    `json:"doc_id"`
	DocSlug   string    `json:"doc_slug"`
	Version   int       `json:"version"`
	Author    string    `json:"author"`
	At        time.Time `json:"at"`
	SizeBytes int64     `json:"size_bytes"`
}

// DashboardEvent adds a human summary to a change-feed event.
type DashboardEvent struct {
	Event
	Summary string `json:"summary"`
}

type dashboardSnapshot struct {
	Now         time.Time
	Tasks       []*TaskView
	TaskByID    map[string]*TaskView
	Checkpoints []*Checkpoint
	Latest      map[string]*Checkpoint
	CPByTask    map[string][]*Checkpoint
	Actors      []Actor
	Events      []DashboardEvent
	Docs        []Document
	Folios      []Document
	ClaimTTL    time.Duration
	StaleAfter  time.Duration
}

// --- small, legacy-tolerant JSON helpers -------------------------------------

func normKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer("_", "", "-", "", " ", "", ".", "", "/", "").Replace(s)
}

func lookup(m map[string]any, keys ...string) any {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	norm := make(map[string]any, len(m))
	for k, v := range m {
		norm[normKey(k)] = v
	}
	for _, k := range keys {
		if v, ok := norm[normKey(k)]; ok {
			return v
		}
	}
	return nil
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case map[string]any:
		for _, k := range []string{"summary", "message", "text", "value", "name", "id", "ref", "url"} {
			if s := asString(lookup(x, k)); s != "" {
				return s
			}
		}
		return ""
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := asString(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func asStrings(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		if strings.Contains(s, ",") {
			var out []string
			for _, p := range strings.Split(s, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
			return out
		}
		return []string{s}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s := asString(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		if s := asString(v); s != "" {
			return []string{s}
		}
		return nil
	}
}

func asInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func asTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, !x.IsZero()
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{
			time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05",
			"2006-01-02", time.RFC1123, time.RFC822,
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, true
			}
		}
	case float64:
		// Unix seconds or milliseconds.
		if x > 1e12 {
			return time.UnixMilli(int64(x)), true
		}
		return time.Unix(int64(x), 0), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			if n > 1e12 {
				return time.UnixMilli(n), true
			}
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}

func decodeObject(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

// flattenCheckpoint unwraps a nested "checkpoint" object, if present.
func flattenCheckpoint(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := map[string]any{}
	if nested, ok := lookup(m, "checkpoint").(map[string]any); ok {
		for k, v := range nested {
			out[k] = v
		}
	}
	for k, v := range m {
		if k == "checkpoint" {
			continue
		}
		out[k] = v
	}
	return out
}

// flattenContainers pulls known wrapper objects up without letting a nested
// value overwrite an explicit top-level one. This handles payloads such as
// {"task": {...}, "context": {"git": {...}}} without guessing at arbitrary keys.
func flattenContainers(m map[string]any) map[string]any {
	var walk func(map[string]any, int) map[string]any
	walk = func(cur map[string]any, depth int) map[string]any {
		out := map[string]any{}
		if depth < 4 {
			for k, v := range cur {
				child, ok := v.(map[string]any)
				if !ok {
					continue
				}
				switch normKey(k) {
				case "task", "context", "metadata", "payload", "checkpoint", "project", "result",
					"outcome", "git", "repo", "repository", "agent", "session", "links", "pr",
					"pullrequest", "ci", "tests":
					for ck, cv := range walk(child, depth+1) {
						if _, exists := out[ck]; !exists {
							out[ck] = cv
						}
					}
				}
			}
		}
		// The current level wins over anything inherited from a wrapper.
		for k, v := range cur {
			out[k] = v
		}
		return out
	}
	return walk(m, 0)
}

// --- checkpoint parsing -----------------------------------------------------

var kvLineRe = regexp.MustCompile(`^\s*(?:[-*+]\s*)?(?:#{1,6}\s*)?(?:\*\*|__)?([A-Za-z][A-Za-z0-9 _./-]{0,48}?)(?:\*\*|__)?\s*:\s*(.*)$`)
var headingRe = regexp.MustCompile(`^\s*#{1,6}\s+(.+?)\s*$`)

// parseStructuredContent recovers a map from a legacy checkpoint's content. It
// accepts a whole JSON object, a fenced JSON block, or simple markdown
// "Key: value" lines (including headings followed by a value or bullet list).
func parseStructuredContent(content string) map[string]any {
	s := strings.TrimSpace(content)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "{") {
		if m := decodeObject([]byte(s)); m != nil {
			return m
		}
	}
	// Fenced JSON: ```json { ... } ```
	for _, fence := range []string{"```json", "```JSON", "```"} {
		if i := strings.Index(s, fence); i >= 0 {
			rest := s[i+len(fence):]
			if j := strings.Index(rest, "```"); j >= 0 {
				block := strings.TrimSpace(rest[:j])
				if strings.HasPrefix(block, "{") {
					if m := decodeObject([]byte(block)); m != nil {
						return m
					}
				}
			}
		}
	}

	out := map[string]any{}
	lines := strings.Split(s, "\n")
	pendingHeading := ""
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if m := headingRe.FindStringSubmatch(line); m != nil {
			pendingHeading = strings.TrimSpace(m[1])
			continue
		}
		key, val := "", ""
		matched := false
		if m := kvLineRe.FindStringSubmatch(line); m != nil {
			key, val = strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
			matched = true
		} else if pendingHeading != "" {
			key, val = pendingHeading, trimmed
			pendingHeading = ""
			matched = true
		}
		if !matched || key == "" {
			continue
		}
		// Collect an empty value's following bullet block (Evidence:, Depends on:, ...).
		if val == "" {
			var items []any
			for i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next == "" {
					break
				}
				if strings.HasPrefix(next, "- ") || strings.HasPrefix(next, "* ") || strings.HasPrefix(next, "+ ") {
					items = append(items, strings.TrimSpace(next[2:]))
					i++
					continue
				}
				break
			}
			if len(items) > 0 {
				val = ""
				addKV(out, key, items)
				continue
			}
		}
		addKV(out, key, parseScalar(val))
	}
	if len(out) == 0 {
		return map[string]any{"notes": s}
	}
	return out
}

func addKV(m map[string]any, key string, val any) {
	// List-shaped fields accumulate (two Evidence: blocks, two bullets); a
	// scalar like Status: keeps the last explicit value instead of becoming
	// "running, blocked".
	switch normKey(key) {
	case "evidence", "proof", "proofs", "artifacts", "verification", "tests",
		"testevidence", "checks", "files", "changedfiles", "paths",
		"dependson", "dependencies", "dependency", "blockedby":
		if prev, ok := m[key]; ok {
			var items []any
			add := func(v any) {
				if arr, ok := v.([]any); ok {
					items = append(items, arr...)
				} else {
					items = append(items, v)
				}
			}
			add(prev)
			add(val)
			m[key] = items
			return
		}
	}
	m[key] = val
}

func parseScalar(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if (strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}")) ||
		(strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]")) {
		var v any
		if json.Unmarshal([]byte(s), &v) == nil {
			return v
		}
	}
	return strings.Trim(s, "`\"'")
}

func evidenceFrom(v any) DashboardEvidence {
	switch x := v.(type) {
	case string:
		return DashboardEvidence{Kind: "note", Summary: strings.TrimSpace(x)}
	case map[string]any:
		e := DashboardEvidence{
			Kind:    firstNonEmpty(asString(lookup(x, "kind", "type")), "note"),
			Ref:     asString(lookup(x, "ref", "id", "url", "sha", "commit", "path")),
			Summary: asString(lookup(x, "summary", "message", "text", "description", "title")),
		}
		if t, ok := asTime(lookup(x, "at", "time", "timestamp")); ok {
			e.At = &t
		}
		if e.Summary == "" {
			e.Summary = e.Ref
		}
		return e
	default:
		s := asString(v)
		if s == "" {
			return DashboardEvidence{}
		}
		return DashboardEvidence{Kind: "note", Summary: s}
	}
}

func asEvidence(v any) []DashboardEvidence {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		out := make([]DashboardEvidence, 0, len(x))
		for _, item := range x {
			e := evidenceFrom(item)
			if e.Summary != "" || e.Ref != "" {
				out = append(out, e)
			}
		}
		return out
	case map[string]any:
		// Either one evidence object or a map keyed by evidence kind.
		if lookup(x, "summary", "message", "ref", "url", "kind", "type") != nil {
			e := evidenceFrom(x)
			if e.Summary != "" || e.Ref != "" {
				return []DashboardEvidence{e}
			}
			return nil
		}
		var out []DashboardEvidence
		for k, item := range x {
			e := evidenceFrom(item)
			if e.Kind == "note" {
				e.Kind = k
			}
			if e.Summary != "" || e.Ref != "" {
				out = append(out, e)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
		return out
	default:
		if e := evidenceFrom(v); e.Summary != "" || e.Ref != "" {
			return []DashboardEvidence{e}
		}
		return nil
	}
}

func asBlocker(v any) *DashboardBlocker {
	switch x := v.(type) {
	case nil:
		return nil
	case bool:
		if !x {
			return nil
		}
		return &DashboardBlocker{Summary: "blocked"}
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return &DashboardBlocker{Summary: strings.TrimSpace(x)}
	case []any:
		var parts []string
		for _, item := range x {
			if b := asBlocker(item); b != nil && b.Summary != "" {
				parts = append(parts, b.Summary)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return &DashboardBlocker{Summary: strings.Join(parts, "; ")}
	case map[string]any:
		b := &DashboardBlocker{
			Code:    asString(lookup(x, "code", "reason", "kind", "type")),
			Summary: asString(lookup(x, "summary", "message", "text", "description", "title")),
			Ref:     asString(lookup(x, "ref", "id", "url", "task_id")),
		}
		if t, ok := asTime(lookup(x, "since", "at", "time", "timestamp")); ok {
			b.Since = &t
		}
		if b.Summary == "" {
			b.Summary = b.Code
		}
		if b.Summary == "" && b.Ref == "" {
			return nil
		}
		return b
	default:
		s := asString(v)
		if s == "" {
			return nil
		}
		return &DashboardBlocker{Summary: s}
	}
}

func normalizeCheckpointStatus(raw string) string {
	switch normKey(raw) {
	case "running", "inprogress", "active", "working", "started", "executing":
		return statusRunning
	case "blocked", "waiting", "waitingondependency", "needsinput", "paused", "onhold", "stuck":
		return statusBlocked
	case "interrupted", "crashed", "aborted", "canceled", "cancelled", "killed", "lost":
		return statusInterrupted
	case "awaitingreview", "review", "inreview", "pendingreview", "needsreview", "readyforreview", "reviewpending", "codereview":
		return statusAwaitingReview
	case "awaitingapproval", "pendingapproval", "needsapproval", "approvalpending", "awaitingauthorization", "authorizationpending", "awaitingauth", "signoff":
		return statusAwaitingApproval
	case "done", "complete", "completed", "success", "succeeded", "merged", "finished":
		return statusDone
	case "failed", "error", "errored", "failure":
		return statusFailed
	case "queued", "open", "pending", "todo", "ready", "unclaimed":
		return statusQueued
	case "stale":
		return statusStale
	default:
		return statusUnknown
	}
}

// normalizeTaskDisposition recognises an explicit terminal non-failure outcome
// in a task result. It is deliberately separate from checkpoint status
// normalisation, where "cancelled" is an alias for interrupted.
func normalizeTaskDisposition(raw string) string {
	switch normKey(raw) {
	case "deferred", "postponed", "shelved", "parked":
		return statusDeferred
	case "cancelled", "canceled", "abandoned", "dropped", "wontfix":
		return statusCancelled
	default:
		return ""
	}
}

// resultDisposition reads only an explicit status/state/outcome/disposition
// field. Free-form disposition prose is not treated as a terminal status.
func resultDisposition(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	m, ok := v.(map[string]any)
	if !ok {
		return normalizeTaskDisposition(asString(v))
	}
	m = flattenContainers(m)
	return normalizeTaskDisposition(asString(lookup(m, "status", "state", "outcome", "disposition")))
}

func isTerminalStatus(s string) bool { return s == statusDone || s == statusFailed }

// blockerDisposition classifies well-known handoff blocker codes without
// hiding genuine blockers: unknown codes stay ordinary blockers.
func blockerDisposition(code string) string {
	switch normKey(code) {
	case "review", "awaitingreview", "pendingreview", "needsreview", "readyforreview", "codereview":
		return statusAwaitingReview
	case "approval", "awaitingapproval", "pendingapproval", "needsapproval", "authorization", "awaitingauthorization", "signoff":
		return statusAwaitingApproval
	default:
		return ""
	}
}

// isWaitingStatus and isFailureStatus are the contract notification dispatchers
// should use: waiting for a human is neither a failure nor active execution.
func isWaitingStatus(s string) bool {
	return s == statusAwaitingReview || s == statusAwaitingApproval
}

func isFailureStatus(s string) bool { return s == statusFailed }

// awaitingStatus reports an explicit manual handoff. A genuine blocker on the
// same checkpoint wins, so a real dependency is never re-labelled as review.
func awaitingStatus(cp *Checkpoint) string {
	if cp == nil {
		return ""
	}
	if isWaitingStatus(cp.Status) {
		if cp.Blocker != nil && blockerDisposition(cp.Blocker.Code) == "" {
			return ""
		}
		return cp.Status
	}
	if cp.Blocker != nil {
		return blockerDisposition(cp.Blocker.Code)
	}
	return ""
}

func awaitingActor(cp *Checkpoint, status string) string {
	if cp != nil && cp.NextActor != "" {
		return cp.NextActor
	}
	if status == statusAwaitingApproval {
		return "you"
	}
	return "reviewer"
}

func awaitingReason(cp *Checkpoint, status string) string {
	action := ""
	if cp != nil {
		action = cp.NextAction
	}
	if action == "" {
		if status == statusAwaitingApproval {
			action = "approve the requested action"
		} else {
			action = "review the completed work"
		}
	}
	label := "review"
	if status == statusAwaitingApproval {
		label = "approval"
	}
	return fmt.Sprintf("awaiting %s from %s: %s", label, awaitingActor(cp, status), action)
}

// parseCheckpointDocument normalises metadata first, then fills gaps from a
// legacy document's content. Metadata wins when both carry the same field.
func parseCheckpointDocument(doc *Document, content string) *Checkpoint {
	cp := &Checkpoint{
		Schema:       "tracker.checkpoint/legacy",
		Status:       statusUnknown,
		DocID:        doc.ID,
		DocSlug:      doc.Slug,
		DocVersion:   doc.Version,
		DocUpdatedAt: doc.UpdatedAt,
		At:           doc.UpdatedAt,
	}
	meta := flattenCheckpoint(decodeObject(doc.Metadata))
	merged := map[string]any{}
	if contentMap := parseStructuredContent(content); contentMap != nil {
		for k, v := range contentMap {
			merged[k] = v
		}
	}
	for k, v := range meta {
		merged[k] = v
	}
	merged = flattenCheckpoint(merged)

	if schema := asString(lookup(merged, "schema", "$schema")); schema != "" {
		cp.Schema = schema
	}
	cp.SchemaVersion = asInt(lookup(merged, "schema_version", "schemaVersion"))
	schemaVersionMissing := cp.SchemaVersion == 0
	if schemaVersionMissing && cp.Schema == checkpointSchemaV1 {
		cp.SchemaVersion = 1
	}
	cp.Legacy = cp.Schema != checkpointSchemaV1

	cp.TaskID = asString(lookup(merged, "task_id", "task", "taskId", "work_item", "workitem"))
	if cp.TaskID == "" {
		for _, tag := range doc.Tags {
			if strings.HasPrefix(tag, "task:") {
				cp.TaskID = strings.TrimSpace(strings.TrimPrefix(tag, "task:"))
				cp.TaskIDFromTag = true
				break
			}
		}
	}
	if cp.TaskID == "" {
		cp.TaskID = uuidRe.FindString(doc.Slug)
	}

	cp.Project = asString(lookup(merged, "project", "project_name", "projectName", "project_slug"))
	cp.Plan = asString(lookup(merged, "plan", "plan_path", "plan_doc", "planDoc"))
	cp.Repo = asString(lookup(merged, "repo", "repository", "repo_url", "repoUrl"))
	cp.Branch = asString(lookup(merged, "branch", "git_branch", "head_branch"))
	cp.PR = asString(lookup(merged, "pr", "pr_url", "pull_request", "pullRequest", "pull_request_url"))
	cp.Commit = asString(lookup(merged, "commit", "commit_sha", "head_commit", "sha"))
	cp.Milestone = asString(lookup(merged, "milestone", "milestone_id", "phase"))
	cp.DependsOn = asStrings(lookup(merged, "depends_on", "dependencies", "dependency", "blocked_by"))
	cp.Actor = asString(lookup(merged, "actor", "agent", "agent_id", "created_by", "updated_by"))
	cp.Session = asString(lookup(merged, "session", "session_id", "sessionId"))
	cp.RawStatus = asString(lookup(merged, "status", "state", "phase"))
	cp.Status = normalizeCheckpointStatus(cp.RawStatus)
	cp.Seq = asInt(lookup(merged, "checkpoint_seq", "checkpointSeq", "seq", "sequence", "checkpoint_number"))
	if cp.Seq == 0 {
		cp.Seq = doc.Version
		cp.SeqSynthesized = true
	}
	if t, ok := asTime(lookup(merged, "checkpoint_at", "at", "timestamp", "time", "recorded_at", "updated_at")); ok {
		cp.At = t
	} else {
		// document.updated_at moves on a metadata-only patch, so it cannot prove
		// that the *checkpoint* is fresh. Keep it for ordering, mark it so the
		// status derivation can refuse to call it running.
		cp.At = doc.UpdatedAt
		cp.AtSynthesized = true
	}
	cp.Evidence = asEvidence(lookup(merged, "evidence", "proof", "proofs", "artifacts", "verification"))
	cp.Tests = asEvidence(lookup(merged, "tests", "test_evidence", "checks"))
	cp.Blocker = asBlocker(lookup(merged, "blocker", "blocked", "blocked_by", "blocking"))
	cp.Resolution = asString(lookup(merged, "resolution", "resolved_as", "outcome_resolution"))
	cp.SupersededBy = asString(lookup(merged, "superseded_by", "supersededBy", "replaced_by", "replacement_task_id"))
	cp.NextAction = asString(lookup(merged, "next_action", "nextAction", "next", "next_step", "todo"))
	cp.NextActor = asString(lookup(merged, "next_actor", "nextActor", "waiting_on", "reviewer", "approver", "requested_from", "assignee"))
	cp.CurrentStep = asString(lookup(merged, "current_step", "currentStep", "step", "working_on", "current_activity"))
	cp.Summary = asString(lookup(merged, "progress", "meaningful_progress", "latest_progress", "summary", "update"))
	cp.Files = asStrings(lookup(merged, "files", "changed_files", "paths"))
	cp.Notes = asString(lookup(merged, "notes", "note", "summary", "details"))

	if cp.TaskID == "" {
		cp.ParseWarnings = append(cp.ParseWarnings, "no task_id in metadata/content/slug; checkpoint cannot be joined to a task")
	}
	if cp.Project == "" {
		cp.ParseWarnings = append(cp.ParseWarnings, "no project in metadata/content; grouped as unassigned")
	}
	if cp.RawStatus == "" {
		cp.ParseWarnings = append(cp.ParseWarnings, "no declared status; task status stays unknown unless other evidence decides")
	}
	if cp.Schema == checkpointSchemaV1 && schemaVersionMissing {
		cp.ParseWarnings = append(cp.ParseWarnings, "schema is v1 but schema_version is missing")
	}
	if cp.AtSynthesized {
		cp.ParseWarnings = append(cp.ParseWarnings, "no checkpoint_at; document updated_at is shown but cannot prove freshness")
	}
	if cp.Summary == "" && len(cp.Evidence) > 0 {
		cp.Summary = cp.Evidence[len(cp.Evidence)-1].Summary
	}
	if cp.Summary == "" {
		cp.Summary = cp.Notes
	}
	return cp
}

// --- task payload / result parsing -----------------------------------------

type taskContext struct {
	Project    string
	Plan       string
	Repo       string
	Branch     string
	PR         string
	Commit     string
	Milestone  string
	DependsOn  []string
	Actor      string
	Session    string
	Status     string
	NextAction string
	Evidence   []DashboardEvidence
	Blocker    *DashboardBlocker
}

func parseTaskContext(raw json.RawMessage) taskContext {
	var out taskContext
	if len(raw) == 0 {
		return out
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return out
	}
	m, ok := v.(map[string]any)
	if !ok {
		// A bare string/array result still carries a status hint sometimes.
		out.Status = normalizeCheckpointStatus(asString(v))
		return out
	}
	m = flattenContainers(m)
	out.Project = asString(lookup(m, "project", "project_name", "project_slug"))
	out.Plan = asString(lookup(m, "plan", "plan_path", "plan_doc"))
	out.Repo = asString(lookup(m, "repo", "repository", "repo_url"))
	out.Branch = asString(lookup(m, "branch", "git_branch", "head_branch"))
	out.PR = asString(lookup(m, "pr", "pr_url", "pull_request", "pull_request_url"))
	out.Commit = asString(lookup(m, "commit", "commit_sha", "head_commit", "sha"))
	out.Milestone = asString(lookup(m, "milestone", "milestone_id", "phase"))
	out.DependsOn = asStrings(lookup(m, "depends_on", "dependencies", "blocked_by"))
	out.Actor = asString(lookup(m, "actor", "agent", "agent_id", "claimed_by"))
	out.Session = asString(lookup(m, "session", "session_id"))
	out.Status = normalizeCheckpointStatus(asString(lookup(m, "status", "state", "outcome")))
	out.NextAction = asString(lookup(m, "next_action", "next", "next_step", "todo"))
	out.Evidence = asEvidence(lookup(m, "evidence", "proof", "artifacts", "verification", "links"))
	out.Blocker = asBlocker(lookup(m, "blocker", "blocked", "blocked_by"))
	return out
}

// --- status derivation ------------------------------------------------------

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func uniqueStrings(vals ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range vals {
		for _, v := range list {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// deriveTaskStatus is the heart of the trust model. Native "claimed" is only a
// reservation; running requires a fresh running checkpoint. Expired claims and
// old checkpoints are stale, no evidence is unknown, and an explicit blocker
// wins over liveness.
func deriveTaskStatus(t Task, cp *Checkpoint, resultStatus string, now time.Time, claimTTL, staleAfter time.Duration) (status, reason, source string) {
	switch t.Status {
	case "done":
		return statusDone, "task queue status is done", "task"
	case "failed":
		return statusFailed, "task queue status is failed", "task"
	}

	var claimExpired bool
	if t.Status == "claimed" {
		start := t.UpdatedAt
		if t.ClaimedAt != nil {
			start = *t.ClaimedAt
		}
		claimExpired = !start.Add(claimTTL).After(now)
	}

	if waiting := awaitingStatus(cp); waiting != "" {
		return waiting, awaitingReason(cp, waiting), "checkpoint"
	}

	blocked := cp != nil && (cp.Blocker != nil || cp.Status == statusBlocked)
	fresh := checkpointFresh(cp, now, staleAfter)
	if t.Status == "open" {
		if blocked {
			return statusBlocked, "open task has an explicit blocker checkpoint", "checkpoint"
		}
		// An open row with fresh non-blocker evidence is contradictory (a manual
		// requeue after a crash, or a completion that was never recorded). Do not
		// hide it behind "queued".
		if cp != nil && fresh {
			switch cp.Status {
			case statusInterrupted:
				return statusInterrupted, "open task has a fresh interrupted checkpoint", "checkpoint"
			case statusDone, statusFailed:
				return statusInterrupted, "open task has a fresh terminal checkpoint; completion was not recorded", "checkpoint"
			case statusRunning:
				return statusUnknown, "open task has a fresh running checkpoint but no claim", "checkpoint"
			}
		}
		return statusQueued, "task is open and unclaimed", "task"
	}
	if t.Status != "claimed" {
		return statusUnknown, "unrecognised task queue status " + t.Status, "task"
	}

	if blocked {
		reason := "checkpoint reports a blocker"
		if cp != nil && cp.AtSynthesized {
			reason += " (checkpoint has no checkpoint_at; freshness is unproven)"
		} else if cp != nil && !fresh {
			reason += " (checkpoint is older than " + staleAfter.String() + ")"
		}
		return statusBlocked, reason, "checkpoint"
	}

	// A terminal result on a still-claimed row is contradictory evidence: the
	// completion was not recorded, or the row was re-claimed after a crash.
	if isTerminalStatus(resultStatus) {
		return statusInterrupted, "task result reports " + resultStatus + " but the task is still claimed", "task_result"
	}

	if cp == nil {
		if claimExpired {
			return statusStale, "claim expired and there is no checkpoint evidence", "claim"
		}
		return statusUnknown, "task is claimed but has no checkpoint evidence; claimed is not proof of running", "claim"
	}
	switch cp.Status {
	case statusInterrupted:
		return statusInterrupted, "latest checkpoint reports interrupted", "checkpoint"
	case statusDone, statusFailed:
		return statusInterrupted, "latest checkpoint reports " + cp.Status + " but the task is still claimed; completion was not recorded", "checkpoint"
	case statusRunning:
		if claimExpired {
			return statusStale, "claim expired; the last running checkpoint is not enough to prove liveness", "claim"
		}
		if cp.AtSynthesized {
			return statusUnknown, "latest running checkpoint has no checkpoint_at; document updated_at cannot prove liveness", "checkpoint"
		}
		if fresh {
			return statusRunning, "claimed with a fresh running checkpoint", "checkpoint"
		}
		return statusStale, "latest running checkpoint is older than " + staleAfter.String(), "checkpoint"
	case statusQueued:
		if claimExpired {
			return statusStale, "claim expired; latest checkpoint still says queued", "claim"
		}
		if cp.AtSynthesized {
			return statusUnknown, "claimed task has a timestamp-less queued checkpoint", "checkpoint"
		}
		return statusUnknown, "claimed task has a queued checkpoint (contradictory evidence)", "checkpoint"
	default:
		if claimExpired {
			return statusStale, "claim expired; latest checkpoint does not establish liveness", "claim"
		}
		if cp.AtSynthesized {
			return statusUnknown, "latest checkpoint has no checkpoint_at; freshness is unproven", "checkpoint"
		}
		if !fresh {
			return statusStale, "latest checkpoint is older than " + staleAfter.String(), "checkpoint"
		}
		return statusUnknown, "latest checkpoint has no recognised status", "checkpoint"
	}
}

func checkpointFresh(cp *Checkpoint, now time.Time, staleAfter time.Duration) bool {
	return cp != nil && !cp.AtSynthesized && !cp.At.IsZero() && now.Sub(cp.At) <= staleAfter
}

// --- snapshot ---------------------------------------------------------------

func (s *Server) checkpointStaleAfter() time.Duration {
	if s.cfg.CheckpointStaleAfter > 0 {
		return s.cfg.CheckpointStaleAfter
	}
	return 30 * time.Minute
}

func (s *Server) allTasks(ctx context.Context) ([]Task, error) {
	var out []Task
	for offset := 0; ; {
		tasks, total, err := s.store.ListTasks(ctx, "", 200, offset)
		if err != nil {
			return nil, err
		}
		out = append(out, tasks...)
		if len(tasks) == 0 || len(out) >= total {
			break
		}
		offset += len(tasks)
	}
	return out, nil
}

func (s *Server) checkpointDocuments(ctx context.Context) ([]Document, error) {
	seen := map[string]bool{}
	var out []Document
	add := func(docs []Document) {
		for _, d := range docs {
			if !seen[d.ID] {
				seen[d.ID] = true
				out = append(out, d)
			}
		}
	}
	for offset := 0; ; {
		docs, total, err := s.store.ListDocuments(ctx, "", checkpointKind, "", "web", "exclude", 200, offset)
		if err != nil {
			return nil, err
		}
		add(docs)
		if len(docs) == 0 || offset+len(docs) >= total {
			break
		}
		offset += len(docs)
	}
	for offset := 0; ; {
		docs, total, err := s.store.ListDocuments(ctx, "", "", checkpointTag, "web", "exclude", 200, offset)
		if err != nil {
			return nil, err
		}
		add(docs)
		if len(docs) == 0 || offset+len(docs) >= total {
			break
		}
		offset += len(docs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// folioDocuments lists the workspace's folios so project lifecycle state comes
// from explicit folio data rather than inference from tasks.
func (s *Server) folioDocuments(ctx context.Context) ([]Document, error) {
	var out []Document
	for offset := 0; ; {
		docs, total, err := s.store.ListDocuments(ctx, "", "folio", "", "web", "exclude", 200, offset)
		if err != nil {
			return nil, err
		}
		out = append(out, docs...)
		if len(docs) == 0 || offset+len(docs) >= total {
			break
		}
		offset += len(docs)
	}
	return out, nil
}

func (s *Server) buildDashboard(ctx context.Context) (*dashboardSnapshot, error) {
	now := time.Now().UTC()
	snap := &dashboardSnapshot{
		Now: now, TaskByID: map[string]*TaskView{}, Latest: map[string]*Checkpoint{},
		CPByTask: map[string][]*Checkpoint{}, ClaimTTL: s.cfg.TaskClaimTTL,
		StaleAfter: s.checkpointStaleAfter(),
	}
	if snap.ClaimTTL <= 0 {
		snap.ClaimTTL = time.Hour
	}
	tasks, err := s.allTasks(ctx)
	if err != nil {
		return nil, err
	}
	docs, err := s.checkpointDocuments(ctx)
	if err != nil {
		return nil, err
	}
	snap.Docs = docs
	folios, err := s.folioDocuments(ctx)
	if err != nil {
		return nil, err
	}
	snap.Folios = folios
	for i := range docs {
		d := &docs[i]
		var content string
		// v1 metadata is authoritative and complete enough for the dashboard;
		// legacy docs may carry everything in their markdown/JSON body.
		if asString(lookup(decodeObject(d.Metadata), "schema")) != checkpointSchemaV1 {
			if d.SizeBytes <= maxInlineContent {
				if c, cerr := s.readContent(ctx, d); cerr == nil {
					content = c
				}
			}
		}
		cp := parseCheckpointDocument(d, content)
		snap.Checkpoints = append(snap.Checkpoints, cp)
		if cp.TaskID != "" {
			snap.CPByTask[cp.TaskID] = append(snap.CPByTask[cp.TaskID], cp)
		}
	}
	sort.Slice(snap.Checkpoints, func(i, j int) bool {
		a, b := snap.Checkpoints[i], snap.Checkpoints[j]
		if a.TaskID != b.TaskID {
			return a.TaskID < b.TaskID
		}
		if a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		if !a.At.Equal(b.At) {
			return a.At.Before(b.At)
		}
		return a.DocVersion < b.DocVersion
	})
	for _, cp := range snap.Checkpoints {
		if cp.TaskID == "" {
			continue
		}
		cur := snap.Latest[cp.TaskID]
		if cur == nil || checkpointNewer(cp, cur) {
			snap.Latest[cp.TaskID] = cp
		}
	}

	for _, t := range tasks {
		cp := snap.Latest[t.ID]
		view := buildTaskView(t, cp, len(snap.CPByTask[t.ID]), now, snap.ClaimTTL, snap.StaleAfter)
		snap.Tasks = append(snap.Tasks, view)
		snap.TaskByID[view.ID] = view
	}
	reconcileSupersededTasks(snap.Tasks, snap.TaskByID)
	sort.Slice(snap.Tasks, func(i, j int) bool {
		a, b := snap.Tasks[i], snap.Tasks[j]
		if statusOrder[a.Status] != statusOrder[b.Status] {
			return statusOrder[a.Status] < statusOrder[b.Status]
		}
		return a.UpdatedAt.After(b.UpdatedAt)
	})

	if snap.Actors, err = s.store.ListActors(ctx); err != nil {
		return nil, err
	}
	events, err := s.store.recentEvents(ctx, 200)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		snap.Events = append(snap.Events, DashboardEvent{Event: e, Summary: eventSummary(e)})
	}
	return snap, nil
}

// reconcileSupersededTasks promotes a native failed task to statusSuperseded
// only on explicit, verifiable evidence:
//
//   - the queue row really is failed (a genuine failure is never rewritten),
//   - its canonical (latest) checkpoint explicitly says resolution=superseded,
//   - that checkpoint is itself terminal-done and names a different task in
//     superseded_by,
//   - and that replacement task exists in the same dashboard snapshot and is
//     derived done.
//
// Anything less stays failed: a done checkpoint without a resolution, a
// superseded claim whose replacement is missing, unfinished, failed, or in
// another workspace (the snapshot is workspace-scoped, so it is simply absent).
// The raw row, result and checkpoint history are left untouched; only the
// presentation status and two explanatory fields change.
func reconcileSupersededTasks(views []*TaskView, byID map[string]*TaskView) {
	for _, v := range views {
		if v == nil || v.NativeStatus != "failed" {
			continue
		}
		cp := v.LatestCheckpoint
		if cp == nil || cp.Status != statusDone || normKey(cp.Resolution) != "superseded" {
			continue
		}
		replacement := strings.TrimSpace(cp.SupersededBy)
		if replacement == "" || replacement == v.ID {
			continue
		}
		rep := byID[replacement]
		if rep == nil || rep.Status != statusDone {
			continue
		}
		v.Status = statusSuperseded
		v.StatusReason = fmt.Sprintf("superseded by completed replacement %s; original failure preserved", replacement)
		v.StatusSource = "checkpoint_resolution"
		v.Resolution = "superseded"
		v.SupersededBy = replacement
	}
}

func checkpointNewer(a, b *Checkpoint) bool {
	// A version-derived Seq is only meaningful inside its own document, so
	// compare explicit sequences first and fall back to time across documents.
	if !a.SeqSynthesized && !b.SeqSynthesized && a.Seq != b.Seq {
		return a.Seq > b.Seq
	}
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	if a.Seq != b.Seq {
		return a.Seq > b.Seq
	}
	return a.DocVersion > b.DocVersion
}

func buildTaskView(t Task, cp *Checkpoint, cpCount int, now time.Time, claimTTL, staleAfter time.Duration) *TaskView {
	tc := parseTaskContext(t.Payload)
	rc := parseTaskContext(t.Result)
	disposition := resultDisposition(t.Result)
	v := &TaskView{
		ID: t.ID, Title: t.Title, NativeStatus: t.Status, Attempts: t.Attempts,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ClaimedBy: t.ClaimedBy,
		ClaimedAt: t.ClaimedAt, LatestCheckpoint: cp, CheckpointCount: cpCount,
		Payload: t.Payload, Result: t.Result, ResultStatus: firstNonEmpty(disposition, rc.Status),
	}
	v.Status, v.StatusReason, v.StatusSource = deriveTaskStatus(t, cp, rc.Status, now, claimTTL, staleAfter)
	if disposition != "" && v.Status == statusFailed {
		v.Status = disposition
		v.StatusReason = "task queue status is failed, but the result explicitly reports " + disposition
		v.StatusSource = "task_result"
	}

	if t.Status == "claimed" {
		start := t.UpdatedAt
		if t.ClaimedAt != nil {
			start = *t.ClaimedAt
		}
		exp := start.Add(claimTTL)
		v.ClaimExpiresAt = &exp
		v.ClaimExpired = !exp.After(now)
	}

	v.Project = firstNonEmpty(tc.Project, cpProject(cp), rc.Project, "unassigned")
	v.Plan = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Plan }), tc.Plan, rc.Plan)
	v.Repo = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Repo }), tc.Repo, rc.Repo)
	v.Branch = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Branch }), tc.Branch, rc.Branch)
	v.PR = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.PR }), tc.PR, rc.PR)
	v.Commit = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Commit }), tc.Commit, rc.Commit)
	v.Milestone = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Milestone }), tc.Milestone, rc.Milestone)
	v.Actor = firstNonEmpty(t.ClaimedBy, cpField(cp, func(c *Checkpoint) string { return c.Actor }), tc.Actor, rc.Actor)
	v.Session = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.Session }), tc.Session, rc.Session)
	v.DependsOn = uniqueStrings(cpDepends(cp), tc.DependsOn, rc.DependsOn)
	v.Evidence = append(v.Evidence, tc.Evidence...)
	if cp != nil {
		v.Evidence = append(v.Evidence, cp.Evidence...)
		v.Evidence = append(v.Evidence, cp.Tests...)
	}
	v.Evidence = append(v.Evidence, rc.Evidence...)
	v.Blocker = firstBlocker(cpBlocker(cp), tc.Blocker, rc.Blocker)
	v.NextAction = firstNonEmpty(cpField(cp, func(c *Checkpoint) string { return c.NextAction }), rc.NextAction, tc.NextAction)
	v.NextActor = cpField(cp, func(c *Checkpoint) string { return c.NextActor })
	v.Summary = cpField(cp, func(c *Checkpoint) string { return c.Summary })
	v.CurrentStep = cpField(cp, func(c *Checkpoint) string { return c.CurrentStep })
	if v.Summary == "" && len(v.Evidence) > 0 {
		v.Summary = v.Evidence[len(v.Evidence)-1].Summary
	}
	if waiting := awaitingStatus(cp); waiting != "" {
		if v.NextActor == "" {
			v.NextActor = awaitingActor(cp, waiting)
		}
		if v.NextAction == "" {
			if waiting == statusAwaitingApproval {
				v.NextAction = "approve the requested action"
			} else {
				v.NextAction = "review the completed work"
			}
		}
	} else if v.NextActor == "" {
		switch v.Status {
		case statusRunning:
			v.NextActor = firstNonEmpty(v.Actor, "agent")
		case statusQueued:
			v.NextActor = "unassigned"
		}
	}
	if v.CurrentStep == "" {
		v.CurrentStep = v.StatusReason
	}
	if cp != nil {
		v.Warnings = append(v.Warnings, cp.ParseWarnings...)
	}
	if t.Status == "claimed" && cp == nil {
		v.Warnings = append(v.Warnings, "claimed without a checkpoint: liveness is unknown")
	}
	if t.Status == "claimed" && isTerminalStatus(rc.Status) {
		v.Warnings = append(v.Warnings, "result is terminal but the task is still claimed")
	}
	if t.Status == "claimed" && disposition != "" {
		v.Warnings = append(v.Warnings, "result reports "+disposition+" but the task is still claimed")
	}
	if cp != nil && v.Milestone == "" {
		v.Milestone = cp.Milestone
	}
	return v
}

func cpProject(cp *Checkpoint) string {
	if cp == nil {
		return ""
	}
	return cp.Project
}

func cpField(cp *Checkpoint, f func(*Checkpoint) string) string {
	if cp == nil {
		return ""
	}
	return f(cp)
}

func cpDepends(cp *Checkpoint) []string {
	if cp == nil {
		return nil
	}
	return cp.DependsOn
}

func cpBlocker(cp *Checkpoint) *DashboardBlocker {
	if cp == nil {
		return nil
	}
	return cp.Blocker
}

func firstBlocker(vals ...*DashboardBlocker) *DashboardBlocker {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func eventSummary(e Event) string {
	switch {
	case e.TaskID != nil:
		return e.Kind + " task " + *e.TaskID
	case e.Slug != nil:
		return e.Kind + " " + *e.Slug
	default:
		return e.Kind
	}
}

// recentEvents returns the newest events first. The change-feed cursor API is
// intentionally forward-only, which is right for agents and wrong for a
// dashboard overview, so this is a bounded read-only query.
func (s *Store) recentEvents(ctx context.Context, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.q(ctx).Query(ctx, `select id, ts, workspace, kind, doc_id::text, slug, actor, version, task_id, xact_id::text
		from events order by xact_id desc, id desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.TS, &e.Workspace, &e.Kind, &e.DocID, &e.Slug, &e.Actor, &e.Version, &e.TaskID, &e.XactID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) taskEvents(ctx context.Context, taskID string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.q(ctx).Query(ctx, `select id, ts, workspace, kind, doc_id::text, slug, actor, version, task_id, xact_id::text
		from events where task_id = $1 order by xact_id desc, id desc limit $2`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.TS, &e.Workspace, &e.Kind, &e.DocID, &e.Slug, &e.Actor, &e.Version, &e.TaskID, &e.XactID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- projects and agents ----------------------------------------------------

func statusCounts(tasks []*TaskView) map[string]int {
	out := map[string]int{}
	for _, s := range []string{statusBlocked, statusAwaitingApproval, statusAwaitingReview, statusInterrupted, statusStale, statusUnknown, statusRunning, statusQueued, statusFailed, statusSuperseded, statusDeferred, statusCancelled, statusDone} {
		out[s] = 0
	}
	for _, t := range tasks {
		out[t.Status]++
	}
	return out
}

// checkpointProject keeps a checkpoint under the same project as its task when
// the task exists. Task payloads are the canonical project label, so a
// checkpoint with a missing/legacy project must not split off into
// "unassigned" and disappear from that project's drill-down.
func checkpointProject(cp *Checkpoint, byID map[string]*TaskView) string {
	if cp == nil {
		return "unassigned"
	}
	if cp.TaskID != "" {
		if t := byID[cp.TaskID]; t != nil {
			return t.Project
		}
	}
	if cp.Project != "" {
		return cp.Project
	}
	return "unassigned"
}

func buildProjects(snap *dashboardSnapshot) []ProjectSummary {
	byName := map[string]*ProjectSummary{}
	get := func(name string) *ProjectSummary {
		if name == "" {
			name = "unassigned"
		}
		p := byName[name]
		if p == nil {
			p = &ProjectSummary{Name: name, StatusCounts: map[string]int{}, Status: "active"}
			byName[name] = p
		}
		return p
	}
	for _, t := range snap.Tasks {
		p := get(t.Project)
		p.TaskCount++
		p.StatusCounts[t.Status]++
		if t.Status == statusBlocked || (t.Blocker != nil && blockerDisposition(t.Blocker.Code) == "") {
			p.BlockerCount++
		}
		if taskUnfinished(t) {
			p.UnfinishedCount++
		}
		if t.Milestone != "" {
			found := false
			for i := range p.Milestones {
				if p.Milestones[i].Name == t.Milestone {
					p.Milestones[i].TaskCount++
					p.Milestones[i].StatusCounts[t.Status]++
					p.Milestones[i].TaskIDs = append(p.Milestones[i].TaskIDs, t.ID)
					found = true
					break
				}
			}
			if !found {
				p.Milestones = append(p.Milestones, Milestone{Name: t.Milestone, TaskCount: 1,
					StatusCounts: map[string]int{t.Status: 1}, TaskIDs: []string{t.ID}})
			}
		}
		if t.Actor != "" {
			p.Agents = append(p.Agents, t.Actor)
		}
		if t.NextAction != "" && !taskTerminal(t) {
			p.NextActions = append(p.NextActions, t.NextAction)
		}
		if !t.UpdatedAt.IsZero() && (p.LatestActivityAt == nil || t.UpdatedAt.After(*p.LatestActivityAt)) {
			at := t.UpdatedAt
			p.LatestActivityAt = &at
		}
	}
	for _, cp := range snap.Checkpoints {
		p := get(checkpointProject(cp, snap.TaskByID))
		p.CheckpointCount++
		if !cp.At.IsZero() && (p.LatestCheckpointAt == nil || cp.At.After(*p.LatestCheckpointAt)) {
			at := cp.At
			p.LatestCheckpointAt = &at
		}
		if cp.Actor != "" {
			p.Agents = append(p.Agents, cp.Actor)
		}
		if checkpointActionable(cp, snap) {
			p.NextActions = append(p.NextActions, cp.NextAction)
		}
		if cp.Blocker != nil && blockerDisposition(cp.Blocker.Code) == "" {
			// counted via the task when one exists; orphan checkpoints still count
			if cp.TaskID == "" || snap.TaskByID[cp.TaskID] == nil {
				p.BlockerCount++
			}
		}
	}
	closures := projectClosures(snap.Folios)
	out := make([]ProjectSummary, 0, len(byName))
	for _, p := range byName {
		p.Agents = uniqueStrings(p.Agents)
		p.NextActions = uniqueStrings(p.NextActions)
		if c, ok := closures[strings.ToLower(p.Name)]; ok && c.Closed {
			p.Closed = true
			p.Status = "closed"
			p.ClosedOn = c.ClosedOn
			p.Closeout = c.Closeout
			// Closed projects have no actionable next steps; history stays on
			// the task and checkpoint documents.
			p.NextActions = nil
			if p.UnfinishedCount > 0 {
				p.Warnings = append(p.Warnings, fmt.Sprintf("closed project still has %d unfinished task(s)", p.UnfinishedCount))
			}
			if n := p.StatusCounts[statusFailed]; n > 0 {
				p.Warnings = append(p.Warnings, fmt.Sprintf("closed project still has %d failed task(s)", n))
			}
		}
		if len(p.NextActions) > 5 {
			p.NextActions = p.NextActions[:5]
		}
		sort.Slice(p.Milestones, func(i, j int) bool { return p.Milestones[i].Name < p.Milestones[j].Name })
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].BlockerCount != out[j].BlockerCount {
			return out[i].BlockerCount > out[j].BlockerCount
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// taskTerminal reports whether a task has a terminal outcome for next-action
// purposes. A deferred or cancelled result is terminal even when the native
// queue row still says failed.
func taskTerminal(t *TaskView) bool {
	if t == nil {
		return false
	}
	switch t.Status {
	case statusDone, statusFailed, statusDeferred, statusCancelled, statusSuperseded:
		return true
	}
	return t.NativeStatus == "done" || t.NativeStatus == "failed"
}

func taskUnfinished(t *TaskView) bool {
	if t == nil || (t.NativeStatus != "open" && t.NativeStatus != "claimed") {
		return false
	}
	switch t.Status {
	case statusDone, statusFailed, statusDeferred, statusCancelled, statusSuperseded:
		return false
	}
	return true
}

// checkpointActionable keeps historical next actions out of a project's
// actionable list: only a non-terminal latest checkpoint on a non-terminal task
// contributes.
func checkpointActionable(cp *Checkpoint, snap *dashboardSnapshot) bool {
	if cp == nil || cp.NextAction == "" {
		return false
	}
	if cp.Status == statusDone || cp.Status == statusFailed {
		return false
	}
	if cp.TaskID != "" {
		if latest := snap.Latest[cp.TaskID]; latest != nil && latest != cp {
			return false
		}
		if t := snap.TaskByID[cp.TaskID]; taskTerminal(t) {
			return false
		}
	}
	return true
}

// projectClosures maps a project name to the explicit lifecycle state of its
// folio. A folio is closed when it carries the status:closed tag or its
// metadata says status=closed. Documents are already workspace-scoped.
func projectClosures(folios []Document) map[string]projectClosure {
	out := map[string]projectClosure{}
	for i := range folios {
		d := &folios[i]
		meta := decodeObject(d.Metadata)
		closed := strings.EqualFold(asString(lookup(meta, "status", "state")), "closed")
		for _, tag := range d.Tags {
			if strings.EqualFold(strings.TrimSpace(tag), "status:closed") {
				closed = true
			}
		}
		if !closed {
			continue
		}
		closure := projectClosure{
			Closed:   true,
			ClosedOn: asString(lookup(meta, "closed_on", "closed_at")),
			Closeout: asString(lookup(meta, "closeout", "closed_by")),
		}
		names := []string{d.Slug}
		for _, tag := range d.Tags {
			if strings.HasPrefix(tag, "project:") {
				names = append(names, strings.TrimPrefix(tag, "project:"))
			}
		}
		for _, name := range names {
			if name = strings.TrimSpace(name); name != "" {
				out[strings.ToLower(name)] = closure
			}
		}
	}
	return out
}

func buildAgents(snap *dashboardSnapshot) []AgentSummary {
	byName := map[string]*AgentSummary{}
	get := func(name string) *AgentSummary {
		a := byName[name]
		if a == nil {
			a = &AgentSummary{Name: name, TaskStatusCounts: map[string]int{}}
			byName[name] = a
		}
		return a
	}
	for _, actor := range snap.Actors {
		a := get(actor.Name)
		first, last := actor.FirstSeen, actor.LastSeen
		a.FirstSeen, a.LastSeen, a.ActionCount = &first, &last, actor.ActionCount
	}
	for _, cp := range snap.Checkpoints {
		if cp.Actor == "" {
			continue
		}
		a := get(cp.Actor)
		a.CheckpointCount++
		if a.LatestCheckpoint == nil || checkpointNewer(cp, a.LatestCheckpoint) {
			a.LatestCheckpoint = cp
		}
		if cp.Session != "" {
			a.Sessions = append(a.Sessions, cp.Session)
		}
	}
	for _, t := range snap.Tasks {
		names := uniqueStrings([]string{t.Actor}, []string{t.ClaimedBy})
		for _, name := range names {
			a := get(name)
			a.TaskStatusCounts[t.Status]++
			if t.Status == statusBlocked || (t.Blocker != nil && blockerDisposition(t.Blocker.Code) == "") {
				a.BlockerCount++
			}
			if t.NativeStatus == "claimed" {
				a.ClaimedTaskIDs = append(a.ClaimedTaskIDs, t.ID)
			}
		}
	}
	out := make([]AgentSummary, 0, len(byName))
	for _, a := range byName {
		a.Sessions = uniqueStrings(a.Sessions)
		a.ClaimedTaskIDs = uniqueStrings(a.ClaimedTaskIDs)
		a.Status, a.StatusReason = deriveAgentStatus(a, snap)
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if statusOrder[out[i].Status] != statusOrder[out[j].Status] {
			return statusOrder[out[i].Status] < statusOrder[out[j].Status]
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func deriveAgentStatus(a *AgentSummary, snap *dashboardSnapshot) (string, string) {
	if len(a.ClaimedTaskIDs) > 0 {
		priority := []string{statusBlocked, statusAwaitingApproval, statusAwaitingReview, statusInterrupted, statusStale, statusUnknown, statusRunning}
		for _, want := range priority {
			for _, id := range a.ClaimedTaskIDs {
				if t := snap.TaskByID[id]; t != nil && t.Status == want {
					return want, fmt.Sprintf("%d claimed task(s); one is %s: %s", len(a.ClaimedTaskIDs), want, t.StatusReason)
				}
			}
		}
	}
	if cp := a.LatestCheckpoint; cp != nil {
		if waiting := awaitingStatus(cp); waiting != "" {
			return waiting, awaitingReason(cp, waiting)
		}
		if cp.AtSynthesized {
			return statusUnknown, "latest checkpoint has no checkpoint_at; freshness is unproven"
		}
		if checkpointFresh(cp, snap.Now, snap.StaleAfter) {
			switch cp.Status {
			case statusBlocked, statusInterrupted, statusRunning:
				return cp.Status, "latest checkpoint reports " + cp.Status
			case statusAwaitingReview, statusAwaitingApproval:
				return statusBlocked, "latest checkpoint is waiting but carries a genuine blocker"
			case statusDone, statusFailed:
				return statusIdle, "latest checkpoint is terminal; no claimed work"
			case statusStale:
				return statusStale, "latest checkpoint reports stale"
			case statusQueued:
				return statusQueued, "latest checkpoint is queued; no active work"
			default:
				return statusUnknown, "latest checkpoint has no recognised status"
			}
		}
		return statusStale, "latest checkpoint is older than " + snap.StaleAfter.String()
	}
	if len(a.ClaimedTaskIDs) > 0 {
		return statusUnknown, "claimed work without checkpoint evidence"
	}
	return statusIdle, "no claimed work and no checkpoint"
}

// filterTaskViews keeps matching tasks in attention order for the overview's
// action queues.
func filterTaskViews(tasks []*TaskView, limit int, keep func(*TaskView) bool) []*TaskView {
	var out []*TaskView
	for _, t := range tasks {
		if keep(t) {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if statusOrder[out[i].Status] != statusOrder[out[j].Status] {
			return statusOrder[out[i].Status] < statusOrder[out[j].Status]
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// attentionTasks returns the evidence problems worth surfacing first.
func attentionTasks(tasks []*TaskView, limit int) []*TaskView {
	var out []*TaskView
	for _, t := range tasks {
		switch t.Status {
		case statusBlocked, statusAwaitingApproval, statusAwaitingReview, statusInterrupted, statusStale, statusUnknown:
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if statusOrder[out[i].Status] != statusOrder[out[j].Status] {
			return statusOrder[out[i].Status] < statusOrder[out[j].Status]
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
