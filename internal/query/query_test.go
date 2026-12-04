package query

import (
	"context"
	"strings"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/store"
)

func TestSearchPlainSafetyKindsAndReadOverflow(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO sessions(id, harness, native_id, file_path, title, time_quality, n_events, n_turns, adapter_version, updated_at)
		 VALUES ('claude:s1', 'claude', 's1', '/tmp/s1.jsonl', 'ENG-1042 work', 'exact', 5, 1, 1, '2026-12-04T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	huge := strings.Repeat("alpha ", 15000) + "UNIQUE_END_MARKER"
	capped, overflow, truncated := adapter.CapBody(huge)
	if !truncated || overflow == "" {
		t.Fatal("expected huge body to truncate")
	}

	res, err := st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, truncated, searchable)
		 VALUES ('claude:s1', 0, 1, '2026-12-04T00:00:01Z', 'user', 'user', 'ENG-1042 "quoted" foo:bar (x special query test', 46, 0, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	_ = res
	resBig, err := st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, truncated, searchable)
		 VALUES ('claude:s1', 1, 1, '2026-12-04T00:00:02Z', 'assistant', 'assistant', ?, ?, 1, 1)`, capped, len(capped))
	if err != nil {
		t.Fatal(err)
	}
	bigID, _ := resBig.LastInsertId()
	_, _ = st.Writer().ExecContext(ctx, `INSERT INTO event_overflow(event_id, full_body) VALUES (?, ?)`, bigID, overflow)
	_, _ = st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, truncated, searchable)
		 VALUES ('claude:s1', 2, 1, '2026-12-04T00:00:03Z', 'thinking', 'assistant', 'secret_thinking_phrase_only', 27, 0, 1),
		        ('claude:s1', 3, 1, '2026-12-04T00:00:04Z', 'tool_result', 'tool', 'tool_result_phrase_only', 23, 0, 1),
		        ('claude:s1', 4, 1, '2026-12-04T00:00:05Z', 'assistant', 'assistant', 'final answer summary', 20, 0, 1)`)

	eng := NewEngine(config.Config{HomeDir: home}, st, nil, "", true)

	sr, err := eng.SessionsSearch(ctx, SearchRequest{Query: `ENG-1042 "quoted" foo:bar (x`, Mode: "plain"})
	if err != nil {
		t.Fatalf("plain search with punctuation failed: %v", err)
	}
	if len(sr.Hits) != 1 {
		t.Fatalf("got %d hits, want 1", len(sr.Hits))
	}

	thinkDefault, err := eng.SessionsSearch(ctx, SearchRequest{Query: "secret_thinking_phrase_only"})
	if err != nil || len(thinkDefault.Hits) != 0 {
		t.Fatalf("thinking should be excluded by default: hits=%d err=%v", len(thinkDefault.Hits), err)
	}
	thinkOptIn, err := eng.SessionsSearch(ctx, SearchRequest{Query: "secret_thinking_phrase_only", Kinds: []string{"thinking"}})
	if err != nil || len(thinkOptIn.Hits) != 1 {
		t.Fatalf("thinking opt-in failed: hits=%d err=%v", len(thinkOptIn.Hits), err)
	}
	toolDefault, err := eng.SessionsSearch(ctx, SearchRequest{Query: "tool_result_phrase_only"})
	if err != nil || len(toolDefault.Hits) != 0 {
		t.Fatalf("tool_result should be excluded by default: hits=%d err=%v", len(toolDefault.Hits), err)
	}

	from := int64(0)
	rr, err := eng.SessionsRead(ctx, ReadRequest{SessionID: "claude:s1", FromSeq: &from, MaxChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Events) != 1 || rr.NextFromSeq == nil || *rr.NextFromSeq != 1 {
		t.Fatalf("expected stop at event boundary with next_from_seq=1, got len=%d next=%v", len(rr.Events), rr.NextFromSeq)
	}

	seq1 := int64(1)
	rrFull, err := eng.SessionsRead(ctx, ReadRequest{SessionID: "claude:s1", FromSeq: &seq1, ToSeq: &seq1, Full: true, MaxChars: 200000})
	if err != nil {
		t.Fatal(err)
	}
	if len(rrFull.Events) != 1 || !strings.Contains(rrFull.Events[0].Body, "UNIQUE_END_MARKER") || len(rrFull.Events[0].Body) != len(huge) {
		t.Fatalf("expected full overflow body of len %d, got len %d", len(huge), len(rrFull.Events[0].Body))
	}
}

func TestGroupedSearchDoesNotUnderfillAndCountsAllHits(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO sessions(id, harness, native_id, file_path, title, time_quality, n_events, n_turns, adapter_version, updated_at)
		 VALUES ('claude:a', 'claude', 'a', '/tmp/a.jsonl', 'Session A', 'exact', 7, 1, 1, '2026-12-04T00:00:00Z'),
		        ('claude:b', 'claude', 'b', '/tmp/b.jsonl', 'Session B', 'exact', 1, 1, 1, '2026-12-03T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		_, err = st.Writer().ExecContext(ctx,
			`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, searchable)
			 VALUES ('claude:a', ?, 1, '2026-12-04T00:00:01Z', 'assistant', 'assistant', 'needle_group_token hit', 22, 1)`, i)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, searchable)
		 VALUES ('claude:b', 0, 1, '2026-12-03T00:00:01Z', 'assistant', 'assistant', 'needle_group_token hit', 22, 1)`)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(config.Config{HomeDir: home}, st, nil, "", true)
	res, err := eng.SessionsSearch(ctx, SearchRequest{
		Query:      "needle_group_token",
		Order:      "recent",
		Limit:      2,
		PerSession: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 || res.TotalHits != 8 {
		t.Fatalf("got len(hits)=%d total=%d, want 2/8", len(res.Hits), res.TotalHits)
	}
}
