// Package agent runs the turn loop: it builds requests from the event log,
// streams Basalt replies, runs tools behind the permission gate, checkpoints
// the workspace, compacts context and publishes everything on the bus.
//
// The TUI and headless runner drive it only through the exported command
// methods and observe it only through bus events.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/bus"
	"lostra/internal/checkpoint"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/gate"
	"lostra/internal/history"
	"lostra/internal/prompt"
	"lostra/internal/session"
	"lostra/internal/tools"
)

// Version is stamped into session_started events.
var Version = "2.0.0-dev"

// Deps are the agent's collaborators.
type Deps struct {
	Cfg      config.Config
	Dirs     config.Dirs
	Engine   string // profile name
	Client   *basalt.Client
	Model    basalt.Model
	Sessions *session.Manager
	Registry *tools.Registry
	Gate     *gate.Gate
	Bus      *bus.Bus
	// AfterEdit hooks LSP diagnostics into edit/write (optional).
	AfterEdit func(ctx context.Context, path string) string
	// BeforeRequest runs before each turn talks to the engine (wakes a parked model).
	BeforeRequest func(ctx context.Context) error
}

// Agent is the session runtime.
type Agent struct {
	d Deps

	mu        sync.Mutex
	slotsOnce sync.Once
	slots     int
	sess      *session.Session
	shadow    *checkpoint.Shadow
	role      string
	effort    string
	pills     []string
	queue     []queued
	running   bool
	cancel    context.CancelFunc
	approvals map[string]chan gate.Answer
	rules     []prompt.Rule
	skills    []prompt.Skill
	wake      chan struct{}
	closed    chan struct{}
	wg        sync.WaitGroup
	idle      *sync.Cond

	approvalSeq atomic.Int64
	headless    bool
}

type queued struct {
	text    string
	display string
	atts    []event.Attachment
}

// New builds an agent around an open session.
func New(d Deps, sess *session.Session) *Agent {
	a := &Agent{d: d, approvals: map[string]chan gate.Answer{}, wake: make(chan struct{}, 1), closed: make(chan struct{})}
	a.idle = sync.NewCond(&a.mu)
	a.role = d.Cfg.Agent.Role
	a.effort = d.Cfg.Roles[a.role].Effort
	a.reloadContext()
	a.attach(sess)
	d.Gate.SetPrompter(a.prompt)
	a.d.Registry.Add(tools.SkillTool{Lookup: a.skillBody, Names: a.skillNames})
	a.wg.Add(1)
	go a.worker()
	return a
}

// SetHeadless makes approvals fall back to the gate's auto mode instead of prompting.
func (a *Agent) SetHeadless(v bool) { a.mu.Lock(); a.headless = v; a.mu.Unlock() }

// reloadContext re-reads rules and skills from disk.
func (a *Agent) reloadContext() {
	ws := a.d.Cfg.Workspace
	a.rules = prompt.LoadRules(ws, a.d.Dirs.Config, a.d.Cfg.Agent.Rules, a.d.Cfg.Agent.DisableRuleFiles)
	a.skills = prompt.LoadSkills(prompt.SkillDirs(ws, a.d.Dirs.Config))
}

// attach makes sess current and restores per-session settings from its log.
func (a *Agent) attach(sess *session.Session) {
	a.sess = sess
	a.d.Bus.SetStore(sess.Store, sess.ID)
	a.shadow = nil
	if sh, err := checkpoint.Open(context.Background(), a.d.Sessions.ShadowDir(), a.d.Cfg.Workspace, sess.ID); err == nil {
		a.shadow = sh
	}
	a.pills = nil
	for _, e := range sess.Store.Events() {
		switch p := e.Typed().(type) {
		case event.SettingChangedP:
			switch p.Key {
			case "role":
				// a resumed session never comes back in full access unless
				// lostra was started in it
				if r, ok := a.d.Cfg.Roles[p.Value]; ok && (!r.FullAccess || a.d.Cfg.Roles[a.d.Cfg.Agent.Role].FullAccess) {
					a.role = p.Value
				}
			case "effort":
				a.effort = p.Value
			}
		case event.PillsChangedP:
			a.pills = a.pills[:0]
			for _, pl := range p.Pills {
				a.pills = append(a.pills, pl.Path)
			}
		}
	}
	a.d.Gate.SetFullAccess(a.d.Cfg.Roles[a.role].FullAccess)
}

// --- read-only accessors (for the UI) ---

// Session returns the current session.
func (a *Agent) Session() *session.Session { a.mu.Lock(); defer a.mu.Unlock(); return a.sess }

// Role returns the active role and effort.
func (a *Agent) Role() (role, effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.role, a.effort
}

// Pills returns pinned files.
func (a *Agent) Pills() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.pills...)
}

// Busy reports whether a turn is running.
func (a *Agent) Busy() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.running }

// Pending reports a turn running or queued (Busy can lag a Submit).
func (a *Agent) Pending() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running || len(a.queue) > 0
}

// Model returns the served model.
func (a *Agent) Model() basalt.Model { return a.d.Model }

// Config returns the configuration.
func (a *Agent) Config() config.Config { return a.d.Cfg }

// Skills returns discovered skills.
func (a *Agent) Skills() []prompt.Skill {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]prompt.Skill(nil), a.skills...)
}

// Rules returns loaded rule files.
func (a *Agent) Rules() []prompt.Rule {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]prompt.Rule(nil), a.rules...)
}

// Sessions returns the session manager.
func (a *Agent) Sessions() *session.Manager { return a.d.Sessions }

// Client returns the Basalt client.
func (a *Agent) Client() *basalt.Client { return a.d.Client }

// Gate returns the permission gate.
func (a *Agent) Gate() *gate.Gate { return a.d.Gate }

// Registry returns the tool registry.
func (a *Agent) Registry() *tools.Registry { return a.d.Registry }

func (a *Agent) skillBody(name string) (string, bool) {
	for _, s := range a.Skills() {
		if s.Name == name {
			b, err := s.Body()
			return b, err == nil
		}
	}
	return "", false
}

func (a *Agent) skillNames() []string {
	var out []string
	for _, s := range a.Skills() {
		out = append(out, s.Name)
	}
	return out
}

// --- commands ---

// Attachment is media to attach to a prompt, from disk or clipboard.
type Attachment struct {
	Name      string
	MIME      string
	Data      []byte
	FPS       float64
	MaxFrames int
}

// Submit queues a prompt. display is what the user typed when text is an
// expansion (skill, command); empty means same as text.
func (a *Agent) Submit(text, display string, atts []Attachment) error {
	a.mu.Lock()
	sess := a.sess
	a.mu.Unlock()
	var saved []event.Attachment
	for _, at := range atts {
		kind := "image"
		if strings.HasPrefix(at.MIME, "video/") {
			kind = "video"
		}
		if !a.d.Model.Accepts(kind) {
			return fmt.Errorf("model %s does not accept %s input", a.d.Model.ID, kind)
		}
		sa, err := sess.SaveMedia(at.Name, at.MIME, at.Data)
		if err != nil {
			return err
		}
		sa.FPS, sa.MaxFrames = at.FPS, at.MaxFrames
		saved = append(saved, sa)
	}
	a.mu.Lock()
	a.queue = append(a.queue, queued{text: text, display: display, atts: saved})
	a.publishQueueLocked()
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
	return nil
}

func (a *Agent) publishQueueLocked() {
	var q []string
	for _, x := range a.queue {
		t := x.display
		if t == "" {
			t = x.text
		}
		q = append(q, t)
	}
	a.d.Bus.Emit("", event.QueueChanged, event.QueueChangedP{Queued: q, Busy: a.running})
}

// DropQueued removes queued prompts (all when i < 0) and returns their text.
func (a *Agent) DropQueued(i int) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	if i < 0 {
		for _, q := range a.queue {
			out = append(out, q.text)
		}
		a.queue = nil
	} else if i < len(a.queue) {
		out = []string{a.queue[i].text}
		a.queue = append(a.queue[:i], a.queue[i+1:]...)
	}
	a.publishQueueLocked()
	return out
}

// Cancel stops the running turn (the Basalt request is aborted by closing its connection).
func (a *Agent) Cancel() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
		return true
	}
	return false
}

// AnswerNow asks Basalt to end the current thinking block and answer.
func (a *Agent) AnswerNow(ctx context.Context) error {
	a.mu.Lock()
	id, running := a.sess.ID, a.running
	a.mu.Unlock()
	if !running {
		return errors.New("nothing is running")
	}
	return a.d.Client.AnswerNow(ctx, id)
}

// Resolve answers a pending approval request.
func (a *Agent) Resolve(id string, ans gate.Answer) {
	a.mu.Lock()
	ch, ok := a.approvals[id]
	delete(a.approvals, id)
	a.mu.Unlock()
	if ok {
		ch <- ans
	}
}

// prompt is the gate's interactive prompter: it publishes an approval request
// and waits for Resolve or cancellation.
func (a *Agent) prompt(ctx context.Context, r gate.Request, suggested string) (gate.Answer, error) {
	a.mu.Lock()
	if a.headless {
		a.mu.Unlock()
		return gate.Answer{Allow: false, Feedback: "not approved (headless run without --yes)"}, nil
	}
	id := "ap" + strconv.FormatInt(a.approvalSeq.Add(1), 10)
	ch := make(chan gate.Answer, 1)
	a.approvals[id] = ch
	a.mu.Unlock()
	a.d.Bus.Emit("", event.ApprovalRequest, event.ApprovalRequestP{ID: id, Tool: r.Tool, Target: r.Target,
		Summary: r.Summary, Diff: r.Diff, Hunks: r.Hunks, Pattern: suggested})
	defer a.d.Bus.Emit("", event.ApprovalCleared, event.ApprovalClearedP{ID: id})
	select {
	case ans := <-ch:
		return ans, nil
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.approvals, id)
		a.mu.Unlock()
		return gate.Answer{}, ctx.Err()
	}
}

// SetRole switches the active role (and its default effort).
func (a *Agent) SetRole(role string) error {
	r, ok := a.d.Cfg.Roles[role]
	if !ok {
		return fmt.Errorf("unknown role %q", role)
	}
	a.mu.Lock()
	a.role = role
	a.d.Gate.SetFullAccess(r.FullAccess)
	if r.FullAccess {
		// approvals already waiting go through too
		for id, ch := range a.approvals {
			ch <- gate.Answer{Allow: true, ByRule: "yeet"}
			delete(a.approvals, id)
		}
	}
	if r.Effort != "" {
		a.effort = r.Effort
	}
	eff := a.effort
	a.mu.Unlock()
	a.d.Bus.Emit("", event.SettingChanged, event.SettingChangedP{Key: "role", Value: role})
	a.d.Bus.Emit("", event.SettingChanged, event.SettingChangedP{Key: "effort", Value: eff})
	return nil
}

// SetEffort sets the reasoning effort ("" cycles to the next level).
func (a *Agent) SetEffort(effort string) (string, error) {
	a.mu.Lock()
	if effort == "" {
		next := 0
		for i, e := range basalt.Efforts {
			if e == a.effort {
				next = (i + 1) % len(basalt.Efforts)
			}
		}
		effort = basalt.Efforts[next]
	}
	valid := false
	for _, e := range basalt.Efforts {
		valid = valid || e == effort
	}
	if !valid {
		a.mu.Unlock()
		return "", fmt.Errorf("effort must be one of %s", strings.Join(basalt.Efforts, ", "))
	}
	a.effort = effort
	a.mu.Unlock()
	a.d.Bus.Emit("", event.SettingChanged, event.SettingChangedP{Key: "effort", Value: effort})
	return effort, nil
}

// Pin adds (or with remove, drops) a pinned file.
func (a *Agent) Pin(path string, remove bool) error {
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(a.d.Cfg.Workspace, path)
	}
	if !remove {
		if st, err := os.Stat(abs); err != nil || st.IsDir() {
			return fmt.Errorf("cannot pin %s: not a readable file", path)
		}
	}
	rel, err := filepath.Rel(a.d.Cfg.Workspace, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = abs
	}
	a.mu.Lock()
	var next []string
	for _, p := range a.pills {
		if p != rel {
			next = append(next, p)
		}
	}
	if !remove {
		next = append(next, rel)
	}
	a.pills = next
	var pl []event.Pill
	for _, p := range next {
		pl = append(pl, event.Pill{Path: p})
	}
	a.mu.Unlock()
	_, err = a.d.Bus.Emit("", event.PillsChanged, event.PillsChangedP{Pills: pl})
	return err
}

// ReloadContext re-reads rules and skills (e.g. after editing AGENTS.md).
func (a *Agent) ReloadContext() {
	a.mu.Lock()
	a.reloadContext()
	a.mu.Unlock()
}

// Notice writes an informational line to the transcript.
func (a *Agent) Notice(level, text string) {
	a.d.Bus.Emit("", event.Notice, event.NoticeP{Level: level, Text: text})
}

// WaitIdle blocks until no turn is running and the queue is empty.
func (a *Agent) WaitIdle() {
	a.mu.Lock()
	for a.running || len(a.queue) > 0 {
		a.idle.Wait()
	}
	a.mu.Unlock()
}

// Close stops the worker after cancelling any running turn.
func (a *Agent) Close() {
	a.Cancel()
	select {
	case <-a.closed:
	default:
		close(a.closed)
	}
	a.wg.Wait()
}

// --- worker ---

func (a *Agent) worker() {
	defer a.wg.Done()
	for {
		a.mu.Lock()
		if len(a.queue) == 0 {
			a.running = false
			a.idle.Broadcast()
			a.mu.Unlock()
			select {
			case <-a.wake:
				continue
			case <-a.closed:
				return
			}
		}
		q := a.queue[0]
		a.queue = a.queue[1:]
		ctx, cancel := context.WithCancel(context.Background())
		a.running, a.cancel = true, cancel
		a.publishQueueLocked()
		a.mu.Unlock()

		a.runTurn(ctx, q)
		cancel()

		a.mu.Lock()
		a.cancel = nil
		a.mu.Unlock()
		a.maybeName()
		select {
		case <-a.closed:
			a.mu.Lock()
			a.running = false
			a.idle.Broadcast()
			a.mu.Unlock()
			return
		default:
		}
	}
}

// requestParts snapshots what a request needs.
func (a *Agent) requestParts() (sess *session.Session, role config.Role, roleName, effort string, pills []string, rules []prompt.Rule, skills []prompt.Skill) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sess, a.d.Cfg.Roles[a.role], a.role, a.effort, append([]string(nil), a.pills...),
		append([]prompt.Rule(nil), a.rules...), append([]prompt.Skill(nil), a.skills...)
}

// activeTools returns the tools for the current role.
func (a *Agent) activeTools(role config.Role) []tools.Tool {
	return a.d.Registry.Select(role.Tools, role.ReadOnly)
}

// buildRequest assembles the next chat request from the event log.
func (a *Agent) buildRequest() (basalt.ChatRequest, []tools.Tool) {
	sess, role, roleName, effort, pills, rules, skills := a.requestParts()
	active := a.activeTools(role)
	var names []string
	for _, t := range active {
		names = append(names, t.Name())
	}
	var media []string
	for _, m := range []string{"image", "video"} {
		if a.d.Model.Accepts(m) {
			media = append(media, m)
		}
	}
	if len(skills) > 0 && !contains(names, "skill") {
		skills = nil // role cannot load skills: don't advertise them
	}
	sys := prompt.Build(prompt.Input{Workspace: a.d.Cfg.Workspace, Model: a.d.Model.ID, Role: roleName,
		RolePrompt: role.Prompt, Rules: rules, Skills: skills, Pills: pills, Tools: names, Media: media})
	msgs := append([]basalt.Message{{Role: basalt.RoleSystem, Text: sys}},
		history.Project(sess.Store.Events(), history.Options{Media: sess.LoadMedia, KeepReasoning: true})...)
	req := basalt.ChatRequest{Model: a.d.Model.ID, Messages: msgs, Tools: tools.Definitions(active),
		MaxTokens: a.d.Cfg.Agent.MaxTokens, Effort: effort, SessionID: sess.ID,
		ReasoningBudget: a.d.Cfg.Agent.ThinkingBudget[effort]}
	req.Temperature, req.TopP, req.TopK = role.Temperature, role.TopP, role.TopK
	return req, active
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func (a *Agent) emit(turn string, t event.Type, p any) event.Envelope {
	e, err := a.d.Bus.Emit(turn, t, p)
	if err != nil {
		// persisting failed: surface it, the turn continues in memory
		a.d.Bus.Publish(event.New(a.d.Bus.Session(), turn, event.Notice, event.NoticeP{Level: "error", Text: "event log write failed: " + err.Error()}))
	}
	return e
}

func newTurnID() string { return "t" + strconv.FormatInt(time.Now().UnixNano(), 36) }
