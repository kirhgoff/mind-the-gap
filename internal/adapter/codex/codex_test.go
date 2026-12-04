package codex

import (
	"testing"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/model"
)

func TestCodexSubagentHistorySuppressionAndLegacyFallback(t *testing.T) {
	ad := New()
	dec, err := ad.NewDecoder(adapter.SourceFile{NativeID: "child-1", Harness: "codex"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	lines := []string{
		`{"timestamp":"2026-10-03T05:12:26Z","ordinal":0,"type":"session_meta","payload":{"id":"child-1","cwd":"/repo","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent-1","depth":1,"agent_path":"/root/qa","agent_nickname":"Kuhn"}}},"subagent_history_start_ordinal":5,"git":{"branch":"eng-109","repository_url":"https://github.com/acme-org/acme-app.git"}}}`,
		`{"timestamp":"2026-10-03T05:12:27Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"inherited prompt"}],"internal_chat_message_metadata":{"content_item_kinds":["user.text"]}}}`,
		`{"timestamp":"2026-10-03T05:12:28Z","ordinal":5,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"actual child prompt"}],"internal_chat_message_metadata":{"content_item_kinds":["user.text"]}}}`,
		`{"timestamp":"2026-10-03T05:12:29Z","ordinal":6,"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"c1","input":"tools.exec_command({cmd: \"go test ./...\"})"}}`,
		`{"timestamp":"2026-10-03T05:12:30Z","ordinal":7,"type":"event_msg","payload":{"type":"item_completed"}}`,
	}

	var events []model.Event
	var parentID, repoURL string
	for _, ln := range lines {
		out, err := dec.Decode([]byte(ln), 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.Patch != nil {
			if out.Patch.ParentID != "" {
				parentID = out.Patch.ParentID
			}
			if out.Patch.RepoURL != "" {
				repoURL = out.Patch.RepoURL
			}
		}
		events = append(events, out.Events...)
	}

	if parentID != "codex:parent-1" || repoURL != "https://github.com/acme-org/acme-app.git" {
		t.Fatalf("unexpected meta: parent=%q repo=%q", parentID, repoURL)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	if events[0].Kind != model.KindMeta || events[0].Searchable {
		t.Fatalf("expected inherited event to be meta & non-searchable: %+v", events[0])
	}
	if events[1].Kind != model.KindUser || !events[1].Searchable {
		t.Fatalf("expected real child prompt to be searchable user: %+v", events[1])
	}
	if events[2].ToolHeadline != "go test ./..." {
		t.Fatalf("unexpected exec headline: %q", events[2].ToolHeadline)
	}

	legacyDec, _ := ad.NewDecoder(adapter.SourceFile{NativeID: "legacy-1", Harness: "codex"}, nil)
	out, err := legacyDec.Decode([]byte(`{"timestamp":"2026-07-11T01:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"hello legacy"}}`), 0)
	if err != nil || len(out.Events) != 1 || out.Events[0].Kind != model.KindUser {
		t.Fatalf("legacy user_message fallback failed: %+v, err=%v", out.Events, err)
	}
}
