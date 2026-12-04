package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/extract"
	"github.com/kirhgoff/mind-the-gap/internal/model"
	"github.com/tidwall/gjson"
)

const AdapterVersion = 1

var uuidRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

type Adapter struct{}

func New() *Adapter        { return &Adapter{} }
func (a *Adapter) Name() string { return "codex" }
func (a *Adapter) Version() int { return AdapterVersion }

func (a *Adapter) SkipLine(line []byte) bool {
	t := gjson.GetBytes(line, "type").String()
	if t == "compacted" {
		return true
	}
	if t == "event_msg" {
		pt := gjson.GetBytes(line, "payload.type").String()
		return pt != "user_message" && pt != "agent_message" && pt != "turn_aborted" && pt != "context_compacted"
	}
	return false
}

func (a *Adapter) Discover(_ context.Context, roots []config.SourceRoot) ([]adapter.SourceFile, error) {
	var out []adapter.SourceFile
	for _, root := range roots {
		if root.Harness != "codex" || !root.IsEnabled() {
			continue
		}
		titles := loadSessionIndex(filepath.Join(root.Path, "session_index.jsonl"))
		sessDir := filepath.Join(root.Path, "sessions")
		if _, err := os.Stat(sessDir); err != nil {
			continue
		}
		_ = filepath.WalkDir(sessDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			nativeID := strings.TrimSuffix(strings.TrimPrefix(d.Name(), "rollout-"), ".jsonl")
			if m := uuidRe.FindString(d.Name()); m != "" {
				nativeID = m
			}
			out = append(out, adapter.SourceFile{
				Path: path, Harness: "codex", SourceLabel: root.Label,
				NativeID: nativeID, Role: "main", TitleHint: titles[nativeID],
			})
			return nil
		})
	}
	return out, nil
}

func loadSessionIndex(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		r := gjson.ParseBytes(sc.Bytes())
		if id, title := r.Get("id").String(), strings.TrimSpace(r.Get("thread_name").String()); id != "" && title != "" {
			out[id] = title
		}
	}
	return out
}

type decoderState struct {
	Turn             int64  `json:"turn"`
	LastCwd          string `json:"last_cwd"`
	SawResponseUser  bool   `json:"saw_response_user"`
	SawResponseAsst  bool   `json:"saw_response_asst"`
	SubagentHistory  bool   `json:"subagent_history"`
	HistoryStartOrd  int64  `json:"history_start_ord"`
	ItemOrdinal      int64  `json:"item_ordinal"`
	SpawnCallPending string `json:"spawn_call_pending"`
	TitleApplied     bool   `json:"title_applied"`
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

func (d *decoder) Decode(line []byte, offset int64) (model.DecodeOutput, error) {
	var out model.DecodeOutput
	if !d.state.TitleApplied && d.file.TitleHint != "" {
		d.state.TitleApplied = true
		out.Patch = adapter.MergePatch(out.Patch, &model.SessionPatch{Title: d.file.TitleHint})
	}
	if !gjson.ValidBytes(line) {
		return out, fmt.Errorf("invalid json")
	}
	r := gjson.ParseBytes(line)
	ts, _ := time.Parse(time.RFC3339Nano, r.Get("timestamp").String())
	patch := &model.SessionPatch{TimeQuality: model.TimeExact}
	if !ts.IsZero() {
		patch.StartedAt = ts
		patch.EndedAt = ts
	}
	srcLen := int64(len(line))
	payload := r.Get("payload")

	switch r.Get("type").String() {
	case "session_meta":
		if cwd := payload.Get("cwd").String(); cwd != "" {
			patch.Cwd = cwd
			d.state.LastCwd = cwd
		}
		patch.GitBranch = payload.Get("git.branch").String()
		patch.RepoURL = payload.Get("git.repository_url").String()
		if ord := payload.Get("subagent_history_start_ordinal"); ord.Exists() && ord.Int() > 0 {
			d.state.SubagentHistory = true
			d.state.HistoryStartOrd = ord.Int()
		}
		if sub := payload.Get("source.subagent"); sub.Exists() {
			if sub.Type == gjson.String {
				if sub.String() == "review" || strings.Contains(sub.String(), "guardian") {
					patch.AgentType = "guardian"
					patch.Depth = 1
					patch.HasDepth = true
				}
			} else if tsObj := sub.Get("thread_spawn"); tsObj.Exists() {
				if pid := tsObj.Get("parent_thread_id").String(); pid != "" {
					patch.ParentID = "codex:" + pid
				}
				patch.Depth = max(1, int(tsObj.Get("depth").Int()))
				patch.HasDepth = true
				patch.AgentLabel = tsObj.Get("agent_nickname").String()
				patch.AgentType = tsObj.Get("agent_role").String()
			}
		}
	case "turn_context":
		if cwd := payload.Get("cwd").String(); cwd != "" {
			patch.Cwd = cwd
			d.state.LastCwd = cwd
		}
		if mdl := payload.Get("model").String(); mdl != "" {
			patch.Model = mdl
		}
	case "response_item":
		ord := r.Get("ordinal")
		isCopied := d.state.SubagentHistory && ord.Exists() && ord.Int() < d.state.HistoryStartOrd
		d.decodeResponseItem(payload, isCopied, ts, offset, srcLen, &out)
	case "event_msg":
		pt := payload.Get("type").String()
		switch pt {
		case "user_message":
			if !d.state.SawResponseUser {
				if msg := strings.TrimSpace(payload.Get("message").String()); msg != "" {
					d.state.Turn++
					out.Events = append(out.Events, model.Event{
						Turn: d.state.Turn, TS: ts, Kind: model.KindUser, Role: "user",
						Body: adapter.SanitizeBlobs(msg), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
					})
				}
			}
		case "agent_message":
			if !d.state.SawResponseAsst {
				if msg := strings.TrimSpace(payload.Get("message").String()); msg != "" {
					out.Events = append(out.Events, model.Event{
						Turn: d.state.Turn, TS: ts, Kind: model.KindAssistant, Role: "assistant",
						Body: adapter.SanitizeBlobs(msg), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
					})
				}
			}
		case "turn_aborted":
			reason := payload.Get("reason").String()
			if reason == "" {
				reason = "aborted"
			}
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: "turn_aborted",
				Role: "system", Body: "turn_aborted: " + reason, IsError: true, Searchable: true,
				SrcOffset: offset, SrcLen: srcLen,
			})
		case "context_compacted":
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: "context_compacted",
				Role: "system", Body: "context_compacted", Searchable: true,
				SrcOffset: offset, SrcLen: srcLen,
			})
		default:
			out.DropRawLine = true
			return out, nil
		}
	case "compacted":
		out.DropRawLine = true
		return out, nil
	}

	out.Patch = adapter.MergePatch(out.Patch, patch)
	return out, nil
}

func (d *decoder) decodeResponseItem(p gjson.Result, isCopiedHistory bool, ts time.Time, offset, srcLen int64, out *model.DecodeOutput) {
	switch p.Get("type").String() {
	case "message":
		role := p.Get("role").String()
		var parts []string
		p.Get("content").ForEach(func(_, blk gjson.Result) bool {
			if t := blk.Get("text").String(); t != "" {
				parts = append(parts, t)
			} else if blk.Get("type").String() == "input_image" {
				parts = append(parts, "[image]")
			}
			return true
		})
		body := strings.TrimSpace(strings.Join(parts, "\n"))
		if body == "" {
			return
		}
		if isCopiedHistory || role == "developer" || role == "system" || adapter.IsBoilerplate(body) {
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindMeta, Role: role,
				Body: adapter.SanitizeBlobs(body), Searchable: false, SrcOffset: offset, SrcLen: srcLen,
			})
			return
		}
		if role == "user" {
			d.state.SawResponseUser = true
			d.state.Turn++
			if q, ok := adapter.ExtractUserQuery(body); ok {
				body = q
			}
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindUser, Role: "user",
				Body: adapter.SanitizeBlobs(body), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
			})
		} else if role == "assistant" {
			d.state.SawResponseAsst = true
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindAssistant, Role: "assistant",
				Body: adapter.SanitizeBlobs(body), Searchable: true, SrcOffset: offset, SrcLen: srcLen,
			})
		}
	case "function_call":
		name := p.Get("name").String()
		callID := p.Get("call_id").String()
		argsStr := p.Get("arguments").String()
		var input map[string]any
		if argsStr != "" {
			_ = json.Unmarshal([]byte(argsStr), &input)
		}
		formatted := extract.FormatToolInput(input)
		if formatted == "" {
			formatted = argsStr
		}
		if name == "spawn_agent" {
			d.state.SpawnCallPending = callID
		}
		kind, searchable := model.KindToolCall, true
		if isCopiedHistory {
			kind, searchable = model.KindMeta, false
		}
		out.Events = append(out.Events, model.Event{
			Turn: d.state.Turn, TS: ts, Kind: kind, Role: "assistant",
			Body: adapter.SanitizeBlobs(name + " " + formatted), ToolName: name, ToolCallID: callID,
			ToolHeadline: extract.Headline(name, input), ToolInput: formatted,
			Searchable: searchable, SrcOffset: offset, SrcLen: srcLen,
		})
		if !isCopiedHistory {
			out.Files = append(out.Files, extract.ToolFiles(name, input, d.state.LastCwd, 0)...)
		}
	case "custom_tool_call":
		name := p.Get("name").String()
		callID := p.Get("call_id").String()
		rawInput := p.Get("input").String()
		headline := extract.ExecCmdHeadline(rawInput)
		if name == "apply_patch" {
			headline = extract.Headline(name, map[string]any{"input": rawInput})
		}
		kind, searchable := model.KindToolCall, true
		if isCopiedHistory {
			kind, searchable = model.KindMeta, false
		}
		out.Events = append(out.Events, model.Event{
			Turn: d.state.Turn, TS: ts, Kind: kind, Role: "assistant",
			Body: adapter.SanitizeBlobs(name + " " + rawInput), ToolName: name, ToolCallID: callID,
			ToolHeadline: headline, ToolInput: rawInput,
			Searchable: searchable, SrcOffset: offset, SrcLen: srcLen,
		})
		if !isCopiedHistory && name == "apply_patch" {
			out.Files = append(out.Files, extract.ApplyPatchFiles(rawInput, d.state.LastCwd, 0)...)
		}
	case "function_call_output", "custom_tool_call_output":
		callID := p.Get("call_id").String()
		output := p.Get("output").String()
		if callID != "" && callID == d.state.SpawnCallPending {
			d.state.SpawnCallPending = ""
			if r := gjson.Parse(output); r.Get("agent_id").String() != "" {
				out.Spawns = append(out.Spawns, model.SpawnHint{
					CallID:        callID,
					ChildNativeID: r.Get("agent_id").String(),
					AgentLabel:    r.Get("nickname").String(),
				})
			}
		}
		kind, searchable := model.KindToolResult, true
		if isCopiedHistory {
			kind, searchable = model.KindMeta, false
		}
		out.Events = append(out.Events, model.Event{
			Turn: d.state.Turn, TS: ts, Kind: kind, Role: "tool",
			Body: adapter.SanitizeBlobs(output), ToolCallID: callID,
			Searchable: searchable, SrcOffset: offset, SrcLen: srcLen,
		})
	case "reasoning":
		var parts []string
		p.Get("summary").ForEach(func(_, blk gjson.Result) bool {
			if t := blk.Get("text").String(); t != "" {
				parts = append(parts, t)
			}
			return true
		})
		if len(parts) > 0 && !isCopiedHistory {
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindThinking, Role: "assistant",
				Body: adapter.SanitizeBlobs(strings.Join(parts, "\n")), Searchable: true,
				SrcOffset: offset, SrcLen: srcLen,
			})
		}
	}
}
