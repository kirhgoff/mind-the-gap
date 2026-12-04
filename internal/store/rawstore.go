package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"sync"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

const rawChunkTargetBytes = 256 * 1024

const rawSchemaSQL = `
CREATE TABLE IF NOT EXISTS raw_chunks (
  session_id   TEXT NOT NULL,
  chunk_no     INTEGER NOT NULL,
  start_offset INTEGER NOT NULL,
  line_count   INTEGER NOT NULL,
  raw_zstd     BLOB NOT NULL,
  PRIMARY KEY (session_id, chunk_no)
) STRICT;
`

var zstdEncPool = sync.Pool{
	New: func() any {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
		return enc
	},
}

type RawLine struct {
	LineNo int64
	Offset int64
	Data   []byte
}

type CompressedChunk struct {
	StartOffset int64
	LineCount   int
	Data        []byte
}

type RawSessionWrite struct {
	SessionID string
	Replace   bool
	Chunks    []CompressedChunk
}

func CompressRawLines(lines []RawLine) []CompressedChunk {
	if len(lines) == 0 {
		return nil
	}
	enc := zstdEncPool.Get().(*zstd.Encoder)
	defer zstdEncPool.Put(enc)

	var chunks []CompressedChunk
	var buf bytes.Buffer
	startOff := lines[0].Offset
	count := 0
	flush := func() {
		if count == 0 {
			return
		}
		chunks = append(chunks, CompressedChunk{
			StartOffset: startOff,
			LineCount:   count,
			Data:        enc.EncodeAll(buf.Bytes(), nil),
		})
		buf.Reset()
		count = 0
	}
	for _, ln := range lines {
		if count == 0 {
			startOff = ln.Offset
		}
		buf.WriteString(strconv.FormatInt(ln.Offset, 10))
		buf.WriteByte('\t')
		buf.Write(ln.Data)
		buf.WriteByte('\n')
		count++
		if buf.Len() >= rawChunkTargetBytes {
			flush()
		}
	}
	flush()
	return chunks
}

type RawStore struct {
	path string
	db   *sql.DB
	dec  *zstd.Decoder
}

func OpenRaw(path string) (*RawStore, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=cache_size(-65536)", url.PathEscape(path))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open raw db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(rawSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init raw schema: %w", err)
	}
	_ = os.Chmod(path, 0o600)

	dec, err := zstd.NewReader(nil)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &RawStore{path: path, db: db, dec: dec}, nil
}

func (r *RawStore) Close() error {
	if r.dec != nil {
		r.dec.Close()
	}
	if r.db != nil {
		return r.db.Close()
	}
	return nil
}

func (r *RawStore) Path() string { return r.path }

func (r *RawStore) AppendBatch(ctx context.Context, sessionID string, lines []RawLine) error {
	return r.WriteBatch(ctx, []RawSessionWrite{{SessionID: sessionID, Replace: false, Chunks: CompressRawLines(lines)}})
}

func (r *RawStore) ReplaceSession(ctx context.Context, sessionID string, lines []RawLine) error {
	return r.WriteBatch(ctx, []RawSessionWrite{{SessionID: sessionID, Replace: true, Chunks: CompressRawLines(lines)}})
}

func (r *RawStore) WriteBatch(ctx context.Context, items []RawSessionWrite) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM raw_chunks WHERE session_id = ?`)
	if err != nil {
		return err
	}
	defer delStmt.Close()

	maxStmt, err := tx.PrepareContext(ctx, `SELECT COALESCE(MAX(chunk_no) + 1, 0) FROM raw_chunks WHERE session_id = ?`)
	if err != nil {
		return err
	}
	defer maxStmt.Close()

	insStmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO raw_chunks(session_id, chunk_no, start_offset, line_count, raw_zstd) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insStmt.Close()

	for _, item := range items {
		var chunkNo int64
		if item.Replace {
			if _, err := delStmt.ExecContext(ctx, item.SessionID); err != nil {
				return err
			}
		} else {
			_ = maxStmt.QueryRowContext(ctx, item.SessionID).Scan(&chunkNo)
		}
		for _, ch := range item.Chunks {
			if _, err := insStmt.ExecContext(ctx, item.SessionID, chunkNo, ch.StartOffset, ch.LineCount, ch.Data); err != nil {
				return err
			}
			chunkNo++
		}
	}
	return tx.Commit()
}

func (r *RawStore) DeleteSession(ctx context.Context, sessionID string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM raw_chunks WHERE session_id = ?`, sessionID)
	return err
}

func (r *RawStore) ReadSession(ctx context.Context, sessionID string) ([]RawLine, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT start_offset, raw_zstd FROM raw_chunks WHERE session_id = ? ORDER BY chunk_no ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RawLine
	var lineNo int64
	for rows.Next() {
		var startOff int64
		var blob []byte
		if err := rows.Scan(&startOff, &blob); err != nil {
			return nil, err
		}
		plain, err := r.dec.DecodeAll(blob, nil)
		if err != nil {
			return nil, fmt.Errorf("decompress raw chunk: %w", err)
		}
		off := startOff
		for _, part := range bytes.Split(plain, []byte{'\n'}) {
			if len(part) == 0 {
				continue
			}
			lineOff := off
			payload := part
			if tab := bytes.IndexByte(part, '\t'); tab > 0 {
				if parsed, err := strconv.ParseInt(string(part[:tab]), 10, 64); err == nil {
					lineOff = parsed
					payload = part[tab+1:]
				}
			}
			cp := make([]byte, len(payload))
			copy(cp, payload)
			out = append(out, RawLine{LineNo: lineNo, Offset: lineOff, Data: cp})
			lineNo++
			off += int64(len(payload)) + 1
		}
	}
	return out, rows.Err()
}
