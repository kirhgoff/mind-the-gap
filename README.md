# mind-the-gap

Local, lossless memory index for coding-agent sessions across **Claude Code**, **Codex**, and **Cursor**.

`mind-the-gap` copies the transcripts your coding agents already write to disk into a single local SQLite database (`memory.db` with FTS5 full-text search + zstd-compressed `raw.db` archive) and exposes them via a CLI and an MCP server. Nothing is summarized at ingest time, no LLM API calls are made, and secrets are redacted before storage.

## Features

- **Multi-harness indexing:** Claude Code (`~/.claude`), Codex (`~/.codex`), and Cursor (`~/.cursor/projects`), including subagent trees.
- **Fast incremental sync:** Parallel parsing, redaction, and zstd compression; incremental syncs check file metadata and tail-read appended lines in tens of milliseconds.
- **Git worktree grouping:** Collapses sibling worktrees (including deleted ones) under a single normalized project key (`host/owner/repo`) with repo-relative file paths.
- **Lossless + rebuildable:** `raw.db` stores redacted, zstd-compressed source lines so history survives source cleanup and can be reindexed (`mind-the-gap reindex`) without original files.
- **Secret redaction:** Redacts private keys, AWS/GitHub/Anthropic/OpenAI/Slack/Google keys, JWTs, URL basic auth, bearer/auth headers, and high-entropy secret assignments before writing to disk.
- **MCP server & CLI:** Five MCP tools (`sessions_list`, `sessions_search`, `sessions_read`, `sessions_query`, `describe`) backed by guarded read-only SQLite queries.

## Install

### Install with an agent

Point your coding agent at [`skills/install-mind-the-gap/SKILL.md`](skills/install-mind-the-gap/SKILL.md):

> Follow `https://raw.githubusercontent.com/kirhgoff/mind-the-gap/main/skills/install-mind-the-gap/SKILL.md` to install and configure `mind-the-gap` on this machine.

It installs the binary, wires the MCP server across detected harnesses, and installs the [`skills/mind-the-gap/SKILL.md`](skills/mind-the-gap/SKILL.md) usage skill (which uses MCP when available and falls back to the `--json` CLI in environments with an org MCP allowlist).

### Manual install

```sh
go install github.com/kirhgoff/mind-the-gap/cmd/mind-the-gap@latest
```

Or build from source:

```sh
CGO_ENABLED=0 go build -trimpath -o bin/mind-the-gap ./cmd/mind-the-gap
```

## Usage

```sh
mind-the-gap sync [--full] [--harness claude,codex,cursor] [--since 30d] [--budget 2s] [--quiet]
mind-the-gap list [--project P] [--since 7d] [--jira KEY] [--file PATH] [--text Q] [--all] [--json]
mind-the-gap search QUERY [--fts] [--project P] [--kinds …] [--tools] [--limit N] [--json]
mind-the-gap read SESSION [SEQ|FROM:TO] [--turn N] [--full] [--json]
mind-the-gap sql "SELECT …" [--max-rows N] [--timeout 5s] [--json|--csv]
mind-the-gap describe [TABLE] [--json]
mind-the-gap serve-mcp [--project-dir DIR] [--no-sync]
mind-the-gap doctor
mind-the-gap reindex [--harness H] [--session ID]
mind-the-gap forget [SESSION] [--project P] [--before DATE]
```

## MCP Setup

Cursor (`~/.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "mind-the-gap": {
      "command": "mind-the-gap",
      "args": ["serve-mcp", "--project-dir", "${workspaceFolder}"]
    }
  }
}
```

Claude Code:

```sh
claude mcp add --scope user mind-the-gap -- mind-the-gap serve-mcp
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.mind-the-gap]
command = "mind-the-gap"
args = ["serve-mcp"]
```

## Configuration

Data is stored in `~/.local/share/mind-the-gap` (override with `MIND_THE_GAP_HOME`). Optional configuration lives in `$MIND_THE_GAP_HOME/config.toml`:

```toml
ticket_prefixes = ["ENG", "OPS"]

[[sources]]
harness = "claude"
label = "default"
path = "~/.claude"

[[sources]]
harness = "codex"
label = "default"
path = "~/.codex"

[[sources]]
harness = "cursor"
label = "default"
path = "~/.cursor/projects"

[[projects]]
key = "github.com/acme-org/acme-app"
name = "acme-app"
paths = ["~/Projects/acme-app/**"]

[[redact]]
name = "internal_token"
pattern = "tok_[A-Za-z0-9]{24,}"
```

## License

[MIT](LICENSE)
