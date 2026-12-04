package redact

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/kirhgoff/mind-the-gap/internal/config"
)

const Version = 1

type rule struct {
	name            string
	re              *regexp.Regexp
	guard           func(string) bool
	replace         string
	valueGroupIndex int
	minEntropy      float64
}

type Redactor struct {
	fixed  []rule
	custom []rule
}

var (
	urlAuthRe    = regexp.MustCompile(`https?://[^/\s:@]+:([^/\s@]{6,})@`)
	bearerRe     = regexp.MustCompile(`\b[Bb][Ee][Aa][Rr][Ee][Rr]\s+([A-Za-z0-9._~+/=-]{16,})`)
	authHeaderRe = regexp.MustCompile(`(?m)\b[Aa][Uu][Tt][Hh][Oo][Rr][Ii][Zz][Aa][Tt][Ii][Oo][Nn]\s*:\s*(?:[Bb][Aa][Ss][Ii][Cc]|[Tt][Oo][Kk][Ee][Nn]|[Aa][Pp][Ii][Kk][Ee][Yy])\s+([A-Za-z0-9._~+/=-]{12,})`)
)

var fixedRules = []rule{
	{name: "pem_private_key", re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), guard: func(s string) bool { return strings.Contains(s, "PRIVATE KEY") }, replace: "[REDACTED:pem_private_key]"},
	{name: "aws_access_key", re: regexp.MustCompile(`\b(?:AKIA|ASIA|AIDA|AROA)[0-9A-Z]{16}\b`), guard: func(s string) bool { return strings.Contains(s, "AKIA") || strings.Contains(s, "ASIA") || strings.Contains(s, "AIDA") || strings.Contains(s, "AROA") }, replace: "[REDACTED:aws_access_key]"},
	{name: "github_token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\b|\bgithub_pat_[A-Za-z0-9_]{20,}\b`), guard: func(s string) bool { return strings.Contains(s, "ghp_") || strings.Contains(s, "gho_") || strings.Contains(s, "ghu_") || strings.Contains(s, "ghs_") || strings.Contains(s, "ghr_") || strings.Contains(s, "github_pat_") }, replace: "[REDACTED:github_token]"},
	{name: "anthropic_key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`), guard: func(s string) bool { return strings.Contains(s, "sk-ant-") }, replace: "[REDACTED:anthropic_key]"},
	{name: "openai_key", re: regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}\b`), guard: func(s string) bool { return strings.Contains(s, "sk-") }, replace: "[REDACTED:openai_key]"},
	{name: "slack_token", re: regexp.MustCompile(`\bxox[abpr]-[A-Za-z0-9-]{10,}\b`), guard: func(s string) bool { return strings.Contains(s, "xox") }, replace: "[REDACTED:slack_token]"},
	{name: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{33,45}\b`), guard: func(s string) bool { return strings.Contains(s, "AIza") }, replace: "[REDACTED:google_api_key]"},
	{name: "jwt", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`), guard: func(s string) bool { return strings.Contains(s, "eyJ") }, replace: "[REDACTED:jwt]"},
	{name: "url_basic_auth", re: urlAuthRe, guard: func(s string) bool { return strings.Contains(s, "://") && strings.Contains(s, "@") }, replace: "[REDACTED:url_basic_auth]", valueGroupIndex: 1},
	{name: "bearer_token", re: bearerRe, guard: func(s string) bool { return indexFold(s, "bearer") >= 0 }, replace: "[REDACTED:bearer_token]", valueGroupIndex: 1, minEntropy: 3.0},
	{name: "auth_header", re: authHeaderRe, guard: func(s string) bool { return indexFold(s, "authorization") >= 0 }, replace: "[REDACTED:auth_header]", valueGroupIndex: 1, minEntropy: 2.8},
}

var secretKeyTokens = []string{
	"aws_secret_access_key", "secret_key", "api_key", "api_token",
	"access_token", "auth_token", "private_key", "password",
	"passwd", "client_secret", "read_token",
}

func New(extra []config.RedactRule) (*Redactor, error) {
	var custom []rule
	for _, r := range extra {
		compiled, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("compile redact rule %q: %w", r.Name, err)
		}
		custom = append(custom, rule{name: r.Name, re: compiled, replace: "[REDACTED:" + r.Name + "]"})
	}
	return &Redactor{fixed: fixedRules, custom: custom}, nil
}

func Default() *Redactor { return &Redactor{fixed: fixedRules} }

func (r *Redactor) Text(s string) string {
	if len(s) < 12 {
		return s
	}
	out := s
	for i := range r.fixed {
		rl := &r.fixed[i]
		if !rl.guard(out) {
			continue
		}
		if rl.valueGroupIndex > 0 {
			out = replaceCapturedValue(out, rl)
		} else {
			out = rl.re.ReplaceAllString(out, rl.replace)
		}
	}
	if strings.IndexByte(out, '=') >= 0 || strings.IndexByte(out, ':') >= 0 {
		out = redactEnvSecrets(out)
	}
	for i := range r.custom {
		out = r.custom[i].re.ReplaceAllString(out, r.custom[i].replace)
	}
	return out
}

func (r *Redactor) Bytes(b []byte) []byte {
	if len(b) < 12 {
		return b
	}
	s := string(b)
	if out := r.Text(s); out != s {
		return []byte(out)
	}
	return b
}

func (r *Redactor) JSONBytes(b []byte) []byte {
	if len(b) < 12 {
		return b
	}
	out := r.Bytes(b)
	if len(r.custom) == 0 || json.Valid(out) {
		return out
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return out
	}
	if enc, err := json.Marshal(r.redactJSONValue(v)); err == nil {
		return enc
	}
	return out
}

func (r *Redactor) redactJSONValue(v any) any {
	switch x := v.(type) {
	case string:
		return r.Text(x)
	case []any:
		for i, item := range x {
			x[i] = r.redactJSONValue(item)
		}
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok {
				if after, ok := strings.CutPrefix(r.Text(k+"="+s), k+"="); ok {
					x[k] = after
				} else {
					x[k] = r.Text(s)
				}
			} else {
				x[k] = r.redactJSONValue(val)
			}
		}
	}
	return v
}

func replaceCapturedValue(input string, rl *rule) string {
	matches := rl.re.FindAllStringSubmatchIndex(input, -1)
	if len(matches) == 0 {
		return input
	}
	var b strings.Builder
	cursor := 0
	for _, m := range matches {
		gStart, gEnd := m[rl.valueGroupIndex*2], m[rl.valueGroupIndex*2+1]
		if gStart < 0 || gEnd < 0 {
			continue
		}
		val := input[gStart:gEnd]
		if strings.HasPrefix(val, "[REDACTED:") || isPlaceholderValue(val) || (rl.minEntropy > 0 && shannonEntropy(val) < rl.minEntropy) {
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(input))
		}
		b.WriteString(input[cursor:gStart])
		b.WriteString(rl.replace)
		cursor = gEnd
	}
	if cursor == 0 {
		return input
	}
	b.WriteString(input[cursor:])
	return b.String()
}

func redactEnvSecrets(s string) string {
	if indexFold(s, "secret") < 0 && indexFold(s, "password") < 0 && indexFold(s, "passwd") < 0 && indexFold(s, "_key") < 0 && indexFold(s, "_token") < 0 {
		return s
	}
	var b strings.Builder
	written, n := 0, len(s)
	for i := 0; i < n; i++ {
		if s[i] != '=' && s[i] != ':' {
			continue
		}
		kEnd := i
		for kEnd > 0 && (s[kEnd-1] == ' ' || s[kEnd-1] == '\t') {
			kEnd--
		}
		if kEnd > 0 && (s[kEnd-1] == '"' || s[kEnd-1] == '\'') {
			kEnd--
		}
		kStart := kEnd
		for kStart > 0 && isIdentChar(s[kStart-1]) {
			kStart--
		}
		if kEnd-kStart < 6 || !matchesSecretKey(s[kStart:kEnd]) {
			continue
		}
		j := i + 1
		for j < n && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		if j < n && (s[j] == '"' || s[j] == '\'') {
			j++
		}
		valStart := j
		for j < n && s[j] > ' ' && s[j] != '"' && s[j] != '\'' && s[j] != ';' && s[j] != ',' && s[j] != '\\' && s[j] != '}' && s[j] != ']' {
			j++
		}
		val := s[valStart:j]
		if len(val) >= 12 && !strings.HasPrefix(val, "[REDACTED:") && !isPlaceholderValue(val) && shannonEntropy(val) >= 3.3 {
			if b.Len() == 0 {
				b.Grow(n)
			}
			b.WriteString(s[written:valStart])
			b.WriteString("[REDACTED:env_secret]")
			written = j
			i = j - 1
		}
	}
	if b.Len() == 0 {
		return s
	}
	b.WriteString(s[written:])
	return b.String()
}

func matchesSecretKey(k string) bool {
	if len(k) > 80 {
		return false
	}
	var buf [80]byte
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c >= 'A' && c <= 'Z' {
			c += 32
		}
		buf[i] = c
	}
	low := string(buf[:len(k)])
	for _, tok := range secretKeyTokens {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func isIdentChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func indexFold(s, lowerSub string) int {
	m, n := len(lowerSub), len(s)
	if m == 0 || n < m {
		return -1
	}
	fLo := lowerSub[0]
	fHi := fLo
	if fLo >= 'a' && fLo <= 'z' {
		fHi = fLo - 32
	}
	for i := 0; i <= n-m; i++ {
		if s[i] != fLo && s[i] != fHi {
			continue
		}
		ok := true
		for j := 1; j < m; j++ {
			sc := s[i+j]
			if sc >= 'A' && sc <= 'Z' {
				sc += 32
			}
			if sc != lowerSub[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func isPlaceholderValue(v string) bool {
	if len(v) < 8 {
		return true
	}
	for _, m := range []string{"example", "changeme", "your_", "placeholder", "dummy", "redacted", "xxxxx", "000000"} {
		if indexFold(v, m) >= 0 {
			return true
		}
	}
	return false
}

func shannonEntropy(s string) float64 {
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	n, ent := float64(len(s)), 0.0
	for _, c := range freq {
		if c > 0 {
			p := float64(c) / n
			ent -= p * math.Log2(p)
		}
	}
	return ent
}
