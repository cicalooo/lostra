package tools

import (
	"context"
	"fmt"
	"strings"
)

// ExploreTool launches a background read-only Explore sub-agent whose progress
// renders in docked task strips rather than flooding the main transcript.
type ExploreTool struct{}

func (t *ExploreTool) Name() string   { return "explore" }
func (t *ExploreTool) ReadOnly() bool { return true }
func (t *ExploreTool) Description() string {
	return "Spawn a background read-only Explore sub-agent to investigate files or symbols in parallel."
}
func (t *ExploreTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task": map[string]any{"type": "string", "description": "Read-only exploration task description"},
		},
		"required": []string{"task"},
	}
}

func (t *ExploreTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	task := strings.TrimSpace(argString(args, "task"))
	if task == "" {
		return Result{OK: false, Summary: "explore: missing task", Output: "task argument is required"}, nil
	}
	if ec.ExploreSpawner == nil {
		return Result{OK: false, Summary: "explore unavailable", Output: "sub-agent spawner not configured"}, nil
	}
	agentID, err := ec.ExploreSpawner.SpawnExplore(ctx, task)
	if err != nil {
		return Result{OK: false, Summary: "explore spawn failed", Output: err.Error()}, nil
	}
	return Result{
		OK:      true,
		Summary: fmt.Sprintf("Spawned Explore sub-agent %s", agentID),
		Output:  fmt.Sprintf("Sub-agent %s started in background for task: %s", agentID, task),
	}, nil
}
