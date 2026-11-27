// Package tools implements the core read-only and mutating agent tools,
// scoped permission gating, and workspace path sandboxing.
package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"lostra/internal/bus"
	"lostra/internal/checkpoint"
	"lostra/internal/config"
	"lostra/internal/diff"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/sessioncrypto"
)

// PermissionGate prompts the user when a tool command requires approval.
type PermissionGate interface {
	Request(ctx context.Context, req event.PermissionRequestPayload) (event.PermissionDecisionPayload, error)
}

// DiffReviewResult captures the user's file-level or per-hunk diff decision.
type DiffReviewResult struct {
	Decision      string // accepted | rejected | partial
	AcceptedHunks []int
	RejectedHunks []int
}

// DiffReviewer presents a computed FileDiff for inline review before disk write.
type DiffReviewer interface {
	Review(ctx context.Context, diffData diff.FileDiff) (DiffReviewResult, error)
}

// ExploreSpawner launches background read-only exploration sub-agents.
type ExploreSpawner interface {
	SpawnExplore(ctx context.Context, task string) (string, error)
}

// LSPProvider notifies language servers of accepted edits and returns diagnostics.
type LSPProvider interface {
	DiagnoseAfterEdit(ctx context.Context, absPath, relPath, content string) (string, []event.DiagnosticItem, error)
}

// SessionAllowList stores session-scoped "allow_always" approvals.
type SessionAllowList struct {
	mu    sync.RWMutex
	rules []config.PermissionRule
}

// NewSessionAllowList creates an empty session allow list.
func NewSessionAllowList() *SessionAllowList {
	return &SessionAllowList{}
}

// Add records a session-scoped allow rule for tool and pattern.
func (s *SessionAllowList) Add(tool, pattern string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = append(s.rules, config.PermissionRule{
		Tool:    tool,
		Pattern: pattern,
		Action:  config.ActionAllow,
	})
}

// Allowed returns true if target matches a previously approved session rule.
func (s *SessionAllowList) Allowed(tool, target string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.rules) == 0 {
		return false
	}
	tmp := config.Config{Permissions: s.rules}
	return tmp.EvaluatePermission(tool, target, true) == config.ActionAllow
}

// ExecContext supplies workspace, bus, config, and approval dependencies to tools.
type ExecContext struct {
	WorkspaceRoot  string
	Bus            *bus.Bus
	SessionID      string
	TurnID         string
	CallID         string
	Config         config.Config
	PermissionGate PermissionGate
	DiffReviewer   DiffReviewer
	Checkpoints    *checkpoint.Manager
	SessionAllows  *SessionAllowList
	ExploreSpawner ExploreSpawner
	LSP            LSPProvider
	SessionCodec   *sessioncrypto.Codec
}

// Result is the structured outcome returned by Tool.Execute.
type Result struct {
	OK           bool
	Summary      string
	Output       string
	Truncated    bool
	MutatedFiles []string
	Images       []llm.ImageAttachment
}

// Tool is implemented by every built-in or external agent tool.
type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	ReadOnly() bool
	Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error)
}

// Registry holds all registered tools by name.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewDefaultRegistry constructs a Registry preloaded with all Phase 2 tools.
func NewDefaultRegistry() *Registry {
	r := &Registry{tools: make(map[string]Tool)}
	r.Register(&ReadTool{})
	r.Register(&GlobTool{})
	r.Register(&RgTool{})
	r.Register(&ASTSearchTool{})
	r.Register(&EditTool{})
	r.Register(&WriteTool{})
	r.Register(&BashTool{})
	r.Register(&ExploreTool{})
	r.Register(&ViewImageTool{})
	r.Register(&WebFetchTool{})
	r.Register(&WebSearchTool{})
	return r
}

// Register adds or replaces a tool in the registry.
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

// Get retrieves a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Definitions returns llm.ToolDefinition schemas filtered by allowed names and
// read-only role enforcement.
func (r *Registry) Definitions(allowed []string, readOnly bool) []llm.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()

	allowSet := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		allowSet[a] = struct{}{}
	}

	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)

	var defs []llm.ToolDefinition
	for _, name := range names {
		t := r.tools[name]
		if len(allowSet) > 0 {
			if _, ok := allowSet[name]; !ok && !(strings.HasPrefix(name, "mcp:") && !readOnly) {
				continue
			}
		}
		if readOnly && !t.ReadOnly() {
			continue
		}
		defs = append(defs, llm.ToolDefinition{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Parameters(),
		})
	}
	return defs
}

// ResolveWorkspacePath resolves target relative to root and verifies whether it
// stays within the workspace boundary.
func ResolveWorkspacePath(root, target string) (absPath, relPath string, inWorkspace bool, err error) {
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", false, err
	}
	if strings.TrimSpace(target) == "" {
		return absRoot, ".", true, nil
	}

	var candidate string
	if filepath.IsAbs(target) {
		candidate = filepath.Clean(target)
	} else {
		candidate = filepath.Clean(filepath.Join(absRoot, target))
	}

	rel, err := filepath.Rel(absRoot, candidate)
	if err != nil {
		return candidate, target, false, nil
	}
	slashRel := filepath.ToSlash(rel)
	inWS := slashRel == "." || (slashRel != ".." && !strings.HasPrefix(slashRel, "../"))
	return candidate, slashRel, inWS, nil
}

func writeAtomicPreservingMode(path string, data []byte, fallbackMode os.FileMode) error {
	mode := fallbackMode
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lostra-edit-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func argInt(args map[string]any, key string, def int) int {
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return def
	}
}

func emitToolOutput(ctx context.Context, ec ExecContext, stream, delta string) {
	if ec.Bus == nil || delta == "" {
		return
	}
	env, err := event.NewEnvelope(ec.SessionID, ec.TurnID, event.TypeToolOutputDelta, event.ToolOutputDeltaPayload{
		CallID: ec.CallID,
		Stream: stream,
		Delta:  delta,
	})
	if err == nil {
		_, _ = ec.Bus.Publish(ctx, env)
	}
}

// CheckPermission evaluates config + session allow rules and prompts
// PermissionGate when action is "ask".
func CheckPermission(ctx context.Context, ec ExecContext, toolName, target string, inWorkspace bool) (bool, string, error) {
	return checkPermission(ctx, ec, toolName, target, inWorkspace)
}

func checkPermission(ctx context.Context, ec ExecContext, toolName, target string, inWorkspace bool) (bool, string, error) {
	if ec.SessionAllows != nil && ec.SessionAllows.Allowed(toolName, target) {
		return true, "", nil
	}
	action := ec.Config.EvaluatePermission(toolName, target, inWorkspace)
	switch action {
	case config.ActionAllow:
		return true, "", nil
	case config.ActionDeny:
		return false, fmt.Sprintf("permission denied by config policy for %s (%s)", toolName, target), nil
	case config.ActionAsk:
		if ec.PermissionGate == nil {
			return false, fmt.Sprintf("permission required for %s (%s) and no interactive gate available", toolName, target), nil
		}
		req := event.PermissionRequestPayload{
			RequestID: event.NewID("prm"),
			CallID:    ec.CallID,
			Tool:      toolName,
			Command:   target,
			Reason:    fmt.Sprintf("Allow %s execution?", toolName),
		}
		dec, err := ec.PermissionGate.Request(ctx, req)
		if err != nil {
			return false, fmt.Sprintf("permission request cancelled: %v", err), err
		}
		switch dec.Decision {
		case "allow_always":
			if ec.SessionAllows != nil {
				ec.SessionAllows.Add(toolName, target)
			}
			return true, "", nil
		case "allow_once":
			return true, "", nil
		default:
			return false, fmt.Sprintf("user denied %s (%s)", toolName, target), nil
		}
	default:
		return false, "unknown permission action", nil
	}
}
