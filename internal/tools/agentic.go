package tools

import (
	"context"
	"encoding/json"
	"strings"
)

// Explore delegates a read-only investigation to a subagent with a fresh context.
type Explore struct{}

func (Explore) Name() string   { return "explore" }
func (Explore) ReadOnly() bool { return true }
func (Explore) Description() string {
	return "Delegate a read-only codebase investigation to a subagent with its own fresh context (read, glob, grep). " +
		"Give it a specific question; it returns a concise report. Use it for broad searches so your own context stays small."
}
func (Explore) Schema() json.RawMessage {
	return schema(`"task":{"type":"string","description":"what to find out, with any paths or names you already know"}`, "task")
}

func (Explore) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Task string `json:"task"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if env.Spawn == nil {
		return Errorf("subagents unavailable here"), nil
	}
	out, err := env.Spawn(ctx, "explore", a.Task)
	if err != nil {
		return Errorf("subagent failed: %v", err), nil
	}
	return Result{Output: env.Limit(out)}, nil
}

// SkillTool loads a skill's instructions by name.
type SkillTool struct {
	// Lookup returns the skill body.
	Lookup func(name string) (string, bool)
	// Names lists available skills.
	Names func() []string
}

func (SkillTool) Name() string   { return "skill" }
func (SkillTool) ReadOnly() bool { return true }
func (SkillTool) Description() string {
	return "Load the full instructions of a skill listed in the system prompt, then follow them."
}
func (SkillTool) Schema() json.RawMessage { return schema(`"name":{"type":"string"}`, "name") }

func (s SkillTool) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if body, ok := s.Lookup(a.Name); ok {
		return Result{Output: body}, nil
	}
	return Errorf("no skill %q (available: %s)", a.Name, strings.Join(s.Names(), ", ")), nil
}
