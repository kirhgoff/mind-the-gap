CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS projects (
  project_key  TEXT PRIMARY KEY,
  display_name TEXT NOT NULL,
  remote_url   TEXT,
  common_dir   TEXT
) STRICT;

CREATE TABLE IF NOT EXISTS worktrees (
  path        TEXT PRIMARY KEY,
  project_key TEXT NOT NULL REFERENCES projects(project_key),
  branch      TEXT,
  common_dir  TEXT,
  exists_now  INTEGER NOT NULL DEFAULT 1,
  seen_at     TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_worktrees_project ON worktrees(project_key);

CREATE TABLE IF NOT EXISTS sessions (
  pk              INTEGER PRIMARY KEY AUTOINCREMENT,
  id              TEXT NOT NULL UNIQUE,
  harness         TEXT NOT NULL,
  source_label    TEXT,
  native_id       TEXT NOT NULL,
  file_path       TEXT NOT NULL,
  source_missing  INTEGER NOT NULL DEFAULT 0,
  parent_id       TEXT REFERENCES sessions(id),
  spawn_call_id   TEXT,
  agent_type      TEXT,
  agent_label     TEXT,
  depth           INTEGER NOT NULL DEFAULT 0,
  project_key     TEXT REFERENCES projects(project_key),
  worktree_path   TEXT,
  cwd             TEXT,
  git_branch      TEXT,
  model           TEXT,
  title           TEXT,
  first_prompt    TEXT,
  last_answer     TEXT,
  jira_keys       TEXT,
  pr_urls         TEXT,
  started_at      TEXT,
  ended_at        TEXT,
  time_quality    TEXT NOT NULL DEFAULT 'exact',
  n_events        INTEGER NOT NULL DEFAULT 0,
  n_turns         INTEGER NOT NULL DEFAULT 0,
  n_tool_calls    INTEGER NOT NULL DEFAULT 0,
  n_errors        INTEGER NOT NULL DEFAULT 0,
  adapter_version INTEGER NOT NULL,
  updated_at      TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_sessions_project_time ON sessions(project_key, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_harness_time ON sessions(harness, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_parent       ON sessions(parent_id);
CREATE INDEX IF NOT EXISTS idx_sessions_time         ON sessions(started_at DESC);

CREATE TABLE IF NOT EXISTS events (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,
  turn          INTEGER NOT NULL DEFAULT 0,
  ts            TEXT,
  kind          TEXT NOT NULL,
  subkind       TEXT,
  role          TEXT,
  body          TEXT NOT NULL,
  body_chars    INTEGER NOT NULL,
  truncated     INTEGER NOT NULL DEFAULT 0,
  tool_name     TEXT,
  tool_call_id  TEXT,
  tool_headline TEXT,
  is_error      INTEGER NOT NULL DEFAULT 0,
  searchable    INTEGER NOT NULL DEFAULT 1,
  native_uuid   TEXT,
  parent_uuid   TEXT,
  src_offset    INTEGER,
  src_len       INTEGER,
  UNIQUE(session_id, seq)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_events_session_turn ON events(session_id, turn, seq);
CREATE INDEX IF NOT EXISTS idx_events_tool         ON events(tool_name, ts DESC) WHERE tool_name IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_events_kind_ts      ON events(kind, ts DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_events_native_uuid ON events(session_id, native_uuid) WHERE native_uuid IS NOT NULL;

CREATE TABLE IF NOT EXISTS event_overflow (
  event_id  INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
  full_body TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS tool_calls (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  call_seq   INTEGER NOT NULL,
  result_seq INTEGER,
  call_id    TEXT,
  name       TEXT NOT NULL,
  headline   TEXT,
  input_json TEXT,
  is_error   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, call_seq)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_tool_calls_name ON tool_calls(name, session_id);
CREATE INDEX IF NOT EXISTS idx_tool_calls_id   ON tool_calls(session_id, call_id) WHERE call_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS files_touched (
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,
  op            TEXT NOT NULL,
  abs_path      TEXT NOT NULL,
  project_key   TEXT,
  repo_rel_path TEXT,
  PRIMARY KEY (session_id, seq, op, abs_path)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_files_rel ON files_touched(project_key, repo_rel_path);
CREATE INDEX IF NOT EXISTS idx_files_abs ON files_touched(abs_path);

CREATE TABLE IF NOT EXISTS entities (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq        INTEGER,
  kind       TEXT NOT NULL,
  value      TEXT NOT NULL,
  source     TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_entities_kv      ON entities(kind, value);
CREATE INDEX IF NOT EXISTS idx_entities_session ON entities(session_id, kind);
CREATE UNIQUE INDEX IF NOT EXISTS idx_entities_dedup ON entities(session_id, COALESCE(seq, -1), kind, value, source);

CREATE TABLE IF NOT EXISTS ingest_state (
  file_path       TEXT PRIMARY KEY,
  harness         TEXT NOT NULL,
  session_id      TEXT NOT NULL,
  dev             INTEGER,
  inode           INTEGER,
  size            INTEGER NOT NULL,
  mtime_ns        INTEGER NOT NULL,
  offset          INTEGER NOT NULL,
  head_hash       TEXT NOT NULL,
  next_seq        INTEGER NOT NULL,
  decoder_state   BLOB,
  adapter_version INTEGER NOT NULL,
  status          TEXT NOT NULL DEFAULT 'ok',
  error           TEXT,
  updated_at      TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS mcp_calls (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  ts          TEXT NOT NULL,
  tool        TEXT NOT NULL,
  args_json   TEXT NOT NULL,
  duration_ms INTEGER NOT NULL,
  rows_out    INTEGER NOT NULL,
  is_error    INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5(
  body,
  content='events',
  content_rowid='id',
  tokenize="unicode61 tokenchars '_-'"
);

CREATE TRIGGER IF NOT EXISTS events_ai AFTER INSERT ON events WHEN new.searchable = 1 BEGIN
  INSERT INTO events_fts(rowid, body) VALUES (new.id, new.body);
END;

CREATE TRIGGER IF NOT EXISTS events_ad AFTER DELETE ON events WHEN old.searchable = 1 BEGIN
  INSERT INTO events_fts(events_fts, rowid, body) VALUES('delete', old.id, old.body);
END;

CREATE TRIGGER IF NOT EXISTS events_au AFTER UPDATE OF body, searchable ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, body)
    SELECT 'delete', old.id, old.body WHERE old.searchable = 1;
  INSERT INTO events_fts(rowid, body)
    SELECT new.id, new.body WHERE new.searchable = 1;
END;

CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
  title, first_prompt, last_answer, agent_label, git_branch, jira_keys,
  content='',
  tokenize="unicode61 tokenchars '_-'"
);
