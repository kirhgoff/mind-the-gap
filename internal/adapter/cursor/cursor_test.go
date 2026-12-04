package cursor

import (
	"testing"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
)

func TestCursorTimestampAndResumeState(t *testing.T) {
	ts, ok := ParseCursorTimestamp("<timestamp>Monday, Nov 23, 2026, 10:53 AM (UTC+11)</timestamp>\n<user_query>hi</user_query>")
	if !ok {
		t.Fatal("failed to parse cursor timestamp")
	}
	want := time.Date(2026, 11, 22, 23, 53, 0, 0, time.UTC)
	if !ts.Equal(want) {
		t.Fatalf("got %s, want %s", ts, want)
	}

	ad := New()
	dec, err := ad.NewDecoder(adapter.SourceFile{NativeID: "chat1", Harness: "cursor"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	out1, err := dec.Decode([]byte(`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Monday, Nov 23, 2026, 10:53 AM (UTC+11)</timestamp>\n<user_query>Fix CheckoutView</user_query>"}]}}`), 0)
	if err != nil || len(out1.Events) != 1 || out1.Events[0].Body != "Fix CheckoutView" {
		t.Fatalf("unexpected user decode: %+v err=%v", out1.Events, err)
	}

	resumed, err := ad.NewDecoder(adapter.SourceFile{NativeID: "chat1", Harness: "cursor"}, dec.State())
	if err != nil {
		t.Fatal(err)
	}
	out2, err := resumed.Decode([]byte(`{"role":"assistant","message":{"content":[{"type":"text","text":"On it"},{"type":"tool_use","name":"Task","input":{"description":"Scout","subagent_type":"explore","prompt":"Explore CheckoutView in ios/"}}]}}`), 100)
	if err != nil || len(out2.Events) != 2 || len(out2.Spawns) != 1 {
		t.Fatalf("unexpected assistant decode: events=%d spawns=%d err=%v", len(out2.Events), len(out2.Spawns), err)
	}
	if !out2.Events[0].TS.Equal(want) {
		t.Fatalf("resumed decoder lost timestamp: got %s, want %s", out2.Events[0].TS, want)
	}

	outErr, err := resumed.Decode([]byte(`{"type":"turn_ended","status":"error","error":"Connection failed"}`), 200)
	if err != nil || len(outErr.Events) != 1 || !outErr.Events[0].IsError {
		t.Fatalf("expected error system event for turn_ended error: %+v", outErr.Events)
	}
	outOk, err := resumed.Decode([]byte(`{"type":"turn_ended","status":"success"}`), 250)
	if err != nil || len(outOk.Events) != 0 {
		t.Fatalf("expected turn_ended success to be dropped: %+v", outOk.Events)
	}
}
