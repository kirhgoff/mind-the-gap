package model

import "time"

const (
	KindUser       = "user"
	KindAssistant  = "assistant"
	KindThinking   = "thinking"
	KindToolCall   = "tool_call"
	KindToolResult = "tool_result"
	KindSummary    = "summary"
	KindSystem     = "system"
	KindMeta       = "meta"

	TimeExact   = "exact"
	TimeDerived = "derived"
	TimeFile    = "file"
)

type SessionPatch struct {
	ParentID    string
	SpawnCallID string
	AgentType   string
	AgentLabel  string
	Depth       int
	HasDepth    bool
	Cwd         string
	GitBranch   string
	RepoURL     string
	Model       string
	Title       string
	TitleFall   string
	StartedAt   time.Time
	EndedAt     time.Time
	TimeQuality string
}

type Event struct {
	Seq          int64
	Turn         int64
	TS           time.Time
	Kind         string
	Subkind      string
	Role         string
	Body         string
	FullBody     string
	Truncated    bool
	ToolName     string
	ToolCallID   string
	ToolHeadline string
	ToolInput    string
	IsError      bool
	Searchable   bool
	NativeUUID   string
	ParentUUID   string
	SrcOffset    int64
	SrcLen       int64
}

type FileTouch struct {
	Seq     int64
	Op      string
	AbsPath string
}

type Entity struct {
	Seq    int64
	HasSeq bool
	Kind   string
	Value  string
	Source string
}

type SpawnHint struct {
	CallID        string
	ChildNativeID string
	PromptPrefix  string
	AgentType     string
	AgentLabel    string
	Model         string
}

type DecodeOutput struct {
	Patch       *SessionPatch
	Events      []Event
	Files       []FileTouch
	Entities    []Entity
	Spawns      []SpawnHint
	DropRawLine bool
}
