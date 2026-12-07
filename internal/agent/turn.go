package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/event"
	"lostra/internal/tools"
)

// loop guard thresholds: identical tool calls in consecutive steps
const (
	loopWarnAt = 3
	loopStopAt = 5
)

func (a *Agent) runTurn(ctx context.Context, q queued) {
	turn := newTurnID()
	role, effort := a.Role()
	a.emit(turn, event.TurnStarted, event.TurnStartedP{Role: role, Effort: effort})
	a.emit(turn, event.UserMessage, event.UserMessageP{Text: q.text, Display: q.display, Attachments: q.atts})

	done := event.TurnDoneP{Status: "ok"}
	defer func() { a.emit(turn, event.TurnDone, done) }()

	if a.d.BeforeRequest != nil {
		if err := a.d.BeforeRequest(ctx); err != nil {
			done = event.TurnDoneP{Status: "error", Error: err.Error()}
			return
		}
	}
	checkpointed := false
	overflowRetries := 0
	var lastSig string
	repeats := 0

	for done.Steps < a.d.Cfg.Agent.MaxSteps {
		if ctx.Err() != nil {
			done.Status = "cancelled"
			return
		}
		if err := a.maybeCompact(ctx, turn, false); err != nil && ctx.Err() == nil {
			a.emit(turn, event.Notice, event.NoticeP{Level: "warn", Text: "compaction failed: " + err.Error()})
		}
		req, active := a.buildRequest()
		res, early, err := a.stream(ctx, turn, req, active)
		if errors.Is(err, basalt.ErrContextOverflow) && overflowRetries < 2 && ctx.Err() == nil {
			overflowRetries++
			keep := a.d.Cfg.Agent.KeepTurns
			if overflowRetries > 1 {
				keep = 0
			}
			a.emit(turn, event.Notice, event.NoticeP{Level: "warn", Text: "context full: compacting and retrying"})
			if cerr := a.compact(ctx, turn, keep); cerr != nil {
				done.Status, done.Error = "error", "context overflow and compaction failed: "+cerr.Error()
				return
			}
			continue
		}
		if err != nil {
			early.wait()
			if res.Message.Text != "" || res.Message.ReasoningContent != "" {
				a.emit(turn, event.AssistantMessage, assistantPayload(res, true))
			}
			if ctx.Err() != nil {
				done.Status = "cancelled"
			} else {
				done.Status, done.Error = "error", err.Error()
			}
			return
		}
		done.Steps++
		a.emit(turn, event.AssistantMessage, assistantPayload(res, false))
		if len(res.Message.ToolCalls) == 0 {
			if res.Finish == "length" {
				a.emit(turn, event.Notice, event.NoticeP{Level: "warn", Text: "reply hit the token limit"})
			}
			return
		}

		// loop guard over the whole batch signature
		sig := batchSignature(res.Message.ToolCalls)
		if sig == lastSig {
			repeats++
		} else {
			lastSig, repeats = sig, 1
		}
		if repeats >= loopStopAt {
			early.wait()
			a.answerAll(turn, res.Message.ToolCalls, "error: stopped — this identical call was repeated too many times")
			done.Status, done.Error = "loop", "stopped: the model repeated the same tool calls"
			return
		}

		if err := a.runTools(ctx, turn, res.Message.ToolCalls, early, &checkpointed, repeats >= loopWarnAt); err != nil {
			done.Status = "cancelled"
			if ctx.Err() == nil {
				done.Status, done.Error = "error", err.Error()
			}
			return
		}
	}
	done.Status = "limit"
	done.Error = fmt.Sprintf("stopped after %d steps (agent.max_steps)", a.d.Cfg.Agent.MaxSteps)
}

func assistantPayload(res basalt.Result, partial bool) event.AssistantMessageP {
	return event.AssistantMessageP{Text: res.Message.Text, Reasoning: res.Message.ReasoningContent,
		ToolCalls: res.Message.ToolCalls, Finish: res.Finish, Usage: res.Usage, Timings: res.Timings,
		TTFTMS: res.TTFT.Milliseconds(), Partial: partial}
}

func batchSignature(calls []basalt.ToolCall) string {
	var b strings.Builder
	for _, c := range calls {
		b.WriteString(c.Function.Name + "\x00" + c.Function.Arguments + "\x01")
	}
	return b.String()
}

// earlyRuns holds read-only tool calls started while the reply was streaming.
type earlyRuns struct {
	mu   sync.Mutex
	runs map[string]*run
	wg   sync.WaitGroup
}

type run struct {
	done chan struct{}
	res  tools.Result
	err  error
	ms   int64
}

func (e *earlyRuns) wait() {
	if e != nil {
		e.wg.Wait()
	}
}

func (e *earlyRuns) get(id string) *run {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runs[id]
}

// stream runs one request, publishing deltas and starting read-only tools early.
func (a *Agent) stream(ctx context.Context, turn string, req basalt.ChatRequest, active []tools.Tool) (basalt.Result, *earlyRuns, error) {
	byName := map[string]tools.Tool{}
	for _, t := range active {
		byName[t.Name()] = t
	}
	early := &earlyRuns{runs: map[string]*run{}}
	res, err := a.d.Client.Stream(ctx, req, func(ev basalt.StreamEvent) {
		switch ev.Kind {
		case basalt.KindReasoning:
			a.d.Bus.Emit(turn, event.Delta, event.DeltaP{Kind: "reasoning", Text: ev.Text})
		case basalt.KindContent:
			a.d.Bus.Emit(turn, event.Delta, event.DeltaP{Kind: "content", Text: ev.Text})
		case basalt.KindProgress:
			p := ev.Progress
			a.d.Bus.Emit(turn, event.PromptProgress, event.PromptProgressP{Total: p.Total, Cache: p.Cache, Processed: p.Processed})
		case basalt.KindToolCall:
			tc := *ev.ToolCall
			t, ok := byName[tc.Function.Name]
			if !ok || !t.ReadOnly() || tc.Function.Name == "explore" {
				return
			}
			r := &run{done: make(chan struct{})}
			early.mu.Lock()
			early.runs[tc.ID] = r
			early.mu.Unlock()
			early.wg.Add(1)
			a.d.Bus.Emit(turn, event.ToolStarted, event.ToolStartedP{CallID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments})
			go func() {
				defer early.wg.Done()
				defer close(r.done)
				start := time.Now()
				r.res, r.err = t.Run(ctx, a.toolEnv(turn, tc.ID), json.RawMessage(tc.Function.Arguments))
				r.ms = time.Since(start).Milliseconds()
			}()
		}
	})
	return res, early, err
}

// toolEnv builds the environment for one call.
func (a *Agent) toolEnv(turn, callID string) *tools.Env {
	cfg := a.d.Cfg
	sess := a.Session()
	return &tools.Env{
		Workspace:   cfg.Workspace,
		Gate:        a.d.Gate,
		BashTimeout: cfg.Agent.BashTimeout.D(),
		OutputLimit: cfg.Agent.ToolOutputLimit,
		ExtraEnv:    cfg.Env,
		Output: func(s string) {
			a.d.Bus.Emit(turn, event.ToolOutput, event.ToolOutputP{CallID: callID, Text: s})
		},
		SaveMedia: sess.SaveMedia,
		Spawn:     a.spawn,
		Parallel:  a.parallel(),
		AfterEdit: a.d.AfterEdit,
		Accepts:   a.d.Model.Accepts,
	}
}

// runTools executes a batch: read-only calls in parallel (some already
// running), mutating calls one at a time in order after a checkpoint.
func (a *Agent) runTools(ctx context.Context, turn string, calls []basalt.ToolCall, early *earlyRuns, checkpointed *bool, warnLoop bool) error {
	results := make([]event.ToolResultP, len(calls))
	var wg sync.WaitGroup
	exec := func(i int, tc basalt.ToolCall) {
		start := time.Now()
		res := event.ToolResultP{CallID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments}
		if r := early.get(tc.ID); r != nil {
			<-r.done
			fill(&res, r.res, r.err)
			res.MS = r.ms
			results[i] = res
			return
		}
		t, ok := a.d.Registry.Get(tc.Function.Name)
		if !ok {
			res.Output, res.IsError = fmt.Sprintf("error: unknown tool %q (available: %s)", tc.Function.Name, strings.Join(a.d.Registry.Names(), ", ")), true
			results[i] = res
			return
		}
		_, roleCfg, _, _, _, _, _ := a.requestParts()
		if !allowed(a.activeTools(roleCfg), tc.Function.Name) {
			res.Output, res.IsError = fmt.Sprintf("error: tool %q is not available in the current mode", tc.Function.Name), true
			results[i] = res
			return
		}
		a.d.Bus.Emit(turn, event.ToolStarted, event.ToolStartedP{CallID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments})
		r, err := t.Run(ctx, a.toolEnv(turn, tc.ID), json.RawMessage(tc.Function.Arguments))
		fill(&res, r, err)
		res.MS = time.Since(start).Milliseconds()
		results[i] = res
	}
	for i, tc := range calls {
		t, ok := a.d.Registry.Get(tc.Function.Name)
		if ok && t.ReadOnly() {
			wg.Add(1)
			go func() { defer wg.Done(); exec(i, tc) }()
		}
	}
	wg.Wait()
	for i, tc := range calls {
		t, ok := a.d.Registry.Get(tc.Function.Name)
		if ok && t.ReadOnly() {
			continue
		}
		if ctx.Err() != nil {
			results[i] = event.ToolResultP{CallID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments,
				Output: "error: cancelled by the user before it ran", IsError: true}
			continue
		}
		if ok && !*checkpointed {
			a.checkpoint(ctx, turn)
			*checkpointed = true
		}
		exec(i, tc)
	}
	early.wait()
	for _, r := range results {
		if warnLoop {
			r.Output += "\n\nnote: you have made this identical call several times in a row; the result will not change. Try a different approach."
		}
		a.emit(turn, event.ToolResult, r)
	}
	return ctx.Err()
}

func allowed(active []tools.Tool, name string) bool {
	for _, t := range active {
		if t.Name() == name {
			return true
		}
	}
	return false
}

func fill(dst *event.ToolResultP, r tools.Result, err error) {
	if err != nil {
		dst.Output, dst.IsError = "error: "+err.Error(), true
		if errors.Is(err, context.Canceled) {
			dst.Output = "error: cancelled by the user"
		}
		return
	}
	dst.Output, dst.IsError, dst.Diff, dst.Paths, dst.Media, dst.Meta = r.Output, r.IsError, r.Diff, r.Paths, r.Media, r.Meta
}

// answerAll records the same error result for every call (keeps history valid).
func (a *Agent) answerAll(turn string, calls []basalt.ToolCall, msg string) {
	for _, tc := range calls {
		a.emit(turn, event.ToolResult, event.ToolResultP{CallID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments, Output: msg, IsError: true})
	}
}

// checkpoint snapshots the workspace before the turn's first mutation.
func (a *Agent) checkpoint(ctx context.Context, turn string) {
	a.mu.Lock()
	sh := a.shadow
	a.mu.Unlock()
	if sh == nil {
		return
	}
	ref, err := sh.Snapshot(ctx, "before turn "+turn)
	if err != nil {
		a.emit(turn, event.Notice, event.NoticeP{Level: "warn", Text: "checkpoint failed (undo will not restore files): " + err.Error()})
		return
	}
	a.emit(turn, event.Checkpointed, event.CheckpointedP{Ref: ref, AtSeq: a.Session().Store.LastSeq(), Reason: "before first change of turn"})
}
