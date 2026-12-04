package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/kirhgoff/mind-the-gap/internal/redact"
	_ "modernc.org/sqlite"
)

//go:embed schema/0001_init.sql
var initSchemaSQL string

const SchemaVersion = 1

type Store struct {
	homeDir string
	dbPath  string
	writer  *sql.DB
	reader  *sql.DB
	raw     *RawStore
}

func Open(homeDir string) (*Store, error) {
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}
	dbPath := filepath.Join(homeDir, "memory.db")

	writerDSN := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=cache_size(-131072)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)",
		url.PathEscape(dbPath),
	)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open writer db: %w", err)
	}
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec(initSchemaSQL); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	_ = os.Chmod(dbPath, 0o600)

	if _, err := writer.Exec(
		`INSERT OR IGNORE INTO meta(key, value) VALUES ('schema_version', ?), ('redaction_version', ?)`,
		strconv.Itoa(SchemaVersion), strconv.Itoa(redact.Version),
	); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("seed meta: %w", err)
	}

	readerDSN := fmt.Sprintf(
		"file:%s?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=cache_size(-65536)&_pragma=mmap_size(268435456)",
		url.PathEscape(dbPath),
	)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open reader db: %w", err)
	}
	reader.SetMaxOpenConns(max(2, min(runtime.NumCPU(), 8)))

	raw, err := OpenRaw(filepath.Join(homeDir, "raw.db"))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	return &Store{homeDir: homeDir, dbPath: dbPath, writer: writer, reader: reader, raw: raw}, nil
}

func (s *Store) Close() error {
	var firstErr error
	for _, fn := range []func() error{
		func() error {
			if s.raw != nil {
				return s.raw.Close()
			}
			return nil
		},
		func() error {
			if s.reader != nil {
				return s.reader.Close()
			}
			return nil
		},
		func() error {
			if s.writer != nil {
				return s.writer.Close()
			}
			return nil
		},
	} {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Store) HomeDir() string { return s.homeDir }
func (s *Store) DBPath() string  { return s.dbPath }
func (s *Store) Writer() *sql.DB { return s.writer }
func (s *Store) Reader() *sql.DB { return s.reader }
func (s *Store) Raw() *RawStore  { return s.raw }

func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.writer.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.reader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

func (s *Store) LogMCPCall(ctx context.Context, ts, tool, argsJSON string, durationMS int64, rowsOut int, isErr bool) {
	errInt := 0
	if isErr {
		errInt = 1
	}
	_, _ = s.writer.ExecContext(ctx,
		`INSERT INTO mcp_calls(ts, tool, args_json, duration_ms, rows_out, is_error) VALUES (?, ?, ?, ?, ?, ?)`,
		ts, tool, argsJSON, durationMS, rowsOut, errInt,
	)
}
