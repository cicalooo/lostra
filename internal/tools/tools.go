// Package tools implements the agent's tools and their registry.
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/event"
	"lostra/internal/gate"
)

// Tool is one callable tool.
type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	// ReadOnly tools may run in parallel and start before the stream ends.
	ReadOnly() bool
	Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error)
}

// Result is a tool's outcome.
type Result struct {
	Output  string
	IsError bool
	Diff    string
	Paths   []string
	Media   []event.Attachment
	Meta    map[string]any
}

// Errorf builds an error result (returned to the model, not a Go error).
func Errorf(format string, a ...any) Result {
	return Result{Output: "error: " + fmt.Sprintf(format, a...), IsError: true}
}

// Env is what tools may touch.
type Env struct {
	Workspace   string
	Gate        *gate.Gate
	BashTimeout time.Duration
	OutputLimit int
	// SpillDir, when set, keeps the whole of a truncated output there so the
	// model can read or search the rest instead of re-running the command.
	SpillDir string
	ExtraEnv map[string]string
	// Output streams partial output (bash); may be nil.
	Output func(text string)
	// Parallel is how many requests the engine serves at once (sub-agents fan out up to it).
	Parallel int
	// SaveMedia stores media bytes in the session and returns the attachment.
	SaveMedia func(name, mime string, data []byte) (event.Attachment, error)
	// Spawn runs a subagent with a role and returns its final answer.
	Spawn func(ctx context.Context, role, prompt string) (string, error)
	// NoSyntaxCheck turns off the built-in parse check after edit/write.
	NoSyntaxCheck bool
	// AfterEdit runs after a file is written (LSP diagnostics); returns extra output.
	AfterEdit func(ctx context.Context, path string) string
	// Accepts reports model input modalities (image, video).
	Accepts func(modality string) bool
}

// Resolve maps a tool path argument to an absolute path and a display path.
func (e *Env) Resolve(p string) (abs, rel string, err error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", "", fmt.Errorf("path is required")
	}
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Workspace, p)
	}
	abs = filepath.Clean(p)
	rel, rerr := filepath.Rel(e.Workspace, abs)
	if rerr != nil || strings.HasPrefix(rel, "..") {
		rel = abs
	}
	return abs, rel, nil
}

// Limit truncates s to the env's output limit, keeping head and tail.
func (e *Env) Limit(s string) string {
	n := e.OutputLimit
	if n <= 0 || len(s) <= n {
		return s
	}
	head := n * 2 / 3
	tail := n - head
	note := fmt.Sprintf("\n… [%d bytes omitted] …\n", len(s)-n)
	if e.SpillDir != "" {
		sum := sha256.Sum256([]byte(s))
		path := filepath.Join(e.SpillDir, fmt.Sprintf("out-%x.txt", sum[:6]))
		if os.MkdirAll(e.SpillDir, 0o700) == nil && os.WriteFile(path, []byte(s), 0o600) == nil {
			note = fmt.Sprintf("\n… [%d bytes omitted; the whole output is in %s: read it with offset/limit or grep it, don't re-run] …\n", len(s)-n, path)
		}
	}
	return s[:head] + note + s[len(s)-tail:]
}

// Registry holds the available tools.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{tools: map[string]Tool{}} }

// Add registers tools (later wins on name clash).
func (r *Registry) Add(ts ...Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range ts {
		r.tools[t.Name()] = t
	}
}

// Remove drops tools by name prefix (e.g. "mcp__server__").
func (r *Registry) Remove(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.tools {
		if strings.HasPrefix(k, prefix) {
			delete(r.tools, k)
		}
	}
}

// Get looks a tool up.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names lists tool names sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tools))
	for k := range r.tools {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Select returns the tools a role may use: allow lists names (nil = all;
// ["-"] = none), readOnly drops mutating tools.
func (r *Registry) Select(allow []string, readOnly bool) []Tool {
	if len(allow) == 1 && allow[0] == "-" {
		return nil
	}
	set := map[string]bool{}
	for _, a := range allow {
		set[a] = true
	}
	names := r.Names()
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Tool
	for _, name := range names {
		t, ok := r.tools[name]
		if !ok {
			continue
		}
		if len(set) > 0 && !set[name] {
			continue
		}
		if readOnly && !t.ReadOnly() {
			continue
		}
		out = append(out, t)
	}
	return out
}

// Definitions converts tools into API definitions.
func Definitions(ts []Tool) []basalt.Tool {
	out := make([]basalt.Tool, 0, len(ts))
	for _, t := range ts {
		out = append(out, basalt.Tool{Type: "function", Function: basalt.FunctionDef{
			Name: t.Name(), Description: t.Description(), Parameters: t.Schema()}})
	}
	return out
}

// decode parses args into v with a helpful error.
func decode(args json.RawMessage, v any) error {
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

// schema is a tiny helper to write JSON schemas inline.
func schema(props string, required ...string) json.RawMessage {
	req, _ := json.Marshal(required)
	if required == nil {
		req = []byte("[]")
	}
	return json.RawMessage(`{"type":"object","properties":{` + props + `},"required":` + string(req) + `}`)
}

// Core returns the always-available tools.
func Core() []Tool {
	return []Tool{Read{}, Edit{}, Write{}, Bash{}, Glob{}, Grep{}, Todo{}}
}
