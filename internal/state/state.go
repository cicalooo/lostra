// Package state implements the deterministic SessionState projection derived
// solely from event.Envelope records so live streaming and --replay produce
// identical state.
package state

import (
	"fmt"
	"strings"

	"lostra/internal/event"
)

// ItemKind identifies a rendered entry in the session transcript timeline.
type ItemKind string

const (
	ItemUser      ItemKind = "user"
	ItemThought   ItemKind = "thought"
	ItemAssistant ItemKind = "assistant"
	ItemTool      ItemKind = "tool"
	ItemDiff      ItemKind = "diff"
	ItemSystem    ItemKind = "system"
)

// TranscriptItem represents a single card or block in the session timeline.
type TranscriptItem struct {
	ID         string   `json:"id"`
	Kind       ItemKind `json:"kind"`
	TurnID     string   `json:"turn_id,omitempty"`
	Role       string   `json:"role,omitempty"`
	Title      string   `json:"title,omitempty"`
	Text       string   `json:"text"`
	Collapsed  bool     `json:"collapsed"`
	Done       bool     `json:"done"`
	OK         bool     `json:"ok"`
	DurationMs int64    `json:"duration_ms,omitempty"`
	TokenCount int      `json:"token_count,omitempty"`
	DiffStatus string   `json:"diff_status,omitempty"`
	Additions  int      `json:"additions,omitempty"`
	Deletions  int      `json:"deletions,omitempty"`
}

// CheckpointRef records a checkpoint summary inside SessionState.
type CheckpointRef struct {
	CheckpointID       string   `json:"checkpoint_id"`
	ParentCheckpointID string   `json:"parent_checkpoint_id,omitempty"`
	EventSeq           uint64   `json:"event_seq"`
	BatchLabel         string   `json:"batch_label"`
	Files              []string `json:"files"`
	Restored           bool     `json:"restored"`
}

// SubagentStatus tracks a background Explore sub-agent strip.
type SubagentStatus struct {
	AgentID        string `json:"agent_id"`
	Role           string `json:"role"`
	Task           string `json:"task"`
	Status         string `json:"status"`
	Detail         string `json:"detail"`
	CompletedSteps int    `json:"completed_steps"`
	TotalSteps     int    `json:"total_steps"`
	Done           bool   `json:"done"`
	OK             bool   `json:"ok"`
	Summary        string `json:"summary,omitempty"`
	DurationMs     int64  `json:"duration_ms,omitempty"`
}

// TelemetrySnapshot holds the latest local inference performance metrics.
type TelemetrySnapshot struct {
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
}

// SessionState is the deterministic, UI-agnostic state projection of a session.
type SessionState struct {
	SessionID       string                      `json:"session_id"`
	Title           string                      `json:"title,omitempty"`
	TitleSource     string                      `json:"title_source,omitempty"`
	ParentSessionID string                      `json:"parent_session_id,omitempty"`
	CWD             string                      `json:"cwd,omitempty"`
	LastSeq         uint64                      `json:"last_seq"`
	ActiveRole      string                      `json:"active_role"`
	ActiveProvider  string                      `json:"active_provider"`
	ActiveModel     string                      `json:"active_model"`
	ActiveEffort    string                      `json:"active_effort"`
	ReadOnly        bool                        `json:"read_only"`
	Streaming       bool                        `json:"streaming"`
	ActiveTurnID    string                      `json:"active_turn_id,omitempty"`
	QueuedPrompts   []string                    `json:"queued_prompts,omitempty"`
	TurnCount       int                         `json:"turn_count"`
	Items           []TranscriptItem            `json:"items"`
	Checkpoints     []CheckpointRef             `json:"checkpoints"`
	ContextPills    []event.ContextPill         `json:"context_pills"`
	SubAgents       map[string]*SubagentStatus  `json:"sub_agents"`
	Telemetry         TelemetrySnapshot              `json:"telemetry"`
	Engine            event.EngineStatusPayload      `json:"engine"`
	CompactionCount   int                            `json:"compaction_count"`
	LastCompaction    string                         `json:"last_compaction,omitempty"`
	PendingPermission *event.PermissionRequestPayload `json:"pending_permission,omitempty"`
	PendingDiff       *event.FileDiffPayload         `json:"pending_diff,omitempty"`
	Ended             bool                           `json:"ended"`
	EndReason       string                      `json:"end_reason,omitempty"`
	Errors          []event.ErrorPayload        `json:"errors,omitempty"`
}

// NewSessionState returns an initialized SessionState ready to apply events.
func NewSessionState() *SessionState {
	return &SessionState{
		SubAgents: make(map[string]*SubagentStatus),
	}
}

// Apply transitions SessionState deterministically for one committed Envelope.
func (s *SessionState) Apply(env event.Envelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	if s.SessionID == "" {
		s.SessionID = env.SessionID
	}
	if env.Seq > 0 {
		if env.Seq <= s.LastSeq {
			return fmt.Errorf("state: non-monotonic seq %d <= %d", env.Seq, s.LastSeq)
		}
		s.LastSeq = env.Seq
	}

	switch env.Type {
	case event.TypeSessionStarted:
		p, err := event.DecodePayload[event.SessionStartedPayload](env)
		if err != nil {
			return err
		}
		s.CWD = p.CWD
		s.ActiveRole = p.Role
		s.ActiveProvider = p.Provider
		s.ActiveModel = p.Model
		s.ActiveEffort = p.Effort
		s.ReadOnly = p.Role == "plan" || p.Role == "explore"

	case event.TypeSessionTitled:
		p, err := event.DecodePayload[event.SessionTitledPayload](env)
		if err != nil {
			return err
		}
		if title := strings.TrimSpace(p.Title); title != "" {
			s.Title = title
			if p.Source != "" {
				s.TitleSource = p.Source
			}
		}

	case event.TypeSessionForked:
		p, err := event.DecodePayload[event.SessionForkedPayload](env)
		if err != nil {
			return err
		}
		s.ParentSessionID = p.ParentSessionID

	case event.TypeSessionEnded:
		p, err := event.DecodePayload[event.SessionEndedPayload](env)
		if err != nil {
			return err
		}
		s.Ended = true
		s.EndReason = p.Reason

	case event.TypeUserMsg:
		p, err := event.DecodePayload[event.UserMsgPayload](env)
		if err != nil {
			return err
		}
		s.TurnCount++
		s.Streaming = true
		s.ActiveTurnID = env.TurnID
		if len(s.QueuedPrompts) > 0 && s.QueuedPrompts[0] == p.Text {
			s.QueuedPrompts = append([]string(nil), s.QueuedPrompts[1:]...)
		}
		s.Items = append(s.Items, TranscriptItem{
			ID:     env.ID,
			Kind:   ItemUser,
			TurnID: env.TurnID,
			Role:   p.Role,
			Title:  "User",
			Text:   p.Text,
			Done:   true,
			OK:     true,
		})

	case event.TypePromptQueued:
		p, err := event.DecodePayload[event.PromptQueuedPayload](env)
		if err != nil {
			return err
		}
		s.QueuedPrompts = append(s.QueuedPrompts, p.Text)

	case event.TypePromptSteered:
		p, err := event.DecodePayload[event.PromptSteeredPayload](env)
		if err != nil {
			return err
		}
		s.QueuedPrompts = append([]string{p.Text}, s.QueuedPrompts...)

	case event.TypeThoughtDelta:
		p, err := event.DecodePayload[event.ThoughtDeltaPayload](env)
		if err != nil {
			return err
		}
		idx := s.findOrAppendItem(p.BlockID, ItemThought, env.TurnID, "Thinking")
		s.Items[idx].Text += p.Delta

	case event.TypeThoughtDone:
		p, err := event.DecodePayload[event.ThoughtDonePayload](env)
		if err != nil {
			return err
		}
		idx := s.findOrAppendItem(p.BlockID, ItemThought, env.TurnID, "Thinking")
		s.Items[idx].Done = true
		s.Items[idx].OK = true
		s.Items[idx].Collapsed = true
		s.Items[idx].DurationMs = p.DurationMs
		s.Items[idx].TokenCount = p.TokenCount

	case event.TypeTextDelta:
		p, err := event.DecodePayload[event.TextDeltaPayload](env)
		if err != nil {
			return err
		}
		idx := s.findOrAppendItem(p.BlockID, ItemAssistant, env.TurnID, "Assistant")
		s.Items[idx].Text += p.Delta

	case event.TypeTurnDone:
		p, err := event.DecodePayload[event.TurnDonePayload](env)
		if err != nil {
			return err
		}
		if p.FinishReason != "tool_calls" {
			s.Streaming = false
			s.ActiveTurnID = ""
		}
		for i := range s.Items {
			if s.Items[i].TurnID != env.TurnID {
				continue
			}
			if s.Items[i].Kind == ItemAssistant {
				s.Items[i].Done = true
				s.Items[i].OK = true
			} else if p.FinishReason == "cancelled" && !s.Items[i].Done && (s.Items[i].Kind == ItemThought || s.Items[i].Kind == ItemTool || s.Items[i].Kind == ItemDiff) {
				s.Items[i].Done = true
				if s.Items[i].Kind == ItemDiff && s.Items[i].DiffStatus == "pending" {
					s.Items[i].DiffStatus = "cancelled"
				}
			}
		}
		if p.FinishReason == "cancelled" {
			s.PendingPermission = nil
			s.PendingDiff = nil
			s.QueuedPrompts = nil
		}

	case event.TypeTelemetry:
		p, err := event.DecodePayload[event.TelemetryPayload](env)
		if err != nil {
			return err
		}
		s.Telemetry = TelemetrySnapshot{
			TTFTMs:             p.TTFTMs,
			TokensPerSec:       p.TokensPerSec,
			PromptTokensPerSec: p.PromptTokensPerSec,
			PromptTokens:       p.PromptTokens,
			CompletionTokens:   p.CompletionTokens,
			CachedTokens:       p.CachedTokens,
			DraftOffered:       p.DraftOffered,
			DraftAccepted:      p.DraftAccepted,
			PrefillProcessed:   p.PrefillProcessed,
			PrefillTotal:       p.PrefillTotal,
			VRAMFreeMiB:        p.VRAMFreeMiB,
			ContextWindow:      p.ContextWindow,
			ContextPercent:     p.ContextPercent,
		}
		if p.VRAMFreeMiB > 0 {
			s.Engine.VRAMFreeMiB = p.VRAMFreeMiB
		}
		if p.Provider != "" {
			s.ActiveProvider = p.Provider
		}
		if p.Model != "" {
			s.ActiveModel = p.Model
		}

	case event.TypeEngineStatus:
		p, err := event.DecodePayload[event.EngineStatusPayload](env)
		if err != nil {
			return err
		}
		p.Adjustments = append([]string(nil), p.Adjustments...)
		s.Engine = p

	case event.TypeToolCall:
		p, err := event.DecodePayload[event.ToolCallPayload](env)
		if err != nil {
			return err
		}
		s.Items = append(s.Items, TranscriptItem{
			ID:     p.CallID,
			Kind:   ItemTool,
			TurnID: env.TurnID,
			Title:  p.Name,
		})

	case event.TypeToolOutputDelta:
		p, err := event.DecodePayload[event.ToolOutputDeltaPayload](env)
		if err != nil {
			return err
		}
		idx := s.findOrAppendItem(p.CallID, ItemTool, env.TurnID, "tool")
		s.Items[idx].Text += p.Delta

	case event.TypePermissionRequest:
		p, err := event.DecodePayload[event.PermissionRequestPayload](env)
		if err != nil {
			return err
		}
		cp := p
		s.PendingPermission = &cp

	case event.TypePermissionDecision:
		p, err := event.DecodePayload[event.PermissionDecisionPayload](env)
		if err != nil {
			return err
		}
		if s.PendingPermission != nil && s.PendingPermission.RequestID == p.RequestID {
			s.PendingPermission = nil
		}

	case event.TypeToolResult:
		p, err := event.DecodePayload[event.ToolResultPayload](env)
		if err != nil {
			return err
		}
		idx := s.findOrAppendItem(p.CallID, ItemTool, env.TurnID, p.Name)
		if p.Summary != "" {
			s.Items[idx].Title = p.Summary
		} else if p.Name != "" {
			s.Items[idx].Title = p.Name
		}
		if p.Output != "" {
			s.Items[idx].Text = p.Output
		}
		s.Items[idx].Done = true
		s.Items[idx].OK = p.OK
		s.Items[idx].Collapsed = true
		s.Items[idx].DurationMs = p.DurationMs

	case event.TypeFileDiff:
		p, err := event.DecodePayload[event.FileDiffPayload](env)
		if err != nil {
			return err
		}
		if p.Status == "" || p.Status == "pending" {
			cp := p
			s.PendingDiff = &cp
		}
		s.Items = append(s.Items, TranscriptItem{
			ID:         p.DiffID,
			Kind:       ItemDiff,
			TurnID:     env.TurnID,
			Title:      p.Path,
			Text:       p.Unified,
			DiffStatus: p.Status,
			Additions:  p.Additions,
			Deletions:  p.Deletions,
		})

	case event.TypeDiffDecision:
		p, err := event.DecodePayload[event.DiffDecisionPayload](env)
		if err != nil {
			return err
		}
		if s.PendingDiff != nil && s.PendingDiff.DiffID == p.DiffID {
			s.PendingDiff = nil
		}
		for i := range s.Items {
			if s.Items[i].ID == p.DiffID && s.Items[i].Kind == ItemDiff {
				s.Items[i].DiffStatus = p.Decision
				s.Items[i].Done = true
				s.Items[i].OK = p.Decision != "rejected"
			}
		}

	case event.TypeCheckpoint:
		p, err := event.DecodePayload[event.CheckpointPayload](env)
		if err != nil {
			return err
		}
		files := append([]string(nil), p.Files...)
		s.Checkpoints = append(s.Checkpoints, CheckpointRef{
			CheckpointID:       p.CheckpointID,
			ParentCheckpointID: p.ParentCheckpointID,
			EventSeq:           p.EventSeq,
			BatchLabel:         p.BatchLabel,
			Files:              files,
		})

	case event.TypeCheckpointRestored:
		p, err := event.DecodePayload[event.CheckpointRestoredPayload](env)
		if err != nil {
			return err
		}
		for i := range s.Checkpoints {
			if s.Checkpoints[i].CheckpointID == p.CheckpointID {
				s.Checkpoints[i].Restored = true
			}
		}

	case event.TypeRoleSwitch:
		p, err := event.DecodePayload[event.RoleSwitchPayload](env)
		if err != nil {
			return err
		}
		s.ActiveRole = p.ToRole
		s.ActiveProvider = p.Provider
		s.ActiveModel = p.Model
		s.ActiveEffort = p.Effort
		s.ReadOnly = p.ReadOnly

	case event.TypeModelSwitch:
		p, err := event.DecodePayload[event.ModelSwitchPayload](env)
		if err != nil {
			return err
		}
		s.ActiveProvider = p.ToProvider
		s.ActiveModel = p.ToModel
		s.ActiveEffort = p.ToEffort

	case event.TypeContextPillUpdated:
		p, err := event.DecodePayload[event.ContextPillUpdatedPayload](env)
		if err != nil {
			return err
		}
		s.applyContextPill(p)

	case event.TypeCompaction:
		p, err := event.DecodePayload[event.CompactionPayload](env)
		if err != nil {
			return err
		}
		s.CompactionCount++
		s.LastCompaction = p.Summary
		s.Streaming = false
		s.ActiveTurnID = ""
		s.PendingPermission = nil
		s.PendingDiff = nil
		s.Items = append(s.Items, TranscriptItem{
			ID:        p.CompactionID,
			Kind:      ItemSystem,
			TurnID:    env.TurnID,
			Title:     fmt.Sprintf("Compacted context (%d -> %d tokens)", p.TokensBefore, p.TokensAfter),
			Text:      p.Summary,
			Collapsed: true,
			Done:      true,
			OK:        true,
		})

	case event.TypeSubagentStarted:
		p, err := event.DecodePayload[event.SubagentStartedPayload](env)
		if err != nil {
			return err
		}
		s.SubAgents[p.AgentID] = &SubagentStatus{
			AgentID: p.AgentID,
			Role:    p.Role,
			Task:    p.Task,
			Status:  "running",
		}

	case event.TypeSubagentProgress:
		p, err := event.DecodePayload[event.SubagentProgressPayload](env)
		if err != nil {
			return err
		}
		sa, ok := s.SubAgents[p.AgentID]
		if !ok {
			sa = &SubagentStatus{AgentID: p.AgentID}
			s.SubAgents[p.AgentID] = sa
		}
		sa.Status = p.Status
		sa.Detail = p.Detail
		sa.CompletedSteps = p.CompletedSteps
		sa.TotalSteps = p.TotalSteps

	case event.TypeSubagentDone:
		p, err := event.DecodePayload[event.SubagentDonePayload](env)
		if err != nil {
			return err
		}
		sa, ok := s.SubAgents[p.AgentID]
		if !ok {
			sa = &SubagentStatus{AgentID: p.AgentID}
			s.SubAgents[p.AgentID] = sa
		}
		sa.Done = true
		sa.OK = p.OK
		sa.Summary = p.Summary
		sa.DurationMs = p.DurationMs
		if p.OK {
			sa.Status = "done"
		} else {
			sa.Status = "failed"
		}

	case event.TypeError:
		p, err := event.DecodePayload[event.ErrorPayload](env)
		if err != nil {
			return err
		}
		s.Errors = append(s.Errors, p)
		s.Streaming = false
		s.Items = append(s.Items, TranscriptItem{
			ID:     env.ID,
			Kind:   ItemSystem,
			TurnID: env.TurnID,
			Title:  "Error (" + p.Code + ")",
			Text:   p.Message,
			Done:   true,
			OK:     false,
		})
	}

	return nil
}

func (s *SessionState) findOrAppendItem(id string, kind ItemKind, turnID, title string) int {
	for i := len(s.Items) - 1; i >= 0; i-- {
		if s.Items[i].ID == id && s.Items[i].Kind == kind {
			return i
		}
	}
	s.Items = append(s.Items, TranscriptItem{
		ID:     id,
		Kind:   kind,
		TurnID: turnID,
		Title:  title,
	})
	return len(s.Items) - 1
}

func (s *SessionState) applyContextPill(p event.ContextPillUpdatedPayload) {
	switch strings.ToLower(p.Action) {
	case "remove":
		filtered := s.ContextPills[:0]
		for _, pill := range s.ContextPills {
			if pill.ID != p.Pill.ID {
				filtered = append(filtered, pill)
			}
		}
		s.ContextPills = filtered
	default:
		for i := range s.ContextPills {
			if s.ContextPills[i].ID == p.Pill.ID {
				s.ContextPills[i] = p.Pill
				return
			}
		}
		s.ContextPills = append(s.ContextPills, p.Pill)
	}
}

// Clone returns a deep copy of SessionState safe for lock-free TUI rendering.
func (s *SessionState) Clone() *SessionState {
	if s == nil {
		return NewSessionState()
	}
	cp := *s
	cp.Items = append([]TranscriptItem(nil), s.Items...)
	cp.QueuedPrompts = append([]string(nil), s.QueuedPrompts...)
	cp.Engine.Adjustments = append([]string(nil), s.Engine.Adjustments...)
	cp.ContextPills = append([]event.ContextPill(nil), s.ContextPills...)
	cp.Errors = append([]event.ErrorPayload(nil), s.Errors...)
	if s.PendingPermission != nil {
		pp := *s.PendingPermission
		cp.PendingPermission = &pp
	}
	if s.PendingDiff != nil {
		pd := *s.PendingDiff
		cp.PendingDiff = &pd
	}
	cp.Checkpoints = make([]CheckpointRef, len(s.Checkpoints))
	for i, chk := range s.Checkpoints {
		chk.Files = append([]string(nil), chk.Files...)
		cp.Checkpoints[i] = chk
	}
	cp.SubAgents = make(map[string]*SubagentStatus, len(s.SubAgents))
	for k, v := range s.SubAgents {
		if v != nil {
			vc := *v
			cp.SubAgents[k] = &vc
		}
	}
	return &cp
}
