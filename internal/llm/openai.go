package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
)

var xmlToolCallRe = regexp.MustCompile(`(?s)<tool_call>\s*(\{.*?\})\s*</tool_call>`)

// OpenAIClient streams chat completions from strictly local OpenAI-compatible
// engines (UnbiasedStrata, llama.cpp, local OpenAI servers).
type OpenAIClient struct {
	httpClient *http.Client
}

// NewOpenAIClient creates an OpenAIClient with a streaming-safe transport
// (ResponseHeaderTimeout without a total body Timeout).
func NewOpenAIClient(httpClient *http.Client) *OpenAIClient {
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 180 * time.Second,
			},
		}
	}
	return &OpenAIClient{httpClient: httpClient}
}

type openAIReqMessage struct {
	Role       string              `json:"role"`
	Content    any                 `json:"content,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIReqToolCall `json:"tool_calls,omitempty"`
}

type openAIReqToolCall struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Function openAIReqFunction `json:"function"`
}

type openAIReqFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIReqTool struct {
	Type     string            `json:"type"`
	Function openAIToolDefFunc `json:"function"`
}

type openAIToolDefFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type sseChunk struct {
	Choices  []sseChoice `json:"choices"`
	Usage    *sseUsage   `json:"usage,omitempty"`
	Progress *struct {
		Total     int `json:"total"`
		Cache     int `json:"cache"`
		Processed int `json:"processed"`
		TimeMs    int `json:"time_ms"`
	} `json:"progress,omitempty"`
	Timings *struct {
		PromptN            int     `json:"prompt_n"`
		PromptMs           float64 `json:"prompt_ms"`
		PromptPerSecond    float64 `json:"prompt_per_second"`
		PredictedN         int     `json:"predicted_n"`
		PredictedMs        float64 `json:"predicted_ms"`
		PredictedPerSecond float64 `json:"predicted_per_second"`
		CacheN             int     `json:"cache_n"`
		DraftN             int     `json:"draft_n"`
		DraftNAccepted     int     `json:"draft_n_accepted"`
	} `json:"timings,omitempty"`
}

type sseChoice struct {
	Delta        sseDelta `json:"delta"`
	FinishReason *string  `json:"finish_reason"`
}

type sseDelta struct {
	Content          string             `json:"content"`
	ReasoningContent string             `json:"reasoning_content"`
	Reasoning        string             `json:"reasoning"`
	ToolCalls        []sseToolCallDelta `json:"tool_calls"`
}

type sseToolCallDelta struct {
	Index    int              `json:"index"`
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function sseToolFuncDelta `json:"function"`
}

type sseToolFuncDelta struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type sseUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

type pendingToolCall struct {
	id   string
	name string
	args strings.Builder
}

// StreamChat performs an async streaming request and emits thought_delta,
// thought_done, text_delta, tool_call, telemetry, and turn_done events to b.
func (c *OpenAIClient) StreamChat(ctx context.Context, req StreamRequest, b *bus.Bus) (StreamResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.Provider.BaseURL) == "" {
		return StreamResult{}, errors.New("llm: provider base_url is required")
	}

	bodyMap, err := buildRequestBody(req)
	if err != nil {
		return StreamResult{}, err
	}
	bodyBytes, err := json.Marshal(bodyMap)
	if err != nil {
		return StreamResult{}, fmt.Errorf("llm: marshal request: %w", err)
	}

	idleTimeout := 180 * time.Second
	if req.Provider.TimeoutMs > 0 {
		idleTimeout = time.Duration(req.Provider.TimeoutMs) * time.Millisecond
	}
	noProgressLimit := idleTimeout * 3
	if idleTimeout >= 30*time.Second && noProgressLimit > 5*time.Minute {
		noProgressLimit = 5 * time.Minute
	}
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var stalled atomic.Bool
	var stalledKeepalive atomic.Bool
	activityCh := make(chan struct{}, 1)
	progressCh := make(chan struct{}, 1)
	doneCh := make(chan struct{})
	defer close(doneCh)
	touchActivity := func() {
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}
	touchProgress := func() {
		touchActivity()
		select {
		case progressCh <- struct{}{}:
		default:
		}
	}
	drainReset := func(t *time.Timer, d time.Duration) {
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(d)
	}
	go func() {
		idleTimer := time.NewTimer(idleTimeout)
		defer idleTimer.Stop()
		progressTimer := time.NewTimer(noProgressLimit)
		defer progressTimer.Stop()
		for {
			select {
			case <-activityCh:
				drainReset(idleTimer, idleTimeout)
			case <-progressCh:
				drainReset(progressTimer, noProgressLimit)
			case <-idleTimer.C:
				stalled.Store(true)
				cancelReq()
				return
			case <-progressTimer.C:
				stalled.Store(true)
				stalledKeepalive.Store(true)
				cancelReq()
				return
			case <-doneCh:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	endpoint := strings.TrimRight(req.Provider.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return StreamResult{}, fmt.Errorf("llm: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range req.Provider.Headers {
		httpReq.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if stalled.Load() {
			return StreamResult{}, fmt.Errorf("llm: stream stalled (no engine headers/data for %s)", idleTimeout)
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			emitTurnDone(context.Background(), b, req, "cancelled", time.Since(start).Milliseconds())
			return StreamResult{FinishReason: "cancelled", DurationMs: time.Since(start).Milliseconds()}, context.Canceled
		}
		return StreamResult{}, fmt.Errorf("llm: request %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	touchProgress()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return StreamResult{}, fmt.Errorf("llm: upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var (
		thoughtBuf     strings.Builder
		textBuf        strings.Builder
		thoughtBlockID = event.NewID("thk")
		textBlockID    = event.NewID("txt")
		thoughtStarted time.Time
		thoughtEnded   bool
		firstTokenAt   time.Time
		lastTelemetry  time.Time
		finishReason   string
		usage          Usage
		toolAccum      = make(map[int]*pendingToolCall)
		thinkParser    thinkTagSplitter
		estTokens      int

		prefillProcessed int
		prefillTotal     int
		promptTPS        float64
		decodeTPS        float64
		draftOffered     int
		draftAccepted    int
	)

	emitThought := func(delta string) error {
		if delta == "" {
			return nil
		}
		if firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}
		if thoughtStarted.IsZero() {
			thoughtStarted = time.Now()
		}
		thoughtBuf.WriteString(delta)
		estTokens += estimateTokenChunk(delta)
		return publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeThoughtDelta, event.ThoughtDeltaPayload{
			BlockID: thoughtBlockID,
			Delta:   delta,
		})
	}

	finalizeThought := func() error {
		if thoughtStarted.IsZero() || thoughtEnded {
			return nil
		}
		thoughtEnded = true
		toks := max(1, estimateTokenCount(thoughtBuf.String()))
		return publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeThoughtDone, event.ThoughtDonePayload{
			BlockID:    thoughtBlockID,
			DurationMs: time.Since(thoughtStarted).Milliseconds(),
			TokenCount: toks,
		})
	}

	emitText := func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := finalizeThought(); err != nil {
			return err
		}
		if firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}
		textBuf.WriteString(delta)
		estTokens += estimateTokenChunk(delta)
		return publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeTextDelta, event.TextDeltaPayload{
			BlockID: textBlockID,
			Delta:   delta,
		})
	}

	maybeEmitTelemetry := func(force bool) error {
		now := time.Now()
		if !force && !lastTelemetry.IsZero() && now.Sub(lastTelemetry) < 150*time.Millisecond {
			return nil
		}
		lastTelemetry = now

		var ttftMs int64
		if !firstTokenAt.IsZero() {
			ttftMs = firstTokenAt.Sub(start).Milliseconds()
		}
		compTok := usage.CompletionTokens
		if compTok == 0 {
			compTok = estTokens
		}
		tps := decodeTPS
		if tps <= 0 {
			tps = computeTokensPerSec(compTok, firstTokenAt, now)
		}
		totalCtx := usage.PromptTokens + compTok
		var ctxPct float64
		if req.Provider.ContextWindow > 0 && totalCtx > 0 {
			ctxPct = float64(totalCtx) / float64(req.Provider.ContextWindow) * 100.0
		}

		pubCtx := ctx
		if force {
			pubCtx = context.Background()
		}
		return publishEvent(pubCtx, b, req.SessionID, req.TurnID, event.TypeTelemetry, event.TelemetryPayload{
			TTFTMs:             ttftMs,
			TokensPerSec:       tps,
			PromptTokensPerSec: promptTPS,
			PromptTokens:       usage.PromptTokens,
			CompletionTokens:   compTok,
			CachedTokens:       usage.CachedTokens,
			DraftOffered:       draftOffered,
			DraftAccepted:      draftAccepted,
			PrefillProcessed:   prefillProcessed,
			PrefillTotal:       prefillTotal,
			ContextWindow:      req.Provider.ContextWindow,
			ContextPercent:     ctxPct,
			Provider:           req.ProviderName,
			Model:              req.Model,
		})
	}

	sseErr := ParseSSEWithHeartbeat(reqCtx, resp.Body, func(raw []byte) error {
		var chunk sseChunk
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return fmt.Errorf("llm: decode SSE JSON chunk: %w", err)
		}
		if chunk.Progress != nil {
			prefillTotal = chunk.Progress.Total
			prefillProcessed = chunk.Progress.Processed
			if chunk.Progress.Cache > usage.CachedTokens {
				usage.CachedTokens = chunk.Progress.Cache
			}
			if chunk.Progress.Total > usage.PromptTokens {
				usage.PromptTokens = chunk.Progress.Total
			}
		}
		if chunk.Timings != nil {
			if chunk.Timings.PromptN > 0 {
				usage.PromptTokens = chunk.Timings.PromptN + chunk.Timings.CacheN
			}
			if chunk.Timings.CacheN > 0 {
				usage.CachedTokens = chunk.Timings.CacheN
			}
			if chunk.Timings.PredictedN > 0 {
				usage.CompletionTokens = chunk.Timings.PredictedN
			}
			if chunk.Timings.PromptPerSecond > 0 {
				promptTPS = chunk.Timings.PromptPerSecond
			}
			if chunk.Timings.PredictedPerSecond > 0 {
				decodeTPS = chunk.Timings.PredictedPerSecond
			}
			if chunk.Timings.DraftN > 0 {
				draftOffered = chunk.Timings.DraftN
				draftAccepted = chunk.Timings.DraftNAccepted
			}
		}
		if chunk.Usage != nil {
			if chunk.Usage.PromptTokens > 0 {
				usage.PromptTokens = chunk.Usage.PromptTokens
			}
			if chunk.Usage.CompletionTokens > 0 {
				usage.CompletionTokens = chunk.Usage.CompletionTokens
			}
			if chunk.Usage.PromptTokensDetails != nil {
				usage.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
		}

		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finishReason = *ch.FinishReason
			}
			reasoning := ch.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = ch.Delta.Reasoning
			}
			if reasoning != "" {
				if err := emitThought(reasoning); err != nil {
					return err
				}
			}
			if ch.Delta.Content != "" {
				tChunk, vChunk := thinkParser.Feed(ch.Delta.Content)
				if err := emitThought(tChunk); err != nil {
					return err
				}
				if err := emitText(vChunk); err != nil {
					return err
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				if firstTokenAt.IsZero() {
					firstTokenAt = time.Now()
				}
				entry, ok := toolAccum[tc.Index]
				if !ok {
					entry = &pendingToolCall{}
					toolAccum[tc.Index] = entry
				}
				if tc.ID != "" {
					entry.id = tc.ID
				}
				if tc.Function.Name != "" {
					entry.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					entry.args.WriteString(tc.Function.Arguments)
					estTokens += estimateTokenChunk(tc.Function.Arguments)
				}
			}
		}

		return maybeEmitTelemetry(chunk.Progress != nil)
	}, func(isKeepalive bool) {
		if isKeepalive {
			touchActivity()
			return
		}
		touchProgress()
	})

	if sseErr == nil {
		tTail, vTail := thinkParser.Flush()
		_ = emitThought(tTail)
		_ = emitText(vTail)
		_ = finalizeThought()
	}

	if stalled.Load() {
		if stalledKeepalive.Load() {
			return StreamResult{}, fmt.Errorf("llm: stream stalled (no engine progress for %s; only keepalives received)", noProgressLimit)
		}
		return StreamResult{}, fmt.Errorf("llm: stream stalled (no engine data or keepalive for %s)", idleTimeout)
	}
	if errors.Is(sseErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		_ = finalizeThought()
		dur := time.Since(start).Milliseconds()
		_ = maybeEmitTelemetry(true)
		emitTurnDone(context.Background(), b, req, "cancelled", dur)
		return StreamResult{
			Thought:      thoughtBuf.String(),
			Text:         textBuf.String(),
			FinishReason: "cancelled",
			Usage:        usage,
			DurationMs:   dur,
		}, context.Canceled
	}
	if sseErr != nil {
		return StreamResult{}, sseErr
	}

	// Emit accumulated structured tool calls, or fall back to raw <tool_call> XML tags.
	var completedCalls []ToolCall
	if len(toolAccum) > 0 {
		indices := make([]int, 0, len(toolAccum))
		for idx := range toolAccum {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			entry := toolAccum[idx]
			callID := entry.id
			if callID == "" {
				callID = event.NewID("call")
			}
			rawArgs := entry.args.String()
			argsMap := parseToolArgs(rawArgs)
			tc := ToolCall{
				ID:        callID,
				Name:      entry.name,
				Arguments: argsMap,
				RawArgs:   rawArgs,
			}
			completedCalls = append(completedCalls, tc)
			if err := publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
				CallID:   callID,
				Name:     entry.name,
				Args:     argsMap,
				ReadOnly: isReadOnlyTool(entry.name),
			}); err != nil {
				return StreamResult{}, err
			}
		}
	} else if parsedFallback := extractXMLToolCalls(textBuf.String()); len(parsedFallback) > 0 {
		for _, tc := range parsedFallback {
			completedCalls = append(completedCalls, tc)
			if err := publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeToolCall, event.ToolCallPayload{
				CallID:   tc.ID,
				Name:     tc.Name,
				Args:     tc.Arguments,
				ReadOnly: isReadOnlyTool(tc.Name),
			}); err != nil {
				return StreamResult{}, err
			}
		}
	}

	if len(completedCalls) > 0 {
		finishReason = "tool_calls"
	} else if finishReason == "" {
		finishReason = "stop"
	}

	dur := time.Since(start).Milliseconds()
	_ = maybeEmitTelemetry(true)
	emitTurnDone(ctx, b, req, finishReason, dur)

	var ttftMs int64
	if !firstTokenAt.IsZero() {
		ttftMs = firstTokenAt.Sub(start).Milliseconds()
	}
	compTok := usage.CompletionTokens
	if compTok == 0 {
		compTok = estTokens
	}
	usage.CompletionTokens = compTok

	finalTPS := decodeTPS
	if finalTPS <= 0 {
		finalTPS = computeTokensPerSec(compTok, firstTokenAt, time.Now())
	}

	finalText := textBuf.String()
	if len(completedCalls) > 0 && len(toolAccum) == 0 {
		finalText = strings.TrimSpace(xmlToolCallRe.ReplaceAllString(finalText, ""))
	}

	return StreamResult{
		Thought:            thoughtBuf.String(),
		Text:               finalText,
		ToolCalls:          completedCalls,
		FinishReason:       finishReason,
		Usage:              usage,
		TTFTMs:             ttftMs,
		DurationMs:         dur,
		TokensPerSec:       finalTPS,
		PromptTokensPerSec: promptTPS,
		DraftOffered:       draftOffered,
		DraftAccepted:      draftAccepted,
	}, nil
}

func buildRequestBody(req StreamRequest) (map[string]any, error) {
	msgs := make([]openAIReqMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		var contentVal any = m.Content
		if len(m.Images) > 0 {
			parts := make([]map[string]any, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": fmt.Sprintf("data:%s;base64,%s", img.MIMEType, img.Base64Data),
					},
				})
			}
			contentVal = parts
		}

		om := openAIReqMessage{
			Role:       m.Role,
			Content:    contentVal,
			ToolCallID: m.ToolCallID,
		}
		for _, tc := range m.ToolCalls {
			raw := tc.RawArgs
			if raw == "" || !json.Valid([]byte(raw)) {
				if tc.Arguments != nil {
					if _, hasRawErr := tc.Arguments["_raw"]; !hasRawErr {
						if b, mErr := json.Marshal(tc.Arguments); mErr == nil {
							raw = string(b)
						}
					}
				}
				if raw == "" || !json.Valid([]byte(raw)) {
					raw = `{"_invalid_json":true}`
				}
			}
			om.ToolCalls = append(om.ToolCalls, openAIReqToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: openAIReqFunction{
					Name:      tc.Name,
					Arguments: raw,
				},
			})
		}
		msgs = append(msgs, om)
	}

	body := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   true,
		"stream_options": map[string]any{
			"include_usage": true,
		},
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature >= 0 {
		body["temperature"] = req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]openAIReqTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, openAIReqTool{
				Type: "function",
				Function: openAIToolDefFunc{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
		body["tools"] = tools
	}

	if req.Provider.Kind == config.ProviderUnbiasedStrata || req.Provider.Kind == config.ProviderLlamaCpp {
		body["return_progress"] = true
		body["timings_per_token"] = true
		if req.Provider.SupportsReasoning {
			effortStr := string(req.Effort)
			if effortStr == "" {
				effortStr = string(config.EffortMedium)
			}
			body["chat_template_kwargs"] = map[string]any{
				"reasoning_effort": effortStr,
				"enable_thinking":  req.Effort != config.EffortOff,
			}
		}
	}

	if req.Provider.SupportsReasoning && req.Effort != "" {
		param := req.Provider.ReasoningEffortParam
		if param == "" {
			param = "reasoning_effort"
		}
		if param != "chat_template_kwargs" {
			if req.Effort == config.EffortOff {
				body[param] = "none"
			} else {
				body[param] = string(req.Effort)
			}
		}
	}
	return body, nil
}

func extractXMLToolCalls(content string) []ToolCall {
	matches := xmlToolCallRe.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}
	var calls []ToolCall
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		var raw struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal([]byte(m[1]), &raw); err != nil || strings.TrimSpace(raw.Name) == "" {
			continue
		}
		rawArgs, _ := json.Marshal(raw.Arguments)
		calls = append(calls, ToolCall{
			ID:        event.NewID("call"),
			Name:      raw.Name,
			Arguments: raw.Arguments,
			RawArgs:   string(rawArgs),
		})
	}
	return calls
}

func publishEvent(ctx context.Context, b *bus.Bus, sessionID, turnID string, typ event.Type, payload any) error {
	if b == nil {
		return nil
	}
	env, err := event.NewEnvelope(sessionID, turnID, typ, payload)
	if err != nil {
		return err
	}
	_, err = b.Publish(ctx, env)
	return err
}

func emitTurnDone(ctx context.Context, b *bus.Bus, req StreamRequest, reason string, durationMs int64) {
	_ = publishEvent(ctx, b, req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: reason,
		DurationMs:   durationMs,
	})
}

func parseToolArgs(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return map[string]any{"_raw": raw}
	}
	return out
}

func isReadOnlyTool(name string) bool {
	switch name {
	case "read", "glob", "rg", "ast_search", "explore":
		return true
	default:
		return false
	}
}

func estimateTokenChunk(s string) int {
	if s == "" {
		return 0
	}
	n := utf8.RuneCountInString(s)
	return max(1, (n+3)/4)
}

func estimateTokenCount(s string) int {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return 0
	}
	return max(1, (n+3)/4)
}

func computeTokensPerSec(tokens int, firstTokenAt, now time.Time) float64 {
	if tokens <= 0 || firstTokenAt.IsZero() {
		return 0
	}
	elapsed := now.Sub(firstTokenAt).Seconds()
	if elapsed < 0.001 {
		elapsed = 0.001
	}
	return float64(tokens) / elapsed
}

// thinkTagSplitter separates inline <think>...</think> blocks from visible
// assistant content even when tags span chunk boundaries.
type thinkTagSplitter struct {
	inThink bool
	pending string
}

const (
	openThinkTag  = "<think>"
	closeThinkTag = "</think>"
)

func (t *thinkTagSplitter) Feed(chunk string) (thought, visible string) {
	if chunk == "" {
		return "", ""
	}
	buf := t.pending + chunk
	t.pending = ""

	var th, vis strings.Builder
	for len(buf) > 0 {
		if t.inThink {
			idx := strings.Index(buf, closeThinkTag)
			if idx >= 0 {
				th.WriteString(buf[:idx])
				buf = buf[idx+len(closeThinkTag):]
				t.inThink = false
				continue
			}
			keep := suffixPrefixLen(buf, closeThinkTag)
			th.WriteString(buf[:len(buf)-keep])
			t.pending = buf[len(buf)-keep:]
			break
		}

		idx := strings.Index(buf, openThinkTag)
		if idx >= 0 {
			vis.WriteString(buf[:idx])
			buf = buf[idx+len(openThinkTag):]
			t.inThink = true
			continue
		}
		keep := suffixPrefixLen(buf, openThinkTag)
		vis.WriteString(buf[:len(buf)-keep])
		t.pending = buf[len(buf)-keep:]
		break
	}
	return th.String(), vis.String()
}

func (t *thinkTagSplitter) Flush() (thought, visible string) {
	rem := t.pending
	t.pending = ""
	if rem == "" {
		return "", ""
	}
	if t.inThink {
		return rem, ""
	}
	return "", rem
}

func suffixPrefixLen(s, tag string) int {
	maxLen := min(len(s), len(tag)-1)
	for k := maxLen; k > 0; k-- {
		if strings.HasSuffix(s, tag[:k]) {
			return k
		}
	}
	return 0
}
