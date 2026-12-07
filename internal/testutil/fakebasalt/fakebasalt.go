// Package fakebasalt is an httptest server that speaks Basalt's streaming
// dialect from scripted turns, for unit tests that need no GPU or Python.
package fakebasalt

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"
)

// Call is a scripted tool call.
type Call struct {
	Name string
	Args string // JSON
}

// Turn scripts one /v1/chat/completions reply.
type Turn struct {
	Reasoning string
	Content   string
	Calls     []Call
	Finish    string        // default stop, or tool_calls when Calls set
	Error     string        // mid-stream error message
	Status    int           // non-200 HTTP status with Error as message
	Delay     time.Duration // between chunks
	Hang      bool          // stop sending (after first chunk) until the client leaves
	PromptN   int
}

// Server is a running fake.
type Server struct {
	*httptest.Server
	mu             sync.Mutex
	turns          []Turn
	Requests       []map[string]any // decoded request bodies, in order
	Context        int
	Model          string
	loaded         atomic.Bool
	AnswerNowCalls int
	Asleep         atomic.Bool
	WakeCalls      atomic.Int32
}

// New starts a fake serving turns in order (the last one repeats).
func New(turns ...Turn) *Server {
	s := &Server{turns: turns, Context: 32768, Model: "fake-model"}
	s.loaded.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.health)
	mux.HandleFunc("/v1/models", s.models)
	mux.HandleFunc("/v1/chat/completions", s.chat)
	mux.HandleFunc("/tokenize", s.tokenize)
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"loaded": s.loaded.Load(), "asleep": s.Asleep.Load(), "concurrency": map[string]any{"serving": 2}})
	})
	mux.HandleFunc("/sleep", func(w http.ResponseWriter, r *http.Request) {
		s.Asleep.Store(true)
		writeJSON(w, 200, map[string]any{"result": "asleep"})
	})
	mux.HandleFunc("/wake", func(w http.ResponseWriter, r *http.Request) {
		s.WakeCalls.Add(1)
		s.Asleep.Store(false)
		writeJSON(w, 200, map[string]any{"result": "awake"})
	})
	mux.HandleFunc("/v1/answer_now", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.AnswerNowCalls++
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"object": "answer_now", "state": "thinking"})
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"live": map[string]any{"state": "idle"}, "engine": map[string]any{"max_context": s.Context}})
	})
	s.Server = httptest.NewServer(mux)
	return s
}

// SetLoaded flips the model load state.
func (s *Server) SetLoaded(v bool) { s.loaded.Store(v) }

// Push appends more scripted turns.
func (s *Server) Push(t ...Turn) {
	s.mu.Lock()
	s.turns = append(s.turns, t...)
	s.mu.Unlock()
}

// LastRequest returns the most recent chat request body.
func (s *Server) LastRequest() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Requests) == 0 {
		return nil
	}
	return s.Requests[len(s.Requests)-1]
}

func (s *Server) next() Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.turns) == 0 {
		return Turn{Content: "ok"}
	}
	t := s.turns[0]
	if len(s.turns) > 1 {
		s.turns = s.turns[1:]
	}
	return t
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"status": "ok", "max_context": s.Context, "model": s.Model,
		"loaded": s.loaded.Load(), "loading": !s.loaded.Load(), "service": "basalt"})
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	st := "loaded"
	if !s.loaded.Load() {
		st = "loading"
	}
	m := map[string]any{"id": s.Model, "object": "model", "max_model_len": s.Context,
		"status":       map[string]any{"value": st},
		"architecture": map[string]any{"input_modalities": []string{"text", "image", "video"}}}
	writeJSON(w, 200, map[string]any{"object": "list", "data": []any{m}})
}

func (s *Server) tokenize(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	n := (len(req.Content) + 3) / 4
	writeJSON(w, 200, map[string]any{"tokens": make([]int, n)})
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	s.Requests = append(s.Requests, req)
	s.mu.Unlock()
	t := s.next()
	if t.Status != 0 {
		writeJSON(w, t.Status, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": t.Error}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
		if t.Delay > 0 {
			time.Sleep(t.Delay)
		}
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "model": s.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	send(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	if t.Hang {
		<-r.Context().Done()
		return
	}
	pn := t.PromptN
	if pn == 0 {
		pn = len(body) / 4
	}
	pc := chunk(map[string]any{"role": "assistant", "content": nil}, nil)
	pc["prompt_progress"] = map[string]any{"total": pn, "cache": 0, "processed": pn, "time_ms": 1}
	send(pc)
	fmt.Fprint(w, ": keep-alive\n\n")
	for _, piece := range split(t.Reasoning) {
		send(chunk(map[string]any{"reasoning_content": piece}, nil))
	}
	for _, piece := range split(t.Content) {
		send(chunk(map[string]any{"content": piece}, nil))
	}
	if t.Error != "" {
		b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "server_error", "message": t.Error}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		return
	}
	for i, c := range t.Calls {
		send(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%d", i),
			"type": "function", "function": map[string]any{"name": c.Name, "arguments": ""}}}}, nil))
		for _, piece := range split(c.Args) {
			send(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i,
				"function": map[string]any{"arguments": piece}}}}, nil))
		}
	}
	finish := t.Finish
	if finish == "" {
		finish = "stop"
		if len(t.Calls) > 0 {
			finish = "tool_calls"
		}
	}
	comp := len(t.Reasoning+t.Content)/4 + 1
	last := chunk(map[string]any{}, finish)
	last["usage"] = nil
	last["timings"] = map[string]any{"prompt_n": pn, "prompt_ms": 10.0, "prompt_per_second": 1000.0,
		"predicted_n": comp, "predicted_ms": 20.0, "predicted_per_second": 60.0, "draft_n": 10, "draft_n_accepted": 6}
	send(last)
	send(map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "choices": []any{},
		"usage": map[string]any{"prompt_tokens": pn, "completion_tokens": comp, "total_tokens": pn + comp}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// split cuts s into small pieces to exercise incremental parsing.
func split(s string) []string {
	var out []string
	r := []rune(s)
	for len(r) > 0 {
		n := 5
		if n > len(r) {
			n = len(r)
		}
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return out
}
