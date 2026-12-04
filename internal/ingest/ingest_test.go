package ingest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/store"
)

func boolPtr(b bool) *bool { return &b }

func TestTailingRotationDeletionAndReindex(t *testing.T) {
	home := t.TempDir()
	srcRoot := t.TempDir()
	projDir := filepath.Join(srcRoot, "projects", "-tmp-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(projDir, "s1.jsonl")

	line1 := `{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-12-01T00:00:01Z","cwd":"/tmp/repo","gitBranch":"ENG-1042-fix","turnOrigin":"human","message":{"role":"user","content":"Check ENG-1042 token ghp_1234567890abcdefghijklmnopqrstuvwxyz"}}` + "\n"
	line2 := `{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-12-01T00:00:02Z","message":{"role":"assistant","model":"opus","content":[{"type":"text","text":"Working on ENG-1042"}]}}` + "\n"
	line3 := `{"type":"user","uuid":"u2","sessionId":"s1","timestamp":"2026-12-01T00:00:03Z","cwd":"/tmp/repo","turnOrigin":"human","message":{"role":"user","content":"Second turn"}}` + "\n"
	partialHead := `{"type":"assistant","uuid":"a2","sessionId":"s1","timestamp":"2026-12-01T00:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Finished`
	partialTail := ` step two"}]}}` + "\n"

	if err := os.WriteFile(sessFile, []byte(line1+line2+line3+partialHead), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		HomeDir:        home,
		TicketPrefixes: []string{"ENG"},
		Sources: []config.SourceRoot{
			{Harness: "claude", Label: "test", Path: srcRoot, Enabled: boolPtr(true)},
		},
	}

	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pipe, err := NewPipeline(cfg, st)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	stats, err := pipe.Sync(ctx, SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.EventsAdded != 3 {
		t.Fatalf("first sync events = %d, want 3", stats.EventsAdded)
	}

	var firstBody string
	if err := st.Reader().QueryRowContext(ctx, `SELECT body FROM events WHERE session_id='claude:s1' AND seq=0`).Scan(&firstBody); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(firstBody, "ghp_123456") || !strings.Contains(firstBody, "[REDACTED:github_token]") {
		t.Fatalf("expected redaction in event body: %q", firstBody)
	}

	rawLines, err := st.Raw().ReadSession(ctx, "claude:s1")
	if err != nil || len(rawLines) != 3 {
		t.Fatalf("unexpected raw lines: len=%d err=%v", len(rawLines), err)
	}
	if strings.Contains(string(rawLines[0].Data), "ghp_123456") {
		t.Fatalf("secret leaked into raw.db: %s", string(rawLines[0].Data))
	}

	f, err := os.OpenFile(sessFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(partialTail)
	_ = f.Close()

	stats2, err := pipe.Sync(ctx, SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats2.EventsAdded != 1 {
		t.Fatalf("tail sync events = %d, want 1", stats2.EventsAdded)
	}

	rewritten := `{"type":"user","uuid":"r1","sessionId":"s1","timestamp":"2026-12-02T00:00:01Z","cwd":"/tmp/repo","turnOrigin":"human","message":{"role":"user","content":"Rotated session body"}}` + "\n"
	if err := os.WriteFile(sessFile, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}
	stats3, err := pipe.Sync(ctx, SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats3.EventsAdded != 1 {
		t.Fatalf("rotated sync events = %d, want 1", stats3.EventsAdded)
	}
	var evCount, ftsCount int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id='claude:s1' AND searchable=1`).Scan(&evCount)
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events_fts`).Scan(&ftsCount)
	if evCount != 1 || ftsCount != 1 {
		t.Fatalf("after rotation evCount=%d ftsCount=%d, want 1/1", evCount, ftsCount)
	}

	if err := os.Remove(sessFile); err != nil {
		t.Fatal(err)
	}
	stats4, err := pipe.Sync(ctx, SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats4.FilesMissing != 1 {
		t.Fatalf("missing count = %d, want 1", stats4.FilesMissing)
	}
	var missing int
	_ = st.Reader().QueryRowContext(ctx, `SELECT source_missing FROM sessions WHERE id='claude:s1'`).Scan(&missing)
	if missing != 1 {
		t.Fatalf("source_missing = %d, want 1", missing)
	}

	rebuilt, err := pipe.Reindex(ctx, "claude", "claude:s1")
	if err != nil || rebuilt != 1 {
		t.Fatalf("reindex rebuilt=%d err=%v", rebuilt, err)
	}
	var bodyAfter string
	_ = st.Reader().QueryRowContext(ctx, `SELECT body FROM events WHERE session_id='claude:s1' AND seq=0`).Scan(&bodyAfter)
	if bodyAfter != "Rotated session body" {
		t.Fatalf("unexpected body after reindex: %q", bodyAfter)
	}
}

func TestCursorSubagentPromptLinking(t *testing.T) {
	home := t.TempDir()
	cursorRoot := t.TempDir()
	chatDir := filepath.Join(cursorRoot, "empty-window", "agent-transcripts", "chat-1")
	subDir := filepath.Join(chatDir, "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	parent := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Monday, Nov 23, 2026, 10:53 AM (UTC+11)</timestamp>\n<user_query>Audit repos</user_query>"}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Task","input":{"description":"Scout A","subagent_type":"explore","model":"fast-model","prompt":"Inspect mobile-app ios AGENTS.md and skills thoroughly"}},{"type":"tool_use","name":"Task","input":{"description":"Scout B","subagent_type":"explore","model":"fast-model","prompt":"Inspect backend-api AGENTS.md and doc directory thoroughly"}}]}}` + "\n"
	childA := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Monday, Nov 23, 2026, 10:54 AM (UTC+11)</timestamp>\n<user_query>Inspect mobile-app ios AGENTS.md and skills thoroughly</user_query>"}]}}` + "\n"
	childB := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Monday, Nov 23, 2026, 10:54 AM (UTC+11)</timestamp>\n<user_query>Inspect backend-api AGENTS.md and doc directory thoroughly</user_query>"}]}}` + "\n"

	_ = os.WriteFile(filepath.Join(chatDir, "chat-1.jsonl"), []byte(parent), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "sub-a.jsonl"), []byte(childA), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "sub-b.jsonl"), []byte(childB), 0o644)

	cfg := config.Config{
		HomeDir: home,
		Sources: []config.SourceRoot{
			{Harness: "cursor", Label: "default", Path: cursorRoot, Enabled: boolPtr(true)},
		},
	}
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pipe, err := NewPipeline(cfg, st)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pipe.Sync(context.Background(), SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	var labelA, labelB, callA, callB string
	_ = st.Reader().QueryRow(`SELECT COALESCE(agent_label,''), COALESCE(spawn_call_id,'') FROM sessions WHERE id='cursor:sub-a'`).Scan(&labelA, &callA)
	_ = st.Reader().QueryRow(`SELECT COALESCE(agent_label,''), COALESCE(spawn_call_id,'') FROM sessions WHERE id='cursor:sub-b'`).Scan(&labelB, &callB)
	if labelA != "Scout A" || labelB != "Scout B" || callA == "" || callB == "" || callA == callB {
		t.Fatalf("unexpected subagent links: A=(%q,%q) B=(%q,%q)", labelA, callA, labelB, callB)
	}
}

func TestTitleFTSUpdateMetadataRedactionPairedPromptAndReindexParity(t *testing.T) {
	home := t.TempDir()
	srcRoot := t.TempDir()
	projDir := filepath.Join(srcRoot, "projects", "-tmp-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(projDir, "s2.jsonl")

	pad := strings.Repeat("x", 4500)
	line1 := `{"type":"ai-title","sessionId":"s2","aiTitle":"oldtitle Bearer Q7vK9mP2zR4xT6nL"}` + "\n"
	line2 := `{"type":"user","uuid":"u1","sessionId":"s2","timestamp":"2026-12-01T00:00:01Z","cwd":"/tmp/repo","turnOrigin":"human","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"Found ticket ENG-1042 ` + pad + `"},{"type":"text","text":"Now run the tests"}]}}` + "\n"
	if err := os.WriteFile(sessFile, []byte(line1+line2), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		HomeDir:        home,
		TicketPrefixes: []string{"ENG"},
		Sources:        []config.SourceRoot{{Harness: "claude", Label: "test", Path: srcRoot, Enabled: boolPtr(true)}},
	}
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pipe, err := NewPipeline(cfg, st)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := pipe.Sync(ctx, SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	var title string
	_ = st.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id='claude:s2'`).Scan(&title)
	if strings.Contains(title, "Q7vK9mP2zR4xT6nL") || !strings.Contains(title, "[REDACTED:bearer_token]") {
		t.Fatalf("expected redacted title, got %q", title)
	}

	var promptCount int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id='claude:s2' AND kind='user' AND body='Now run the tests'`).Scan(&promptCount)
	if promptCount != 1 {
		t.Fatalf("paired human prompt dropped: count=%d", promptCount)
	}

	var origOffset int64
	_ = st.Reader().QueryRowContext(ctx, `SELECT src_offset FROM events WHERE session_id='claude:s2' AND kind='user'`).Scan(&origOffset)

	f, err := os.OpenFile(sessFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"ai-title","sessionId":"s2","aiTitle":"newtitle"}` + "\n")
	_ = f.Close()

	if _, err := pipe.Sync(ctx, SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	var staleHits, freshHits int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sessions_fts WHERE sessions_fts MATCH 'oldtitle'`).Scan(&staleHits)
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sessions_fts WHERE sessions_fts MATCH 'newtitle'`).Scan(&freshHits)
	if staleHits != 0 || freshHits != 1 {
		t.Fatalf("sessions_fts stale=%d fresh=%d, want 0/1", staleHits, freshHits)
	}

	if _, err := pipe.Reindex(ctx, "claude", "claude:s2"); err != nil {
		t.Fatal(err)
	}
	var jiraAfterReindex int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM entities WHERE session_id='claude:s2' AND kind='jira' AND value='ENG-1042'`).Scan(&jiraAfterReindex)
	if jiraAfterReindex == 0 {
		t.Fatalf("reindex lost tool_result jira entity")
	}
	var reindexOffset int64
	_ = st.Reader().QueryRowContext(ctx, `SELECT src_offset FROM events WHERE session_id='claude:s2' AND kind='user'`).Scan(&reindexOffset)
	if reindexOffset != origOffset {
		t.Fatalf("reindex shifted src_offset: got %d, want %d", reindexOffset, origOffset)
	}

	rewritten := strings.Replace(line1+line2+`{"type":"ai-title","sessionId":"s2","aiTitle":"newtitle"}`+"\n", "Now run the tests", "Now run the build", 1)
	if err := os.WriteFile(sessFile, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pipe.Sync(ctx, SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	var buildCount int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id='claude:s2' AND body='Now run the build'`).Scan(&buildCount)
	if buildCount != 1 {
		t.Fatalf("equal-length end rewrite was not detected: buildCount=%d", buildCount)
	}
}

func TestCodexParentFirstSubagentLinking(t *testing.T) {
	home := t.TempDir()
	codexRoot := t.TempDir()
	dayDir := filepath.Join(codexRoot, "sessions", "2026", "12", "01")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}

	parentUUID := "019c0000-0000-7000-8000-000000000001"
	childUUID := "019c0000-0000-7000-8000-000000000002"
	parentFile := filepath.Join(dayDir, "rollout-2026-12-01T00-00-00-"+parentUUID+".jsonl")
	parentData := `{"timestamp":"2026-12-01T00:00:00Z","type":"session_meta","payload":{"id":"` + parentUUID + `","cwd":"/tmp/repo"}}` + "\n" +
		`{"timestamp":"2026-12-01T00:00:01Z","type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"call_spawn_1","arguments":"{\"message\":\"explore\"}"}}` + "\n" +
		`{"timestamp":"2026-12-01T00:00:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_spawn_1","output":"{\"agent_id\":\"` + childUUID + `\",\"nickname\":\"Scout\"}"}}` + "\n"
	if err := os.WriteFile(parentFile, []byte(parentData), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		HomeDir: home,
		Sources: []config.SourceRoot{{Harness: "codex", Label: "default", Path: codexRoot, Enabled: boolPtr(true)}},
	}
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pipe, err := NewPipeline(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := pipe.Sync(ctx, SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	childFile := filepath.Join(dayDir, "rollout-2026-12-01T00-00-03-"+childUUID+".jsonl")
	childData := `{"timestamp":"2026-12-01T00:00:03Z","type":"session_meta","payload":{"id":"` + childUUID + `","cwd":"/tmp/repo","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentUUID + `","depth":1,"agent_nickname":"Scout","agent_role":"explorer"}}}}}` + "\n"
	if err := os.WriteFile(childFile, []byte(childData), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pipe.Sync(ctx, SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	var spawnCallID string
	_ = st.Reader().QueryRowContext(ctx, `SELECT COALESCE(spawn_call_id,'') FROM sessions WHERE id=?`, "codex:"+childUUID).Scan(&spawnCallID)
	if spawnCallID != "call_spawn_1" {
		t.Fatalf("expected spawn_call_id=call_spawn_1 on late-arriving Codex child, got %q", spawnCallID)
	}
}
