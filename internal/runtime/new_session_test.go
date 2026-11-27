package runtime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/sessioncrypto"
	"lostra/internal/sessions"
)

type captureRequestsStreamer struct {
	mu       sync.Mutex
	requests []llm.StreamRequest
}

func (c *captureRequestsStreamer) StreamChat(_ context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	c.mu.Lock()
	msgs := append([]llm.Message(nil), req.Messages...)
	reqCopy := req
	reqCopy.Messages = msgs
	c.requests = append(c.requests, reqCopy)
	c.mu.Unlock()

	txtEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: "txt_1",
		Delta:   "ok",
	})
	_, _ = b.Publish(context.Background(), txtEnv)
	doneEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: "stop",
	})
	_, _ = b.Publish(context.Background(), doneEnv)
	return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
}

func (c *captureRequestsStreamer) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func (c *captureRequestsStreamer) at(i int) llm.StreamRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests[i]
}

func TestNewSessionSlashCommandClearsContextAndPreservesCWD(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("pinned-secret-note"), 0o644); err != nil {
		t.Fatal(err)
	}

	codec, err := sessioncrypto.NewCodec(bytes.Repeat([]byte{0x5a}, sessioncrypto.KeySize))
	if err != nil {
		t.Fatal(err)
	}

	oldID := "ses_initial_1"
	oldDir := filepath.Join(cwd, ".lostra", "sessions", oldID)
	oldStorePath := filepath.Join(oldDir, "events.ndjson")
	store, err := event.OpenStore(oldStorePath, event.WithCodec(codec))
	if err != nil {
		t.Fatal(err)
	}

	b := bus.New(bus.WithStore(store))
	defer b.Close()
	defer func() { _ = b.CloseStore() }()

	cfg := config.DefaultConfig()
	cfg.MCP = config.MCPConfig{}
	cfg.LSP = config.LSPConfig{}

	startEnv, _ := event.NewEnvelope(oldID, "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: cwd, Role: string(config.RoleBuild), Provider: config.DefaultProviderName, Model: "local-model", Effort: "medium",
	})
	if _, err := b.Publish(context.Background(), startEnv); err != nil {
		t.Fatal(err)
	}

	streamer := &captureRequestsStreamer{}
	rt := New(cfg, b, streamer, oldID, cwd,
		WithSessionPaths(oldDir, oldStorePath),
		WithSessionCodec(codec),
		WithAutoApprove(true),
	)
	defer rt.Close()

	// Run first turn with a pinned file so history and context pills are populated.
	if err := rt.SubmitPrompt(context.Background(), "first turn remember ALPHA_TOKEN", []string{"notes.txt"}); err != nil {
		t.Fatalf("SubmitPrompt 1: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for streamer.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if streamer.count() != 1 {
		t.Fatalf("expected 1 turn before /new, got %d", streamer.count())
	}

	// Execute /new.
	if err := rt.SubmitPrompt(context.Background(), "/new", nil); err != nil {
		t.Fatalf("SubmitPrompt /new: %v", err)
	}

	newID := rt.SessionID()
	if newID == "" || newID == oldID {
		t.Fatalf("expected fresh session ID != %q, got %q", oldID, newID)
	}
	wantNewDir := filepath.Join(cwd, ".lostra", "sessions", newID)
	if rt.SessionDir() != wantNewDir {
		t.Fatalf("SessionDir = %q, want %q", rt.SessionDir(), wantNewDir)
	}
	newStorePath := rt.StorePath()
	if newStorePath != filepath.Join(wantNewDir, "events.ndjson") {
		t.Fatalf("StorePath = %q", newStorePath)
	}

	// Verify old session closed with session_ended (reason=new_session).
	oldEnvs, err := event.ReadAllWithCodec(oldStorePath, codec)
	if err != nil {
		t.Fatalf("ReadAllWithCodec old: %v", err)
	}
	lastOld := oldEnvs[len(oldEnvs)-1]
	if lastOld.Type != event.TypeSessionEnded {
		t.Fatalf("expected last old event to be session_ended, got %s", lastOld.Type)
	}
	endPayload, _ := event.DecodePayload[event.SessionEndedPayload](lastOld)
	if endPayload.Reason != "new_session" || endPayload.TotalTurns != 1 {
		t.Fatalf("unexpected old session_ended payload: %+v", endPayload)
	}

	// Verify new session started cleanly at Seq=1 with identical CWD and encrypted on disk.
	newEnvs, err := event.ReadAllWithCodec(newStorePath, codec)
	if err != nil {
		t.Fatalf("ReadAllWithCodec new: %v", err)
	}
	if len(newEnvs) == 0 || newEnvs[0].Seq != 1 || newEnvs[0].Type != event.TypeSessionStarted {
		t.Fatalf("unexpected new session initial events: %+v", newEnvs)
	}
	startedPayload, _ := event.DecodePayload[event.SessionStartedPayload](newEnvs[0])
	if startedPayload.CWD != cwd {
		t.Fatalf("new session CWD = %q, want %q", startedPayload.CWD, cwd)
	}

	// Run a turn in the new session and confirm old history and pinned files are gone.
	if err := rt.SubmitPrompt(context.Background(), "second turn in fresh session", nil); err != nil {
		t.Fatalf("SubmitPrompt 2: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for streamer.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if streamer.count() != 2 {
		t.Fatalf("expected 2nd turn after /new, got %d", streamer.count())
	}

	req2 := streamer.at(1)
	for _, m := range req2.Messages {
		if strings.Contains(m.Content, "ALPHA_TOKEN") || strings.Contains(m.Content, "pinned-secret-note") {
			t.Fatalf("new session leaked prior context in message %q: %s", m.Role, m.Content)
		}
	}
}

type autoCompactToolStreamer struct {
	mu    sync.Mutex
	calls int
}

func (s *autoCompactToolStreamer) StreamChat(_ context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	s.mu.Lock()
	s.calls++
	callNum := s.calls
	s.mu.Unlock()

	if callNum <= 2 {
		tc := llm.ToolCall{
			ID:        "call_" + string(rune('0'+callNum)),
			Name:      "read",
			Arguments: map[string]any{"path": "big.txt"},
			RawArgs:   `{"path":"big.txt"}`,
		}
		return llm.StreamResult{ToolCalls: []llm.ToolCall{tc}, FinishReason: "tool_calls"}, nil
	}
	txtEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: "txt_1", Delta: "done after auto-compact",
	})
	_, _ = b.Publish(context.Background(), txtEnv)
	doneEnv, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: "stop",
	})
	_, _ = b.Publish(context.Background(), doneEnv)
	return llm.StreamResult{Text: "done after auto-compact", FinishReason: "stop"}, nil
}

func TestCapToolOutputAndAutoCompactGuard(t *testing.T) {
	giant := strings.Repeat("X", 40*1024)
	capped := capToolOutputForHistory(giant, 24*1024)
	if len(capped) > 24*1024+16 || !strings.Contains(capped, "truncated") {
		t.Fatalf("unexpected capped output len=%d", len(capped))
	}

	cwd := t.TempDir()
	// Write a 20KB file so 2 tool reads (~10k tokens) exceed 82% of a small 4096 context window.
	_ = os.WriteFile(filepath.Join(cwd, "big.txt"), []byte(strings.Repeat("line of codebase analysis\n", 800)), 0o644)

	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	cfg := config.DefaultConfig()
	cfg.MCP = config.MCPConfig{}
	cfg.LSP = config.LSPConfig{}
	prov := cfg.Providers[config.DefaultProviderName]
	prov.Kind = config.ProviderLlamaCpp
	prov.Strata = nil
	prov.SingleSlot = false
	prov.ContextWindow = 4096
	cfg.Providers[config.DefaultProviderName] = prov

	rt := New(cfg, b, &autoCompactToolStreamer{}, "ses_compact_guard", cwd, WithAutoApprove(true))
	defer rt.Close()

	if err := rt.SubmitPrompt(context.Background(), "analyze big.txt thoroughly", nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	var sawCompact, sawDone bool
	for time.Now().Before(deadline) && (!sawCompact || !sawDone) {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeCompaction {
				sawCompact = true
			}
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "stop" {
					sawDone = true
				}
			}
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !sawCompact || !sawDone {
		t.Fatalf("expected auto-compaction and clean turn completion: sawCompact=%v sawDone=%v", sawCompact, sawDone)
	}
}

func TestAutoTitleRenameSwitchSessionAndEmptyPrune(t *testing.T) {
	cwd := t.TempDir()
	codec, err := sessioncrypto.NewCodec(bytes.Repeat([]byte{0x42}, sessioncrypto.KeySize))
	if err != nil {
		t.Fatal(err)
	}

	ses1ID := sessions.NewSessionID(time.Now().UTC())
	ses1Dir := filepath.Join(cwd, ".lostra", "sessions", ses1ID)
	ses1StorePath := filepath.Join(ses1Dir, "events.ndjson")
	store1, err := event.OpenStore(ses1StorePath, event.WithCodec(codec))
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New(bus.WithStore(store1))
	defer b.Close()
	defer func() { _ = b.CloseStore() }()

	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	cfg := config.DefaultConfig()
	cfg.MCP = config.MCPConfig{}
	cfg.LSP = config.LSPConfig{}

	startEnv, _ := event.NewEnvelope(ses1ID, "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: cwd, Role: string(config.RoleBuild), Provider: config.DefaultProviderName, Model: "local-model", Effort: "medium",
	})
	_, _ = b.Publish(context.Background(), startEnv)

	streamer := &captureRequestsStreamer{}
	rt := New(cfg, b, streamer, ses1ID, cwd,
		WithSessionPaths(ses1Dir, ses1StorePath),
		WithSessionCodec(codec),
		WithAutoApprove(true),
	)
	defer rt.Close()

	// Vague turn 1 -> auto title, then clarifying turn 2 -> refined title.
	if err := rt.SubmitPrompt(context.Background(), "help please", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for streamer.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := rt.SubmitPrompt(context.Background(), "refactor NInfer model store and session preview", nil); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for streamer.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// Give worker defer a brief moment to emit final refined title and write meta.json.
	time.Sleep(40 * time.Millisecond)

	refinedTitle := rt.SessionTitle()
	if !strings.Contains(refinedTitle, "NInfer") {
		t.Fatalf("expected refined title to include NInfer from turn 2, got %q", refinedTitle)
	}

	// Explicit /rename must stick and survive subsequent turns.
	if err := rt.SubmitPrompt(context.Background(), "/rename Custom Debug Session", nil); err != nil {
		t.Fatal(err)
	}
	if got := rt.SessionTitle(); got != "Custom Debug Session" {
		t.Fatalf("SessionTitle after /rename = %q, want Custom Debug Session", got)
	}
	if meta1, mErr := sessions.ReadMeta(ses1Dir, codec); mErr != nil || meta1.Title != "Custom Debug Session" || meta1.TitleSource != "user" {
		t.Fatalf("expected encrypted meta.json with Custom Debug Session, got meta=%+v err=%v", meta1, mErr)
	}

	// /new starts an empty session (ses2ID); switching back while ses2ID has 0 turns must prune ses2Dir!
	ses2ID, err := rt.NewSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ses2Dir := filepath.Join(cwd, ".lostra", "sessions", ses2ID)
	if _, statErr := os.Stat(ses2Dir); statErr != nil {
		t.Fatalf("expected new session dir %s before switch, got %v", ses2Dir, statErr)
	}

	switchedState, err := rt.SwitchSession(context.Background(), ses1StorePath)
	if err != nil {
		t.Fatalf("SwitchSession: %v", err)
	}
	if rt.SessionID() != ses1ID || switchedState.Title != "Custom Debug Session" {
		t.Fatalf("unexpected switched runtime/state: sid=%s state=%+v", rt.SessionID(), switchedState)
	}
	if _, statErr := os.Stat(ses2Dir); !os.IsNotExist(statErr) {
		t.Fatalf("expected empty 0-turn session %s to be pruned on SwitchSession, statErr=%v", ses2Dir, statErr)
	}

	// Verify next prompt continues writing to ses1 after switching back.
	if err := rt.SubmitPrompt(context.Background(), "turn after switch", nil); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for streamer.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rt.SessionTitle() != "Custom Debug Session" {
		t.Fatalf("expected user-defined /rename title to persist after turn 3, got %q", rt.SessionTitle())
	}
	if meta1After, mErr := sessions.ReadMeta(ses1Dir, codec); mErr != nil || meta1After.TurnCount != 3 {
		t.Fatalf("expected turn count 3 in meta1 after switch+turn, got %+v err=%v", meta1After, mErr)
	}
}
