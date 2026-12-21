package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func resumeTestServer(s *Store) *Server {
	return &Server{store: s, cfg: Config{TaskClaimTTL: time.Hour, CheckpointStaleAfter: 30 * time.Minute}}
}

func resumeCall(t *testing.T, ctx context.Context, srv *Server, args targs) map[string]any {
	t.Helper()
	out, err := mcpTools["resume_task"].fn(ctx, srv, "", args)
	if err != nil {
		t.Fatalf("resume_task: %v", err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("resume_task returned %T, want object", out)
	}
	return m
}

func TestResumeTaskCompactContextAndBudget(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Resume example", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md","next_action":"continue"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	long := strings.Repeat("context-", 800)
	evidence := []any{}
	for i := 0; i < 30; i++ {
		evidence = append(evidence, map[string]any{"kind": "note", "summary": long})
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1,
		"task_id": task.ID, "project": "example-project", "status": "blocked",
		"checkpoint_seq": 1, "checkpoint_at": time.Now().UTC().Format(time.RFC3339),
		"summary": long, "next_action": long, "current_step": long,
		"blocker": map[string]any{"code": "review", "summary": "waiting for human review"},
		"repo":    "example-org/example-repo", "branch": "feat/example", "commit": "abc1234",
		"evidence": evidence,
	})

	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "max_chars": float64(200)})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(raw) > 20000 {
		t.Fatalf("resume response = %d bytes, want <= 20000", len(raw))
	}

	taskOut, _ := out["task"].(map[string]any)
	if _, ok := taskOut["payload"]; ok {
		t.Error("task payload leaked into resume context")
	}
	if _, ok := taskOut["result"]; ok {
		t.Error("task result leaked into resume context")
	}
	cp, _ := out["checkpoint"].(map[string]any)
	if cp["present"] != true {
		t.Fatalf("checkpoint = %+v, want present", cp)
	}
	if cp["blocker"] == nil {
		t.Error("blocker dropped from resume context")
	}
	if next, _ := cp["next_action"].(string); !strings.Contains(next, "[truncated]") {
		t.Errorf("next_action not marked truncated: %q", next)
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["applied"] != true {
		t.Errorf("truncation report = %+v, want applied", tr)
	}
	limits, _ := out["limits"].(map[string]any)
	if got, _ := limits["evidence_dropped"].(int); got != 10 {
		t.Errorf("evidence_dropped = %v, want 10", limits["evidence_dropped"])
	}
	fresh, _ := out["freshness"].(map[string]any)
	if fresh["checkpoint_fresh"] != true || fresh["claim_expired"] != false {
		t.Errorf("freshness = %+v", fresh)
	}

	// Before/after estimate: the old resume path needs get_task + a full
	// list_docs(tag=task) + get_doc(latest) + get_doc(plan). Compare the bytes
	// of those full objects with the single compact resume response.
	docs, _, err := s.ListDocuments(ctx, "", "", "task:"+task.ID, "", "exclude", 200, 0)
	if err != nil {
		t.Fatalf("list checkpoint docs: %v", err)
	}
	latest := parseCheckpointDocument(&docs[0], "")
	baseline, err := json.Marshal(map[string]any{
		"get_task": task, "list_docs": docs, "get_doc_latest": latest,
		"get_doc_plan": "example-project/plan.md",
	})
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if len(raw) >= len(baseline) {
		t.Errorf("compact resume = %d bytes, baseline = %d; compact must be smaller", len(raw), len(baseline))
	}
	t.Logf("resume context bytes: compact=%d baseline=%d ratio=%.1f%%; est tokens (bytes/4): compact=%d baseline=%d; tool calls: 1 vs 4",
		len(raw), len(baseline), 100*float64(len(raw))/float64(len(baseline)), len(raw)/4, len(baseline)/4)
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	if len(refs) != 1 || refs[0]["ref"] != "example-project/plan.md" {
		t.Errorf("plan refs = %+v", refs)
	}
}

func TestResumeTaskMissingCheckpointAndExpiredClaim(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Interrupted example", json.RawMessage(`{
		"project":"example-project","next_action":"recover from the last checkpoint"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// Backdate the claim past the configured TTL: the worker is gone.
	if _, err := s.q(ctx).Exec(ctx, `update tasks set claimed_at = now() - interval '2 hours' where id = $1`, task.ID); err != nil {
		t.Fatalf("age claim: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID})
	cp, _ := out["checkpoint"].(map[string]any)
	if cp["present"] != false {
		t.Fatalf("checkpoint = %+v, want absent", cp)
	}
	taskOut, _ := out["task"].(map[string]any)
	if taskOut["claim_expired"] != true || taskOut["status"] != statusStale {
		t.Fatalf("task = %+v, want expired claim derived stale", taskOut)
	}
	next, _ := taskOut["status_reason"].(string)
	if next == "" {
		t.Error("status reason missing")
	}
}

func TestResumeTaskWorkspaceIsolation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Workspace example", json.RawMessage(`{"project":"example-project"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.CreateWorkspace(ctx, "alpha", "test workspace", "tester"); err != nil && !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("create workspace: %v", err)
	}
	alphaCtx, release, err := s.Scoped(context.Background(), "alpha")
	if err != nil {
		t.Fatalf("scope alpha: %v", err)
	}
	defer release()
	if _, err := mcpTools["resume_task"].fn(alphaCtx, resumeTestServer(s), "", targs{"id": task.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-workspace resume error = %v, want not found", err)
	}
}

func TestListTasksSummaryAndTableView(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.CreateTask(ctx, "Summary example", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md","next_action":"continue"}`), "planner"); err != nil {
		t.Fatalf("create task: %v", err)
	}
	srv := resumeTestServer(s)

	out, err := mcpTools["list_tasks"].fn(ctx, srv, "", targs{"view": "summary"})
	if err != nil {
		t.Fatalf("list_tasks summary: %v", err)
	}
	summary := out.(map[string]any)
	tasks, _ := summary["tasks"].([]map[string]any)
	if len(tasks) != 1 || tasks[0]["project"] != "example-project" {
		t.Fatalf("summary tasks = %+v", tasks)
	}
	if _, ok := tasks[0]["payload"]; ok {
		t.Error("summary leaked payload")
	}

	out, err = mcpTools["list_tasks"].fn(ctx, srv, "", targs{"view": "table"})
	if err != nil {
		t.Fatalf("list_tasks table: %v", err)
	}
	table := out.(map[string]any)["table"].(map[string]any)
	if _, ok := table["cols"]; !ok {
		t.Errorf("table = %+v, want cols", table)
	}
}
