package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/hashline"
	"lostra/internal/llm"
)

type mockStreamer struct {
	mu      sync.Mutex
	calls   []string
	started chan string
	release chan struct{}
}

func (m *mockStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	last := req.Messages[len(req.Messages)-1].Content
	m.mu.Lock()
	m.calls = append(m.calls, last)
	m.mu.Unlock()

	if m.started != nil {
		m.started <- last
	}

	if last == "first" && m.release != nil {
		select {
		case <-m.release:
		case <-ctx.Done():
			env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
				FinishReason: "cancelled",
			})
			_, _ = b.Publish(context.Background(), env)
			return llm.StreamResult{FinishReason: "cancelled"}, context.Canceled
		}
	}

	txtEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"),
		Delta:   "reply:" + last,
	})
	_, _ = b.Publish(ctx, txtEnv)

	doneEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: "stop",
	})
	_, _ = b.Publish(ctx, doneEnv)
	return llm.StreamResult{Text: "reply:" + last, FinishReason: "stop"}, nil
}

type toolEditMockStreamer struct {
	step int
	hash string
}

func (m *toolEditMockStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	m.step++
	if m.step == 1 {
		tc := llm.ToolCall{
			ID:   "call_edit_1",
			Name: "edit",
			Arguments: map[string]any{
				"path": "note.txt",
				"edits": []any{
					map[string]any{"kind": "replace", "start": "1:" + m.hash, "new_text": "updated"},
				},
			},
		}
		env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
			CallID: tc.ID, Name: tc.Name, Args: tc.Arguments,
		})
		_, _ = b.Publish(ctx, env)
		return llm.StreamResult{ToolCalls: []llm.ToolCall{tc}, FinishReason: "tool_calls"}, nil
	}
	txt, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"), Delta: "done editing",
	})
	_, _ = b.Publish(ctx, txt)
	done, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "stop"})
	_, _ = b.Publish(ctx, done)
	return llm.StreamResult{Text: "done editing", FinishReason: "stop"}, nil
}

func TestRuntimeQueueingAndSteering(t *testing.T) {
	t.Run("FIFO queueing while streaming", func(t *testing.T) {
		b := bus.New()
		defer b.Close()
		sub, err := b.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()

		ms := &mockStreamer{
			started: make(chan string, 4),
			release: make(chan struct{}),
		}
		rt := New(config.DefaultConfig(), b, ms, "ses_q", t.TempDir())
		defer rt.Close()

		if err := rt.SubmitPrompt(context.Background(), "first", nil); err != nil {
			t.Fatal(err)
		}
		if got := <-ms.started; got != "first" {
			t.Fatalf("first started = %q", got)
		}

		if err := rt.SubmitPrompt(context.Background(), "second", nil); err != nil {
			t.Fatal(err)
		}
		close(ms.release)

		if got := <-ms.started; got != "second" {
			t.Fatalf("second started = %q, want second", got)
		}

		var sawQueued bool
		deadline := time.After(2 * time.Second)
		for !sawQueued {
			select {
			case env := <-sub.Events():
				if env.Type == event.TypePromptQueued {
					sawQueued = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for prompt_queued event")
			}
		}
	})

	t.Run("Immediate steering interrupt", func(t *testing.T) {
		b := bus.New()
		defer b.Close()
		sub, err := b.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()

		ms := &mockStreamer{
			started: make(chan string, 4),
			release: make(chan struct{}),
		}
		rt := New(config.DefaultConfig(), b, ms, "ses_steer", t.TempDir())
		defer rt.Close()

		if err := rt.SubmitPrompt(context.Background(), "first", nil); err != nil {
			t.Fatal(err)
		}
		<-ms.started

		if err := rt.SteerPrompt(context.Background(), "urgent steer", nil); err != nil {
			t.Fatal(err)
		}
		if got := <-ms.started; got != "urgent steer" {
			t.Fatalf("steered prompt = %q, want urgent steer", got)
		}

		var sawSteered bool
		deadline := time.After(2 * time.Second)
		for !sawSteered {
			select {
			case env := <-sub.Events():
				if env.Type == event.TypePromptSteered {
					sawSteered = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for prompt_steered event")
			}
		}
	})
}

func TestRuntimeToolLoopCheckpointUndoAndFork(t *testing.T) {
	ws := t.TempDir()
	sessionsDir := t.TempDir()
	sesDir := filepath.Join(sessionsDir, "ses_tool")
	storePath := filepath.Join(sesDir, "events.ndjson")
	notePath := filepath.Join(ws, "note.txt")
	_ = os.WriteFile(notePath, []byte("initial\n"), 0o644)

	store, err := event.OpenStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	b := bus.New(bus.WithStore(store))
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	ms := &toolEditMockStreamer{hash: hashline.HashLine("initial")}
	rt := New(config.DefaultConfig(), b, ms, "ses_tool", ws,
		WithSessionPaths(sesDir, storePath),
		WithAutoApprove(true),
	)
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "edit note.txt", nil); err != nil {
		t.Fatal(err)
	}

	var sawCheckpoint, sawTurnDone bool
	deadline := time.After(3 * time.Second)
	for !sawCheckpoint || !sawTurnDone {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeCheckpoint {
				sawCheckpoint = true
			}
			if env.Type == event.TypeTurnDone {
				sawTurnDone = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for checkpoint=%v turn_done=%v", sawCheckpoint, sawTurnDone)
		}
	}

	disk, _ := os.ReadFile(notePath)
	if string(disk) != "updated\n" {
		t.Fatalf("expected note.txt to be updated, got %q", disk)
	}

	// /fork branches session log cleanly.
	meta, err := rt.Fork(context.Background(), 0)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionsDir, meta.NewSessionID, "events.ndjson")); err != nil {
		t.Fatalf("expected forked events.ndjson: %v", err)
	}

	// /undo reverts note.txt back to initial without touching git.
	if err := rt.SubmitPrompt(context.Background(), "/undo", nil); err != nil {
		t.Fatalf("/undo failed: %v", err)
	}
	reverted, _ := os.ReadFile(notePath)
	if string(reverted) != "initial\n" {
		t.Fatalf("expected note.txt reverted to initial, got %q", reverted)
	}
}

type blockingToolStreamer struct {
	mu    sync.Mutex
	calls []string
}

func (m *blockingToolStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	last := req.Messages[len(req.Messages)-1].Content
	m.mu.Lock()
	m.calls = append(m.calls, last)
	m.mu.Unlock()

	tc := llm.ToolCall{
		ID:   "call_perm_block",
		Name: "bash",
		Arguments: map[string]any{
			"command": "echo hi",
		},
	}
	env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
		CallID: tc.ID, Name: tc.Name, Args: tc.Arguments,
	})
	_, _ = b.Publish(ctx, env)
	doneEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: "tool_calls",
	})
	_, _ = b.Publish(ctx, doneEnv)
	return llm.StreamResult{ToolCalls: []llm.ToolCall{tc}, FinishReason: "tool_calls"}, nil
}

func TestStopAgentCancelsMidToolAndClearsQueue(t *testing.T) {
	ws := t.TempDir()
	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	cfg := config.DefaultConfig()
	cfg.Roles[config.RoleBuild] = config.RoleConfig{
		Provider:     cfg.Roles[config.RoleBuild].Provider,
		Model:        cfg.Roles[config.RoleBuild].Model,
		AllowedTools: []string{"bash"},
	}
	cfg.Permissions = []config.PermissionRule{
		{Tool: "bash", Pattern: "*", Action: config.ActionAsk, WorkspaceOnly: true},
	}

	ms := &blockingToolStreamer{}
	rt := New(cfg, b, ms, "ses_stop", ws) // autoApprove=false, so bash waits on PermissionGate
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "run command", nil); err != nil {
		t.Fatal(err)
	}

	// Wait until bash tool hits the permission gate.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypePermissionRequest {
				goto gated
			}
		case <-deadline:
			t.Fatal("timed out waiting for permission request")
		}
	}

gated:
	// Queue a second prompt while blocked inside tool execution.
	if err := rt.SubmitPrompt(context.Background(), "queued follow-up", nil); err != nil {
		t.Fatal(err)
	}
	if !rt.IsBusy() {
		t.Fatal("expected runtime IsBusy()=true while blocked on permission gate with queued prompt")
	}

	if stopped := rt.StopAgent(); !stopped {
		t.Fatal("expected StopAgent() to return true")
	}

	// Verify turn_done cancelled is published and queued follow-up never runs.
	var sawCancelled bool
	cancelDeadline := time.After(3 * time.Second)
	for !sawCancelled {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTurnDone {
				p, dErr := event.DecodePayload[event.TurnDonePayload](env)
				if dErr == nil && p.FinishReason == "cancelled" {
					sawCancelled = true
				}
			}
		case <-cancelDeadline:
			t.Fatal("timed out waiting for turn_done cancelled after StopAgent")
		}
	}

	// Wait briefly until IsBusy settles to false.
	busyDeadline := time.Now().Add(2 * time.Second)
	for rt.IsBusy() && time.Now().Before(busyDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rt.IsBusy() {
		t.Fatal("expected runtime IsBusy()=false after StopAgent")
	}

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.calls) != 1 || ms.calls[0] != "run command" {
		t.Fatalf("expected queued prompt to be dropped and never executed, calls=%v", ms.calls)
	}
}

type usageFeedbackMockStreamer struct {
	mu    sync.Mutex
	calls int
}

func (m *usageFeedbackMockStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	m.mu.Lock()
	m.calls++
	step := m.calls
	m.mu.Unlock()

	if step == 1 {
		tc := llm.ToolCall{
			ID:        "call_read_1",
			Name:      "read",
			Arguments: map[string]any{"path": "note.txt"},
		}
		env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
			CallID: tc.ID, Name: tc.Name, Args: tc.Arguments,
		})
		_, _ = b.Publish(ctx, env)
		return llm.StreamResult{
			ToolCalls:    []llm.ToolCall{tc},
			FinishReason: "tool_calls",
			Usage:        llm.Usage{PromptTokens: 6500, CompletionTokens: 100},
		}, nil
	}

	txt, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"), Delta: "finished after compaction",
	})
	_, _ = b.Publish(ctx, txt)
	done, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "stop"})
	_, _ = b.Publish(ctx, done)
	return llm.StreamResult{Text: "finished after compaction", FinishReason: "stop"}, nil
}

func TestRuntimeProactiveCompactionUsesEnginePromptTokens(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello world\n"), 0o644)

	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	cfg := config.DefaultConfig()
	provName := cfg.Roles[config.RoleBuild].Provider
	prov := cfg.Providers[provName]
	prov.ContextWindow = 8192
	cfg.Providers[provName] = prov
	role := cfg.Roles[config.RoleBuild]
	role.MaxTokens = 512
	role.AllowedTools = []string{"read"}
	cfg.Roles[config.RoleBuild] = role

	ms := &usageFeedbackMockStreamer{}
	rt := New(cfg, b, ms, "ses_usage_compact", ws, WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "read note", nil); err != nil {
		t.Fatal(err)
	}

	var sawCompaction, sawTurnDone bool
	deadline := time.After(3 * time.Second)
	for !sawCompaction || !sawTurnDone {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeCompaction {
				sawCompaction = true
			}
			if env.Type == event.TypeTurnDone {
				p, dErr := event.DecodePayload[event.TurnDonePayload](env)
				if dErr == nil && p.FinishReason == "stop" {
					sawTurnDone = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for compaction=%v turn_done=%v", sawCompaction, sawTurnDone)
		}
	}
}

type overflowRetryMockStreamer struct {
	mu      sync.Mutex
	calls   int
	msgLens []int
}

func (m *overflowRetryMockStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	totalLen := 0
	for _, msg := range req.Messages {
		totalLen += len(msg.Content)
	}
	m.mu.Lock()
	m.calls++
	step := m.calls
	m.msgLens = append(m.msgLens, totalLen)
	m.mu.Unlock()

	if step == 1 {
		return llm.StreamResult{}, fmt.Errorf("llm: upstream HTTP 400: the request exceeds the available context size")
	}

	txt, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"), Delta: "recovered",
	})
	_, _ = b.Publish(ctx, txt)
	done, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "stop"})
	_, _ = b.Publish(ctx, done)
	return llm.StreamResult{Text: "recovered", FinishReason: "stop"}, nil
}

func TestRuntimeReactiveCompactionRetriesOnContextOverflow(t *testing.T) {
	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	cfg := config.DefaultConfig()
	provName := cfg.Roles[config.RoleBuild].Provider
	prov := cfg.Providers[provName]
	prov.ContextWindow = 8192
	cfg.Providers[provName] = prov
	role := cfg.Roles[config.RoleBuild]
	role.MaxTokens = 512
	cfg.Roles[config.RoleBuild] = role

	ms := &overflowRetryMockStreamer{}
	rt := New(cfg, b, ms, "ses_overflow", t.TempDir())
	defer rt.Close()

	// ~14 KB (~4.6k tokens): below 75% threshold, yet shrunk on HTTP 400 overflow retry.
	largePrompt := "Inspect context:\n" + strings.Repeat("token line payload 1234567890\n", 450)
	if err := rt.SubmitPrompt(context.Background(), largePrompt, nil); err != nil {
		t.Fatal(err)
	}

	var sawCompaction, sawTurnDone, sawStreamErr bool
	deadline := time.After(3 * time.Second)
	for !sawTurnDone {
		select {
		case env := <-sub.Events():
			switch env.Type {
			case event.TypeCompaction:
				sawCompaction = true
			case event.TypeError:
				sawStreamErr = true
			case event.TypeTurnDone:
				p, dErr := event.DecodePayload[event.TurnDonePayload](env)
				if dErr == nil && p.FinishReason == "stop" {
					sawTurnDone = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for recovery turn_done (compaction=%v err=%v)", sawCompaction, sawStreamErr)
		}
	}

	if sawStreamErr {
		t.Fatal("expected overflow to recover cleanly without stream_error")
	}
	if !sawCompaction {
		t.Fatal("expected reactive compaction event on HTTP 400 overflow")
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.calls != 2 || len(ms.msgLens) != 2 || ms.msgLens[1] >= ms.msgLens[0] {
		t.Fatalf("expected 2 attempts with compacted retry prompt, calls=%d msgLens=%v", ms.calls, ms.msgLens)
	}
}
