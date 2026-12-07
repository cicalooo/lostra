package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Explore delegates a read-only investigation to a subagent with a fresh context.
type Explore struct{}

func (Explore) Name() string   { return "explore" }
func (Explore) ReadOnly() bool { return true }
func (Explore) Description() string {
	return "Delegate read-only codebase investigation to subagents with fresh contexts (read, glob, grep). " +
		"Give a specific question in task, or several independent questions in tasks: they run in parallel on the engine's free slots. " +
		"Each returns a concise report; use it for broad searches so your own context stays small."
}
func (Explore) Schema() json.RawMessage {
	return schema(`"task":{"type":"string","description":"what to find out, with any paths or names you already know"},` +
		`"tasks":{"type":"array","items":{"type":"string"},"maxItems":4,"description":"independent questions to investigate in parallel"}`)
}

func (Explore) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Task  string   `json:"task"`
		Tasks []string `json:"tasks"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	tasks := a.Tasks
	if strings.TrimSpace(a.Task) != "" {
		tasks = append([]string{a.Task}, tasks...)
	}
	if len(tasks) == 0 {
		return Errorf("task or tasks is required"), nil
	}
	if len(tasks) > 4 {
		tasks = tasks[:4]
	}
	if env.Spawn == nil {
		return Errorf("subagents unavailable here"), nil
	}
	if len(tasks) == 1 {
		out, err := env.Spawn(ctx, "explore", tasks[0])
		if err != nil {
			return Errorf("subagent failed: %v", err), nil
		}
		return Result{Output: env.Limit(out)}, nil
	}
	par := max(1, env.Parallel)
	outs := make([]string, len(tasks))
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for i, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out, err := env.Spawn(ctx, "explore", t)
			if err != nil {
				out = "subagent failed: " + err.Error()
			}
			outs[i] = out
			mu.Lock()
			done++
			n := done
			mu.Unlock()
			if env.Output != nil {
				env.Output(fmt.Sprintf("explore %d/%d done\n", n, len(tasks)))
			}
		}()
	}
	wg.Wait()
	var b strings.Builder
	for i, t := range tasks {
		fmt.Fprintf(&b, "## %d. %s\n%s\n\n", i+1, firstLineOf(t), strings.TrimSpace(outs[i]))
	}
	return Result{Output: env.Limit(b.String()), Meta: map[string]any{"subagents": len(tasks), "parallel": par}}, nil
}

func firstLineOf(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > 100 {
		return string(r[:100]) + "…"
	}
	return s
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
