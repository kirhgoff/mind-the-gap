package mcpserver

import (
	"context"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/query"
	"github.com/kirhgoff/mind-the-gap/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPServerRoundTripAndLogging(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO sessions(id, harness, native_id, file_path, title, time_quality, n_events, n_turns, adapter_version, updated_at)
		 VALUES ('claude:s1', 'claude', 's1', '/tmp/s1.jsonl', 'Debug snapshot test', 'exact', 1, 1, 1, '2026-12-04T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Writer().ExecContext(ctx,
		`INSERT INTO events(session_id, seq, turn, ts, kind, role, body, body_chars, searchable)
		 VALUES ('claude:s1', 0, 1, '2026-12-04T00:00:01Z', 'user', 'user', 'How do we run snapshot tests in acme-app?', 43, 1)`)
	if err != nil {
		t.Fatal(err)
	}

	eng := query.NewEngine(config.Config{HomeDir: home}, st, nil, "", true)
	srv := New(eng, st, "0.1.0")

	t1, t2 := mcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cliSess, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cliSess.Close()

	tools, err := cliSess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 5 {
		t.Fatalf("got %d tools, want 5", len(tools.Tools))
	}

	calls := []mcp.CallToolParams{
		{Name: "describe", Arguments: map[string]any{}},
		{Name: "sessions_list", Arguments: map[string]any{}},
		{Name: "sessions_search", Arguments: map[string]any{"query": "snapshot"}},
		{Name: "sessions_read", Arguments: map[string]any{"session_id": "claude:s1"}},
		{Name: "sessions_query", Arguments: map[string]any{"sql": "SELECT id, title FROM sessions"}},
	}
	for _, call := range calls {
		res, err := cliSess.CallTool(ctx, &call)
		if err != nil {
			t.Fatalf("tool %s error: %v", call.Name, err)
		}
		if res.IsError {
			t.Fatalf("tool %s returned tool error: %+v", call.Name, res.Content)
		}
	}

	var logged int
	if err := st.Reader().QueryRowContext(ctx, `SELECT count(*) FROM mcp_calls`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != 5 {
		t.Fatalf("mcp_calls logged = %d, want 5", logged)
	}
}
