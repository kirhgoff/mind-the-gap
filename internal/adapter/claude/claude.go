package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kirhgoff/mind-the-gap/internal/adapter"
	"github.com/kirhgoff/mind-the-gap/internal/config"
	"github.com/kirhgoff/mind-the-gap/internal/extract"
	"github.com/kirhgoff/mind-the-gap/internal/model"
	"github.com/tidwall/gjson"
)

const AdapterVersion = 1

var keptAttachments = map[string]bool{
	"queued_command": true, "hook_additional_context": true,
	"hook_system_message": true, "edited_text_file": true,
	"file": true, "task_status": true,
}

var skipTypes = map[string]bool{
	"api-request": true, "api-request-blob": true, "api-request-shape": true,
	"last-prompt": true, "permission-mode": true, "mode": true,
	"atis-latch": true, "queue-operation": true, "file-history-snapshot": true,
	"file-history-delta": true, "cost-state": true, "progress": true,
	"session-owner": true, "tools-used": true, "frame-link": true,
	"dev-mods": true, "data-flow-records": true, "isolation-latch": true,
	"derived-from": true, "artifact-autoreact-ledger": true,
	"artifact-comment-monitor": true, "fork-context-ref": true,
	"data-flow-incomplete": true, "continued-in": true,
	"custom-title": true, "agent-name": true,
}

type Adapter struct{}

func New() *Adapter        { return &Adapter{} }
func (a *Adapter) Name() string { return "claude" }
func (a *Adapter) Version() int { return AdapterVersion }

func (a *Adapter) SkipLine(line []byte) bool {
	t := gjson.GetBytes(line, "type").String()
	if skipTypes[t] {
		return true
	}
	if t == "attachment" {
		at := gjson.GetBytes(line, "attachment.type").String()
		return !keptAttachments[at]
	}
	if t == "system" {
		switch gjson.GetBytes(line, "subtype").String() {
		case "turn_duration", "stop_hook_summary", "agents_killed", "scheduled_task_fire", "model_consent_fallback", "":
			return true
		}
	}
	return false
}

func (a *Adapter) Discover(_ context.Context, roots []config.SourceRoot) ([]adapter.SourceFile, error) {
	var out []adapter.SourceFile
	for _, root := range roots {
		if root.Harness != "claude" || !root.IsEnabled() {
			continue
		}
		projectsDir := filepath.Join(root.Path, "projects")
		slugs, err := os.ReadDir(projectsDir)
		if err != nil {
			continue
		}
		for _, slugEntry := range slugs {
			if !slugEntry.IsDir() {
				continue
			}
			slugPath := filepath.Join(projectsDir, slugEntry.Name())
			entries, err := os.ReadDir(slugPath)
			if err != nil {
				continue
			}
			for _, ent := range entries {
				name := ent.Name()
				if !ent.IsDir() && strings.HasSuffix(name, ".jsonl") && !strings.Contains(name, ".forked-skill.") {
					out = append(out, adapter.SourceFile{
						Path: filepath.Join(slugPath, name), Harness: "claude",
						SourceLabel: root.Label, NativeID: strings.TrimSuffix(name, ".jsonl"),
						Role: "main", Slug: slugEntry.Name(),
					})
					continue
				}
				if !ent.IsDir() {
					continue
				}
				subDir := filepath.Join(slugPath, name, "subagents")
				subs, err := os.ReadDir(subDir)
				if err != nil {
					continue
				}
				for _, sub := range subs {
					subName := sub.Name()
					if sub.IsDir() || !strings.HasSuffix(subName, ".jsonl") || strings.Contains(subName, ".forked-skill.") {
						continue
					}
					agentID := strings.TrimPrefix(strings.TrimSuffix(subName, ".jsonl"), "agent-")
					out = append(out, adapter.SourceFile{
						Path: filepath.Join(subDir, subName), Harness: "claude",
						SourceLabel: root.Label, NativeID: agentID,
						ParentHint: name, Role: "subagent", Slug: slugEntry.Name(),
					})
				}
			}
		}
	}
	return out, nil
}

type decoderState struct {
	Turn        int64  `json:"turn"`
	LastCwd     string `json:"last_cwd"`
	MetaApplied bool   `json:"meta_applied"`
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

func (d *decoder) applySubagentMeta(out *model.DecodeOutput) {
	if d.state.MetaApplied || d.file.Role != "subagent" {
		return
	}
	d.state.MetaApplied = true
	patch := &model.SessionPatch{Depth: 1, HasDepth: true}
	if d.file.ParentHint != "" {
		patch.ParentID = "claude:" + d.file.ParentHint
	}
	if data, err := os.ReadFile(strings.TrimSuffix(d.file.Path, ".jsonl") + ".meta.json"); err == nil && gjson.ValidBytes(data) {
		r := gjson.ParseBytes(data)
		patch.AgentType = r.Get("agentType").String()
		patch.AgentLabel = r.Get("description").String()
		patch.SpawnCallID = r.Get("toolUseId").String()
		if patch.SpawnCallID == "" {
			patch.SpawnCallID = r.Get("toolUseID").String()
		}
		if sd := int(r.Get("spawnDepth").Int()); sd > 0 {
			patch.Depth = sd
		}
		if mdl := r.Get("model").String(); mdl != "" {
			patch.Model = mdl
		}
	}
	out.Patch = adapter.MergePatch(out.Patch, patch)
}

func (d *decoder) Decode(line []byte, offset int64) (model.DecodeOutput, error) {
	var out model.DecodeOutput
	d.applySubagentMeta(&out)

	if !gjson.ValidBytes(line) {
		return out, fmt.Errorf("invalid json")
	}
	r := gjson.ParseBytes(line)
	recType := r.Get("type").String()
	if skipTypes[recType] {
		out.DropRawLine = true
		return out, nil
	}

	ts, _ := time.Parse(time.RFC3339Nano, r.Get("timestamp").String())
	cwd := r.Get("cwd").String()
	if cwd != "" {
		d.state.LastCwd = cwd
	}
	patch := &model.SessionPatch{
		Cwd:         cwd,
		GitBranch:   r.Get("gitBranch").String(),
		TimeQuality: model.TimeExact,
	}
	if !ts.IsZero() {
		patch.StartedAt = ts
		patch.EndedAt = ts
	}
	if r.Get("isSidechain").Bool() && d.file.Role == "subagent" {
		if sid := r.Get("sessionId").String(); sid != "" {
			patch.ParentID = "claude:" + sid
		}
	}

	srcLen := int64(len(line))
	uuid := r.Get("uuid").String()
	parentUUID := r.Get("parentUuid").String()

	switch recType {
	case "ai-title":
		patch.Title = strings.TrimSpace(r.Get("aiTitle").String())
	case "summary":
		patch.TitleFall = strings.TrimSpace(r.Get("summary").String())
	case "pr-link":
		if u := r.Get("prUrl").String(); u != "" {
			out.Entities = append(out.Entities, model.Entity{Kind: "pr", Value: u, Source: "pr-link"})
		}
	case "user":
		d.decodeUser(r, uuid, parentUUID, ts, offset, srcLen, &out)
	case "assistant":
		if mdl := r.Get("message.model").String(); mdl != "" {
			patch.Model = mdl
		}
		d.decodeAssistant(r, uuid, parentUUID, ts, offset, srcLen, &out)
	case "attachment":
		att := r.Get("attachment")
		at := att.Get("type").String()
		if !keptAttachments[at] {
			out.DropRawLine = true
			return out, nil
		}
		body := flattenGJSON(att.Get("content"))
		if body == "" {
			body = att.Get("text").String()
		}
		if body == "" {
			body = att.Get("filePath").String()
		}
		if fp := att.Get("filePath").String(); fp != "" {
			out.Files = append(out.Files, model.FileTouch{Op: "read", AbsPath: fp})
		}
		if body != "" {
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: "attachment:" + at,
				Role: "system", Body: adapter.SanitizeBlobs(body), Searchable: true,
				NativeUUID: uuid, ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
			})
		}
	case "system":
		sub := r.Get("subtype").String()
		switch sub {
		case "away_summary":
			body := flattenGJSON(r.Get("content"))
			if body == "" {
				body = r.Get("summary").String()
			}
			if body != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindSummary, Subkind: sub, Role: "system",
					Body: adapter.SanitizeBlobs(body), Searchable: true,
					NativeUUID: uuid, ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "compact_boundary":
			body := r.Get("compactMetadata").Raw
			if body == "" {
				body = flattenGJSON(r.Get("content"))
			}
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: sub, Role: "system",
				Body: "compact_boundary " + body, Searchable: true,
				NativeUUID: uuid, ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
			})
		case "local_command", "informational":
			if body := flattenGJSON(r.Get("content")); body != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindSystem, Subkind: sub, Role: "system",
					Body: adapter.SanitizeBlobs(body), Searchable: true,
					NativeUUID: uuid, ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "turn_duration", "stop_hook_summary", "agents_killed", "scheduled_task_fire", "model_consent_fallback", "":
			out.DropRawLine = true
			return out, nil
		}
	}

	out.Patch = adapter.MergePatch(out.Patch, patch)
	return out, nil
}

func (d *decoder) decodeUser(r gjson.Result, uuid, parentUUID string, ts time.Time, offset, srcLen int64, out *model.DecodeOutput) {
	content := r.Get("message.content")
	if !content.Exists() {
		return
	}
	if content.Type == gjson.String {
		d.emitUserText(r, content.String(), uuid, parentUUID, ts, offset, srcLen, out)
		return
	}
	var textParts []string
	var toolResults []model.Event
	content.ForEach(func(_, blk gjson.Result) bool {
		switch blk.Get("type").String() {
		case "text":
			if t := blk.Get("text").String(); t != "" {
				textParts = append(textParts, t)
			}
		case "image":
			textParts = append(textParts, "[image]")
		case "tool_result":
			toolResults = append(toolResults, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindToolResult, Role: "tool",
				Body:       adapter.SanitizeBlobs(flattenGJSON(blk.Get("content"))),
				ToolCallID: blk.Get("tool_use_id").String(),
				IsError:    blk.Get("is_error").Bool(),
				Searchable: true, NativeUUID: uuid, ParentUUID: parentUUID,
				SrcOffset: offset, SrcLen: srcLen,
			})
		}
		return true
	})

	if len(toolResults) > 0 {
		if fp := r.Get("toolUseResult.filePath").String(); fp != "" {
			out.Files = append(out.Files, model.FileTouch{Op: "edit", AbsPath: fp})
		}
		for i := range toolResults {
			if i > 0 && uuid != "" {
				toolResults[i].NativeUUID = fmt.Sprintf("%s#tr%d", uuid, i)
			}
			out.Events = append(out.Events, toolResults[i])
		}
	}
	if len(textParts) > 0 {
		before := len(out.Events)
		d.emitUserText(r, strings.Join(textParts, "\n"), uuid, parentUUID, ts, offset, srcLen, out)
		if len(toolResults) > 0 && len(out.Events) > before && uuid != "" {
			out.Events[before].NativeUUID = uuid + "#text"
		}
	}
}

func (d *decoder) emitUserText(r gjson.Result, text, uuid, parentUUID string, ts time.Time, offset, srcLen int64, out *model.DecodeOutput) {
	body := adapter.SanitizeBlobs(text)
	kind := model.KindUser
	searchable := true
	switch {
	case r.Get("isCompactSummary").Bool():
		kind = model.KindSummary
	case r.Get("isMeta").Bool() || adapter.IsBoilerplate(body):
		kind = model.KindMeta
		searchable = false
	default:
		to := r.Get("turnOrigin").String()
		ok := r.Get("origin.kind").String()
		if to == "human" || ok == "human" || (to == "" && ok == "") {
			d.state.Turn++
		}
	}
	if q, ok := adapter.ExtractUserQuery(body); ok && kind == model.KindUser {
		body = q
	}
	out.Events = append(out.Events, model.Event{
		Turn: d.state.Turn, TS: ts, Kind: kind, Role: "user", Body: body,
		Searchable: searchable, NativeUUID: uuid, ParentUUID: parentUUID,
		SrcOffset: offset, SrcLen: srcLen,
	})
}

func (d *decoder) decodeAssistant(r gjson.Result, uuid, parentUUID string, ts time.Time, offset, srcLen int64, out *model.DecodeOutput) {
	content := r.Get("message.content")
	if !content.IsArray() {
		return
	}
	idx := 0
	nextUUID := func() string {
		if idx == 0 {
			idx++
			return uuid
		}
		if uuid == "" {
			return ""
		}
		u := fmt.Sprintf("%s#%d", uuid, idx)
		idx++
		return u
	}
	content.ForEach(func(_, blk gjson.Result) bool {
		switch blk.Get("type").String() {
		case "text":
			if t := strings.TrimSpace(blk.Get("text").String()); t != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindAssistant, Role: "assistant",
					Body: adapter.SanitizeBlobs(t), Searchable: true,
					NativeUUID: nextUUID(), ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "thinking":
			if t := strings.TrimSpace(blk.Get("thinking").String()); t != "" {
				out.Events = append(out.Events, model.Event{
					Turn: d.state.Turn, TS: ts, Kind: model.KindThinking, Role: "assistant",
					Body: adapter.SanitizeBlobs(t), Searchable: true,
					NativeUUID: nextUUID(), ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
				})
			}
		case "tool_use":
			name := blk.Get("name").String()
			callID := blk.Get("id").String()
			var input map[string]any
			if raw := blk.Get("input").Raw; raw != "" {
				_ = json.Unmarshal([]byte(raw), &input)
			}
			formatted := extract.FormatToolInput(input)
			out.Events = append(out.Events, model.Event{
				Turn: d.state.Turn, TS: ts, Kind: model.KindToolCall, Role: "assistant",
				Body: adapter.SanitizeBlobs(name + " " + formatted), ToolName: name, ToolCallID: callID,
				ToolHeadline: extract.Headline(name, input), ToolInput: formatted, Searchable: true,
				NativeUUID: nextUUID(), ParentUUID: parentUUID, SrcOffset: offset, SrcLen: srcLen,
			})
			out.Files = append(out.Files, extract.ToolFiles(name, input, d.state.LastCwd, 0)...)
		}
		return true
	})
}

func flattenGJSON(r gjson.Result) string {
	if !r.Exists() {
		return ""
	}
	if r.Type == gjson.String {
		return r.String()
	}
	if r.IsArray() {
		var parts []string
		r.ForEach(func(_, item gjson.Result) bool {
			if item.Type == gjson.String {
				parts = append(parts, item.String())
			} else if item.Get("type").String() == "image" {
				parts = append(parts, "[image]")
			} else if t := item.Get("text").String(); t != "" {
				parts = append(parts, t)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	return r.Raw
}
