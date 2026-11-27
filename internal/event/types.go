// Package event defines the canonical NDJSON event envelope, payload schemas,
// and append-only session log persistence for lostra.
package event

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SchemaVersion is the current wire and storage version for event envelopes.
const SchemaVersion = 1

// Type identifies the kind of event carried in an Envelope.
type Type string

// Canonical event types defined in EVENTS.md.
const (
	TypeSessionStarted     Type = "session_started"
	TypeSessionTitled      Type = "session_titled"
	TypeSessionForked      Type = "session_forked"
	TypeSessionEnded       Type = "session_ended"
	TypeUserMsg            Type = "user_msg"
	TypePromptQueued       Type = "prompt_queued"
	TypePromptSteered      Type = "prompt_steered"
	TypeThoughtDelta       Type = "thought_delta"
	TypeThoughtDone        Type = "thought_done"
	TypeTextDelta          Type = "text_delta"
	TypeTurnDone           Type = "turn_done"
	TypeTelemetry          Type = "telemetry"
	TypeToolCall           Type = "tool_call"
	TypePermissionRequest  Type = "permission_request"
	TypePermissionDecision Type = "permission_decision"
	TypeToolOutputDelta    Type = "tool_output_delta"
	TypeToolResult         Type = "tool_result"
	TypeFileDiff           Type = "file_diff"
	TypeDiffDecision       Type = "diff_decision"
	TypeCheckpoint         Type = "checkpoint"
	TypeCheckpointRestored Type = "checkpoint_restored"
	TypeRoleSwitch         Type = "role_switch"
	TypeModelSwitch        Type = "model_switch"
	TypeContextPillUpdated Type = "context_pill_updated"
	TypeCompaction         Type = "compaction"
	TypeSubagentStarted    Type = "subagent_started"
	TypeSubagentProgress   Type = "subagent_progress"
	TypeSubagentDone       Type = "subagent_done"
	TypeLSPDiagnostics     Type = "lsp_diagnostics"
	TypeEngineStatus       Type = "engine_status"
	TypeError              Type = "error"
)

// Envelope is the single-line NDJSON record emitted across the bus and stored
// in session logs.
type Envelope struct {
	Version   int             `json:"v"`
	Seq       uint64          `json:"seq"`
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	TurnID    string          `json:"turn_id,omitempty"`
	ParentID  string          `json:"parent_id,omitempty"`
	TS        time.Time       `json:"ts"`
	Type      Type            `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// NewID generates a sortable, collision-resistant identifier with the given prefix.
func NewID(prefix string) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	ts := time.Now().UTC().UnixMicro()
	if prefix == "" {
		return fmt.Sprintf("%d_%s", ts, hex.EncodeToString(rnd[:]))
	}
	return fmt.Sprintf("%s_%d_%s", prefix, ts, hex.EncodeToString(rnd[:]))
}

// NewEnvelope constructs a validated Envelope with marshaled JSON payload.
// Seq is left at 0 to be assigned atomically by Store.Append or Bus.Publish.
func NewEnvelope(sessionID, turnID string, typ Type, payload any) (Envelope, error) {
	if strings.TrimSpace(sessionID) == "" {
		return Envelope{}, errors.New("event: session_id is required")
	}
	if strings.TrimSpace(string(typ)) == "" {
		return Envelope{}, errors.New("event: type is required")
	}

	var raw json.RawMessage
	switch p := payload.(type) {
	case nil:
		raw = json.RawMessage(`{}`)
	case json.RawMessage:
		if len(p) == 0 {
			raw = json.RawMessage(`{}`)
		} else {
			raw = p
		}
	default:
		b, err := json.Marshal(p)
		if err != nil {
			return Envelope{}, fmt.Errorf("event: marshal %s payload: %w", typ, err)
		}
		raw = b
	}

	return Envelope{
		Version:   SchemaVersion,
		ID:        NewID("evt"),
		SessionID: sessionID,
		TurnID:    turnID,
		TS:        time.Now().UTC(),
		Type:      typ,
		Payload:   raw,
	}, nil
}

// DecodePayload unmarshals an Envelope's raw JSON payload into T.
func DecodePayload[T any](env Envelope) (T, error) {
	var out T
	if len(env.Payload) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(env.Payload, &out); err != nil {
		return out, fmt.Errorf("event: decode %s payload: %w", env.Type, err)
	}
	return out, nil
}

// Validate checks structural invariants on an Envelope before storage or dispatch.
func (e Envelope) Validate() error {
	if e.Version != SchemaVersion {
		return fmt.Errorf("event: unsupported schema version %d", e.Version)
	}
	if strings.TrimSpace(e.ID) == "" {
		return errors.New("event: id is required")
	}
	if strings.TrimSpace(e.SessionID) == "" {
		return errors.New("event: session_id is required")
	}
	if strings.TrimSpace(string(e.Type)) == "" {
		return errors.New("event: type is required")
	}
	if e.TS.IsZero() {
		return errors.New("event: ts is required")
	}
	if len(e.Payload) == 0 || !json.Valid(e.Payload) {
		return errors.New("event: payload must be valid JSON")
	}
	return nil
}

// SessionStartedPayload is emitted when a new or resumed session begins.
type SessionStartedPayload struct {
	CWD      string `json:"cwd"`
	Role     string `json:"role"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	Headless bool   `json:"headless"`
	Resumed  bool   `json:"resumed"`
}

// SessionTitledPayload records an automatically generated, refined, or
// user-specified session title.
type SessionTitledPayload struct {
	Title  string `json:"title"`
	Source string `json:"source"` // "auto", "refined", "user"
}

// SessionForkedPayload records branching from a prior session and sequence.
type SessionForkedPayload struct {
	ParentSessionID string `json:"parent_session_id"`
	ForkedAtSeq     uint64 `json:"forked_at_seq"`
	CheckpointID    string `json:"checkpoint_id,omitempty"`
}

// SessionEndedPayload marks clean or interrupted termination of a session.
type SessionEndedPayload struct {
	Reason     string `json:"reason"`
	TotalTurns int    `json:"total_turns"`
}

// UserMsgPayload represents a submitted user prompt.
type UserMsgPayload struct {
	Text        string   `json:"text"`
	Role        string   `json:"role"`
	PinnedFiles []string `json:"pinned_files,omitempty"`
}

// PromptQueuedPayload records a prompt queued while streaming.
type PromptQueuedPayload struct {
	QueueID string `json:"queue_id"`
	Text    string `json:"text"`
	Steered bool   `json:"steered"`
}

// PromptSteeredPayload records an immediate steering interrupt while streaming.
type PromptSteeredPayload struct {
	QueueID           string `json:"queue_id"`
	Text              string `json:"text"`
	InterruptedTurnID string `json:"interrupted_turn_id"`
}

// ThoughtDeltaPayload carries an incremental reasoning token chunk.
type ThoughtDeltaPayload struct {
	BlockID string `json:"block_id"`
	Delta   string `json:"delta"`
}

// ThoughtDonePayload finalizes a thinking card with duration and token stats.
type ThoughtDonePayload struct {
	BlockID    string `json:"block_id"`
	DurationMs int64  `json:"duration_ms"`
	TokenCount int    `json:"token_count"`
}

// TextDeltaPayload carries an incremental assistant markdown token chunk.
type TextDeltaPayload struct {
	BlockID string `json:"block_id"`
	Delta   string `json:"delta"`
}

// TurnDonePayload signals completion of an assistant/tool turn.
type TurnDonePayload struct {
	FinishReason string `json:"finish_reason"`
	DurationMs   int64  `json:"duration_ms"`
}

// TelemetryPayload carries live local inference throughput and engine metrics.
type TelemetryPayload struct {
	TTFTMs             int64   `json:"ttft_ms"`
	TokensPerSec       float64 `json:"tokens_per_sec"`
	PromptTokensPerSec float64 `json:"prompt_tokens_per_sec,omitempty"`
	PromptTokens       int     `json:"prompt_tokens"`
	CompletionTokens   int     `json:"completion_tokens"`
	CachedTokens       int     `json:"cached_tokens"`
	DraftOffered       int     `json:"draft_offered,omitempty"`
	DraftAccepted      int     `json:"draft_accepted,omitempty"`
	PrefillProcessed   int     `json:"prefill_processed,omitempty"`
	PrefillTotal       int     `json:"prefill_total,omitempty"`
	VRAMFreeMiB        int     `json:"vram_free_mib,omitempty"`
	ContextWindow      int     `json:"context_window"`
	ContextPercent     float64 `json:"context_percent"`
	Provider           string  `json:"provider"`
	Model              string  `json:"model"`
}

// EngineStatusPayload reports local inference engine lifecycle, VRAM/RAM
// handshake state, and headroom alerts.
type EngineStatusPayload struct {
	State          string   `json:"state"` // online | loading | busy | offline | warning
	Endpoint       string   `json:"endpoint,omitempty"`
	Model          string   `json:"model,omitempty"`
	MaxContext     int      `json:"max_context,omitempty"`
	VRAMFreeMiB    int      `json:"vram_free_mib,omitempty"`
	VRAMTotalMiB   int      `json:"vram_total_mib,omitempty"`
	VRAMReserveMiB int      `json:"vram_reserve_mib,omitempty"`
	RAMAvailMiB    int      `json:"ram_avail_mib,omitempty"`
	Adjustments    []string `json:"adjustments,omitempty"`
	Message        string   `json:"message,omitempty"`
}

// ToolCallPayload represents an invoked tool call.
type ToolCallPayload struct {
	CallID   string         `json:"call_id"`
	Name     string         `json:"name"`
	Args     map[string]any `json:"args,omitempty"`
	ReadOnly bool           `json:"read_only"`
}

// PermissionRequestPayload requests user approval for a gated tool call.
type PermissionRequestPayload struct {
	RequestID string `json:"request_id"`
	CallID    string `json:"call_id"`
	Tool      string `json:"tool"`
	Command   string `json:"command"`
	Reason    string `json:"reason,omitempty"`
}

// PermissionDecisionPayload records a user permission response.
type PermissionDecisionPayload struct {
	RequestID   string `json:"request_id"`
	CallID      string `json:"call_id"`
	Decision    string `json:"decision"` // allow_once | allow_always | deny
	RulePattern string `json:"rule_pattern,omitempty"`
}

// ToolOutputDeltaPayload carries incremental stdout/stderr from a running tool.
type ToolOutputDeltaPayload struct {
	CallID string `json:"call_id"`
	Stream string `json:"stream"` // stdout | stderr
	Delta  string `json:"delta"`
}

// ToolResultPayload carries the completed outcome of a tool call.
type ToolResultPayload struct {
	CallID     string `json:"call_id"`
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	Summary    string `json:"summary"`
	Output     string `json:"output"`
	DurationMs int64  `json:"duration_ms"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// FileDiffPayload describes a staged or applied file diff for review.
type FileDiffPayload struct {
	DiffID    string `json:"diff_id"`
	Path      string `json:"path"`
	Unified   string `json:"unified"`
	Hunks     int    `json:"hunks"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status"` // pending | accepted | rejected | partial
}

// DiffDecisionPayload records inline hunk or file approval.
type DiffDecisionPayload struct {
	DiffID        string `json:"diff_id"`
	Path          string `json:"path"`
	Decision      string `json:"decision"` // accepted | rejected | partial
	AcceptedHunks []int  `json:"accepted_hunks,omitempty"`
	RejectedHunks []int  `json:"rejected_hunks,omitempty"`
}

// CheckpointPayload records a shadow workspace snapshot before mutating tools.
type CheckpointPayload struct {
	CheckpointID       string   `json:"checkpoint_id"`
	ParentCheckpointID string   `json:"parent_checkpoint_id,omitempty"`
	EventSeq           uint64   `json:"event_seq"`
	BatchLabel         string   `json:"batch_label"`
	Files              []string `json:"files"`
}

// CheckpointRestoredPayload records an /undo restore operation.
type CheckpointRestoredPayload struct {
	CheckpointID  string   `json:"checkpoint_id"`
	RestoredFiles []string `json:"restored_files,omitempty"`
	RemovedFiles  []string `json:"removed_files,omitempty"`
}

// RoleSwitchPayload records toggling active role (e.g. Plan <-> Build).
type RoleSwitchPayload struct {
	FromRole string `json:"from_role"`
	ToRole   string `json:"to_role"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	ReadOnly bool   `json:"read_only"`
}

// ModelSwitchPayload records hot-swapping provider, model, or effort mid-session.
type ModelSwitchPayload struct {
	Role         string `json:"role"`
	FromProvider string `json:"from_provider"`
	FromModel    string `json:"from_model"`
	FromEffort   string `json:"from_effort"`
	ToProvider   string `json:"to_provider"`
	ToModel      string `json:"to_model"`
	ToEffort     string `json:"to_effort"`
}

// ContextPill represents an active rule, pinned file, or handoff item in the pill bar.
type ContextPill struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // rule | file | handoff
	Label  string `json:"label"`
	Path   string `json:"path,omitempty"`
	Tokens int    `json:"tokens"`
	Pinned bool   `json:"pinned"`
}

// ContextPillUpdatedPayload updates or removes a pill in the context bar.
type ContextPillUpdatedPayload struct {
	Action string      `json:"action"` // upsert | remove | refresh
	Pill   ContextPill `json:"pill"`
}

// CompactionPayload records a surgical /compact context handoff checkpoint.
type CompactionPayload struct {
	CompactionID     string `json:"compaction_id"`
	Summary          string `json:"summary"`
	DroppedBeforeSeq uint64 `json:"dropped_before_seq"`
	KeptTurns        int    `json:"kept_turns"`
	TokensBefore     int    `json:"tokens_before"`
	TokensAfter      int    `json:"tokens_after"`
}

// SubagentStartedPayload marks launch of a background Explore task.
type SubagentStartedPayload struct {
	AgentID string `json:"agent_id"`
	Role    string `json:"role"`
	Task    string `json:"task"`
}

// SubagentProgressPayload updates a docked sub-agent task strip.
type SubagentProgressPayload struct {
	AgentID        string `json:"agent_id"`
	Status         string `json:"status"`
	Detail         string `json:"detail"`
	CompletedSteps int    `json:"completed_steps"`
	TotalSteps     int    `json:"total_steps"`
}

// SubagentDonePayload finalizes a background sub-agent task.
type SubagentDonePayload struct {
	AgentID    string `json:"agent_id"`
	OK         bool   `json:"ok"`
	Summary    string `json:"summary"`
	DurationMs int64  `json:"duration_ms"`
}

// DiagnosticItem represents a single LSP error or warning after an edit.
type DiagnosticItem struct {
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// LSPDiagnosticsPayload delivers post-edit language server diagnostics.
type LSPDiagnosticsPayload struct {
	Path        string           `json:"path"`
	Server      string           `json:"server"`
	Errors      int              `json:"errors"`
	Warnings    int              `json:"warnings"`
	Diagnostics []DiagnosticItem `json:"diagnostics,omitempty"`
}

// ErrorPayload reports a recoverable or fatal runtime error.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fatal   bool   `json:"fatal"`
}
