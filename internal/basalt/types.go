// Package basalt is a typed client for the Basalt inference server (`basalt serve`).
//
// It speaks Basalt's OpenAI-compatible dialect directly: reasoning arrives as
// delta.reasoning_content, tool calls stream by index, prompt_progress and
// timings ride on chunks, and errors come back as {"error":{...}} bodies.
package basalt

import "encoding/json"

// Role values for Message.Role.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Message is one chat message. Content is either a plain string (Text) or a
// list of parts (Parts) when media is attached.
type Message struct {
	Role             string     `json:"role"`
	Text             string     `json:"-"`
	Parts            []Part     `json:"-"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Name             string     `json:"name,omitempty"`
}

// MarshalJSON encodes content as a string or a part list.
func (m Message) MarshalJSON() ([]byte, error) {
	type alias Message
	out := struct {
		alias
		Content any `json:"content"`
	}{alias: alias(m)}
	switch {
	case len(m.Parts) > 0:
		out.Content = m.Parts
	case m.Text == "" && len(m.ToolCalls) > 0:
		out.Content = nil
	default:
		out.Content = m.Text
	}
	return json.Marshal(out)
}

// UnmarshalJSON accepts string or part-list content.
func (m *Message) UnmarshalJSON(b []byte) error {
	type alias Message
	var in struct {
		alias
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	*m = Message(in.alias)
	if len(in.Content) == 0 || string(in.Content) == "null" {
		return nil
	}
	if in.Content[0] == '"' {
		return json.Unmarshal(in.Content, &m.Text)
	}
	return json.Unmarshal(in.Content, &m.Parts)
}

// Part is one content part: text, image_url or video_url.
type Part struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *MediaURL `json:"image_url,omitempty"`
	VideoURL *MediaURL `json:"video_url,omitempty"`
}

// MediaURL carries a data: or http(s) URL plus optional video sampling.
type MediaURL struct {
	URL       string  `json:"url"`
	FPS       float64 `json:"fps,omitempty"`
	MaxFrames int     `json:"max_frames,omitempty"`
}

// TextPart is a convenience constructor.
func TextPart(s string) Part { return Part{Type: "text", Text: s} }

// ToolCall is a function call requested by the model.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names a tool and its JSON arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is a tool definition offered to the model.
type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a tool's schema.
type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Effort values accepted by Basalt's reasoning_effort.
const (
	EffortNone   = "none"
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortXHigh  = "xhigh"
	EffortMax    = "max"
)

// Efforts lists reasoning efforts in cycle order.
var Efforts = []string{EffortNone, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}

// Sampling holds optional sampling parameters (nil = server default).
type Sampling struct {
	Temperature       *float64 `json:"temperature,omitempty"`
	TopP              *float64 `json:"top_p,omitempty"`
	TopK              *int     `json:"top_k,omitempty"`
	MinP              *float64 `json:"min_p,omitempty"`
	PresencePenalty   *float64 `json:"presence_penalty,omitempty"`
	RepetitionPenalty *float64 `json:"repetition_penalty,omitempty"`
	Seed              *int64   `json:"seed,omitempty"`
}

// ChatRequest is a /v1/chat/completions request.
type ChatRequest struct {
	Model     string    `json:"model,omitempty"`
	Messages  []Message `json:"messages"`
	Tools     []Tool    `json:"tools,omitempty"`
	MaxTokens int       `json:"max_tokens,omitempty"`
	// Effort is the reasoning effort; "none" turns thinking off. Empty = model default.
	Effort string `json:"-"`
	// ReasoningBudget caps the thinking tokens of this request (0 = no cap):
	// past it Basalt closes the thinking and the model answers.
	ReasoningBudget int    `json:"reasoning_budget_tokens,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	Sampling
}

type wireChatRequest struct {
	ChatRequest
	Stream             bool           `json:"stream"`
	StreamOptions      map[string]any `json:"stream_options,omitempty"`
	ReturnProgress     bool           `json:"return_progress,omitempty"`
	ToolChoice         string         `json:"tool_choice,omitempty"`
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
}

// Usage counts tokens for a finished request.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	Details          struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// Timings is llama.cpp-style timing info Basalt attaches to the final chunk.
type Timings struct {
	CacheN             int     `json:"cache_n"`
	PromptN            int     `json:"prompt_n"`
	PromptMS           float64 `json:"prompt_ms"`
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedN         int     `json:"predicted_n"`
	PredictedMS        float64 `json:"predicted_ms"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
	DraftN             int     `json:"draft_n"`
	DraftNAccepted     int     `json:"draft_n_accepted"`
}

// AcceptRate is the speculative draft acceptance ratio (0..1), or -1 if no drafting ran.
func (t Timings) AcceptRate() float64 {
	if t.DraftN == 0 {
		return -1
	}
	return float64(t.DraftNAccepted) / float64(t.DraftN)
}

// Progress is a prompt_progress report while the prompt is read.
type Progress struct {
	Total     int     `json:"total"`
	Cache     int     `json:"cache"`
	Processed int     `json:"processed"`
	TimeMS    float64 `json:"time_ms"`
}

// Model is one /v1/models entry.
type Model struct {
	ID          string `json:"id"`
	MaxModelLen int    `json:"max_model_len"`
	Status      struct {
		Value string `json:"value"`
	} `json:"status"`
	Asleep       bool `json:"asleep"`
	Architecture struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
}

// Loaded reports whether the model's weights are ready.
func (m Model) Loaded() bool { return m.Status.Value == "loaded" }

// Accepts reports whether the model takes the given input modality (text, image, video).
func (m Model) Accepts(modality string) bool {
	for _, x := range m.Architecture.InputModalities {
		if x == modality {
			return true
		}
	}
	return false
}

// Health is the /health body.
type Health struct {
	Status     string   `json:"status"`
	MaxContext int      `json:"max_context"`
	Model      string   `json:"model"`
	Images     bool     `json:"images"`
	Loaded     bool     `json:"loaded"`
	Loading    bool     `json:"loading"`
	Percent    *float64 `json:"percent"`
	APIKey     bool     `json:"api_key"`
}
