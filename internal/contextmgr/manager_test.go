package contextmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/config"
	"lostra/internal/llm"
	"lostra/internal/skills"
)

func TestDiscoverPinRefreshDropAndCompactionBudget(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("# Project Rules\nAlways run go test -race.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644)

	mgr := NewManager(ws)
	rules := mgr.DiscoverRules()
	if len(rules) != 1 || rules[0].Label != "AGENTS.md" || rules[0].Kind != "rule" {
		t.Fatalf("unexpected discovered rules: %+v", rules)
	}

	filePill, err := mgr.PinFile("main.go")
	if err != nil {
		t.Fatalf("PinFile: %v", err)
	}

	// Update main.go and verify RefreshPill recomputes token count.
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte(strings.Repeat("package main // extra\n", 20)), 0o644)
	refreshed, err := mgr.RefreshPill(filePill.ID)
	if err != nil {
		t.Fatalf("RefreshPill: %v", err)
	}
	if refreshed.Tokens <= filePill.Tokens {
		t.Fatalf("expected refreshed tokens > %d, got %d", filePill.Tokens, refreshed.Tokens)
	}

	// Build 4 turns with verbose tool outputs and compact keeping last 2 turns verbatim.
	verbose := strings.Repeat("verbose tool output line\n", 40)
	history := []llm.Message{
		{Role: "user", Content: "Turn 1: inspect files"},
		{Role: "assistant", Content: "Checking files"},
		{Role: "tool", ToolCallID: "c1", Content: verbose},
		{Role: "user", Content: "Turn 2: analyze bug"},
		{Role: "assistant", Content: "Found root cause"},
		{Role: "tool", ToolCallID: "c2", Content: verbose},
		{Role: "user", Content: "Turn 3: implement fix"},
		{Role: "assistant", Content: "Applied fix"},
		{Role: "user", Content: "Turn 4: verify"},
		{Role: "assistant", Content: "All green"},
	}

	before := mgr.Budget(history, 8192)
	outcome, compacted := mgr.Compact(history, 2)
	after := mgr.Budget(compacted, 8192)

	if outcome.DroppedTurns != 2 || outcome.KeptTurns != 2 {
		t.Fatalf("unexpected compaction turn counts: %+v", outcome)
	}
	if !strings.Contains(outcome.Summary, "<session_handoff>") || !strings.Contains(outcome.Summary, "Turn 1") {
		t.Fatalf("expected structured <session_handoff>, got:\n%s", outcome.Summary)
	}
	if after.TotalTokens >= before.TotalTokens || after.Percent >= before.Percent {
		t.Fatalf("expected compacted budget < before: before=%+v after=%+v", before, after)
	}
	if len(compacted) != 4 || compacted[0].Content != "Turn 3: implement fix" {
		t.Fatalf("expected last 2 turns preserved verbatim, got: %+v", compacted)
	}

	// Verify pinned AGENTS.md and main.go remain intact in BuildSystemMessage alongside handoff.
	sys := mgr.BuildSystemMessage()
	if !strings.Contains(sys, "Always run go test -race.") || !strings.Contains(sys, "<session_handoff>") {
		t.Fatalf("expected rules + handoff in BuildSystemMessage, got:\n%s", sys)
	}

	// Verify DropPill removes main.go pill.
	if _, ok := mgr.DropPill(filePill.ID); !ok {
		t.Fatal("expected DropPill to remove main.go")
	}
}

func TestCompactionSingleTurnSanitizationAndSkillPersistence(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(ws)
	sk, ok := skills.Find(ws, "skill-creator")
	if !ok {
		t.Fatal("expected embedded skill-creator")
	}
	pill := mgr.ActivateSkill(sk)
	if pill.Kind != "skill" || pill.Label != "skill-creator" {
		t.Fatalf("unexpected skill pill: %+v", pill)
	}

	// Single turn with an unpaired tool call and invalid raw args.
	history := []llm.Message{
		{Role: "user", Content: "Do something"},
		{Role: "assistant", Content: "Step 1", ToolCalls: []llm.ToolCall{{ID: "call_ok", Name: "read", RawArgs: `{"path":"a.go"}`}}},
		{Role: "tool", ToolCallID: "call_ok", Content: "file contents"},
		{Role: "assistant", Content: "Step 2", ToolCalls: []llm.ToolCall{{ID: "call_dangling", Name: "write", RawArgs: `{"path":`}}},
	}
	outcome, compacted := mgr.Compact(history, 2)
	if outcome.Summary == "" || !strings.Contains(outcome.Summary, "@skill-creator") {
		t.Fatalf("expected non-empty summary with @skill-creator, got:\n%s", outcome.Summary)
	}
	if len(compacted) == 0 || compacted[0].Role != "user" {
		t.Fatalf("expected compacted history starting with user message, got %+v", compacted)
	}
	for _, msg := range compacted {
		for _, tc := range msg.ToolCalls {
			if tc.ID == "call_dangling" {
				t.Fatalf("expected dangling unpaired tool call to be stripped, got %+v", compacted)
			}
		}
	}
	sys := mgr.BuildSystemMessage()
	if !strings.Contains(sys, "<active_skill name=\"skill-creator\"") {
		t.Fatalf("expected active skill to persist in system prompt, got:\n%s", sys)
	}

	// Verify profile prompts in append and replace modes + external prompt file.
	_ = os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("Workspace rule"), 0o644)
	mgr.DiscoverRules()
	promptFile := filepath.Join(ws, "custom_prompt.md")
	_ = os.WriteFile(promptFile, []byte("From external prompt file."), 0o644)

	profPill := mgr.SetProfilePrompts("test-prof", ws, config.ProfilePromptsConfig{
		Mode:             "append",
		SystemPrompt:     "Inline system prompt.",
		SystemPromptFile: "custom_prompt.md",
		Rules:            []string{"Never skip tests."},
	})
	if profPill == nil || profPill.Kind != "profile" || profPill.Label != "test-prof" {
		t.Fatalf("unexpected profile pill: %+v", profPill)
	}
	sysAppend := mgr.BuildSystemMessage()
	if !strings.Contains(sysAppend, "Workspace rule") || !strings.Contains(sysAppend, "Inline system prompt.") ||
		!strings.Contains(sysAppend, "From external prompt file.") || !strings.Contains(sysAppend, "Never skip tests.") {
		t.Fatalf("expected workspace rules + profile prompts in append mode, got:\n%s", sysAppend)
	}

	mgr.SetProfilePrompts("test-prof", ws, config.ProfilePromptsConfig{
		Mode:         "replace",
		SystemPrompt: "Exclusive profile prompt.",
	})
	sysReplace := mgr.BuildSystemMessage()
	if strings.Contains(sysReplace, "Workspace rule") || !strings.Contains(sysReplace, "Exclusive profile prompt.") {
		t.Fatalf("expected replace mode to hide workspace rules, got:\n%s", sysReplace)
	}
}

func TestCompactToTargetEscalatesSingleLongTurnAndCapsHandoff(t *testing.T) {
	mgr := NewManager(t.TempDir())

	toolDefs := []llm.ToolDefinition{
		{
			Name:        "read",
			Description: "Read bounded file chunks",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
			},
		},
	}
	if defsTok := EstimateToolDefsTokens(toolDefs); defsTok <= 0 {
		t.Fatalf("expected positive EstimateToolDefsTokens, got %d", defsTok)
	}

	history := []llm.Message{
		{Role: "user", Content: "Inspect the codebase and trace the stall bug."},
	}
	largeChunk := strings.Repeat("func step() { return work() }\n", 80) // ~2.4 KiB each
	for i := 0; i < 25; i++ {
		callID := "call_" + string(rune('a'+(i%26))) + "_" + strings.Repeat("x", i%4+1)
		history = append(history,
			llm.Message{
				Role:    "assistant",
				Content: "Inspecting chunk",
				ToolCalls: []llm.ToolCall{{
					ID:        callID,
					Name:      "read",
					RawArgs:   `{"path":"internal/runtime/runtime.go"}`,
					Arguments: map[string]any{"path": "internal/runtime/runtime.go"},
				}},
			},
			llm.Message{
				Role:       "tool",
				ToolCallID: callID,
				Content:    largeChunk,
			},
		)
	}

	ctxWindow := 16384
	extraTok := 2000
	targetMax := int(float64(ctxWindow) * 0.55)
	outcome, compacted := mgr.CompactToTarget(history, ctxWindow, extraTok, 55.0)
	if outcome.Summary == "" {
		t.Fatal("expected non-empty compaction summary")
	}
	if outcome.TokensAfter > targetMax {
		t.Fatalf("expected TokensAfter <= 55%% (%d), got %d (before=%d)", targetMax, outcome.TokensAfter, outcome.TokensBefore)
	}
	if len(compacted) == 0 || compacted[0].Role != "user" {
		t.Fatalf("expected compacted history starting with user message, got %+v", compacted)
	}
	if len(compacted) >= len(history) {
		t.Fatalf("expected intra-turn compaction to drop middle steps: len=%d -> %d", len(history), len(compacted))
	}

	// Verify tool call/result pairing integrity.
	for i, msg := range compacted {
		if msg.Role != "tool" {
			continue
		}
		if i == 0 || compacted[i-1].Role != "assistant" {
			t.Fatalf("orphan tool message at index %d: %+v", i, compacted)
		}
		paired := false
		for _, tc := range compacted[i-1].ToolCalls {
			if tc.ID == msg.ToolCallID {
				paired = true
				break
			}
		}
		if !paired {
			t.Fatalf("tool message %q not paired with preceding assistant tool calls", msg.ToolCallID)
		}
	}

	// Verify repeated compactions cap <session_handoff> size cleanly.
	var lastSummary string
	for round := 0; round < 5; round++ {
		out, _ := mgr.Compact(history, 1)
		lastSummary = out.Summary
	}
	if len(lastSummary) > maxHandoffBytes+256 {
		t.Fatalf("expected handoff summary <= %d bytes, got %d", maxHandoffBytes+256, len(lastSummary))
	}
}
