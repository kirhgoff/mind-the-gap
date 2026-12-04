---
name: install-mind-the-gap
description: Install mind-the-gap, install its usage skill, configure local transcript sources, register its MCP server across detected harnesses, sync, and verify.
disable-model-invocation: true
---

Install `mind-the-gap` on this machine, wire both its MCP server and usage skill into every installed coding-agent harness (Claude Code, Codex, Cursor), add a context pointer to the user's global agent instructions, and verify the live index.

Follow the steps in order. Preserve all existing user configuration and follow symlinks so edits land in whatever source-controlled or local file owns them.

## Steps

1. **Audit the machine**
   - Check whether `go` is installed (`go version`) and whether a local checkout of `mind-the-gap` exists in the current directory.
   - Discover every installed harness, profile directory, and skills directory:
     - Claude Code: `~/.claude`, any `~/.claude-*` directories containing `projects/`, and `$CLAUDE_CONFIG_DIR` if set.
     - Codex: `~/.codex`.
     - Cursor: `~/.cursor` and `~/.cursor/projects`.
   - Inspect each harness's MCP config (`~/.cursor/mcp.json`, `~/.codex/config.toml`, Claude's user MCP config), skills directories (`~/.cursor/skills`, `~/.claude/skills`, `~/.codex/skills`), and global agent instruction files (`AGENTS.md`, `CLAUDE.md`) with `ls -l` / `readlink -f` so edits land in symlink targets rather than duplicating shared files.
   - *Done when every harness, profile directory, skills directory, and symlink target on this machine is accounted for.*

2. **Install the binary to a stable absolute path**
   - Place the executable at a fixed absolute path outside ephemeral version-manager shims (GUI apps such as Cursor and Codex desktop rarely inherit interactive shell `PATH`). Prefer `~/.local/bin/mind-the-gap` (create `~/.local/bin` if needed).
   - Build from the current checkout when inside the `mind-the-gap` repo:
     ```sh
     CGO_ENABLED=0 go build -trimpath -o ~/.local/bin/mind-the-gap ./cmd/mind-the-gap
     ```
     Otherwise install directly from GitHub:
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
     - **Claude Code:** for the default `~/.claude` profile run `env -u CLAUDE_CONFIG_DIR claude mcp add --scope user mind-the-gap -- "$BIN" serve-mcp`; for each extra detected profile dir run `CLAUDE_CONFIG_DIR=<dir> claude mcp add --scope user mind-the-gap -- "$BIN" serve-mcp`.
     - **Codex:** add `[mcp_servers.mind-the-gap]` to `~/.codex/config.toml` (see Reference).
   - Rely on `serve-mcp`'s built-in on-demand incremental sync (`flock`-guarded, typically `<100ms`) — no background daemon or hooks are needed.
   - *Done when every detected harness config contains a valid `mind-the-gap` entry pointing at `"$BIN"`.*

6. **Install the `mind-the-gap` usage skill**
   - Copy `skills/mind-the-gap/SKILL.md` (from the local checkout, or fetched from `https://raw.githubusercontent.com/kirhgoff/mind-the-gap/main/skills/mind-the-gap/SKILL.md`) into `<resolved-skills-dir>/mind-the-gap/SKILL.md` for each unique resolved skills directory found in step 1 (deduplicated after `readlink -f`).
   - This gives every harness both MCP guidance and an automatic CLI fallback (`mind-the-gap search|list|read|sql --json`) whenever an org MCP allowlist blocks local stdio MCP servers.
   - *Done when `mind-the-gap/SKILL.md` exists under every detected harness's skills directory.*

7. **Add a context pointer to global agent instructions**
   - Locate the authoritative global agent instruction file (`AGENTS.md` / `CLAUDE.md`, resolving symlinks first). If the user has none, ask before creating one.
   - Insert or update the single-line context pointer from the Reference section so it covers both the MCP server and the CLI/skill fallback.
   - *Done when the pointer appears once in the authoritative instruction file.*

8. **Verify and report**
   - Run `"$BIN" doctor` and `"$BIN" list --limit 3 --json` to confirm indexed sessions are queryable.
   - Report: the absolute binary path, every config/skill/instruction file created or modified, the `doctor` summary (file count, error count, FTS5 status), which harnesses need a restart to load the new MCP server/skill, and note that if an org-managed Cursor enforces an MCP allowlist, the installed `mind-the-gap` skill + CLI work out of the box.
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
**Past sessions** across Claude Code, Codex, and Cursor live in `mind-the-gap` (use the `mind-the-gap` MCP tools when present, or load the `mind-the-gap` skill / run `mind-the-gap` CLI with `--json`): check with `project="current"` before asking the user to repeat prior context, decisions, PRs, or debugging history, and cite `session_id:seq`.
```
