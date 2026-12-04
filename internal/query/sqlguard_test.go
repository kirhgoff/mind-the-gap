package query

import (
	"context"
	"strings"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/store"
)

func TestSQLGuardRejectsUnsafeAndAcceptsSafe(t *testing.T) {
	rejected := []string{
		"INSERT INTO meta VALUES ('a','b')",
		"UPDATE sessions SET title = 'x'",
		"DELETE FROM events",
		"DROP TABLE events",
		"ATTACH 'raw.db' AS r",
		"PRAGMA writable_schema=1",
		"SELECT 1; DELETE FROM events",
		"SELECT load_extension('evil')",
		"VACUUM",
		"REINDEX",
	}
	for _, q := range rejected {
		if _, err := ValidateReadOnlySQL(q); err == nil {
			t.Fatalf("expected rejection for %q", q)
		}
	}

	accepted := []string{
		"SELECT count(*) FROM events",
		"WITH x AS (SELECT 1 AS n) SELECT * FROM x",
		"EXPLAIN QUERY PLAN SELECT * FROM sessions",
		"PRAGMA table_info(events)",
		"PRAGMA table_list",
		"SELECT 'DELETE FROM events' AS lit",
		"SELECT 1 AS [a;b]",
	}
	for _, q := range accepted {
		if _, err := ValidateReadOnlySQL(q); err != nil {
			t.Fatalf("unexpected rejection for %q: %v", q, err)
		}
	}
}

func TestSQLGuardTimeoutAndRowCap(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	res, err := RunReadOnlySQL(ctx, st.Reader(), SQLRequest{
		SQL:     "WITH RECURSIVE cnt(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM cnt WHERE x < 100) SELECT x FROM cnt",
		MaxRows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 10 || !res.Truncated {
		t.Fatalf("got row_count=%d truncated=%v, want 10/true", res.RowCount, res.Truncated)
	}

	_, err = RunReadOnlySQL(ctx, st.Reader(), SQLRequest{
		SQL:       "WITH RECURSIVE cnt(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM cnt WHERE x < 1000000000) SELECT sum(x) FROM cnt",
		TimeoutMS: 50,
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timed out") && !strings.Contains(strings.ToLower(err.Error()), "interrupt") {
		t.Fatalf("expected timeout/interrupt error, got %v", err)
	}
}
