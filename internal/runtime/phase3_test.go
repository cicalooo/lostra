package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/llm"
)

type phase3MockStreamer struct {
	mu           sync.Mutex
	requests     []llm.StreamRequest
	forceEdit    bool
	blockExplore bool
	exploreGate  chan struct{}
}

func (m *phase3MockStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	m.mu.Unlock()

	// Explore sub-agents pass b == nil.
	if b == nil {
		if m.blockExplore {
			<-ctx.Done()
			return llm.StreamResult{FinishReason: "cancelled"}, ctx.Err()
		}
		if m.forceEdit {
			m.forceEdit = false
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:   "sub_edit",
					Name: "edit",
					Arguments: map[string]any{
						"path":  "target.txt",
						"edits": []any{map[string]any{"kind": "replace", "start": "1:000", "new_text": "bad"}},
					},
				}},
			}, nil
		}
		return llm.StreamResult{Text: "explore summary ok", FinishReason: "stop"}, nil
	}

	if m.forceEdit {
		m.forceEdit = false
		tc := llm.ToolCall{
			ID:   "call_plan_edit",
			Name: "edit",
			Arguments: map[string]any{
				"path":  "target.txt",
				"edits": []any{map[string]any{"kind": "replace", "start": "1:000", "new_text": "hacked"}},
			},
		}
		env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
			CallID: tc.ID, Name: tc.Name, Args: tc.Arguments,
		})
		_, _ = b.Publish(ctx, env)
		return llm.StreamResult{ToolCalls: []llm.ToolCall{tc}, FinishReason: "tool_calls"}, nil
	}

	txt, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"), Delta: "ok",
	})
	_, _ = b.Publish(ctx, txt)
	done, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "stop"})
	_, _ = b.Publish(ctx, done)
	return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
}

func TestPlanModeReadOnlyEnforcementAndModelHotSwap(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "target.txt")
	_ = os.WriteFile(target, []byte("original\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Providers["alt"] = config.ProviderConfig{
		Kind:          config.ProviderLlamaCpp,
		BaseURL:       "http://127.0.0.1:9999/v1",
		ContextWindow: 65536,
	}

	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	ms := &phase3MockStreamer{forceEdit: true}
	rt := New(cfg, b, ms, "ses_plan", ws, WithAutoApprove(true))
	defer rt.Close()

	// Toggle Build -> Plan (strictly read-only).
	role, err := rt.ToggleRole(context.Background())
	if err != nil || role != config.RolePlan {
		t.Fatalf("ToggleRole = %s err=%v, want plan", role, err)
	}

	// Hot-swap model & effort mid-session.
	if err := rt.HotSwapModelEffort(context.Background(), "alt", "qwen-coder", config.EffortXHigh); err != nil {
		t.Fatalf("HotSwapModelEffort: %v", err)
	}

	if err := rt.SubmitPrompt(context.Background(), "try edit in plan", nil); err != nil {
		t.Fatal(err)
	}

	var sawBlockedTool, sawTurnDone bool
	deadline := time.After(2 * time.Second)
	for !sawTurnDone {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeToolResult {
				res, _ := event.DecodePayload[event.ToolResultPayload](env)
				if !res.OK && strings.Contains(res.Output, "read-only") {
					sawBlockedTool = true
				}
			}
			if env.Type == event.TypeTurnDone {
				sawTurnDone = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for Plan turn completion")
		}
	}

	if !sawBlockedTool {
		t.Fatal("expected Plan mode to block mutating edit tool")
	}
	disk, _ := os.ReadFile(target)
	if string(disk) != "original\n" {
		t.Fatalf("Plan mode mutated disk: %q", disk)
	}

	ms.mu.Lock()
	req := ms.requests[0]
	ms.mu.Unlock()
	if req.Model != "qwen-coder" || req.Effort != config.EffortXHigh {
		t.Fatalf("hot-swap did not apply to request: model=%s effort=%s", req.Model, req.Effort)
	}
	for _, td := range req.Tools {
		if td.Name == "edit" || td.Name == "bash" {
			t.Fatalf("mutating tool %q exposed in Plan mode definitions", td.Name)
		}
	}

	// Toggle back to Build preserves history.
	role2, err := rt.ToggleRole(context.Background())
	if err != nil || role2 != config.RoleBuild {
		t.Fatalf("ToggleRole back = %s err=%v, want build", role2, err)
	}
	if len(rt.history) == 0 {
		t.Fatal("expected conversation history preserved across role toggle")
	}
}

func TestParallelExploreSubagentsAndCleanCancellation(t *testing.T) {
	ws := t.TempDir()
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	// 1. Parallel completion without flooding main transcript.
	ms := &phase3MockStreamer{}
	rt := New(config.DefaultConfig(), b, ms, "ses_sub", ws)

	id1, err := rt.SpawnExplore(context.Background(), "find bus callers")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := rt.SpawnExplore(context.Background(), "inspect config schema")
	if err != nil {
		t.Fatal(err)
	}

	doneIDs := make([]string, 0, 2)
	deadline := time.After(2 * time.Second)
	for len(doneIDs) < 2 {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTextDelta {
				t.Fatal("sub-agent flooded main transcript with text_delta")
			}
			if env.Type == event.TypeSubagentDone {
				p, _ := event.DecodePayload[event.SubagentDonePayload](env)
				if !p.OK {
					t.Fatalf("expected subagent %s ok=true, got %+v", p.AgentID, p)
				}
				doneIDs = append(doneIDs, p.AgentID)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for parallel subagents, got %v", doneIDs)
		}
	}
	if !slices.Contains(doneIDs, id1) || !slices.Contains(doneIDs, id2) {
		t.Fatalf("missing subagent completions: %v", doneIDs)
	}
	rt.Close()

	// 2. Clean cancellation of a blocked sub-agent.
	b2 := bus.New()
	defer b2.Close()
	sub2, _ := b2.Subscribe()
	defer sub2.Close()

	msBlocked := &phase3MockStreamer{blockExplore: true}
	rt2 := New(config.DefaultConfig(), b2, msBlocked, "ses_cancel_sub", ws)
	defer rt2.Close()

	cid, err := rt2.SpawnExplore(context.Background(), "long scan")
	if err != nil {
		t.Fatal(err)
	}
	if !rt2.CancelSubagent(cid) {
		t.Fatal("expected CancelSubagent to find running subagent")
	}

	deadline = time.After(2 * time.Second)
	for {
		select {
		case env := <-sub2.Events():
			if env.Type == event.TypeSubagentDone {
				p, _ := event.DecodePayload[event.SubagentDonePayload](env)
				if p.OK || p.Summary != "cancelled" {
					t.Fatalf("expected cancelled subagent_done, got %+v", p)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for cancelled subagent_done")
		}
	}
}
