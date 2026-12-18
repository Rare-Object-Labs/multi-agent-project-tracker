package main

// DB-backed dashboard tests: they exercise the real REST handlers against the
// throwaway Postgres from scripts/test.sh. Without TEST_DATABASE_URL they skip
// through testStore, like the rest of the store tests.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func dashboardTestServer(t *testing.T, s *Store) *httptest.Server {
	t.Helper()
	srv := &Server{store: s, cfg: Config{DefaultWorkspace: "default", TaskClaimTTL: time.Hour, CheckpointStaleAfter: 30 * time.Minute}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /dashboard/overview", srv.auth(srv.dashboardOverview))
	mux.HandleFunc("GET /dashboard/projects", srv.auth(srv.dashboardProjects))
	mux.HandleFunc("GET /dashboard/projects/{project}", srv.auth(srv.dashboardProject))
	mux.HandleFunc("GET /dashboard/tasks", srv.auth(srv.dashboardTasks))
	mux.HandleFunc("GET /dashboard/tasks/{id}", srv.auth(srv.dashboardTask))
	mux.HandleFunc("GET /dashboard/agents", srv.auth(srv.dashboardAgents))
	mux.HandleFunc("GET /dashboard/agents/{rest...}", srv.auth(srv.dashboardAgent))
	mux.HandleFunc("GET /dashboard/documents", srv.auth(srv.dashboardDocuments))
	mux.HandleFunc("GET /dashboard/checkpoints", srv.auth(srv.dashboardCheckpoints))
	return httptest.NewServer(mux)
}

func getDashJSON(t *testing.T, url string, into any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("X-Actor", "dashboard-tester")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func getDashStatus(t *testing.T, url string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("X-Actor", "dashboard-tester")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func createCheckpointDoc(t *testing.T, s *Store, slug string, meta map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(meta)
	ctx, release, err := s.Scoped(context.Background(), "default")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	defer release()
	_, err = s.CreateDocument(ctx, slug, slug, checkpointKind,
		[]string{checkpointTag, "project:" + asString(meta["project"]), "task:" + asString(meta["task_id"])},
		raw, []byte("# checkpoint\n"), "text/markdown", "agent-a")
	if err != nil {
		t.Fatalf("create checkpoint %s: %v", slug, err)
	}
}

func TestDashboardHandlersDeriveFromEvidence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Build dashboard", json.RawMessage(`{
		"project":"example-project","plan":"example-project/dashboard-plan.md",
		"repo":"example-org/example-repo","branch":"feat/example","commit":"abc1234",
		"depends_on":["dep-1"]
	}`), "planner")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if task, err = s.ClaimNextTask(ctx, "agent-a", time.Hour); err != nil || task == nil {
		t.Fatalf("claim task: %v %+v", err, task)
	}
	now := time.Now().UTC()
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID, map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1,
		"task_id": task.ID, "project": "example-project", "actor": "agent-a", "session": "ses_1",
		"status": "running", "checkpoint_seq": 1, "checkpoint_at": now.Format(time.RFC3339),
		"branch": "feat/example", "next_action": "write tests",
		"evidence": []any{map[string]any{"kind": "commit", "ref": "abc1234", "summary": "backend"}},
	})

	ts := dashboardTestServer(t, s)
	defer ts.Close()

	var list struct {
		Tasks []TaskView `json:"tasks"`
		Total int        `json:"total"`
	}
	getDashJSON(t, ts.URL+"/dashboard/tasks", &list)
	if list.Total != 1 || list.Tasks[0].Status != statusRunning || list.Tasks[0].Project != "example-project" {
		t.Fatalf("tasks = %+v total=%d", list.Tasks, list.Total)
	}

	var detail struct {
		Task        TaskView             `json:"task"`
		Checkpoints []Checkpoint         `json:"checkpoints"`
		Revisions   []CheckpointRevision `json:"checkpoint_revisions"`
	}
	getDashJSON(t, ts.URL+"/dashboard/tasks/"+task.ID, &detail)
	if detail.Task.Status != statusRunning || len(detail.Checkpoints) != 1 || detail.Checkpoints[0].Actor != "agent-a" {
		t.Fatalf("detail = %+v checkpoints=%+v", detail.Task, detail.Checkpoints)
	}
	if len(detail.Revisions) == 0 || detail.Revisions[0].Version == 0 {
		t.Fatalf("checkpoint revisions = %+v", detail.Revisions)
	}

	var projects struct {
		Projects []ProjectSummary `json:"projects"`
	}
	getDashJSON(t, ts.URL+"/dashboard/projects", &projects)
	if len(projects.Projects) != 1 || projects.Projects[0].Name != "example-project" || projects.Projects[0].TaskCount != 1 {
		t.Fatalf("projects = %+v", projects.Projects)
	}

	var project struct {
		Project      ProjectSummary   `json:"project"`
		Dependencies []DependencyEdge `json:"dependencies"`
	}
	getDashJSON(t, ts.URL+"/dashboard/projects/example-project", &project)
	if len(project.Dependencies) != 1 || project.Dependencies[0].DependsOn != "dep-1" || project.Dependencies[0].Resolved {
		t.Fatalf("project detail = %+v", project)
	}

	var agents struct {
		Agents []AgentSummary `json:"agents"`
	}
	getDashJSON(t, ts.URL+"/dashboard/agents", &agents)
	if len(agents.Agents) == 0 || agents.Agents[0].Name != "agent-a" || agents.Agents[0].Status != statusRunning {
		t.Fatalf("agents = %+v", agents.Agents)
	}

	var overview struct {
		Counts map[string]int `json:"counts"`
	}
	getDashJSON(t, ts.URL+"/dashboard/overview", &overview)
	if overview.Counts[statusRunning] != 1 {
		t.Fatalf("overview counts = %+v", overview.Counts)
	}
	// ?workspace= is the documented fallback selector and must not be rejected.
	getDashJSON(t, ts.URL+"/dashboard/overview?workspace=default", &overview)

	var docs struct {
		Documents []map[string]any `json:"documents"`
	}
	getDashJSON(t, ts.URL+"/dashboard/documents", &docs)
	if len(docs.Documents) != 1 {
		t.Fatalf("documents = %+v", docs.Documents)
	}
	var cps struct {
		Checkpoints []Checkpoint `json:"checkpoints"`
	}
	getDashJSON(t, ts.URL+"/dashboard/checkpoints?project=example-project", &cps)
	if len(cps.Checkpoints) != 1 {
		t.Fatalf("checkpoints = %+v", cps.Checkpoints)
	}
	var agent struct {
		Agent AgentSummary `json:"agent"`
	}
	getDashJSON(t, ts.URL+"/dashboard/agents/agent-a", &agent)
	if agent.Agent.Name != "agent-a" || agent.Agent.Status != statusRunning {
		t.Fatalf("agent = %+v", agent.Agent)
	}
	if code := getDashStatus(t, ts.URL+"/dashboard/projects/nope"); code != http.StatusNotFound {
		t.Fatalf("missing project status = %d", code)
	}
	if code := getDashStatus(t, ts.URL+"/dashboard/agents/nope"); code != http.StatusNotFound {
		t.Fatalf("missing agent status = %d", code)
	}

	// A legacy "review" blocker is a manual handoff, not a failure.
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID+"-blocked", map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1,
		"task_id": task.ID, "project": "example-project", "actor": "agent-a",
		"status": "blocked", "checkpoint_seq": 2, "checkpoint_at": now.Add(time.Minute).Format(time.RFC3339),
		"blocker": map[string]any{"code": "review", "summary": "waiting for review"},
	})
	getDashJSON(t, ts.URL+"/dashboard/tasks/"+task.ID, &detail)
	if detail.Task.Status != statusAwaitingReview || detail.Task.Blocker == nil || detail.Task.NextActor != "reviewer" {
		t.Fatalf("after review handoff: %+v", detail.Task)
	}

	// A genuine blocker must still derive as blocked.
	createCheckpointDoc(t, s, "checkpoints/example-project/"+task.ID+"-dependency", map[string]any{
		"schema": checkpointSchemaV1, "schema_version": 1,
		"task_id": task.ID, "project": "example-project", "actor": "agent-a",
		"status": "blocked", "checkpoint_seq": 3, "checkpoint_at": now.Add(2 * time.Minute).Format(time.RFC3339),
		"blocker": map[string]any{"code": "dependency", "summary": "waiting on upstream"},
	})
	getDashJSON(t, ts.URL+"/dashboard/tasks/"+task.ID, &detail)
	if detail.Task.Status != statusBlocked {
		t.Fatalf("after genuine blocker: %+v", detail.Task)
	}

	// Every overview status card must drill down to exactly its count.
	getDashJSON(t, ts.URL+"/dashboard/overview", &overview)
	for st, want := range overview.Counts {
		if want == 0 {
			continue
		}
		var filtered struct {
			Tasks []TaskView `json:"tasks"`
			Total int        `json:"total"`
		}
		getDashJSON(t, ts.URL+"/dashboard/tasks?status="+st, &filtered)
		if filtered.Total != want {
			t.Fatalf("status %q: overview count %d != tasks filter total %d", st, want, filtered.Total)
		}
	}
}

func TestDashboardStaleAndUnknownAreDistinct(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	// claimed, no checkpoint -> unknown
	_, _ = s.CreateTask(ctx, "No evidence", json.RawMessage(`{"project":"p"}`), "planner")
	if _, err := s.ClaimNextTask(ctx, "agent-b", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	ts := dashboardTestServer(t, s)
	defer ts.Close()

	var list struct {
		Tasks []TaskView `json:"tasks"`
	}
	getDashJSON(t, ts.URL+"/dashboard/tasks", &list)
	if len(list.Tasks) != 1 || list.Tasks[0].Status != statusUnknown {
		t.Fatalf("fresh claim without checkpoint = %+v", list.Tasks)
	}

	// Expire the claim in the database: same lack of evidence, now stale.
	if _, err := s.db.Exec(ctx, `update tasks set claimed_at = now() - interval '2 hours',
		updated_at = now() - interval '2 hours'`); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	getDashJSON(t, ts.URL+"/dashboard/tasks", &list)
	if len(list.Tasks) != 1 || list.Tasks[0].Status != statusStale {
		t.Fatalf("expired claim = %+v", list.Tasks)
	}
}

func createDocumentInWorkspace(t *testing.T, s *Store, workspace, slug, kind string, tags []string, meta map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(meta)
	ctx, release, err := s.Scoped(context.Background(), workspace)
	if err != nil {
		t.Fatalf("scope %s: %v", workspace, err)
	}
	defer release()
	if _, err := s.CreateDocument(ctx, slug, slug, kind, tags, raw, []byte("# doc\n"), "text/markdown", "agent-a"); err != nil {
		t.Fatalf("create %s in %s: %v", slug, workspace, err)
	}
}

func TestDashboardClosedProjectIsWorkspaceScoped(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.CreateWorkspace(ctx, "alpha", "test workspace", "tester"); err != nil && !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("create workspace: %v", err)
	}
	if _, err := s.CreateTask(ctx, "shared task", json.RawMessage(`{"project":"shared"}`), "planner"); err != nil {
		t.Fatalf("create task: %v", err)
	}
	// A closed folio in another workspace must not close this project here.
	createDocumentInWorkspace(t, s, "alpha", "shared-alpha", "folio", []string{"status:closed", "project:shared"}, map[string]any{"status": "closed"})

	ts := dashboardTestServer(t, s)
	defer ts.Close()
	var projects struct {
		Projects []ProjectSummary `json:"projects"`
	}
	getDashJSON(t, ts.URL+"/dashboard/projects", &projects)
	if p := findProject(projects.Projects, "shared"); p == nil || p.Closed {
		t.Fatalf("alpha folio leaked into default workspace: %+v", p)
	}

	createDocumentInWorkspace(t, s, "default", "shared", "folio", []string{"status:closed"}, map[string]any{"status": "closed"})
	getDashJSON(t, ts.URL+"/dashboard/projects", &projects)
	if p := findProject(projects.Projects, "shared"); p == nil || !p.Closed || p.Status != "closed" {
		t.Fatalf("default closed folio not recognised: %+v", p)
	}
}
