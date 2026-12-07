package basalt_test

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/testutil/fakebasalt"
)

func TestStreamReasoningContentAndUsage(t *testing.T) {
	srv := fakebasalt.New(fakebasalt.Turn{Reasoning: "let me think about it", Content: "Hello there, friend."})
	defer srv.Close()
	c := basalt.New(srv.URL)
	var reasoning, content string
	var progress int
	res, err := c.Stream(context.Background(), basalt.ChatRequest{
		Messages: []basalt.Message{{Role: "user", Text: "hi"}}, Effort: basalt.EffortHigh, SessionID: "ses_1",
	}, func(ev basalt.StreamEvent) {
		switch ev.Kind {
		case basalt.KindReasoning:
			reasoning += ev.Text
		case basalt.KindContent:
			content += ev.Text
		case basalt.KindProgress:
			progress++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if reasoning != "let me think about it" || content != "Hello there, friend." {
		t.Fatalf("got reasoning=%q content=%q", reasoning, content)
	}
	if res.Message.Text != content || res.Message.ReasoningContent != reasoning {
		t.Fatalf("result mismatch: %+v", res.Message)
	}
	if res.Finish != "stop" || res.Usage.PromptTokens == 0 || res.Timings == nil || progress == 0 {
		t.Fatalf("finish=%q usage=%+v timings=%v progress=%d", res.Finish, res.Usage, res.Timings, progress)
	}
	if r := res.Timings.AcceptRate(); r != 0.6 {
		t.Fatalf("accept rate %v", r)
	}
	req := srv.LastRequest()
	kw, _ := req["chat_template_kwargs"].(map[string]any)
	if kw["thinking"] != true || kw["reasoning_effort"] != "high" || req["session_id"] != "ses_1" || req["stream"] != true {
		t.Fatalf("request: %v", req)
	}
}

func TestStreamParallelToolCallsEmitEarly(t *testing.T) {
	srv := fakebasalt.New(fakebasalt.Turn{Calls: []fakebasalt.Call{
		{Name: "read", Args: `{"path":"a.go"}`},
		{Name: "glob", Args: `{"pattern":"**/*.go"}`},
	}})
	defer srv.Close()
	var order []string
	res, err := basalt.New(srv.URL).Stream(context.Background(), basalt.ChatRequest{
		Messages: []basalt.Message{{Role: "user", Text: "go"}},
	}, func(ev basalt.StreamEvent) {
		if ev.Kind == basalt.KindToolCall {
			order = append(order, ev.ToolCall.Function.Name+ev.ToolCall.Function.Arguments)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Finish != "tool_calls" || len(res.Message.ToolCalls) != 2 {
		t.Fatalf("got %+v", res)
	}
	want := []string{`read{"path":"a.go"}`, `glob{"pattern":"**/*.go"}`}
	if len(order) != 2 || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("emitted %v", order)
	}
	if res.Message.ToolCalls[0].ID != "call_0" {
		t.Fatalf("id %q", res.Message.ToolCalls[0].ID)
	}
}

func TestStreamErrors(t *testing.T) {
	srv := fakebasalt.New(
		fakebasalt.Turn{Status: 400, Error: "request exceeds the context window: prompt (99 tokens) + max tokens (1) exceeds the context (64)"},
		fakebasalt.Turn{Content: "partial", Error: "CUDA error"},
	)
	defer srv.Close()
	c := basalt.New(srv.URL)
	req := basalt.ChatRequest{Messages: []basalt.Message{{Role: "user", Text: "x"}}}
	if _, err := c.Stream(context.Background(), req, nil); !errors.Is(err, basalt.ErrContextOverflow) {
		t.Fatalf("want overflow, got %v", err)
	}
	if _, err := c.Stream(context.Background(), req, nil); !errors.Is(err, basalt.ErrServer) {
		t.Fatalf("want server error, got %v", err)
	}
}

func TestStreamStallAndCancel(t *testing.T) {
	srv := fakebasalt.New(fakebasalt.Turn{Hang: true})
	defer srv.Close()
	c := basalt.New(srv.URL)
	c.StallTimeout = 150 * time.Millisecond
	req := basalt.ChatRequest{Messages: []basalt.Message{{Role: "user", Text: "x"}}}
	if _, err := c.Stream(context.Background(), req, nil); !errors.Is(err, basalt.ErrStalled) {
		t.Fatalf("want stall, got %v", err)
	}
	c.StallTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Stream(ctx, req, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
}

func TestModelsAndTokenize(t *testing.T) {
	srv := fakebasalt.New()
	defer srv.Close()
	c := basalt.New(srv.URL)
	m, err := c.FindModel(context.Background(), "fake-model")
	if err != nil || !m.Loaded() || m.MaxModelLen != 32768 || !m.Accepts("video") {
		t.Fatalf("model %+v err %v", m, err)
	}
	if _, err := c.FindModel(context.Background(), "nope"); !errors.Is(err, basalt.ErrNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	n, err := c.Tokenize(context.Background(), "12345678")
	if err != nil || n != 2 {
		t.Fatalf("tokenize %d %v", n, err)
	}
}

func TestMessageJSON(t *testing.T) {
	m := basalt.Message{Role: "user", Parts: []basalt.Part{basalt.TextPart("hi"),
		{Type: "image_url", ImageURL: &basalt.MediaURL{URL: "data:image/png;base64,AA"}}}}
	b, err := m.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var back basalt.Message
	if err := back.UnmarshalJSON(b); err != nil || len(back.Parts) != 2 || back.Parts[1].ImageURL.URL == "" {
		t.Fatalf("roundtrip %s → %+v (%v)", b, back, err)
	}
	b, _ = basalt.Message{Role: "assistant", ToolCalls: []basalt.ToolCall{{ID: "1"}}}.MarshalJSON()
	if want := `"content":null`; !strings.Contains(string(b), want) {
		t.Fatalf("tool-call message %s lacks %s", b, want)
	}
}

func TestParsePackHeader(t *testing.T) {
	names := []string{"dense", "hc8", "vision/mmproj"}
	buf := make([]byte, 64+128*len(names))
	copy(buf, "BASALTMF")
	binary.LittleEndian.PutUint32(buf[8:], 2)
	binary.LittleEndian.PutUint32(buf[12:], uint32(len(names)))
	binary.LittleEndian.PutUint64(buf[16:], 1<<30)
	for i, n := range names {
		off := 64 + 128*i
		copy(buf[off:], n)
		binary.LittleEndian.PutUint64(buf[off+64:], uint64(i*100))
		binary.LittleEndian.PutUint64(buf[off+72:], 42)
	}
	h, err := basalt.ParsePackHeader(buf)
	if err != nil || len(h.Sections) != 3 || !h.Has("hc8") || h.Sections[2].Offset != 200 || h.FileBytes != 1<<30 {
		t.Fatalf("%+v %v", h, err)
	}
	if _, err := basalt.ParsePackHeader(buf[:100]); err == nil {
		t.Fatal("want truncation error")
	}
	buf[0] = 'X'
	if _, err := basalt.ParsePackHeader(buf); err == nil {
		t.Fatal("want magic error")
	}
}
