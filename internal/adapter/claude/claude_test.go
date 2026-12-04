package claude

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/model"
)

func TestClaudeDecodeAndSubagentMeta(t *testing.T) {
	tmp := t.TempDir()
	subPath := filepath.Join(tmp, "agent-abc123.jsonl")
	metaPath := filepath.Join(tmp, "agent-abc123.meta.json")
	if err := os.WriteFile(metaPath, []byte(`{"agentType":"general-purpose","description":"Review ENG-1042","toolUseId":"toolu_01","spawnDepth":1,"model":"sonnet"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	ad := New()
	dec, err := ad.NewDecoder(adapter.SourceFile{
		Path:       subPath,
		Harness:    "claude",
		NativeID:   "abc123",
		ParentHint: "parent-1",
		Role:       "subagent",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	lines := []string{
		`{"type":"api-request-blob","data":"huge"}`,
		`{"type":"user","uuid":"u1","sessionId":"parent-1","isSidechain":true,"timestamp":"2026-11-20T04:00:00Z","cwd":"/repo","gitBranch":"ENG-1042-fix","turnOrigin":"human","message":{"role":"user","content":"Check ENG-1042"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"parent-1","timestamp":"2026-11-20T04:00:02Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"pondering"},{"type":"text","text":"Checking now"},{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"/repo/App.kt"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"parent-1","timestamp":"2026-11-20T04:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok","is_error":false}]},"toolUseResult":{"filePath":"/repo/App.kt"}}`,
		`{"type":"user","uuid":"u3","sessionId":"parent-1","timestamp":"2026-11-20T04:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"plain"}]},"toolUseResult":"string-result"}`,
		`{"type":"user","uuid":"u4","sessionId":"parent-1","isCompactSummary":true,"timestamp":"2026-11-20T04:00:05Z","message":{"role":"user","content":"Compacted summary text"}}`,
		`{"type":"attachment","uuid":"att1","attachment":{"type":"hook_success","message":"ignored"}}`,
		`{"type":"pr-link","prUrl":"https://github.com/acme-org/acme-app/pull/464"}`,
	}

	var events []model.Event
	var patch *model.SessionPatch
	var dropped int
	var prCount int
	for _, ln := range lines {
		out, err := dec.Decode([]byte(ln), 0)
		if err != nil {
			t.Fatalf("decode %q: %v", ln, err)
		}
		if out.DropRawLine {
			dropped++
		}
		events = append(events, out.Events...)
		if out.Patch != nil {
			patch = adapter.MergePatch(patch, out.Patch)
		}
		for _, e := range out.Entities {
			if e.Kind == "pr" {
				prCount++
			}
		}
	}

	if dropped != 2 {
		t.Fatalf("dropped = %d, want 2", dropped)
	}
	if prCount != 1 {
		t.Fatalf("prCount = %d, want 1", prCount)
	}
	if patch.ParentID != "claude:parent-1" || patch.SpawnCallID != "toolu_01" || patch.AgentType != "general-purpose" {
		t.Fatalf("unexpected subagent patch: %+v", patch)
	}
	if len(events) != 7 {
		t.Fatalf("got %d events, want 7: %+v", len(events), events)
	}
	if events[0].Kind != model.KindUser || events[1].Kind != model.KindThinking || events[2].Kind != model.KindAssistant || events[3].Kind != model.KindToolCall || events[6].Kind != model.KindSummary {
		t.Fatalf("unexpected event kinds: %+v", events)
	}
}
