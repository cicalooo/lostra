package basalt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// StreamEvent is one incremental update from a streaming chat completion.
type StreamEvent struct {
	Kind      EventKind
	Text      string    // KindReasoning, KindContent
	ToolCall  *ToolCall // KindToolCall: a call whose arguments are complete
	ToolIndex int
	ToolName  string    // KindToolStart
	Progress  *Progress // KindProgress
}

// EventKind enumerates StreamEvent kinds.
type EventKind int

// Stream event kinds.
const (
	KindReasoning EventKind = iota + 1
	KindContent
	KindToolStart
	KindToolCall
	KindProgress
	KindKeepAlive
)

// Result is the assembled outcome of a chat completion.
type Result struct {
	Message Message // role assistant: content, reasoning, tool calls
	Finish  string  // stop | length | tool_calls
	Usage   Usage
	Timings *Timings
	TTFT    time.Duration // time to first reasoning/content/tool token
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent string  `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage          *Usage    `json:"usage"`
	Timings        *Timings  `json:"timings"`
	PromptProgress *Progress `json:"prompt_progress"`
	Error          *struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) wire(req ChatRequest) wireChatRequest {
	w := wireChatRequest{ChatRequest: req, Stream: true, ReturnProgress: true,
		StreamOptions: map[string]any{"include_usage": true}}
	if len(req.Tools) > 0 {
		w.ToolChoice = "auto"
	}
	if req.Effort != "" {
		kw := map[string]any{"thinking": req.Effort != EffortNone}
		if req.Effort != EffortNone {
			kw["reasoning_effort"] = req.Effort
		}
		w.ChatTemplateKwargs = kw
	}
	return w
}

// Stream runs a streaming chat completion, calling fn for each event (fn may be nil).
// Cancelling ctx closes the connection, which Basalt treats as an abort.
func (c *Client) Stream(ctx context.Context, req ChatRequest, fn func(StreamEvent)) (Result, error) {
	if fn == nil {
		fn = func(StreamEvent) {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	hreq, err := c.newRequest(ctx, http.MethodPost, "/v1/chat/completions", c.wire(req))
	if err != nil {
		return Result{}, err
	}
	hreq.Header.Set("Accept", "text/event-stream")
	if req.SessionID != "" {
		hreq.Header.Set("X-Session-Id", req.SessionID)
	}
	start := time.Now()
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return Result{}, wrapCtx(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return Result{}, parseAPIError(resp.StatusCode, data)
	}

	// Stall watchdog: any received event (including keep-alive comments) resets it.
	stall := c.StallTimeout
	if stall <= 0 {
		stall = 120 * time.Second
	}
	timer := time.AfterFunc(stall, func() { cancel(ErrStalled) })
	defer timer.Stop()

	var (
		res      Result
		content  strings.Builder
		reason   strings.Builder
		calls    = map[int]*ToolCall{}
		emitted  = map[int]bool{}
		current  = -1
		gotFirst bool
	)
	first := func() {
		if !gotFirst {
			gotFirst = true
			res.TTFT = time.Since(start)
		}
	}
	emit := func(i int) {
		if tc, ok := calls[i]; ok && !emitted[i] {
			emitted[i] = true
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d", i)
			}
			cp := *tc
			fn(StreamEvent{Kind: KindToolCall, ToolCall: &cp, ToolIndex: i})
		}
	}

	sr := newSSEReader(resp.Body)
	for {
		ev, err := sr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, wrapCtx(ctx, err)
		}
		timer.Reset(stall)
		if ev.Comment {
			fn(StreamEvent{Kind: KindKeepAlive})
			continue
		}
		data := strings.TrimSpace(string(ev.Data))
		if data == "[DONE]" {
			break
		}
		var ch chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return res, fmt.Errorf("basalt: bad chunk %q: %w", truncate(data, 200), err)
		}
		if ch.Error != nil {
			return res, &APIError{Type: ch.Error.Type, Code: ch.Error.Code, Message: ch.Error.Message,
				Kind: classify(0, ch.Error.Type, ch.Error.Code, ch.Error.Message)}
		}
		if ch.PromptProgress != nil {
			p := *ch.PromptProgress
			fn(StreamEvent{Kind: KindProgress, Progress: &p})
		}
		if ch.Usage != nil {
			res.Usage = *ch.Usage
		}
		if ch.Timings != nil {
			t := *ch.Timings
			res.Timings = &t
		}
		for _, choice := range ch.Choices {
			d := choice.Delta
			if d.ReasoningContent != "" {
				first()
				reason.WriteString(d.ReasoningContent)
				fn(StreamEvent{Kind: KindReasoning, Text: d.ReasoningContent})
			}
			if d.Content != nil && *d.Content != "" {
				first()
				content.WriteString(*d.Content)
				fn(StreamEvent{Kind: KindContent, Text: *d.Content})
			}
			for _, tc := range d.ToolCalls {
				first()
				cur, ok := calls[tc.Index]
				if !ok {
					// a new index means every earlier call is complete
					if current >= 0 && current != tc.Index {
						emit(current)
					}
					cur = &ToolCall{Type: "function"}
					calls[tc.Index] = cur
					current = tc.Index
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Function.Name != "" {
					cur.Function.Name += tc.Function.Name
					if !ok {
						fn(StreamEvent{Kind: KindToolStart, ToolIndex: tc.Index, ToolName: cur.Function.Name})
					}
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
			if choice.FinishReason != nil {
				res.Finish = *choice.FinishReason
			}
		}
	}
	if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil {
		return res, cause
	}

	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	res.Message = Message{Role: RoleAssistant, Text: content.String(), ReasoningContent: reason.String()}
	for _, i := range idx {
		tc := calls[i]
		if res.Finish != "tool_calls" && !json.Valid([]byte(tc.Function.Arguments)) {
			continue // cut off mid-call
		}
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", i)
		}
		emit(i)
		res.Message.ToolCalls = append(res.Message.ToolCalls, *tc)
	}
	return res, nil
}

func wrapCtx(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
