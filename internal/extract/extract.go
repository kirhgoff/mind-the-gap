package extract

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/kirhgoff/mind-the-gap/internal/model"
)

var (
	ticketRe      = regexp.MustCompile(`\b([A-Z]{2,10})-(\d{1,7})\b`)
	branchKeyRe   = regexp.MustCompile(`(?i)\b([a-z]{2,10})-(\d{1,7})\b`)
	jiraURLRe     = regexp.MustCompile(`https?://[^/\s"')\]]+\.(?:atlassian\.net|linear\.app)/(?:browse|[^/\s"')\]]+/issue)/([A-Z]{2,10}-\d{1,7})\b`)
	githubPRRe    = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/\d+`)
	allowURLRe    = regexp.MustCompile(`https?://(?:github\.com|gitlab\.com|linear\.app|[a-z0-9-]+\.atlassian\.net|buildkite\.com|app\.datadoghq\.com|datadoghq\.com|sentry\.io)/[^\s"'<>)\]]+`)
	execCmdWrapRe = regexp.MustCompile(`cmd:\s*"([^"]+)"`)
)

var prefixDenylist = map[string]bool{
	"UTF": true, "SHA": true, "MD": true, "AES": true, "RSA": true, "ECDSA": true,
	"HTTP": true, "HTTPS": true, "TCP": true, "UDP": true, "TLS": true, "SSL": true,
	"ISO": true, "RFC": true, "UTC": true, "GMT": true, "AEDT": true, "AEST": true,
	"UUID": true, "JSON": true, "YAML": true, "HTML": true, "CSS": true, "SQL": true,
	"GPT": true, "CLAUDE": true, "GEMINI": true, "GROK": true, "LLAMA": true, "OPUS": true,
	"SONNET": true, "HAIKU": true, "ARM": true, "AMD": true, "X86": true, "CPU": true,
	"GPU": true, "IOS": true, "MACOS": true, "API": true, "SDK": true, "CLI": true,
	"MCP": true, "FTS": true, "WAL": true, "PR": true, "EOF": true, "ERR": true,
	"EXIT": true, "CODE": true, "LINE": true, "STEP": true, "NODE": true, "PORT": true,
	"DEV": true, "PROD": true, "STAGING": true, "TEST": true, "FEAT": true, "FIX": true,
	"DOCS": true, "CHORE": true, "BUILD": true, "CI": true, "CD": true, "MAIN": true,
}

type Extractor struct {
	mu              sync.RWMutex
	allowedPrefixes map[string]bool
}

func New(configuredPrefixes []string) *Extractor {
	m := map[string]bool{}
	for _, p := range configuredPrefixes {
		if u := strings.ToUpper(strings.TrimSpace(p)); u != "" && !prefixDenylist[u] {
			m[u] = true
		}
	}
	return &Extractor{allowedPrefixes: m}
}

func (e *Extractor) SeedPrefix(prefix string) {
	u := strings.ToUpper(strings.TrimSpace(prefix))
	if u == "" || len(u) < 2 || len(u) > 10 || prefixDenylist[u] {
		return
	}
	e.mu.RLock()
	exists := e.allowedPrefixes[u]
	e.mu.RUnlock()
	if exists {
		return
	}
	e.mu.Lock()
	e.allowedPrefixes[u] = true
	e.mu.Unlock()
}

func (e *Extractor) Prefixes() []string {
	e.mu.RLock()
	out := make([]string, 0, len(e.allowedPrefixes))
	for k := range e.allowedPrefixes {
		out = append(out, k)
	}
	e.mu.RUnlock()
	sort.Strings(out)
	return out
}

func (e *Extractor) FromBranch(branch string) []model.Entity {
	if branch == "" || strings.IndexByte(branch, '-') < 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []model.Entity
	for _, m := range branchKeyRe.FindAllStringSubmatch(branch, -1) {
		prefix := strings.ToUpper(m[1])
		if prefixDenylist[prefix] {
			continue
		}
		e.SeedPrefix(prefix)
		key := prefix + "-" + m[2]
		if !seen[key] {
			seen[key] = true
			out = append(out, model.Entity{Kind: "jira", Value: key, Source: "branch"})
		}
	}
	return out
}

func (e *Extractor) FromText(text, source string, seq int64, hasSeq bool) []model.Entity {
	if text == "" {
		return nil
	}
	hasDash := strings.IndexByte(text, '-') >= 0
	hasHTTP := strings.Contains(text, "http")
	if !hasDash && !hasHTTP {
		return nil
	}
	var out []model.Entity
	seen := map[string]bool{}
	add := func(kind, val string) {
		k := kind + "\x00" + val
		if !seen[k] {
			seen[k] = true
			out = append(out, model.Entity{Seq: seq, HasSeq: hasSeq, Kind: kind, Value: val, Source: source})
		}
	}

	if hasHTTP {
		for _, m := range jiraURLRe.FindAllStringSubmatch(text, -1) {
			key := strings.ToUpper(m[1])
			if p, _, ok := strings.Cut(key, "-"); ok && !prefixDenylist[p] {
				e.SeedPrefix(p)
				add("jira", key)
			}
		}
		for _, u := range githubPRRe.FindAllString(text, -1) {
			add("pr", u)
		}
		for _, u := range allowURLRe.FindAllString(text, -1) {
			add("url", strings.TrimRight(u, ".,;:)"))
		}
	}

	if hasDash {
		e.mu.RLock()
		hasAllowed := len(e.allowedPrefixes) > 0
		if hasAllowed {
			for _, m := range ticketRe.FindAllStringSubmatch(text, -1) {
				if e.allowedPrefixes[m[1]] {
					add("jira", m[1]+"-"+m[2])
				}
			}
		}
		e.mu.RUnlock()
	}
	return out
}

func ApplyPatchFiles(patch, cwd string, seq int64) []model.FileTouch {
	var out []model.FileTouch
	for _, line := range strings.Split(patch, "\n") {
		line = strings.TrimSpace(line)
		var op, p string
		switch {
		case strings.HasPrefix(line, "*** Update File: "):
			op, p = "edit", strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
		case strings.HasPrefix(line, "*** Add File: "):
			op, p = "write", strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
		case strings.HasPrefix(line, "*** Delete File: "):
			op, p = "delete", strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
		case strings.HasPrefix(line, "*** Move to: "):
			op, p = "edit", strings.TrimSpace(strings.TrimPrefix(line, "*** Move to: "))
		default:
			continue
		}
		if p != "" {
			out = append(out, model.FileTouch{Seq: seq, Op: op, AbsPath: resolvePath(p, cwd)})
		}
	}
	return out
}

func ToolFiles(toolName string, input map[string]any, cwd string, seq int64) []model.FileTouch {
	if input == nil {
		return nil
	}
	lower := strings.ToLower(toolName)
	if lower == "apply_patch" {
		if patch := firstStr(input, "patch", "input"); patch != "" {
			return ApplyPatchFiles(patch, cwd, seq)
		}
	}
	op := ""
	switch lower {
	case "read", "view", "read_file":
		op = "read"
	case "write", "write_file", "create_file":
		op = "write"
	case "edit", "strreplace", "multiedit", "edit_file":
		op = "edit"
	case "delete", "delete_file":
		op = "delete"
	case "grep", "glob":
		op = "grep"
	default:
		return nil
	}
	p := firstStr(input, "file_path", "path", "target_file", "target_directory")
	if p == "" {
		return nil
	}
	return []model.FileTouch{{Seq: seq, Op: op, AbsPath: resolvePath(p, cwd)}}
}

func ExecCmdHeadline(raw string) string {
	s := strings.TrimSpace(raw)
	if m := execCmdWrapRe.FindStringSubmatch(s); len(m) == 2 {
		return trimLine(m[1], 140)
	}
	return trimLine(s, 140)
}

func Headline(toolName string, input map[string]any) string {
	if input == nil {
		return ""
	}
	switch strings.ToLower(toolName) {
	case "bash", "shell", "exec_command", "run_terminal_cmd":
		return ExecCmdHeadline(firstStr(input, "command", "cmd"))
	case "read", "write", "edit", "strreplace", "delete", "read_file", "write_file":
		return trimLine(firstStr(input, "file_path", "path", "target_file"), 140)
	case "grep", "glob":
		pat := firstStr(input, "pattern", "glob_pattern")
		if p := firstStr(input, "path", "target_directory"); p != "" {
			return trimLine(pat+" in "+p, 140)
		}
		return trimLine(pat, 140)
	case "task", "agent":
		return trimLine(firstStr(input, "description", "prompt"), 140)
	case "apply_patch":
		if files := ApplyPatchFiles(firstStr(input, "patch", "input"), "", 0); len(files) > 0 {
			return trimLine(files[0].Op+" "+files[0].AbsPath, 140)
		}
	}
	return trimLine(firstStr(input, "query", "url", "title", "step", "toolName"), 140)
}

func FormatToolInput(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	b, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	if len(b) > 8192 {
		return string(b[:8192]) + "…"
	}
	return string(b)
}

func resolvePath(p, cwd string) string {
	if filepath.IsAbs(p) || cwd == "" {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func trimLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen {
		return s[:maxLen] + "…"
	}
	return s
}
