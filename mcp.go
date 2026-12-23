package main

// Native MCP endpoint (Streamable HTTP transport): POST /mcp accepts JSON-RPC
// and exposes the store as MCP tools, so any agent connects with just
//
//	claude mcp add --transport http tracker http://<host>:8770/mcp \
//	  --header "X-Actor: <name>" [--header "Authorization: Bearer <token>"]
//
// — no local client script. Tools-only and stateless: no session ids, no
// server-push stream (GET /mcp is 405), every response is application/json.
// Tools call the store directly rather than round-tripping through REST.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func rpcError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": msg}})
}

func (s *Server) mcpHandler(w http.ResponseWriter, r *http.Request) {
	var req rpcRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		rpcError(w, nil, -32700, "parse error: "+err.Error())
		return
	}
	// Notifications (no id) need no response body.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		// Tools-only servers work identically across protocol revisions, so
		// echo the client's version rather than forcing a downgrade dance.
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		rpcResult(w, req.ID, map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "tracker", "version": appVersion()},
		})
	case "ping":
		rpcResult(w, req.ID, map[string]any{})
	case "tools/list":
		rpcResult(w, req.ID, map[string]any{"tools": mcpToolDescriptors()})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			rpcError(w, req.ID, -32602, "invalid params: "+err.Error())
			return
		}
		// Every MCP call is POST /mcp; resource.name is how Datadog tells the
		// tools apart, so each one gets its own latency and error rate.
		annotateSpan(r.Context(), attribute.String("mcp.tool", p.Name),
			attribute.String("resource.name", "POST /mcp "+p.Name))
		tool, ok := mcpTools[p.Name]
		if !ok {
			rpcError(w, req.ID, -32602, "unknown tool: "+p.Name)
			return
		}
		actor := strings.TrimSpace(r.Header.Get("X-Actor"))
		if tool.mutating && actor == "" {
			rpcResult(w, req.ID, toolError(`X-Actor header required for writes — add --header "X-Actor: <your-agent-name>" to your MCP config`))
			return
		}

		// An optional per-call workspace lets one session work across workspaces
		// without re-registering the server. Never honoured against a confined
		// token: the argument is caller-supplied, so honouring it there would
		// hand back the boundary the token exists to enforce. Registry tools are
		// not workspace-scoped, so an override there is meaningless — ignore it
		// even if a client passes one the schema never advertised.
		ctx := r.Context()
		registryTool := p.Name == "list_workspaces" || p.Name == "create_workspace"
		if ws, _ := p.Arguments["workspace"].(string); !registryTool && ws != "" && ws != requestWorkspace(ctx).name {
			scoped, release, err := s.scopeOverride(ctx, ws)
			if err != nil {
				rpcResult(w, req.ID, toolError(err.Error()))
				return
			}
			defer release()
			ctx = scoped
		}

		out, err := tool.fn(ctx, s, actor, p.Arguments)
		if err != nil {
			rpcResult(w, req.ID, toolError(err.Error()))
			return
		}
		b, err := json.Marshal(out)
		if err != nil {
			rpcResult(w, req.ID, toolError("marshal result: "+err.Error()))
			return
		}
		rpcResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}})
	default:
		rpcError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

// scopeOverride re-pins the request to another workspace for a single tool
// call, refusing the cases where honouring it would be unsafe or misleading.
func (s *Server) scopeOverride(ctx context.Context, ws string) (context.Context, func(), error) {
	cur := requestWorkspace(ctx)
	switch {
	case cur.confined:
		return nil, nil, fmt.Errorf("this connection's token is confined to workspace %q and cannot target %q", cur.name, ws)
	case !validWorkspace(ws):
		return nil, nil, fmt.Errorf("workspace %q is invalid: %w", ws, ErrBadWorkspace)
	}
	// Release the request's connection first: holding it while waiting for a
	// second deadlocks the pool once enough overrides are in flight.
	releaseAuthConn(ctx)
	scoped, release, err := s.store.Scoped(ctx, ws)
	if err != nil {
		return nil, nil, fmt.Errorf("workspace %q: %w", ws, err)
	}
	scoped = context.WithValue(scoped, reqWSKey{}, reqWS{name: ws, confined: cur.confined})
	return scoped, release, nil
}

func toolError(msg string) map[string]any {
	return map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": msg}}}
}

// --- tool arguments (loosely-typed JSON) ---

type targs map[string]any

func (a targs) str(k string) string {
	v, _ := a[k].(string)
	return v
}

// Check the JSON types before decoding. An omitted field leaves the document
// unseeded, while an explicitly empty string represents zero bytes.
func (a targs) contentBytes() ([]byte, error) {
	var plain, encoded *string
	for _, field := range []string{"content", "content_base64"} {
		value, present := a[field]
		if !present {
			continue
		}
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", field)
		}
		if field == "content" {
			plain = &s
		} else {
			encoded = &s
		}
	}
	return contentArgs(plain, encoded)
}

func (a targs) num(k string, def int) int {
	if v, ok := a[k].(float64); ok {
		return int(v)
	}
	return def
}

func (a targs) boolean(k string) bool {
	v, _ := a[k].(bool)
	return v
}

func (a targs) strs(k string) []string {
	raw, ok := a[k].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// raw returns the value marshalled back to JSON (for jsonb metadata/payload),
// or nil when absent.
func (a targs) raw(k string) json.RawMessage {
	v, ok := a[k]
	if !ok || v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// --- tool table ---

type mcpTool struct {
	desc        string
	schema      map[string]any
	mutating    bool
	annotations map[string]any
	fn          func(ctx context.Context, s *Server, actor string, a targs) (any, error)
}

func obj(required []string, props map[string]any) map[string]any {
	// A nil map marshals to JSON null, and a null "properties" makes strict MCP
	// clients reject the whole tools/list. Argument-less tools must still
	// advertise an empty object.
	if props == nil {
		props = map[string]any{}
	}
	sch := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		sch["required"] = required
	}
	return sch
}

var pStr = map[string]any{"type": "string"}
var pInt = map[string]any{"type": "integer"}
var pBool = map[string]any{"type": "boolean"}
var pObj = map[string]any{"type": "object"}
var pStrs = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
var pView = map[string]any{"type": "string", "enum": []string{"summary", "table", "full"}}

// mcpToolOrder keeps tools/list stable; mcpTools holds the implementations.
var mcpToolOrder = []string{
	"list_docs", "get_doc", "get_raw", "create_doc", "update_doc", "lock_status",
	"retag_doc", "soft_delete_doc", "restore_doc", "hard_delete_doc", "list_tags",
	"list_folios", "create_folio", "get_folio", "get_folio_file", "add_folio_file",
	"list_tasks", "get_task", "resume_task", "enqueue_task", "claim_task", "complete_task",
	"list_actors", "actor_activity",
	"list_workspaces", "create_workspace",
	"list_changes",
}

var pWorkspace = map[string]any{"type": "string",
	"description": "Work in this workspace instead of the one this connection is pinned to, for this call only. Rejected when the connection's token is confined to a workspace."}

// withWorkspaceArg returns schema with the optional per-call workspace override
// added. Applied centrally at descriptor time rather than written into each
// tool's schema, so a tool added later cannot forget it.
func withWorkspaceArg(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	merged := make(map[string]any, len(props)+1)
	for k, v := range props {
		merged[k] = v
	}
	merged["workspace"] = pWorkspace

	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	out["properties"] = merged
	return out
}

func mcpToolDescriptors() []map[string]any {
	out := make([]map[string]any, 0, len(mcpToolOrder))
	for _, name := range mcpToolOrder {
		t := mcpTools[name]
		schema := t.schema
		// list_workspaces reads and create_workspace writes the registry, which
		// is not workspace-scoped, so an override there would be meaningless.
		if name != "list_workspaces" && name != "create_workspace" {
			schema = withWorkspaceArg(schema)
		}
		desc := map[string]any{"name": name, "description": t.desc, "inputSchema": schema}
		if t.annotations != nil {
			desc["annotations"] = t.annotations
		}
		out = append(out, desc)
	}
	return out
}

// docList renders a doc list in the requested view with count/total attached.
func docList(view, key string, docs []Document, total, limit, offset int) map[string]any {
	var resp map[string]any
	switch view {
	case "full":
		resp = map[string]any{key: docs}
	case "summary":
		resp = map[string]any{key: summaryView(docs)}
	default: // table: the token-cheapest projection, right default for agents
		resp = tableView(docs)
	}
	resp["count"], resp["total"], resp["limit"], resp["offset"] = len(docs), total, docPageLimit(limit), offset
	return resp
}

// --- compact resume context -------------------------------------------------

// resumeTruncation records every field shortened for a resume response, so a
// caller can tell absent data from elided data.
type resumeTruncation struct {
	limit    int
	maxBytes int
	fields   []map[string]any
	dropped  map[string]int
	required []string
	// requiredDropped counts distinct required reads omitted by the command
	// cap, so an incomplete list is reported rather than implied complete.
	requiredDropped int
	overall         bool
	doNotAct        bool
	incomplete      bool
}

const resumeTruncationSuffix = "... [truncated]"

func (r *resumeTruncation) text(field, value string) string {
	if value == "" || r.limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= r.limit {
		return value
	}
	// The marker counts against max_chars, or the "bounded" field overflows it.
	keep := r.limit - len([]rune(resumeTruncationSuffix))
	if keep <= 0 {
		return string([]rune(resumeTruncationSuffix)[:r.limit])
	}
	r.fields = append(r.fields, map[string]any{
		"field": field, "original_chars": len(runes), "kept_chars": keep,
	})
	return string(runes[:keep]) + resumeTruncationSuffix
}

func (r *resumeTruncation) reported(field string) bool {
	for _, f := range r.fields {
		if f["field"] == field {
			return true
		}
	}
	return false
}

func (r *resumeTruncation) drop(label string, n int) {
	if n <= 0 {
		return
	}
	if r.dropped == nil {
		r.dropped = map[string]int{}
	}
	r.dropped[label] += n
}

func (r *resumeTruncation) size(field string, keptRunes, originalBytes int) {
	r.fields = append(r.fields, map[string]any{
		"field": field, "kept_chars": keptRunes, "original_chars": originalBytes, "original_unit": "bytes",
	})
}

func (r *resumeTruncation) report() map[string]any {
	dropped := r.dropped
	if dropped == nil {
		dropped = map[string]int{}
	}
	required := r.required
	if required == nil {
		required = []string{}
	}
	fields := make([]string, 0, len(r.fields))
	for _, f := range r.fields {
		if len(fields) == 20 {
			break
		}
		fields = append(fields, fmt.Sprintf("%v:%v/%v", f["field"], f["kept_chars"], f["original_chars"]))
	}
	return map[string]any{
		"applied": len(r.fields) > 0 || len(dropped) > 0, "limit_chars": r.limit,
		"max_bytes": r.maxBytes, "fields": fields, "fields_total": len(r.fields),
		"overall_applied": r.overall, "dropped": dropped, "required_retrieval": required,
		"required_retrieval_dropped":      r.requiredDropped,
		"required_retrieval_complete":     r.requiredDropped == 0,
		"do_not_act_until_required_reads": r.doNotAct, "incomplete": r.incomplete,
	}
}

func capStrings(values []string, limit int) ([]string, int) {
	if limit <= 0 || len(values) <= limit {
		return values, 0
	}
	return values[:limit], len(values) - limit
}

func tagsContain(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

func compactEvent(e Event) map[string]any {
	m := map[string]any{"id": e.ID, "ts": e.TS, "kind": e.Kind}
	if e.Actor != nil {
		m["actor"] = *e.Actor
	}
	if e.Slug != nil {
		m["slug"] = *e.Slug
	}
	if e.DocID != nil {
		m["doc_id"] = *e.DocID
	}
	if e.Version != nil {
		m["version"] = *e.Version
	}
	return m
}

// readContentPrefix reads at most maxRunes worth of UTF-8 bytes from a blob.
// The second result is true when the stored document is larger than what was
// read, so callers can report truncation instead of implying completeness.
func (s *Server) readContentPrefix(ctx context.Context, doc *Document, maxRunes int) (string, bool, error) {
	if doc.ContentKey == "" {
		return "", false, nil
	}
	rc, err := s.store.GetContent(ctx, doc.ContentKey)
	if err != nil {
		return "", false, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, int64(maxRunes*4)+1))
	if err != nil {
		return "", false, err
	}
	runes := []rune(string(b))
	truncated := doc.SizeBytes > int64(len(b)) || len(runes) > maxRunes
	if len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}
	return string(runes), truncated, nil
}

func runePrefix(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "... [truncated]"
}

// resumeStrings caps a list and bounds each element, recording both losses.
func resumeStrings(values []string, limit int, tr *resumeTruncation, prefix string) ([]string, int) {
	kept, dropped := values, 0
	if limit > 0 && len(values) > limit {
		kept, dropped = values[:limit], len(values)-limit
	}
	out := make([]string, len(kept))
	for i, v := range kept {
		out[i] = tr.text(fmt.Sprintf("%s[%d]", prefix, i), v)
	}
	return out, dropped
}

func resumePlanRefs(task *Task, cp *Checkpoint) []map[string]any {
	seen := map[string]bool{}
	out := []map[string]any{}
	add := func(ref, source string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			return
		}
		seen[ref] = true
		out = append(out, map[string]any{"ref": ref, "source": source})
	}
	// Order matches the effective task view precedence: checkpoint, then
	// payload, then result, so plans.refs[0] is the plan include_plan fetches.
	if cp != nil {
		add(cp.Plan, "checkpoint")
	}
	add(parseTaskContext(task.Payload).Plan, "task")
	add(parseTaskContext(task.Result).Plan, "result")
	return out
}

// looksLikeUUID reports whether s is a canonical 8-4-4-4-12 hex UUID.
func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// requiredCommandKey groups recovery commands by the resource they read, so a
// bare command and its explanatory variant do not both consume a slot.
func requiredCommandKey(msg string) string {
	f := strings.Fields(msg)
	if len(f) == 0 {
		return msg
	}
	switch f[0] {
	case "get_task":
		if len(f) > 1 {
			return "task:" + f[1]
		}
	case "get_doc", "get_raw":
		if len(f) > 1 {
			return "doc:" + f[1]
		}
	case "list_changes":
		for i := 1; i+1 < len(f); i++ {
			if f[i] == "since" {
				return "changes:" + f[i+1]
			}
		}
	case "list_docs":
		return "list_docs:" + strings.Join(f[1:], " ")
	}
	return msg
}

// appendRequiredCommand adds a complete command once per resource, up to
// limit, and reports whether a distinct command was dropped.
func appendRequiredCommand(list []string, seen map[string]bool, msg string, limit int) ([]string, bool) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return list, false
	}
	key := requiredCommandKey(msg)
	if seen[key] {
		return list, false
	}
	if len(list) >= limit {
		return list, true
	}
	seen[key] = true
	return append(list, msg), false
}

// resumeRestartCommands names the canonical sources to restart recovery from
// when the required-read list had to drop entries.
func resumeRestartCommands(id, cpDocID, replayCursor string) []string {
	out := []string{"get_task " + id}
	if cpDocID != "" {
		out = append(out, "get_doc "+cpDocID+" include_content=true")
	}
	if replayCursor != "" {
		out = append(out, "list_changes since "+replayCursor)
	}
	return out
}

// resumeBlockerOut describes a blocker within max_chars; finalize requires a
// canonical read whenever a blocker field is truncated.
func resumeBlockerOut(b *DashboardBlocker, tr *resumeTruncation, prefix string) map[string]any {
	if b == nil {
		return nil
	}
	out := map[string]any{"summary": tr.text(prefix+".summary", b.Summary)}
	if b.Code != "" {
		out["code"] = tr.text(prefix+".code", b.Code)
	}
	if b.Ref != "" {
		out["ref"] = tr.text(prefix+".ref", b.Ref)
	}
	if b.Since != nil {
		out["since"] = b.Since
	}
	return out
}

func taskBlockerOut(b *DashboardBlocker, tr *resumeTruncation) map[string]any {
	return resumeBlockerOut(b, tr, "task.blocker")
}

func compactEvidence(items []DashboardEvidence, limit int, tr *resumeTruncation, prefix string) ([]map[string]any, int) {
	out := []map[string]any{}
	for i, e := range items {
		if i >= limit {
			return out, len(items) - limit
		}
		m := map[string]any{"kind": e.Kind}
		if e.Ref != "" {
			m["ref"] = e.Ref
		}
		if e.Summary != "" {
			m["summary"] = tr.text(fmt.Sprintf("%s[%d].summary", prefix, i), e.Summary)
		}
		out = append(out, m)
	}
	return out, 0
}

func taskSummaryViews(tasks []Task) []map[string]any {
	out := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		m := map[string]any{
			"id": t.ID, "title": t.Title, "status": t.Status,
			"claimed_by": t.ClaimedBy, "attempts": t.Attempts,
			"created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
		}
		payload := decodeObject(t.Payload)
		for _, k := range []string{"project", "plan", "next_action"} {
			if v := asString(lookup(payload, k)); v != "" {
				m[k] = v
			}
		}
		out = append(out, m)
	}
	return out
}

func taskTableView(tasks []Task) map[string]any {
	rows := make([][]any, len(tasks))
	for i, t := range tasks {
		rows[i] = []any{t.ID, t.Title, t.Status, t.ClaimedBy, t.Attempts, age(t.UpdatedAt)}
	}
	return map[string]any{"cols": []string{"id", "title", "status", "claimed_by", "attempts", "updated"}, "rows": rows}
}

func (s *Server) docWithExtras(ctx context.Context, doc *Document, includeContent bool) (map[string]any, error) {
	resp := map[string]any{"document": doc, "content_url": nil, "lock": nil}
	if doc.ContentKey != "" {
		if u, err := s.store.PresignGet(ctx, doc.ContentKey, 15*time.Minute); err == nil {
			resp["content_url"] = u
		}
	}
	if l, live, err := s.store.GetLease(ctx, doc.ID); err == nil && live {
		resp["lock"] = map[string]any{"owner": l.Owner, "expires_at": l.ExpiresAt}
	}
	if includeContent && doc.ContentKey != "" {
		if doc.SizeBytes > maxInlineContent {
			resp["content_omitted"] = "content exceeds the 8 MiB inline limit; fetch content_url"
			return withEmbed(resp, doc, requestWorkspace(ctx).name), nil
		}
		if !isTextType(doc.ContentType) {
			// Inlined bytes would only flood the caller's context; hand back where
			// to get them and how to reference them instead.
			resp["content_omitted"] = fmt.Sprintf("%s attachment (%d bytes): fetch content_url, or get_raw for base64", doc.ContentType, doc.SizeBytes)
			return withEmbed(resp, doc, requestWorkspace(ctx).name), nil
		}
		content, err := s.readContent(ctx, doc)
		if err != nil {
			return nil, err
		}
		resp["content"] = content
	}
	return withEmbed(resp, doc, requestWorkspace(ctx).name), nil
}

const maxInlineContent = 8 << 20

var errContentTooLarge = errors.New("content exceeds the 8 MiB inline limit; fetch content_url from get_doc")

func (s *Server) readContent(ctx context.Context, doc *Document) (string, error) {
	if doc.SizeBytes > maxInlineContent {
		return "", errContentTooLarge
	}
	rc, err := s.store.GetContent(ctx, doc.ContentKey)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxInlineContent+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxInlineContent {
		return "", errContentTooLarge
	}
	return string(b), nil
}

var mcpTools = map[string]mcpTool{
	"list_docs": {
		desc: `Search/list documents. q is full-text (quoted "phrases", OR, -negation; bare words must ALL match). Filter by kind and/or exact tag (e.g. folio:tracker). Soft-deleted docs are excluded by default; pass deleted=only|include to search them. Default view=table returns {cols,rows}; address a doc by its slug.`,
		schema: obj(nil, map[string]any{"q": pStr, "kind": pStr, "tag": pStr,
			"mode":    map[string]any{"type": "string", "enum": []string{"web", "plain"}},
			"deleted": map[string]any{"type": "string", "enum": []string{"exclude", "only", "include"}, "description": "Soft-delete filter. Default exclude."},
			"view":    pView, "limit": pInt, "offset": pInt}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			limit, offset := a.num("limit", 50), a.num("offset", 0)
			deleted := a.str("deleted")
			if deleted == "" {
				deleted = "exclude"
			}
			if deleted != "exclude" && deleted != "only" && deleted != "include" {
				return nil, errors.New("deleted must be exclude|only|include")
			}
			docs, total, err := s.store.ListDocuments(ctx, a.str("q"), a.str("kind"), a.str("tag"), a.str("mode"), deleted, limit, offset)
			if err != nil {
				return nil, err
			}
			resp := docList(a.str("view"), "documents", docs, total, limit, offset)
			resp["deleted"] = deleted
			if total == 0 && len(strings.Fields(a.str("q"))) > 1 && a.str("mode") != "plain" {
				resp["hint"] = `0 results — multi-word queries match ALL terms. Try fewer words, "a quoted phrase", or "a OR b".`
			}
			return resp, nil
		},
	},
	"get_doc": {
		desc:   "Get a document by UUID or slug; optionally include its text content. Also reports the live write-lease, if any.",
		schema: obj([]string{"id"}, map[string]any{"id": pStr, "include_content": pBool}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			doc, err := s.store.GetDocument(ctx, a.str("id"))
			if err != nil {
				return nil, err
			}
			return s.docWithExtras(ctx, doc, a.boolean("include_content"))
		},
	},
	"get_raw": {
		desc:   "Get a document's raw content by UUID or slug: text as content, anything else (images, PDFs) as content_base64. For more than 8 MiB, fetch content_url from get_doc.",
		schema: obj([]string{"id"}, map[string]any{"id": pStr}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			doc, err := s.store.GetDocument(ctx, a.str("id"))
			if err != nil {
				return nil, err
			}
			if doc.ContentKey == "" {
				return nil, errors.New("document has no content yet")
			}
			content, err := s.readContent(ctx, doc)
			if err != nil {
				return nil, err
			}
			if !isTextType(doc.ContentType) {
				return map[string]any{"content_base64": base64.StdEncoding.EncodeToString([]byte(content)),
					"content_type": doc.ContentType, "version": doc.Version}, nil
			}
			return map[string]any{"content": content, "content_type": doc.ContentType, "version": doc.Version}, nil
		},
	},
	"create_doc": {
		desc:     "Create a document. content (text) or content_base64 (any file: images, PDFs) seeds version 1; a base64 upload's content_type defaults from the slug's extension. Attachments come back with an embed: markdown to paste into another doc.",
		mutating: true,
		schema: obj([]string{"slug"}, map[string]any{"slug": pStr, "title": pStr, "kind": pStr,
			"tags": pStrs, "metadata": pObj, "content": pStr, "content_base64": pStr, "content_type": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			title := a.str("title")
			if title == "" {
				title = a.str("slug")
			}
			content, err := a.contentBytes()
			if err != nil {
				return nil, err
			}
			content, ctype := seedContent(content, a["content_base64"] != nil, a.str("content_type"), a.str("slug"))
			doc, err := s.store.CreateDocument(ctx, a.str("slug"), title, a.str("kind"), a.strs("tags"),
				a.raw("metadata"), content, ctype, actor)
			if err != nil {
				return nil, err
			}
			return withEmbed(map[string]any{"document": doc}, doc, requestWorkspace(ctx).name), nil
		},
	},
	"update_doc": {
		desc:     "Safely replace a document's content (supply exactly one of content for text or content_base64 for any file): acquires the write-lease, writes with the version check, releases. Fails without writing if another agent holds the lease or the version moved.",
		mutating: true,
		schema: obj([]string{"id"}, map[string]any{"id": pStr, "content": pStr, "content_base64": pStr,
			"content_type": pStr, "ttl_seconds": pInt, "reason": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			data, err := a.contentBytes()
			if err != nil {
				return nil, err
			}
			if data == nil {
				return nil, errors.New("update_doc requires content or content_base64")
			}
			doc, err := s.store.GetDocument(ctx, a.str("id"))
			if err != nil {
				return nil, err
			}
			reason := a.str("reason")
			if reason == "" {
				reason = actor + " updating content"
			}
			ttl := time.Duration(a.num("ttl_seconds", 60)) * time.Second
			lease, err := s.store.AcquireLease(ctx, doc.ID, actor, reason, ttl, "")
			if errors.Is(err, ErrLeaseHeld) {
				return nil, fmt.Errorf("locked by %s until %s — retry later", lease.Owner, lease.ExpiresAt.Format(time.RFC3339))
			}
			if err != nil {
				return nil, err
			}
			defer func() { _ = s.store.ReleaseLease(context.WithoutCancel(ctx), doc.ID, lease.LeaseToken) }()
			ctype := a.str("content_type")
			if ctype == "" && a["content_base64"] != nil {
				ctype = uploadType("", doc.Slug, data)
			}
			if ctype == "" {
				ctype = doc.ContentType
			}
			updated, err := s.store.WriteContent(ctx, doc.ID, actor, lease.LeaseToken, doc.Version, ctype, data)
			if errors.Is(err, ErrVersionConflict) {
				return nil, errors.New("version changed under you; re-read and retry")
			}
			if err != nil {
				return nil, err
			}
			return withEmbed(map[string]any{"ok": true, "document": updated}, updated, requestWorkspace(ctx).name), nil
		},
	},
	"lock_status": {
		desc:   "Check whether a document is being written by another agent (its live lease).",
		schema: obj([]string{"id"}, map[string]any{"id": pStr}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			doc, err := s.store.GetDocument(ctx, a.str("id"))
			if err != nil {
				return nil, err
			}
			lease, live, err := s.store.GetLease(ctx, doc.ID)
			if err != nil {
				return nil, err
			}
			if lease == nil || !live {
				return map[string]any{"locked": false, "lock": nil}, nil
			}
			lease.LeaseToken = "" // never leak the token to readers
			return map[string]any{"locked": true, "lock": lease}, nil
		},
	},
	"retag_doc": {
		desc:     "Change a document's tags/metadata/title/kind WITHOUT rewriting content (no lease, version unchanged). Use namespaced tags: topic:x, status:x.",
		mutating: true,
		schema: obj([]string{"id"}, map[string]any{"id": pStr, "add_tags": pStrs, "remove_tags": pStrs,
			"tags": pStrs, "metadata": pObj, "title": pStr, "kind": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			var title *string
			if t, ok := a["title"].(string); ok {
				title = &t
			}
			var kind *string
			if k, ok := a["kind"].(string); ok {
				kind = &k
			}
			doc, err := s.store.PatchDocument(ctx, a.str("id"), DocPatch{
				Tags: a.strs("tags"), AddTags: a.strs("add_tags"), RemoveTags: a.strs("remove_tags"),
				Metadata: a.raw("metadata"), Title: title, Kind: kind,
			}, actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"document": doc}, nil
		},
	},
	"soft_delete_doc": {
		desc:        "Soft-delete a document: it disappears from normal search but remains addressable by id/slug, keeps full revision history, and can be restored. Prefer this over hard_delete_doc. For folios with files, pass cascade=true to soft-delete those files too.",
		mutating:    true,
		annotations: map[string]any{"destructiveHint": true, "idempotentHint": true},
		schema: obj([]string{"id"}, map[string]any{
			"id":      pStr,
			"cascade": map[string]any{"type": "boolean", "description": "If id is a folio, also soft-delete its files."},
		}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			doc, err := s.store.SoftDeleteDocument(ctx, a.str("id"), actor, a.boolean("cascade"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"soft_deleted": true, "document": doc}, nil
		},
	},
	"restore_doc": {
		desc:        "Restore a soft-deleted document so it appears in normal search again.",
		mutating:    true,
		annotations: map[string]any{"destructiveHint": false, "idempotentHint": true},
		schema:      obj([]string{"id"}, map[string]any{"id": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			doc, err := s.store.RestoreDocument(ctx, a.str("id"), actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"restored": true, "document": doc}, nil
		},
	},
	"hard_delete_doc": {
		desc:        "IRREVERSIBLE hard delete: removes the document row (revisions cascade; blobs left for GC). Prefer soft_delete_doc. confirm is REQUIRED and must exactly equal the document's slug — call get_doc first if unsure. For folios with files, pass cascade=true.",
		mutating:    true,
		annotations: map[string]any{"destructiveHint": true, "idempotentHint": false},
		schema: obj([]string{"id", "confirm"}, map[string]any{
			"id": pStr,
			"confirm": map[string]any{
				"type":        "string",
				"description": "Mandatory confirmation: must exactly equal the document's current slug. Hard delete is rejected without this match.",
			},
			"cascade": map[string]any{"type": "boolean", "description": "If id is a folio, also hard-delete its files."},
		}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			confirm := a.str("confirm")
			if confirm == "" {
				return nil, errors.New(`confirm is required and must exactly equal the document slug (get_doc first, then hard_delete_doc with confirm="<slug>")`)
			}
			doc, err := s.store.HardDeleteDocument(ctx, a.str("id"), confirm, actor, a.boolean("cascade"))
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"hard_deleted": true,
				"document":     map[string]any{"id": doc.ID, "slug": doc.Slug, "title": doc.Title, "kind": doc.Kind},
			}, nil
		},
	},
	"list_tags": {
		desc:   "List the whole tag vocabulary with usage counts (folio:*, topic:*, ...).",
		schema: obj(nil, map[string]any{}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			tags, err := s.store.ListTags(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"tags": tags, "count": len(tags)}, nil
		},
	},
	"list_workspaces": {
		desc:   "List workspaces. A workspace is a hard partition of the store: docs, tasks and actors in one are invisible from another, so unrelated work never pollutes your search results. Which one you are in is fixed by this connection (its token or X-Workspace header), not chosen per call.",
		schema: obj(nil, nil),
		fn: func(ctx context.Context, s *Server, _ string, _ targs) (any, error) {
			all, err := s.store.ListWorkspaces(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"workspaces": all, "count": len(all)}, nil
		},
	},
	"create_workspace": {
		desc:     "Register a new workspace. Creating one does not switch you into it — point a connection at it with X-Workspace (or a token bound to it) to work there. Names match [a-z0-9][a-z0-9_-]{0,62}.",
		mutating: true,
		schema:   obj([]string{"name"}, map[string]any{"name": pStr, "description": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			ws, err := s.store.CreateWorkspace(ctx, a.str("name"), a.str("description"), actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"workspace": ws}, nil
		},
	},
	"list_folios": {
		desc:   "List folios (collections of related documents, like gists). Address one by slug.",
		schema: obj(nil, map[string]any{"limit": pInt, "offset": pInt, "view": pView}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			limit, offset := a.num("limit", 200), a.num("offset", 0)
			folios, total, err := s.store.ListDocuments(ctx, "", "folio", "", "", "exclude", limit, offset)
			if err != nil {
				return nil, err
			}
			return docList(a.str("view"), "folios", folios, total, limit, offset), nil
		},
	},
	"create_folio": {
		desc:     "Create a folio (a collection). Add files with add_folio_file.",
		mutating: true,
		schema: obj([]string{"slug"}, map[string]any{"slug": pStr, "title": pStr,
			"description": pStr, "public": pBool}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			meta := withMeta(nil, map[string]any{"description": a.str("description"), "public": a.boolean("public")})
			title := a.str("title")
			if title == "" {
				title = a.str("description")
			}
			doc, err := s.store.CreateDocument(ctx, a.str("slug"), title, "folio", nil, meta, nil, "", actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"folio": doc}, nil
		},
	},
	"get_folio": {
		desc:   "Get a folio (by slug) and a page of its files, most recently updated first. Default view=table, limit 50 (max 200); page with offset while offset+count < total.",
		schema: obj([]string{"slug"}, map[string]any{"slug": pStr, "view": pView, "limit": pInt, "offset": pInt}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			folio, err := s.store.GetDocument(ctx, a.str("slug"))
			if err != nil {
				return nil, err
			}
			limit, offset := a.num("limit", 50), a.num("offset", 0)
			files, total, err := s.store.ListDocuments(ctx, "", "", folioTag(folio.Slug), "", "exclude", limit, offset)
			if err != nil {
				return nil, err
			}
			resp := docList(a.str("view"), "files", files, total, limit, offset)
			resp["folio"] = folio
			return resp, nil
		},
	},
	"get_folio_file": {
		desc:   "Get a file from a folio by folio slug + filename; optionally include content.",
		schema: obj([]string{"slug", "filename"}, map[string]any{"slug": pStr, "filename": pStr, "include_content": pBool}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			doc, err := s.store.GetDocument(ctx, a.str("slug")+"/"+a.str("filename"))
			if err != nil {
				return nil, err
			}
			return s.docWithExtras(ctx, doc, a.boolean("include_content"))
		},
	},
	"add_folio_file": {
		desc:     "Add a file (document) to a folio; the folio: tag and <folio>/<filename> slug are applied server-side. content is text; content_base64 attaches any file (image, PDF) with its type taken from the filename. Attachments come back with an embed: markdown to paste into a doc. Pass tags to set them at creation — metadata is not searchable by tag.",
		mutating: true,
		schema: obj([]string{"slug", "filename"}, map[string]any{"slug": pStr, "filename": pStr,
			"title": pStr, "kind": pStr, "tags": pStrs, "content": pStr, "content_base64": pStr, "content_type": pStr, "metadata": pObj}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			folio, err := s.store.GetDocument(ctx, a.str("slug"))
			if err != nil {
				return nil, err
			}
			if folio.Kind != "folio" {
				return nil, fmt.Errorf("'%s' is not a folio", a.str("slug"))
			}
			if folio.Deleted() {
				return nil, ErrDeleted
			}
			kind := a.str("kind")
			if kind == "" {
				kind = "note"
			}
			title := a.str("title")
			if title == "" {
				title = a.str("filename")
			}
			meta := withMeta(a.raw("metadata"), map[string]any{"filename": a.str("filename"), "folio": folio.Slug})
			content, err := a.contentBytes()
			if err != nil {
				return nil, err
			}
			content, ctype := seedContent(content, a["content_base64"] != nil, a.str("content_type"), a.str("filename"))
			doc, err := s.store.CreateDocument(ctx, folio.Slug+"/"+a.str("filename"), title, kind,
				folioTags(folio.Slug, a.strs("tags")), meta, content, ctype, actor)
			if err != nil {
				return nil, err
			}
			return withEmbed(map[string]any{"document": doc}, doc, requestWorkspace(ctx).name), nil
		},
	},
	"list_tasks": {
		desc:   "List tasks in the shared work queue, optionally filtered by status (open|claimed|done|failed). view=summary returns compact task objects; view=table returns {cols,rows}; default view=full keeps complete task rows.",
		schema: obj(nil, map[string]any{"status": pStr, "limit": pInt, "offset": pInt, "view": pView}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			status := a.str("status")
			switch status {
			case "", "open", "claimed", "done", "failed":
			default:
				return nil, errors.New("status must be open|claimed|done|failed")
			}
			limit, offset := a.num("limit", 50), a.num("offset", 0)
			tasks, total, err := s.store.ListTasks(ctx, status, limit, offset)
			if err != nil {
				return nil, err
			}
			resp := map[string]any{"count": len(tasks), "total": total, "limit": limit, "offset": offset}
			switch view := a.str("view"); view {
			case "summary":
				resp["tasks"], resp["view"] = taskSummaryViews(tasks), "summary"
			case "table":
				resp["table"], resp["view"] = taskTableView(tasks), "table"
			default:
				resp["tasks"], resp["view"] = tasks, "full"
			}
			return resp, nil
		},
	},
	"get_task": {
		desc:   "Get a task by id.",
		schema: obj([]string{"id"}, map[string]any{"id": pStr}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			task, err := s.store.GetTask(ctx, a.str("id"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"task": task}, nil
		},
	},
	"resume_task": {
		desc:   `Compact resume context for one task: task state and constraints, latest checkpoint, plan references, Git refs, verification, blockers, next action, freshness/selection/truncation indicators, and an incremental change cursor. Plan content is fetched only with include_plan; use get_doc for full documents and do not act while truncation.do_not_act_until_required_reads is true.`,
		schema: obj([]string{"id"}, map[string]any{"id": pStr, "since": pStr, "include_plan": pBool, "max_chars": pInt, "max_bytes": pInt, "event_limit": pInt}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			id := strings.TrimSpace(a.str("id"))
			if id == "" {
				return nil, errors.New("id is required")
			}
			// Capture the change-feed watermark before ANY task, checkpoint or
			// plan read. A write committed between a read and the watermark
			// would otherwise be behind the bootstrap cursor and skipped.
			watermark, err := s.store.ChangeWatermark(ctx)
			if err != nil {
				return nil, err
			}
			task, err := s.store.GetTask(ctx, id)
			if err != nil {
				return nil, err
			}
			maxChars := a.num("max_chars", 2000)
			if maxChars < 200 {
				maxChars = 200
			}
			if maxChars > 100000 {
				maxChars = 100000
			}
			maxBytes := a.num("max_bytes", 32768)
			if maxBytes < 2048 {
				maxBytes = 2048
			}
			if maxBytes > 1<<20 {
				maxBytes = 1 << 20
			}
			tr := &resumeTruncation{limit: maxChars, maxBytes: maxBytes}
			now := time.Now().UTC()
			staleAfter := s.checkpointStaleAfter()

			// Only checkpoint-bearing documents take part; page the tag scan so
			// a task with more than one page of checkpoints is still complete.
			var docs []Document
			total, rawScanned := 0, 0
			const pageLimit, docCap = 200, 1000
			for offset := 0; ; {
				page, tot, err := s.store.ListDocuments(ctx, "", "", "task:"+id, "", "exclude", pageLimit, offset)
				if err != nil {
					return nil, err
				}
				total = tot
				rawScanned += len(page)
				for _, d := range page {
					if d.Kind == checkpointKind || tagsContain(d.Tags, checkpointTag) {
						docs = append(docs, d)
					}
				}
				if len(page) == 0 || offset+len(page) >= tot || len(docs) >= docCap {
					break
				}
				offset += len(page)
			}
			capped := rawScanned < total || len(docs) >= docCap
			mismatched, unjoined, legacyErrors := 0, 0, 0
			legacyErrorDocIDs := []string{}
			var latest *Checkpoint
			accepted := 0
			for i := range docs {
				d := &docs[i]
				var content string
				if asString(lookup(decodeObject(d.Metadata), "schema")) != checkpointSchemaV1 && d.SizeBytes <= maxInlineContent {
					c, cerr := s.readContent(ctx, d)
					if cerr != nil {
						legacyErrors++
						if len(legacyErrorDocIDs) < 5 {
							legacyErrorDocIDs = append(legacyErrorDocIDs, d.ID)
						}
					} else {
						content = c
					}
				}
				cp := parseCheckpointDocument(d, content)
				if cp.TaskID != "" && cp.TaskID != id {
					mismatched++
					continue
				}
				if cp.TaskID == "" || cp.TaskIDFromTag {
					unjoined++
				}
				accepted++
				if latest == nil || checkpointNewer(cp, latest) {
					latest = cp
				}
			}

			claimTTL := s.cfg.TaskClaimTTL
			if claimTTL <= 0 {
				claimTTL = time.Hour
			}
			view := buildTaskView(*task, latest, accepted, now, claimTTL, staleAfter)
			payload := decodeObject(task.Payload)
			deps, depsDropped := resumeStrings(view.DependsOn, 20, tr, "task.dependencies")
			taskOut := map[string]any{
				"id": view.ID, "title": tr.text("task.title", view.Title),
				"native_status": view.NativeStatus, "status": view.Status,
				"status_reason": tr.text("task.status_reason", view.StatusReason),
				"status_source": view.StatusSource, "project": view.Project,
				"repository":   tr.text("task.repository", view.Repo),
				"branch":       tr.text("task.branch", view.Branch),
				"commit":       tr.text("task.commit", view.Commit),
				"pr":           tr.text("task.pr", view.PR),
				"milestone":    tr.text("task.milestone", view.Milestone),
				"plan":         tr.text("task.plan", view.Plan),
				"dependencies": deps, "dependencies_dropped": depsDropped,
				"claimed_by": view.ClaimedBy, "claimed_at": view.ClaimedAt,
				"claim_expires_at": view.ClaimExpiresAt, "claim_expired": view.ClaimExpired,
				"attempts": view.Attempts, "created_at": view.CreatedAt, "updated_at": view.UpdatedAt,
				"next_action":  tr.text("task.next_action", view.NextAction),
				"next_actor":   view.NextActor,
				"current_step": tr.text("task.current_step", view.CurrentStep),
				"summary":      tr.text("task.summary", view.Summary),
				"blocker":      taskBlockerOut(view.Blocker, tr),
			}

			knownPayload := map[string]bool{
				"project": true, "plan": true, "repository": true, "depends_on": true,
				"scope": true, "acceptance": true, "next_action": true, "owner": true,
				"milestone": true, "session": true, "branch": true, "commit": true, "pr": true,
			}
			var unknownKeys []string
			for k := range payload {
				if !knownPayload[k] {
					unknownKeys = append(unknownKeys, k)
				}
			}
			sort.Strings(unknownKeys)
			constraints := map[string]any{"source": "task.payload"}
			for _, k := range []string{"scope", "acceptance"} {
				if v := asString(lookup(payload, k)); v != "" {
					constraints[k] = tr.text("task.constraints."+k, v)
				}
			}
			var missingConstraints []string
			for _, k := range []string{"scope", "acceptance"} {
				if asString(lookup(payload, k)) == "" {
					missingConstraints = append(missingConstraints, k)
				}
			}
			if len(missingConstraints) > 0 {
				constraints["missing"] = missingConstraints
			}
			if len(unknownKeys) > 10 {
				constraints["unknown_keys"] = unknownKeys[:10]
				constraints["unknown_keys_dropped"] = len(unknownKeys) - 10
			} else if len(unknownKeys) > 0 {
				constraints["unknown_keys"] = unknownKeys
			}
			taskOut["constraints"] = constraints

			selectionReasons := []string{}
			if capped {
				selectionReasons = append(selectionReasons, "checkpoint scan capped; the latest checkpoint may be missing")
			}
			if mismatched > 0 {
				selectionReasons = append(selectionReasons, "task-tagged checkpoints with a different task_id were excluded")
			}
			if unjoined > 0 {
				selectionReasons = append(selectionReasons, "some checkpoints have no task_id and were joined by tag only")
			}
			if legacyErrors > 0 {
				selectionReasons = append(selectionReasons, "some legacy checkpoint contents could not be read")
			}
			uncertain := len(selectionReasons) > 0
			selection := map[string]any{
				"task_tagged_documents": total, "checkpoint_documents": len(docs),
				"mismatched_task_id": mismatched, "unjoined": unjoined,
				"legacy_read_errors": legacyErrors, "capped": capped,
				"uncertain": uncertain, "reasons": selectionReasons,
			}

			cpOut := map[string]any{
				"present":             latest != nil,
				"fresh":               checkpointFresh(latest, now, staleAfter) && !uncertain,
				"fresh_uncertain":     uncertain,
				"stale_after_seconds": int(staleAfter.Seconds()),
			}
			ageSeconds := int64(-1)
			evidenceDropped, testsDropped := 0, 0
			if latest != nil {
				if !latest.At.IsZero() {
					ageSeconds = int64(now.Sub(latest.At).Seconds())
				}
				verification, dropped := compactEvidence(latest.Evidence, 20, tr, "checkpoint.verification")
				evidenceDropped = dropped
				tests, dropped := compactEvidence(latest.Tests, 20, tr, "checkpoint.tests")
				testsDropped = dropped
				cpDeps, cpDepsDropped := resumeStrings(latest.DependsOn, 20, tr, "checkpoint.git.depends_on")
				cpOut["doc_id"] = latest.DocID
				cpOut["doc_slug"] = latest.DocSlug
				cpOut["doc_version"] = latest.DocVersion
				cpOut["schema"] = latest.Schema
				cpOut["seq"] = latest.Seq
				cpOut["status"] = latest.Status
				cpOut["checkpoint_at"] = latest.At
				cpOut["age_seconds"] = ageSeconds
				cpOut["actor"] = latest.Actor
				cpOut["session"] = latest.Session
				cpOut["next_actor"] = latest.NextActor
				cpOut["next_action"] = tr.text("checkpoint.next_action", latest.NextAction)
				cpOut["current_step"] = tr.text("checkpoint.current_step", latest.CurrentStep)
				cpOut["summary"] = tr.text("checkpoint.summary", latest.Summary)
				cpOut["blocker"] = resumeBlockerOut(latest.Blocker, tr, "checkpoint.blocker")
				cpOut["resolution"] = tr.text("checkpoint.resolution", latest.Resolution)
				cpOut["superseded_by"] = tr.text("checkpoint.superseded_by", latest.SupersededBy)
				cpOut["legacy"] = latest.Legacy
				if len(latest.ParseWarnings) > 10 {
					cpOut["parse_warnings"] = latest.ParseWarnings[:10]
					cpOut["parse_warnings_dropped"] = len(latest.ParseWarnings) - 10
				} else {
					cpOut["parse_warnings"] = latest.ParseWarnings
				}
				cpOut["verification"] = verification
				cpOut["tests"] = tests
				cpOut["git"] = map[string]any{
					"repo":       tr.text("checkpoint.git.repo", latest.Repo),
					"branch":     tr.text("checkpoint.git.branch", latest.Branch),
					"commit":     tr.text("checkpoint.git.commit", latest.Commit),
					"pr":         tr.text("checkpoint.git.pr", latest.PR),
					"milestone":  tr.text("checkpoint.git.milestone", latest.Milestone),
					"depends_on": cpDeps, "depends_on_dropped": cpDepsDropped,
				}
			}

			planRefsAll := resumePlanRefs(task, latest)
			const planCap = 10
			planRefs := planRefsAll
			if len(planRefs) > planCap {
				planRefs = planRefs[:planCap]
			}
			planSlugs := map[string]bool{}
			planDocIDs := map[string]bool{}
			resolvedPlans := map[string]*Document{}
			planOutRefs := []map[string]any{}
			for _, ref := range planRefs {
				raw, _ := ref["ref"].(string)
				// Identifiers are not prose: never truncate a ref, or the
				// recovery command would name a different document.
				entry := map[string]any{"ref": raw, "source": ref["source"]}
				// Resolve both slug and UUID references: event matching must not
				// depend on which form the checkpoint or payload used.
				if doc, derr := s.store.GetDocument(ctx, raw); derr == nil {
					if looksLikeUUID(raw) && doc.ID != raw {
						// Store lookup is UUID-or-slug. A UUID-bound ref must
						// never silently adopt a different row that now owns
						// that slug: keep the ref unresolved and require an
						// explicit revalidation before using the successor.
						entry["found"] = false
						entry["identity_mismatch"] = true
						entry["successor_doc_id"] = doc.ID
						planDocIDs[raw] = true
						planSlugs[raw] = true
					} else {
						entry["doc_id"] = doc.ID
						entry["slug"] = doc.Slug
						planDocIDs[doc.ID] = true
						planSlugs[doc.Slug] = true
						resolvedPlans[raw] = doc
					}
				} else {
					entry["found"] = false
					// A hard-deleted plan no longer resolves, but its
					// recorded deletion event still carries the referenced
					// document ID and slug. Keep the raw reference in both
					// matcher sets so incremental resume delivers that event
					// instead of advancing past it.
					planDocIDs[raw] = true
					planSlugs[raw] = true
				}
				planOutRefs = append(planOutRefs, entry)
			}
			planOut := map[string]any{"refs": planOutRefs, "refs_dropped": len(planRefsAll) - len(planRefs)}
			if a.boolean("include_plan") {
				if len(planRefs) == 0 {
					planOut["fetched"] = map[string]any{"found": false, "reason": "no plan reference"}
				} else if ref, ok := planRefs[0]["ref"].(string); ok {
					fetched := map[string]any{"ref": ref}
					doc := resolvedPlans[ref]
					if doc == nil {
						fetched["found"] = false
						fetched["error"] = "plan not found"
					} else {
						planDocIDs[doc.ID] = true
						planSlugs[doc.Slug] = true
						fetched["found"] = true
						fetched["doc_id"] = doc.ID
						fetched["slug"] = doc.Slug
						fetched["version"] = doc.Version
						fetched["size_bytes"] = doc.SizeBytes
						fetched["content_type"] = doc.ContentType
						if !isTextType(doc.ContentType) {
							// Attachments are not text; never decode them as UTF-8
							// and report that as a complete plan read.
							fetched["attachment"] = true
							fetched["content_omitted"] = fmt.Sprintf("%s attachment (%d bytes): fetch content_url, or get_raw for base64", doc.ContentType, doc.SizeBytes)
						} else {
							content, sizeTruncated, cerr := s.readContentPrefix(ctx, doc, maxChars)
							if cerr != nil {
								fetched["content_omitted"] = cerr.Error()
							} else {
								fetched["content_chars"] = len([]rune(content))
								fetched["content"] = tr.text("plan.content", content)
								truncated := sizeTruncated || tr.reported("plan.content")
								fetched["content_truncated"] = truncated
								if sizeTruncated && !tr.reported("plan.content") {
									tr.size("plan.content", len([]rune(content)), int(doc.SizeBytes))
								}
							}
						}
					}
					planOut["fetched"] = fetched
				}
				if len(planRefs) > 1 {
					planOut["not_fetched"] = planRefs[1:]
				}
			}

			eventLimit := a.num("event_limit", 50)
			if eventLimit < 1 {
				eventLimit = 1
			}
			if eventLimit > 200 {
				eventLimit = 200
			}
			delivered := []map[string]any{}
			lastDelivered := ""
			docIDs := make(map[string]bool, len(docs))
			for _, d := range docs {
				docIDs[d.ID] = true
			}
			for docID := range planDocIDs {
				docIDs[docID] = true
			}
			reqWS := requestWorkspace(ctx).name
			if reqWS == "" {
				reqWS = "default"
			}
			since := a.str("since")
			replayCursor := since
			if replayCursor == "" {
				// Initial recovery replays from the beginning; the forward
				// cursor below uses the stable watermark instead.
				replayCursor = fmt.Sprintf("%s:%s:0:0", reqWS, kindsHash(nil))
			}
			nextCursor := fmt.Sprintf("%s:%s:%d:0", reqWS, kindsHash(nil), watermark)
			scanned := 0
			hasMore := false
			if since != "" {
				events, next, err := s.store.ListEvents(ctx, since, nil, eventLimit)
				if err != nil {
					return nil, err
				}
				nextCursor = next
				scanned = len(events)
				hasMore = len(events) == eventLimit
				for _, e := range events {
					matchesTask := e.TaskID != nil && *e.TaskID == id
					matchesDoc := e.DocID != nil && docIDs[*e.DocID]
					matchesSlug := e.Slug != nil && (strings.HasSuffix(*e.Slug, "/"+id) || planSlugs[*e.Slug])
					if !matchesTask && !matchesDoc && !matchesSlug {
						continue
					}
					delivered = append(delivered, compactEvent(e))
					lastDelivered = eventCursor(e, nil)
				}
			} else {
				events, err := s.store.taskEvents(ctx, id, eventLimit)
				if err != nil {
					return nil, err
				}
				scanned = len(events)
				hasMore = len(events) == eventLimit
				for _, e := range events {
					delivered = append(delivered, compactEvent(e))
					lastDelivered = eventCursor(e, nil)
				}
			}
			changes := map[string]any{
				"cursor_scope": "workspace", "since": since, "next_cursor": nextCursor,
				"replay_cursor":         replayCursor,
				"last_delivered_cursor": lastDelivered, "count": len(delivered),
				"scanned": scanned, "has_more": hasMore, "events": delivered,
			}
			if since == "" && hasMore {
				// The bootstrap events are a newest-first task-event sample, not
				// a page that next_cursor (a forward watermark) can continue.
				// Older history remains available through workspace replay.
				changes["pagination"] = "bootstrap_sample"
				changes["non_pageable"] = true
				changes["recovery"] = map[string]any{
					"tool": "list_changes", "since": replayCursor,
					"reason": "initial task-event sample reached event_limit; older events are not pageable from next_cursor. Replay workspace changes from replay_cursor.",
				}
			} else if since == "" {
				changes["pagination"] = "bootstrap"
			} else {
				changes["pagination"] = "forward"
			}

			resp := map[string]any{
				"schema":           "tracker.resume/v1",
				"generated_at":     now,
				"workspace":        requestWorkspace(ctx).name,
				"task":             taskOut,
				"checkpoint":       cpOut,
				"checkpoint_count": accepted,
				"selection":        selection,
				"plans":            planOut,
				"changes":          changes,
				"freshness": map[string]any{
					"generated_at":           now,
					"checkpoint_age_seconds": ageSeconds,
					"stale_after_seconds":    int(staleAfter.Seconds()),
					"checkpoint_fresh":       checkpointFresh(latest, now, staleAfter) && !uncertain,
					"claim_expired":          view.ClaimExpired,
					"selection_uncertain":    uncertain,
				},
				"limits": map[string]any{
					"max_chars": maxChars, "max_bytes": maxBytes,
					"checkpoint_documents_scanned":   len(docs),
					"checkpoint_documents_total":     len(docs),
					"task_tagged_documents_total":    total,
					"checkpoint_documents_truncated": capped,
					"checkpoint_page_limit":          pageLimit, "checkpoint_document_cap": docCap,
					"event_limit": eventLimit, "evidence_dropped": evidenceDropped,
					"tests_dropped": testsDropped,
				},
			}

			requiredKeys := map[string]bool{}
			requireResource := func(key, msg string) {
				msg = strings.TrimSpace(msg)
				if msg == "" || requiredKeys[key] {
					return
				}
				// Mark the key even when capped: repeats of a dropped read are
				// not new losses, and the caller is told the list is incomplete.
				requiredKeys[key] = true
				if len(tr.required) >= 8 {
					tr.requiredDropped++
					return
				}
				// Keep the complete command and its arguments (a truncated
				// UUID or slug would not be usable); the count is bounded.
				tr.required = append(tr.required, msg)
			}
			cpDocID := asString(cpOut["doc_id"])
			cpReq := func(msg string) {
				if cpDocID == "" {
					requireResource("task:"+id, msg)
					return
				}
				requireResource("checkpoint:"+cpDocID, msg)
			}
			taskReq := func(msg string) { requireResource("task:"+id, msg) }
			planReq := func(resource, msg string) { requireResource("plan:"+resource, msg) }

			finalize := func() {
				hasFieldPrefix := func(prefix string) bool {
					for _, f := range tr.fields {
						if field, _ := f["field"].(string); strings.HasPrefix(field, prefix) {
							return true
						}
					}
					return false
				}
				if hasFieldPrefix("checkpoint.") {
					cpReq("get_doc " + cpDocID + " include_content=true for the full checkpoint")
				}
				if hasFieldPrefix("task.") {
					taskReq("get_task " + id + " for the full task payload")
				}
				// Recovery commands must name a complete identifier. Prefer the
				// resolved UUID; an unresolved ref can be an arbitrarily long
				// slug, so recover it through the task or checkpoint instead of
				// echoing a partial slug.
				recoverPlanRef := func() {
					if cpDocID != "" {
						cpReq("get_doc " + cpDocID + " include_content=true to recover the plan reference")
					}
					taskReq("get_task " + id + " to recover the plan reference")
				}
				if fetched, ok := planOut["fetched"].(map[string]any); ok {
					res := asString(fetched["doc_id"])
					if res == "" {
						// No plan anywhere is a certain answer, not a reason
						// to re-read the same task/checkpoint; recover only
						// when a ref exists or selection may have missed one.
						if len(planRefsAll) > 0 || uncertain {
							recoverPlanRef()
						}
					} else if fetched["attachment"] == true {
						planReq(res, "get_doc "+res+" for the attachment content_url, or get_raw "+res+" for base64 plan content")
					} else if fetched["content_truncated"] == true || fetched["content_omitted"] != nil || fetched["found"] == false {
						planReq(res, "get_doc "+res+" include_content=true for the full plan")
					}
				} else if hasFieldPrefix("plan.") {
					planReq("first", "get_task "+id+" to locate the plan reference")
				}
				if depsDropped > 0 {
					taskReq("get_task " + id + " for all task dependencies")
				}
				if cpOut["git"] != nil && asInt(cpOut["git"].(map[string]any)["depends_on_dropped"]) > 0 {
					cpReq("get_doc " + cpDocID + " include_content=true for all checkpoint dependencies")
				}
				if evidenceDropped > 0 {
					cpReq("get_doc " + cpDocID + " include_content=true for all evidence")
				}
				if testsDropped > 0 {
					cpReq("get_doc " + cpDocID + " include_content=true for all tests")
				}
				if pw, _ := cpOut["parse_warnings_dropped"].(int); pw > 0 {
					cpReq("get_doc " + cpDocID + " include_content=true for all parse warnings")
				}
				if missingConstraints != nil {
					taskReq("get_task " + id + " for the complete payload (" + strings.Join(missingConstraints, ", ") + " missing)")
				}
				if len(unknownKeys) > 0 {
					taskReq("get_task " + id + " for the full payload (unknown fields omitted)")
				}
				if capped {
					requireResource("list-docs:"+id, "list_docs tag=task:"+id+" with paging to confirm the latest checkpoint")
				}
				for i, docID := range legacyErrorDocIDs {
					if i >= 3 {
						break
					}
					requireResource("legacy:"+docID, "get_doc "+docID+" include_content=true for the unreadable legacy checkpoint")
				}
				if len(planRefsAll) > len(planRefs) {
					taskReq("get_task " + id + " for all plan references")
				}
				if nf, ok := planOut["not_fetched"].([]map[string]any); ok {
					for i, ref := range nf {
						if i >= 3 {
							break
						}
						raw := asString(ref["ref"])
						if doc := resolvedPlans[raw]; doc != nil {
							planReq(doc.ID, "get_doc "+doc.ID+" include_content=true for the full plan")
						} else {
							recoverPlanRef()
						}
					}
				}
				if len(tr.required) > 0 {
					tr.doNotAct = true
				}
				tr.incomplete = tr.overall || len(tr.required) > 0 || tr.requiredDropped > 0
				tm := tr.report()
				if tr.requiredDropped > 0 {
					tm["required_retrieval_incomplete"] = true
					tm["restart_recovery"] = resumeRestartCommands(id, cpDocID, replayCursor)
				}
				resp["truncation"] = tm
				resp["incomplete"] = tr.incomplete
			}

			reduce := func() bool {
				if ev, ok := changes["events"].([]map[string]any); ok && len(ev) > 0 {
					changes["next_cursor"] = replayCursor
					changes["replay_cursor"] = replayCursor
					changes["delivered_before_drop"] = len(ev)
					changes["count"] = 0
					changes["events"] = []map[string]any{}
					changes["recovery"] = map[string]any{
						"tool": "list_changes", "since": replayCursor,
						"reason": "overall response budget dropped delivered events; replay from the original cursor",
					}
					tr.drop("changes.events", len(ev))
					requireResource("changes:"+replayCursor, "list_changes since "+replayCursor+" to replay every event")
					return true
				}
				if list, ok := cpOut["tests"].([]map[string]any); ok && len(list) > 0 {
					cpOut["tests"] = []map[string]any{}
					tr.drop("checkpoint.tests", len(list))
					cpReq("get_doc " + cpDocID + " include_content=true for all tests")
					return true
				}
				if list, ok := cpOut["verification"].([]map[string]any); ok && len(list) > 0 {
					cpOut["verification"] = []map[string]any{}
					tr.drop("checkpoint.verification", len(list))
					cpReq("get_doc " + cpDocID + " include_content=true for all evidence")
					return true
				}
				if fetched, ok := planOut["fetched"].(map[string]any); ok {
					if _, has := fetched["content"]; has {
						delete(fetched, "content")
						fetched["content_omitted"] = "overall response budget"
						res := asString(fetched["doc_id"])
						if res == "" {
							res = asString(fetched["ref"])
						}
						planReq(res, "get_doc "+res+" include_content=true for the full plan")
						return true
					}
				}
				if v, _ := taskOut["summary"].(string); v != "" {
					taskOut["summary"] = ""
					tr.drop("task.summary", 1)
					taskReq("get_task " + id + " for the full task payload")
					return true
				}
				if v, _ := taskOut["current_step"].(string); v != "" {
					taskOut["current_step"] = ""
					tr.drop("task.current_step", 1)
					taskReq("get_task " + id + " for the full task payload")
					return true
				}
				tighten := func(m map[string]any, key, label string, limit int) bool {
					if m == nil {
						return false
					}
					v, ok := m[key].(string)
					if !ok {
						return false
					}
					base := strings.TrimSuffix(v, "... [truncated]")
					if len([]rune(base)) <= limit {
						return false
					}
					m[key] = string([]rune(base)[:limit]) + "... [truncated]"
					tr.drop(label, 1)
					return true
				}
				for _, limit := range []int{120, 60} {
					cpChanged, taskChanged := false, false
					for _, k := range []string{"summary", "current_step", "next_action", "resolution", "superseded_by"} {
						cpChanged = tighten(cpOut, k, "checkpoint."+k, limit) || cpChanged
					}
					if b, ok := cpOut["blocker"].(map[string]any); ok {
						cpChanged = tighten(b, "summary", "checkpoint.blocker.summary", limit) || cpChanged
					}
					for _, k := range []string{"title", "next_action", "status_reason"} {
						taskChanged = tighten(taskOut, k, "task."+k, limit) || taskChanged
					}
					if b, ok := taskOut["blocker"].(map[string]any); ok {
						for _, k := range []string{"summary", "code", "ref"} {
							taskChanged = tighten(b, k, "task.blocker."+k, limit) || taskChanged
						}
					}
					if cons, ok := taskOut["constraints"].(map[string]any); ok {
						for _, k := range []string{"scope", "acceptance"} {
							taskChanged = tighten(cons, k, "task.constraints."+k, limit) || taskChanged
						}
					}
					if cpChanged {
						cpReq("get_doc " + cpDocID + " include_content=true for the full checkpoint")
					}
					if taskChanged {
						taskReq("get_task " + id + " for the full task payload")
					}
					if cpChanged || taskChanged {
						return true
					}
				}
				return false
			}

			for i := 0; i < 14; i++ {
				finalize()
				raw, err := json.Marshal(resp)
				if err != nil {
					return nil, err
				}
				if len(raw) <= maxBytes {
					return resp, nil
				}
				if !reduce() {
					break
				}
				tr.overall = true
			}
			finalize()
			if raw, err := json.Marshal(resp); err == nil && len(raw) <= maxBytes {
				return resp, nil
			}

			// Essential fields cannot fit: return a bounded explicit fallback
			// that keeps canonical IDs, plan references, blockers, the original
			// replay cursor and the exact follow-up calls, or fail rather than
			// imply a complete context.
			cpStatus, cpNext, cpDoc := "", "", ""
			var cpBlocker *DashboardBlocker
			if latest != nil {
				cpStatus, cpNext, cpDoc = latest.Status, latest.NextAction, latest.DocID
				cpBlocker = latest.Blocker
			}
			reqSeen := map[string]bool{}
			required := []string{}
			requiredDropped := 0
			add := func(msg string) {
				// Commands carry identifiers; a truncated command is worse
				// than a shorter list, so keep each one complete and dedupe
				// bare/explanatory variants by resource.
				var dropped bool
				required, dropped = appendRequiredCommand(required, reqSeen, msg, 8)
				if dropped {
					requiredDropped++
				}
			}
			add("get_task " + id)
			if cpDoc != "" {
				add("get_doc " + cpDoc + " include_content=true")
			}
			add("list_changes since " + replayCursor)
			for _, r := range tr.required {
				add(r)
			}
			fallbackBlocker := func(b *DashboardBlocker, limit int) map[string]any {
				if b == nil {
					return nil
				}
				out := map[string]any{"summary": runePrefix(b.Summary, limit)}
				// code/ref are identifiers: include them whole or omit them,
				// never as a truncated prefix.
				if b.Code != "" && len([]rune(b.Code)) <= limit {
					out["code"] = b.Code
				}
				if b.Ref != "" && len([]rune(b.Ref)) <= limit {
					out["ref"] = b.Ref
				}
				return out
			}
			planRefsDropped := len(planRefsAll) - len(planRefs)
			buildFallback := func(limit, refLimit int) map[string]any {
				taskFB := map[string]any{
					"id": view.ID, "status": view.Status,
					"next_action": runePrefix(view.NextAction, limit),
				}
				// task.plan is an identifier: include it whole when it fits,
				// otherwise rely on plans.refs and the required get_task read.
				if p := view.Plan; p != "" && len([]rune(p)) <= limit {
					taskFB["plan"] = p
				}
				if b := fallbackBlocker(view.Blocker, limit); b != nil {
					taskFB["blocker"] = b
				}
				cpFB := map[string]any{
					"present": latest != nil, "doc_id": cpDoc, "status": cpStatus,
					"next_action": runePrefix(cpNext, limit),
					"blocker":     fallbackBlocker(cpBlocker, limit),
					"fresh":       false, "fresh_uncertain": true,
				}
				fb := map[string]any{
					"schema": "tracker.resume/v1", "generated_at": now, "incomplete": true,
					"workspace": requestWorkspace(ctx).name,
					"task":      taskFB, "checkpoint": cpFB,
					"changes": map[string]any{
						"next_cursor": replayCursor, "replay_cursor": replayCursor,
						"scanned": scanned, "has_more": hasMore,
						"recovery": map[string]any{"tool": "list_changes", "since": replayCursor},
					},
					"truncation": map[string]any{
						"overall_applied": true, "max_bytes": maxBytes,
						"required_retrieval":              required,
						"required_retrieval_dropped":      tr.requiredDropped + requiredDropped,
						"required_retrieval_complete":     tr.requiredDropped+requiredDropped == 0,
						"do_not_act_until_required_reads": true,
						"incomplete":                      true,
					},
				}
				if tr.requiredDropped+requiredDropped > 0 {
					tm := fb["truncation"].(map[string]any)
					tm["required_retrieval_incomplete"] = true
					tm["restart_recovery"] = resumeRestartCommands(id, cpDoc, replayCursor)
				}
				if len(planRefs) > 0 {
					refs := make([]map[string]any, 0, refLimit)
					for i, ref := range planRefs {
						if i >= refLimit {
							break
						}
						raw, _ := ref["ref"].(string)
						refs = append(refs, map[string]any{
							"ref": raw, "source": ref["source"],
						})
					}
					plansFB := map[string]any{"refs": refs}
					if d := planRefsDropped + len(planRefs) - len(refs); d > 0 {
						plansFB["refs_dropped"] = d
					}
					fb["plans"] = plansFB
				} else if planRefsDropped > 0 {
					fb["plans"] = map[string]any{"refs": []map[string]any{}, "refs_dropped": planRefsDropped}
				}
				return fb
			}
			refCaps := []int{len(planRefs)}
			for _, c := range []int{5, 3, 1, 0} {
				if c < len(planRefs) {
					refCaps = append(refCaps, c)
				}
			}
			for _, refCap := range refCaps {
				for _, limit := range []int{40, 20, 10, 0} {
					fb := buildFallback(limit, refCap)
					raw, err := json.Marshal(fb)
					if err != nil {
						return nil, err
					}
					if len(raw) <= maxBytes {
						return fb, nil
					}
				}
			}
			return nil, fmt.Errorf("resume context for %s cannot fit max_bytes=%d; use get_task %s and get_doc %s", id, maxBytes, id, cpDoc)
		},
	},
	"enqueue_task": {
		desc:     "Create a task in the shared work queue.",
		mutating: true,
		schema:   obj([]string{"title"}, map[string]any{"title": pStr, "payload": pObj}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			task, err := s.store.CreateTask(ctx, a.str("title"), a.raw("payload"), actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"task": task}, nil
		},
	},
	"claim_task": {
		desc:     "Atomically claim a task: pass id to claim that specific task, or omit it for the next claimable one FIFO (no two agents get the same task; expired claims are re-claimable). Returns {claimed:false} when nothing is claimable.",
		mutating: true,
		schema:   obj(nil, map[string]any{"id": pStr}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			var task *Task
			var err error
			if id := a.str("id"); id != "" {
				task, err = s.store.ClaimTask(ctx, id, actor, s.cfg.TaskClaimTTL)
			} else {
				task, err = s.store.ClaimNextTask(ctx, actor, s.cfg.TaskClaimTTL)
				if errors.Is(err, ErrNotFound) {
					return map[string]any{"claimed": false, "task": nil}, nil
				}
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"claimed": true, "task": task}, nil
		},
	},
	"complete_task": {
		desc:     "Mark a task done|failed with an optional result. Caller must be the current claimant.",
		mutating: true,
		schema: obj([]string{"id"}, map[string]any{"id": pStr,
			"status": map[string]any{"type": "string", "enum": []string{"done", "failed"}}, "result": pObj}),
		fn: func(ctx context.Context, s *Server, actor string, a targs) (any, error) {
			status := a.str("status")
			if status == "" {
				status = "done"
			}
			task, err := s.store.CompleteTask(ctx, a.str("id"), status, a.raw("result"), actor)
			if err != nil {
				return nil, err
			}
			return map[string]any{"task": task}, nil
		},
	},
	"list_actors": {
		desc:   "List entities (agents/humans) that have acted on the store, with last_seen and action_count.",
		schema: obj(nil, map[string]any{}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			actors, err := s.store.ListActors(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"actors": actors, "count": len(actors)}, nil
		},
	},
	"actor_activity": {
		desc:   "An entity's most recent document writes, from the revision log.",
		schema: obj([]string{"name"}, map[string]any{"name": pStr, "limit": pInt}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			limit := a.num("limit", 50)
			if limit <= 0 || limit > 500 {
				limit = 50
			}
			items, err := s.store.ActorActivity(ctx, a.str("name"), limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"activity": items, "count": len(items)}, nil
		},
	},
	"list_changes": {
		desc: `List change events in sequence. since is the exclusive cursor (<workspace>:<kindshash>:<xact_id>:<id>); kind filters by event types (e.g. doc_created, doc_updated, task_completed). Returns {count, events, next_cursor}.`,
		schema: obj(nil, map[string]any{
			"since": pStr,
			"kind":  map[string]any{"type": "array", "items": pStr, "description": "Filter by event kinds (e.g. doc_created, task_enqueued)"},
			"limit": pInt,
		}),
		fn: func(ctx context.Context, s *Server, _ string, a targs) (any, error) {
			since := a.str("since")
			limit := a.num("limit", 100)
			var rawKinds []string
			if raw, ok := a["kind"].([]any); ok {
				for _, v := range raw {
					if str, ok := v.(string); ok && str != "" {
						rawKinds = append(rawKinds, str)
					}
				}
			} else if str := a.str("kind"); str != "" {
				rawKinds = append(rawKinds, str)
			}
			kinds := normalizeKinds(rawKinds)
			events, nextCursor, err := s.store.ListEvents(ctx, since, kinds, limit)
			if err != nil {
				return nil, err
			}
			if events == nil {
				events = []Event{}
			}
			return map[string]any{
				"count":       len(events),
				"events":      events,
				"next_cursor": nextCursor,
			}, nil
		},
	},
}
