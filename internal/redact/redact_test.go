package redact

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/config"
)

func TestRedactorPositiveAndNegative(t *testing.T) {
	r := Default()

	cases := []struct {
		name      string
		in        string
		wantTag   string
		mustClean string
	}{
		{"aws key", "export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", "[REDACTED:aws_access_key]", "AKIAIOSFODNN7EXAMPLE"},
		{"github ghp", "token ghp_1234567890abcdefghijklmnopqrstuvwxyz", "[REDACTED:github_token]", "ghp_1234567890"},
		{"github pat", "github_pat_11ABCDEFG_0123456789abcdefABCDEF", "[REDACTED:github_token]", "github_pat_11ABCDEFG"},
		{"anthropic", "sk-ant-api03-abcdefghijklmnop1234567890", "[REDACTED:anthropic_key]", "sk-ant-api03"},
		{"openai", "sk-proj-abcdefghijklmnop1234567890", "[REDACTED:openai_key]", "sk-proj-abcdef"},
		{"slack", "xoxb-1234567890-1234567890-abcdef123456", "[REDACTED:slack_token]", "xoxb-123456"},
		{"google", "AIzaSyD-9a8b7c6d5e4f3g2h1i0jklmnopqrstuvw", "[REDACTED:google_api_key]", "AIzaSyD"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U", "[REDACTED:jwt]", "eyJhbGciOiJIUzI1NiJ9"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----", "[REDACTED:pem_private_key]", "MIIEpAIBAAKCAQEA"},
		{"url basic auth", "https://user:s3cr3tP4ssw0rd!@git.example.com/repo.git", "[REDACTED:url_basic_auth]", "s3cr3tP4ssw0rd!"},
		{"bearer", "Authorization: Bearer 9f8e7d6c5b4a3210fedcba9876543210", "[REDACTED:bearer_token]", "9f8e7d6c5b4a3210"},
		{"env secret", "SERVICE_READ_TOKEN=aB3$dE6fG9hJ2kL5mN8pQ1rS", "[REDACTED:env_secret]", "aB3$dE6fG9hJ2kL5mN8pQ1rS"},
		{"json password", `{"password":"Q7vK9mP2zR4xT6nL"}`, "[REDACTED:env_secret]", "Q7vK9mP2zR4xT6nL"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.Text(tc.in)
			if !strings.Contains(got, tc.wantTag) {
				t.Fatalf("expected %q in %q", tc.wantTag, got)
			}
			if strings.Contains(got, tc.mustClean) {
				t.Fatalf("secret %q leaked in %q", tc.mustClean, got)
			}
		})
	}

	negatives := []string{
		"API_KEY=your_api_key_here",
		"PASSWORD=changeme1234",
		"Authorization: Bearer example-token-placeholder",
		"commit 4b58a88d7d4d8ec17a0bcc5f8ad779adba3b42a2",
		"ENG-1042 and PROJ-5825",
	}
	for _, n := range negatives {
		if got := r.Text(n); got != n {
			t.Fatalf("unexpected redaction on %q -> %q", n, got)
		}
	}
}

func TestJSONBytesPreservesValidJSONWithCustomRule(t *testing.T) {
	r, err := New([]config.RedactRule{{Name: "custom_pw", Pattern: `"password":"[^"]+"`}})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"type":"user","password":"Q7vK9mP2zR4xT6nL"}`)
	out := r.JSONBytes(raw)
	if !json.Valid(out) {
		t.Fatalf("expected valid JSON after redaction, got %s", string(out))
	}
	if strings.Contains(string(out), "Q7vK9mP2zR4xT6nL") {
		t.Fatalf("secret leaked in %s", string(out))
	}
}
