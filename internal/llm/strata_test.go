package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
)

func TestOpenAIClientStrataProgressTimingsXMLToolCallAndMultimodal(t *testing.T) {
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`data: {"progress":{"total":512,"cache":256,"processed":512,"time_ms":80},"choices":[]}` + "\n\n",
			`data: {"choices":[{"delta":{"reasoning_content":"Inspecting go.mod."},"finish_reason":null}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"<tool_call>\n{\"name\":\"read\",\"arguments\":{\"path\":\"go.mod\"}}\n</tool_call>"},"finish_reason":"stop"}],"timings":{"prompt_n":512,"prompt_per_second":1450.5,"predicted_n":42,"predicted_per_second":24.6,"cache_n":256,"draft_n":20,"draft_n_accepted":14},"usage":{"prompt_tokens":512,"completion_tokens":42}}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
		}
	}))
	defer srv.Close()

	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	client := NewOpenAIClient(srv.Client())
	res, err := client.StreamChat(context.Background(), StreamRequest{
		SessionID: "ses_strata",
		TurnID:    "trn_1",
		Provider: config.ProviderConfig{
			Kind:                 config.ProviderUnbiasedStrata,
			BaseURL:              srv.URL,
			ContextWindow:        131072,
			SupportsReasoning:    true,
			ReasoningEffortParam: "chat_template_kwargs",
		},
		Model:  "flash-next",
		Effort: config.EffortHigh,
		Messages: []Message{
			{
				Role:    "user",
				Content: "Inspect this diagram",
				Images: []ImageAttachment{
					{Path: "test_shapes.png", MIMEType: "image/png", Base64Data: "AQID"},
				},
			},
		},
	}, b)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	if _, ok := capturedBody["return_progress"]; !ok {
		t.Fatalf("expected return_progress in strata request body")
	}
	kwargs, ok := capturedBody["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("expected chat_template_kwargs map in strata request body, got %T (%v)", capturedBody["chat_template_kwargs"], capturedBody["chat_template_kwargs"])
	}
	if kwargs["reasoning_effort"] != "high" || kwargs["enable_thinking"] != true {
		t.Fatalf("unexpected chat_template_kwargs: %v", kwargs)
	}

	// Verify multimodal message was serialized as image_url data URI.
	msgs, _ := capturedBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	msg0, _ := msgs[0].(map[string]any)
	parts, _ := msg0["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected multipart user message (text + image_url), got %v", msg0["content"])
	}

	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "read" {
		t.Fatalf("expected XML fallback <tool_call> parsed into read tool call, got %+v", res.ToolCalls)
	}
	if strings.Contains(res.Text, "<tool_call>") {
		t.Fatalf("expected <tool_call> markup stripped from Text, got %q", res.Text)
	}

	var sawTelemetryWithMTP bool
	var sawToolCall bool
	for i := 0; i < 20; i++ {
		select {
		case env := <-sub.Events():
			switch env.Type {
			case event.TypeTelemetry:
				p, _ := event.DecodePayload[event.TelemetryPayload](env)
				if p.DraftOffered == 20 && p.DraftAccepted == 14 && p.CachedTokens == 256 {
					sawTelemetryWithMTP = true
				}
			case event.TypeToolCall:
				p, _ := event.DecodePayload[event.ToolCallPayload](env)
				if p.Name == "read" {
					sawToolCall = true
				}
			}
		default:
		}
	}
	if !sawTelemetryWithMTP {
		t.Fatalf("expected telemetry event with Strata draft_n/cache_n timings")
	}
	if !sawToolCall {
		t.Fatalf("expected emitted TypeToolCall from XML fallback parser")
	}
}

func TestBuildRequestBodySanitizesInvalidToolCallJSON(t *testing.T) {
	body, err := buildRequestBody(StreamRequest{
		Model: "flash-next",
		Messages: []Message{
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{
						ID:        "call_1",
						Name:      "write",
						Arguments: map[string]any{"_raw": `{"path":"foo.js","content":"unterminated`},
						RawArgs:   `{"path":"foo.js","content":"unterminated`,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("buildRequestBody: %v", err)
	}
	msgs := body["messages"].([]openAIReqMessage)
	gotArgs := msgs[0].ToolCalls[0].Function.Arguments
	if !json.Valid([]byte(gotArgs)) {
		t.Fatalf("expected sanitized valid JSON for tool_calls.function.arguments, got %q", gotArgs)
	}
}
