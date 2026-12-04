package cli

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/ingest"
	"github.com/kirhgoff/mind-the-gap/internal/mcpserver"
	"github.com/kirhgoff/mind-the-gap/internal/query"
	"github.com/kirhgoff/mind-the-gap/internal/store"
)

const Version = "0.1.0"

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return 0
	}
	if args[0] == "version" {
		fmt.Fprintf(stdout, "mind-the-gap %s\n", Version)
		return 0
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "load config: %v\n", err)
		return 1
	}
	st, err := store.Open(cfg.HomeDir)
	if err != nil {
		fmt.Fprintf(stderr, "open store: %v\n", err)
		return 1
	}
	defer st.Close()
	pipe, err := ingest.NewPipeline(cfg, st)
	if err != nil {
		fmt.Fprintf(stderr, "init pipeline: %v\n", err)
		return 1
	}

	eng := func(dir string, noSync bool) *query.Engine { return query.NewEngine(cfg, st, pipe, dir, noSync) }
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "sync":
		return runSync(ctx, pipe, rest, stdout, stderr)
	case "list":
		return runList(ctx, eng, rest, stdout, stderr)
	case "search":
		return runSearch(ctx, eng, rest, stdout, stderr)
	case "read":
		return runRead(ctx, eng, rest, stdout, stderr)
	case "sql":
		return runSQL(ctx, eng, rest, stdout, stderr)
	case "describe":
		return runDescribe(ctx, eng, rest, stdout, stderr)
	case "serve-mcp":
		fs := newFlagSet("serve-mcp", stderr)
		projDir, noSync := fs.String("project-dir", "", ""), fs.Bool("no-sync", false, "")
		if parseFlagsFlex(fs, rest) != nil {
			return 2
		}
		if err := mcpserver.ServeStdio(ctx, eng(*projDir, *noSync), st, Version); err != nil {
			fmt.Fprintf(stderr, "serve-mcp error: %v\n", err)
			return 1
		}
		return 0
	case "doctor":
		return runDoctor(ctx, cfg, st, pipe, stdout)
	case "reindex":
		fs := newFlagSet("reindex", stderr)
		h, s := fs.String("harness", "", ""), fs.String("session", "", "")
		if parseFlagsFlex(fs, rest) != nil {
			return 2
		}
		n, err := pipe.Reindex(ctx, *h, *s)
		if err != nil {
			fmt.Fprintf(stderr, "reindex error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "reindexed %d sessions from raw.db\n", n)
		return 0
	case "forget":
		fs := newFlagSet("forget", stderr)
		proj, before := fs.String("project", "", ""), fs.String("before", "", "")
		if parseFlagsFlex(fs, rest) != nil {
			return 2
		}
		n, err := pipe.Forget(ctx, fs.Arg(0), *proj, *before)
		if err != nil {
			fmt.Fprintf(stderr, "forget error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "removed %d sessions\n", n)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", cmd)
		printUsage(stderr)
		return 2
	}
}

type engineFn func(dir string, noSync bool) *query.Engine

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func runSync(ctx context.Context, pipe *ingest.Pipeline, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("sync", stderr)
	full, harness, since, budget, quiet := fs.Bool("full", false, ""), fs.String("harness", "", ""), fs.String("since", "", ""), fs.Duration("budget", 0, ""), fs.Bool("quiet", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	opts := ingest.SyncOptions{Full: *full, Budget: *budget}
	if *harness != "" {
		opts.Harnesses = strings.Split(*harness, ",")
	}
	if *since != "" {
		t, err := query.ParseTimeBound(*since)
		if err != nil {
			fmt.Fprintf(stderr, "invalid --since: %v\n", err)
			return 2
		}
		opts.Since = t
	}
	stats, err := pipe.Sync(ctx, opts)
	if err != nil {
		fmt.Fprintf(stderr, "sync error: %v\n", err)
		return 1
	}
	if !*quiet {
		if stats.InProgress {
			fmt.Fprintln(stdout, "sync already in progress")
		} else {
			fmt.Fprintf(stdout, "synced in %s: scanned=%d updated=%d skipped=%d missing=%d events=%d errors=%d\n",
				stats.Duration.Round(time.Millisecond), stats.FilesScanned, stats.FilesUpdated, stats.FilesSkipped, stats.FilesMissing, stats.EventsAdded, stats.Errors)
		}
	}
	return 0
}

func runList(ctx context.Context, eng engineFn, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("list", stderr)
	proj, harness, since, until := fs.String("project", "", ""), fs.String("harness", "", ""), fs.String("since", "", ""), fs.String("until", "", "")
	branch, jira, file, text := fs.String("branch", "", ""), fs.String("jira", "", ""), fs.String("file", "", ""), fs.String("text", "", "")
	all, limit, asJSON, noSync := fs.Bool("all", false, ""), fs.Int("limit", 20, ""), fs.Bool("json", false, ""), fs.Bool("no-sync", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	req := query.ListRequest{Project: *proj, Since: *since, Until: *until, Branch: *branch, Jira: *jira, File: *file, Text: *text, IncludeSubagents: *all, Limit: *limit}
	if *harness != "" {
		req.Harness = strings.Split(*harness, ",")
	}
	res, err := eng("", *noSync).SessionsList(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "list error: %v\n", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, res)
		return 0
	}
	fmt.Fprintf(stdout, "Sessions (%d of %d):\n", len(res.Sessions), res.Total)
	for _, s := range res.Sessions {
		title := s.Title
		if title == "" {
			title = s.FirstPrompt
		}
		if title = strings.Join(strings.Fields(title), " "); len(title) > 90 {
			title = title[:90] + "…"
		}
		fmt.Fprintf(stdout, "  %s  %-6s  %-10s  turns=%-3d  %s\n", s.ID, s.Harness, shortDate(s.StartedAt), s.NTurns, title)
	}
	return 0
}

func runSearch(ctx context.Context, eng engineFn, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("search", stderr)
	fts, proj, harness, since := fs.Bool("fts", false, ""), fs.String("project", "", ""), fs.String("harness", "", ""), fs.String("since", "", "")
	kinds, tools, limit, asJSON, noSync := fs.String("kinds", "", ""), fs.Bool("tools", false, ""), fs.Int("limit", 15, ""), fs.Bool("json", false, ""), fs.Bool("no-sync", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	q := strings.Join(fs.Args(), " ")
	if q == "" {
		fmt.Fprintln(stderr, "usage: mind-the-gap search [flags] QUERY")
		return 2
	}
	req := query.SearchRequest{Query: q, Project: *proj, Since: *since, Limit: *limit}
	if *fts {
		req.Mode = "fts"
	}
	if *harness != "" {
		req.Harness = strings.Split(*harness, ",")
	}
	if *kinds != "" {
		req.Kinds = strings.Split(*kinds, ",")
	} else if *tools {
		req.Kinds = []string{"user", "assistant", "summary", "system", "tool_call", "tool_result"}
	}
	res, err := eng("", *noSync).SessionsSearch(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "search error: %v\n", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, res)
		return 0
	}
	fmt.Fprintf(stdout, "Hits (%d shown, %d matched):\n", len(res.Hits), res.TotalHits)
	for _, h := range res.Hits {
		fmt.Fprintf(stdout, "  %s:%d  [%s] %s  %s\n    %s\n", h.SessionID, h.Seq, h.Kind, shortDate(h.TS), strings.Join(strings.Fields(h.SessionTitle), " "), strings.ReplaceAll(h.Snippet, "\n", " "))
	}
	return 0
}

func runRead(ctx context.Context, eng engineFn, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("read", stderr)
	turn, full, maxChars, asJSON, noSync := fs.Int64("turn", -1, ""), fs.Bool("full", false, ""), fs.Int("max-chars", 12000, ""), fs.Bool("json", false, ""), fs.Bool("no-sync", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "usage: mind-the-gap read [flags] SESSION [SEQ|FROM:TO]")
		return 2
	}
	req := query.ReadRequest{SessionID: pos[0], Full: *full, MaxChars: *maxChars}
	if *turn >= 0 {
		req.Turn = turn
	}
	if len(pos) > 1 {
		if a, b, ok := strings.Cut(pos[1], ":"); ok {
			if from, err := strconv.ParseInt(a, 10, 64); err == nil {
				req.FromSeq = &from
			}
			if to, err := strconv.ParseInt(b, 10, 64); err == nil {
				req.ToSeq = &to
			}
		} else if seq, err := strconv.ParseInt(pos[1], 10, 64); err == nil {
			req.AroundSeq = &seq
		}
	}
	res, err := eng("", *noSync).SessionsRead(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "read error: %v\n", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, res)
		return 0
	}
	fmt.Fprintf(stdout, "Session %s (%s) project=%s branch=%s\n", res.Session.ID, res.Session.Harness, res.Session.Project, res.Session.Branch)
	if res.Session.ResumeCommand != "" {
		fmt.Fprintf(stdout, "Resume: %s\n", res.Session.ResumeCommand)
	}
	for _, ev := range res.Events {
		fmt.Fprintf(stdout, "\n[%d | turn %d | %s %s]\n%s\n", ev.Seq, ev.Turn, ev.Kind, ev.ToolName, ev.Body)
	}
	if res.NextFromSeq != nil {
		fmt.Fprintf(stdout, "\n-- more events available: next_from_seq=%d --\n", *res.NextFromSeq)
	}
	return 0
}

func runSQL(ctx context.Context, eng engineFn, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("sql", stderr)
	maxRows, timeout := fs.Int("max-rows", 200, ""), fs.Duration("timeout", 5*time.Second, "")
	asJSON, asCSV, noSync := fs.Bool("json", false, ""), fs.Bool("csv", false, ""), fs.Bool("no-sync", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	stmt := strings.Join(fs.Args(), " ")
	if stmt == "" {
		fmt.Fprintln(stderr, `usage: mind-the-gap sql [flags] "SELECT ..."`)
		return 2
	}
	res, err := eng("", *noSync).SessionsQuery(ctx, query.SQLRequest{SQL: stmt, MaxRows: *maxRows, TimeoutMS: int(timeout.Milliseconds())})
	if err != nil {
		fmt.Fprintf(stderr, "sql error: %v\n", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, res)
		return 0
	}
	if *asCSV {
		w := csv.NewWriter(stdout)
		_ = w.Write(res.Columns)
		for _, r := range res.Rows {
			rec := make([]string, len(r))
			for i, v := range r {
				if v != nil {
					rec[i] = fmt.Sprint(v)
				}
			}
			_ = w.Write(rec)
		}
		w.Flush()
		return 0
	}
	fmt.Fprintln(stdout, strings.Join(res.Columns, "\t"))
	for _, r := range res.Rows {
		cells := make([]string, len(r))
		for i, v := range r {
			if v == nil {
				cells[i] = "NULL"
			} else {
				cells[i] = strings.ReplaceAll(fmt.Sprint(v), "\t", " ")
			}
		}
		fmt.Fprintln(stdout, strings.Join(cells, "\t"))
	}
	if res.Truncated {
		fmt.Fprintf(stderr, "(truncated at %d rows)\n", res.RowCount)
	}
	return 0
}

func runDescribe(ctx context.Context, eng engineFn, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("describe", stderr)
	asJSON, noSync := fs.Bool("json", false, ""), fs.Bool("no-sync", false, "")
	if parseFlagsFlex(fs, args) != nil {
		return 2
	}
	res, err := eng("", *noSync).Describe(ctx, query.DescribeRequest{Table: fs.Arg(0)})
	if err != nil {
		fmt.Fprintf(stderr, "describe error: %v\n", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, res)
		return 0
	}
	fmt.Fprintf(stdout, "mind-the-gap store (%s)\nLast sync: %s\nHarnesses:\n", res.DBPath, res.LastSyncAt)
	for _, h := range res.Harnesses {
		fmt.Fprintf(stdout, "  %-8s sessions=%-5d range=%s .. %s\n", h.Harness, h.Sessions, shortDate(h.MinDate), shortDate(h.MaxDate))
	}
	fmt.Fprintln(stdout, "\nTop projects:")
	for _, p := range res.Projects {
		if p.Sessions > 0 {
			fmt.Fprintf(stdout, "  %-45s sessions=%d\n", p.ProjectKey, p.Sessions)
		}
	}
	fmt.Fprintln(stdout, "\nEvent kinds:")
	for k, c := range res.EventKinds {
		fmt.Fprintf(stdout, "  %-12s %d\n", k, c)
	}
	return 0
}

func runDoctor(ctx context.Context, cfg config.Config, st *store.Store, pipe *ingest.Pipeline, stdout io.Writer) int {
	fmt.Fprintf(stdout, "mind-the-gap doctor (v%s)\nHome: %s\n", Version, cfg.HomeDir)
	for _, pair := range [][2]string{{"memory.db", st.DBPath()}, {"raw.db", st.Raw().Path()}} {
		if fi, err := os.Stat(pair[1]); err == nil {
			fmt.Fprintf(stdout, "  DB %s: %.1f MB (mode %o)\n", pair[0], float64(fi.Size())/(1024*1024), fi.Mode().Perm())
		}
	}
	fmt.Fprintln(stdout, "\nSources:")
	for _, s := range cfg.Sources {
		state := "ok"
		if !s.IsEnabled() {
			state = "disabled"
		} else if _, err := os.Stat(s.Path); err != nil {
			state = "missing"
		}
		fmt.Fprintf(stdout, "  %-8s %-8s %-45s %s\n", s.Harness, s.Label, s.Path, state)
	}
	fmt.Fprintf(stdout, "\nTicket prefixes: %s\n", strings.Join(pipe.Extractor().Prefixes(), ", "))
	var totalFiles, errFiles int
	_ = st.Reader().QueryRowContext(ctx, `SELECT count(*), SUM(CASE WHEN status='error' THEN 1 ELSE 0 END) FROM ingest_state`).Scan(&totalFiles, &errFiles)
	fmt.Fprintf(stdout, "Ingested files: %d (errors: %d)\n", totalFiles, errFiles)
	if _, err := st.Writer().ExecContext(ctx, `INSERT INTO events_fts(events_fts) VALUES('integrity-check')`); err != nil {
		fmt.Fprintf(stdout, "FTS5 integrity: ERROR (%v)\n", err)
	} else {
		fmt.Fprintln(stdout, "FTS5 integrity: OK")
	}
	return 0
}

func parseFlagsFlex(fs *flag.FlagSet, args []string) error {
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			name, _, hasEq := strings.Cut(strings.TrimLeft(a, "-"), "=")
			flagArgs = append(flagArgs, a)
			if !hasEq {
				if fl := fs.Lookup(name); fl != nil {
					if bf, ok := fl.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flagArgs = append(flagArgs, args[i])
						}
					}
				}
			}
			continue
		}
		posArgs = append(posArgs, a)
	}
	return fs.Parse(append(flagArgs, posArgs...))
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func shortDate(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `mind-the-gap — local lossless coding-agent memory index

Commands:
  sync      [--full] [--harness claude,codex,cursor] [--since 30d] [--budget 2s] [--quiet]
  list      [--project P] [--since 7d] [--jira KEY] [--file PATH] [--text Q] [--all] [--json]
  search    QUERY [--fts] [--project P] [--kinds …] [--tools] [--limit N] [--json]
  read      SESSION [SEQ|FROM:TO] [--turn N] [--full] [--json]
  sql       "SELECT …" [--max-rows N] [--timeout 5s] [--json|--csv]
  describe  [TABLE] [--json]
  serve-mcp [--project-dir DIR] [--no-sync]
  doctor
  reindex   [--harness H] [--session ID]
  forget    [SESSION] [--project P] [--before DATE]
  version`)
}
