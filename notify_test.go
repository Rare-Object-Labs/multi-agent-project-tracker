package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingSink struct {
	mu    sync.Mutex
	notes []Notification
	fail  bool
}

func (r *recordingSink) SendNotification(_ context.Context, n Notification) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return io.ErrUnexpectedEOF
	}
	r.notes = append(r.notes, n)
	return nil
}

func (r *recordingSink) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.notes)
}

func (r *recordingSink) last() Notification {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notes) == 0 {
		return Notification{}
	}
	return r.notes[len(r.notes)-1]
}

var notifyNow = time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)

// humanBlockedTask is a blocker owned explicitly by a person. It is the one
// blocker shape that may reach the human sink.
func humanBlockedTask() *TaskView {
	return &TaskView{
		ID: "task-1", Title: "Deploy dashboard", NativeStatus: "claimed",
		Status: statusBlocked, StatusReason: "checkpoint reports a blocker",
		Project: "demo", Actor: "agent-a", ClaimedBy: "agent-a",
		UpdatedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		NextActor: "you", NextAction: "address review",
		LatestCheckpoint: &Checkpoint{
			Status: statusBlocked, NextAction: "address review",
			Blocker: &DashboardBlocker{
				Code: "review", Summary: "waiting for review", Ref: "https://example.invalid/pr/7",
			},
		},
		Blocker: &DashboardBlocker{
			Code: "review", Summary: "waiting for review", Ref: "https://example.invalid/pr/7",
		},
	}
}

// agentBlockedTask is the common case the incident exposed: a blocker with an
// agent owner or no owner at all must stay off the human sink.
func agentBlockedTask() *TaskView {
	t := humanBlockedTask()
	t.NextActor = "test-agent"
	t.LatestCheckpoint.Blocker.Code = "dependency"
	t.Blocker.Code = "dependency"
	t.LatestCheckpoint.NextAction = "retry upstream sync"
	t.NextAction = "Claim task, create checkpoint, inspect origin/main"
	return t
}

func testSnapshot(tasks ...*TaskView) *dashboardSnapshot {
	snap := &dashboardSnapshot{
		Now: notifyNow, Tasks: tasks, TaskByID: map[string]*TaskView{},
		Latest: map[string]*Checkpoint{}, CPByTask: map[string][]*Checkpoint{},
		ClaimTTL: time.Hour, StaleAfter: 30 * time.Minute,
	}
	for _, t := range tasks {
		snap.TaskByID[t.ID] = t
	}
	return snap
}

// TestClaimedNoCheckpointIsInternalOnly reproduces the reported incident shape:
// a task claimed by an agent with no checkpoint evidence. The dashboard keeps
// the warning, the internal sink gets the event, and the human sink gets
// nothing even though the payload carries a generic next_action.
func TestClaimedNoCheckpointIsInternalOnly(t *testing.T) {
	claimedAt := notifyNow.Add(-10 * time.Minute)
	task := Task{
		ID:     "55555555-5555-4555-8555-555555555555",
		Title:  "Example routine: rewards rollout",
		Status: "claimed", ClaimedBy: "test-agent", ClaimedAt: &claimedAt,
		Payload: json.RawMessage(`{
			"project": "example-project",
			"plan": "example-project/rewards-plan.md",
			"next_action": "Claim task, create checkpoint, inspect origin/main architecture, implement and validate on reviewable branch."
		}`),
		CreatedAt: notifyNow.Add(-20 * time.Minute), UpdatedAt: claimedAt,
	}
	view := buildTaskView(task, nil, 0, notifyNow, time.Hour, 30*time.Minute)
	if view.Status != statusUnknown {
		t.Fatalf("derived status = %q (%s), want unknown", view.Status, view.StatusReason)
	}
	foundWarning := false
	for _, w := range view.Warnings {
		if strings.Contains(w, "claimed without a checkpoint") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("dashboard lost the missing-checkpoint warning: %+v", view.Warnings)
	}

	human, internal := &recordingSink{}, &recordingSink{}
	d := &NotificationDispatcher{
		Sink: human, InternalSink: internal, Now: func() time.Time { return notifyNow },
		MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
	}
	ctx := context.Background()
	if sent, failed := d.RunOnce(ctx, "default", testSnapshot(view)); sent != 0 || failed != 0 {
		t.Fatalf("sent=%d failed=%d, want 0/0 (internal only)", sent, failed)
	}
	if human.count() != 0 {
		t.Fatalf("human sink received %d message(s): %+v", human.count(), human.notes)
	}
	if internal.count() != 1 {
		t.Fatalf("internal sink received %d, want 1: %+v", internal.count(), internal.notes)
	}
	n := internal.last()
	if n.Audience != audienceInternal || n.Kind != "task.unknown" {
		t.Fatalf("audience/kind = %q/%q, want internal/task.unknown", n.Audience, n.Kind)
	}
	if n.Agent != "test-agent" || n.Project != "example-project" {
		t.Fatalf("lost agent/project: %+v", n)
	}
	if n.Owner != "" {
		t.Fatalf("task with no explicit next_actor invented an owner: %q", n.Owner)
	}
	if !strings.Contains(n.Text(), "Claim task, create checkpoint") {
		t.Fatalf("internal context lost the next action: %q", n.Text())
	}
	if strings.Contains(n.Text(), labelActionRequired) || strings.Contains(n.Text(), labelDecisionRequired) {
		t.Fatalf("internal text looks like a human request: %q", n.Text())
	}

	// Repeated scans must not page a human or repeat the internal event.
	if sent, _ := d.RunOnce(ctx, "default", testSnapshot(view)); sent != 0 {
		t.Fatalf("second scan sent %d, want 0", sent)
	}
	if human.count() != 0 || internal.count() != 1 {
		t.Fatalf("repeated scan changed counts: human=%d internal=%d", human.count(), internal.count())
	}
}

func TestBuildNotificationsBlockedTask(t *testing.T) {
	notes := buildNotifications("demo-ws", testSnapshot(humanBlockedTask()))
	if len(notes) != 1 {
		t.Fatalf("got %d notifications, want 1: %+v", len(notes), notes)
	}
	n := notes[0]
	if n.Schema != notificationSchema || n.Kind != "task.blocked" || n.Key != "task:task-1:blocked" {
		t.Fatalf("unexpected identity: %+v", n)
	}
	if n.Workspace != "demo-ws" || n.Project != "demo" || n.TaskID != "task-1" {
		t.Fatalf("unexpected scope: %+v", n)
	}
	if n.BlockerCode != "review" || n.Summary != "waiting for review" || n.Ref != "https://example.invalid/pr/7" {
		t.Fatalf("blocker not carried: %+v", n)
	}
	if n.Audience != audienceHuman || n.Label != labelActionRequired {
		t.Fatalf("audience/label = %q/%q, want human/action", n.Audience, n.Label)
	}
	if !strings.Contains(n.Text(), "waiting for review") || !strings.Contains(n.Text(), "address review") {
		t.Fatalf("text = %q", n.Text())
	}
	if !strings.Contains(n.Text(), "/dashboard/tasks/task-1") {
		t.Fatalf("text lost the dashboard reference: %q", n.Text())
	}
}

func TestBuildNotificationsStaleTaskIsInternalAndTaskLevel(t *testing.T) {
	task := &TaskView{
		ID: "task-2", Title: "Left running", NativeStatus: "claimed",
		Status: statusStale, StatusReason: "latest checkpoint is older than 30m0s",
		Project: "demo", ClaimedBy: "agent-b",
		UpdatedAt: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC),
	}
	notes := buildNotifications("demo-ws", testSnapshot(task))
	if len(notes) != 1 {
		t.Fatalf("got %d notifications, want 1: %+v", len(notes), notes)
	}
	n := notes[0]
	if n.Kind != "task.stale" || n.Status != statusStale {
		t.Fatalf("want task-level stale alert, got %+v", n)
	}
	if n.TaskID != "task-2" || n.Project != "demo" || n.Agent != "agent-b" {
		t.Fatalf("task alert lost context: %+v", n)
	}
	if n.Audience != audienceInternal || n.Label != "" {
		t.Fatalf("stale agent must stay internal, got audience=%q label=%q", n.Audience, n.Label)
	}
}

func TestAwaitingApprovalIsDecisionRequiredNotReview(t *testing.T) {
	approval := &TaskView{
		ID: "task-a", Title: "Ship release", Status: statusAwaitingApproval, NextActor: "you",
		StatusReason: "awaiting approval from you: approve the requested action",
		Project:      "demo", UpdatedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		// A generic payload-style next_action must never be copied into the text.
		NextAction: "Claim task, create checkpoint",
		LatestCheckpoint: &Checkpoint{
			Status: statusAwaitingApproval, NextAction: "approve the production deploy",
		},
	}
	review := &TaskView{
		ID: "task-b", Title: "Routine review", Status: statusAwaitingReview,
		StatusReason: "waiting for review", Project: "demo",
		UpdatedAt: time.Date(2026, 12, 8, 12, 1, 0, 0, time.UTC),
	}
	notes := buildNotifications("demo-ws", testSnapshot(approval, review))
	if len(notes) != 1 {
		t.Fatalf("got %d notifications, want 1 (approval only): %+v", len(notes), notes)
	}
	n := notes[0]
	if n.Kind != "task.awaiting_approval" || n.TaskID != "task-a" {
		t.Fatalf("unexpected notification: %+v", n)
	}
	if n.Audience != audienceHuman || n.Label != labelDecisionRequired {
		t.Fatalf("audience/label = %q/%q, want human/decision", n.Audience, n.Label)
	}
	text := n.Text()
	if !strings.HasPrefix(text, "[tracker] "+labelDecisionRequired) {
		t.Fatalf("text does not lead with the decision label: %q", text)
	}
	if !strings.Contains(text, "approve the production deploy") || !strings.Contains(text, "demo") {
		t.Fatalf("text lost the exact action/project: %q", text)
	}
	if strings.Contains(text, "Claim task, create checkpoint") {
		t.Fatalf("generic task next_action leaked into the human message: %q", text)
	}
}

func TestHumanOwnedBlockerSendsActionAndDecision(t *testing.T) {
	humans := humanActorSet([]string{"alice"})

	action := humanBlockedTask()
	action.NextActor = "alice"
	action.LatestCheckpoint.NextAction = "rotate the expired certificate on the production host"
	action.LatestCheckpoint.Blocker.Code = "dependency"
	action.Blocker.Code = "dependency"
	n := buildNotificationsWithPolicy("demo-ws", testSnapshot(action), humans)[0]
	if n.Audience != audienceHuman || n.Label != labelActionRequired || n.Owner != "alice" {
		t.Fatalf("action notification = audience %q label %q owner %q", n.Audience, n.Label, n.Owner)
	}
	if !strings.Contains(n.Text(), "rotate the expired certificate") {
		t.Fatalf("action text lost the exact action: %q", n.Text())
	}

	decision := humanBlockedTask()
	decision.NextActor = "alice"
	decision.LatestCheckpoint.NextAction = "choose blue or green deployment"
	decision.LatestCheckpoint.Blocker.Code = "decision"
	decision.Blocker.Code = "decision"
	n = buildNotificationsWithPolicy("demo-ws", testSnapshot(decision), humans)[0]
	if n.Audience != audienceHuman || n.Label != labelDecisionRequired {
		t.Fatalf("decision notification = audience %q label %q", n.Audience, n.Label)
	}
	if !strings.Contains(n.Text(), "choose blue or green deployment") {
		t.Fatalf("decision text lost the choice: %q", n.Text())
	}
}

func TestUnknownAndUnassignedOwnersStayInternal(t *testing.T) {
	for _, owner := range []string{"", "unassigned", "unknown", "nobody", "tbd"} {
		task := humanBlockedTask()
		task.NextActor = owner
		// Payload-style generic action must never become a human request or owner.
		task.NextAction = "Claim task, create checkpoint"
		task.LatestCheckpoint.NextAction = ""
		n := buildNotifications("demo-ws", testSnapshot(task))[0]
		if n.Audience != audienceInternal {
			t.Fatalf("owner %q routed to %q, want internal", owner, n.Audience)
		}
		if n.NextAction != "" {
			t.Fatalf("owner %q internal blocked event kept a generic action %q", owner, n.NextAction)
		}

		// Multi-scan age regression: unknown/unassigned must never escalate to a
		// human, even after the escalation threshold is exceeded.
		now := notifyNow
		human, internal := &recordingSink{}, &recordingSink{}
		d := &NotificationDispatcher{
			Sink: human, InternalSink: internal, Now: func() time.Time { return now },
			MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
			EscalateAfter: 10 * time.Minute, EscalateScans: 3,
		}
		ctx := context.Background()
		for i := 0; i < 6; i++ {
			now = notifyNow.Add(time.Duration(i) * 15 * time.Minute)
			d.RunOnce(ctx, "demo-ws", testSnapshot(task))
		}
		if human.count() != 0 {
			t.Fatalf("owner %q escalated to human %d time(s): %+v", owner, human.count(), human.notes)
		}
		if internal.count() != 1 {
			t.Fatalf("owner %q internal count = %d, want 1", owner, internal.count())
		}
	}
}

func TestOwnershipUsesCheckpointNotPayload(t *testing.T) {
	claimedAt := notifyNow.Add(-10 * time.Minute)
	task := Task{
		ID: "task-payload-owner", Title: "Payload should not own routing", Status: "claimed",
		ClaimedBy: "test-agent", ClaimedAt: &claimedAt,
		Payload: json.RawMessage(`{
			"project":"demo",
			"next_actor":"you",
			"next_action":"approve the deploy",
			"owner":"alice"
		}`),
		CreatedAt: notifyNow.Add(-20 * time.Minute), UpdatedAt: claimedAt,
	}
	cp := &Checkpoint{
		Status: statusBlocked, Project: "demo", Actor: "test-agent",
		NextActor:  "test-agent", // explicit agent owner in checkpoint
		NextAction: "retry the failed sync",
		Blocker:    &DashboardBlocker{Code: "dependency", Summary: "upstream unavailable"},
		At:         notifyNow.Add(-5 * time.Minute),
	}
	view := buildTaskView(task, cp, 1, notifyNow, time.Hour, 30*time.Minute)
	if view.NextActor != "test-agent" {
		t.Fatalf("next_actor = %q, want checkpoint owner test-agent", view.NextActor)
	}

	notes := buildNotifications("demo-ws", testSnapshot(view))
	if len(notes) != 1 || notes[0].Audience != audienceInternal {
		t.Fatalf("notes = %+v, want one internal notification", notes)
	}
	if notes[0].Owner != "test-agent" {
		t.Fatalf("owner = %q, want test-agent", notes[0].Owner)
	}

	human, internal := &recordingSink{}, &recordingSink{}
	now := notifyNow
	d := &NotificationDispatcher{
		Sink: human, InternalSink: internal, Now: func() time.Time { return now },
		MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
		EscalateAfter: 10 * time.Minute, EscalateScans: 3,
	}
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		now = notifyNow.Add(time.Duration(i) * 15 * time.Minute)
		d.RunOnce(ctx, "demo-ws", testSnapshot(view))
	}
	if human.count() != 1 {
		t.Fatalf("human count = %d, want 1 bounded escalation for explicit agent owner", human.count())
	}
	if internal.count() != 1 {
		t.Fatalf("internal count = %d, want 1", internal.count())
	}
	if got := human.last().NextAction; got != "Investigate the unresolved blocker or assign a human owner in Tracker" {
		t.Fatalf("escalated action = %q", got)
	}
	if strings.Contains(human.last().Text(), "approve the deploy") {
		t.Fatalf("payload text leaked into escalation: %q", human.last().Text())
	}
}

func TestAgentOwnedFailuresStayInternal(t *testing.T) {
	tasks := []*TaskView{
		{ID: "task-f", Title: "Failed run", Status: statusFailed, Project: "demo", ClaimedBy: "agent-x", StatusReason: "task queue status is failed"},
		{ID: "task-i", Title: "Interrupted run", Status: statusInterrupted, Project: "demo", ClaimedBy: "agent-x", StatusReason: "terminal checkpoint not recorded"},
		{ID: "task-u", Title: "No evidence", Status: statusUnknown, Project: "demo", ClaimedBy: "agent-x", StatusReason: "task is claimed but has no checkpoint evidence"},
		{ID: "task-s", Title: "Stale run", Status: statusStale, Project: "demo", ClaimedBy: "agent-x", StatusReason: "latest checkpoint is older than 30m0s"},
	}
	notes := buildNotifications("demo-ws", testSnapshot(tasks...))
	if len(notes) != len(tasks) {
		t.Fatalf("got %d notifications, want %d", len(notes), len(tasks))
	}
	for _, n := range notes {
		if n.Audience != audienceInternal {
			t.Fatalf("%s routed to %q, want internal", n.Key, n.Audience)
		}
	}

	human, internal := &recordingSink{}, &recordingSink{}
	d := &NotificationDispatcher{
		Sink: human, InternalSink: internal, Now: func() time.Time { return notifyNow },
		MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
	}
	if sent, failed := d.RunOnce(context.Background(), "demo-ws", testSnapshot(tasks...)); sent != 0 || failed != 0 {
		t.Fatalf("sent=%d failed=%d, want 0/0", sent, failed)
	}
	if human.count() != 0 || internal.count() != len(tasks) {
		t.Fatalf("human=%d internal=%d, want 0/%d", human.count(), internal.count(), len(tasks))
	}
}

func TestEscalationFiresOnceAfterBoundedRetryThenRecovers(t *testing.T) {
	base := notifyNow
	now := base
	human, internal := &recordingSink{}, &recordingSink{}
	d := &NotificationDispatcher{
		Sink: human, InternalSink: internal, Now: func() time.Time { return now },
		MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
		EscalateAfter: 10 * time.Minute, EscalateScans: 3,
	}
	task := agentBlockedTask()
	ctx := context.Background()
	scan := func(offset time.Duration, tasks ...*TaskView) (int, int) {
		now = base.Add(offset)
		return d.RunOnce(ctx, "demo-ws", testSnapshot(tasks...))
	}

	scan(0, task)
	if internal.count() != 1 || human.count() != 0 {
		t.Fatalf("first scan human=%d internal=%d, want 0/1", human.count(), internal.count())
	}
	scan(5*time.Minute, task)
	if internal.count() != 1 || human.count() != 0 {
		t.Fatalf("early retry human=%d internal=%d, want 0/1", human.count(), internal.count())
	}
	if sent, _ := scan(10*time.Minute, task); sent != 1 {
		t.Fatalf("escalation sent %d, want 1", sent)
	}
	if human.count() != 1 || internal.count() != 1 {
		t.Fatalf("escalated human=%d internal=%d, want 1/1", human.count(), internal.count())
	}
	esc := human.last()
	if !esc.Escalated || esc.Audience != audienceHuman || esc.Label != labelActionRequired {
		t.Fatalf("escalation shape = escalated %t audience %q label %q", esc.Escalated, esc.Audience, esc.Label)
	}
	if esc.NextAction != "Investigate the unresolved blocker or assign a human owner in Tracker" {
		t.Fatalf("escalation next action = %q", esc.NextAction)
	}
	if !strings.Contains(esc.Why, "agent was trying: retry upstream sync") {
		t.Fatalf("escalation why lost agent context: %q", esc.Why)
	}
	text := esc.Text()
	if !strings.Contains(text, "Investigate the unresolved blocker or assign a human owner in Tracker") {
		t.Fatalf("escalation text missing concrete human action: %q", text)
	}
	if strings.Contains(text, "| action: retry upstream sync") {
		t.Fatalf("escalation text repeated agent work as human action: %q", text)
	}

	// Must not nag on every later scan.
	scan(15*time.Minute, task)
	if human.count() != 1 || internal.count() != 1 {
		t.Fatalf("repeat scan human=%d internal=%d, want 1/1", human.count(), internal.count())
	}

	// Recovery forgets the incident; a recurrence starts internal again.
	scan(20 * time.Minute)
	if len(d.seen) != 0 {
		t.Fatalf("recovered key not forgotten: %+v", d.seen)
	}
	scan(25*time.Minute, task)
	if human.count() != 1 || internal.count() != 2 {
		t.Fatalf("recurrence human=%d internal=%d, want 1/2", human.count(), internal.count())
	}
}

func TestEscalationDisabledKeepsAgentBlockerInternal(t *testing.T) {
	now := notifyNow
	human, internal := &recordingSink{}, &recordingSink{}
	d := &NotificationDispatcher{
		Sink: human, InternalSink: internal, Now: func() time.Time { return now },
		MaxPerWindow: 10, Window: time.Hour, NotifyInitial: true,
	}
	task := agentBlockedTask()
	for i := 0; i < 10; i++ {
		now = notifyNow.Add(time.Duration(i) * time.Hour)
		d.RunOnce(context.Background(), "demo-ws", testSnapshot(task))
	}
	if human.count() != 0 || internal.count() != 1 {
		t.Fatalf("human=%d internal=%d, want 0/1", human.count(), internal.count())
	}
}

func TestBuildNotificationsOneActorMultipleTasks(t *testing.T) {
	a := &TaskView{
		ID: "task-a", Title: "First session", NativeStatus: "claimed",
		Status: statusInterrupted, StatusReason: "terminal checkpoint not recorded",
		Project: "demo", ClaimedBy: "agent-x",
		UpdatedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}
	b := &TaskView{
		ID: "task-b", Title: "Second session", NativeStatus: "claimed",
		Status: statusUnknown, StatusReason: "no checkpoint evidence",
		Project: "demo", ClaimedBy: "agent-x",
		UpdatedAt: time.Date(2026, 12, 8, 12, 1, 0, 0, time.UTC),
	}
	notes := buildNotifications("demo-ws", testSnapshot(a, b))
	if len(notes) != 2 {
		t.Fatalf("got %d notifications, want 2 task-level alerts: %+v", len(notes), notes)
	}
	kinds := map[string]bool{}
	for _, n := range notes {
		if strings.HasPrefix(n.Kind, "agent.") {
			t.Fatalf("unexpected agent aggregate: %+v", n)
		}
		kinds[n.Kind] = true
	}
	if !kinds["task.interrupted"] || !kinds["task.unknown"] {
		t.Fatalf("missing individual task alerts: %+v", notes)
	}
}

func TestBuildNotificationsIgnoresQueuedAndIdle(t *testing.T) {
	queued := &TaskView{ID: "task-3", Title: "waiting", Status: statusQueued, NativeStatus: "open"}
	mentionsEmpty := &TaskView{ID: "task-4", Title: "idle agent", Status: statusIdle, NativeStatus: "open", ClaimedBy: "agent-c"}
	if notes := buildNotifications("demo-ws", testSnapshot(queued, mentionsEmpty)); len(notes) != 0 {
		t.Fatalf("unexpected notifications: %+v", notes)
	}
}

func TestDispatcherPrimesThenDeduplicates(t *testing.T) {
	sink := &recordingSink{}
	d := &NotificationDispatcher{
		Sink: sink, Logf: t.Logf, Now: func() time.Time { return notifyNow },
		MaxPerWindow: 10, Window: time.Hour,
	}
	task := humanBlockedTask()
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 0 {
		t.Fatalf("first pass sent %d, want 0 (priming)", sent)
	}
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 0 {
		t.Fatalf("second pass sent %d, want 0 (dedupe)", sent)
	}

	task.Blocker.Summary = "review requested changes"
	task.LatestCheckpoint.Blocker.Summary = "review requested changes"
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 1 {
		t.Fatalf("changed blocker sent %d, want 1", sent)
	}
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 0 {
		t.Fatalf("repeat sent %d, want 0", sent)
	}
	if sink.count() != 1 {
		t.Fatalf("sink saw %d, want 1", sink.count())
	}
	if sink.last().DeliveryID == "" {
		t.Fatal("delivery id not set")
	}
}

func TestDispatcherReNotifiesAfterRecovery(t *testing.T) {
	sink := &recordingSink{}
	d := &NotificationDispatcher{
		Sink: sink, Now: func() time.Time { return notifyNow }, MaxPerWindow: 10, Window: time.Hour,
	}
	task := humanBlockedTask()
	d.RunOnce(context.Background(), "demo-ws", testSnapshot(task))
	d.RunOnce(context.Background(), "demo-ws", testSnapshot())
	if len(d.seen) != 0 {
		t.Fatalf("recovered key not forgotten: %+v", d.seen)
	}
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 1 {
		t.Fatalf("recurrence sent %d, want 1", sent)
	}
	if sink.count() != 1 {
		t.Fatalf("sink saw %d, want 1", sink.count())
	}
}

func TestDispatcherRateLimitAndRetry(t *testing.T) {
	now := notifyNow
	sink := &recordingSink{}
	d := &NotificationDispatcher{
		Sink: sink, Now: func() time.Time { return now }, MaxPerWindow: 1, Window: time.Hour,
		NotifyInitial: true,
	}
	a := humanBlockedTask()
	b := humanBlockedTask()
	b.ID, b.Title = "task-9", "Second blocker"
	b.LatestCheckpoint.Blocker.Ref = ""
	b.Blocker.Ref = ""
	snap := testSnapshot(a, b)

	if sent, _ := d.RunOnce(context.Background(), "demo-ws", snap); sent != 1 {
		t.Fatalf("first pass sent %d, want 1 (rate limit)", sent)
	}
	now = now.Add(2 * time.Hour)
	if sent, _ := d.RunOnce(context.Background(), "demo-ws", snap); sent != 1 {
		t.Fatalf("after window sent %d, want 1 (deferred retry)", sent)
	}
	if sink.count() != 2 {
		t.Fatalf("sink saw %d, want 2", sink.count())
	}
}

func TestDispatcherInitialSendAndFailureRetry(t *testing.T) {
	sink := &recordingSink{fail: true}
	d := &NotificationDispatcher{
		Sink: sink, Now: func() time.Time { return notifyNow }, MaxPerWindow: 10, Window: time.Hour,
		NotifyInitial: true,
	}
	task := humanBlockedTask()
	if sent, failed := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 0 || failed != 1 {
		t.Fatalf("sent=%d failed=%d, want 0/1", sent, failed)
	}
	seenKey := notificationSeenKey("demo-ws", "task:task-1:blocked")
	firstID := d.seen[seenKey].delivery
	sink.fail = false
	if sent, failed := d.RunOnce(context.Background(), "demo-ws", testSnapshot(task)); sent != 1 || failed != 0 {
		t.Fatalf("retry sent=%d failed=%d, want 1/0", sent, failed)
	}
	if got := d.seen[seenKey].delivery; got != firstID {
		t.Fatalf("retry changed delivery id %q -> %q", firstID, got)
	}
}

func TestDispatcherSeparatesWorkspaces(t *testing.T) {
	human := &recordingSink{}
	d := &NotificationDispatcher{
		Sink: human, Now: func() time.Time { return notifyNow }, MaxPerWindow: 10,
		Window: time.Hour, NotifyInitial: true,
	}
	task := humanBlockedTask()
	ctx := context.Background()

	if sent, _ := d.RunOnce(ctx, "ws-a", testSnapshot(task)); sent != 1 {
		t.Fatalf("ws-a sent %d, want 1", sent)
	}
	if sent, _ := d.RunOnce(ctx, "ws-b", testSnapshot(task)); sent != 1 {
		t.Fatalf("ws-b sent %d, want 1 (independent state)", sent)
	}
	if human.count() != 2 {
		t.Fatalf("human sink saw %d, want 2", human.count())
	}
	if human.notes[0].DeliveryID == human.notes[1].DeliveryID {
		t.Fatal("different workspaces shared a delivery id")
	}
	if sent, _ := d.RunOnce(ctx, "ws-a", testSnapshot(task)); sent != 0 {
		t.Fatalf("ws-a repeat sent %d, want 0", sent)
	}

	// Recovering ws-a must not erase ws-b's dedupe state.
	d.RunOnce(ctx, "ws-a", testSnapshot())
	if len(d.seen) != 1 {
		t.Fatalf("seen entries = %d, want 1 (ws-b retained): %+v", len(d.seen), d.seen)
	}
	if sent, _ := d.RunOnce(ctx, "ws-b", testSnapshot(task)); sent != 0 {
		t.Fatalf("ws-b re-sent after ws-a recovery: %d", sent)
	}
}

func TestPhotonSinkRequest(t *testing.T) {
	var gotPath, gotAuth, gotVersion, gotIdem string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("Photon-Version")
		gotIdem = r.Header.Get("Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"pho_msg_test"}`))
	}))
	defer srv.Close()

	sink := &PhotonSink{
		BaseURL: srv.URL, ProjectID: "pho_prj_test", SpaceID: "pho_spc_test",
		SenderID: "pho_usr_test", Token: "test-token", Client: srv.Client(),
	}
	n := Notification{
		Schema: notificationSchema, Key: "task:task-1:blocked", DeliveryID: "delivery-1",
		Kind: "task.blocked", Audience: audienceHuman, Label: labelActionRequired,
		Workspace: "demo-ws", Project: "demo", TaskID: "task-1", Owner: "you",
		Status: statusBlocked, Title: "Deploy dashboard", Summary: "waiting for review",
		NextAction: "approve the production deploy", DashboardRef: dashboardTaskRef("task-1"),
		OccurredAt: time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC),
	}
	if err := sink.SendNotification(context.Background(), n); err != nil {
		t.Fatalf("send: %v", err)
	}
	if gotPath != "/v1/projects/pho_prj_test/messages" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-token" || gotVersion != photonAPIVersion || gotIdem != notificationDeliveryID(n) {
		t.Fatalf("headers auth=%q version=%q idem=%q", gotAuth, gotVersion, gotIdem)
	}
	if len(gotIdem) > 255 || strings.ContainsAny(gotIdem, " \t") {
		t.Fatalf("idempotency key is not header-safe: %q", gotIdem)
	}
	content, _ := gotBody["content"].(map[string]any)
	if content["type"] != "text" || gotBody["spaceId"] != "pho_spc_test" || gotBody["senderId"] != "pho_usr_test" {
		t.Fatalf("body = %+v", gotBody)
	}
	text, _ := content["text"].(string)
	for _, want := range []string{labelActionRequired, "demo", "waiting for review", "approve the production deploy", "/dashboard/tasks/task-1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text %q missing %q", text, want)
		}
	}
}

func TestPhotonSinkErrorDoesNotLeakToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"bad token test-token"}}`))
	}))
	defer srv.Close()

	sink := &PhotonSink{
		BaseURL: srv.URL, ProjectID: "pho_prj_test", SpaceID: "pho_spc_test",
		SenderID: "pho_usr_test", Token: "test-token", Client: srv.Client(),
	}
	err := sink.SendNotification(context.Background(), Notification{Key: "k", Title: "x"})
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "test-token") || strings.Contains(err.Error(), "Bearer test-token") {
		t.Fatalf("error leaked the credential: %v", err)
	}
}

func TestNotificationDeliveryIDIsHeaderSafe(t *testing.T) {
	n := Notification{
		Key:        "agent:some agent / ünïcode:stale",
		OccurredAt: time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC),
	}
	id := notificationDeliveryID(n)
	if len(id) == 0 || len(id) > 255 {
		t.Fatalf("id length = %d", len(id))
	}
	for _, r := range id {
		if r < 0x21 || r > 0x7e {
			t.Fatalf("id has non-visible-ASCII rune %q in %q", r, id)
		}
	}
	if again := notificationDeliveryID(n); again != id {
		t.Fatalf("id is not deterministic: %q != %q", id, again)
	}
	other := n
	other.Key = "agent:another agent:stale"
	if notificationDeliveryID(other) == id {
		t.Fatal("different notifications share an id")
	}
}

func TestSanitizeTextTruncatesRunes(t *testing.T) {
	got := sanitizeText(strings.Repeat("é", 10), 3)
	if got != "ééé…" {
		t.Fatalf("got %q", got)
	}
}

func TestSanitizeTextRedactsCredentials(t *testing.T) {
	in := "Authorization: Bearer abc.def.ghi key=pho_sk_secret123 ghp_" +
		strings.Repeat("a", 20) + " password: hunter2"
	out := sanitizeText(in, 0)
	for _, leak := range []string{"abc.def.ghi", "pho_sk_secret123", "ghp_" + strings.Repeat("a", 20), "hunter2"} {
		if strings.Contains(out, leak) {
			t.Fatalf("credential leaked in %q: still contains %q", out, leak)
		}
	}
	if !strings.Contains(out, "[redacted]") {
		t.Fatalf("expected redaction marker in %q", out)
	}
}

func TestHumanTextRedactsCredentialsAndIsBounded(t *testing.T) {
	task := humanBlockedTask()
	task.LatestCheckpoint.Blocker.Summary = "token=super-secret-value blocked the deploy"
	task.Blocker.Summary = task.LatestCheckpoint.Blocker.Summary
	task.Title = strings.Repeat("t", 400)
	n := buildNotifications("demo-ws", testSnapshot(task))[0]
	text := n.Text()
	if strings.Contains(text, "super-secret-value") {
		t.Fatalf("human text leaked a credential: %q", text)
	}
	if len([]rune(text)) > maxNotificationText+1 {
		t.Fatalf("text length = %d, want <= %d", len([]rune(text)), maxNotificationText+1)
	}
}

func TestNotificationTextIsBounded(t *testing.T) {
	n := Notification{
		Status:  statusBlocked,
		Title:   strings.Repeat("t", 400),
		Summary: strings.Repeat("s", 400),
	}
	if got := n.Text(); len([]rune(got)) > maxNotificationText+1 {
		t.Fatalf("text length = %d, want <= %d", len([]rune(got)), maxNotificationText+1)
	}
}

func TestNotifyConfigValidation(t *testing.T) {
	for _, k := range []string{"PHOTON_API_KEY", "PHOTON_PROJECT_ID", "PHOTON_SPACE_ID", "PHOTON_SENDER_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_ENABLED", "true")
	t.Setenv("NOTIFY_DRY_RUN", "true")
	t.Setenv("NOTIFY_HUMAN_ACTORS", "alice, bob")
	t.Setenv("NOTIFY_ESCALATE_AFTER", "90m")
	t.Setenv("NOTIFY_ESCALATE_SCANS", "9")
	if err := loadConfig().validate(); err != nil {
		t.Fatalf("dry-run should validate without Photon config: %v", err)
	}
	cfg := loadConfig()
	if len(cfg.NotifyHumanActors) != 2 || cfg.NotifyHumanActors[0] != "alice" {
		t.Fatalf("human actors = %+v", cfg.NotifyHumanActors)
	}
	if cfg.NotifyEscalateAfter != 90*time.Minute || cfg.NotifyEscalateScans != 9 {
		t.Fatalf("escalation = %s/%d", cfg.NotifyEscalateAfter, cfg.NotifyEscalateScans)
	}

	t.Setenv("NOTIFY_DRY_RUN", "false")
	err := loadConfig().validate()
	if err == nil || !strings.Contains(err.Error(), "PHOTON_API_KEY") {
		t.Fatalf("live config error = %v, want it to name PHOTON_API_KEY", err)
	}

	// All four values present, but one id is malformed: fail at startup rather
	// than after the first notification.
	t.Setenv("PHOTON_API_KEY", "pho_sk_test")
	t.Setenv("PHOTON_PROJECT_ID", "not-a-project")
	t.Setenv("PHOTON_SPACE_ID", "pho_spc_0"+strings.Repeat("a", 25))
	t.Setenv("PHOTON_SENDER_ID", "pho_usr_0"+strings.Repeat("a", 25))
	err = loadConfig().validate()
	if err == nil || !strings.Contains(err.Error(), "PHOTON_PROJECT_ID") {
		t.Fatalf("malformed project id error = %v, want it to name PHOTON_PROJECT_ID", err)
	}
}
