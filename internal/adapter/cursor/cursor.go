package cursor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/extract"
	"github.com/kirhgoff/mind-the-gap/internal/model"
	"github.com/tidwall/gjson"
)

const AdapterVersion = 1

var (
	timestampTagRe = regexp.MustCompile(`(?s)<timestamp>\s*(.*?)\s*</timestamp>`)
	utcOffsetRe    = regexp.MustCompile(`\(UTC([+-])(\d{1,2})(?::?(\d{2}))?\)`)
	shellCdRe      = regexp.MustCompile(`(?:^|&&|;|\n)\s*cd\s+(?:"([^"]+)"|'([^']+)'|(\S+))`)
)

type Adapter struct{}

func New() *Adapter        { return &Adapter{} }
func (a *Adapter) Name() string { return "cursor" }
func (a *Adapter) Version() int { return AdapterVersion }

func (a *Adapter) SkipLine(line []byte) bool {
	if gjson.GetBytes(line, "type").String() == "turn_ended" {
		st := gjson.GetBytes(line, "status").String()
		return st == "success" || st == ""
	}
	return false
}

func (a *Adapter) Discover(_ context.Context, roots []config.SourceRoot) ([]adapter.SourceFile, error) {
	var out []adapter.SourceFile
	for _, root := range roots {
		if root.Harness != "cursor" || !root.IsEnabled() {
			continue
		}
		slugs, err := os.ReadDir(root.Path)
		if err != nil {
			continue
		}
		for _, slug := range slugs {
			if !slug.IsDir() {
				continue
			}
			atDir := filepath.Join(root.Path, slug.Name(), "agent-transcripts")
			chats, err := os.ReadDir(atDir)
			if err != nil {
				continue
			}
			for _, chat := range chats {
				if !chat.IsDir() {
					continue
				}
				chatID := chat.Name()
				chatDir := filepath.Join(atDir, chatID)
				mainPath := filepath.Join(chatDir, chatID+".jsonl")
				if _, err := os.Stat(mainPath); err == nil {
					out = append(out, adapter.SourceFile{
						Path: mainPath, Harness: "cursor", SourceLabel: root.Label,
						NativeID: chatID, Role: "main", Slug: slug.Name(),
					})
				}
				subDir := filepath.Join(chatDir, "subagents")
				subs, err := os.ReadDir(subDir)
				if err != nil {
					continue
				}
				for _, sub := range subs {
					if sub.IsDir() || !strings.HasSuffix(sub.Name(), ".jsonl") {
						continue
					}
					out = append(out, adapter.SourceFile{
						Path: filepath.Join(subDir, sub.Name()), Harness: "cursor", SourceLabel: root.Label,
						NativeID: strings.TrimSuffix(sub.Name(), ".jsonl"), ParentHint: chatID,
						Role: "subagent", Slug: slug.Name(),
					})
				}
			}
		}
	}
	return out, nil
}

type decoderState struct {
	Turn      int64  `json:"turn"`
	LastTSISO string `json:"last_ts_iso"`
	SeqHint   int64  `json:"seq_hint"`
}

type decoder struct {
	file  adapter.SourceFile
	state decoderState
}

func (a *Adapter) NewDecoder(f adapter.SourceFile, rawState []byte) (adapter.Decoder, error) {
	var st decoderState
	if len(rawState) > 0 {
		_ = json.Unmarshal(rawState, &st)
	}
	return &decoder{file: f, state: st}, nil
}

func (d *decoder) State() []byte {
	b, _ := json.Marshal(d.state)
	return b
}

func (d *decoder) lastTS() time.Time {
	if d.state.LastTSISO == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, d.state.LastTSISO)
	return t
}

func (d *decoder) Decode(line []byte, offset int64) (model.DecodeOutput, error) {
	var out model.DecodeOutput
	if !gjson.ValidBytes(line) {
		return out, fmt.Errorf("invalid json")
	}
	r := gjson.ParseBytes(line)
	srcLen := int64(len(line))
	patch := &model.SessionPatch{TimeQuality: model.TimeDerived}
	if d.file.Role == "subagent" && d.file.ParentHint != "" {
		patch.ParentID = "cursor:" + d.file.ParentHint
		patch.Depth = 1
		patch.HasDepth = true
	}

	if r.Get("type").String() == "turn_ended" {
		st := r.Get("status").String()
		if st == "success" || st == "" {
			out.DropRawLine = true
			return out, nil
		}
		ts := d.lastTS()
		body := "turn_ended (" + st + ")"
		if e := r.Get("error").String(); e != "" {
			body += ": " + e
		}
		out.Events = append(out.Events, model.Event{
			Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: "turn_ended",
			Role: "system", Body: body, IsError: st == "error" || r.Get("error").String() != "",
			Searchable: true, SrcOffset: offset, SrcLen: srcLen,
		})
		out.Patch = patch
		return out, nil
	}

	switch r.Get("role").String() {
	case "user":
		d.decodeUser(r, offset, srcLen, patch, &out)
	case "assistant":
		d.decodeAssistant(r, offset, srcLen, patch, &out)
	}

	out.Patch = patch
	return out, nil
}

func (d *decoder) decodeUser(r gjson.Result, offset, srcLen int64, patch *model.SessionPatch, out *model.DecodeOutput) {
	var texts []string
	var ts time.Time
	content := r.Get("message.content")
	if content.Type == gjson.String {
		if t, ok := ParseCursorTimestamp(content.String()); ok {
			ts = t
		}
		texts = append(texts, content.String())
	} else {
		content.ForEach(func(_, blk gjson.Result) bool {
			switch blk.Get("type").String() {
			case "text":
				raw := blk.Get("text").String()
				if t, ok := ParseCursorTimestamp(raw); ok && ts.IsZero() {
					ts = t
				}
				texts = append(texts, raw)
			case "image":
				texts = append(texts, "[image]")
			}
			return true
		})
	}
	if !ts.IsZero() {
		d.state.LastTSISO = ts.UTC().Format(time.RFC3339Nano)
		patch.StartedAt = ts
		patch.EndedAt = ts
	} else {
		ts = d.lastTS()
	}

	rawJoined := strings.TrimSpace(strings.Join(texts, "\n"))
	if rawJoined == "" {
		return
	}
	body := rawJoined
	if q, ok := adapter.ExtractUserQuery(rawJoined); ok {
		body = q
	} else {
		body = strings.TrimSpace(timestampTagRe.ReplaceAllString(rawJoined, ""))
	}
	if body == "" {
		return
	}
	kind, searchable := model.KindUser, true
	if adapter.IsBoilerplate(body) {
		kind, searchable = model.KindMeta, false
	} else {
		d.state.Turn++
	}
	out.Events = append(out.Events, model.Event{
		Turn: d.state.Turn, TS: ts, Kind: kind, Role: "user",
		Body: adapter.SanitizeBlobs(body), Searchable: searchable, SrcOffset: offset, SrcLen: srcLen,
	})
}

func (d *decoder) decodeAssistant(r gjson.Result, offset, srcLen int64, patch *model.SessionPatch, out *model.DecodeOutput) {
	ts := d.lastTS()
	r.Get("message.content").ForEach(func(_, blk gjson.Result) bool {
		switch blk.Get("type").String() {
		case "text":
			if t := strings.TrimSpace(blk.Get("text").String()); t != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindAssistant, Role: "assistant",
					Body: adapter.SanitizeBlobs(t), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "thinking":
			if t := strings.TrimSpace(blk.Get("thinking").String()); t != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindThinking, Role: "assistant",
					Body: adapter.SanitizeBlobs(t), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "tool_use":
			name := blk.Get("name").String()
			callID := blk.Get("id").String()
			if callID == "" {
				callID = fmt.Sprintf("cursor-tc-%d-%d", offset, d.state.SeqHint)
			}
			var input map[string]any
			if raw := blk.Get("input").Raw; raw != "" {
				_ = json.Unmarshal([]byte(raw), &input)
			}
			if name == "UpdateCurrentStep" {
				if step, _ := input["step"].(string); strings.TrimSpace(step) != "" {
					out.Events = append(out.Events, model.Event{
						Turn: d.state.Turn, TS: ts, Kind: model.KindSummary, Subkind: "step", Role: "assistant",
						Body: step, ToolName: name, ToolCallID: callID, Searchable: true, SrcOffset: offset, SrcLen: srcLen,
					})
					d.state.SeqHint++
					return true
				}
			}
			formatted := extract.FormatToolInput(input)
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindToolCall, Role: "assistant",
				Body: adapter.SanitizeBlobs(name + " " + formatted), ToolName: name, ToolCallID: callID,
				ToolHeadline: extract.Headline(name, input), ToolInput: formatted,
				Searchable: true, SrcOffset: offset, SrcLen: srcLen,
			})
			out.Files = append(out.Files, extract.ToolFiles(name, input, "", 0)...)
			if patch.Cwd == "" {
				if cwdHint := extractShellCwdHint(name, input); cwdHint != "" {
					patch.Cwd = cwdHint
				}
			}
			if hint := extractTaskSpawn(name, callID, input); hint != nil {
				out.Spawns = append(out.Spawns, *hint)
			}
			d.state.SeqHint++
		}
		return true
	})
	if !ts.IsZero() {
		patch.EndedAt = ts
	}
}

func extractTaskSpawn(name, callID string, input map[string]any) *model.SpawnHint {
	args := input
	if name == "CallDynamicTool" {
		if tn, _ := input["toolName"].(string); tn != "Task" {
			return nil
		}
		args, _ = input["arguments"].(map[string]any)
	} else if name != "Task" {
		return nil
	}
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	at, _ := args["subagent_type"].(string)
	desc, _ := args["description"].(string)
	mdl, _ := args["model"].(string)
	return &model.SpawnHint{
		CallID: callID, PromptPrefix: adapter.NormalizePromptPrefix(prompt, 300),
		AgentType: at, AgentLabel: desc, Model: mdl,
	}
}

func extractShellCwdHint(name string, input map[string]any) string {
	if name != "Shell" && name != "Bash" && name != "run_terminal_cmd" {
		return ""
	}
	if wd, ok := input["working_directory"].(string); ok && strings.HasPrefix(wd, "/") {
		return wd
	}
	cmd, _ := input["command"].(string)
	if cmd == "" {
		return ""
	}
	m := shellCdRe.FindStringSubmatch(cmd)
	for i := 1; i < len(m); i++ {
		if strings.HasPrefix(m[i], "/") {
			return m[i]
		}
	}
	return ""
}

func ParseCursorTimestamp(s string) (time.Time, bool) {
	if !strings.Contains(s, "<timestamp>") {
		return time.Time{}, false
	}
	m := timestampTagRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(m[1])
	loc := time.UTC
	if om := utcOffsetRe.FindStringSubmatch(raw); len(om) >= 3 {
		sign := 1
		if om[1] == "-" {
			sign = -1
		}
		hours, _ := strconv.Atoi(om[2])
		mins := 0
		if len(om) >= 4 && om[3] != "" {
			mins, _ = strconv.Atoi(om[3])
		}
		loc = time.FixedZone("UTC"+om[1]+om[2], sign*(hours*3600+mins*60))
		raw = strings.TrimSpace(utcOffsetRe.ReplaceAllString(raw, ""))
	}
	for _, layout := range []string{
		"Monday, Jan 2, 2006, 3:04 PM", "Monday, January 2, 2006, 3:04 PM",
		"Mon, Jan 2, 2006, 3:04 PM", "Jan 2, 2006, 3:04 PM", time.RFC3339,
	} {
		if t, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
