package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/ingest"
	"github.com/kirhgoff/mind-the-gap/internal/project"
	"github.com/kirhgoff/mind-the-gap/internal/store"
)

type Engine struct {
	cfg        config.Config
	store      *store.Store
	pipeline   *ingest.Pipeline
	projectDir string
	noSync     bool
	syncMu     sync.Mutex
	lastSync   time.Time
}

func NewEngine(cfg config.Config, st *store.Store, pipe *ingest.Pipeline, projectDir string, noSync bool) *Engine {
	return &Engine{cfg: cfg, store: st, pipeline: pipe, projectDir: projectDir, noSync: noSync}
}

func (e *Engine) EnsureFresh(ctx context.Context) {
	if e.noSync || e.pipeline == nil {
		return
	}
	e.syncMu.Lock()
	if time.Since(e.lastSync) < 10*time.Second {
		e.syncMu.Unlock()
		return
	}
	e.lastSync = time.Now()
	e.syncMu.Unlock()
	_, _ = e.pipeline.Sync(ctx, ingest.SyncOptions{Budget: 1500 * time.Millisecond})
}

type ListRequest struct {
	Project          string   `json:"project,omitempty" jsonschema:"Project key, short name, path, or 'current'"`
	Harness          []string `json:"harness,omitempty" jsonschema:"Filter by harness (claude, codex, cursor)"`
	Since            string   `json:"since,omitempty" jsonschema:"Start date (ISO-8601 or relative like 7d, 2w, 24h)"`
	Until            string   `json:"until,omitempty" jsonschema:"End date (ISO-8601 or relative)"`
	Branch           string   `json:"branch,omitempty" jsonschema:"Git branch substring"`
	Jira             string   `json:"jira,omitempty" jsonschema:"Jira/Linear ticket key (e.g. ENG-1042)"`
	File             string   `json:"file,omitempty" jsonschema:"File path substring or suffix"`
	Text             string   `json:"text,omitempty" jsonschema:"Full-text query across session titles, first prompts, and last answers"`
	IncludeSubagents bool     `json:"include_subagents,omitempty" jsonschema:"Include subagent sessions (default false)"`
	Limit            int      `json:"limit,omitempty" jsonschema:"Max sessions to return (default 20, max 100)"`
	Offset           int      `json:"offset,omitempty" jsonschema:"Pagination offset"`
}

type SessionItem struct {
	ID          string `json:"id"`
	Harness     string `json:"harness"`
	Project     string `json:"project,omitempty"`
	Branch      string `json:"branch,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	EndedAt     string `json:"ended_at,omitempty"`
	NTurns      int64  `json:"n_turns"`
	Title       string `json:"title,omitempty"`
	FirstPrompt string `json:"first_prompt,omitempty"`
	JiraKeys    string `json:"jira_keys,omitempty"`
	PRURLs      string `json:"pr_urls,omitempty"`
	ParentID    string `json:"parent_id,omitempty"`
	NSubagents  int64  `json:"n_subagents,omitempty"`
}

type ListResult struct {
	Sessions []SessionItem `json:"sessions"`
	Total    int           `json:"total"`
}

func (e *Engine) SessionsList(ctx context.Context, req ListRequest) (ListResult, error) {
	e.EnsureFresh(ctx)
	limit := clamp(req.Limit, 20, 100)
	where, args, err := e.buildSessionFilters(ctx, req.Project, req.Harness, req.Since, req.Until, req.IncludeSubagents)
	if err != nil {
		return ListResult{}, err
	}
	if req.Branch != "" {
		where, args = append(where, "s.git_branch LIKE ?"), append(args, "%"+req.Branch+"%")
	}
	if req.Jira != "" {
		where = append(where, "EXISTS (SELECT 1 FROM entities en WHERE en.session_id = s.id AND en.kind = 'jira' AND en.value = ?)")
		args = append(args, strings.ToUpper(strings.TrimSpace(req.Jira)))
	}
	if req.File != "" {
		pat := "%" + req.File + "%"
		where = append(where, "EXISTS (SELECT 1 FROM files_touched ft WHERE ft.session_id = s.id AND (ft.repo_rel_path LIKE ? OR ft.abs_path LIKE ?))")
		args = append(args, pat, pat)
	}

	from := "FROM sessions s"
	if fq := PlainToFTS(req.Text); fq != "" {
		from = "FROM sessions_fts JOIN sessions s ON s.pk = sessions_fts.rowid"
		where, args = append(where, "sessions_fts MATCH ?"), append(args, fq)
	}

	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := e.store.Reader().QueryRowContext(ctx, "SELECT count(*) "+from+" WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return ListResult{}, err
	}

	rows, err := e.store.Reader().QueryContext(ctx,
		`SELECT s.id, s.harness, COALESCE(s.project_key,''), COALESCE(s.git_branch,''),
		        COALESCE(s.started_at,''), COALESCE(s.ended_at,''), s.n_turns,
		        COALESCE(s.title,''), COALESCE(substr(s.first_prompt,1,160),''),
		        COALESCE(s.jira_keys,''), COALESCE(s.pr_urls,''), COALESCE(s.parent_id,''),
		        (SELECT count(*) FROM sessions c WHERE c.parent_id = s.id)
		 `+from+` WHERE `+whereSQL+`
		 ORDER BY COALESCE(s.started_at, s.ended_at) IS NULL, COALESCE(s.started_at, s.ended_at) DESC, s.updated_at DESC
		 LIMIT ? OFFSET ?`,
		append(append([]any{}, args...), limit, req.Offset)...,
	)
	if err != nil {
		return ListResult{}, err
	}
	defer rows.Close()

	res := ListResult{Sessions: make([]SessionItem, 0), Total: total}
	for rows.Next() {
		var s SessionItem
		if err := rows.Scan(&s.ID, &s.Harness, &s.Project, &s.Branch, &s.StartedAt, &s.EndedAt, &s.NTurns, &s.Title, &s.FirstPrompt, &s.JiraKeys, &s.PRURLs, &s.ParentID, &s.NSubagents); err != nil {
			return ListResult{}, err
		}
		res.Sessions = append(res.Sessions, s)
	}
	return res, rows.Err()
}

type SearchRequest struct {
	Query            string   `json:"query" jsonschema:"Search query"`
	Mode             string   `json:"mode,omitempty" jsonschema:"plain (default, safe quoting) or fts (raw SQLite FTS5 syntax)"`
	Project          string   `json:"project,omitempty" jsonschema:"Project key, short name, path, or 'current'"`
	Harness          []string `json:"harness,omitempty" jsonschema:"Filter by harness"`
	Since            string   `json:"since,omitempty" jsonschema:"Start date (ISO-8601 or relative like 7d)"`
	Until            string   `json:"until,omitempty" jsonschema:"End date"`
	SessionID        string   `json:"session_id,omitempty" jsonschema:"Restrict to one session"`
	Kinds            []string `json:"kinds,omitempty" jsonschema:"Event kinds (default: user, assistant, summary, system; opt-in: tool_call, tool_result, thinking)"`
	Tool             string   `json:"tool,omitempty" jsonschema:"Restrict to a specific tool name"`
	IncludeSubagents *bool    `json:"include_subagents,omitempty" jsonschema:"Include subagents (default true)"`
	GroupBySession   *bool    `json:"group_by_session,omitempty" jsonschema:"Cap hits per session (default true)"`
	PerSession       int      `json:"per_session,omitempty" jsonschema:"Max hits per session when grouped (default 3)"`
	Order            string   `json:"order,omitempty" jsonschema:"rank (default, bm25) or recent"`
	Limit            int      `json:"limit,omitempty" jsonschema:"Max hits to return (default 15, max 50)"`
	SnippetTokens    int      `json:"snippet_tokens,omitempty" jsonschema:"Snippet window size in tokens (default 24)"`
}

type SearchHit struct {
	SessionID    string  `json:"session_id"`
	SessionTitle string  `json:"session_title,omitempty"`
	Project      string  `json:"project,omitempty"`
	Seq          int64   `json:"seq"`
	Turn         int64   `json:"turn"`
	TS           string  `json:"ts,omitempty"`
	Kind         string  `json:"kind"`
	ToolName     string  `json:"tool_name,omitempty"`
	Snippet      string  `json:"snippet"`
	Score        float64 `json:"score"`
}

type SearchResult struct {
	Hits      []SearchHit `json:"hits"`
	TotalHits int         `json:"total_hits"`
}

func (e *Engine) SessionsSearch(ctx context.Context, req SearchRequest) (SearchResult, error) {
	e.EnsureFresh(ctx)
	if strings.TrimSpace(req.Query) == "" {
		return SearchResult{}, errors.New("query is required")
	}

	ftsQuery := req.Query
	if !strings.EqualFold(strings.TrimSpace(req.Mode), "fts") {
		if ftsQuery = PlainToFTS(req.Query); ftsQuery == "" {
			return SearchResult{Hits: []SearchHit{}}, nil
		}
	}

	kinds := req.Kinds
	if len(kinds) == 0 {
		kinds = []string{"user", "assistant", "summary", "system"}
		if req.Tool != "" {
			kinds = append(kinds, "tool_call", "tool_result")
		}
	}
	limit := clamp(req.Limit, 15, 50)
	perSession := clamp(req.PerSession, 3, 20)
	if req.GroupBySession != nil && !*req.GroupBySession {
		perSession = limit
	}
	snippetTokens := clamp(req.SnippetTokens, 24, 64)
	includeSub := req.IncludeSubagents == nil || *req.IncludeSubagents

	sessWhere, sessArgs, err := e.buildSessionFilters(ctx, req.Project, req.Harness, req.Since, req.Until, includeSub)
	if err != nil {
		return SearchResult{}, err
	}
	where := append([]string{"events_fts MATCH ?", "e.kind IN (" + placeholders(len(kinds)) + ")"}, sessWhere...)
	args := []any{ftsQuery}
	for _, k := range kinds {
		args = append(args, k)
	}
	args = append(args, sessArgs...)

	if req.SessionID != "" {
		sid, err := e.resolveSessionID(ctx, req.SessionID)
		if err != nil {
			return SearchResult{}, err
		}
		where, args = append(where, "e.session_id = ?"), append(args, sid)
	}
	if req.Tool != "" {
		where, args = append(where, "e.tool_name = ?"), append(args, req.Tool)
	}

	whereSQL := strings.Join(where, " AND ")
	var totalHits int
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM events_fts JOIN events e ON e.id = events_fts.rowid JOIN sessions s ON s.id = e.session_id WHERE `+whereSQL, args...,
	).Scan(&totalHits); err != nil {
		return SearchResult{}, err
	}

	orderExpr := "score ASC, ts_sort DESC"
	if strings.EqualFold(req.Order, "recent") {
		orderExpr = "ts_sort DESC, score ASC"
	}

	q := fmt.Sprintf(`
		WITH matched AS (
			SELECT e.session_id, COALESCE(s.title, substr(s.first_prompt,1,80), '') AS session_title,
			       COALESCE(s.project_key,'') AS project_key, e.seq, e.turn, COALESCE(e.ts,'') AS ts,
			       COALESCE(e.ts, s.started_at, '') AS ts_sort, e.kind, COALESCE(e.tool_name,'') AS tool_name,
			       snippet(events_fts, 0, '«', '»', '…', %d) AS snip, bm25(events_fts) AS score
			FROM events_fts JOIN events e ON e.id = events_fts.rowid JOIN sessions s ON s.id = e.session_id
			WHERE %s
		),
		ranked AS (SELECT *, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY %s) AS rn FROM matched)
		SELECT session_id, session_title, project_key, seq, turn, ts, kind, tool_name, snip, score
		FROM ranked WHERE rn <= ? ORDER BY %s LIMIT ?`, snippetTokens, whereSQL, orderExpr, orderExpr)

	rows, err := e.store.Reader().QueryContext(ctx, q, append(append([]any{}, args...), perSession, limit)...)
	if err != nil {
		return SearchResult{}, err
	}
	defer rows.Close()

	res := SearchResult{Hits: make([]SearchHit, 0), TotalHits: totalHits}
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.SessionID, &h.SessionTitle, &h.Project, &h.Seq, &h.Turn, &h.TS, &h.Kind, &h.ToolName, &h.Snippet, &h.Score); err != nil {
			return SearchResult{}, err
		}
		res.Hits = append(res.Hits, h)
	}
	return res, rows.Err()
}

type ReadRequest struct {
	SessionID  string   `json:"session_id" jsonschema:"Session ID or unambiguous prefix"`
	FromSeq    *int64   `json:"from_seq,omitempty" jsonschema:"Inclusive start seq"`
	ToSeq      *int64   `json:"to_seq,omitempty" jsonschema:"Inclusive end seq"`
	AroundSeq  *int64   `json:"around_seq,omitempty" jsonschema:"Center seq to read context around"`
	Context    int      `json:"context,omitempty" jsonschema:"Events before and after around_seq (default 6)"`
	Turn       *int64   `json:"turn,omitempty" jsonschema:"Read a specific turn number"`
	Kinds      []string `json:"kinds,omitempty" jsonschema:"Event kinds (default: all except meta)"`
	ToolBodies string   `json:"tool_bodies,omitempty" jsonschema:"full, truncate (default), or omit"`
	Full       bool     `json:"full,omitempty" jsonschema:"Load overflow full body when truncated"`
	MaxChars   int      `json:"max_chars,omitempty" jsonschema:"Character budget (default 12000)"`
}

type ReadSessionMeta struct {
	ID            string `json:"id"`
	Harness       string `json:"harness"`
	NativeID      string `json:"native_id"`
	Project       string `json:"project,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
	Model         string `json:"model,omitempty"`
	Title         string `json:"title,omitempty"`
	StartedAt     string `json:"started_at,omitempty"`
	EndedAt       string `json:"ended_at,omitempty"`
	ParentID      string `json:"parent_id,omitempty"`
	AgentLabel    string `json:"agent_label,omitempty"`
	NTurns        int64  `json:"n_turns"`
	NEvents       int64  `json:"n_events"`
	ResumeCommand string `json:"resume_command,omitempty"`
}

type ReadEvent struct {
	Seq          int64  `json:"seq"`
	Turn         int64  `json:"turn"`
	TS           string `json:"ts,omitempty"`
	Kind         string `json:"kind"`
	Subkind      string `json:"subkind,omitempty"`
	Role         string `json:"role,omitempty"`
	ToolName     string `json:"tool_name,omitempty"`
	ToolHeadline string `json:"tool_headline,omitempty"`
	IsError      bool   `json:"is_error,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	Body         string `json:"body"`
}

type ReadResult struct {
	Session     ReadSessionMeta `json:"session"`
	Events      []ReadEvent     `json:"events"`
	NextFromSeq *int64          `json:"next_from_seq,omitempty"`
}

func (e *Engine) SessionsRead(ctx context.Context, req ReadRequest) (ReadResult, error) {
	e.EnsureFresh(ctx)
	sid, err := e.resolveSessionID(ctx, req.SessionID)
	if err != nil {
		return ReadResult{}, err
	}

	var meta ReadSessionMeta
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT id, harness, native_id, COALESCE(project_key,''), COALESCE(git_branch,''), COALESCE(cwd,''), COALESCE(model,''),
		        COALESCE(title,''), COALESCE(started_at,''), COALESCE(ended_at,''), COALESCE(parent_id,''), COALESCE(agent_label,''), n_turns, n_events
		 FROM sessions WHERE id = ?`, sid,
	).Scan(&meta.ID, &meta.Harness, &meta.NativeID, &meta.Project, &meta.Branch, &meta.Cwd, &meta.Model, &meta.Title, &meta.StartedAt, &meta.EndedAt, &meta.ParentID, &meta.AgentLabel, &meta.NTurns, &meta.NEvents); err != nil {
		return ReadResult{}, err
	}
	if meta.Harness == "claude" {
		meta.ResumeCommand = "claude --resume " + meta.NativeID
	} else if meta.Harness == "codex" {
		meta.ResumeCommand = "codex resume " + meta.NativeID
	}

	where, args := []string{"e.session_id = ?"}, []any{sid}
	if req.Turn != nil {
		where, args = append(where, "e.turn = ?"), append(args, *req.Turn)
	} else if req.AroundSeq != nil {
		c := int64(clamp(req.Context, 6, 100))
		where, args = append(where, "e.seq BETWEEN ? AND ?"), append(args, max(int64(0), *req.AroundSeq-c), *req.AroundSeq+c)
	} else {
		if req.FromSeq != nil {
			where, args = append(where, "e.seq >= ?"), append(args, *req.FromSeq)
		}
		if req.ToSeq != nil {
			where, args = append(where, "e.seq <= ?"), append(args, *req.ToSeq)
		}
	}
	if len(req.Kinds) > 0 {
		where = append(where, "e.kind IN ("+placeholders(len(req.Kinds))+")")
		for _, k := range req.Kinds {
			args = append(args, k)
		}
	} else {
		where = append(where, "e.kind != 'meta'")
	}

	bodyExpr, joinOverflow := "e.body", ""
	if req.Full {
		bodyExpr, joinOverflow = "COALESCE(eo.full_body, e.body)", "LEFT JOIN event_overflow eo ON eo.event_id = e.id"
	}

	rows, err := e.store.Reader().QueryContext(ctx,
		`SELECT e.seq, e.turn, COALESCE(e.ts,''), e.kind, COALESCE(e.subkind,''), COALESCE(e.role,''),
		        COALESCE(e.tool_name,''), COALESCE(e.tool_headline,''), e.is_error, e.truncated, `+bodyExpr+`
		 FROM events e `+joinOverflow+` WHERE `+strings.Join(where, " AND ")+` ORDER BY e.seq ASC`, args...,
	)
	if err != nil {
		return ReadResult{}, err
	}
	defer rows.Close()

	maxChars := req.MaxChars
	if maxChars <= 0 {
		maxChars = 12000
	}
	toolMode := strings.ToLower(strings.TrimSpace(req.ToolBodies))
	if toolMode == "" {
		toolMode = "truncate"
	}

	res := ReadResult{Session: meta, Events: make([]ReadEvent, 0)}
	usedChars := 0
	for rows.Next() {
		var ev ReadEvent
		var isErr, trunc int
		if err := rows.Scan(&ev.Seq, &ev.Turn, &ev.TS, &ev.Kind, &ev.Subkind, &ev.Role, &ev.ToolName, &ev.ToolHeadline, &isErr, &trunc, &ev.Body); err != nil {
			return ReadResult{}, err
		}
		ev.IsError, ev.Truncated = isErr == 1, trunc == 1
		if !req.Full && (ev.Kind == "tool_call" || ev.Kind == "tool_result") {
			if toolMode == "omit" {
				ev.Body = ev.ToolHeadline
			} else if toolMode == "truncate" && len(ev.Body) > 600 {
				ev.Body = ev.Body[:600] + "… [tool_bodies=full to expand]"
			}
		}
		if len(res.Events) > 0 && usedChars+len(ev.Body) > maxChars {
			next := ev.Seq
			res.NextFromSeq = &next
			break
		}
		usedChars += len(ev.Body)
		res.Events = append(res.Events, ev)
	}
	return res, rows.Err()
}

func (e *Engine) SessionsQuery(ctx context.Context, req SQLRequest) (SQLResult, error) {
	e.EnsureFresh(ctx)
	return RunReadOnlySQL(ctx, e.store.Reader(), req)
}

type DescribeRequest struct {
	Table string `json:"table,omitempty" jsonschema:"Optional specific table or view name"`
}
type HarnessStat struct {
	Harness  string `json:"harness"`
	Sessions int64  `json:"sessions"`
	MinDate  string `json:"min_date,omitempty"`
	MaxDate  string `json:"max_date,omitempty"`
}
type ProjectStat struct {
	ProjectKey  string `json:"project_key"`
	DisplayName string `json:"display_name"`
	Sessions    int64  `json:"sessions"`
}
type DescribeResult struct {
	DBPath     string            `json:"db_path"`
	LastSyncAt string            `json:"last_sync_at,omitempty"`
	Timezone   string            `json:"timezone"`
	Harnesses  []HarnessStat     `json:"harnesses"`
	Projects   []ProjectStat     `json:"projects"`
	EventKinds map[string]int64  `json:"event_kinds"`
	Schema     map[string]string `json:"schema"`
}

func (e *Engine) Describe(ctx context.Context, req DescribeRequest) (DescribeResult, error) {
	e.EnsureFresh(ctx)
	lastSync, _ := e.store.GetMeta(ctx, "last_sync_at")
	res := DescribeResult{
		DBPath: e.store.DBPath(), LastSyncAt: lastSync, Timezone: time.Now().Location().String(),
		EventKinds: map[string]int64{}, Schema: map[string]string{},
	}
	if rows, err := e.store.Reader().QueryContext(ctx, `SELECT harness, count(*), COALESCE(min(started_at),''), COALESCE(max(started_at),'') FROM sessions GROUP BY harness ORDER BY count(*) DESC`); err == nil {
		for rows.Next() {
			var h HarnessStat
			if rows.Scan(&h.Harness, &h.Sessions, &h.MinDate, &h.MaxDate) == nil {
				res.Harnesses = append(res.Harnesses, h)
			}
		}
		_ = rows.Close()
	}
	if rows, err := e.store.Reader().QueryContext(ctx, `SELECT p.project_key, p.display_name, count(s.id) FROM projects p LEFT JOIN sessions s ON s.project_key = p.project_key AND s.depth = 0 GROUP BY p.project_key ORDER BY count(s.id) DESC LIMIT 30`); err == nil {
		for rows.Next() {
			var p ProjectStat
			if rows.Scan(&p.ProjectKey, &p.DisplayName, &p.Sessions) == nil {
				res.Projects = append(res.Projects, p)
			}
		}
		_ = rows.Close()
	}
	if rows, err := e.store.Reader().QueryContext(ctx, `SELECT kind, count(*) FROM events GROUP BY kind`); err == nil {
		for rows.Next() {
			var k string
			var c int64
			if rows.Scan(&k, &c) == nil {
				res.EventKinds[k] = c
			}
		}
		_ = rows.Close()
	}
	schemaQ, sArgs := `SELECT name, COALESCE(sql,'') FROM sqlite_master WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%_fts_%'`, []any(nil)
	if req.Table != "" {
		schemaQ += ` AND name = ?`
		sArgs = []any{req.Table}
	}
	if rows, err := e.store.Reader().QueryContext(ctx, schemaQ+` ORDER BY name`, sArgs...); err == nil {
		for rows.Next() {
			var name, ddl string
			if rows.Scan(&name, &ddl) == nil && ddl != "" {
				res.Schema[name] = ddl
			}
		}
		_ = rows.Close()
	}
	return res, nil
}

func (e *Engine) buildSessionFilters(ctx context.Context, proj string, harnesses []string, since, until string, includeSub bool) ([]string, []any, error) {
	where := []string{"1=1"}
	var args []any
	if !includeSub {
		where = append(where, "s.depth = 0", "COALESCE(s.agent_type,'') != 'guardian'")
	}
	if proj != "" {
		pk, err := e.resolveProjectFilter(ctx, proj)
		if err != nil {
			return nil, nil, err
		}
		where, args = append(where, "s.project_key = ?"), append(args, pk)
	}
	if len(harnesses) > 0 {
		where = append(where, "s.harness IN ("+placeholders(len(harnesses))+")")
		for _, h := range harnesses {
			args = append(args, strings.ToLower(strings.TrimSpace(h)))
		}
	}
	if since != "" {
		t, err := ParseTimeBound(since)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid since %q: %w", since, err)
		}
		where, args = append(where, "COALESCE(s.ended_at, s.started_at) >= ?"), append(args, t.UTC().Format(time.RFC3339))
	}
	if until != "" {
		t, err := ParseTimeBound(until)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid until %q: %w", until, err)
		}
		where, args = append(where, "COALESCE(s.started_at, s.ended_at) <= ?"), append(args, t.UTC().Format(time.RFC3339))
	}
	return where, args, nil
}

func (e *Engine) resolveProjectFilter(ctx context.Context, raw string) (string, error) {
	if raw == "current" {
		dir := e.projectDir
		if dir == "" || strings.Contains(dir, "${") {
			dir, _ = os.Getwd()
		}
		if info := project.NewResolver(e.cfg.Projects).Resolve(dir, ""); info.ProjectKey != "" {
			return info.ProjectKey, nil
		}
		return "path:" + filepath.Clean(dir), nil
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~") {
		if info := project.NewResolver(e.cfg.Projects).Resolve(config.ExpandHome(raw), ""); info.ProjectKey != "" {
			return info.ProjectKey, nil
		}
	}
	var key string
	if e.store.Reader().QueryRowContext(ctx, `SELECT project_key FROM projects WHERE project_key = ? OR lower(display_name) = lower(?) LIMIT 1`, raw, raw).Scan(&key) == nil {
		return key, nil
	}
	if e.store.Reader().QueryRowContext(ctx, `SELECT project_key FROM projects WHERE lower(project_key) LIKE ? ORDER BY length(project_key) ASC LIMIT 1`, "%"+strings.ToLower(raw)+"%").Scan(&key) == nil {
		return key, nil
	}
	return raw, nil
}

func (e *Engine) resolveSessionID(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("session_id is required")
	}
	var exact string
	if e.store.Reader().QueryRowContext(ctx, `SELECT id FROM sessions WHERE id = ?`, raw).Scan(&exact) == nil {
		return exact, nil
	}
	rows, err := e.store.Reader().QueryContext(ctx, `SELECT id FROM sessions WHERE id LIKE ? OR native_id LIKE ? LIMIT 5`, raw+"%", raw+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matches []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			matches = append(matches, id)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("session not found: %s", raw)
	}
	return "", fmt.Errorf("ambiguous session prefix %q matches: %s", raw, strings.Join(matches, ", "))
}

func PlainToFTS(q string) string {
	var parts []string
	for _, tok := range strings.Fields(q) {
		if tok = strings.Trim(tok, `"'`); tok != "" {
			parts = append(parts, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`)
		}
	}
	return strings.Join(parts, " ")
}

func ParseTimeBound(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	now := time.Now().UTC()
	if len(s) >= 2 {
		if n, err := strconv.Atoi(s[:len(s)-1]); err == nil && n > 0 {
			switch s[len(s)-1] {
			case 'h':
				return now.Add(-time.Duration(n) * time.Hour), nil
			case 'd':
				return now.AddDate(0, 0, -n), nil
			case 'w':
				return now.AddDate(0, 0, -n*7), nil
			case 'm':
				return now.AddDate(0, -n, 0), nil
			}
		}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("expected ISO-8601 date or relative duration (e.g. 7d, 2w, 24h)")
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func clamp(v, def, maxV int) int {
	if v <= 0 {
		return def
	}
	return min(v, maxV)
}
