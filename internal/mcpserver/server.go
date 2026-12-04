package mcpserver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/query"
	"github.com/kirhgoff/mind-the-gap/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func New(eng *query.Engine, st *store.Store, version string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "mind-the-gap",
		Version: version,
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "sessions_list",
		Description: "List past coding-agent sessions across Claude Code, Codex, Cursor, and configured adapters, with filters for project, harness, date, branch, Jira/Linear key, file path, or text.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in query.ListRequest) (*mcp.CallToolResult, query.ListResult, error) {
		start := time.Now()
		res, err := eng.SessionsList(ctx, in)
		logCall(st, "sessions_list", in, start, len(res.Sessions), err)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "sessions_search",
		Description: "Run SQLite FTS5 full-text search across past coding-agent event logs, returning ranked snippets with session_id and seq pointers for verbatim follow-up reads.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in query.SearchRequest) (*mcp.CallToolResult, query.SearchResult, error) {
		start := time.Now()
		res, err := eng.SessionsSearch(ctx, in)
		logCall(st, "sessions_search", in, start, len(res.Hits), err)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "sessions_read",
		Description: "Read a verbatim window of events from a single session (by from_seq/to_seq, around_seq+context, or turn), with optional full overflow text and resume command.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in query.ReadRequest) (*mcp.CallToolResult, query.ReadResult, error) {
		start := time.Now()
		res, err := eng.SessionsRead(ctx, in)
		logCall(st, "sessions_read", in, start, len(res.Events), err)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "sessions_query",
		Description: "Run read-only SQL queries against the mind-the-gap SQLite index (sessions, events, tool_calls, files_touched, entities, projects, events_fts, sessions_fts).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in query.SQLRequest) (*mcp.CallToolResult, query.SQLResult, error) {
		start := time.Now()
		res, err := eng.SessionsQuery(ctx, in)
		logCall(st, "sessions_query", in, start, res.RowCount, err)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "describe",
		Description: "Inspect mind-the-gap table schemas, event kind counts, harness stats, indexed projects, harness quirks, and example SQL queries.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in query.DescribeRequest) (*mcp.CallToolResult, query.DescribeResult, error) {
		start := time.Now()
		res, err := eng.Describe(ctx, in)
		logCall(st, "describe", in, start, len(res.Projects), err)
		return nil, res, err
	})

	return srv
}

func ServeStdio(ctx context.Context, eng *query.Engine, st *store.Store, version string) error {
	srv := New(eng, st, version)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func logCall(st *store.Store, tool string, args any, start time.Time, rows int, err error) {
	if st == nil {
		return
	}
	argsBytes, _ := json.Marshal(args)
	st.LogMCPCall(context.Background(), start.UTC().Format(time.RFC3339), tool, string(argsBytes), time.Since(start).Milliseconds(), rows, err != nil)
}
