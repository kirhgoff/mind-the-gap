---
name: install-mind-the-gap
description: Install mind-the-gap, configure local transcript sources, register its MCP server across detected harnesses, sync, and verify.
disable-model-invocation: true
---

Install `mind-the-gap` on this machine, wire it into every installed coding-agent harness (Claude Code, Codex, Cursor), add a context pointer to the user's global agent instructions, and verify the live index.

Follow the steps in order. Preserve all existing user configuration and follow symlinks so edits land in whatever source-controlled or local file owns them.

## Steps

1. **Audit the machine**
   - Check whether `go` is installed (`go version`) and whether a local checkout of `mind-the-gap` exists in the current directory.
   - Discover every installed harness and profile directory:
     - Claude Code: `~/.claude`, any `~/.claude-*` directories containing `projects/`, and `$CLAUDE_CONFIG_DIR` if set.
     - Codex: `~/.codex`.
     - Cursor: `~/.cursor` and `~/.cursor/projects`.
   - Inspect each harness's MCP config file (`~/.cursor/mcp.json`, `~/.codex/config.toml`, Claude's user MCP config) and the user's global agent instruction files (`AGENTS.md`, `CLAUDE.md`) for symlinks (`ls -l` / `readlink`) so subsequent edits respect how the user manages their configs.
   - *Done when every harness, profile directory, and config symlink target on this machine is accounted for.*

2. **Install the binary to a stable absolute path**
   - Choose a fixed absolute executable path outside ephemeral version-manager shims (GUI apps such as Cursor and Codex desktop rarely inherit interactive shell `PATH`). Prefer `~/.local/bin/mind-the-gap` (create `~/.local/bin` if needed and ensure it is on `PATH`).
   - Build from the current checkout when inside the `mind-the-gap` repo:
     ```sh
     CGO_ENABLED=0 go build -trimpath -o ~/.local/bin/mind-the-gap ./cmd/mind-the-gap
     ```
     Otherwise install from GitHub and place or copy the binary at `~/.local/bin/mind-the-gap`:
     ```sh
     GOBIN=~/.local/bin CGO_ENABLED=0 go install -trimpath github.com/kirhgoff/mind-the-gap/cmd/mind-the-gap@latest
     ```
   - Resolve the absolute path (`BIN="$HOME/.local/bin/mind-the-gap"`) and use it verbatim in all later steps.
   - *Done when `"$BIN" version` exits `0`.*

3. **Configure extra sources (only when non-default profiles exist)**
   - Default sources cover `~/.claude`, `$CLAUDE_CONFIG_DIR`, `~/.codex`, and `~/.cursor/projects`.
   - If step 1 found additional Claude profile directories (such as `~/.claude-*`) or non-standard transcript roots, create or merge `$MIND_THE_GAP_HOME/config.toml` (default `~/.local/share/mind-the-gap/config.toml`, mode `0600`) listing every active source root from step 1.
   - *Done when `"$BIN" doctor` lists every detected source as `ok`.*

4. **Run the initial sync**
   - Run `"$BIN" sync` to build the local index (`memory.db` and `raw.db`).
   - *Done when `"$BIN" doctor` reports `errors: 0` and `FTS5 integrity: OK`.*

5. **Register the MCP server in every detected harness**
   - Use the absolute path `"$BIN"` in every entry and keep all existing servers intact:
     - **Cursor:** add `mcpServers["mind-the-gap"]` to `~/.cursor/mcp.json` (see Reference).
     - **Claude Code:** run `CLAUDE_CONFIG_DIR=<dir> claude mcp add --scope user mind-the-gap -- "$BIN" serve-mcp` once per detected Claude profile directory.
     - **Codex:** add `[mcp_servers.mind-the-gap]` to `~/.codex/config.toml` (see Reference).
   - Rely on `serve-mcp`'s built-in on-demand incremental sync (`flock`-guarded, typically `<100ms`) — no background daemon or hooks are needed.
   - *Done when every detected harness config contains a valid `mind-the-gap` entry pointing at `"$BIN"`.*

6. **Add a context pointer to global agent instructions**
   - Locate the authoritative global agent instruction file (`AGENTS.md` / `CLAUDE.md`, resolving symlinks first). If the user has none, ask before creating one.
   - Insert the single-line context pointer from the Reference section if not already present.
   - *Done when the pointer appears once in the authoritative instruction file.*

7. **Verify and report**
   - Run `"$BIN" doctor` and `"$BIN" list --limit 3` to confirm indexed sessions are queryable.
   - Report: the absolute binary path, every config/instruction file created or modified, the `doctor` summary (file count, error count, FTS5 status), and which harnesses need a restart to load the new MCP server.
   - *Done when both verification commands exit `0` and every modified path is listed.*

## Reference

### Cursor (`~/.cursor/mcp.json`)

```json
"mind-the-gap": {
  "command": "/ABSOLUTE/PATH/TO/mind-the-gap",
  "args": ["serve-mcp", "--project-dir", "${workspaceFolder}"]
}
```

### Codex (`~/.codex/config.toml`)

```toml
[mcp_servers.mind-the-gap]
command = "/ABSOLUTE/PATH/TO/mind-the-gap"
args = ["serve-mcp"]
```

### Multi-profile `config.toml` (`~/.local/share/mind-the-gap/config.toml`)

```toml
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
```

Add one `[[sources]]` block per extra detected profile directory with a distinct `label`.

### Global agent instruction pointer

Add this single line to the user's global `AGENTS.md` / `CLAUDE.md`:

```markdown
**Past sessions** across Claude Code, Codex, and Cursor live in the `mind-the-gap` MCP server (`sessions_list`, `sessions_search`, `sessions_read`, `sessions_query`): check it with `project="current"` before asking the user to repeat prior context, decisions, PRs, or debugging history, and cite `session_id:seq` when referencing earlier turns.
```
