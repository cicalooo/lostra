package basalt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to one Basalt server.
type Client struct {
	BaseURL string
	APIKey  string
	// StallTimeout ends a stream when no bytes (including keep-alives) arrive for this long.
	StallTimeout time.Duration
	HTTP         *http.Client
}

// New returns a client for baseURL (e.g. http://127.0.0.1:8080).
func New(baseURL string) *Client {
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		StallTimeout: 120 * time.Second,
		HTTP:         &http.Client{},
	}
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	return req, nil
}

// do sends a JSON request and decodes a JSON reply into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("basalt %s %s: decode: %w", method, path, err)
	}
	return nil
}

// Health returns /health. A 503 "starting" reply is returned as Health{Status:"starting"} with nil error.
func (c *Client) Health(ctx context.Context) (Health, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return Health{}, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Health{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var h Health
	_ = json.Unmarshal(data, &h)
	if resp.StatusCode == http.StatusServiceUnavailable && h.Status == "starting" {
		return h, nil
	}
	if resp.StatusCode >= 300 {
		return h, parseAPIError(resp.StatusCode, data)
	}
	return h, nil
}

// Models returns /v1/models.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var out struct {
		Data []Model `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/models", nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// FindModel returns the model with id alias, or the first model when alias is empty.
func (c *Client) FindModel(ctx context.Context, alias string) (Model, error) {
	ms, err := c.Models(ctx)
	if err != nil {
		return Model{}, err
	}
	for _, m := range ms {
		if alias == "" || m.ID == alias {
			return m, nil
		}
	}
	return Model{}, fmt.Errorf("model %q not served (have %d models): %w", alias, len(ms), ErrNotFound)
}

// Tokenize counts tokens for content via /tokenize.
func (c *Client) Tokenize(ctx context.Context, content string) (int, error) {
	var out struct {
		Tokens []int `json:"tokens"`
	}
	if err := c.do(ctx, http.MethodPost, "/tokenize", map[string]any{"content": content, "parse_special": false}, &out); err != nil {
		return 0, err
	}
	return len(out.Tokens), nil
}

// AnswerNow asks the running request in session to stop thinking and answer.
func (c *Client) AnswerNow(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodPost, "/v1/answer_now", map[string]any{"session_id": sessionID}, nil)
}

// Sleep parks the engine (frees VRAM); Wake reloads it.
func (c *Client) Sleep(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/sleep", map[string]any{}, nil)
}

// Wake brings a sleeping engine back.
func (c *Client) Wake(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/wake", map[string]any{}, nil)
}

// Metrics fetches the JSON /metrics snapshot.
func (c *Client) Metrics(ctx context.Context) (Snapshot, error) {
	var s Snapshot
	err := c.do(ctx, http.MethodGet, "/metrics", nil, &s)
	return s, err
}

// ServerStatus is the subset of /v1/status lostra uses.
type ServerStatus struct {
	Loaded      bool `json:"loaded"`
	Asleep      bool `json:"asleep"`
	Concurrency struct {
		Serving int `json:"serving"`
		Running int `json:"running"`
		Queued  int `json:"queued"`
	} `json:"concurrency"`
}

// Status returns /v1/status.
func (c *Client) Status(ctx context.Context) (ServerStatus, error) {
	var out ServerStatus
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, &out)
	return out, err
}
