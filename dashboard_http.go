package main

// HTTP surface for the dashboard. Every route is a read: it uses the same
// auth/workspace middleware as the rest of the API and never mutates state.

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
)

func (s *Server) dashboardOverview(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace", "attention_limit", "recent_limit") {
		return
	}
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	projects := buildProjects(snap)
	agents := buildAgents(snap)
	counts := statusCounts(snap.Tasks)
	attentionLimit := queryInt(r, "attention_limit", 10, 1, 100)
	recentLimit := queryInt(r, "recent_limit", 15, 1, 100)
	needsUserAction := filterTaskViews(snap.Tasks, attentionLimit, func(t *TaskView) bool { return t.Status == statusAwaitingApproval })
	reviewQueue := filterTaskViews(snap.Tasks, attentionLimit, func(t *TaskView) bool { return t.Status == statusAwaitingReview })
	agentQueue := filterTaskViews(snap.Tasks, attentionLimit, func(t *TaskView) bool {
		switch t.Status {
		case statusRunning, statusQueued, statusBlocked, statusInterrupted, statusStale, statusUnknown:
			return true
		}
		return false
	})

	overview := map[string]any{
		"schema":                         dashboardSchema,
		"generated_at":                   snap.Now,
		"workspace":                      requestWorkspace(r.Context()).name,
		"claim_ttl_seconds":              int(snap.ClaimTTL.Seconds()),
		"checkpoint_stale_after_seconds": int(snap.StaleAfter.Seconds()),
		"task_total":                     len(snap.Tasks),
		"project_count":                  len(projects),
		"agent_count":                    len(agents),
		"checkpoint_count":               len(snap.Checkpoints),
		"counts":                         counts,
		"blocker_count":                  counts[statusBlocked],
		"interrupted_count":              counts[statusInterrupted],
		"stale_count":                    counts[statusStale],
		"unknown_count":                  counts[statusUnknown],
		"projects":                       projects,
		"agents":                         agents,
		"attention":                      attentionTasks(snap.Tasks, attentionLimit),
		"needs_user_action":              needsUserAction,
		"review_queue":                   reviewQueue,
		"agent_action_queue":             agentQueue,
		"recent_changes":                 limitEvents(snap.Events, recentLimit),
	}
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) dashboardProjects(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace") {
		return
	}
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	projects := buildProjects(snap)
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"projects": projects, "count": len(projects),
	})
}

func (s *Server) dashboardProject(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace") {
		return
	}
	name := strings.TrimSpace(r.PathValue("project"))
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	projects := buildProjects(snap)
	var project *ProjectSummary
	for i := range projects {
		if projects[i].Name == name || strings.EqualFold(projects[i].Name, name) {
			project = &projects[i]
			name = projects[i].Name
			break
		}
	}
	if project == nil {
		writeError(w, http.StatusNotFound, "not_found", "project not found: "+name, nil)
		return
	}

	var tasks []*TaskView
	for _, t := range snap.Tasks {
		if t.Project == name {
			tasks = append(tasks, t)
		}
	}
	var checkpoints []*Checkpoint
	for _, cp := range snap.Checkpoints {
		if checkpointProject(cp, snap.TaskByID) == name {
			checkpoints = append(checkpoints, cp)
		}
	}
	sort.Slice(checkpoints, func(i, j int) bool {
		if !checkpoints[i].At.Equal(checkpoints[j].At) {
			return checkpoints[i].At.After(checkpoints[j].At)
		}
		return checkpoints[i].Seq > checkpoints[j].Seq
	})

	edges := buildDependencyEdges(tasks, snap.TaskByID)
	agentNames := uniqueStrings(project.Agents)
	for _, t := range tasks {
		agentNames = uniqueStrings(agentNames, []string{t.Actor}, []string{t.ClaimedBy})
	}
	agents := make([]AgentSummary, 0)
	for _, a := range buildAgents(snap) {
		for _, n := range agentNames {
			if a.Name == n {
				agents = append(agents, a)
				break
			}
		}
	}
	docs := checkpointDocumentsFor(snap, checkpoints)

	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"project": project, "tasks": tasks, "milestones": project.Milestones,
		"dependencies": edges, "agents": agents, "checkpoints": checkpoints,
		"documents": docs, "count": len(tasks),
	})
}

func (s *Server) dashboardTasks(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace", "status", "project", "actor", "q", "limit", "offset") {
		return
	}
	statuses, ok := parseStatusFilter(r)
	if !ok {
		badRequest(w, "invalid status filter; known statuses: blocked, awaiting_approval, awaiting_review, interrupted, stale, unknown, running, queued, failed, superseded, deferred, cancelled, done")
		return
	}
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	var filtered []*TaskView
	for _, t := range snap.Tasks {
		if len(statuses) > 0 && !statuses[t.Status] {
			continue
		}
		if project != "" && !strings.EqualFold(project, t.Project) {
			continue
		}
		if actor != "" && !strings.EqualFold(actor, t.Actor) && !strings.EqualFold(actor, t.ClaimedBy) {
			continue
		}
		if q != "" && !taskMatches(t, q) {
			continue
		}
		filtered = append(filtered, t)
	}
	limit, offset := pageParams(r)
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := filtered[offset:end]
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"tasks": page, "count": len(page), "total": total,
		"limit": limit, "offset": offset,
		"status_counts":                  statusCounts(snap.Tasks),
		"claim_ttl_seconds":              int(snap.ClaimTTL.Seconds()),
		"checkpoint_stale_after_seconds": int(snap.StaleAfter.Seconds()),
	})
}

func (s *Server) dashboardTask(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	task := snap.TaskByID[id]
	if task == nil {
		// Accept a unique prefix so short ids from a dashboard link still work.
		var matches []*TaskView
		for tid, t := range snap.TaskByID {
			if strings.HasPrefix(tid, id) {
				matches = append(matches, t)
			}
		}
		if len(matches) == 1 {
			task = matches[0]
		}
	}
	if task == nil {
		writeError(w, http.StatusNotFound, "not_found", "task not found: "+id, nil)
		return
	}
	history := append([]*Checkpoint(nil), snap.CPByTask[task.ID]...)
	sort.Slice(history, func(i, j int) bool {
		if !history[i].At.Equal(history[j].At) {
			return history[i].At.After(history[j].At)
		}
		return history[i].Seq > history[j].Seq
	})
	var revisions []CheckpointRevision
	seenDocs := map[string]bool{}
	for _, cp := range history {
		if cp.DocID == "" || seenDocs[cp.DocID] {
			continue
		}
		seenDocs[cp.DocID] = true
		revs, rerr := s.store.DocRevisions(r.Context(), cp.DocID)
		if rerr != nil {
			continue
		}
		for _, rev := range revs {
			revisions = append(revisions, CheckpointRevision{
				DocID: cp.DocID, DocSlug: cp.DocSlug, Version: rev.Version,
				Author: rev.Author, At: rev.CreatedAt, SizeBytes: rev.SizeBytes,
			})
		}
	}
	sort.Slice(revisions, func(i, j int) bool {
		if !revisions[i].At.Equal(revisions[j].At) {
			return revisions[i].At.After(revisions[j].At)
		}
		return revisions[i].Version > revisions[j].Version
	})
	events, err := s.store.taskEvents(r.Context(), task.ID, 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	dashEvents := make([]DashboardEvent, 0, len(events))
	for _, e := range events {
		dashEvents = append(dashEvents, DashboardEvent{Event: e, Summary: eventSummary(e)})
	}
	var activity []ActivityItem
	for _, name := range uniqueStrings([]string{task.Actor}, []string{task.ClaimedBy}) {
		items, aerr := s.store.ActorActivity(r.Context(), name, 50)
		if aerr != nil {
			continue
		}
		activity = append(activity, items...)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"task": task, "checkpoints": history, "checkpoint_revisions": revisions,
		"events": dashEvents, "actor_activity": activity,
		"documents": checkpointDocumentsFor(snap, history),
	})
}

func (s *Server) dashboardAgents(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace", "status", "q") {
		return
	}
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && !taskStatuses[status] && status != statusIdle {
		badRequest(w, "invalid agent status; known statuses: blocked, awaiting_approval, awaiting_review, interrupted, stale, unknown, running, queued, failed, deferred, cancelled, done, idle")
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	var agents []AgentSummary
	for _, a := range buildAgents(snap) {
		if status != "" && a.Status != status {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(a.Name), q) {
			continue
		}
		agents = append(agents, a)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"agents": agents, "count": len(agents),
	})
}

func (s *Server) dashboardAgent(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace") {
		return
	}
	name := strings.TrimSpace(r.PathValue("rest"))
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	var agent *AgentSummary
	for _, a := range buildAgents(snap) {
		if a.Name == name || strings.EqualFold(a.Name, name) {
			agent = &a
			name = a.Name
			break
		}
	}
	if agent == nil {
		writeError(w, http.StatusNotFound, "not_found", "agent not found: "+name, nil)
		return
	}
	var tasks []*TaskView
	for _, t := range snap.Tasks {
		if t.Actor == name || t.ClaimedBy == name {
			tasks = append(tasks, t)
		}
	}
	var checkpoints []*Checkpoint
	for _, cp := range snap.Checkpoints {
		if cp.Actor == name {
			checkpoints = append(checkpoints, cp)
		}
	}
	sort.Slice(checkpoints, func(i, j int) bool {
		if !checkpoints[i].At.Equal(checkpoints[j].At) {
			return checkpoints[i].At.After(checkpoints[j].At)
		}
		return checkpoints[i].Seq > checkpoints[j].Seq
	})
	activity, aerr := s.store.ActorActivity(r.Context(), name, 100)
	if aerr != nil {
		activity = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"agent": agent, "tasks": tasks, "checkpoints": checkpoints,
		"actor_activity": activity,
	})
}

func (s *Server) dashboardDocuments(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace", "kind", "project", "task_id", "status", "q", "limit", "offset") {
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	rawQ := strings.TrimSpace(r.URL.Query().Get("q"))
	q := strings.ToLower(rawQ)
	limit, offset := pageParams(r)

	// A non-checkpoint kind is just the normal document index, optionally
	// narrowed by the project:<name> tag convention.
	if kind != "" && kind != checkpointKind {
		if status != "" || taskID != "" {
			badRequest(w, "status and task_id filters only apply to checkpoint documents")
			return
		}
		tag := ""
		if project != "" {
			tag = "project:" + project
		}
		docs, total, err := s.store.ListDocuments(r.Context(), rawQ, kind, tag, "web", "exclude", limit, offset)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"schema": dashboardSchema, "kind": kind, "project": project,
			"documents": summaryView(docs), "count": len(docs), "total": total,
			"limit": limit, "offset": offset,
		})
		return
	}

	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	var filtered []*Checkpoint
	for _, cp := range snap.Checkpoints {
		if project != "" && !strings.EqualFold(project, checkpointProject(cp, snap.TaskByID)) {
			continue
		}
		if taskID != "" && !strings.HasPrefix(cp.TaskID, taskID) {
			continue
		}
		if status != "" && cp.Status != status {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(strings.Join([]string{
			cp.TaskID, cp.Project, cp.DocSlug, cp.Notes, cp.NextAction,
			cp.Actor, cp.Session, cp.Branch, cp.Repo, cp.Commit,
		}, " ")), q) {
			continue
		}
		filtered = append(filtered, cp)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if !filtered[i].At.Equal(filtered[j].At) {
			return filtered[i].At.After(filtered[j].At)
		}
		return filtered[i].Seq > filtered[j].Seq
	})
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	docsByID := map[string]Document{}
	for _, d := range snap.Docs {
		docsByID[d.ID] = d
	}
	items := make([]map[string]any, 0, end-offset)
	for _, cp := range filtered[offset:end] {
		item := map[string]any{"checkpoint": cp}
		if d, ok := docsByID[cp.DocID]; ok {
			item["document"] = summaryView([]Document{d})[0]
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "kind": checkpointKind,
		"documents": items, "count": len(items), "total": total,
		"limit": limit, "offset": offset,
	})
}

func (s *Server) dashboardCheckpoints(w http.ResponseWriter, r *http.Request) {
	if rejectUnknownQueryParams(w, r, "workspace", "task_id", "project", "actor", "status", "limit", "offset") {
		return
	}
	snap, err := s.buildDashboard(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var filtered []*Checkpoint
	for _, cp := range snap.Checkpoints {
		if taskID != "" && !strings.HasPrefix(cp.TaskID, taskID) {
			continue
		}
		if project != "" && !strings.EqualFold(project, checkpointProject(cp, snap.TaskByID)) {
			continue
		}
		if actor != "" && !strings.EqualFold(actor, cp.Actor) {
			continue
		}
		if status != "" && cp.Status != status {
			continue
		}
		filtered = append(filtered, cp)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if !filtered[i].At.Equal(filtered[j].At) {
			return filtered[i].At.After(filtered[j].At)
		}
		if filtered[i].TaskID != filtered[j].TaskID {
			return filtered[i].TaskID < filtered[j].TaskID
		}
		return filtered[i].Seq > filtered[j].Seq
	})
	limit, offset := pageParams(r)
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": dashboardSchema, "generated_at": snap.Now,
		"checkpoints": filtered[offset:end], "count": end - offset, "total": total,
		"limit": limit, "offset": offset,
	})
}

// --- helpers ----------------------------------------------------------------

func queryInt(r *http.Request, name string, def, min, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func parseStatusFilter(r *http.Request) (map[string]bool, bool) {
	out := map[string]bool{}
	for _, raw := range r.URL.Query()["status"] {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if !taskStatuses[part] {
				return nil, false
			}
			out[part] = true
		}
	}
	return out, true
}

func taskMatches(t *TaskView, q string) bool {
	fields := []string{
		t.ID, t.Title, t.Project, t.Actor, t.ClaimedBy, t.Session,
		t.Plan, t.Repo, t.Branch, t.PR, t.Commit, t.Milestone,
		t.Status, t.StatusReason, t.NativeStatus, t.NextAction,
	}
	if t.Blocker != nil {
		fields = append(fields, t.Blocker.Summary, t.Blocker.Code, t.Blocker.Ref)
	}
	for _, e := range t.Evidence {
		fields = append(fields, e.Kind, e.Ref, e.Summary)
	}
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return false
}

func buildDependencyEdges(tasks []*TaskView, byID map[string]*TaskView) []DependencyEdge {
	var out []DependencyEdge
	for _, t := range tasks {
		for _, dep := range t.DependsOn {
			edge := DependencyEdge{TaskID: t.ID, TaskTitle: t.Title, TaskStatus: t.Status, DependsOn: dep}
			if d := byID[dep]; d != nil {
				edge.DependsOnTitle = d.Title
				edge.DependsOnStatus = d.Status
				// A superseded prerequisite is resolved: its replacement was
				// verified done before the status was assigned.
				edge.Resolved = d.Status == statusDone || d.Status == statusSuperseded
			} else {
				edge.DependsOnStatus = "missing"
			}
			out = append(out, edge)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskID != out[j].TaskID {
			return out[i].TaskID < out[j].TaskID
		}
		return out[i].DependsOn < out[j].DependsOn
	})
	return out
}

func checkpointDocumentsFor(snap *dashboardSnapshot, cps []*Checkpoint) []map[string]any {
	docsByID := map[string]Document{}
	for _, d := range snap.Docs {
		docsByID[d.ID] = d
	}
	out := make([]map[string]any, 0, len(cps))
	seen := map[string]bool{}
	for _, cp := range cps {
		if cp.DocID == "" || seen[cp.DocID] {
			continue
		}
		seen[cp.DocID] = true
		item := map[string]any{"checkpoint": cp}
		if d, ok := docsByID[cp.DocID]; ok {
			item["document"] = summaryView([]Document{d})[0]
		}
		out = append(out, item)
	}
	return out
}

func limitEvents(events []DashboardEvent, n int) []DashboardEvent {
	if n <= 0 || len(events) <= n {
		return events
	}
	return events[:n]
}
