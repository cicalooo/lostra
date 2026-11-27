// Package llm implements async local OpenAI-compatible & UnbiasedStrata SSE
// streaming clients that emit incremental thought, text, tool-call, and
// hardware/throughput telemetry events into the runtime event bus.
package llm

import (
	"context"

	"lostra/internal/bus"
	"lostra/internal/config"
)

// ImageAttachment carries a local workspace image encoded for multimodal
// local vision projectors (e.g., UnbiasedStrata mtmd).
type ImageAttachment struct {
	Path       string `json:"path"`
	MIMEType   string `json:"mime_type"`
	Base64Data string `json:"base64_data"`
}

// Message represents a single OpenAI-compatible chat message.
type Message struct {
	Role       string            `json:"role"`
	Content    string            `json:"content,omitempty"`
	Images     []ImageAttachment `json:"images,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall        `json:"tool_calls,omitempty"`
}

// ToolDefinition declares a function tool available to the model.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolCall represents a completed function tool call accumulated from SSE chunks.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	RawArgs   string         `json:"raw_arguments,omitempty"`
}

// Usage captures prompt, completion, and prompt-cache token counts.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

// StreamRequest configures a single streaming completion turn.
type StreamRequest struct {
	SessionID    string
	TurnID       string
	Provider     config.ProviderConfig
	ProviderName string
	Model        string
	Effort       config.EffortLevel
	MaxTokens    int
	Temperature  float64
	Messages     []Message
	Tools        []ToolDefinition
}

// StreamResult summarizes a completed streaming turn.
type StreamResult struct {
	Thought            string
	Text               string
	ToolCalls          []ToolCall
	FinishReason       string
	Usage              Usage
	TTFTMs             int64
	DurationMs         int64
	TokensPerSec       float64
	PromptTokensPerSec float64
	DraftOffered       int
	DraftAccepted      int
}

// Streamer executes an async streaming chat completion and publishes deltas
// and telemetry onto the event bus.
type Streamer interface {
	StreamChat(ctx context.Context, req StreamRequest, b *bus.Bus) (StreamResult, error)
}
