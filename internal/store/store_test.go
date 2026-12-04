package store

import (
	"context"
	"testing"
)

func TestStoreSchemaFTSAndReadOnly(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO sessions(id, harness, native_id, file_path, time_quality, adapter_version, updated_at)
		 VALUES ('claude:s1', 'claude', 's1', '/tmp/s1.jsonl', 'exact', 1, '2026-12-04T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, searchable)
		 VALUES ('claude:s1', 0, 1, '2026-12-04T00:00:01Z', 'user', 'user', 'fix flaky snapshot test in CheckoutView', 40, 1),
		        ('claude:s1', 1, 1, '2026-12-04T00:00:02Z', 'meta', 'system', 'boilerplate hidden_token_xyz', 28, 0)`)
	if err != nil {
		t.Fatal(err)
	}

	var count int
	if err := st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events_fts WHERE events_fts MATCH 'snapshot'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("got %d FTS matches, want 1", count)
	}

	if err := st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events_fts WHERE events_fts MATCH 'hidden_token_xyz'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("non-searchable event indexed in FTS: %d", count)
	}

	if _, err := st.Reader().ExecContext(ctx, `DELETE FROM events`); err == nil {
		t.Fatal("expected read-only pool to reject DELETE")
	}

	if err := st.Raw().AppendBatch(ctx, "claude:s1", []RawLine{{LineNo: 0, Offset: 0, Data: []byte(`{"ok":true}`)}}); err != nil {
		t.Fatal(err)
	}
	gotRaw, err := st.Raw().ReadSession(ctx, "claude:s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotRaw) != 1 || string(gotRaw[0].Data) != `{"ok":true}` {
		t.Fatalf("unexpected raw lines: %+v", gotRaw)
	}
}
