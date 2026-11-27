package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/state"
)

type chunkedReader struct {
	data  []byte
	pos   int
	chunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := min(len(p), c.chunk)
	n = min(n, len(c.data)-c.pos)
	copy(p, c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

func TestParseSSESplitUTF8AndJSON(t *testing.T) {
	// Include multi-byte UTF-8 emojis and Japanese text split across 5-byte reads.
	rawSSE := strings.Join([]string{
		": keepalive comment",
		`data: {"choices":[{"delta":{"content":"Hello 🚀 "}}]}`,
		"",
		`data: {"choices":[{"delta":{"content":"日本語テスト"}}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	reader := &chunkedReader{data: []byte(rawSSE), chunk: 5}
	var chunks []string
	err := ParseSSE(context.Background(), reader, func(data []byte) error {
		chunks = append(chunks, string(data))
		return nil
	})
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("got %d SSE chunks, want 2: %v", len(chunks), chunks)
	}
	if !strings.Contains(chunks[0], "🚀") || !strings.Contains(chunks[1], "日本語テスト") {
		t.Fatalf("UTF-8 mismatch in chunks: %v", chunks)
	}
}

func TestOpenAIClientReasoningThinkTagsToolCallsAndTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		events := []string{
			`{"choices":[{"delta":{"reasoning_content":"Step 1. "}}]}`,
			`{"choices":[{"delta":{"reasoning":"Step 2."}}]}`,
			`{"choices":[{"delta":{"content":"<thi"}}]}`,
			`{"choices":[{"delta":{"content":"nk>hidden thought</th"}}]}`,
			`{"choices":[{"delta":{"content":"ink>Visible reply 🚀"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_99","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"SPEC.md\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":45,"prompt_tokens_details":{"cached_tokens":80}}}`,
		}
		for _, ev := range events {
			time.Sleep(5 * time.Millisecond)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	client := NewOpenAIClient(srv.Client())
	res, err := client.StreamChat(context.Background(), StreamRequest{
		SessionID:    "ses_llm",
		TurnID:       "trn_1",
		ProviderName: "local-llama",
		Provider: config.ProviderConfig{
			Kind:                 config.ProviderUnbiasedStrata,
			BaseURL:              srv.URL + "/v1",
			ContextWindow:        32768,
			SupportsReasoning:    true,
			ReasoningEffortParam: "reasoning_effort",
		},
		Model:    "qwen3",
		Effort:   config.EffortHigh,
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, b)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	if res.Thought != "Step 1. Step 2.hidden thought" {
		t.Fatalf("Thought = %q", res.Thought)
	}
	if res.Text != "Visible reply 🚀" {
		t.Fatalf("Text = %q", res.Text)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "read" || res.ToolCalls[0].Arguments["path"] != "SPEC.md" {
		t.Fatalf("unexpected ToolCalls: %+v", res.ToolCalls)
	}
	if res.Usage.PromptTokens != 120 || res.Usage.CompletionTokens != 45 || res.Usage.CachedTokens != 80 {
		t.Fatalf("unexpected Usage: %+v", res.Usage)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", res.FinishReason)
	}

	st := state.NewSessionState()
	drain := true
	for drain {
		select {
		case env := <-sub.Events():
			if err := st.Apply(env); err != nil {
				t.Fatalf("Apply(%s): %v", env.Type, err)
			}
		default:
			drain = false
		}
	}
	if st.Telemetry.PromptTokens != 120 || st.Telemetry.CompletionTokens != 45 || st.Telemetry.TTFTMs < 0 {
		t.Fatalf("unexpected state Telemetry: %+v", st.Telemetry)
	}
}

func TestOpenAIClientCancelMidStream(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	b := bus.New()
	defer b.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	client := NewOpenAIClient(srv.Client())
	res, err := client.StreamChat(ctx, StreamRequest{
		SessionID: "ses_cancel",
		TurnID:    "trn_1",
		Provider: config.ProviderConfig{
			Kind:          config.ProviderLlamaCpp,
			BaseURL:       srv.URL,
			ContextWindow: 32768,
		},
		Model: "test",
	}, b)
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if res.FinishReason != "cancelled" {
		t.Fatalf("FinishReason = %q, want cancelled", res.FinishReason)
	}
}

func TestStreamChatIdleStallTimeoutAndKeepalive(t *testing.T) {
	// 1. Silent stall after headers must abort with stall error instead of hanging.
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer stalledSrv.Close()

	client := NewOpenAIClient(stalledSrv.Client())
	_, err := client.StreamChat(context.Background(), StreamRequest{
		SessionID: "ses_stall",
		TurnID:    "trn_1",
		Provider: config.ProviderConfig{
			Kind:          config.ProviderLlamaCpp,
			BaseURL:       stalledSrv.URL,
			ContextWindow: 32768,
			TimeoutMs:     120,
		},
		Model: "test",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "stream stalled") {
		t.Fatalf("expected stream stalled error, got %v", err)
	}

	// 2. Periodic SSE keepalive comments (: ping) keep the idle timer alive during prefill.
	keepaliveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 4; i++ {
			_, _ = fmt.Fprint(w, ": ping\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"alive\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer keepaliveSrv.Close()

	res, err := client.StreamChat(context.Background(), StreamRequest{
		SessionID: "ses_keepalive",
		TurnID:    "trn_2",
		Provider: config.ProviderConfig{
			Kind:          config.ProviderLlamaCpp,
			BaseURL:       keepaliveSrv.URL,
			ContextWindow: 32768,
			TimeoutMs:     130,
		},
		Model: "test",
	}, nil)
	if err != nil {
		t.Fatalf("expected keepalive stream to succeed, got %v", err)
	}
	if res.Text != "alive" {
		t.Fatalf("Text = %q, want alive", res.Text)
	}
}

func TestStreamChatKeepaliveOnlyStallAborts(t *testing.T) {
	pingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for {
			_, _ = fmt.Fprint(w, ": ping\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}))
	defer pingSrv.Close()

	client := NewOpenAIClient(pingSrv.Client())
	start := time.Now()
	_, err := client.StreamChat(context.Background(), StreamRequest{
		SessionID: "ses_ping_stall",
		TurnID:    "trn_ping_stall",
		Provider: config.ProviderConfig{
			Kind:          config.ProviderLlamaCpp,
			BaseURL:       pingSrv.URL,
			ContextWindow: 32768,
			TimeoutMs:     100,
		},
		Model: "test",
	}, nil)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "no engine progress") || !strings.Contains(err.Error(), "keepalives") {
		t.Fatalf("expected keepalive-only no-progress stall error, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("expected stall abort within 1s, took %s", elapsed)
	}
}
