package adapter

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/model"
)

const (
	MaxBodyBytes  = 64 * 1024
	HeadBodyBytes = 48 * 1024
	TailBodyBytes = 8 * 1024
)

type SourceFile struct {
	Path        string
	Harness     string
	SourceLabel string
	NativeID    string
	ParentHint  string
	Role        string
	Slug        string
	TitleHint   string
}

type Decoder interface {
	Decode(line []byte, offset int64) (model.DecodeOutput, error)
	State() []byte
}

type Adapter interface {
	Name() string
	Version() int
	Discover(ctx context.Context, roots []config.SourceRoot) ([]SourceFile, error)
	NewDecoder(f SourceFile, state []byte) (Decoder, error)
}

type FastSkipper interface {
	SkipLine(line []byte) bool
}

var (
	dataURIBase64Re = regexp.MustCompile(`data:image/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]{64,}`)
	longBase64Re    = regexp.MustCompile(`[A-Za-z0-9+/]{512,}={0,2}`)
	userQueryRe     = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)
)

func CapBody(body string) (capped, overflow string, truncated bool) {
	if len(body) <= MaxBodyBytes {
		return body, "", false
	}
	head := safeUTF8Prefix(body, HeadBodyBytes)
	tail := safeUTF8Suffix(body, TailBodyBytes)
	elided := max(0, len(body)-len(head)-len(tail))
	return head + fmt.Sprintf("\n[… %d chars elided, sessions_read full=true …]\n", elided) + tail, body, true
}

func safeUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && (s[i]&0xc0) == 0x80 {
		i--
	}
	return s[:i]
}

func safeUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && (s[i]&0xc0) == 0x80 {
		i++
	}
	return s[i:]
}

func StripBase64FromRawJSON(line []byte) []byte {
	if len(line) < 2048 {
		return line
	}
	if !bytes.Contains(line, []byte("base64")) &&
		!bytes.Contains(line, []byte("iVBORw0KGgo")) &&
		!bytes.Contains(line, []byte("/9j/4AAQ")) &&
		!bytes.Contains(line, []byte(`"signature"`)) {
		return line
	}
	out := line
	for _, key := range [][]byte{[]byte(`"data"`), []byte(`"base64"`), []byte(`"signature"`)} {
		out = stripJSONLongBase64Field(out, key)
	}
	if bytes.Contains(out, []byte(";base64,")) {
		out = dataURIBase64Re.ReplaceAll(out, []byte("[image]"))
	}
	return out
}

func stripJSONLongBase64Field(src, keyQuoted []byte) []byte {
	if !bytes.Contains(src, keyQuoted) {
		return src
	}
	var dst bytes.Buffer
	dst.Grow(min(len(src), 4096))
	pos := 0
	for {
		rel := bytes.Index(src[pos:], keyQuoted)
		if rel < 0 {
			dst.Write(src[pos:])
			break
		}
		i := pos + rel + len(keyQuoted)
		for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i >= len(src) || src[i] != ':' {
			dst.Write(src[pos:i])
			pos = i
			continue
		}
		i++
		for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i >= len(src) || src[i] != '"' {
			dst.Write(src[pos:i])
			pos = i
			continue
		}
		valStart := i + 1
		valEnd := valStart
		allBase64 := true
		var classes uint8
		for valEnd < len(src) && src[valEnd] != '"' {
			c := src[valEnd]
			switch {
			case c >= 'A' && c <= 'Z':
				classes |= 1
			case c >= 'a' && c <= 'z':
				classes |= 2
			case c >= '0' && c <= '9':
				classes |= 4
			case c == '+' || c == '/' || c == '=' || c == '-' || c == '_':
				classes |= 8
			default:
				allBase64 = false
			}
			if !allBase64 {
				break
			}
			valEnd++
		}
		if allBase64 && valEnd < len(src) && src[valEnd] == '"' && valEnd-valStart >= 512 && bitsSet(classes) >= 3 {
			dst.Write(src[pos:valStart])
			fmt.Fprintf(&dst, "[base64-omitted:%d bytes]", valEnd-valStart)
			pos = valEnd
			continue
		}
		dst.Write(src[pos:valStart])
		pos = valStart
	}
	return dst.Bytes()
}

func bitsSet(v uint8) int {
	n := 0
	for v != 0 {
		n += int(v & 1)
		v >>= 1
	}
	return n
}

func SanitizeBlobs(s string) string {
	if len(s) < 512 && !strings.Contains(s, ";base64,") {
		return s
	}
	if strings.Contains(s, ";base64,") {
		s = dataURIBase64Re.ReplaceAllString(s, "[image]")
	}
	if len(s) >= 512 {
		s = longBase64Re.ReplaceAllStringFunc(s, func(m string) string {
			return fmt.Sprintf("[binary %d bytes]", len(m))
		})
	}
	return s
}

func ExtractUserQuery(s string) (string, bool) {
	if !strings.Contains(s, "<user_query>") {
		return s, false
	}
	m := userQueryRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return s, false
	}
	return strings.TrimSpace(m[1]), true
}

func IsBoilerplate(s string) bool {
	t := strings.TrimSpace(s)
	for _, p := range []string{
		"# AGENTS.md instructions",
		"<INSTRUCTIONS>",
		"<environment_context>",
		"<permissions instructions>",
		"<collaboration_mode>",
		"<user_info>",
		"<system-communication>",
	} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

func NormalizePromptPrefix(s string, maxLen int) string {
	s = strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func MergePatch(dst, src *model.SessionPatch) *model.SessionPatch {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		return &cp
	}
	if src.ParentID != "" {
		dst.ParentID = src.ParentID
	}
	if src.SpawnCallID != "" {
		dst.SpawnCallID = src.SpawnCallID
	}
	if src.AgentType != "" {
		dst.AgentType = src.AgentType
	}
	if src.AgentLabel != "" {
		dst.AgentLabel = src.AgentLabel
	}
	if src.HasDepth && (!dst.HasDepth || src.Depth > dst.Depth) {
		dst.Depth = src.Depth
		dst.HasDepth = true
	}
	if src.Cwd != "" {
		dst.Cwd = src.Cwd
	}
	if src.GitBranch != "" {
		dst.GitBranch = src.GitBranch
	}
	if src.RepoURL != "" {
		dst.RepoURL = src.RepoURL
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.Title != "" {
		dst.Title = src.Title
	}
	if src.TitleFall != "" && dst.TitleFall == "" {
		dst.TitleFall = src.TitleFall
	}
	if !src.StartedAt.IsZero() && (dst.StartedAt.IsZero() || src.StartedAt.Before(dst.StartedAt)) {
		dst.StartedAt = src.StartedAt
	}
	if !src.EndedAt.IsZero() && (dst.EndedAt.IsZero() || src.EndedAt.After(dst.EndedAt)) {
		dst.EndedAt = src.EndedAt
	}
	if src.TimeQuality == model.TimeExact || dst.TimeQuality == "" {
		if src.TimeQuality != "" {
			dst.TimeQuality = src.TimeQuality
		}
	}
	return dst
}
