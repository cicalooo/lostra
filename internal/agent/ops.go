package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/compact"
	"lostra/internal/event"
	"lostra/internal/history"
	"lostra/internal/session"
	"lostra/internal/tools"
)

// ErrBusy is returned for commands that need an idle agent.
var ErrBusy = errors.New("a turn is running (cancel it first)")

// contextTokens estimates the tokens the next request will use: the newest
// step's usage plus anything appended after it, counted by Basalt's tokenizer.
func (a *Agent) contextTokens(ctx context.Context) int {
	evs := a.Session().Store.Events()
	base := history.LastUsage(evs)
	var tail strings.Builder
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Type == event.AssistantMessage || e.Type == event.Compacted || e.Type == event.Pruned {
			break
		}
		switch p := e.Typed().(type) {
		case event.ToolResultP:
			tail.WriteString(p.Output)
		case event.UserMessageP:
			tail.WriteString(p.Text)
		}
	}
	if tail.Len() == 0 {
		return base
	}
	n, err := a.d.Client.Tokenize(ctx, tail.String())
	if err != nil {
		n = tail.Len() / 3
	}
	return base + n
}

// ContextUse returns (estimated tokens in use, context window).
func (a *Agent) ContextUse(ctx context.Context) (int, int) {
	return a.contextTokens(ctx), a.d.Model.MaxModelLen
}

func (a *Agent) maybeCompact(ctx context.Context, turn string, force bool) error {
	window := a.d.Model.MaxModelLen
	if window <= 0 {
		return nil
	}
	used := a.contextTokens(ctx)
	limit := a.d.Cfg.Agent.CompactAt * float64(window)
	if !force && float64(used) < limit {
		return nil
	}
	// pruning first: cheap, deterministic, and it keeps every message, so
	// the task and the steps taken stay word for word. Summarize only when
	// it does not buy a real margin.
	if !force {
		if after, ok := a.prune(ctx, turn, used); ok && float64(after) < limit-0.1*float64(window) {
			return nil
		}
	}
	return a.compact(ctx, turn, a.d.Cfg.Agent.KeepTurns)
}

// pruneKeepSteps: the newest assistant steps (and their tool results) that
// pruning leaves verbatim; compactKeepSteps: the same for a compaction that
// has to cut into the running turn.
const (
	pruneKeepSteps   = 4
	compactKeepSteps = 2
)

// prune stubs bulky old tool outputs, file contents in old tool calls and
// old reasoning (see history.Prune), keeping the newest steps verbatim. It
// reports the estimated context after, and false when there was too little
// to gain (under 5% of the window).
func (a *Agent) prune(ctx context.Context, turn string, before int) (int, bool) {
	sess := a.Session()
	evs := sess.Store.Events()
	through, ok := compact.StepBoundary(evs, pruneKeepSteps)
	if !ok {
		return before, false
	}
	opts := history.Options{KeepReasoning: true}
	cur := history.Project(evs, opts)
	hyp := history.Project(append(evs[:len(evs):len(evs)],
		event.New(sess.ID, turn, event.Pruned, event.PrunedP{ThroughSeq: through})), opts)
	if len(hyp) != len(cur) {
		return before, false
	}
	var gone, added strings.Builder
	n := 0
	for i := range cur {
		c, h := cur[i], hyp[i]
		if c.Text != h.Text {
			gone.WriteString(c.Text)
			added.WriteString(h.Text)
			n++
		}
		if c.ReasoningContent != h.ReasoningContent {
			gone.WriteString(c.ReasoningContent)
		}
		for j := range c.ToolCalls {
			if ca, ha := c.ToolCalls[j].Function.Arguments, h.ToolCalls[j].Function.Arguments; ca != ha {
				gone.WriteString(ca)
				added.WriteString(ha)
				n++
			}
		}
	}
	count := func(s string) int {
		if s == "" {
			return 0
		}
		t, err := a.d.Client.Tokenize(ctx, s)
		if err != nil {
			return len(s) / 3
		}
		return t
	}
	saved := count(gone.String()) - count(added.String())
	if window := a.d.Model.MaxModelLen; saved < window/20 {
		return before, false
	}
	after := max(0, before-saved)
	a.emit(turn, event.Pruned, event.PrunedP{ThroughSeq: through, Outputs: n, TokensBefore: before, TokensAfter: after})
	return after, true
}

// Compact compacts now (the /compact command).
func (a *Agent) Compact(ctx context.Context) error {
	if a.Busy() {
		return ErrBusy
	}
	return a.compact(ctx, "", a.d.Cfg.Agent.KeepTurns)
}

func (a *Agent) compact(ctx context.Context, turn string, keep int) error {
	sess := a.Session()
	evs := sess.Store.Events()
	through, ok := compact.Boundary(evs, keep)
	if !ok && keep > 0 {
		// one long turn: summarize its older steps, keep the newest verbatim
		through, ok = compact.StepBoundary(evs, compactKeepSteps)
		if !ok {
			through, ok = compact.Boundary(evs, 0)
		}
	}
	if !ok {
		return errors.New("nothing to compact")
	}
	before := a.contextTokens(ctx)
	var upto []event.Envelope
	for _, e := range evs {
		if e.Seq <= through {
			upto = append(upto, e)
		}
	}
	older := history.Project(upto, history.Options{})
	method := "llm"
	summary, err := a.summarize(ctx, older)
	if err != nil || strings.TrimSpace(summary) == "" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		method, summary = "handoff", compact.Handoff(evs, through)
	}
	if plan := compact.LatestPlan(evs, through); plan != "" {
		summary += "\n\n## Plan (your latest todo list)\n" + plan
	}
	if task := compact.OpenTask(evs, through); task != "" {
		// the request still being worked on goes through word for word
		summary = "## Task in progress (the user's request, verbatim)\n" + task + "\n\n" + summary
	}
	// measure what remains: the summary plus the turns kept verbatim
	var kept []event.Envelope
	for _, e := range evs {
		if e.Seq > through {
			kept = append(kept, e)
		}
	}
	rest := summary + compact.Transcript(history.Project(kept, history.Options{}), 1<<30)
	after, err := a.d.Client.Tokenize(ctx, rest)
	if err != nil {
		after = len(rest) / 3
	}
	a.emit(turn, event.Compacted, event.CompactedP{Summary: summary, ThroughSeq: through, Method: method,
		TokensBefore: before, TokensAfter: after})
	return nil
}

// summarize asks the model for a handoff summary.
func (a *Agent) summarize(ctx context.Context, msgs []basalt.Message) (string, error) {
	window := a.d.Model.MaxModelLen
	budget := 200_000
	if window > 0 {
		budget = window * 2 // ~bytes for half the window at ~4 bytes/token
	}
	req := basalt.ChatRequest{Model: a.d.Model.ID, Effort: basalt.EffortNone, MaxTokens: 8192,
		SessionID: a.Session().ID + "-compact",
		Messages: []basalt.Message{
			{Role: basalt.RoleSystem, Text: "You write precise handoff summaries of coding sessions."},
			{Role: basalt.RoleUser, Text: "<conversation>\n" + compact.Transcript(msgs, budget) + "\n</conversation>\n\n" + compact.SummaryPrompt},
		}}
	sctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	res, err := a.d.Client.Stream(sctx, req, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Message.Text), nil
}

// UndoResult describes what /undo did.
type UndoResult struct {
	Prompt   string
	Restored []string
	HadFiles bool
}

// Undo rewinds the last turn: the conversation drops it and, if it changed
// files, the workspace is restored to its checkpoint.
func (a *Agent) Undo(ctx context.Context) (UndoResult, error) {
	if a.Busy() {
		return UndoResult{}, ErrBusy
	}
	sess := a.Session()
	evs := sess.Store.Events()
	type turnInfo struct {
		startSeq int64
		prompt   string
		ref      string
	}
	var stack []turnInfo
	lastCompact := int64(0)
	for _, e := range evs {
		switch p := e.Typed().(type) {
		case event.TurnStartedP:
			stack = append(stack, turnInfo{startSeq: e.Seq})
		case event.UserMessageP:
			if n := len(stack); n > 0 && stack[n-1].prompt == "" {
				stack[n-1].prompt = p.Text
				if p.Display != "" {
					stack[n-1].prompt = p.Display
				}
			}
		case event.CheckpointedP:
			if n := len(stack); n > 0 && stack[n-1].ref == "" {
				stack[n-1].ref = p.Ref
			}
		case event.UndoneP:
			for len(stack) > 0 && stack[len(stack)-1].startSeq > p.ToSeq {
				stack = stack[:len(stack)-1]
			}
		case event.CompactedP:
			lastCompact = e.Seq
		}
	}
	if len(stack) == 0 {
		return UndoResult{}, errors.New("nothing to undo")
	}
	t := stack[len(stack)-1]
	if t.startSeq < lastCompact {
		return UndoResult{}, errors.New("cannot undo past a compaction")
	}
	res := UndoResult{Prompt: t.prompt}
	a.mu.Lock()
	sh := a.shadow
	a.mu.Unlock()
	if t.ref != "" {
		if sh == nil {
			return res, errors.New("the turn changed files but checkpoints are unavailable")
		}
		changed, err := sh.Restore(ctx, t.ref)
		if err != nil {
			return res, fmt.Errorf("restore files: %w", err)
		}
		res.Restored, res.HadFiles = changed, true
	}
	a.emit("", event.Undone, event.UndoneP{ToSeq: t.startSeq - 1, Ref: t.ref, Prompt: t.prompt, Restored: res.Restored})
	return res, nil
}

// NewSession starts a fresh session in the same workspace.
func (a *Agent) NewSession() (*session.Session, error) {
	if a.Busy() {
		return nil, ErrBusy
	}
	role, effort := a.Role()
	s, err := a.d.Sessions.Create(event.SessionStartedP{Engine: a.d.Engine, Model: a.d.Model.ID, Role: role, Effort: effort, LostraVers: Version})
	if err != nil {
		return nil, err
	}
	a.switchTo(s)
	return s, nil
}

// SwitchSession resumes another session of this workspace.
func (a *Agent) SwitchSession(id string) (*session.Session, error) {
	if a.Busy() {
		return nil, ErrBusy
	}
	s, err := a.d.Sessions.Open(id)
	if err != nil {
		return nil, err
	}
	a.switchTo(s)
	return s, nil
}

// Fork copies the session (up to atSeq, 0 = everything) and switches to the copy.
func (a *Agent) Fork(ctx context.Context, atSeq int64) (*session.Session, error) {
	if a.Busy() {
		return nil, ErrBusy
	}
	cur := a.Session()
	s, err := a.d.Sessions.Fork(cur, atSeq)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	sh := a.shadow
	a.mu.Unlock()
	if sh != nil {
		_ = sh.Fork(ctx, "", s.ID)
	}
	a.switchTo(s)
	return s, nil
}

func (a *Agent) switchTo(s *session.Session) {
	a.mu.Lock()
	old := a.sess
	a.role = a.d.Cfg.Agent.Role
	a.effort = a.d.Cfg.Roles[a.role].Effort
	a.attach(s)
	a.mu.Unlock()
	if old != nil && old != s {
		_ = old.Close()
	}
	a.d.Bus.Emit("", event.SessionSwitched, event.SessionSwitchedP{ID: s.ID})
}

// SetTitle names the session.
func (a *Agent) SetTitle(title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("empty title")
	}
	sess := a.Session()
	if err := sess.UpdateMeta(func(m *session.Meta) { m.Title = title }); err != nil {
		return err
	}
	a.emit("", event.TitleSet, event.TitleSetP{Title: title})
	return nil
}

// maybeName updates metadata after a turn and auto-names new sessions.
func (a *Agent) maybeName() {
	sess := a.Session()
	evs := sess.Store.Events()
	turns, firstPrompt := 0, ""
	for _, e := range evs {
		if p, ok := e.Typed().(event.UserMessageP); ok {
			turns++
			if firstPrompt == "" {
				firstPrompt = p.Text
				if p.Display != "" {
					firstPrompt = p.Display
				}
			}
		}
	}
	_ = sess.UpdateMeta(func(m *session.Meta) {
		m.Turns = turns
		if m.Preview == "" {
			m.Preview = clip(oneLine(firstPrompt), 120)
		}
	})
	if sess.Meta().Title != "" || !a.d.Cfg.Sessions.AutoName || firstPrompt == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := a.d.Client.Stream(ctx, basalt.ChatRequest{Model: a.d.Model.ID, Effort: basalt.EffortNone, MaxTokens: 24,
		SessionID: sess.ID + "-title",
		Messages: []basalt.Message{
			{Role: basalt.RoleSystem, Text: "You name conversations. Reply with a 3 to 6 word title only: no quotes, no punctuation at the end."},
			{Role: basalt.RoleUser, Text: clip(firstPrompt, 2000)},
		}}, nil)
	title := ""
	if err == nil {
		title = strings.Trim(strings.TrimSpace(firstLine(res.Message.Text)), `"'.#* `)
	}
	if title == "" || len(title) > 80 {
		title = clip(oneLine(firstPrompt), 48)
	}
	_ = a.SetTitle(title)
}

// spawn runs a subagent: an in-memory loop with the role's (read-only) tools.
// Its messages are not persisted; only its final answer returns as the tool result.
func (a *Agent) spawn(ctx context.Context, roleName, task string) (string, error) {
	role, ok := a.d.Cfg.Roles[roleName]
	if !ok {
		return "", fmt.Errorf("unknown role %q", roleName)
	}
	active := a.d.Registry.Select(role.Tools, true)
	var names []string
	for _, t := range active {
		if t.Name() != "explore" {
			names = append(names, t.Name())
		}
	}
	active = a.d.Registry.Select(names, true)
	sys := "You are a read-only investigation subagent working for a coding agent. Use the tools to answer the task, " +
		"then reply with a concise, factual report: findings with path:line references, and nothing speculative. " +
		"Working directory: " + a.d.Cfg.Workspace
	msgs := []basalt.Message{{Role: basalt.RoleSystem, Text: sys}, {Role: basalt.RoleUser, Text: task}}
	effort := role.Effort
	if effort == "" {
		effort = basalt.EffortLow
	}
	sub := a.Session().ID + "-sub" + newTurnID()
	for step := 0; step < 24; step++ {
		res, err := a.d.Client.Stream(ctx, basalt.ChatRequest{Model: a.d.Model.ID, Messages: msgs, Tools: tools.Definitions(active),
			Effort: effort, SessionID: sub}, nil)
		if err != nil {
			return "", err
		}
		res.Message.ReasoningContent = ""
		msgs = append(msgs, res.Message)
		if len(res.Message.ToolCalls) == 0 {
			return res.Message.Text, nil
		}
		for _, tc := range res.Message.ToolCalls {
			out := "error: tool not available to the subagent"
			if t, ok := a.d.Registry.Get(tc.Function.Name); ok && allowed(active, tc.Function.Name) {
				r, err := t.Run(ctx, &tools.Env{Workspace: a.d.Cfg.Workspace, Gate: a.d.Gate,
					OutputLimit: a.d.Cfg.Agent.ToolOutputLimit / 2}, json.RawMessage(tc.Function.Arguments))
				if err != nil {
					out = "error: " + err.Error()
				} else {
					out = r.Output
				}
			}
			msgs = append(msgs, basalt.Message{Role: basalt.RoleTool, ToolCallID: tc.ID, Name: tc.Function.Name, Text: out})
		}
	}
	return "", errors.New("subagent did not finish within 24 steps")
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// PromptPart is one measured piece of the next request.
type PromptPart struct {
	Name   string
	Tokens int
}

// PromptStats tokenizes the pieces of the next request with the engine:
// system prompt sections, each tool definition, and the history.
func (a *Agent) PromptStats(ctx context.Context) ([]PromptPart, error) {
	req, _ := a.buildRequest()
	count := func(s string) (int, error) {
		return a.d.Client.Tokenize(ctx, s)
	}
	var out []PromptPart
	sys := req.Messages[0].Text
	// split the system prompt at its "# " headings
	sections := strings.Split(sys, "\n# ")
	for i, s := range sections {
		name := "instructions"
		if i > 0 {
			name = "system: " + firstLine(s)
			s = "# " + s
		}
		n, err := count(s)
		if err != nil {
			return nil, err
		}
		out = append(out, PromptPart{name, n})
	}
	for _, t := range req.Tools {
		b, _ := json.Marshal(t)
		n, err := count(string(b))
		if err != nil {
			return nil, err
		}
		out = append(out, PromptPart{"tool: " + t.Function.Name, n})
	}
	// exact counts from the engine: the real request, then without tools
	exact := func(r basalt.ChatRequest) (int, error) {
		r.MaxTokens, r.Effort, r.SessionID = 1, "none", ""
		res, err := a.d.Client.Stream(ctx, r, func(basalt.StreamEvent) {})
		if err != nil {
			return 0, err
		}
		return res.Usage.PromptTokens, nil
	}
	if full, err := exact(req); err == nil {
		bare := req
		bare.Tools = nil
		if noTools, err := exact(bare); err == nil {
			out = append(out, PromptPart{"= exact prompt (engine count)", full}, PromptPart{"= of which tools + tool template", full - noTools})
		}
	}
	var hist strings.Builder
	for _, m := range req.Messages[1:] {
		b, _ := json.Marshal(m)
		hist.Write(b)
	}
	if hist.Len() > 0 {
		n, err := count(hist.String())
		if err != nil {
			return nil, err
		}
		out = append(out, PromptPart{fmt.Sprintf("history (%d messages)", len(req.Messages)-1), n})
	}
	return out, nil
}

// parallel is how many requests the engine serves at once (cached).
func (a *Agent) parallel() int {
	a.slotsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.slots = 1
		if st, err := a.d.Client.Status(ctx); err == nil && st.Concurrency.Serving > 0 {
			a.slots = st.Concurrency.Serving
		}
	})
	return a.slots
}

// ErrNothingToRetry means the last turn did not fail.
var ErrNothingToRetry = errors.New("the last turn did not fail; nothing to retry")

// Retry re-runs the last turn when it ended in an error or was cancelled:
// the turn is undone (conversation and files) and its prompt, with its
// attachments, is submitted again.
func (a *Agent) Retry(ctx context.Context) error {
	if a.Busy() {
		return ErrBusy
	}
	var last *event.UserMessageP
	status := ""
	for _, e := range a.Session().Store.Events() {
		switch p := e.Typed().(type) {
		case event.UserMessageP:
			pp := p
			last = &pp
		case event.TurnDoneP:
			status = p.Status
		}
	}
	if last == nil || status == "" || status == "ok" {
		return ErrNothingToRetry
	}
	if _, err := a.Undo(ctx); err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	a.mu.Lock()
	a.queue = append(a.queue, queued{text: last.Text, display: last.Display, atts: last.Attachments})
	a.publishQueueLocked()
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
	return nil
}

// LastTurnFailed reports whether the most recent turn ended in an error.
func (a *Agent) LastTurnFailed() bool {
	evs := a.Session().Store.Events()
	for i := len(evs) - 1; i >= 0; i-- {
		if p, ok := evs[i].Typed().(event.TurnDoneP); ok {
			return p.Status == "error"
		}
	}
	return false
}
