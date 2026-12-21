package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func toolJSON(t *testing.T, out any) []byte {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func checkpointMeta(taskID string, seq int, at time.Time, extra map[string]any) map[string]any {
	m := map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1,
		"task_id": taskID, "project": "example-project", "status": "running",
		"checkpoint_seq": seq, "checkpoint_at": at.Format(time.RFC3339),
		"repo": "example-org/example-repo", "branch": "feat/example", "commit": "abc1234",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestResumeTaskCompactContextAndBudget(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Resume example", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md",
		"repository":"example-org/example-repo","depends_on":["dep-a","dep-b"],
		"scope":"Keep the public JSON contract stable.","acceptance":"Synthetic resume tests pass.",
		"next_action":"continue from the checkpoint"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.CreateDocument(ctx, "example-project/plan.md", "Plan", "note", nil, nil,
		[]byte(strings.Repeat("plan-", 5000)), "text/markdown", "planner"); err != nil {
		t.Fatalf("create plan: %v", err)
	}

	long := strings.Repeat("context-", 100)
	evidence := []any{}
	for i := 0; i < 8; i++ {
		evidence = append(evidence, map[string]any{"kind": "note", "summary": long})
	}
	deps := []string{}
	for i := 0; i < 25; i++ {
		deps = append(deps, fmt.Sprintf("dep-%02d", i))
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), map[string]any{
		"status": "blocked", "summary": strings.Repeat("summary-", 120),
		"next_action": strings.Repeat("next-", 100), "current_step": strings.Repeat("step-", 80),
		"blocker":  map[string]any{"code": "review", "summary": "waiting for human review"},
		"evidence": evidence, "depends_on": deps,
	}))

	out := resumeCall(t, ctx, resumeTestServer(s), targs{
		"id": task.ID, "max_chars": float64(200), "max_bytes": float64(4096),
	})
	raw := toolJSON(t, out)
	if len(raw) > 4096 {
		t.Fatalf("resume response = %d bytes, want <= 4096", len(raw))
	}

	taskOut, _ := out["task"].(map[string]any)
	if _, ok := taskOut["payload"]; ok {
		t.Error("task payload leaked into resume context")
	}
	if _, ok := taskOut["result"]; ok {
		t.Error("task result leaked into resume context")
	}
	if taskOut["repository"] != "example-org/example-repo" {
		t.Errorf("repository = %v", taskOut["repository"])
	}
	// 25 checkpoint dependencies plus the two in the task payload; 20 kept.
	if got, _ := taskOut["dependencies_dropped"].(int); got != 7 {
		t.Errorf("dependencies_dropped = %v, want 7", taskOut["dependencies_dropped"])
	}
	cons, _ := taskOut["constraints"].(map[string]any)
	if cons["scope"] == nil || cons["acceptance"] == nil {
		t.Errorf("constraints = %+v, want scope and acceptance preserved", cons)
	}
	if next, _ := taskOut["next_action"].(string); next == "" {
		t.Error("task next_action missing")
	}

	cp, _ := out["checkpoint"].(map[string]any)
	if cp["present"] != true || cp["blocker"] == nil {
		t.Fatalf("checkpoint = %+v, want present with blocker", cp)
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["applied"] != true || tr["overall_applied"] != true {
		t.Errorf("truncation report = %+v, want field and overall truncation", tr)
	}
	if req, _ := tr["required_retrieval"].([]string); len(req) == 0 {
		t.Error("required_retrieval missing after budget trimming")
	}
	fresh, _ := out["freshness"].(map[string]any)
	if fresh["checkpoint_fresh"] != true || fresh["claim_expired"] != false {
		t.Errorf("freshness = %+v", fresh)
	}
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	if len(refs) != 1 || refs[0]["ref"] != "example-project/plan.md" {
		t.Errorf("plan refs = %+v", refs)
	}
}

func TestResumeTaskMissingCheckpointPreservesTaskConstraints(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Interrupted example", json.RawMessage(`{
		"project":"example-project","repository":"example-org/example-repo",
		"depends_on":["dep-a"],"scope":"Do not widen the API.","acceptance":"Tests pass.",
		"next_action":"recover from the last checkpoint"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID})
	cp, _ := out["checkpoint"].(map[string]any)
	if cp["present"] != false {
		t.Fatalf("checkpoint = %+v, want absent", cp)
	}
	taskOut, _ := out["task"].(map[string]any)
	if taskOut["next_action"] != "recover from the last checkpoint" {
		t.Errorf("next_action = %v, want the task payload action", taskOut["next_action"])
	}
	if taskOut["repository"] != "example-org/example-repo" {
		t.Errorf("repository = %v", taskOut["repository"])
	}
	deps, _ := taskOut["dependencies"].([]string)
	if len(deps) != 1 || deps[0] != "dep-a" {
		t.Errorf("dependencies = %v", deps)
	}
	cons, _ := taskOut["constraints"].(map[string]any)
	if cons["scope"] == nil || cons["acceptance"] == nil {
		t.Errorf("constraints = %+v", cons)
	}
}

func TestResumeTaskSelectionIgnoresNonCheckpointDocsAndPages(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Many checkpoints", json.RawMessage(`{"project":"example-project"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	// A task-tagged note that looks like a very new checkpoint must not win.
	if _, err := s.CreateDocument(ctx, "notes/fake-checkpoint", "Fake", "note", []string{"task:" + task.ID},
		json.RawMessage(`{"schema":"tracker.checkpoint/v1","task_id":"`+task.ID+`","project":"example-project","status":"done","checkpoint_seq":999}`),
		[]byte("# not a checkpoint\n"), "text/markdown", "agent-a"); err != nil {
		t.Fatalf("create note: %v", err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	for i := 1; i <= 205; i++ {
		createCheckpointDoc(t, s, fmt.Sprintf("checkpoints/example-project/%s-%03d", task.ID, i),
			checkpointMeta(task.ID, i, base.Add(time.Duration(i)*time.Second), nil))
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID})
	if out["checkpoint_count"] != 205 {
		t.Errorf("checkpoint_count = %v, want 205 (fake note excluded)", out["checkpoint_count"])
	}
	cp, _ := out["checkpoint"].(map[string]any)
	if cp["seq"] != 205 {
		t.Errorf("latest seq = %v, want 205", cp["seq"])
	}
	limits, _ := out["limits"].(map[string]any)
	if limits["checkpoint_documents_scanned"] != 205 || limits["checkpoint_documents_truncated"] != false {
		t.Errorf("limits = %+v", limits)
	}
}

func TestResumeTaskIncrementalCursorPaginatesAndSeesPlan(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Cursor example", json.RawMessage(`{"project":"example-project","plan":"example-project/plan.md"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	plan, err := s.CreateDocument(ctx, "example-project/plan.md", "Plan", "note", nil, nil, []byte("v1 plan"), "text/markdown", "planner")
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), nil))

	first := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true, "event_limit": float64(2)})
	changes := first["changes"].(map[string]any)
	cursor := changes["next_cursor"].(string)

	tok := leaseFor(t, s, plan.ID, "tester", time.Minute)
	if _, err := s.WriteContent(ctx, plan.ID, "tester", tok, plan.Version, "text/markdown", []byte("v2 plan with a change")); err != nil {
		t.Fatalf("update plan: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID+"-next", checkpointMeta(task.ID, 2, time.Now().UTC().Add(time.Second), nil))

	seen := map[int64]bool{}
	cur := cursor
	for page := 0; page < 4; page++ {
		out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true, "event_limit": float64(1), "since": cur})
		ch := out["changes"].(map[string]any)
		events, _ := ch["events"].([]map[string]any)
		for _, e := range events {
			id, _ := e["id"].(int64)
			if seen[id] {
				t.Fatalf("event %d repeated across cursor pages", id)
			}
			seen[id] = true
		}
		next, _ := ch["next_cursor"].(string)
		if next == cur {
			break
		}
		cur = next
	}
	if len(seen) < 2 {
		t.Fatalf("saw %d distinct events, want at least the plan change and the new checkpoint", len(seen))
	}
}

func TestResumeTaskMeasurement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Measure resume", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md",
		"repository":"example-org/example-repo","depends_on":["dep-a"],
		"scope":"Keep the JSON contract stable.","acceptance":"Synthetic tests pass.",
		"next_action":"continue"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.CreateDocument(ctx, "example-project/plan.md", "Plan", "note", nil, nil,
		[]byte(strings.Repeat("plan line\n", 400)), "text/markdown", "planner"); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	evidence := []any{}
	for i := 0; i < 8; i++ {
		evidence = append(evidence, map[string]any{"kind": "note", "summary": strings.Repeat("evidence-", 30)})
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), map[string]any{
		"status": "running", "summary": strings.Repeat("summary-", 100),
		"next_action": strings.Repeat("next-", 50), "current_step": strings.Repeat("step-", 50),
		"blocker":  map[string]any{"code": "dependency", "summary": "waiting on a dependency"},
		"evidence": evidence,
	}))
	srv := resumeTestServer(s)

	// Baseline: the actual MCP responses an agent needs to reconstruct the
	// same context: task, checkpoint list, latest checkpoint content, plan.
	baseline := []any{}
	getTask, err := mcpTools["get_task"].fn(ctx, srv, "", targs{"id": task.ID})
	if err != nil {
		t.Fatalf("baseline get_task: %v", err)
	}
	baseline = append(baseline, getTask)
	listDocs, err := mcpTools["list_docs"].fn(ctx, srv, "", targs{"tag": "task:" + task.ID, "view": "full", "limit": float64(200)})
	if err != nil {
		t.Fatalf("baseline list_docs: %v", err)
	}
	baseline = append(baseline, listDocs)
	list := listDocs.(map[string]any)
	docs := list["documents"].([]Document)
	getCP, err := mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": docs[0].Slug, "include_content": true})
	if err != nil {
		t.Fatalf("baseline get_doc checkpoint: %v", err)
	}
	baseline = append(baseline, getCP)
	getPlan, err := mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": "example-project/plan.md", "include_content": true})
	if err != nil {
		t.Fatalf("baseline get_doc plan: %v", err)
	}
	baseline = append(baseline, getPlan)
	baselineBytes := 0
	for _, b := range baseline {
		baselineBytes += len(toolJSON(t, b))
	}

	compact := resumeCall(t, ctx, srv, targs{"id": task.ID})
	compactBytes := len(toolJSON(t, compact))
	withPlan := resumeCall(t, ctx, srv, targs{"id": task.ID, "include_plan": true})
	withPlanBytes := len(toolJSON(t, withPlan))

	// Worst case: a budgeted response is truncated and the caller must fetch
	// the full checkpoint and plan to recover every constraint.
	budgeted := resumeCall(t, ctx, srv, targs{"id": task.ID, "max_chars": float64(200), "max_bytes": float64(4096), "include_plan": true})
	followUps := 0
	followBytes := len(toolJSON(t, budgeted))
	if tr, _ := budgeted["truncation"].(map[string]any); tr["overall_applied"] == true {
		cpDoc, err := mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": docs[0].Slug, "include_content": true})
		if err != nil {
			t.Fatalf("follow-up get_doc checkpoint: %v", err)
		}
		planDoc, err := mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": "example-project/plan.md", "include_content": true})
		if err != nil {
			t.Fatalf("follow-up get_doc plan: %v", err)
		}
		followBytes += len(toolJSON(t, cpDoc)) + len(toolJSON(t, planDoc))
		followUps = 2
	}

	t.Logf("resume measurement: baseline=%d bytes (4 calls); compact=%d bytes (1 call, %.1f%%); with_plan=%d bytes (1 call, %.1f%%); budgeted=%d bytes + %d follow-up calls = %d bytes (est tokens: compact=%d baseline=%d)",
		baselineBytes, compactBytes, 100*float64(compactBytes)/float64(baselineBytes),
		withPlanBytes, 100*float64(withPlanBytes)/float64(baselineBytes),
		len(toolJSON(t, budgeted)), followUps, followBytes, compactBytes/4, baselineBytes/4)

	if compactBytes >= baselineBytes {
		t.Errorf("compact resume = %d bytes, baseline = %d; compact must be smaller", compactBytes, baselineBytes)
	}
	if withPlanBytes >= baselineBytes {
		t.Errorf("resume with plan = %d bytes, baseline = %d; must be smaller", withPlanBytes, baselineBytes)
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
