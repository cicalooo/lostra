package state

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"lostra/internal/event"
)

func TestSessionStateDeterministicReplay(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session.ndjson")
	store, err := event.OpenStore(storePath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	fixtures := []struct {
		turnID  string
		typ     event.Type
		payload any
	}{
		{"", event.TypeSessionStarted, event.SessionStartedPayload{CWD: "/repo", Role: "plan", Provider: "local-llama", Model: "qwen", Effort: "high"}},
		{"", event.TypeContextPillUpdated, event.ContextPillUpdatedPayload{Action: "upsert", Pill: event.ContextPill{ID: "pill_1", Kind: "rule", Label: "AGENTS.md", Path: "AGENTS.md", Tokens: 300, Pinned: true}}},
		{"trn_1", event.TypeUserMsg, event.UserMsgPayload{Text: "Inspect bus", Role: "plan"}},
		{"trn_1", event.TypeThoughtDelta, event.ThoughtDeltaPayload{BlockID: "thk_1", Delta: "Reading "}},
		{"trn_1", event.TypeThoughtDelta, event.ThoughtDeltaPayload{BlockID: "thk_1", Delta: "bus.go"}},
		{"trn_1", event.TypeThoughtDone, event.ThoughtDonePayload{BlockID: "thk_1", DurationMs: 420, TokenCount: 32}},
		{"trn_1", event.TypeToolCall, event.ToolCallPayload{CallID: "call_1", Name: "read", ReadOnly: true}},
		{"trn_1", event.TypeToolResult, event.ToolResultPayload{CallID: "call_1", Name: "read", OK: true, Summary: "Read internal/bus/bus.go", Output: "1:abc| package bus", DurationMs: 3}},
		{"trn_1", event.TypeTextDelta, event.TextDeltaPayload{BlockID: "txt_1", Delta: "Looks solid."}},
		{"trn_1", event.TypeTurnDone, event.TurnDonePayload{FinishReason: "stop", DurationMs: 900}},
		{"", event.TypeRoleSwitch, event.RoleSwitchPayload{FromRole: "plan", ToRole: "build", Provider: "local-llama", Model: "qwen", Effort: "medium", ReadOnly: false}},
		{"trn_2", event.TypeCheckpoint, event.CheckpointPayload{CheckpointID: "chk_1", EventSeq: 11, BatchLabel: "edit bus.go", Files: []string{"internal/bus/bus.go"}}},
		{"trn_2", event.TypeFileDiff, event.FileDiffPayload{DiffID: "dif_1", Path: "internal/bus/bus.go", Unified: "@@ -1 +1 @@\n-a\n+b", Hunks: 1, Additions: 1, Deletions: 1, Status: "pending"}},
		{"trn_2", event.TypeDiffDecision, event.DiffDecisionPayload{DiffID: "dif_1", Path: "internal/bus/bus.go", Decision: "accepted", AcceptedHunks: []int{0}}},
		{"trn_2", event.TypeTelemetry, event.TelemetryPayload{TTFTMs: 120, TokensPerSec: 84.5, PromptTokens: 1200, CompletionTokens: 150, ContextWindow: 32768, ContextPercent: 4.1}},
		{"", event.TypeSubagentStarted, event.SubagentStartedPayload{AgentID: "sub_1", Role: "explore", Task: "scan callers"}},
		{"", event.TypeSubagentProgress, event.SubagentProgressPayload{AgentID: "sub_1", Status: "searching", Detail: "rg Publish", CompletedSteps: 1, TotalSteps: 2}},
		{"", event.TypeSubagentDone, event.SubagentDonePayload{AgentID: "sub_1", OK: true, Summary: "3 callers", DurationMs: 250}},
		{"", event.TypeCompaction, event.CompactionPayload{CompactionID: "cmp_1", Summary: "<session_handoff>summary</session_handoff>", DroppedBeforeSeq: 10, KeptTurns: 1, TokensBefore: 5000, TokensAfter: 1000}},
		{"", event.TypeSessionEnded, event.SessionEndedPayload{Reason: "user_exit", TotalTurns: 1}},
	}

	live := NewSessionState()
	for _, fx := range fixtures {
		env, err := event.NewEnvelope("ses_replay", fx.turnID, fx.typ, fx.payload)
		if err != nil {
			t.Fatalf("NewEnvelope(%s): %v", fx.typ, err)
		}
		committed, err := store.Append(env)
		if err != nil {
			t.Fatalf("Append(%s): %v", fx.typ, err)
		}
		if err := live.Apply(committed); err != nil {
			t.Fatalf("live.Apply(%s): %v", fx.typ, err)
		}
	}
	_ = store.Close()

	f, err := os.Open(storePath)
	if err != nil {
		t.Fatalf("Open storePath: %v", err)
	}
	defer f.Close()

	replayed := NewSessionState()
	if err := event.Replay(f, replayed.Apply); err != nil {
		t.Fatalf("Replay: %v", err)
	}

	if !reflect.DeepEqual(live, replayed) {
		t.Fatalf("replayed state differs from live state:\nlive=%+v\nreplayed=%+v", live, replayed)
	}
	if live.ActiveRole != "build" || live.ReadOnly {
		t.Fatalf("unexpected role state: role=%s readOnly=%v", live.ActiveRole, live.ReadOnly)
	}
	if live.CompactionCount != 1 || !live.Ended || live.TurnCount != 1 {
		t.Fatalf("unexpected counters: compactions=%d ended=%v turns=%d", live.CompactionCount, live.Ended, live.TurnCount)
	}
}

func TestTurnDoneToolCallsKeepsStreamingAndCancelResetsState(t *testing.T) {
	st := NewSessionState()
	mustApply := func(turnID string, typ event.Type, payload any) {
		env, err := event.NewEnvelope("ses_cancel", turnID, typ, payload)
		if err != nil {
			t.Fatalf("NewEnvelope(%s): %v", typ, err)
		}
		if err := st.Apply(env); err != nil {
			t.Fatalf("Apply(%s): %v", typ, err)
		}
	}

	mustApply("trn_1", event.TypeUserMsg, event.UserMsgPayload{Text: "Run tools", Role: "build"})
	if !st.Streaming || st.ActiveTurnID != "trn_1" {
		t.Fatalf("expected Streaming=true on user_msg, got %v %q", st.Streaming, st.ActiveTurnID)
	}

	mustApply("trn_1", event.TypeToolCall, event.ToolCallPayload{CallID: "call_1", Name: "bash"})
	mustApply("trn_1", event.TypeTurnDone, event.TurnDonePayload{FinishReason: "tool_calls", DurationMs: 50})
	if !st.Streaming || st.ActiveTurnID != "trn_1" {
		t.Fatalf("expected Streaming to remain true across tool_calls, got streaming=%v turn=%q", st.Streaming, st.ActiveTurnID)
	}

	mustApply("", event.TypePromptQueued, event.PromptQueuedPayload{QueueID: "que_1", Text: "next"})
	mustApply("trn_1", event.TypePermissionRequest, event.PermissionRequestPayload{RequestID: "prm_1", CallID: "call_1", Tool: "bash", Command: "ls"})
	mustApply("trn_1", event.TypeFileDiff, event.FileDiffPayload{DiffID: "dif_1", Path: "a.go", Status: "pending"})

	mustApply("trn_1", event.TypeTurnDone, event.TurnDonePayload{FinishReason: "cancelled", DurationMs: 120})
	if st.Streaming || st.ActiveTurnID != "" {
		t.Fatalf("expected Streaming cleared after cancelled, got streaming=%v turn=%q", st.Streaming, st.ActiveTurnID)
	}
	if st.PendingPermission != nil || st.PendingDiff != nil || len(st.QueuedPrompts) != 0 {
		t.Fatalf("expected pending permission/diff/queue cleared, got perm=%v diff=%v queue=%v",
			st.PendingPermission, st.PendingDiff, st.QueuedPrompts)
	}
	for _, it := range st.Items {
		if it.TurnID == "trn_1" && !it.Done {
			t.Fatalf("expected item %s (%s) marked Done on cancel", it.ID, it.Kind)
		}
	}
}
