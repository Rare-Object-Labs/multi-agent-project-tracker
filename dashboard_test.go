package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func dashDoc(slug, metadata string, tags ...string) *Document {
	return &Document{
		ID: "doc-" + slug, Slug: slug, Title: slug, Kind: checkpointKind,
		Tags: tags, Metadata: json.RawMessage(metadata), Version: 3,
		UpdatedAt: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC),
	}
}

func TestParseCheckpointV1Metadata(t *testing.T) {
	doc := dashDoc("checkpoints/demo/11111111-1111-4111-8111-111111111111", `{
		"schema":"tracker.checkpoint/v1","schema_version":1,
		"task_id":"11111111-1111-4111-8111-111111111111","project":"example-project",
		"repo":"example-org/example-repo","plan":"example-project/dashboard-plan.md",
		"branch":"feat/example","pr":"https://example.invalid/pr/1","commit":"abc1234",
		"milestone":"M1","depends_on":["dep-1","dep-2"],"actor":"agent-a","session":"ses_1",
		"status":"running","checkpoint_seq":4,"checkpoint_at":"2026-12-07T11:30:00Z",
		"evidence":[{"kind":"commit","ref":"abc1234","summary":"backend"},"go test ./..."],
		"blocker":null,"next_action":"wire the UI"
	}`)
	cp := parseCheckpointDocument(doc, "")
	if cp.Schema != checkpointSchemaV1 || cp.SchemaVersion != 1 || cp.Legacy {
		t.Fatalf("schema = %q v%d legacy=%v", cp.Schema, cp.SchemaVersion, cp.Legacy)
	}
	if cp.TaskID != "11111111-1111-4111-8111-111111111111" || cp.Project != "example-project" {
		t.Fatalf("task/project = %q/%q", cp.TaskID, cp.Project)
	}
	if cp.Status != statusRunning || cp.Seq != 4 || cp.At.Format(time.RFC3339) != "2026-12-07T11:30:00Z" {
		t.Fatalf("status/seq/at = %q/%d/%s", cp.Status, cp.Seq, cp.At)
	}
	if cp.Branch != "feat/example" || cp.PR == "" || cp.Commit != "abc1234" || cp.Milestone != "M1" {
		t.Fatalf("repo fields: %+v", cp)
	}
	if len(cp.DependsOn) != 2 || len(cp.Evidence) != 2 || cp.NextAction != "wire the UI" {
		t.Fatalf("deps/evidence/next = %v/%v/%q", cp.DependsOn, cp.Evidence, cp.NextAction)
	}
	if cp.Blocker != nil {
		t.Fatalf("blocker = %+v, want nil", cp.Blocker)
	}
}

func TestParseCheckpointLegacyMarkdown(t *testing.T) {
	doc := dashDoc("notes/old-checkpoint", `{}`, "checkpoint", "task:11111111-1111-4111-8111-111111111111")
	content := `# Checkpoint

Project: legacy-project
Status: in_progress
Branch: old-branch
Evidence:
- commit deadbee
- tests pass
Blocker: waiting for review
Next action: address review
`
	cp := parseCheckpointDocument(doc, content)
	if !cp.Legacy {
		t.Fatal("expected legacy checkpoint")
	}
	if cp.TaskID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("task from tag = %q", cp.TaskID)
	}
	if cp.Project != "legacy-project" || cp.Status != statusRunning || cp.Branch != "old-branch" {
		t.Fatalf("parsed = %+v", cp)
	}
	if cp.Blocker == nil || cp.Blocker.Summary != "waiting for review" {
		t.Fatalf("blocker = %+v", cp.Blocker)
	}
	if len(cp.Evidence) != 2 || cp.NextAction != "address review" {
		t.Fatalf("evidence/next = %v/%q", cp.Evidence, cp.NextAction)
	}
}

func TestParseCheckpointLegacyJSONFence(t *testing.T) {
	doc := dashDoc("old/task", `{"title":"legacy"}`)
	content := "Summary\n\n```json\n{\"task\":\"t-legacy\",\"state\":\"blocked\",\"project\":\"p\",\"blocked_by\":\"dependency x\"}\n```\n"
	cp := parseCheckpointDocument(doc, content)
	if cp.TaskID != "t-legacy" || cp.Status != statusBlocked || cp.Project != "p" {
		t.Fatalf("parsed = %+v", cp)
	}
	if cp.Blocker == nil || cp.Blocker.Summary != "dependency x" {
		t.Fatalf("blocker = %+v", cp.Blocker)
	}
}

func TestParseTaskContextLegacyNested(t *testing.T) {
	raw := json.RawMessage(`{
		"task":{"project":"p1","milestone":"M2"},
		"context":{"git":{"repo":"org/repo","branch":"b1","commit":"c1"}},
		"plan":"example-project/dashboard-plan.md",
		"depends_on":"dep-a, dep-b",
		"evidence":{"commit":"c1","tests":"ok"},
		"blocked_by":"waiting"
	}`)
	tc := parseTaskContext(raw)
	if tc.Project != "p1" || tc.Milestone != "M2" || tc.Repo != "org/repo" || tc.Branch != "b1" || tc.Commit != "c1" {
		t.Fatalf("parsed = %+v", tc)
	}
	if len(tc.DependsOn) != 2 || tc.Plan == "" || tc.Blocker == nil {
		t.Fatalf("deps/plan/blocker = %v/%q/%+v", tc.DependsOn, tc.Plan, tc.Blocker)
	}
	if len(tc.Evidence) != 2 {
		t.Fatalf("evidence = %+v", tc.Evidence)
	}
}

func TestDeriveTaskStatusEvidenceMatrix(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ttl, stale := time.Hour, 30*time.Minute
	fresh := now.Add(-5 * time.Minute)
	old := now.Add(-45 * time.Minute)
	claimedFresh := now.Add(-10 * time.Minute)
	claimedExpired := now.Add(-2 * time.Hour)

	task := func(status string, claimed *time.Time) Task {
		return Task{ID: "t1", Title: "t", Status: status, ClaimedAt: claimed, UpdatedAt: now.Add(-time.Minute)}
	}
	cp := func(status string, at time.Time, blocker *DashboardBlocker) *Checkpoint {
		return &Checkpoint{TaskID: "t1", Status: status, At: at, Blocker: blocker}
	}
	cases := []struct {
		name   string
		task   Task
		cp     *Checkpoint
		result string
		want   string
	}{
		{"open is queued", task("open", nil), nil, "", statusQueued},
		{"open with blocker", task("open", nil), cp(statusUnknown, fresh, &DashboardBlocker{Summary: "x"}), "", statusBlocked},
		{"open with fresh interrupted checkpoint", task("open", nil), cp(statusInterrupted, fresh, nil), "", statusInterrupted},
		{"open with fresh running checkpoint is contradictory", task("open", nil), cp(statusRunning, fresh, nil), "", statusUnknown},
		{"claimed without checkpoint is not running", task("claimed", &claimedFresh), nil, "", statusUnknown},
		{"fresh running checkpoint", task("claimed", &claimedFresh), cp(statusRunning, fresh, nil), "", statusRunning},
		{"running checkpoint without checkpoint_at is unknown", task("claimed", &claimedFresh), &Checkpoint{TaskID: "t1", Status: statusRunning, At: fresh, AtSynthesized: true}, "", statusUnknown},
		{"old running checkpoint is stale", task("claimed", &claimedFresh), cp(statusRunning, old, nil), "", statusStale},
		{"expired claim beats fresh checkpoint", task("claimed", &claimedExpired), cp(statusRunning, fresh, nil), "", statusStale},
		{"blocked wins", task("claimed", &claimedFresh), cp(statusRunning, old, &DashboardBlocker{Summary: "x"}), "", statusBlocked},
		{"interrupted", task("claimed", &claimedFresh), cp(statusInterrupted, fresh, nil), "", statusInterrupted},
		{"terminal checkpoint without completion", task("claimed", &claimedFresh), cp(statusDone, fresh, nil), "", statusInterrupted},
		{"terminal result without completion", task("claimed", &claimedFresh), nil, statusDone, statusInterrupted},
		{"queued checkpoint on claimed task is contradictory", task("claimed", &claimedFresh), cp(statusQueued, fresh, nil), "", statusUnknown},
		{"unknown checkpoint status", task("claimed", &claimedFresh), cp(statusUnknown, fresh, nil), "", statusUnknown},
		{"done native", task("done", nil), cp(statusInterrupted, old, nil), "", statusDone},
		{"failed native", task("failed", nil), nil, "", statusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, _ := deriveTaskStatus(tc.task, tc.cp, tc.result, now, ttl, stale)
			if got != tc.want {
				t.Fatalf("status = %q (%s), want %q", got, reason, tc.want)
			}
		})
	}
}

func TestBuildProjectsAndAgents(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := &TaskView{ID: "t1", Title: "one", Project: "p", Status: statusRunning, NativeStatus: "claimed", Actor: "agent-a", Milestone: "M1", UpdatedAt: now}
	t2 := &TaskView{ID: "t2", Title: "two", Project: "p", Status: statusBlocked, NativeStatus: "claimed", Actor: "agent-a", Milestone: "M1", UpdatedAt: now}
	t3 := &TaskView{ID: "t3", Title: "three", Project: "q", Status: statusStale, NativeStatus: "claimed", Actor: "agent-b", UpdatedAt: now}
	// Deliberately no project on the checkpoint: it must join its task's project.
	cp := &Checkpoint{TaskID: "t1", Actor: "agent-a", Status: statusRunning, Seq: 1, At: now}
	snap := &dashboardSnapshot{
		Now: now, StaleAfter: 30 * time.Minute, ClaimTTL: time.Hour,
		Tasks:       []*TaskView{t1, t2, t3},
		TaskByID:    map[string]*TaskView{"t1": t1, "t2": t2, "t3": t3},
		Checkpoints: []*Checkpoint{cp}, CPByTask: map[string][]*Checkpoint{"t1": {cp}},
		Latest: map[string]*Checkpoint{"t1": cp},
	}
	projects := buildProjects(snap)
	if len(projects) != 2 {
		t.Fatalf("projects = %+v", projects)
	}
	var p *ProjectSummary
	for i := range projects {
		if projects[i].Name == "p" {
			p = &projects[i]
		}
	}
	if p == nil || p.TaskCount != 2 || p.CheckpointCount != 1 || p.BlockerCount != 1 || len(p.Milestones) != 1 || p.Milestones[0].TaskCount != 2 {
		t.Fatalf("project p = %+v", p)
	}
	agents := buildAgents(snap)
	if len(agents) != 2 {
		t.Fatalf("agents = %+v", agents)
	}
	if agents[0].Name != "agent-a" || agents[0].Status != statusBlocked {
		t.Fatalf("agent order/status = %+v", agents)
	}
}

func TestClaimedCheckpointStatusIsNotRunning(t *testing.T) {
	if got := normalizeCheckpointStatus("claimed"); got != statusUnknown {
		t.Fatalf("normalize(claimed) = %q, want unknown (a claim is not liveness)", got)
	}
}

func TestCheckpointNewerPrefersTimeForSynthesizedSeq(t *testing.T) {
	now := time.Now()
	explicitOld := &Checkpoint{Seq: 1, At: now.Add(-time.Hour)}
	synthHigh := &Checkpoint{Seq: 99, SeqSynthesized: true, At: now}
	if !checkpointNewer(synthHigh, explicitOld) {
		t.Fatal("a version-derived seq must not outrank a newer explicit checkpoint")
	}
	explicitNew := &Checkpoint{Seq: 2, At: now.Add(-2 * time.Hour)}
	if !checkpointNewer(explicitNew, explicitOld) {
		t.Fatal("explicit sequences should still be compared")
	}
}

func TestDeriveAgentStatusDoesNotCallFreshQueuedCheckpointStale(t *testing.T) {
	now := time.Now()
	snap := &dashboardSnapshot{Now: now, StaleAfter: 30 * time.Minute}
	a := &AgentSummary{Name: "a", LatestCheckpoint: &Checkpoint{Status: statusQueued, At: now.Add(-time.Minute)}}
	if got, reason := deriveAgentStatus(a, snap); got != statusQueued {
		t.Fatalf("status = %q (%s), want queued", got, reason)
	}
	a.LatestCheckpoint = &Checkpoint{Status: statusRunning, At: now.Add(-time.Minute), AtSynthesized: true}
	if got, reason := deriveAgentStatus(a, snap); got != statusUnknown {
		t.Fatalf("synthesized timestamp status = %q (%s), want unknown", got, reason)
	}
}

func TestRepeatedEvidenceBlocksFlatten(t *testing.T) {
	m := parseStructuredContent("Evidence:\n- one\n- two\n\nEvidence:\n- three\n- four\n")
	ev := asEvidence(lookup(m, "evidence"))
	if len(ev) != 4 {
		t.Fatalf("evidence = %+v, want 4 entries", ev)
	}
}

func TestParseStructuredContentDuplicateKeysAndHeadings(t *testing.T) {
	content := "## Status\nrunning\n\nEvidence:\n- one\n- two\n\nStatus: blocked\n"
	m := parseStructuredContent(content)
	if got := asString(lookup(m, "status")); got != "blocked" {
		t.Fatalf("status = %q, want the last explicit value blocked (%+v)", got, m)
	}
	ev := asEvidence(lookup(m, "evidence"))
	if len(ev) != 2 {
		t.Fatalf("evidence = %+v", ev)
	}
}

func findProject(projects []ProjectSummary, name string) *ProjectSummary {
	for i := range projects {
		if projects[i].Name == name {
			return &projects[i]
		}
	}
	return nil
}

func TestTaskResultDispositionIsTerminalButGenuineFailureStaysFailed(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		result string
		want   string
	}{
		{
			"real deferred result",
			`{"reason":"The user explicitly directed that infrastructure is out of scope.","status":"deferred","disposition":"cancelled from current project scope by user; not a technical failure","next_action":"None for Example Project."}`,
			statusDeferred,
		},
		{"explicit cancelled", `{"status":"cancelled"}`, statusCancelled},
		{"canceled spelling", `{"status":"canceled"}`, statusCancelled},
		{"genuine failure", `{"status":"failed","reason":"tests failed"}`, statusFailed},
		{"no result stays failed", ``, statusFailed},
		{"done result does not hide a failed native row", `{"status":"done"}`, statusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := Task{ID: "t", Title: "t", Status: "failed", UpdatedAt: now}
			if tc.result != "" {
				task.Result = json.RawMessage(tc.result)
			}
			v := buildTaskView(task, nil, 0, now, time.Hour, 30*time.Minute)
			if v.Status != tc.want {
				t.Fatalf("status = %q (%s), want %q", v.Status, v.StatusReason, tc.want)
			}
			if v.NativeStatus != "failed" {
				t.Fatalf("native status = %q, want failed preserved for audit", v.NativeStatus)
			}
		})
	}
}

func TestProjectClosureAndActionableNextSteps(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	closedFolio := Document{ID: "folio-deploy", Slug: "example-ops", Kind: "folio", Tags: []string{"status:closed"},
		Metadata: json.RawMessage(`{"status":"closed","closed_on":"2026-12-08","closeout":"example-ops/state.md"}`)}
	metaFolio := Document{ID: "folio-meta", Slug: "meta-closed", Kind: "folio", Metadata: json.RawMessage(`{"status":"closed"}`)}
	activeFolio := Document{ID: "folio-active", Slug: "active", Kind: "folio", Metadata: json.RawMessage(`{}`)}

	deferred := &TaskView{ID: "t-def", Project: "example-ops", Status: statusDeferred, NativeStatus: "failed", NextAction: "Reopen only as a separate task", UpdatedAt: now}
	done := &TaskView{ID: "t-done", Project: "example-ops", Status: statusDone, NativeStatus: "done", NextAction: "obsolete follow-up", UpdatedAt: now}
	open := &TaskView{ID: "t-open", Project: "example-ops", Status: statusRunning, NativeStatus: "claimed", NextAction: "finish the real work", UpdatedAt: now}
	metaDone := &TaskView{ID: "t-meta", Project: "meta-closed", Status: statusDone, NativeStatus: "done", UpdatedAt: now}
	active := &TaskView{ID: "t-active", Project: "active", Status: statusRunning, NativeStatus: "claimed", NextAction: "active next", UpdatedAt: now}
	activeDone := &TaskView{ID: "t-active-done", Project: "active", Status: statusDone, NativeStatus: "done", NextAction: "old task next", UpdatedAt: now}

	cpDone := &Checkpoint{TaskID: "t-done", Status: statusDone, Seq: 2, At: now, NextAction: "historical done next"}
	cpRunning := &Checkpoint{TaskID: "t-open", Status: statusRunning, Seq: 3, At: now, NextAction: "checkpoint next"}
	cpActiveDone := &Checkpoint{TaskID: "t-active-done", Status: statusDone, Seq: 1, At: now, NextAction: "old checkpoint next"}

	snap := &dashboardSnapshot{
		Now:         now,
		Folios:      []Document{closedFolio, metaFolio, activeFolio},
		Tasks:       []*TaskView{deferred, done, open, metaDone, active, activeDone},
		TaskByID:    map[string]*TaskView{"t-def": deferred, "t-done": done, "t-open": open, "t-meta": metaDone, "t-active": active, "t-active-done": activeDone},
		Checkpoints: []*Checkpoint{cpDone, cpRunning, cpActiveDone},
		Latest:      map[string]*Checkpoint{"t-done": cpDone, "t-open": cpRunning, "t-active-done": cpActiveDone},
	}
	projects := buildProjects(snap)

	closed := findProject(projects, "example-ops")
	if closed == nil || !closed.Closed || closed.Status != "closed" {
		t.Fatalf("closed project = %+v", closed)
	}
	if closed.ClosedOn != "2026-12-08" || closed.Closeout != "example-ops/state.md" {
		t.Fatalf("closure metadata = %+v", closed)
	}
	if len(closed.NextActions) != 0 {
		t.Fatalf("closed project next actions = %v, want none", closed.NextActions)
	}
	if closed.UnfinishedCount != 1 || len(closed.Warnings) == 0 {
		t.Fatalf("closed project must flag unfinished work: %+v", closed)
	}

	if meta := findProject(projects, "meta-closed"); meta == nil || !meta.Closed {
		t.Fatalf("metadata-only closure = %+v", meta)
	}
	activeP := findProject(projects, "active")
	if activeP == nil || activeP.Closed || activeP.Status != "active" {
		t.Fatalf("active project = %+v", activeP)
	}
	if len(activeP.NextActions) != 1 || activeP.NextActions[0] != "active next" {
		t.Fatalf("active next actions = %v, want only the live one", activeP.NextActions)
	}
}

func TestAwaitingStatusAliases(t *testing.T) {
	if got := normalizeCheckpointStatus("pending_review"); got != statusAwaitingReview {
		t.Fatalf("pending_review = %q, want %q", got, statusAwaitingReview)
	}
	if got := normalizeCheckpointStatus("awaiting_approval"); got != statusAwaitingApproval {
		t.Fatalf("awaiting_approval = %q, want %q", got, statusAwaitingApproval)
	}
	if got := normalizeCheckpointStatus("dependency"); got != statusUnknown {
		t.Fatalf("dependency = %q, want unknown", got)
	}
}

func TestAwaitingStatesAreDistinctFromBlockedAndRunning(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-5 * time.Minute)
	old := now.Add(-3 * time.Hour)
	claimed := now.Add(-10 * time.Minute)
	ttl, stale := time.Hour, 30*time.Minute
	task := func(status string) Task {
		return Task{ID: "t1", Title: "t", Status: status, ClaimedAt: &claimed, UpdatedAt: now.Add(-time.Minute)}
	}
	cases := []struct {
		name string
		task Task
		cp   *Checkpoint
		want string
	}{
		{"review is not running", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusAwaitingReview, At: fresh, NextAction: "inspect diff"}, statusAwaitingReview},
		{"approval survives an expired claim", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusAwaitingApproval, At: old, NextAction: "approve deploy"}, statusAwaitingApproval},
		{"legacy review blocker code", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusBlocked, At: fresh, Blocker: &DashboardBlocker{Code: "review", Summary: "please review"}}, statusAwaitingReview},
		{"legacy approval blocker code", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusBlocked, At: fresh, Blocker: &DashboardBlocker{Code: "approval", Summary: "approve"}}, statusAwaitingApproval},
		{"genuine blocker is preserved", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusBlocked, At: fresh, Blocker: &DashboardBlocker{Code: "dependency", Summary: "waiting on x"}}, statusBlocked},
		{"genuine blocker beats awaiting status", task("claimed"), &Checkpoint{TaskID: "t1", Status: statusAwaitingReview, At: fresh, Blocker: &DashboardBlocker{Code: "dependency", Summary: "waiting on x"}}, statusBlocked},
		{"done stays done", task("done"), &Checkpoint{TaskID: "t1", Status: statusAwaitingReview, At: fresh}, statusDone},
		{"failed stays failed", task("failed"), &Checkpoint{TaskID: "t1", Status: statusAwaitingReview, At: fresh}, statusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, _ := deriveTaskStatus(tc.task, tc.cp, "", now, ttl, stale)
			if got != tc.want {
				t.Fatalf("status = %q (%s), want %q", got, reason, tc.want)
			}
		})
	}
}

func TestBuildTaskViewExposesProgressOwnerAndStep(t *testing.T) {
	now := time.Now().UTC()
	cp := &Checkpoint{
		TaskID: "t1", Status: statusAwaitingReview, At: now, Seq: 2,
		NextAction: "inspect the diff", NextActor: "chatgpt",
		CurrentStep: "tests passed; waiting for review",
		Summary:     "added closed-project handling", Session: "ses_demo",
	}
	task := Task{ID: "t1", Title: "t", Status: "claimed", ClaimedAt: &now, UpdatedAt: now}
	v := buildTaskView(task, cp, 1, now, time.Hour, 30*time.Minute)
	if v.Status != statusAwaitingReview {
		t.Fatalf("status = %q (%s)", v.Status, v.StatusReason)
	}
	if v.NextActor != "chatgpt" || v.Summary != "added closed-project handling" || v.CurrentStep != "tests passed; waiting for review" {
		t.Fatalf("visibility fields = actor %q summary %q step %q", v.NextActor, v.Summary, v.CurrentStep)
	}
	fallback := buildTaskView(task, &Checkpoint{TaskID: "t1", Status: statusAwaitingApproval, At: now}, 1, now, time.Hour, 30*time.Minute)
	if fallback.NextActor != "you" || fallback.NextAction == "" || fallback.CurrentStep == "" {
		t.Fatalf("approval fallback = %+v", fallback)
	}
}

func TestBuildProjectsSeparatesAwaitingFromBlockers(t *testing.T) {
	now := time.Now().UTC()
	review := &TaskView{ID: "t1", Project: "p", Status: statusAwaitingReview, NativeStatus: "claimed", NextAction: "review it", UpdatedAt: now}
	approve := &TaskView{ID: "t2", Project: "p", Status: statusAwaitingApproval, NativeStatus: "claimed", NextAction: "approve it", UpdatedAt: now}
	blocked := &TaskView{ID: "t3", Project: "p", Status: statusBlocked, NativeStatus: "claimed", Blocker: &DashboardBlocker{Code: "dependency", Summary: "x"}, UpdatedAt: now}
	snap := &dashboardSnapshot{
		Now:      now,
		Tasks:    []*TaskView{review, approve, blocked},
		TaskByID: map[string]*TaskView{"t1": review, "t2": approve, "t3": blocked},
		Latest:   map[string]*Checkpoint{},
	}
	p := findProject(buildProjects(snap), "p")
	if p == nil || p.BlockerCount != 1 {
		t.Fatalf("project = %+v, want exactly one genuine blocker", p)
	}
	if p.StatusCounts[statusAwaitingReview] != 1 || p.StatusCounts[statusAwaitingApproval] != 1 {
		t.Fatalf("status counts = %+v", p.StatusCounts)
	}
	if len(p.NextActions) != 2 {
		t.Fatalf("next actions = %v, want the two handoff actions", p.NextActions)
	}
}

// --- superseded terminal failures ------------------------------------------

const (
	fixtureFailedTask      = "22222222-2222-4222-8222-222222222222"
	fixtureCheckpointDocID = "33333333-3333-4333-8333-333333333333"
	fixtureReplacementTask = "44444444-4444-4444-8444-444444444444"
)

// fixtureSupersededCheckpoint is representative metadata for a finished
// checkpoint that explicitly supersedes an earlier failed task.
func fixtureSupersededCheckpoint(t *testing.T) *Checkpoint {
	t.Helper()
	doc := dashDoc("checkpoints/example-project/"+fixtureFailedTask, `{
		"actor":"chatgpt","schema":"tracker.checkpoint/v1","status":"done","blocker":null,
		"project":"example-project",
		"summary":"Resolved by successful recovery and example deployment; historical failure preserved",
		"task_id":"`+fixtureFailedTask+`",
		"evidence":["Recovery task 44444444 verified done","Example task 55555555 verified done"],
		"next_actor":"none","resolution":"superseded","next_action":"None; superseded",
		"checkpoint_at":"2026-12-14T22:40:00Z","superseded_by":"`+fixtureReplacementTask+`",
		"checkpoint_seq":1,"schema_version":1
	}`)
	return parseCheckpointDocument(doc, "")
}

func fixtureTaskViews(t *testing.T) (failed, replacement *TaskView, cp *Checkpoint) {
	t.Helper()
	now := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	cp = fixtureSupersededCheckpoint(t)
	failed = buildTaskView(Task{
		ID: fixtureFailedTask, Title: "Deploy and verify isolated example gateway pilot",
		Status: "failed", UpdatedAt: now,
	}, cp, 1, now, time.Hour, 30*time.Minute)
	replacement = buildTaskView(Task{
		ID: fixtureReplacementTask, Title: "Resume example gateway diagnostics and verification",
		Status: "done", UpdatedAt: now,
	}, nil, 0, now, time.Hour, 30*time.Minute)
	return failed, replacement, cp
}

func TestSupersededTerminalFailureReconciledFromRepresentativeFixture(t *testing.T) {
	failed, replacement, cp := fixtureTaskViews(t)

	if cp.Resolution != "superseded" || cp.SupersededBy != fixtureReplacementTask || cp.Status != statusDone {
		t.Fatalf("checkpoint parse lost resolution: %+v", cp)
	}
	if failed.Status != statusFailed {
		t.Fatalf("precondition: raw failed row should start failed, got %q", failed.Status)
	}

	views := []*TaskView{failed, replacement}
	byID := map[string]*TaskView{failed.ID: failed, replacement.ID: replacement}
	reconcileSupersededTasks(views, byID)

	if failed.Status != statusSuperseded {
		t.Fatalf("status = %q (%s), want superseded", failed.Status, failed.StatusReason)
	}
	if failed.NativeStatus != "failed" || failed.LatestCheckpoint == nil {
		t.Fatalf("raw failure history not preserved: native=%q cp=%+v", failed.NativeStatus, failed.LatestCheckpoint)
	}
	if failed.Resolution != "superseded" || failed.SupersededBy != fixtureReplacementTask {
		t.Fatalf("resolution fields = %q/%q", failed.Resolution, failed.SupersededBy)
	}
	if !strings.Contains(failed.StatusReason, fixtureReplacementTask) || !strings.Contains(failed.StatusReason, "original failure preserved") {
		t.Fatalf("reason = %q", failed.StatusReason)
	}
	if failed.StatusSource != "checkpoint_resolution" {
		t.Fatalf("source = %q", failed.StatusSource)
	}

	// Counts and project health must agree with the row status.
	counts := statusCounts(views)
	if counts[statusSuperseded] != 1 || counts[statusFailed] != 0 || counts[statusDone] != 1 {
		t.Fatalf("counts = %+v", counts)
	}
	snap := &dashboardSnapshot{
		Now: time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC), Tasks: views, TaskByID: byID,
		Latest: map[string]*Checkpoint{failed.ID: cp}, CPByTask: map[string][]*Checkpoint{failed.ID: {cp}},
		ClaimTTL: time.Hour, StaleAfter: 30 * time.Minute,
	}
	p := findProject(buildProjects(snap), "example-project")
	if p == nil || p.StatusCounts[statusSuperseded] != 1 || p.StatusCounts[statusFailed] != 0 {
		t.Fatalf("project health counts = %+v", p)
	}
	if !taskTerminal(failed) || taskUnfinished(failed) {
		t.Fatalf("superseded terminal/unfinished = %t/%t", taskTerminal(failed), taskUnfinished(failed))
	}

	// Filters accept the status, and the resolved incident produces no alert.
	req := httptest.NewRequest("GET", "/dashboard/tasks?status=superseded", nil)
	filter, ok := parseStatusFilter(req)
	if !ok || !filter[statusSuperseded] {
		t.Fatalf("status filter = %+v ok=%t", filter, ok)
	}
	if notes := buildNotifications("default", snap); len(notes) != 0 {
		t.Fatalf("superseded task produced notifications: %+v", notes)
	}

	// A genuine failure in the same snapshot still alerts.
	genuine := buildTaskView(Task{ID: "genuine-fail", Title: "Real failure", Status: "failed", UpdatedAt: snap.Now},
		nil, 0, snap.Now, time.Hour, 30*time.Minute)
	snap.Tasks = append(snap.Tasks, genuine)
	notes := buildNotifications("default", snap)
	if len(notes) != 1 || notes[0].TaskID != "genuine-fail" || notes[0].Kind != "task.failed" {
		t.Fatalf("genuine failure alerts = %+v", notes)
	}
}

func TestSupersededRequiresExplicitVerifiedEvidence(t *testing.T) {
	now := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	doneReplacement := func(id string) *TaskView {
		return &TaskView{ID: id, Title: "replacement", NativeStatus: "done", Status: statusDone, UpdatedAt: now}
	}
	cases := []struct {
		name         string
		cpStatus     string
		resolution   string
		supersededBy string
		byID         map[string]*TaskView
		want         string
	}{
		{"no resolution", statusDone, "", fixtureReplacementTask, map[string]*TaskView{}, statusFailed},
		{"other resolution", statusDone, "duplicate", fixtureReplacementTask, map[string]*TaskView{}, statusFailed},
		{"checkpoint not done", statusRunning, "superseded", fixtureReplacementTask, map[string]*TaskView{}, statusFailed},
		{"missing replacement", statusDone, "superseded", "missing-task", map[string]*TaskView{}, statusFailed},
		{"replacement not done", statusDone, "superseded", fixtureReplacementTask,
			map[string]*TaskView{fixtureReplacementTask: {ID: fixtureReplacementTask, Status: statusRunning, NativeStatus: "claimed"}}, statusFailed},
		{"replacement failed", statusDone, "superseded", fixtureReplacementTask,
			map[string]*TaskView{fixtureReplacementTask: {ID: fixtureReplacementTask, Status: statusFailed, NativeStatus: "failed"}}, statusFailed},
		{"self reference", statusDone, "superseded", fixtureFailedTask, map[string]*TaskView{}, statusFailed},
		{"verified", statusDone, "superseded", fixtureReplacementTask,
			map[string]*TaskView{fixtureReplacementTask: doneReplacement(fixtureReplacementTask)}, statusSuperseded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := &Checkpoint{TaskID: fixtureFailedTask, Status: tc.cpStatus, Resolution: tc.resolution, SupersededBy: tc.supersededBy, At: now}
			v := buildTaskView(Task{ID: fixtureFailedTask, Title: "failed", Status: "failed", UpdatedAt: now}, cp, 1, now, time.Hour, 30*time.Minute)
			byID := map[string]*TaskView{v.ID: v}
			for id, other := range tc.byID {
				byID[id] = other
			}
			reconcileSupersededTasks([]*TaskView{v}, byID)
			if v.Status != tc.want {
				t.Fatalf("status = %q (%s), want %q", v.Status, v.StatusReason, tc.want)
			}
		})
	}
}

func TestSupersededReplacementMustBeInSameWorkspaceSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	cp := &Checkpoint{TaskID: fixtureFailedTask, Status: statusDone, Resolution: "superseded", SupersededBy: fixtureReplacementTask, At: now}
	v := buildTaskView(Task{ID: fixtureFailedTask, Title: "failed", Status: "failed", UpdatedAt: now}, cp, 1, now, time.Hour, 30*time.Minute)
	replacement := &TaskView{ID: fixtureReplacementTask, NativeStatus: "done", Status: statusDone, UpdatedAt: now}

	// Workspace A cannot see workspace B's replacement: it stays failed.
	reconcileSupersededTasks([]*TaskView{v}, map[string]*TaskView{v.ID: v})
	if v.Status != statusFailed {
		t.Fatalf("cross-workspace replacement reconciled to %q", v.Status)
	}

	// The replacement is visible only in its own workspace snapshot.
	other := *v
	otherViews := []*TaskView{&other}
	otherByID := map[string]*TaskView{other.ID: &other, replacement.ID: replacement}
	reconcileSupersededTasks(otherViews, otherByID)
	if other.Status != statusSuperseded {
		t.Fatalf("same-workspace replacement status = %q", other.Status)
	}
}
