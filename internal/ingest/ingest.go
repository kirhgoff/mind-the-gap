package ingest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/adapter/claude"
	"github.com/kirhgoff/mind-the-gap/internal/adapter/codex"
	"github.com/kirhgoff/mind-the-gap/internal/adapter/cursor"
	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/extract"
	"github.com/kirhgoff/mind-the-gap/internal/model"
	"github.com/kirhgoff/mind-the-gap/internal/project"
	"github.com/kirhgoff/mind-the-gap/internal/redact"
	"github.com/kirhgoff/mind-the-gap/internal/store"
)

type SyncOptions struct {
	Full      bool
	Harnesses []string
	Since     time.Time
	Budget    time.Duration
}

type SyncStats struct {
	InProgress   bool
	FilesScanned int
	FilesUpdated int
	FilesSkipped int
	FilesMissing int
	EventsAdded  int
	Errors       int
	Duration     time.Duration
}

type Pipeline struct {
	cfg      config.Config
	store    *store.Store
	adapters []adapter.Adapter
	redactor *redact.Redactor
	resolver *project.Resolver
	extract  *extract.Extractor
}

func NewPipeline(cfg config.Config, st *store.Store) (*Pipeline, error) {
	red, err := redact.New(cfg.Redact)
	if err != nil {
		return nil, err
	}
	res := project.NewResolver(cfg.Projects)
	prefixes := append([]string(nil), cfg.TicketPrefixes...)
	if saved, err := st.GetMeta(context.Background(), "ticket_prefixes"); err == nil && saved != "" {
		prefixes = append(prefixes, strings.Split(saved, ",")...)
	}
	ex := extract.New(prefixes)

	if rows, err := st.Reader().Query(`SELECT w.path, p.project_key, p.display_name, COALESCE(p.remote_url,''), COALESCE(p.common_dir,''), COALESCE(w.branch,'') FROM worktrees w JOIN projects p ON p.project_key = w.project_key`); err == nil {
		for rows.Next() {
			var wt, pk, dn, ru, cd, br string
			if rows.Scan(&wt, &pk, &dn, &ru, &cd, &br) == nil {
				res.SeedKnownWorktree(wt, project.Info{ProjectKey: pk, DisplayName: dn, RemoteURL: ru, CommonDir: cd, WorktreePath: wt, GitBranch: br})
			}
		}
		_ = rows.Close()
	}
	if rows, err := st.Reader().Query(`SELECT DISTINCT git_branch FROM sessions WHERE git_branch IS NOT NULL AND git_branch != ''`); err == nil {
		for rows.Next() {
			var br string
			if rows.Scan(&br) == nil {
				_ = ex.FromBranch(br)
			}
		}
		_ = rows.Close()
	}

	return &Pipeline{
		cfg: cfg, store: st,
		adapters: []adapter.Adapter{claude.New(), codex.New(), cursor.New()},
		redactor: red, resolver: res, extract: ex,
	}, nil
}

func (p *Pipeline) Extractor() *extract.Extractor { return p.extract }
func (p *Pipeline) Resolver() *project.Resolver   { return p.resolver }

type ingestRow struct {
	FilePath, Harness, SessionID, HeadHash, Status string
	Dev, Inode, Size, MtimeNS, Offset, NextSeq     int64
	DecoderState                                   []byte
	AdapterVersion                                 int
}

type fileJob struct {
	ad                           adapter.Adapter
	sf                           adapter.SourceFile
	prev                         ingestRow
	hasPrev, full                bool
	dev, inode, size, mtimeNS    int64
}

type parsedSession struct {
	job                                         fileJob
	sessionID, headHash                         string
	isTail                                      bool
	curOffset, nextSeq                          int64
	decoderState                                []byte
	patch                                       model.SessionPatch
	projInfo                                    project.Info
	events                                      []model.Event
	files                                       []model.FileTouch
	entities                                    []model.Entity
	spawns                                      []model.SpawnHint
	rawChunks                                   []store.CompressedChunk
	firstPrompt, lastAnswer, jiraKeys, prURLs   string
	nTurns, nTools, nErrs                       int64
	sourceMiss                                  int
	err                                         error
}

func (p *Pipeline) Sync(ctx context.Context, opts SyncOptions) (SyncStats, error) {
	start := time.Now()
	var stats SyncStats

	unlock, acquired, err := tryAcquireLock(filepath.Join(p.store.HomeDir(), "sync.lock"))
	if err != nil {
		return stats, fmt.Errorf("acquire sync lock: %w", err)
	}
	if !acquired {
		stats.InProgress = true
		return stats, nil
	}
	defer unlock()

	syncCtx := ctx
	if opts.Budget > 0 {
		var cancel context.CancelFunc
		syncCtx, cancel = context.WithTimeout(ctx, opts.Budget)
		defer cancel()
	}
	_ = p.store.SetMeta(context.Background(), "last_sync_started_at", start.UTC().Format(time.RFC3339))

	allowed := map[string]bool{}
	for _, h := range opts.Harnesses {
		if h != "" {
			allowed[strings.ToLower(h)] = true
		}
	}

	existing := p.loadIngestState(ctx)
	seenPaths := map[string]bool{}
	var mainJobs, subJobs []fileJob

	for _, ad := range p.adapters {
		if len(allowed) > 0 && !allowed[ad.Name()] {
			continue
		}
		files, err := ad.Discover(syncCtx, p.cfg.Sources)
		if err != nil {
			stats.Errors++
			continue
		}
		for _, sf := range files {
			if syncCtx.Err() != nil {
				break
			}
			seenPaths[sf.Path] = true
			stats.FilesScanned++

			st, err := os.Stat(sf.Path)
			if err != nil {
				stats.Errors++
				continue
			}
			if !opts.Since.IsZero() && st.ModTime().Before(opts.Since) {
				stats.FilesSkipped++
				continue
			}
			dev, inode := fileStatIDs(st)
			size, mtimeNS := st.Size(), st.ModTime().UnixNano()
			prev, hasPrev := existing[sf.Path]
			if !opts.Full && hasPrev && prev.Inode == inode && prev.Size == size && prev.MtimeNS == mtimeNS && prev.AdapterVersion == ad.Version() && prev.Status == "ok" {
				stats.FilesSkipped++
				continue
			}
			job := fileJob{ad: ad, sf: sf, prev: prev, hasPrev: hasPrev, dev: dev, inode: inode, size: size, mtimeNS: mtimeNS, full: opts.Full}
			if sf.Role == "main" {
				mainJobs = append(mainJobs, job)
			} else {
				subJobs = append(subJobs, job)
			}
		}
	}

	bulkCold := len(existing) == 0 && len(mainJobs)+len(subJobs) >= 20
	if bulkCold {
		_, _ = p.store.Writer().ExecContext(context.Background(), `PRAGMA synchronous = OFF`)
		_, _ = p.store.Writer().ExecContext(context.Background(), `PRAGMA journal_mode = MEMORY`)
		_, _ = p.store.Writer().ExecContext(context.Background(), `DROP TRIGGER IF EXISTS events_ai`)
	}
	restoreBulk := func() {
		if !bulkCold {
			return
		}
		bulkCold = false
		_, _ = p.store.Writer().ExecContext(context.Background(),
			`CREATE TRIGGER IF NOT EXISTS events_ai AFTER INSERT ON events WHEN new.searchable = 1 BEGIN
			   INSERT INTO events_fts(rowid, body) VALUES (new.id, new.body);
			 END`)
		_, _ = p.store.Writer().ExecContext(context.Background(), `INSERT INTO events_fts(events_fts) VALUES('rebuild')`)
		_, _ = p.store.Writer().ExecContext(context.Background(), `PRAGMA journal_mode = WAL`)
		_, _ = p.store.Writer().ExecContext(context.Background(), `PRAGMA synchronous = NORMAL`)
	}
	defer restoreBulk()

	pendingSpawns := map[string][]model.SpawnHint{}
	touchedSessions := map[string]bool{}
	seenProj, seenWT := map[string]bool{}, map[string]bool{}

	for _, wave := range [][]fileJob{mainJobs, subJobs} {
		if len(wave) > 0 && syncCtx.Err() == nil {
			p.runWave(syncCtx, wave, bulkCold, &stats, pendingSpawns, touchedSessions, seenProj, seenWT)
		}
	}
	restoreBulk()

	if syncCtx.Err() == nil && len(allowed) == 0 && opts.Since.IsZero() {
		stats.FilesMissing = p.markMissingFiles(context.Background(), existing, seenPaths)
	}
	if len(pendingSpawns) > 0 || len(touchedSessions) > 0 {
		p.linkSubagents(context.Background(), pendingSpawns, touchedSessions)
	}

	_ = p.store.SetMeta(context.Background(), "last_sync_at", time.Now().UTC().Format(time.RFC3339))
	_ = p.store.SetMeta(context.Background(), "ticket_prefixes", strings.Join(p.extract.Prefixes(), ","))
	stats.Duration = time.Since(start)
	return stats, nil
}

func (p *Pipeline) runWave(ctx context.Context, jobs []fileJob, bulkCold bool, stats *SyncStats, pendingSpawns map[string][]model.SpawnHint, touched, seenProj, seenWT map[string]bool) {
	workers := min(runtime.NumCPU(), 16, len(jobs))
	if workers < 1 {
		workers = 1
	}

	jobCh := make(chan fileJob, workers*2)
	resCh := make(chan parsedSession, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if ctx.Err() != nil {
					return
				}
				resCh <- p.parseFileJob(job)
			}
		}()
	}
	go func() {
		for _, j := range jobs {
			if ctx.Err() != nil {
				break
			}
			jobCh <- j
		}
		close(jobCh)
		wg.Wait()
		close(resCh)
	}()

	rawCh := make(chan []store.RawSessionWrite, 8)
	var rawErr error
	var rawWG sync.WaitGroup
	rawWG.Add(1)
	go func() {
		defer rawWG.Done()
		for batch := range rawCh {
			if err := p.store.Raw().WriteBatch(context.Background(), batch); err != nil && rawErr == nil {
				rawErr = err
			}
		}
	}()

	maxBatchFiles, maxBatchEvents := 64, 8000
	if bulkCold {
		maxBatchFiles, maxBatchEvents = 256, 32000
	}
	var memBatch []parsedSession
	var rawBatch []store.RawSessionWrite
	batchEvents := 0

	flush := func() {
		if len(memBatch) == 0 {
			return
		}
		if len(rawBatch) > 0 {
			rawCh <- rawBatch
			rawBatch = nil
		}
		added, errs := p.commitBatch(context.Background(), memBatch, bulkCold, seenProj, seenWT)
		stats.EventsAdded += added
		stats.Errors += errs
		for _, ps := range memBatch {
			if ps.err == nil {
				stats.FilesUpdated++
				touched[ps.sessionID] = true
				if len(ps.spawns) > 0 {
					pendingSpawns[ps.sessionID] = append(pendingSpawns[ps.sessionID], ps.spawns...)
				}
			}
		}
		memBatch = memBatch[:0]
		batchEvents = 0
	}

	for ps := range resCh {
		if ps.err != nil {
			stats.Errors++
			hh, _ := hashFileHead(ps.job.sf.Path, 4096)
			p.recordIngestError(ps.job, hh, ps.err.Error())
			continue
		}
		if len(ps.rawChunks) > 0 || !ps.isTail {
			rawBatch = append(rawBatch, store.RawSessionWrite{SessionID: ps.sessionID, Replace: !ps.isTail, Chunks: ps.rawChunks})
			ps.rawChunks = nil
		}
		memBatch = append(memBatch, ps)
		batchEvents += len(ps.events)
		if len(memBatch) >= maxBatchFiles || batchEvents >= maxBatchEvents {
			flush()
		}
	}
	flush()
	close(rawCh)
	rawWG.Wait()
	if rawErr != nil {
		stats.Errors++
	}
}

func (p *Pipeline) parseFileJob(job fileJob) parsedSession {
	sf, ad := job.sf, job.ad
	ps := parsedSession{job: job, sessionID: ad.Name() + ":" + sf.NativeID}

	if !job.full && job.hasPrev && job.prev.Inode == job.inode && job.prev.Offset > 0 && job.size >= job.prev.Offset && job.prev.AdapterVersion == ad.Version() {
		if ph, err := hashFileHead(sf.Path, job.prev.Offset); err == nil && ph == job.prev.HeadHash {
			ps.isTail = true
		}
	}

	var startOffset, nextSeq int64
	var stateBytes []byte
	if ps.isTail {
		startOffset, nextSeq, stateBytes = job.prev.Offset, job.prev.NextSeq, job.prev.DecoderState
	}

	dec, err := ad.NewDecoder(sf, stateBytes)
	if err != nil {
		ps.err = err
		return ps
	}
	f, err := os.Open(sf.Path)
	if err != nil {
		ps.err = err
		return ps
	}
	defer f.Close()
	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			ps.err = err
			return ps
		}
	}

	skipper, _ := ad.(adapter.FastSkipper)
	reader := bufio.NewReaderSize(f, 256*1024)
	curOffset := startOffset
	var rawLines []store.RawLine

	for {
		lineBytes, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			ps.err = err
			return ps
		}
		if len(lineBytes) == 0 || (errors.Is(err, io.EOF) && lineBytes[len(lineBytes)-1] != '\n') {
			break
		}
		lineOffset := curOffset
		curOffset += int64(len(lineBytes))
		trimmed := bytes.TrimSpace(lineBytes)
		if len(trimmed) == 0 || (skipper != nil && skipper.SkipLine(trimmed)) {
			continue
		}

		redactedBytes := p.redactor.JSONBytes(adapter.StripBase64FromRawJSON(trimmed))
		out, decErr := dec.Decode(redactedBytes, lineOffset)
		if decErr != nil {
			continue
		}
		if !out.DropRawLine {
			cp := make([]byte, len(redactedBytes))
			copy(cp, redactedBytes)
			rawLines = append(rawLines, store.RawLine{Offset: lineOffset, Data: cp})
		}
		p.appendDecodeOutput(&ps, &out, &nextSeq)
	}

	p.finalizeParsed(&ps, sf, dec.State(), curOffset, nextSeq, job.mtimeNS)
	ps.headHash, _ = hashFileHead(sf.Path, curOffset)
	ps.rawChunks = store.CompressRawLines(rawLines)
	return ps
}

func (p *Pipeline) appendDecodeOutput(ps *parsedSession, out *model.DecodeOutput, nextSeq *int64) {
	if out.Patch != nil {
		ps.patch = *adapter.MergePatch(&ps.patch, out.Patch)
	}
	firstSeq := *nextSeq
	for _, ev := range out.Events {
		ev.Seq = *nextSeq
		*nextSeq++
		ev.Body, ev.FullBody, ev.Truncated = adapter.CapBody(ev.Body)
		ps.events = append(ps.events, ev)
		if ev.Kind == model.KindUser || ev.Kind == model.KindAssistant || ev.Kind == model.KindToolResult {
			src := ev.Kind
			if ev.Kind == model.KindToolResult {
				src = "tool"
			}
			ps.entities = append(ps.entities, p.extract.FromText(ev.Body, src, ev.Seq, true)...)
		}
	}
	for _, ft := range out.Files {
		if ft.Seq == 0 && len(out.Events) > 0 {
			ft.Seq = firstSeq
		}
		ps.files = append(ps.files, ft)
	}
	for _, ent := range out.Entities {
		if !ent.HasSeq && len(out.Events) > 0 {
			ent.Seq, ent.HasSeq = firstSeq, true
		}
		ps.entities = append(ps.entities, ent)
	}
	ps.spawns = append(ps.spawns, out.Spawns...)
}

func (p *Pipeline) finalizeParsed(ps *parsedSession, sf adapter.SourceFile, decState []byte, curOffset, nextSeq, mtimeNS int64) {
	ps.curOffset, ps.nextSeq, ps.decoderState = curOffset, nextSeq, decState

	if ps.patch.Cwd == "" && sf.Harness == "cursor" {
		if resolved, ok := p.resolver.ResolveSlug(sf.Slug); ok {
			ps.patch.Cwd = resolved
		} else if inferred := inferCwdFromFiles(ps.files); inferred != "" {
			ps.patch.Cwd = inferred
		}
	}
	if ps.patch.GitBranch != "" {
		ps.entities = append(ps.entities, p.extract.FromBranch(ps.patch.GitBranch)...)
	}
	ps.patch.Title = p.redactor.Text(ps.patch.Title)
	ps.patch.TitleFall = p.redactor.Text(ps.patch.TitleFall)
	ps.patch.AgentLabel = p.redactor.Text(ps.patch.AgentLabel)

	if ps.patch.StartedAt.IsZero() && mtimeNS > 0 {
		mt := time.Unix(0, mtimeNS).UTC()
		ps.patch.StartedAt, ps.patch.EndedAt, ps.patch.TimeQuality = mt, mt, model.TimeFile
	}

	ps.projInfo = p.resolver.Resolve(ps.patch.Cwd, ps.patch.RepoURL)
	if ps.projInfo.ProjectKey == "" && sf.Harness == "cursor" && sf.Slug != "" && sf.Slug != "empty-window" {
		ps.projInfo = project.Info{ProjectKey: "cursor:" + sf.Slug, DisplayName: sf.Slug}
	}

	for _, ev := range ps.events {
		if ev.Turn > ps.nTurns {
			ps.nTurns = ev.Turn
		}
		if ev.IsError {
			ps.nErrs++
		}
		if ev.Kind == model.KindToolCall {
			ps.nTools++
		}
		if ev.Kind == model.KindUser && ps.firstPrompt == "" {
			ps.firstPrompt = prefixRunes(ev.Body, 600)
		}
		if ev.Kind == model.KindAssistant {
			ps.lastAnswer = prefixRunes(ev.Body, 600)
		}
	}
	jiraSet, prSet := map[string]bool{}, map[string]bool{}
	for _, ent := range ps.entities {
		if ent.Kind == "jira" {
			jiraSet[ent.Value] = true
		} else if ent.Kind == "pr" {
			prSet[ent.Value] = true
		}
	}
	ps.jiraKeys, ps.prURLs = sortedKeysCSV(jiraSet), sortedKeysCSV(prSet)
}

type batchStmts struct {
	insProj, insWT, delEvents, delTools, delFiles, delEntities, checkParent *sql.Stmt
	upsertSess, insEvent, insOverflow, insToolCall, updToolRes              *sql.Stmt
	insFile, insEntity, updAgg, insSessFTS, upsertState                     *sql.Stmt
}

func prepareBatchStmts(ctx context.Context, tx *sql.Tx) (*batchStmts, error) {
	s := &batchStmts{}
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = tx.PrepareContext(ctx, q)
		return st
	}
	s.insProj = prep(`INSERT INTO projects(project_key, display_name, remote_url, common_dir) VALUES (?, ?, ?, ?)
		ON CONFLICT(project_key) DO UPDATE SET
		  display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE projects.display_name END,
		  remote_url = COALESCE(NULLIF(excluded.remote_url,''), projects.remote_url),
		  common_dir = COALESCE(NULLIF(excluded.common_dir,''), projects.common_dir)`)
	s.insWT = prep(`INSERT INTO worktrees(path, project_key, branch, common_dir, exists_now, seen_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
		  project_key = excluded.project_key, branch = COALESCE(NULLIF(excluded.branch,''), worktrees.branch),
		  common_dir = COALESCE(NULLIF(excluded.common_dir,''), worktrees.common_dir),
		  exists_now = excluded.exists_now, seen_at = excluded.seen_at`)
	s.delEvents = prep(`DELETE FROM events WHERE session_id = ?`)
	s.delTools = prep(`DELETE FROM tool_calls WHERE session_id = ?`)
	s.delFiles = prep(`DELETE FROM files_touched WHERE session_id = ?`)
	s.delEntities = prep(`DELETE FROM entities WHERE session_id = ?`)
	s.checkParent = prep(`SELECT 1 FROM sessions WHERE id = ?`)
	s.upsertSess = prep(`INSERT INTO sessions(
		  id, harness, source_label, native_id, file_path, source_missing,
		  parent_id, spawn_call_id, agent_type, agent_label, depth,
		  project_key, worktree_path, cwd, git_branch, model,
		  title, first_prompt, last_answer, jira_keys, pr_urls,
		  started_at, ended_at, time_quality,
		  n_events, n_turns, n_tool_calls, n_errors, adapter_version, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		  file_path = excluded.file_path, source_missing = excluded.source_missing,
		  parent_id = COALESCE(excluded.parent_id, sessions.parent_id),
		  spawn_call_id = COALESCE(excluded.spawn_call_id, sessions.spawn_call_id),
		  agent_type = COALESCE(excluded.agent_type, sessions.agent_type),
		  agent_label = COALESCE(excluded.agent_label, sessions.agent_label),
		  depth = MAX(excluded.depth, sessions.depth),
		  project_key = COALESCE(excluded.project_key, sessions.project_key),
		  worktree_path = COALESCE(excluded.worktree_path, sessions.worktree_path),
		  cwd = COALESCE(excluded.cwd, sessions.cwd),
		  git_branch = COALESCE(excluded.git_branch, sessions.git_branch),
		  model = COALESCE(excluded.model, sessions.model),
		  title = COALESCE(excluded.title, sessions.title),
		  first_prompt = COALESCE(excluded.first_prompt, sessions.first_prompt),
		  last_answer = COALESCE(excluded.last_answer, sessions.last_answer),
		  jira_keys = COALESCE(excluded.jira_keys, sessions.jira_keys),
		  pr_urls = COALESCE(excluded.pr_urls, sessions.pr_urls),
		  started_at = CASE WHEN sessions.started_at IS NULL THEN excluded.started_at WHEN excluded.started_at IS NOT NULL AND excluded.started_at < sessions.started_at THEN excluded.started_at ELSE sessions.started_at END,
		  ended_at = CASE WHEN sessions.ended_at IS NULL THEN excluded.ended_at WHEN excluded.ended_at IS NOT NULL AND excluded.ended_at > sessions.ended_at THEN excluded.ended_at ELSE sessions.ended_at END,
		  time_quality = CASE WHEN excluded.time_quality = 'exact' OR sessions.time_quality = 'exact' THEN 'exact' WHEN excluded.time_quality = 'derived' THEN 'derived' ELSE sessions.time_quality END,
		  n_events = excluded.n_events, n_turns = excluded.n_turns, n_tool_calls = excluded.n_tool_calls, n_errors = excluded.n_errors,
		  adapter_version = excluded.adapter_version, updated_at = excluded.updated_at
		RETURNING pk`)
	s.insEvent = prep(`INSERT OR IGNORE INTO events(session_id, seq, turn, ts, kind, subkind, role, body, body_chars, truncated, tool_name, tool_call_id, tool_headline, is_error, searchable, native_uuid, parent_uuid, src_offset, src_len) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	s.insOverflow = prep(`INSERT OR REPLACE INTO event_overflow(event_id, full_body) VALUES (?, ?)`)
	s.insToolCall = prep(`INSERT OR REPLACE INTO tool_calls(session_id, call_seq, call_id, name, headline, input_json, is_error) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	s.updToolRes = prep(`UPDATE tool_calls SET result_seq = ?, is_error = CASE WHEN ? = 1 THEN 1 ELSE is_error END WHERE session_id = ? AND call_id = ?`)
	s.insFile = prep(`INSERT OR IGNORE INTO files_touched(session_id, seq, op, abs_path, project_key, repo_rel_path) VALUES (?, ?, ?, ?, ?, ?)`)
	s.insEntity = prep(`INSERT OR IGNORE INTO entities(session_id, seq, kind, value, source) VALUES (?, ?, ?, ?, ?)`)
	s.updAgg = prep(`UPDATE sessions SET first_prompt = COALESCE(NULLIF(?, ''), first_prompt), last_answer = COALESCE(NULLIF(?, ''), last_answer), jira_keys = NULLIF(?, ''), pr_urls = NULLIF(?, ''), n_events = ?, n_turns = ?, n_tool_calls = ?, n_errors = ?, updated_at = ? WHERE id = ?`)
	s.insSessFTS = prep(`INSERT INTO sessions_fts(rowid, title, first_prompt, last_answer, agent_label, git_branch, jira_keys) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	s.upsertState = prep(`INSERT INTO ingest_state(file_path, harness, session_id, dev, inode, size, mtime_ns, offset, head_hash, next_seq, decoder_state, adapter_version, status, error, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'ok', NULL, ?)
		ON CONFLICT(file_path) DO UPDATE SET dev = excluded.dev, inode = excluded.inode, size = excluded.size, mtime_ns = excluded.mtime_ns, offset = excluded.offset, head_hash = excluded.head_hash, next_seq = excluded.next_seq, decoder_state = excluded.decoder_state, adapter_version = excluded.adapter_version, status = 'ok', error = NULL, updated_at = excluded.updated_at`)
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *batchStmts) close() {
	for _, st := range []*sql.Stmt{
		s.insProj, s.insWT, s.delEvents, s.delTools, s.delFiles, s.delEntities, s.checkParent,
		s.upsertSess, s.insEvent, s.insOverflow, s.insToolCall, s.updToolRes, s.insFile, s.insEntity, s.updAgg, s.insSessFTS, s.upsertState,
	} {
		if st != nil {
			_ = st.Close()
		}
	}
}

func (p *Pipeline) commitBatch(ctx context.Context, batch []parsedSession, bulkCold bool, seenProj, seenWT map[string]bool) (int, int) {
	tx, err := p.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, len(batch)
	}
	defer func() { _ = tx.Rollback() }()

	st, err := prepareBatchStmts(ctx, tx)
	if err != nil {
		return 0, len(batch)
	}
	defer st.close()

	nowStr := time.Now().UTC().Format(time.RFC3339)
	totalAdded, totalErrs := 0, 0
	for i := range batch {
		n, err := p.writeSession(ctx, tx, st, &batch[i], nowStr, bulkCold, true, seenProj, seenWT)
		if err != nil {
			batch[i].err = err
			totalErrs++
			continue
		}
		totalAdded += n
	}
	if err := tx.Commit(); err != nil {
		return 0, len(batch)
	}
	return totalAdded, totalErrs
}

func (p *Pipeline) writeSession(ctx context.Context, tx *sql.Tx, st *batchStmts, ps *parsedSession, nowStr string, bulkCold, writeState bool, seenProj, seenWT map[string]bool) (int, error) {
	sf, ad := ps.job.sf, ps.job.ad
	sid := ps.sessionID

	if pk := ps.projInfo.ProjectKey; pk != "" {
		if seenProj == nil || !seenProj[pk] {
			if _, err := st.insProj.ExecContext(ctx, pk, ps.projInfo.DisplayName, nullStr(ps.projInfo.RemoteURL), nullStr(ps.projInfo.CommonDir)); err != nil {
				return 0, err
			}
			if seenProj != nil {
				seenProj[pk] = true
			}
		}
		if wt := ps.projInfo.WorktreePath; wt != "" && (seenWT == nil || !seenWT[wt]) {
			existsNow := 0
			if _, err := os.Stat(wt); err == nil {
				existsNow = 1
			}
			if _, err := st.insWT.ExecContext(ctx, wt, pk, nullStr(ps.projInfo.GitBranch), nullStr(ps.projInfo.CommonDir), existsNow, nowStr); err != nil {
				return 0, err
			}
			if seenWT != nil {
				seenWT[wt] = true
			}
		}
	}

	if !bulkCold {
		deleteSessionFTS(ctx, tx, sid)
		if !ps.isTail {
			for _, del := range []*sql.Stmt{st.delEvents, st.delTools, st.delFiles, st.delEntities} {
				if _, err := del.ExecContext(ctx, sid); err != nil {
					return 0, err
				}
			}
		}
	}

	tq := ps.patch.TimeQuality
	if tq == "" {
		tq = model.TimeExact
	}
	title := ps.patch.Title
	if title == "" {
		title = ps.patch.TitleFall
	}
	branch := ps.patch.GitBranch
	if branch == "" {
		branch = ps.projInfo.GitBranch
	}
	var parentID any
	parentCand := ps.patch.ParentID
	if parentCand == "" && sf.Role == "subagent" && sf.ParentHint != "" {
		parentCand = ad.Name() + ":" + sf.ParentHint
	}
	if parentCand != "" && parentCand != sid {
		var exists int
		if st.checkParent.QueryRowContext(ctx, parentCand).Scan(&exists) == nil {
			parentID = parentCand
		}
	}
	depth := ps.patch.Depth
	if !ps.patch.HasDepth && parentCand != "" {
		depth = 1
	}

	var pk int64
	if err := st.upsertSess.QueryRowContext(ctx,
		sid, ad.Name(), nullStr(sf.SourceLabel), sf.NativeID, sf.Path, ps.sourceMiss,
		parentID, nullStr(ps.patch.SpawnCallID), nullStr(ps.patch.AgentType), nullStr(ps.patch.AgentLabel), depth,
		nullStr(ps.projInfo.ProjectKey), nullStr(ps.projInfo.WorktreePath), nullStr(ps.patch.Cwd), nullStr(branch), nullStr(ps.patch.Model),
		nullStr(title), nullStr(ps.firstPrompt), nullStr(ps.lastAnswer), nullStr(ps.jiraKeys), nullStr(ps.prURLs),
		nullTime(ps.patch.StartedAt), nullTime(ps.patch.EndedAt), tq,
		len(ps.events), ps.nTurns, ps.nTools, ps.nErrs, ad.Version(), nowStr,
	).Scan(&pk); err != nil {
		return 0, err
	}

	insertedCount := 0
	for _, ev := range ps.events {
		res, err := st.insEvent.ExecContext(ctx,
			sid, ev.Seq, ev.Turn, nullTime(ev.TS), ev.Kind, nullStr(ev.Subkind), nullStr(ev.Role),
			ev.Body, len(ev.Body), boolInt(ev.Truncated),
			nullStr(ev.ToolName), nullStr(ev.ToolCallID), nullStr(ev.ToolHeadline),
			boolInt(ev.IsError), boolInt(ev.Searchable), nullStr(ev.NativeUUID), nullStr(ev.ParentUUID),
			ev.SrcOffset, ev.SrcLen,
		)
		if err != nil {
			return 0, err
		}
		if ra, _ := res.RowsAffected(); ra == 0 {
			continue
		}
		insertedCount++
		if ev.Truncated && ev.FullBody != "" {
			eid, _ := res.LastInsertId()
			if _, err := st.insOverflow.ExecContext(ctx, eid, ev.FullBody); err != nil {
				return 0, err
			}
		}
		if ev.Kind == model.KindToolCall {
			if _, err := st.insToolCall.ExecContext(ctx, sid, ev.Seq, nullStr(ev.ToolCallID), ev.ToolName, nullStr(ev.ToolHeadline), nullStr(ev.ToolInput), boolInt(ev.IsError)); err != nil {
				return 0, err
			}
		}
		if ev.Kind == model.KindToolResult && ev.ToolCallID != "" {
			_, _ = st.updToolRes.ExecContext(ctx, ev.Seq, boolInt(ev.IsError), sid, ev.ToolCallID)
		}
	}

	for _, ft := range ps.files {
		rel := project.RepoRelPath(ft.AbsPath, ps.projInfo.WorktreePath)
		_, _ = st.insFile.ExecContext(ctx, sid, ft.Seq, ft.Op, ft.AbsPath, nullStr(ps.projInfo.ProjectKey), nullStr(rel))
	}
	for _, ent := range ps.entities {
		var seqVal any
		if ent.HasSeq {
			seqVal = ent.Seq
		}
		_, _ = st.insEntity.ExecContext(ctx, sid, seqVal, ent.Kind, ent.Value, ent.Source)
	}

	if ps.isTail {
		if err := refreshSessionAggregates(ctx, tx, st, sid, nowStr); err != nil {
			return 0, err
		}
	} else {
		if _, err := st.insSessFTS.ExecContext(ctx, pk, title, ps.firstPrompt, ps.lastAnswer, ps.patch.AgentLabel, branch, ps.jiraKeys); err != nil {
			return 0, err
		}
	}

	if writeState {
		if _, err := st.upsertState.ExecContext(ctx,
			sf.Path, ad.Name(), sid, ps.job.dev, ps.job.inode, ps.job.size, ps.job.mtimeNS,
			ps.curOffset, ps.headHash, ps.nextSeq, ps.decoderState, ad.Version(), nowStr,
		); err != nil {
			return 0, err
		}
	}
	return insertedCount, nil
}

func (p *Pipeline) Reindex(ctx context.Context, harnessFilter, sessionFilter string) (int, error) {
	unlock, acquired, err := tryAcquireLock(filepath.Join(p.store.HomeDir(), "sync.lock"))
	if err != nil {
		return 0, fmt.Errorf("acquire sync lock: %w", err)
	}
	if !acquired {
		return 0, errors.New("sync is currently in progress; try reindex again once sync finishes")
	}
	defer unlock()

	q := `SELECT id, harness, COALESCE(source_label,''), native_id, file_path, source_missing FROM sessions WHERE 1=1`
	var args []any
	if harnessFilter != "" {
		q += ` AND harness = ?`
		args = append(args, harnessFilter)
	}
	if sessionFilter != "" {
		q += ` AND id = ?`
		args = append(args, sessionFilter)
	}
	rows, err := p.store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	type target struct {
		id, harness, label, nativeID, filePath string
		sourceMissing                          int
	}
	var targets []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.id, &t.harness, &t.label, &t.nativeID, &t.filePath, &t.sourceMissing) == nil {
			targets = append(targets, t)
		}
	}
	_ = rows.Close()

	adapterMap := map[string]adapter.Adapter{}
	for _, a := range p.adapters {
		adapterMap[a.Name()] = a
	}

	rebuilt := 0
	for _, t := range targets {
		ad, ok := adapterMap[t.harness]
		if !ok {
			continue
		}
		rawLines, err := p.store.Raw().ReadSession(ctx, t.id)
		if err != nil || len(rawLines) == 0 {
			continue
		}
		sf := adapter.SourceFile{Path: t.filePath, Harness: t.harness, SourceLabel: t.label, NativeID: t.nativeID, Role: "main"}
		dec, err := ad.NewDecoder(sf, nil)
		if err != nil {
			continue
		}
		ps := parsedSession{job: fileJob{ad: ad, sf: sf}, sessionID: t.id, sourceMiss: t.sourceMissing}
		var nextSeq int64
		decodeFailures := 0
		for _, rl := range rawLines {
			out, err := dec.Decode(rl.Data, rl.Offset)
			if err != nil {
				decodeFailures++
				continue
			}
			p.appendDecodeOutput(&ps, &out, &nextSeq)
		}
		if len(ps.events) == 0 && decodeFailures > 0 {
			continue
		}
		p.finalizeParsed(&ps, sf, dec.State(), 0, nextSeq, 0)

		tx, err := p.store.Writer().BeginTx(ctx, nil)
		if err != nil {
			return rebuilt, err
		}
		st, err := prepareBatchStmts(ctx, tx)
		if err != nil {
			_ = tx.Rollback()
			return rebuilt, err
		}
		_, werr := p.writeSession(ctx, tx, st, &ps, time.Now().UTC().Format(time.RFC3339), false, false, nil, nil)
		st.close()
		if werr != nil {
			_ = tx.Rollback()
			continue
		}
		if tx.Commit() == nil {
			rebuilt++
		}
	}
	return rebuilt, nil
}

func (p *Pipeline) Forget(ctx context.Context, sessionID, projectKey, beforeISO string) (int, error) {
	q := `SELECT id FROM sessions WHERE 1=1`
	var args []any
	if sessionID != "" {
		q += ` AND id = ?`
		args = append(args, sessionID)
	}
	if projectKey != "" {
		q += ` AND project_key = ?`
		args = append(args, projectKey)
	}
	if beforeISO != "" {
		q += ` AND started_at < ?`
		args = append(args, beforeISO)
	}
	if len(args) == 0 {
		return 0, errors.New("forget requires session ID, --project, or --before")
	}

	rows, err := p.store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()

	tx, err := p.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		deleteSessionFTS(ctx, tx, id)
		_, _ = tx.ExecContext(ctx, `UPDATE sessions SET parent_id = NULL WHERE parent_id = ?`, id)
		_, _ = tx.ExecContext(ctx, `DELETE FROM ingest_state WHERE session_id = ?`, id)
		_, _ = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		_ = p.store.Raw().DeleteSession(ctx, id)
	}
	return len(ids), nil
}

func (p *Pipeline) loadIngestState(ctx context.Context) map[string]ingestRow {
	out := map[string]ingestRow{}
	rows, err := p.store.Reader().QueryContext(ctx,
		`SELECT file_path, harness, session_id, COALESCE(dev,0), COALESCE(inode,0), size, mtime_ns, offset, head_hash, next_seq, decoder_state, adapter_version, status FROM ingest_state`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r ingestRow
		if rows.Scan(&r.FilePath, &r.Harness, &r.SessionID, &r.Dev, &r.Inode, &r.Size, &r.MtimeNS, &r.Offset, &r.HeadHash, &r.NextSeq, &r.DecoderState, &r.AdapterVersion, &r.Status) == nil {
			out[r.FilePath] = r
		}
	}
	return out
}

func (p *Pipeline) recordIngestError(job fileJob, headHash, errMsg string) {
	_, _ = p.store.Writer().Exec(
		`INSERT INTO ingest_state(file_path, harness, session_id, dev, inode, size, mtime_ns, offset, head_hash, next_seq, adapter_version, status, error, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, 'error', ?, ?)
		 ON CONFLICT(file_path) DO UPDATE SET dev = excluded.dev, inode = excluded.inode, size = excluded.size, mtime_ns = excluded.mtime_ns, status = 'error', error = excluded.error, updated_at = excluded.updated_at`,
		job.sf.Path, job.ad.Name(), job.ad.Name()+":"+job.sf.NativeID, job.dev, job.inode, job.size, job.mtimeNS, headHash, job.ad.Version(), errMsg, time.Now().UTC().Format(time.RFC3339),
	)
}

func (p *Pipeline) markMissingFiles(ctx context.Context, existing map[string]ingestRow, seen map[string]bool) int {
	missing := 0
	for path, row := range existing {
		if !seen[path] && row.Status != "missing" {
			_, _ = p.store.Writer().ExecContext(ctx, `UPDATE sessions SET source_missing = 1 WHERE id = ?`, row.SessionID)
			_, _ = p.store.Writer().ExecContext(ctx, `UPDATE ingest_state SET status = 'missing' WHERE file_path = ?`, path)
			missing++
		}
	}
	return missing
}

func (p *Pipeline) linkSubagents(ctx context.Context, pending map[string][]model.SpawnHint, touched map[string]bool) {
	updChild := `UPDATE sessions SET spawn_call_id = COALESCE(NULLIF(spawn_call_id,''), ?), agent_type = COALESCE(NULLIF(agent_type,''), ?), agent_label = COALESCE(NULLIF(agent_label,''), ?), model = COALESCE(NULLIF(model,''), ?) WHERE id = ?`
	for parentID, hints := range pending {
		harness, _, _ := strings.Cut(parentID, ":")
		for _, h := range hints {
			if h.ChildNativeID != "" {
				_, _ = p.store.Writer().ExecContext(ctx, updChild, h.CallID, h.AgentType, h.AgentLabel, h.Model, harness+":"+h.ChildNativeID)
			} else if harness == "cursor" && h.PromptPrefix != "" {
				if rows, err := p.store.Reader().QueryContext(ctx, `SELECT id, COALESCE(first_prompt,'') FROM sessions WHERE parent_id = ? AND COALESCE(spawn_call_id,'') = ''`, parentID); err == nil {
					for rows.Next() {
						var childID, fp string
						if rows.Scan(&childID, &fp) == nil && fp != "" && matchesPrefix(adapter.NormalizePromptPrefix(fp, 300), h.PromptPrefix) {
							_, _ = p.store.Writer().ExecContext(ctx, updChild, h.CallID, h.AgentType, h.AgentLabel, h.Model, childID)
							break
						}
					}
					_ = rows.Close()
				}
			}
		}
	}
	for sid := range touched {
		if strings.HasPrefix(sid, "codex:") {
			var parentID, nativeID, existingCallID, callID string
			if p.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(parent_id,''), native_id, COALESCE(spawn_call_id,'') FROM sessions WHERE id = ?`, sid).Scan(&parentID, &nativeID, &existingCallID) == nil && parentID != "" && existingCallID == "" && nativeID != "" {
				if p.store.Reader().QueryRowContext(ctx,
					`SELECT tc.call_id FROM tool_calls tc JOIN events e ON e.session_id = tc.session_id AND e.seq = tc.result_seq WHERE tc.session_id = ? AND tc.name = 'spawn_agent' AND e.body LIKE ? LIMIT 1`,
					parentID, "%"+nativeID+"%",
				).Scan(&callID) == nil && callID != "" {
					_, _ = p.store.Writer().ExecContext(ctx, `UPDATE sessions SET spawn_call_id = ? WHERE id = ? AND COALESCE(spawn_call_id,'') = ''`, callID, sid)
				}
			}
		} else if strings.HasPrefix(sid, "cursor:") {
			p.linkCursorChildReverse(ctx, sid, updChild)
		}
	}
}

func (p *Pipeline) linkCursorChildReverse(ctx context.Context, sid, updChild string) {
	var parentID, firstPrompt, existingCallID string
	if p.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(parent_id,''), COALESCE(first_prompt,''), COALESCE(spawn_call_id,'') FROM sessions WHERE id = ?`, sid).Scan(&parentID, &firstPrompt, &existingCallID) != nil || parentID == "" || existingCallID != "" || firstPrompt == "" {
		return
	}
	childPrefix := adapter.NormalizePromptPrefix(firstPrompt, 300)
	rows, err := p.store.Reader().QueryContext(ctx, `SELECT call_id, COALESCE(input_json,'') FROM tool_calls WHERE session_id = ? AND name IN ('Task', 'CallDynamicTool')`, parentID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var cid, inp string
		var m map[string]any
		if rows.Scan(&cid, &inp) != nil || json.Unmarshal([]byte(inp), &m) != nil {
			continue
		}
		args := m
		if sub, ok := m["arguments"].(map[string]any); ok {
			args = sub
		}
		if prompt, _ := args["prompt"].(string); prompt != "" && matchesPrefix(childPrefix, adapter.NormalizePromptPrefix(prompt, 300)) {
			at, _ := args["subagent_type"].(string)
			desc, _ := args["description"].(string)
			mdl, _ := args["model"].(string)
			_, _ = p.store.Writer().ExecContext(ctx, updChild, cid, at, desc, mdl, sid)
			return
		}
	}
}

func matchesPrefix(a, b string) bool {
	if len(a) < 20 || len(b) < 20 {
		return a == b && a != ""
	}
	n := min(len(a), len(b), 120)
	return a[:n] == b[:n]
}

func deleteSessionFTS(ctx context.Context, tx *sql.Tx, sessionID string) {
	var pk int64
	var t, fp, la, al, br, jk string
	if tx.QueryRowContext(ctx, `SELECT pk, COALESCE(title,''), COALESCE(first_prompt,''), COALESCE(last_answer,''), COALESCE(agent_label,''), COALESCE(git_branch,''), COALESCE(jira_keys,'') FROM sessions WHERE id = ?`, sessionID).Scan(&pk, &t, &fp, &la, &al, &br, &jk) == nil {
		_, _ = tx.ExecContext(ctx, `INSERT INTO sessions_fts(sessions_fts, rowid, title, first_prompt, last_answer, agent_label, git_branch, jira_keys) VALUES('delete', ?, ?, ?, ?, ?, ?, ?)`, pk, t, fp, la, al, br, jk)
	}
}

func refreshSessionAggregates(ctx context.Context, tx *sql.Tx, st *batchStmts, sessionID, nowStr string) error {
	var firstPrompt, lastAnswer, jiraKeys, prURLs string
	var nEvents, nTurns, nTools, nErrs int64
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(substr(body,1,600),'') FROM events WHERE session_id = ? AND kind = 'user' ORDER BY seq ASC LIMIT 1`, sessionID).Scan(&firstPrompt)
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(substr(body,1,600),'') FROM events WHERE session_id = ? AND kind = 'assistant' ORDER BY seq DESC LIMIT 1`, sessionID).Scan(&lastAnswer)
	_ = tx.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(turn),0), SUM(CASE WHEN kind='tool_call' THEN 1 ELSE 0 END), SUM(CASE WHEN is_error=1 THEN 1 ELSE 0 END) FROM events WHERE session_id = ?`, sessionID).Scan(&nEvents, &nTurns, &nTools, &nErrs)
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(group_concat(DISTINCT value), '') FROM entities WHERE session_id = ? AND kind = 'jira'`, sessionID).Scan(&jiraKeys)
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(group_concat(DISTINCT value), '') FROM entities WHERE session_id = ? AND kind = 'pr'`, sessionID).Scan(&prURLs)
	if _, err := st.updAgg.ExecContext(ctx, firstPrompt, lastAnswer, jiraKeys, prURLs, nEvents, nTurns, nTools, nErrs, nowStr, sessionID); err != nil {
		return err
	}
	var pk int64
	var title, fp, la, al, br, jk string
	if err := tx.QueryRowContext(ctx, `SELECT pk, COALESCE(title,''), COALESCE(first_prompt,''), COALESCE(last_answer,''), COALESCE(agent_label,''), COALESCE(git_branch,''), COALESCE(jira_keys,'') FROM sessions WHERE id = ?`, sessionID).Scan(&pk, &title, &fp, &la, &al, &br, &jk); err != nil {
		return err
	}
	_, err := st.insSessFTS.ExecContext(ctx, pk, title, fp, la, al, br, jk)
	return err
}

func tryAcquireLock(path string) (func(), bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}

func inferCwdFromFiles(files []model.FileTouch) string {
	counts := map[string]int{}
	best, bestCount := "", 0
	for _, ft := range files {
		if !filepath.IsAbs(ft.AbsPath) {
			continue
		}
		parts := strings.Split(filepath.Clean(ft.AbsPath), string(filepath.Separator))
		if len(parts) < 5 {
			continue
		}
		cand := string(filepath.Separator) + filepath.Join(parts[1:5]...)
		counts[cand]++
		if counts[cand] > bestCount {
			best, bestCount = cand, counts[cand]
		}
	}
	return best
}

func fileStatIDs(st os.FileInfo) (int64, int64) {
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys != nil {
		return int64(sys.Dev), int64(sys.Ino)
	}
	return 0, 0
}

func hashFileHead(path string, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if maxBytes <= 0 {
		return "", nil
	}
	h := sha256.New()
	if maxBytes <= 8192 {
		if _, err := io.CopyN(h, f, maxBytes); err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if _, err := io.CopyN(h, f, 4096); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if _, err := f.Seek(maxBytes-4096, io.SeekStart); err != nil {
		return "", err
	}
	if _, err := io.CopyN(h, f, 4096); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sortedKeysCSV(m map[string]bool) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func prefixRunes(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	n := 0
	for i := range s {
		if n == maxChars {
			return s[:i]
		}
		n++
	}
	return s
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
