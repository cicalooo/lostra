package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/contextmgr"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/tools"
)

type scriptedToolStep struct {
	text      string
	toolCalls []llm.ToolCall
}

type scriptedStreamer struct {
	mu       sync.Mutex
	steps    []scriptedToolStep
	requests []llm.StreamRequest
}

func (s *scriptedStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	s.mu.Lock()
	idx := len(s.requests)
	s.requests = append(s.requests, req)
	var step scriptedToolStep
	if idx < len(s.steps) {
		step = s.steps[idx]
	} else {
		step = scriptedToolStep{text: "fallback final summary"}
	}
	s.mu.Unlock()

	if len(step.toolCalls) > 0 {
		for _, tc := range step.toolCalls {
			env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
				CallID: tc.ID, Name: tc.Name, Args: tc.Arguments,
			})
			if b != nil {
				_, _ = b.Publish(ctx, env)
			}
		}
		return llm.StreamResult{Text: step.text, ToolCalls: step.toolCalls, FinishReason: "tool_calls"}, nil
	}

	if step.text != "" && b != nil {
		txt, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
			BlockID: event.NewID("txt"),
			Delta:   step.text,
		})
		_, _ = b.Publish(ctx, txt)
	}
	if b != nil {
		done, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
			FinishReason: "stop",
		})
		_, _ = b.Publish(ctx, done)
	}
	return llm.StreamResult{Text: step.text, FinishReason: "stop"}, nil
}

type stubTool struct {
	name     string
	readOnly bool
	ok       bool
	output   string
}

func (t stubTool) Name() string        { return t.name }
func (t stubTool) Description() string { return t.name }
func (t stubTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t stubTool) ReadOnly() bool { return t.readOnly }
func (t stubTool) Execute(_ context.Context, _ tools.ExecContext, _ map[string]any) (tools.Result, error) {
	return tools.Result{OK: t.ok, Summary: t.name, Output: t.output}, nil
}

func TestUnlimitedProductiveToolLoopExceeds24Steps(t *testing.T) {
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	reg := tools.NewDefaultRegistry()
	reg.Register(stubTool{name: "inspect", readOnly: true, ok: true, output: "inspected"})

	steps := make([]scriptedToolStep, 0, 31)
	for i := 0; i < 30; i++ {
		steps = append(steps, scriptedToolStep{
			toolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("call_%d", i),
				Name:      "inspect",
				Arguments: map[string]any{"idx": i},
			}},
		})
	}
	steps = append(steps, scriptedToolStep{text: "all 30 steps finished"})

	ss := &scriptedStreamer{steps: steps}
	cfg := config.DefaultConfig()
	rc := cfg.Roles[config.RoleBuild]
	rc.AllowedTools = append(rc.AllowedTools, "inspect")
	cfg.Roles[config.RoleBuild] = rc
	rt := New(cfg, b, ss, "ses_30", t.TempDir(), WithRegistry(reg), WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "run 30 steps", nil); err != nil {
		t.Fatal(err)
	}

	var gotText strings.Builder
	deadline := time.After(5 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTextDelta {
				p, _ := event.DecodePayload[event.TextDeltaPayload](env)
				gotText.WriteString(p.Delta)
			}
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "stop" {
					if !strings.Contains(gotText.String(), "all 30 steps finished") {
						t.Fatalf("unexpected final text: %q", gotText.String())
					}
					if len(ss.requests) != 31 {
						t.Fatalf("expected 31 LLM requests (30 tool steps + 1 final), got %d", len(ss.requests))
					}
					return
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 30-step turn completion (got %d requests)", len(ss.requests))
		}
	}
}

func TestLoopGuardNudgesAndAbortsRepeatedCalls(t *testing.T) {
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	reg := tools.NewDefaultRegistry()
	reg.Register(stubTool{name: "inspect", readOnly: true, ok: true, output: "same output"})

	var steps []scriptedToolStep
	for i := 0; i < 10; i++ {
		steps = append(steps, scriptedToolStep{
			toolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("dup_%d", i),
				Name:      "inspect",
				Arguments: map[string]any{"target": "same.go"},
			}},
		})
	}
	ss := &scriptedStreamer{steps: steps}
	cfg := config.DefaultConfig()
	rc := cfg.Roles[config.RoleBuild]
	rc.AllowedTools = append(rc.AllowedTools, "inspect")
	cfg.Roles[config.RoleBuild] = rc
	rt := New(cfg, b, ss, "ses_dup", t.TempDir(), WithRegistry(reg), WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "loop forever", nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "stop" {
					// 5 identical steps + 1 forced final summary step with Tools=nil
					if len(ss.requests) != 6 {
						t.Fatalf("expected 6 requests (5 identical + 1 wrap-up), got %d", len(ss.requests))
					}
					lastReq := ss.requests[len(ss.requests)-1]
					if len(lastReq.Tools) != 0 {
						t.Fatalf("expected final wrap-up request to disable tools, got %d tools", len(lastReq.Tools))
					}
					// Verify nudge appeared after step 3 (visible in request index 3).
					sawNudge := false
					for _, msg := range ss.requests[3].Messages {
						if strings.Contains(msg.Content, "[lostra loop-guard:") {
							sawNudge = true
							break
						}
					}
					if !sawNudge {
						t.Fatal("expected loop-guard nudge in prompt messages after 3 identical calls")
					}
					return
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for loop-guard abort")
		}
	}
}

func TestLoopGuardAbortsConsecutiveErrors(t *testing.T) {
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	reg := tools.NewDefaultRegistry()
	reg.Register(stubTool{name: "broken", readOnly: true, ok: false, output: "failed"})

	var steps []scriptedToolStep
	for i := 0; i < 12; i++ {
		steps = append(steps, scriptedToolStep{
			toolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("err_%d", i),
				Name:      "broken",
				Arguments: map[string]any{"attempt": i},
			}},
		})
	}
	ss := &scriptedStreamer{steps: steps}
	cfg := config.DefaultConfig()
	rc := cfg.Roles[config.RoleBuild]
	rc.AllowedTools = append(rc.AllowedTools, "broken")
	cfg.Roles[config.RoleBuild] = rc
	rt := New(cfg, b, ss, "ses_err", t.TempDir(), WithRegistry(reg), WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "fail repeatedly", nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "stop" {
					if len(ss.requests) != 9 {
						t.Fatalf("expected 9 requests (8 failing steps + 1 wrap-up), got %d", len(ss.requests))
					}
					if len(ss.requests[8].Tools) != 0 {
						t.Fatal("expected final wrap-up request to have Tools=nil")
					}
					return
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for consecutive-error abort")
		}
	}
}

func TestExplicitMaxToolStepsConfigCapRespected(t *testing.T) {
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	reg := tools.NewDefaultRegistry()
	reg.Register(stubTool{name: "inspect", readOnly: true, ok: true, output: "ok"})

	var steps []scriptedToolStep
	for i := 0; i < 10; i++ {
		steps = append(steps, scriptedToolStep{
			toolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("cap_%d", i),
				Name:      "inspect",
				Arguments: map[string]any{"i": i},
			}},
		})
	}
	ss := &scriptedStreamer{steps: steps}
	cfg := config.DefaultConfig()
	cfg.MaxToolSteps = 3
	rc := cfg.Roles[config.RoleBuild]
	rc.AllowedTools = append(rc.AllowedTools, "inspect")
	cfg.Roles[config.RoleBuild] = rc
	rt := New(cfg, b, ss, "ses_cap", t.TempDir(), WithRegistry(reg), WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "capped", nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "stop" {
					if len(ss.requests) != 4 {
						t.Fatalf("expected 4 requests (3 capped steps + 1 wrap-up), got %d", len(ss.requests))
					}
					if len(ss.requests[3].Tools) != 0 {
						t.Fatal("expected wrap-up step to disable tools")
					}
					return
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for capped turn")
		}
	}
}

func TestMidTurnCompactionPreservesMultiToolBatchTail(t *testing.T) {
	mgr := contextmgr.NewManager(t.TempDir())
	history := []llm.Message{
		{Role: "user", Content: "analyze everything"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read", RawArgs: `{"path":"a.go"}`}}},
		{Role: "tool", ToolCallID: "c1", Content: strings.Repeat("A", 500)},
		{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "c2", Name: "read", RawArgs: `{"path":"b.go"}`},
			{ID: "c3", Name: "read", RawArgs: `{"path":"c.go"}`},
		}},
		{Role: "tool", ToolCallID: "c2", Content: "file B contents"},
		{Role: "tool", ToolCallID: "c3", Content: "file C contents"},
	}

	_, recent := mgr.Compact(history, 2)
	var toolIDs []string
	for _, m := range recent {
		if m.Role == "tool" {
			toolIDs = append(toolIDs, m.ToolCallID)
		}
	}
	if len(toolIDs) != 2 || toolIDs[0] != "c2" || toolIDs[1] != "c3" {
		t.Fatalf("expected latest multi-tool batch [c2 c3] preserved intact, got %v (recent=%+v)", toolIDs, recent)
	}
}
