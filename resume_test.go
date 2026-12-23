package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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
		"id": task.ID, "max_chars": float64(200), "max_bytes": float64(8192),
	})
	raw := toolJSON(t, out)
	if len(raw) > 8192 {
		t.Fatalf("resume response = %d bytes, want <= 8192", len(raw))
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
	if tr["applied"] != true {
		t.Errorf("truncation report = %+v, want field truncation", tr)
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

func TestResumeTaskEnforcesSerializedBudget(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Huge example", json.RawMessage(`{
		"project":"example-project","plan":"example-project/`+strings.Repeat("p", 5000)+`.md",
		"repository":"example-org/`+strings.Repeat("r", 3000)+`","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	deps := []string{}
	for i := 0; i < 40; i++ {
		deps = append(deps, fmt.Sprintf("%02d-%s", i, strings.Repeat("d", 400)))
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), map[string]any{
		"status": "blocked", "summary": strings.Repeat("é", 5000),
		"next_action": strings.Repeat("next-é-", 1000), "current_step": strings.Repeat("step-", 1000),
		"commit": strings.Repeat("c", 5000), "pr": "https://example.invalid/" + strings.Repeat("p", 5000),
		"blocker":    map[string]any{"code": "review", "summary": strings.Repeat("blocker-", 1000)},
		"depends_on": deps,
	}))

	out := resumeCall(t, ctx, resumeTestServer(s), targs{
		"id": task.ID, "max_chars": float64(200), "max_bytes": float64(2048),
	})
	raw := toolJSON(t, out)
	if len(raw) > 2048 {
		t.Fatalf("resume response = %d bytes, want <= 2048", len(raw))
	}
	if !json.Valid(raw) {
		t.Fatal("resume response is not valid JSON")
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["overall_applied"] != true {
		t.Errorf("overall_applied = %v, want true at 2048 bytes", tr["overall_applied"])
	}
	if tr["do_not_act_until_required_reads"] != true {
		t.Errorf("do_not_act_until_required_reads = %v, want true", tr["do_not_act_until_required_reads"])
	}
	req, _ := tr["required_retrieval"].([]string)
	if len(req) == 0 || len(req) > 8 {
		t.Errorf("required_retrieval = %d entries, want 1..8", len(req))
	}
	for _, r := range req {
		if len([]rune(r)) > 210 {
			t.Errorf("retrieval hint too long: %d runes", len([]rune(r)))
		}
	}
	ch, _ := out["changes"].(map[string]any)
	if ch["replay_cursor"] == nil {
		t.Error("replay_cursor missing from the bounded response")
	}
	rec, _ := ch["recovery"].(map[string]any)
	if rec == nil || rec["since"] != ch["next_cursor"] {
		t.Errorf("recovery = %+v, next_cursor = %v", rec, ch["next_cursor"])
	}
}

func TestResumeTaskFallbackKeepsCanonicalRetrieval(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Fallback example", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	deps := []string{}
	for i := 0; i < 40; i++ {
		deps = append(deps, fmt.Sprintf("%02d-%s", i, strings.Repeat("d", 400)))
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), map[string]any{
		"status": "blocked", "summary": strings.Repeat("\u00e9", 5000),
		"next_action": strings.Repeat("next-", 1000), "current_step": strings.Repeat("step-", 1000),
		"blocker":    map[string]any{"code": "review", "summary": strings.Repeat("blocker-", 1000)},
		"depends_on": deps,
	}))
	docs, _, err := s.ListDocuments(ctx, "", "", "task:"+task.ID, "", "exclude", 10, 0)
	if err != nil || len(docs) != 1 {
		t.Fatalf("checkpoint docs = %d, err %v", len(docs), err)
	}
	cpID := docs[0].ID
	for _, budget := range []float64{4096, 2048} {
		out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "max_chars": float64(200), "max_bytes": budget})
		raw := toolJSON(t, out)
		if len(raw) > int(budget) {
			t.Fatalf("max_bytes=%v: response = %d bytes", budget, len(raw))
		}
		if !json.Valid(raw) {
			t.Fatalf("max_bytes=%v: invalid JSON", budget)
		}
		tr, _ := out["truncation"].(map[string]any)
		if tr["overall_applied"] != true || tr["do_not_act_until_required_reads"] != true {
			t.Errorf("max_bytes=%v: truncation = %+v", budget, tr)
		}
		req, _ := tr["required_retrieval"].([]string)
		joined := strings.Join(req, "\n")
		for _, want := range []string{"get_task " + task.ID, "get_doc " + cpID, "list_changes"} {
			if !strings.Contains(joined, want) {
				t.Errorf("max_bytes=%v: required_retrieval %v lacks %q", budget, req, want)
			}
		}
		ch, _ := out["changes"].(map[string]any)
		if ch["replay_cursor"] == nil || ch["replay_cursor"] != ch["next_cursor"] {
			t.Errorf("max_bytes=%v: changes = %+v", budget, ch)
		}
		if rec, _ := ch["recovery"].(map[string]any); rec == nil || rec["since"] != ch["replay_cursor"] {
			t.Errorf("max_bytes=%v: recovery = %+v", budget, ch["recovery"])
		}
	}
}

func TestResumeTaskMissingCheckpointPreservesTaskConstraints(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Interrupted example", json.RawMessage(`{
		"project":"example-project","repository":"example-org/example-repo",
		"branch":"fix/example","commit":"deadbee","pr":"https://example.invalid/pr/9",
		"milestone":"M2","depends_on":["dep-a"],"scope":"Do not widen the API.",
		"custom_unknown_field":"keep me private",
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
	for k, want := range map[string]string{"branch": "fix/example", "commit": "deadbee", "pr": "https://example.invalid/pr/9", "milestone": "M2"} {
		if taskOut[k] != want {
			t.Errorf("%s = %v, want %v", k, taskOut[k], want)
		}
	}
	deps, _ := taskOut["dependencies"].([]string)
	if len(deps) != 1 || deps[0] != "dep-a" {
		t.Errorf("dependencies = %v", deps)
	}
	cons, _ := taskOut["constraints"].(map[string]any)
	missing, _ := cons["missing"].([]string)
	if len(missing) != 1 || missing[0] != "acceptance" {
		t.Errorf("missing constraints = %v, want acceptance", missing)
	}
	unknown, _ := cons["unknown_keys"].([]string)
	if len(unknown) != 1 || unknown[0] != "custom_unknown_field" {
		t.Errorf("unknown keys = %v", unknown)
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["do_not_act_until_required_reads"] != true {
		t.Error("do_not_act_until_required_reads must be true for incomplete constraints")
	}
	req, _ := tr["required_retrieval"].([]string)
	found := false
	for _, r := range req {
		if strings.Contains(r, "get_task") {
			found = true
		}
	}
	if !found {
		t.Errorf("required_retrieval = %v, want a get_task hint", req)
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
	// A checkpoint tagged for this task but declaring another task id must be
	// reported as uncertain, not silently trusted.
	other := "99999999-9999-4999-8999-999999999999"
	raw, _ := json.Marshal(checkpointMeta(other, 9999, time.Now().UTC(), map[string]any{"status": "done"}))
	if _, err := s.CreateDocument(ctx, "checkpoints/example-project/mismatch", "Mismatch", checkpointKind,
		[]string{checkpointTag, "task:" + task.ID}, raw, []byte("# checkpoint\n"), "text/markdown", "agent-a"); err != nil {
		t.Fatalf("create mismatched checkpoint: %v", err)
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
	if cp["fresh"] != false || cp["fresh_uncertain"] != true {
		t.Errorf("checkpoint freshness = %v/%v, want false/true under uncertain selection", cp["fresh"], cp["fresh_uncertain"])
	}
	sel, _ := out["selection"].(map[string]any)
	if sel["mismatched_task_id"] != 1 || sel["uncertain"] != true {
		t.Errorf("selection = %+v", sel)
	}
	limits, _ := out["limits"].(map[string]any)
	if limits["checkpoint_documents_scanned"] != 206 || limits["checkpoint_documents_truncated"] != false {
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
	plan, err := s.CreateDocument(ctx, "example-project/plan.md", "Plan", "note", nil, nil, []byte(strings.Repeat("v1-plan-", 2000)), "text/markdown", "planner")
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), nil))

	first := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "event_limit": float64(2)})
	changes := first["changes"].(map[string]any)
	cursor := changes["next_cursor"].(string)

	tok := leaseFor(t, s, plan.ID, "tester", time.Minute)
	if _, err := s.WriteContent(ctx, plan.ID, "tester", tok, plan.Version, "text/markdown", []byte(strings.Repeat("v2-plan-change-", 2000))); err != nil {
		t.Fatalf("update plan: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID+"-next", checkpointMeta(task.ID, 2, time.Now().UTC().Add(time.Second), nil))

	seen := map[int64]bool{}
	sawPlan := false
	cur := cursor
	for page := 0; page < 6; page++ {
		out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "event_limit": float64(1), "since": cur})
		ch := out["changes"].(map[string]any)
		events, _ := ch["events"].([]map[string]any)
		for _, e := range events {
			id, _ := e["id"].(int64)
			if seen[id] {
				t.Fatalf("event %d repeated across cursor pages", id)
			}
			seen[id] = true
			if slug, _ := e["slug"].(string); slug == "example-project/plan.md" {
				sawPlan = true
			}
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
	if !sawPlan {
		t.Error("plan change was not matched without include_plan")
	}

	withPlan := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true, "max_chars": float64(200)})
	fetched, _ := withPlan["plans"].(map[string]any)["fetched"].(map[string]any)
	if fetched["content_truncated"] != true {
		t.Errorf("fetched plan content_truncated = %v, want true", fetched["content_truncated"])
	}
	planID, _ := fetched["doc_id"].(string)
	req, _ := withPlan["truncation"].(map[string]any)["required_retrieval"].([]string)
	foundPlan := false
	for _, r := range req {
		if strings.Contains(r, planID) {
			foundPlan = true
			if !strings.Contains(r, "include_content=true") {
				t.Errorf("plan retrieval hint lacks include_content=true: %v", r)
			}
		}
	}
	if !foundPlan {
		t.Errorf("required_retrieval = %v, want the plan doc id %s", req, planID)
	}
}

func TestResumeTaskBudgetDropKeepsCursorRecoverable(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Recoverable cursor", json.RawMessage(`{"project":"example-project"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), nil))
	first := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID})
	since := first["changes"].(map[string]any)["next_cursor"].(string)
	for i := 2; i <= 8; i++ {
		createCheckpointDoc(t, s, fmt.Sprintf("checkpoints/example-project/%s-%03d", task.ID, i), checkpointMeta(task.ID, i, time.Now().UTC(), map[string]any{
			"summary": strings.Repeat("é", 4000), "depends_on": []string{strings.Repeat("d", 4000)},
		}))
	}
	srv := resumeTestServer(s)
	unbudgeted := resumeCall(t, ctx, srv, targs{"id": task.ID, "since": since, "event_limit": float64(50)})
	unbudgetedEvents := unbudgeted["changes"].(map[string]any)["events"].([]map[string]any)
	delivered := []int64{}
	for _, e := range unbudgetedEvents {
		evID, _ := e["id"].(int64)
		delivered = append(delivered, evID)
	}
	if len(delivered) == 0 {
		t.Fatal("no events delivered before the budget test")
	}

	out := resumeCall(t, ctx, srv, targs{
		"id": task.ID, "since": since, "max_chars": float64(200), "max_bytes": float64(2048), "event_limit": float64(50),
	})
	raw := toolJSON(t, out)
	if len(raw) > 2048 {
		t.Fatalf("resume response = %d bytes, want <= 2048", len(raw))
	}
	ch := out["changes"].(map[string]any)
	tr, _ := out["truncation"].(map[string]any)
	if tr["overall_applied"] != true {
		t.Fatal("expected the overall budget to trim this response")
	}
	rec, _ := ch["recovery"].(map[string]any)
	if rec == nil {
		t.Fatalf("events dropped without recovery: %+v", ch)
	}
	// Recovery must point at the original cursor, not the last discarded event.
	if rec["since"] != since {
		t.Errorf("recovery since = %v, want the original %v", rec["since"], since)
	}
	if rec["tool"] != "list_changes" {
		t.Errorf("recovery tool = %v", rec["tool"])
	}
	replay, err := mcpTools["list_changes"].fn(ctx, srv, "", targs{"since": rec["since"], "limit": float64(200)})
	if err != nil {
		t.Fatalf("list_changes replay: %v", err)
	}
	replayIDs := map[int64]bool{}
	for _, e := range replay.(map[string]any)["events"].([]Event) {
		replayIDs[e.ID] = true
	}
	for _, evID := range delivered {
		if !replayIDs[evID] {
			t.Errorf("delivered event %d is not replayable from the recovery cursor", evID)
		}
	}
	if _, ok := ch["scanned"]; !ok {
		t.Error("changes.scanned missing")
	}
	if _, ok := ch["has_more"]; !ok {
		t.Error("changes.has_more missing")
	}
}

func TestResumeTaskMeasurement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	planSlug := "example-project/plan.md"
	task, err := s.CreateTask(ctx, "Measure resume", json.RawMessage(`{
		"project":"example-project","plan":"`+planSlug+`",
		"repository":"example-org/example-repo","depends_on":["dep-a"],
		"scope":"Keep the JSON contract stable.","acceptance":"Synthetic tests pass.",
		"next_action":"continue"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.CreateDocument(ctx, planSlug, "Plan", "note", nil, nil,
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

	// Baseline: the actual MCP responses an agent needs to reconstruct the same
	// context: task, checkpoint list, latest checkpoint content, plan content.
	baselineCalls := 0
	baselineBytes := 0
	addBaseline := func(out any, err error) {
		if err != nil {
			t.Fatalf("baseline call: %v", err)
		}
		baselineCalls++
		baselineBytes += len(toolJSON(t, out))
	}
	out, err := mcpTools["get_task"].fn(ctx, srv, "", targs{"id": task.ID})
	addBaseline(out, err)
	out, err = mcpTools["list_docs"].fn(ctx, srv, "", targs{"tag": "task:" + task.ID, "view": "full", "limit": float64(200)})
	addBaseline(out, err)
	docs := out.(map[string]any)["documents"].([]Document)
	out, err = mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": docs[0].Slug, "include_content": true})
	addBaseline(out, err)
	out, err = mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": planSlug, "include_content": true})
	addBaseline(out, err)

	// Count every follow-up the compact response says is required.
	measureFollowUps := func(resp map[string]any) (calls, bytes int) {
		tr, _ := resp["truncation"].(map[string]any)
		req, _ := tr["required_retrieval"].([]string)
		seen := map[string]bool{}
		ch, _ := resp["changes"].(map[string]any)
		for _, hint := range req {
			category := ""
			switch {
			case strings.Contains(hint, "get_task"):
				category = "get_task"
			case strings.Contains(hint, "list_changes"):
				category = "list_changes"
			case strings.Contains(hint, "plan"):
				category = "plan"
			case strings.Contains(hint, "get_doc"):
				category = "checkpoint"
			default:
				continue
			}
			if seen[category] {
				continue
			}
			seen[category] = true
			var o any
			var e error
			switch category {
			case "get_task":
				o, e = mcpTools["get_task"].fn(ctx, srv, "", targs{"id": task.ID})
			case "plan":
				o, e = mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": planSlug, "include_content": true})
			case "checkpoint":
				o, e = mcpTools["get_doc"].fn(ctx, srv, "", targs{"id": docs[0].Slug, "include_content": true})
			case "list_changes":
				since := ch["since"]
				if rec, ok := ch["recovery"].(map[string]any); ok {
					since = rec["since"]
				}
				o, e = mcpTools["list_changes"].fn(ctx, srv, "", targs{"since": since, "limit": float64(100)})
			}
			if e != nil {
				t.Fatalf("required follow-up %s: %v", category, e)
			}
			calls++
			bytes += len(toolJSON(t, o))
		}
		return calls, bytes
	}

	refOnly := resumeCall(t, ctx, srv, targs{"id": task.ID})
	refCalls, refFollowBytes := measureFollowUps(refOnly)
	refBytes := len(toolJSON(t, refOnly)) + refFollowBytes

	// Prefix workflow: the plan is truncated at 200 chars, so the plan fetch is
	// mandatory. It can honestly cost more than the baseline; report it.
	prefix := resumeCall(t, ctx, srv, targs{"id": task.ID, "include_plan": true, "max_chars": float64(200)})
	prefixCalls, prefixFollowBytes := measureFollowUps(prefix)
	prefixBytes := len(toolJSON(t, prefix)) + prefixFollowBytes

	// Full-plan workflow: a budget large enough to inline the whole plan.
	full := resumeCall(t, ctx, srv, targs{"id": task.ID, "include_plan": true, "max_chars": float64(10000)})
	fullCalls, fullFollowBytes := measureFollowUps(full)
	fullBytes := len(toolJSON(t, full)) + fullFollowBytes

	budgeted := resumeCall(t, ctx, srv, targs{"id": task.ID, "include_plan": true, "max_chars": float64(200), "max_bytes": float64(2048)})
	budgetCalls, budgetFollowBytes := measureFollowUps(budgeted)
	budgetBytes := len(toolJSON(t, budgeted)) + budgetFollowBytes

	t.Logf("resume measurement: baseline=%d bytes (%d calls); ref_only=%d bytes (%d calls); prefix_plus_followup=%d bytes (%d calls); full_plan=%d bytes (%d calls); budgeted_equivalent=%d bytes (%d calls)",
		baselineBytes, baselineCalls, refBytes, 1+refCalls, prefixBytes, 1+prefixCalls, fullBytes, 1+fullCalls, budgetBytes, 1+budgetCalls)
	t.Logf("prefix_plus_followup vs baseline: %d vs %d bytes (%.1f%%) - reported as-is",
		prefixBytes, baselineBytes, 100*float64(prefixBytes)/float64(baselineBytes))

	if refBytes >= baselineBytes {
		t.Errorf("ref-only equivalent = %d bytes, baseline = %d; must be smaller", refBytes, baselineBytes)
	}
	if fullBytes >= baselineBytes {
		t.Errorf("full-plan equivalent = %d bytes, baseline = %d; must be smaller", fullBytes, baselineBytes)
	}
	if prefixCalls == 0 {
		t.Error("prefix workflow should require at least one plan follow-up")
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

func TestResumeTaskTagOnlyJoinIsUncertain(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Tag join", json.RawMessage(`{"project":"example-project"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1, "project": "example-project",
		"status": "running", "checkpoint_seq": 1, "checkpoint_at": time.Now().UTC().Format(time.RFC3339),
	})
	if _, err := s.CreateDocument(ctx, "checkpoints/example-project/tag-only", "Tag only", checkpointKind,
		[]string{checkpointTag, "task:" + task.ID}, raw, []byte("# checkpoint\n"), "text/markdown", "agent-a"); err != nil {
		t.Fatalf("create tag-only checkpoint: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID})
	cp, _ := out["checkpoint"].(map[string]any)
	if cp["fresh"] != false || cp["fresh_uncertain"] != true {
		t.Errorf("freshness = %v/%v, want false/true for a tag-only join", cp["fresh"], cp["fresh_uncertain"])
	}
	sel, _ := out["selection"].(map[string]any)
	if sel["unjoined"] != 1 || sel["uncertain"] != true {
		t.Errorf("selection = %+v, want one unjoined and uncertain", sel)
	}
}

func TestResumeTaskBootstrapWatermarkDoesNotSkipConcurrentEarlierXid(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Concurrent xid", json.RawMessage(`{"project":"example-project"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	srv := resumeTestServer(s)

	// A starts first and stays open; B starts later and commits.
	txA, err := s.q(ctx).Begin(ctx)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer txA.Rollback(ctx)
	var aID int64
	if err := txA.QueryRow(ctx, `insert into events (workspace, kind, actor, task_id)
		values ('default', 'task_claimed', 'agent-a', $1) returning id`, task.ID).Scan(&aID); err != nil {
		t.Fatalf("insert A: %v", err)
	}
	txB, err := s.q(ctx).Begin(ctx)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	var bID int64
	if err := txB.QueryRow(ctx, `insert into events (workspace, kind, actor, task_id)
		values ('default', 'task_completed', 'agent-b', $1) returning id`, task.ID).Scan(&bID); err != nil {
		t.Fatalf("insert B: %v", err)
	}
	if err := txB.Commit(ctx); err != nil {
		t.Fatalf("commit B: %v", err)
	}

	// Bootstrap while A is still uncommitted. The cursor must sit at or below
	// A's xid, otherwise A is skipped forever once it commits.
	out := resumeCall(t, ctx, srv, targs{"id": task.ID})
	cursor := out["changes"].(map[string]any)["next_cursor"].(string)
	if err := txA.Commit(ctx); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	replay, err := mcpTools["list_changes"].fn(ctx, srv, "", targs{"since": cursor, "limit": float64(100)})
	if err != nil {
		t.Fatalf("list_changes: %v", err)
	}
	ids := map[int64]bool{}
	for _, e := range replay.(map[string]any)["events"].([]Event) {
		ids[e.ID] = true
	}
	if !ids[aID] {
		t.Fatalf("concurrent earlier event %d was skipped by bootstrap cursor %q (B=%d)", aID, cursor, bID)
	}
}

func TestResumeTaskOverallFlagAfterSuccessfulReduction(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Overall flag", json.RawMessage(`{
		"project":"example-project","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	evidence := []any{}
	for i := 0; i < 100; i++ {
		evidence = append(evidence, map[string]any{"kind": "note", "summary": strings.Repeat("evidence-", 60)})
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), map[string]any{
		"status": "running", "summary": "small summary", "next_action": "continue",
		"evidence": evidence,
	}))
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "max_bytes": float64(4096)})
	raw := toolJSON(t, out)
	if len(raw) > 4096 {
		t.Fatalf("response = %d bytes, want <= 4096", len(raw))
	}
	if _, ok := out["selection"]; !ok {
		t.Fatal("expected an ordinary bounded response, not the fallback")
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["overall_applied"] != true {
		t.Errorf("overall_applied = %v after a successful reduction", tr["overall_applied"])
	}
	dropped, _ := tr["dropped"].(map[string]int)
	if len(dropped) == 0 {
		t.Errorf("dropped = %v, want recorded losses", tr["dropped"])
	}
}

// The bootstrap cursor must be captured before any task/checkpoint/plan read.
// Otherwise a write committed between a read and the watermark can sit behind
// the cursor forever. The concurrent-xid test covers the watermark semantics;
// this guards the ordering itself, which is otherwise timing-dependent.
func TestResumeTaskCapturesWatermarkBeforeReads(t *testing.T) {
	src, err := os.ReadFile("mcp.go")
	if err != nil {
		t.Fatalf("read mcp.go: %v", err)
	}
	text := string(src)
	start := strings.Index(text, `"resume_task": {`)
	if start < 0 {
		t.Fatal("resume_task block not found")
	}
	end := strings.Index(text[start:], `"enqueue_task": {`)
	if end < 0 {
		t.Fatal("resume_task block end not found")
	}
	block := text[start : start+end]
	pos := func(s string) int { return strings.Index(block, s) }
	watermark := pos("ChangeWatermark")
	if watermark < 0 {
		t.Fatal("ChangeWatermark not found in resume_task")
	}
	if n := strings.Count(block, "ChangeWatermark"); n != 1 {
		t.Errorf("ChangeWatermark appears %d times, want exactly 1", n)
	}
	for _, read := range []string{"s.store.GetTask(", "s.store.ListDocuments(", "s.store.GetDocument("} {
		if at := pos(read); at >= 0 && at < watermark {
			t.Errorf("%s occurs before ChangeWatermark (read=%d watermark=%d)", read, at, watermark)
		}
	}
}

func TestResumeTaskBootstrapWatermarkCapturedBeforePlanRead(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Watermark ordering", json.RawMessage(`{
		"project":"example-project","plan":"example-project/plan.md"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	plan, err := s.CreateDocument(ctx, "example-project/plan.md", "Plan", "note", nil, nil,
		[]byte("plan v1"), "text/markdown", "planner")
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, checkpointMeta(task.ID, 1, time.Now().UTC(), nil))

	// U updates the plan and holds ACCESS EXCLUSIVE on documents. The resume
	// read blocks here, so U commits exactly between that read and where the
	// old code captured its watermark.
	txU, err := s.q(ctx).Begin(ctx)
	if err != nil {
		t.Fatalf("begin U: %v", err)
	}
	defer txU.Rollback(ctx)
	if _, err := txU.Exec(ctx, `update documents set title = 'Plan v2' where id = $1`, plan.ID); err != nil {
		t.Fatalf("update plan: %v", err)
	}
	var uEventID int64
	if err := txU.QueryRow(ctx, `insert into events (workspace, kind, actor, doc_id)
		values ('default', 'doc_updated', 'tester', $1) returning id`, plan.ID).Scan(&uEventID); err != nil {
		t.Fatalf("insert plan event: %v", err)
	}
	if _, err := txU.Exec(ctx, `lock table documents in access exclusive mode`); err != nil {
		t.Fatalf("lock documents: %v", err)
	}

	type resumeResult struct {
		out map[string]any
		err error
	}
	ch := make(chan resumeResult, 1)
	go func() {
		o, e := mcpTools["resume_task"].fn(ctx, resumeTestServer(s), "", targs{"id": task.ID, "include_plan": true})
		m, _ := o.(map[string]any)
		ch <- resumeResult{m, e}
	}()

	// Wait until the resume query is actually blocked on the documents lock.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := s.q(ctx).QueryRow(ctx, `select count(*) from pg_stat_activity
			where wait_event_type = 'Lock' and query ilike '%from documents%'`).Scan(&waiting); err != nil {
			t.Fatalf("inspect pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("resume did not block on the documents lock")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := txU.Commit(ctx); err != nil {
		t.Fatalf("commit U: %v", err)
	}
	res := <-ch
	if res.err != nil {
		t.Fatalf("resume: %v", res.err)
	}
	changes, _ := res.out["changes"].(map[string]any)
	cursor, _ := changes["next_cursor"].(string)
	replay, err := mcpTools["list_changes"].fn(ctx, resumeTestServer(s), "", targs{"since": cursor, "limit": float64(100)})
	if err != nil {
		t.Fatalf("list_changes: %v", err)
	}
	ids := map[int64]bool{}
	for _, e := range replay.(map[string]any)["events"].([]Event) {
		ids[e.ID] = true
	}
	if !ids[uEventID] {
		t.Fatalf("plan event %d was skipped by bootstrap cursor %q", uEventID, cursor)
	}
}

func TestResumeTruncationReservesSuffixAtUnicodeBoundaries(t *testing.T) {
	suffixLen := len([]rune(resumeTruncationSuffix))
	for _, limit := range []int{0, 1, suffixLen - 1, suffixLen, suffixLen + 1, 20, 200} {
		for _, value := range []string{
			strings.Repeat("\u00e9", 400),
			strings.Repeat("\U0001F469\u200D\U0001F4BB", 100),
			"ascii-" + strings.Repeat("x", 400),
		} {
			tr := &resumeTruncation{limit: limit}
			got := tr.text("f", value)
			if !utf8.ValidString(got) {
				t.Errorf("limit %d: invalid UTF-8 at a rune boundary", limit)
			}
			if limit > 0 && utf8.RuneCountInString(got) > limit {
				t.Errorf("limit %d: result has %d runes", limit, utf8.RuneCountInString(got))
			}
			if limit > suffixLen && !strings.HasSuffix(got, resumeTruncationSuffix) {
				t.Errorf("limit %d: missing truncation marker", limit)
			}
			if limit > suffixLen && len([]rune(value)) > limit && !tr.reported("f") {
				t.Errorf("limit %d: truncation not recorded in fields", limit)
			}
		}
	}
	// runePrefix must stay safe (no panic, valid UTF-8) at a zero limit.
	if got := runePrefix("abc", 0); !utf8.ValidString(got) {
		t.Errorf("runePrefix zero = %q", got)
	}
}

func TestResumeTaskResultPlanAndBlocker(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Result plan", json.RawMessage(`{
		"project":"example-project","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	planSlug := "example-project/result-plan.md"
	if _, err := s.CreateDocument(ctx, planSlug, "Plan", "note", nil, nil, []byte("short result plan"), "text/markdown", "planner"); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	result, _ := json.Marshal(map[string]any{
		"plan":    planSlug,
		"blocker": map[string]any{"code": "review", "summary": "waiting for reviewer", "ref": "ticket-9"},
	})
	if _, err := s.CompleteTask(ctx, task.ID, "done", result, "agent-a"); err != nil {
		t.Fatalf("complete task: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true})
	taskOut, _ := out["task"].(map[string]any)
	if taskOut["plan"] != planSlug {
		t.Errorf("task plan = %v, want result plan %q", taskOut["plan"], planSlug)
	}
	blocker, _ := taskOut["blocker"].(map[string]any)
	if blocker == nil || blocker["summary"] != "waiting for reviewer" || blocker["code"] != "review" || blocker["ref"] != "ticket-9" {
		t.Errorf("task blocker = %+v, want result blocker", taskOut["blocker"])
	}
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	if len(refs) != 1 || refs[0]["ref"] != planSlug || refs[0]["source"] != "result" {
		t.Errorf("plan refs = %+v, want one result reference", refs)
	}
	fetched, _ := plans["fetched"].(map[string]any)
	if fetched["found"] != true || fetched["content"] != "short result plan" || fetched["content_truncated"] == true {
		t.Errorf("fetched plan = %+v, want complete result plan content", fetched)
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["do_not_act_until_required_reads"] == true || tr["incomplete"] == true {
		t.Errorf("truncation = %+v, want complete small task context", tr)
	}
}

func TestResumeTaskFallbackRetainsResultPlanAndBlocker(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	deps := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		deps = append(deps, fmt.Sprintf("%02d-%s", i, strings.Repeat("d", 400)))
	}
	payload, _ := json.Marshal(map[string]any{
		"project": "example-project", "scope": "s", "acceptance": "a", "depends_on": deps,
	})
	task, err := s.CreateTask(ctx, "Fallback result plan", payload, "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	planSlug := "example-project/deleted-plan.md"
	result, _ := json.Marshal(map[string]any{
		"plan":    planSlug,
		"blocker": map[string]any{"code": "review", "summary": "waiting for reviewer"},
	})
	if _, err := s.CompleteTask(ctx, task.ID, "done", result, "agent-a"); err != nil {
		t.Fatalf("complete task: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "max_bytes": float64(2048), "max_chars": float64(200)})
	raw := toolJSON(t, out)
	if len(raw) > 2048 {
		t.Fatalf("resume response = %d bytes, want <= 2048", len(raw))
	}
	if _, ok := out["selection"]; ok {
		t.Fatalf("expected compact fallback, got ordinary response (%d bytes)", len(raw))
	}
	taskOut, _ := out["task"].(map[string]any)
	if taskOut["plan"] != planSlug {
		t.Errorf("fallback task plan = %v, want %q", taskOut["plan"], planSlug)
	}
	blocker, _ := taskOut["blocker"].(map[string]any)
	if blocker == nil || blocker["summary"] != "waiting for reviewer" {
		t.Errorf("fallback task blocker = %+v, want result blocker", taskOut["blocker"])
	}
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	if len(refs) != 1 || refs[0]["ref"] != planSlug || refs[0]["source"] != "result" {
		t.Errorf("fallback plan refs = %+v, want result reference", refs)
	}
}

func TestResumeTaskNonTextPlanAttachmentNotInlined(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	planSlug := "example-project/plan.pdf"
	task, err := s.CreateTask(ctx, "Attachment plan", json.RawMessage(`{
		"project":"example-project","plan":"`+planSlug+`","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	plan, err := s.CreateDocument(ctx, planSlug, "Plan attachment", "note", nil, nil,
		[]byte("%PDF-1.7\n\xff\xfe\x00binary"), "application/pdf", "planner")
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true, "max_chars": float64(200)})
	plans, _ := out["plans"].(map[string]any)
	fetched, _ := plans["fetched"].(map[string]any)
	if fetched["found"] != true || fetched["doc_id"] != plan.ID {
		t.Errorf("fetched plan = %+v, want found text attachment %s", fetched, plan.ID)
	}
	if _, ok := fetched["content"]; ok {
		t.Errorf("attachment bytes were inlined as text: %+v", fetched)
	}
	if fetched["content_truncated"] == true {
		t.Errorf("attachment reports text truncation: %+v", fetched)
	}
	if omitted, _ := fetched["content_omitted"].(string); !strings.Contains(omitted, "attachment") {
		t.Errorf("content_omitted = %q, want attachment guidance", omitted)
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["do_not_act_until_required_reads"] != true || tr["incomplete"] != true {
		t.Errorf("truncation = %+v, want a required plan read", tr)
	}
	req, _ := tr["required_retrieval"].([]string)
	found := false
	for _, r := range req {
		if strings.Contains(r, plan.ID) && strings.Contains(r, "get_doc") && strings.Contains(r, "get_raw") {
			found = true
		}
	}
	if !found {
		t.Errorf("required_retrieval = %v, want content_url/get_raw plan guidance", req)
	}
}

func TestResumeTaskIncrementalDeliversHardDeletedPlanEvent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		useID bool
	}{
		{name: "slug"}, {name: "uuid", useID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			planSlug := "example-project/deleted-plan.md"
			plan, err := s.CreateDocument(ctx, planSlug, "Deleted plan", "note", nil, nil,
				[]byte("plan content"), "text/markdown", "planner")
			if err != nil {
				t.Fatalf("create plan: %v", err)
			}
			ref := planSlug
			if tc.useID {
				ref = plan.ID
			}
			payload, _ := json.Marshal(map[string]any{"project": "example-project", "plan": ref})
			task, err := s.CreateTask(ctx, "Deleted plan task", payload, "planner")
			if err != nil {
				t.Fatalf("create task: %v", err)
			}
			srv := resumeTestServer(s)
			first := resumeCall(t, ctx, srv, targs{"id": task.ID})
			cursor := first["changes"].(map[string]any)["next_cursor"].(string)
			if _, err := s.HardDeleteDocument(ctx, plan.ID, plan.Slug, "tester", false); err != nil {
				t.Fatalf("hard delete plan: %v", err)
			}
			next := resumeCall(t, ctx, srv, targs{"id": task.ID, "since": cursor})
			changes := next["changes"].(map[string]any)
			events, _ := changes["events"].([]map[string]any)
			sawDelete := false
			for _, e := range events {
				if e["kind"] == "doc_hard_deleted" && e["slug"] == planSlug {
					sawDelete = true
				}
			}
			if !sawDelete {
				t.Errorf("incremental events = %+v, want doc_hard_deleted for %s", events, planSlug)
			}
			plans, _ := next["plans"].(map[string]any)
			refs, _ := plans["refs"].([]map[string]any)
			if len(refs) != 1 || refs[0]["ref"] != ref || refs[0]["found"] != false {
				t.Errorf("plan refs = %+v, want unresolved reference %q", refs, ref)
			}
		})
	}
}

func TestResumeTaskBootstrapHasMoreIdentifiesReplayCursor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Bootstrap sample", json.RawMessage(`{
		"project":"example-project","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.CompleteTask(ctx, task.ID, "done", json.RawMessage(`{"summary":"done"}`), "agent-a"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	srv := resumeTestServer(s)
	out := resumeCall(t, ctx, srv, targs{"id": task.ID, "event_limit": float64(1)})
	changes, _ := out["changes"].(map[string]any)
	if changes["has_more"] != true {
		t.Fatalf("changes = %+v, want has_more true with event_limit=1", changes)
	}
	if changes["pagination"] != "bootstrap_sample" || changes["non_pageable"] != true {
		t.Errorf("changes = %+v, want non-pageable bootstrap sample markers", changes)
	}
	rec, _ := changes["recovery"].(map[string]any)
	if rec == nil || rec["tool"] != "list_changes" || rec["since"] != changes["replay_cursor"] {
		t.Fatalf("recovery = %+v, replay_cursor = %v", rec, changes["replay_cursor"])
	}
	if rec["since"] == changes["next_cursor"] {
		t.Errorf("recovery cursor %v equals forward next_cursor; older history would be unreachable", rec["since"])
	}
	replay, err := mcpTools["list_changes"].fn(ctx, srv, "", targs{"since": rec["since"], "limit": float64(100)})
	if err != nil {
		t.Fatalf("list_changes replay: %v", err)
	}
	replayed := replay.(map[string]any)["events"].([]Event)
	if len(replayed) < 2 {
		t.Errorf("workspace replay from recovery cursor returned %d events, want older task events included", len(replayed))
	}
	all := resumeCall(t, ctx, srv, targs{"id": task.ID, "event_limit": float64(10)})
	allChanges, _ := all["changes"].(map[string]any)
	if allChanges["has_more"] != false || allChanges["pagination"] != "bootstrap" || allChanges["recovery"] != nil {
		t.Errorf("complete bootstrap changes = %+v, want pagination=bootstrap and no recovery", allChanges)
	}
}

func TestResumeTaskNeverTruncatesPlanIdentifiers(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	longPlan := "example-project/" + strings.Repeat("p", 220) + ".md"
	resolvedSlug := "example-project/" + strings.Repeat("r", 220) + ".md"
	resolved, err := s.CreateDocument(ctx, resolvedSlug, "Secondary plan", "note", nil, nil,
		[]byte("secondary plan body"), "text/markdown", "planner")
	if err != nil {
		t.Fatalf("create secondary plan: %v", err)
	}
	deps := make([]string, 40)
	for i := range deps {
		deps[i] = fmt.Sprintf("%02d-%s", i, strings.Repeat("d", 400))
	}
	payload, _ := json.Marshal(map[string]any{
		"project": "example-project", "plan": longPlan, "scope": "s", "acceptance": "a",
		"depends_on": deps,
	})
	task, err := s.CreateTask(ctx, "Long plan identifiers", payload, "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	result, _ := json.Marshal(map[string]any{"plan": resolvedSlug})
	if _, err := s.CompleteTask(ctx, task.ID, "done", result, "agent-a"); err != nil {
		t.Fatalf("complete task: %v", err)
	}
	srv := resumeTestServer(s)

	// Ordinary response, with a reference longer than max_chars=200: the
	// reference must still be complete and the response must not be the
	// fallback projection.
	normal := resumeCall(t, ctx, srv, targs{
		"id": task.ID, "include_plan": true, "max_chars": float64(200), "max_bytes": float64(16384),
	})
	if _, ok := normal["selection"]; !ok {
		t.Fatalf("expected the ordinary response with selection, got %s", toolJSON(t, normal))
	}
	normalPlans, _ := normal["plans"].(map[string]any)
	normalRefs, _ := normalPlans["refs"].([]map[string]any)
	if len(normalRefs) != 2 || normalRefs[0]["ref"] != longPlan || normalRefs[1]["ref"] != resolvedSlug {
		t.Fatalf("normal plan refs = %+v, want both complete refs", normalRefs)
	}
	nf, _ := normalPlans["not_fetched"].([]map[string]any)
	if len(nf) != 1 || nf[0]["ref"] != resolvedSlug {
		t.Errorf("not_fetched = %+v, want the complete secondary slug", nf)
	}
	normalTr, _ := normal["truncation"].(map[string]any)
	normalReq, _ := normalTr["required_retrieval"].([]string)
	sawResolvedUUID := false
	for _, r := range normalReq {
		if strings.Contains(r, resolvedSlug[:40]) && !strings.Contains(r, resolvedSlug) {
			t.Errorf("required command carries a partial plan slug: %q", r)
		}
		if strings.Contains(r, "get_doc "+resolved.ID) {
			sawResolvedUUID = true
		}
	}
	if !sawResolvedUUID {
		t.Errorf("required_retrieval = %v, want the resolved secondary plan by UUID %s", normalReq, resolved.ID)
	}

	out := resumeCall(t, ctx, srv, targs{
		"id": task.ID, "include_plan": true, "max_chars": float64(200), "max_bytes": float64(2048),
	})
	raw := toolJSON(t, out)
	if len(raw) > 2048 {
		t.Fatalf("response = %d bytes, want <= 2048", len(raw))
	}
	tr, _ := out["truncation"].(map[string]any)
	if tr["overall_applied"] != true {
		t.Fatalf("truncation = %+v, want the compact fallback", tr)
	}
	if tr["required_retrieval_complete"] == false {
		rr, _ := tr["restart_recovery"].([]string)
		if len(rr) == 0 {
			t.Errorf("truncation reports an incomplete read list without restart_recovery: %+v", tr)
		}
	}
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	for _, ref := range refs {
		ident := asString(ref["ref"])
		if ident != longPlan && ident != resolvedSlug {
			t.Errorf("fallback ref = %q, want a complete identifier", ident)
		}
	}
	if len(refs) == 0 && asInt(plans["refs_dropped"]) == 0 {
		t.Errorf("plans = %+v, want refs kept or counted as dropped", plans)
	}
	taskOut, _ := out["task"].(map[string]any)
	if p, ok := taskOut["plan"].(string); ok && p != longPlan {
		t.Errorf("fallback task.plan = %q, want the complete identifier or omission", p)
	}
	req, _ := tr["required_retrieval"].([]string)
	if len(req) == 0 {
		t.Fatalf("required_retrieval empty; expected a recovery command")
	}
	sawTaskFallback := false
	for _, r := range req {
		// Any command mentioning a plan must carry the whole identifier,
		// never a runePrefix prefix of it.
		for _, ident := range []string{longPlan, resolvedSlug} {
			if strings.Contains(r, ident[:40]) && !strings.Contains(r, ident) {
				t.Errorf("required command carries a partial plan ref: %q", r)
			}
		}
		if strings.Contains(r, "get_task "+task.ID) {
			sawTaskFallback = true
		}
	}
	if !sawTaskFallback {
		t.Errorf("required_retrieval = %v, want a get_task fallback for the unresolved ref", req)
	}
}

func TestResumeTaskNoPlanSkipsRecoveryReads(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "No plan", json.RawMessage(`{
		"project":"example-project","scope":"s","acceptance":"a"}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true})
	plans, _ := out["plans"].(map[string]any)
	fetched, _ := plans["fetched"].(map[string]any)
	if fetched["found"] != false || fetched["reason"] != "no plan reference" {
		t.Errorf("fetched = %+v, want a certain no-plan answer", fetched)
	}
	tr, _ := out["truncation"].(map[string]any)
	req, _ := tr["required_retrieval"].([]string)
	for _, r := range req {
		if strings.Contains(r, "plan reference") {
			t.Errorf("required read %q asks to recover a plan that does not exist", r)
		}
	}
	if tr["do_not_act_until_required_reads"] == true || tr["incomplete"] == true {
		t.Errorf("truncation = %+v, want no required reads for a certain no-plan task", tr)
	}
}

func TestResumeTaskUUIDPlanDoesNotAdoptSlugSuccessor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	uuid := "00000000-0000-4000-8000-000000000001"
	replacement, err := s.CreateDocument(ctx, uuid, "Replacement", "note", nil, nil,
		[]byte("replacement body"), "text/markdown", "planner")
	if err != nil {
		t.Fatalf("create replacement: %v", err)
	}
	payload, _ := json.Marshal(map[string]any{
		"project": "example-project", "plan": uuid, "scope": "s", "acceptance": "a",
	})
	task, err := s.CreateTask(ctx, "UUID plan", payload, "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	out := resumeCall(t, ctx, resumeTestServer(s), targs{"id": task.ID, "include_plan": true})
	plans, _ := out["plans"].(map[string]any)
	refs, _ := plans["refs"].([]map[string]any)
	if len(refs) != 1 || refs[0]["found"] != false || refs[0]["identity_mismatch"] != true {
		t.Fatalf("plan refs = %+v, want the UUID kept unresolved with an identity mismatch", refs)
	}
	if refs[0]["doc_id"] == replacement.ID {
		t.Errorf("plan ref adopted the slug successor %s", replacement.ID)
	}
	fetched, _ := plans["fetched"].(map[string]any)
	if fetched["found"] != false {
		t.Errorf("fetched = %+v, want the successor not adopted", fetched)
	}
	if _, ok := fetched["content"]; ok {
		t.Errorf("successor content was inlined: %+v", fetched)
	}
	tr, _ := out["truncation"].(map[string]any)
	req, _ := tr["required_retrieval"].([]string)
	for _, r := range req {
		if strings.Contains(r, replacement.ID) {
			t.Errorf("required read %q names the unverified successor", r)
		}
	}
}

func TestRequiredCommandDedupeAndCap(t *testing.T) {
	msgs := []string{
		"get_task abc", "get_task abc for the full task payload",
		"get_doc cp1 include_content=true", "get_doc cp1 include_content=true for the full checkpoint",
		"list_changes since ws:h:1:0", "list_changes since ws:h:1:0 to replay every event",
	}
	for i := 0; i < 6; i++ {
		msgs = append(msgs, fmt.Sprintf("get_doc plan%d include_content=true", i))
	}
	seen := map[string]bool{}
	var kept []string
	dropped := 0
	for _, m := range msgs {
		var d bool
		kept, d = appendRequiredCommand(kept, seen, m, 8)
		if d {
			dropped++
		}
	}
	if len(kept) != 8 || dropped != 1 {
		t.Fatalf("kept %d dropped %d, want 8 kept and 1 dropped", len(kept), dropped)
	}
	keys := map[string]bool{}
	for _, k := range kept {
		if strings.HasSuffix(k, resumeTruncationSuffix) {
			t.Errorf("kept command is truncated: %q", k)
		}
		key := requiredCommandKey(k)
		if keys[key] {
			t.Errorf("duplicate resource key %q in %v", key, kept)
		}
		keys[key] = true
	}
	if requiredCommandKey("get_task abc") != requiredCommandKey("get_task abc for the full task payload") {
		t.Errorf("bare and explanatory task reads do not dedupe")
	}
	if requiredCommandKey("get_doc x") != requiredCommandKey("get_raw x") {
		t.Errorf("get_doc and get_raw for the same document do not dedupe")
	}
}
