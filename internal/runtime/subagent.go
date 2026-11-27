package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/tools"
)

const defaultMaxSubagentSteps = 16

// SpawnExplore launches a background read-only Explore sub-agent whose progress
// renders in docked Sub-Agent Task Strips rather than flooding the main transcript.
func (r *Runtime) SpawnExplore(_ context.Context, task string) (string, error) {
	trimmed := strings.TrimSpace(task)
	if trimmed == "" {
		return "", errors.New("runtime: explore task cannot be empty")
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errors.New("runtime: closed")
	}
	exploreCfg := r.roleConfigs[config.RoleExplore]
	exploreCfg.ReadOnly = true
	provCfg := r.cfg.Providers[exploreCfg.Provider]
	r.mu.Unlock()

	agentID := event.NewID("sub")
	subCtx, cancel := context.WithCancel(r.baseCtx)

	r.subMu.Lock()
	r.subCancels[agentID] = cancel
	r.subMu.Unlock()

	if r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeSubagentStarted, event.SubagentStartedPayload{
			AgentID: agentID,
			Role:    string(config.RoleExplore),
			Task:    trimmed,
		})
		if err == nil {
			_, _ = r.bus.Publish(r.baseCtx, env)
		}
	}

	r.subWG.Add(1)
	go r.runExploreSubagent(subCtx, cancel, agentID, trimmed, exploreCfg, provCfg)
	return agentID, nil
}

// CancelSubagent cancels a single running Explore sub-agent by ID.
func (r *Runtime) CancelSubagent(agentID string) bool {
	r.subMu.Lock()
	cancel, ok := r.subCancels[agentID]
	r.subMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
	return ok
}

// CancelAllSubagents cancels every active Explore sub-agent and returns how many
// were signalled.
func (r *Runtime) CancelAllSubagents() int {
	r.subMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(r.subCancels))
	for _, c := range r.subCancels {
		cancels = append(cancels, c)
	}
	r.subMu.Unlock()
	for _, c := range cancels {
		if c != nil {
			c()
		}
	}
	return len(cancels)
}

func (r *Runtime) runExploreSubagent(
	ctx context.Context,
	cancel context.CancelFunc,
	agentID, task string,
	roleCfg config.RoleConfig,
	provCfg config.ProviderConfig,
) {
	start := time.Now()
	defer func() {
		cancel()
		r.subMu.Lock()
		delete(r.subCancels, agentID)
		r.subMu.Unlock()
		r.subWG.Done()
	}()

	stepLimit := defaultMaxSubagentSteps
	if roleCfg.MaxToolSteps > 0 {
		stepLimit = roleCfg.MaxToolSteps
	}

	emitProgress := func(status, detail string, step int) {
		if r.bus == nil {
			return
		}
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeSubagentProgress, event.SubagentProgressPayload{
			AgentID:        agentID,
			Status:         status,
			Detail:         detail,
			CompletedSteps: step,
			TotalSteps:     stepLimit,
		})
		if err == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}

	emitDone := func(ok bool, summary string) {
		if r.bus == nil {
			return
		}
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeSubagentDone, event.SubagentDonePayload{
			AgentID:    agentID,
			OK:         ok,
			Summary:    summary,
			DurationMs: time.Since(start).Milliseconds(),
		})
		if err == nil {
			_, _ = r.bus.Publish(context.Background(), env)
		}
	}

	if r.streamer == nil {
		emitDone(false, "no streamer configured")
		return
	}

	// Strictly read-only toolset; disallow recursive explore inside sub-agents.
	readOnlyAllowed := make([]string, 0, len(roleCfg.AllowedTools))
	for _, tName := range roleCfg.AllowedTools {
		if tName != "explore" {
			readOnlyAllowed = append(readOnlyAllowed, tName)
		}
	}
	if len(readOnlyAllowed) == 0 {
		readOnlyAllowed = []string{"read", "glob", "rg", "ast_search"}
	}
	toolDefs := r.registry.Definitions(readOnlyAllowed, true)

	msgs := []llm.Message{
		{
			Role:    "system",
			Content: "You are a read-only Explore sub-agent. Inspect the codebase concisely and return a factual summary.",
		},
		{
			Role:    "user",
			Content: task,
		},
	}

	var guard toolLoopGuard
	for step := 1; step <= stepLimit; step++ {
		if ctx.Err() != nil {
			emitDone(false, "cancelled")
			return
		}

		emitProgress("thinking", fmt.Sprintf("step %d", step), step-1)
		req := llm.StreamRequest{
			SessionID:    r.sessionID,
			TurnID:       agentID,
			Provider:     provCfg,
			ProviderName: roleCfg.Provider,
			Model:        roleCfg.Model,
			Effort:       roleCfg.Effort,
			MaxTokens:    roleCfg.MaxTokens,
			Temperature:  roleCfg.Temperature,
			Messages:     msgs,
			Tools:        toolDefs,
		}

		// Pass nil bus so sub-agent deltas do NOT flood the main transcript, and
		// serialize through streamSingleSlot when targeting single-slot Strata.
		res, err := r.streamSingleSlot(ctx, provCfg, req, nil)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				emitDone(false, "cancelled")
				return
			}
			emitDone(false, err.Error())
			return
		}

		msgs = append(msgs, llm.Message{
			Role:      "assistant",
			Content:   res.Text,
			ToolCalls: res.ToolCalls,
		})

		if len(res.ToolCalls) == 0 {
			summary := strings.TrimSpace(res.Text)
			if summary == "" {
				summary = "exploration complete"
			}
			emitDone(true, summary)
			return
		}

		anyOK := false
		for _, tc := range res.ToolCalls {
			if ctx.Err() != nil {
				emitDone(false, "cancelled")
				return
			}
			emitProgress("running", tc.Name, step)

			tool, ok := r.registry.Get(tc.Name)
			var output string
			if !ok || !tool.ReadOnly() || tc.Name == "explore" {
				output = fmt.Sprintf("tool %q is blocked in read-only Explore sub-agent", tc.Name)
			} else {
				ec := tools.ExecContext{
					WorkspaceRoot: r.cwd,
					SessionID:     r.sessionID,
					TurnID:        agentID,
					CallID:        tc.ID,
					Config:        r.cfg,
					SessionCodec:  r.sessionCodec,
				}
				execRes, tErr := tool.Execute(ctx, ec, tc.Arguments)
				if tErr != nil {
					if errors.Is(tErr, context.Canceled) || ctx.Err() != nil {
						emitDone(false, "cancelled")
						return
					}
					output = tErr.Error()
				} else {
					output = execRes.Output
					if execRes.OK {
						anyOK = true
					}
				}
			}

			msgs = append(msgs, llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    output,
			})
		}

		action, reason := guard.Record(res.ToolCalls, false, len(res.ToolCalls) > 0 && !anyOK)
		if action == loopNudge && len(msgs) > 0 {
			msgs[len(msgs)-1].Content += "\n[lostra loop-guard: " + reason + "]"
		} else if action == loopAbort {
			emitDone(true, "exploration stopped ("+reason+")")
			return
		}
	}

	emitDone(true, "max exploration steps reached")
}
