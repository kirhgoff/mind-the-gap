package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type SQLRequest struct {
	SQL       string `json:"sql" jsonschema:"Read-only SQL statement (SELECT, WITH, EXPLAIN, or read-only PRAGMA)"`
	MaxRows   int    `json:"max_rows,omitempty" jsonschema:"Maximum rows to return (default 200, max 1000)"`
	TimeoutMS int    `json:"timeout_ms,omitempty" jsonschema:"Query timeout in milliseconds (default 5000, max 15000)"`
}

type SQLResult struct {
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
	DurationMS int64    `json:"duration_ms"`
}

var (
	forbiddenKeywordRe = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|REPLACE|DROP|CREATE|ALTER|ATTACH|DETACH|VACUUM|REINDEX|BEGIN|COMMIT|ROLLBACK|SAVEPOINT|RELEASE|LOAD_EXTENSION)\b`)
	allowedPragmaRe    = regexp.MustCompile(`(?i)^PRAGMA\s+(table_info|table_xinfo|table_list|index_list|index_info|foreign_key_list|database_list|compile_options)\b`)
)

func ValidateReadOnlySQL(raw string) (string, error) {
	cleaned, masked, err := stripSQLCommentsAndMask(raw)
	if err != nil {
		return "", err
	}
	cleaned = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(cleaned), ";"))
	masked = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(masked), ";"))
	if cleaned == "" {
		return "", errors.New("empty SQL statement")
	}
	if strings.Contains(masked, ";") {
		return "", errors.New("multiple SQL statements are not allowed")
	}
	if forbiddenKeywordRe.MatchString(masked) {
		return "", errors.New("only read-only SQL statements are allowed")
	}
	fields := strings.Fields(masked)
	if len(fields) == 0 {
		return "", errors.New("empty SQL statement")
	}
	switch strings.ToUpper(fields[0]) {
	case "SELECT", "WITH", "EXPLAIN":
		return cleaned, nil
	case "PRAGMA":
		if strings.Contains(masked, "=") || !allowedPragmaRe.MatchString(masked) {
			return "", errors.New("only read-only schema PRAGMAs are allowed")
		}
		return cleaned, nil
	default:
		return "", fmt.Errorf("statement must start with SELECT, WITH, EXPLAIN, or read-only PRAGMA (got %q)", fields[0])
	}
}

func RunReadOnlySQL(ctx context.Context, reader *sql.DB, req SQLRequest) (SQLResult, error) {
	cleaned, err := ValidateReadOnlySQL(req.SQL)
	if err != nil {
		return SQLResult{}, err
	}
	maxRows := req.MaxRows
	if maxRows <= 0 {
		maxRows = 200
	}
	if maxRows > 1000 {
		maxRows = 1000
	}
	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 5000
	}
	if timeoutMS > 15000 {
		timeoutMS = 15000
	}

	qCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	start := time.Now()
	rows, err := reader.QueryContext(qCtx, cleaned)
	if err != nil {
		if qCtx.Err() == context.DeadlineExceeded {
			return SQLResult{}, fmt.Errorf("query timed out after %dms", timeoutMS)
		}
		return SQLResult{}, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return SQLResult{}, err
	}
	out := SQLResult{Columns: cols, Rows: make([][]any, 0)}
	rawVals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range rawVals {
		ptrs[i] = &rawVals[i]
	}

	for rows.Next() {
		if len(out.Rows) >= maxRows {
			out.Truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return SQLResult{}, err
		}
		row := make([]any, len(cols))
		for i, v := range rawVals {
			switch x := v.(type) {
			case []byte:
				s := string(x)
				if len(s) > 4096 {
					s = s[:4096] + "…[truncated]"
				}
				row[i] = s
			case string:
				if len(x) > 4096 {
					x = x[:4096] + "…[truncated]"
				}
				row[i] = x
			default:
				row[i] = x
			}
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil {
		if qCtx.Err() == context.DeadlineExceeded {
			return SQLResult{}, fmt.Errorf("query timed out after %dms", timeoutMS)
		}
		return SQLResult{}, err
	}
	out.RowCount = len(out.Rows)
	out.DurationMS = time.Since(start).Milliseconds()
	return out, nil
}

func stripSQLCommentsAndMask(s string) (string, string, error) {
	var nc, mk strings.Builder
	nc.Grow(len(s))
	mk.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '-' && i+1 < len(s) && s[i+1] == '-' {
			for i += 2; i < len(s) && s[i] != '\n'; i++ {
			}
			nc.WriteByte(' ')
			mk.WriteByte(' ')
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < len(s) {
				if s[i] == '*' && s[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", "", errors.New("unterminated block comment")
			}
			nc.WriteByte(' ')
			mk.WriteByte(' ')
			continue
		}
		if c == '\'' || c == '"' || c == '[' {
			endChar := c
			if c == '[' {
				endChar = ']'
			}
			nc.WriteByte(c)
			mk.WriteByte(c)
			i++
			for i < len(s) {
				ch := s[i]
				nc.WriteByte(ch)
				if ch == endChar {
					if endChar != ']' && i+1 < len(s) && s[i+1] == endChar {
						nc.WriteByte(s[i+1])
						mk.WriteString("  ")
						i += 2
						continue
					}
					mk.WriteByte(ch)
					i++
					break
				}
				mk.WriteByte(' ')
				i++
			}
			continue
		}
		nc.WriteByte(c)
		mk.WriteByte(c)
		i++
	}
	return nc.String(), mk.String(), nil
}
