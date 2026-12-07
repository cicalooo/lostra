// Package event defines lostra's event contract and the append-only NDJSON store.
//
// Persisted events are the single source of truth for a session: the LLM
// history, the transcript, resume, fork and replay are all projections of
// them. Ephemeral events (streaming deltas, progress, telemetry, approval
// prompts) are only delivered on the bus and never written.
package event

import (
	"encoding/json"
	"time"

	"lostra/internal/basalt"
)

// Version of the envelope format.
const Version = 2

// Type names an event.
type Type string

// Persisted event types.
const (
	SessionStarted   Type = "session_started"
	UserMessage      Type = "user_message"
	AssistantMessage Type = "assistant_message"
	ToolResult       Type = "tool_result"
	TurnStarted      Type = "turn_started"
	TurnDone         Type = "turn_done"
	Compacted        Type = "compacted"
	Pruned           Type = "pruned"
	Checkpointed     Type = "checkpointed"
	Undone           Type = "undone"
	SettingChanged   Type = "setting_changed"
	TitleSet         Type = "title_set"
	PillsChanged     Type = "pills_changed"
	Notice           Type = "notice"
)

// Ephemeral event types (never persisted).
const (
	Delta           Type = "delta"
	ToolStarted     Type = "tool_started"
	ToolOutput      Type = "tool_output"
	PromptProgress  Type = "prompt_progress"
	EngineStatus    Type = "engine_status"
	Telemetry       Type = "telemetry"
	ApprovalRequest Type = "approval_request"
	ApprovalCleared Type = "approval_cleared"
	QueueChanged    Type = "queue_changed"
	SessionSwitched Type = "session_switched"
)

var persisted = map[Type]bool{
	SessionStarted: true, UserMessage: true, AssistantMessage: true, ToolResult: true,
	TurnStarted: true, TurnDone: true, Compacted: true, Pruned: true, Checkpointed: true, Undone: true,
	SettingChanged: true, TitleSet: true, PillsChanged: true, Notice: true,
}

// Persisted reports whether events of type t are written to the store.
func (t Type) Persisted() bool { return persisted[t] }

// Envelope wraps every event.
type Envelope struct {
	V       int             `json:"v"`
	Seq     int64           `json:"seq"` // 0 for ephemeral events
	Session string          `json:"session"`
	Turn    string          `json:"turn,omitempty"`
	TS      time.Time       `json:"ts"`
	Type    Type            `json:"type"`
	Payload json.RawMessage `json:"payload"`

	// decoded holds the typed payload for in-process subscribers (not serialized).
	decoded any
}

// New builds an envelope around a typed payload.
func New(session, turn string, t Type, payload any) Envelope {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{}`)
	}
	return Envelope{V: Version, Session: session, Turn: turn, TS: time.Now().UTC(), Type: t, Payload: b, decoded: payload}
}

// Decode unmarshals the payload into v.
func (e Envelope) Decode(v any) error { return json.Unmarshal(e.Payload, v) }

// Typed returns the in-process payload value when available, else decodes into a fresh value of the right type.
func (e Envelope) Typed() any {
	if e.decoded != nil {
		return e.decoded
	}
	var v any
	switch e.Type {
	case SessionStarted:
		v = &SessionStartedP{}
	case UserMessage:
		v = &UserMessageP{}
	case AssistantMessage:
		v = &AssistantMessageP{}
	case ToolResult:
		v = &ToolResultP{}
	case TurnStarted:
		v = &TurnStartedP{}
	case TurnDone:
		v = &TurnDoneP{}
	case Compacted:
		v = &CompactedP{}
	case Pruned:
		v = &PrunedP{}
	case Checkpointed:
		v = &CheckpointedP{}
	case Undone:
		v = &UndoneP{}
	case SettingChanged:
		v = &SettingChangedP{}
	case TitleSet:
		v = &TitleSetP{}
	case PillsChanged:
		v = &PillsChangedP{}
	case Notice:
		v = &NoticeP{}
	default:
		var m map[string]any
		_ = json.Unmarshal(e.Payload, &m)
		return m
	}
	if json.Unmarshal(e.Payload, v) != nil {
		return nil
	}
	return deref(v)
}

func deref(v any) any {
	switch p := v.(type) {
	case *SessionStartedP:
		return *p
	case *UserMessageP:
		return *p
	case *AssistantMessageP:
		return *p
	case *ToolResultP:
		return *p
	case *TurnStartedP:
		return *p
	case *TurnDoneP:
		return *p
	case *CompactedP:
		return *p
	case *PrunedP:
		return *p
	case *CheckpointedP:
		return *p
	case *UndoneP:
		return *p
	case *SettingChangedP:
		return *p
	case *TitleSetP:
		return *p
	case *PillsChangedP:
		return *p
	case *NoticeP:
		return *p
	}
	return v
}

// SessionStartedP opens a session log.
type SessionStartedP struct {
	Workspace  string `json:"workspace"`
	Engine     string `json:"engine"`
	Model      string `json:"model"`
	Role       string `json:"role"`
	Effort     string `json:"effort"`
	ParentID   string `json:"parent_id,omitempty"`
	ForkSeq    int64  `json:"fork_seq,omitempty"`
	Encrypted  bool   `json:"encrypted,omitempty"`
	LostraVers string `json:"lostra_version"`
}

// Attachment is media attached to a user message, stored in the session's media dir.
type Attachment struct {
	Kind      string  `json:"kind"` // image | video
	Name      string  `json:"name"`
	MIME      string  `json:"mime"`
	File      string  `json:"file"` // relative to the session media dir
	FPS       float64 `json:"fps,omitempty"`
	MaxFrames int     `json:"max_frames,omitempty"`
}

// UserMessageP is a prompt from the user (or a skill/command expansion).
type UserMessageP struct {
	Text        string       `json:"text"`
	Display     string       `json:"display,omitempty"` // what the user typed, when Text is an expansion
	Attachments []Attachment `json:"attachments,omitempty"`
}

// AssistantMessageP is one completed model step.
type AssistantMessageP struct {
	Text      string            `json:"text"`
	Reasoning string            `json:"reasoning,omitempty"`
	ToolCalls []basalt.ToolCall `json:"tool_calls,omitempty"`
	Finish    string            `json:"finish"`
	Usage     basalt.Usage      `json:"usage"`
	Timings   *basalt.Timings   `json:"timings,omitempty"`
	TTFTMS    int64             `json:"ttft_ms"`
	Partial   bool              `json:"partial,omitempty"` // cut short by cancel or error
}

// ToolResultP is the outcome of one tool call.
type ToolResultP struct {
	CallID  string         `json:"call_id"`
	Name    string         `json:"name"`
	Args    string         `json:"args,omitempty"`
	Output  string         `json:"output"`
	IsError bool           `json:"is_error,omitempty"`
	Diff    string         `json:"diff,omitempty"`
	Paths   []string       `json:"paths,omitempty"`
	Media   []Attachment   `json:"media,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
	MS      int64          `json:"ms"`
}

// TurnStartedP marks a turn beginning.
type TurnStartedP struct {
	Role   string `json:"role"`
	Effort string `json:"effort"`
}

// TurnDoneP closes a turn.
type TurnDoneP struct {
	Status string `json:"status"` // ok | cancelled | error | limit
	Error  string `json:"error,omitempty"`
	Steps  int    `json:"steps"`
}

// CompactedP replaces history up to ThroughSeq with Summary.
type CompactedP struct {
	Summary      string `json:"summary"`
	ThroughSeq   int64  `json:"through_seq"`
	Method       string `json:"method"` // llm | handoff
	TokensBefore int    `json:"tokens_before"`
	TokensAfter  int    `json:"tokens_after"`
}

// PrunedP shrinks history up to ThroughSeq in place: tool outputs over a
// size are replaced by a short stub, as are big file contents in tool call
// arguments, and reasoning is dropped. Every message stays, so the task and
// the steps taken remain visible verbatim; only bulk the model can fetch
// again goes.
type PrunedP struct {
	ThroughSeq   int64 `json:"through_seq"`
	Outputs      int   `json:"outputs"` // tool outputs and arguments stubbed
	TokensBefore int   `json:"tokens_before"`
	TokensAfter  int   `json:"tokens_after"`
}

// CheckpointedP records a workspace snapshot taken before mutating tools ran.
type CheckpointedP struct {
	Ref    string `json:"ref"`    // shadow git commit
	AtSeq  int64  `json:"at_seq"` // last event seq before the mutation
	Reason string `json:"reason"`
}

// UndoneP rewinds the conversation to ToSeq and the workspace to Ref.
type UndoneP struct {
	ToSeq    int64    `json:"to_seq"`
	Ref      string   `json:"ref,omitempty"`
	Prompt   string   `json:"prompt,omitempty"` // the undone turn's prompt, offered back for editing
	Restored []string `json:"restored,omitempty"`
}

// SettingChangedP records a mid-session setting change (role, effort, model).
type SettingChangedP struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// TitleSetP names the session.
type TitleSetP struct {
	Title string `json:"title"`
}

// Pill is a file pinned into context.
type Pill struct {
	Path string `json:"path"`
}

// PillsChangedP records the full set of pinned files.
type PillsChangedP struct {
	Pills []Pill `json:"pills"`
}

// NoticeP is an informational line in the transcript.
type NoticeP struct {
	Level string `json:"level"` // info | warn | error
	Text  string `json:"text"`
}

// --- ephemeral payloads ---

// DeltaP is a streaming text fragment.
type DeltaP struct {
	Kind string `json:"kind"` // reasoning | content
	Text string `json:"text"`
}

// ToolStartedP announces a tool call that is running.
type ToolStartedP struct {
	CallID string `json:"call_id"`
	Name   string `json:"name"`
	Args   string `json:"args"`
}

// ToolOutputP streams partial tool output (bash).
type ToolOutputP struct {
	CallID string `json:"call_id"`
	Text   string `json:"text"`
}

// PromptProgressP reports prefill progress.
type PromptProgressP struct {
	Total, Cache, Processed int
}

// EngineStatusP mirrors engine.Status.
type EngineStatusP struct {
	Phase   string  `json:"phase"`
	Message string  `json:"message"`
	Percent float64 `json:"percent"`
	Owned   bool    `json:"owned"`
}

// TelemetryP carries a Basalt metrics snapshot.
type TelemetryP struct {
	Snapshot basalt.Snapshot `json:"snapshot"`
}

// ApprovalRequestP asks the user to approve a tool call.
type ApprovalRequestP struct {
	ID      string   `json:"id"`
	Tool    string   `json:"tool"`
	Target  string   `json:"target"`  // path or command
	Summary string   `json:"summary"` // one line
	Diff    string   `json:"diff,omitempty"`
	Hunks   []string `json:"hunks,omitempty"` // per-hunk unified text for partial approval
	Pattern string   `json:"pattern"`         // suggested "always allow" rule
}

// ApprovalClearedP tells the UI an approval was answered or withdrawn.
type ApprovalClearedP struct {
	ID string `json:"id"`
}

// QueueChangedP reports queued prompts.
type QueueChangedP struct {
	Queued []string `json:"queued"`
	Busy   bool     `json:"busy"`
}

// SessionSwitchedP tells the UI to reload the transcript from a different session.
type SessionSwitchedP struct {
	ID string `json:"id"`
}
