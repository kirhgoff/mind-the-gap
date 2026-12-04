---
name: mind-the-gap
description: Recall past coding-agent sessions across Claude Code, Codex, and Cursor. Use when the user references earlier work ("last time", prior decisions, PRs, tickets, debugging history), asks what changed in a file or branch, or needs context from another harness before re-asking.
---

Search and read local past coding-agent sessions indexed by `mind-the-gap`. Prefer the `mind-the-gap` MCP tools when present in your session; when the MCP server is unavailable (for example, blocked by an org MCP allowlist), run the `mind-the-gap` CLI directly with `--json`. Both hit the same local SQLite index and run an automatic incremental sync before querying.

## Workflow

1. **Locate candidate sessions or hits**
   - Known topic, error, symbol, or ticket: run `sessions_search` (CLI: `mind-the-gap search --project current --json "<query>"`). Drop `--project current` when searching across repositories.
   - Browsing by time, branch, ticket, or file: run `sessions_list` (CLI: `mind-the-gap list --project current --since 14d --json`).
   - Aggregate or cross-session questions (files touched, tool errors, ticket timelines): run `describe` to inspect the schema, then `sessions_query` (CLI: `mind-the-gap sql "<SELECT ...>" --json`).
   - *Done when you have exact `(session_id, seq)` pointers for the relevant turns.*

2. **Read verbatim context**
   - Fetch the surrounding turns with `sessions_read` (`around_seq` + `context`, or `from_seq`/`to_seq`, or `turn`; CLI: `mind-the-gap read <session_id> <seq> --json` or `<from>:<to>`).
   - Pass `full: true` / `--full` only when a truncated body needs expansion.
   - *Done when the answer is backed by verbatim events rather than snippets alone.*

3. **Cite sources**
   - Cite every recalled fact with `<session_id>:<seq>` (and date/harness when helpful) so the user or a follow-up agent can jump straight to the exact turn.

## CLI fallback reference

```sh
mind-the-gap list   [--project current|<name>] [--since 7d] [--jira KEY] [--file PATH] [--text Q] [--all] [--limit 20] --json
mind-the-gap search [--project current|<name>] [--since 30d] [--tools] [--fts] [--limit 15] --json "<query>"
mind-the-gap read   <session_id> [<seq>|<from>:<to>] [--turn N] [--full] --json
mind-the-gap sql    "SELECT ..." [--max-rows 200] --json
mind-the-gap describe [TABLE] --json
```

Notes:
- Default `sessions_search` searches `user`, `assistant`, `summary`, and `system` events; add `kinds` / `--tools` to include tool calls and outputs.
- Default `sessions_list` hides subagents; add `include_subagents: true` / `--all` to include them.
- `mode: "plain"` (CLI default) quotes special characters safely; use `mode: "fts"` / `--fts` for boolean/prefix FTS5 queries.
