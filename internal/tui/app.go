// Package tui is lostra's terminal client. It drives the agent only through
// its command methods and renders only what arrives on the bus.
package tui

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"lostra/internal/agent"
	"lostra/internal/bus"
	"lostra/internal/commands"
	"lostra/internal/config"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/gate"
)

// Options configure the TUI.
type Options struct {
	Cfg    config.Config
	Bus    *bus.Bus
	Engine *engine.Supervisor // may be nil
	// Boot starts/attaches the engine and builds the agent; runs in the background.
	Boot func(ctx context.Context) (*agent.Agent, error)
}

type (
	busMsg    struct{ evs []event.Envelope }
	bootedMsg struct {
		ag  *agent.Agent
		err error
	}
	ctxMsg     struct{ used, window int }
	cmdDoneMsg struct{ err error }
	sayMsg     struct{ level, text string }
	tickMsg    time.Time
	clipImgMsg struct {
		atts []agent.Attachment
		err  error
	}
	sessionsMsg struct{ items []pickItem }
)

// Model is the root Bubble Tea model.
type Model struct {
	opt    Options
	ctx    context.Context
	th     Theme
	md     Markdown
	ag     *agent.Agent
	waking atomic.Bool // a warm-resume wake is in flight
	sub    *bus.Sub
	tr     *Transcript
	vp     viewport.Model
	in     textarea.Model
	w, h   int

	booting bool
	bootErr error
	follow  bool
	status  statusState

	approvals   []*approvalView
	feedbackFor string

	modal       modalKind
	mp          picker
	modalScroll int
	engineLog   string

	comp      *picker
	compStart int

	history []string
	histIdx int
	draft   string

	attachments []agent.Attachment
	quitArmed   time.Time
	quitting    bool
	lastCtxPoll time.Time
}

// New builds the model.
func New(ctx context.Context, opt Options) *Model {
	th := NewTheme(opt.Cfg.UI.Theme)
	in := textarea.New()
	in.Placeholder = "Ask lostra…  (/ commands · @ files · ? help)"
	in.ShowLineNumbers = false
	in.Prompt = "  "
	in.SetHeight(1)
	in.CharLimit = 0
	in.MaxHeight = 12
	in.Focus()
	m := &Model{opt: opt, ctx: ctx, th: th, md: Markdown{t: th}, in: in, booting: true, follow: true,
		tr: newTranscript(opt.Cfg.UI.ShowReasoning), sub: opt.Bus.Subscribe(), histIdx: -1}
	m.tr.media = m.loadMedia
	imageMode = detectImageMode(opt.Cfg.UI.Images)
	m.vp = viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	m.vp.MouseWheelEnabled = true
	m.vp.MouseWheelDelta = 3
	m.status.role = opt.Cfg.Agent.Role
	m.status.fullRoles = map[string]bool{}
	for n, r := range opt.Cfg.Roles {
		m.status.fullRoles[n] = r.FullAccess
	}
	m.history = loadHistory()
	return m
}

// Init starts boot, the bus pump and the ticker.
func (m *Model) Init() tea.Cmd {
	boot := func() tea.Msg {
		ag, err := m.opt.Boot(m.ctx)
		return bootedMsg{ag: ag, err: err}
	}
	return tea.Batch(boot, m.waitBus(), tick(), textarea.Blink)
}

func tick() tea.Cmd { return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) }) }

func (m *Model) waitBus() tea.Cmd {
	sub := m.sub
	return func() tea.Msg {
		evs := sub.Next()
		if evs == nil {
			return nil
		}
		return busMsg{evs: evs}
	}
}

func (m *Model) pollCtx() tea.Cmd {
	ag := m.ag
	if ag == nil {
		return nil
	}
	m.lastCtxPoll = time.Now()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		u, w := ag.ContextUse(ctx)
		return ctxMsg{used: u, window: w}
	}
}

// Update handles messages.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.tr.Invalidate()
		m.layout()
	case bootedMsg:
		m.booting = false
		if msg.err != nil {
			m.bootErr = msg.err
			m.tr.add(&block{kind: bNotice, level: "error", text: "engine: " + msg.err.Error()})
			m.tr.add(&block{kind: bNotice, level: "info", text: "fix the engine profile (lostra --check-config) and restart; ctrl+c quits"})
		} else {
			m.ag = msg.ag
			m.rebuild()
			r, e := m.ag.Role()
			m.status.role, m.status.effort = r, e
			m.status.model = m.ag.Model().ID
			m.status.pills = len(m.ag.Pills())
			m.status.session = m.ag.Session().ID
			m.status.title = m.ag.Session().Meta().Title
			m.status.engine.Phase = "ready"
			cmds = append(cmds, m.pollCtx())
		}
		m.refresh()
	case busMsg:
		changed := false
		for _, e := range msg.evs {
			if m.applyEvent(e, &cmds) {
				changed = true
			}
		}
		if changed {
			m.refresh()
		}
		cmds = append(cmds, m.waitBus())
	case ctxMsg:
		m.status.ctxUsed, m.status.ctxWindow = msg.used, msg.window
	case cmdDoneMsg:
		if msg.err != nil {
			m.tr.add(&block{kind: bNotice, level: "error", text: msg.err.Error()})
			m.refresh()
		}
		cmds = append(cmds, m.pollCtx())
	case sayMsg:
		m.tr.add(&block{kind: bNotice, level: msg.level, text: msg.text})
		m.refresh()
	case tickMsg:
		cmds = append(cmds, tick())
		if m.ag != nil && m.ag.Busy() && time.Since(m.lastCtxPoll) > 5*time.Second {
			cmds = append(cmds, m.pollCtx())
		}
	case sessionsMsg:
		m.mp = picker{items: msg.items}
	case clipImgMsg:
		if msg.err != nil {
			m.tr.add(&block{kind: bNotice, level: "warn", text: "paste image: " + msg.err.Error()})
		} else {
			m.attachments = append(m.attachments, msg.atts...)
		}
		m.layout()
	case tea.MouseWheelMsg:
		var c tea.Cmd
		m.vp, c = m.vp.Update(msg)
		m.follow = m.vp.AtBottom()
		cmds = append(cmds, c)
	case tea.PasteMsg:
		if m.modal == modalNone && len(m.approvals) == 0 {
			// Terminals paste only text: an image-only clipboard arrives
			// empty, and copied image files arrive as paths or file:// URIs.
			if strings.TrimSpace(msg.Content) == "" {
				cmds = append(cmds, pasteImage(false))
			} else if atts := pastedMediaFiles(m.opt.Cfg.Workspace, msg.Content); len(atts) > 0 {
				m.attachments = append(m.attachments, atts...)
				m.layout()
			} else {
				m.in.InsertString(msg.Content)
				m.layout()
			}
		}
	case tea.KeyPressMsg:
		if c := m.onKey(msg); c != nil {
			cmds = append(cmds, c)
		}
	default:
		var c tea.Cmd
		m.in, c = m.in.Update(msg)
		cmds = append(cmds, c)
	}
	if m.quitting {
		return m, tea.Quit
	}
	if seq := takeKittyPending(); seq != "" {
		// image data goes out before the frame that shows its placeholders
		cmds = append([]tea.Cmd{tea.Raw(seq)}, cmds...)
	}
	return m, tea.Batch(cmds...)
}

// applyEvent folds a bus event into UI state.
func (m *Model) applyEvent(e event.Envelope, cmds *[]tea.Cmd) bool {
	switch p := e.Typed().(type) {
	case event.EngineStatusP:
		if p.Phase != "info" {
			m.status.engine = p
		}
		if m.booting {
			m.tr.add(&block{kind: bNotice, level: "info", text: engineLine(p)})
			return true
		}
		if p.Phase == string(engine.PhaseFailed) || p.Phase == string(engine.PhaseStopped) || p.Phase == string(engine.PhaseReady) || p.Phase == "info" ||
			p.Phase == string(engine.PhaseAsleep) || p.Phase == string(engine.PhaseWaking) {
			m.tr.add(&block{kind: bNotice, level: "info", text: engineLine(p)})
			return true
		}
		return false
	case event.TelemetryP:
		s := p.Snapshot
		m.status.snap = &s
		return false
	case event.ApprovalRequestP:
		m.approvals = append(m.approvals, newApproval(p))
		m.layout()
		return true
	case event.ApprovalClearedP:
		for i, a := range m.approvals {
			if a.req.ID == p.ID {
				m.approvals = append(m.approvals[:i], m.approvals[i+1:]...)
				break
			}
		}
		if m.feedbackFor == p.ID {
			m.feedbackFor = ""
		}
		m.layout()
		return true
	case event.QueueChangedP:
		m.status.queued, m.status.busy = len(p.Queued), p.Busy
		return false
	case event.SessionSwitchedP:
		m.rebuild()
		if m.ag != nil {
			r, ef := m.ag.Role()
			m.status.role, m.status.effort = r, ef
			m.status.pills = len(m.ag.Pills())
			m.status.session = p.ID
			m.status.title = m.ag.Session().Meta().Title
			*cmds = append(*cmds, m.pollCtx())
		}
		return true
	case event.SettingChangedP:
		switch p.Key {
		case "role":
			entering := m.status.fullRoles[p.Value] && !m.status.fullRoles[m.status.role]
			m.status.role = p.Value
			if entering {
				m.tr.add(&block{kind: bNotice, level: "warn",
					text: "yeet: full access on. Tool calls run without asking (deny rules still apply); shift+tab leaves it"})
				return true
			}
		case "effort":
			m.status.effort = p.Value
		}
		return false
	case event.PillsChangedP:
		m.status.pills = len(p.Pills)
		return false
	case event.TitleSetP:
		m.status.title = p.Title
		return false
	case event.TurnDoneP:
		*cmds = append(*cmds, m.pollCtx())
		m.status.prefill = ""
	case event.PromptProgressP:
		m.tr.Apply(e)
		m.status.prefill = m.tr.prefill
		return false
	case event.UndoneP:
		if p.Prompt != "" && strings.TrimSpace(m.in.Value()) == "" {
			m.in.SetValue(p.Prompt)
			m.layout()
		}
	}
	if e.Type == event.Delta {
		m.status.prefill = ""
	}
	changed := m.tr.Apply(e)
	if m.status.wrapping && (e.Type == event.TurnDone || !m.tr.thinking()) {
		m.status.wrapping = false
	}
	return changed
}

func engineLine(p event.EngineStatusP) string {
	s := "engine " + p.Phase
	if p.Percent >= 0 && p.Phase == "loading" {
		s += fmt.Sprintf(" %.0f%%", p.Percent)
	}
	if p.Message != "" {
		s += ": " + p.Message
	}
	return s
}

// rebuild reloads the transcript from the current session log.
// loadMedia reads an attachment of the current session for previews.
func (m *Model) loadMedia(a event.Attachment) ([]byte, error) {
	if m.ag == nil {
		return nil, errors.New("no session")
	}
	return m.ag.Session().LoadMedia(a)
}

func (m *Model) rebuild() {
	m.tr = newTranscript(m.tr.showReason)
	m.tr.media = m.loadMedia
	m.approvals = nil
	if m.ag == nil {
		return
	}
	for _, e := range m.ag.Session().Store.Events() {
		m.tr.Apply(e)
	}
	m.follow = true
	m.refresh()
}

// refresh re-renders the transcript into the viewport.
func (m *Model) refresh() {
	if m.w == 0 {
		return
	}
	content := m.tr.Render(m.th, m.md, m.w-2)
	if m.booting {
		content += "\n\n" + m.th.Dim.Render("starting Basalt…")
	} else if m.tr.prefill != "" {
		content += "\n" + m.th.Subtle.Render(m.tr.prefill)
	}
	m.vp.SetContent(content)
	if m.follow {
		m.vp.GotoBottom()
	}
}

func (m *Model) layout() {
	if m.w == 0 {
		return
	}
	lines := strings.Count(m.in.Value(), "\n") + 1
	m.in.SetHeight(min(max(1, lines), 8))
	m.in.SetWidth(m.w - 2)
	m.vp.SetWidth(m.w)
	h := m.h - m.chromeHeight()
	m.vp.SetHeight(max(3, h))
	m.refresh()
}

func (m *Model) approvalHeight() int {
	if len(m.approvals) == 0 {
		return 0
	}
	return min(m.h/2, 26)
}

func (m *Model) chromeHeight() int {
	h := m.in.Height() + 2 + 1 // input box borders + status
	h += len(m.attachPane())
	if m.comp != nil {
		h += min(8, len(m.comp.visible())) + 1
	}
	if n := m.approvalHeight(); n > 0 {
		h += n
	}
	return h
}

// --- keys ---

func (m *Model) onKey(k tea.KeyPressMsg) tea.Cmd {
	if e := m.opt.Engine; e != nil {
		e.Touch()
		if e.Parked() && !m.waking.Swap(true) {
			// warm resume: start waking while the user is still typing
			go func() {
				defer m.waking.Store(false)
				_ = e.EnsureAwake(m.ctx)
			}()
		}
	}
	key := k.String()
	// global
	switch key {
	case "ctrl+c":
		return m.ctrlC()
	}
	if m.modal != modalNone {
		return m.modalKey(k)
	}
	if len(m.approvals) > 0 && m.feedbackFor == "" {
		if c, handled := m.approvalKey(k); handled {
			return c
		}
	}
	if m.comp != nil {
		switch key {
		case "up", "ctrl+p":
			m.comp.move(-1)
			return nil
		case "down", "ctrl+n":
			m.comp.move(1)
			return nil
		case "tab", "enter":
			if it, ok := m.comp.selected(); ok {
				m.acceptCompletion(it, key == "enter")
				if key == "enter" && strings.HasPrefix(it.key, "/") {
					return m.submit()
				}
				return nil
			}
		case "esc":
			m.comp = nil
			m.layout()
			return nil
		}
	}
	switch key {
	case "esc":
		if m.ag != nil && m.ag.Cancel() {
			return nil
		}
		m.attachments = nil
		m.layout()
		return nil
	case "enter":
		return m.submit()
	case "backspace":
		if m.in.Value() == "" && len(m.attachments) > 0 {
			m.attachments = m.attachments[:len(m.attachments)-1]
			m.layout()
			return nil
		}
	case "alt+enter", "shift+enter", "ctrl+j":
		m.in.InsertString("\n")
		m.layout()
		return nil
	case "pgup":
		m.vp.PageUp()
		m.follow = false
		return nil
	case "pgdown":
		m.vp.PageDown()
		m.follow = m.vp.AtBottom()
		return nil
	case "ctrl+u":
		m.vp.HalfPageUp()
		m.follow = false
		return nil
	case "ctrl+d":
		m.vp.HalfPageDown()
		m.follow = m.vp.AtBottom()
		return nil
	case "home":
		if m.in.Value() == "" {
			m.vp.GotoTop()
			m.follow = false
			return nil
		}
	case "end":
		if m.in.Value() == "" {
			m.vp.GotoBottom()
			m.follow = true
			return nil
		}
	case "ctrl+o":
		m.tr.ToggleExpandLast()
		m.refresh()
		return nil
	case "ctrl+y":
		m.tr.ToggleReasoning()
		m.refresh()
		return nil
	case "ctrl+t":
		if m.ag != nil {
			return m.runAsync(func() error { _, err := m.ag.SetEffort(""); return err })
		}
	case "shift+tab":
		if m.ag != nil {
			return m.runAsync(func() error { return m.ag.SetRole(nextRole(m.ag)) })
		}
	case "ctrl+g":
		return m.answerNow()
	case "ctrl+r":
		m.openSessions()
		return m.loadSessions()
	case "ctrl+p":
		m.openPills()
		return nil
	case "ctrl+e":
		m.OpenEngine()
		return nil
	case "ctrl+v", "alt+v", "ctrl+shift+v":
		return pasteImage(true)
	case "up":
		if m.in.Line() == 0 && len(m.history) > 0 {
			if m.histIdx == -1 {
				m.draft = m.in.Value()
				m.histIdx = len(m.history)
			}
			if m.histIdx > 0 {
				m.histIdx--
				m.in.SetValue(m.history[m.histIdx])
				m.layout()
			}
			return nil
		}
	case "down":
		if m.histIdx >= 0 && m.in.Line() == m.in.LineCount()-1 {
			m.histIdx++
			if m.histIdx >= len(m.history) {
				m.histIdx = -1
				m.in.SetValue(m.draft)
			} else {
				m.in.SetValue(m.history[m.histIdx])
			}
			m.layout()
			return nil
		}
	case "?":
		if m.in.Value() == "" {
			m.OpenHelp()
			return nil
		}
	}
	var c tea.Cmd
	m.in, c = m.in.Update(k)
	m.updateCompletion()
	m.layout()
	return c
}

func nextRole(ag *agent.Agent) string {
	order := []string{"build", "plan", "chat", "yeet"}
	cur, _ := ag.Role()
	for i, r := range order {
		if r == cur {
			return order[(i+1)%len(order)]
		}
	}
	return order[0]
}

func (m *Model) ctrlC() tea.Cmd {
	if m.modal != modalNone {
		m.modal = modalNone
		return nil
	}
	if m.ag != nil && m.ag.Cancel() {
		return nil
	}
	if m.in.Value() != "" || len(m.attachments) > 0 {
		m.in.Reset()
		m.attachments = nil
		m.comp = nil
		m.layout()
		return nil
	}
	if time.Since(m.quitArmed) < 2*time.Second {
		m.quitting = true
		return tea.Quit
	}
	m.quitArmed = time.Now()
	m.tr.add(&block{kind: bNotice, level: "info", text: "press ctrl+c again to quit"})
	m.refresh()
	return nil
}

func (m *Model) approvalKey(k tea.KeyPressMsg) (tea.Cmd, bool) {
	a := m.approvals[0]
	key := k.String()
	if a.hunkMode {
		switch key {
		case "j", "down":
			a.cursor = min(a.cursor+1, len(a.req.Hunks)-1)
		case "k", "up":
			a.cursor = max(a.cursor-1, 0)
		case "space", " ":
			a.accepted[a.cursor] = !a.accepted[a.cursor]
		case "enter":
			m.resolve(a, gate.Answer{Allow: true, Hunks: a.accepted})
		case "esc":
			a.hunkMode = false
		default:
			return nil, true
		}
		return nil, true
	}
	switch key {
	case "y":
		m.resolve(a, gate.Answer{Allow: true})
	case "a":
		m.resolve(a, gate.Answer{Allow: true, Always: true})
	case "n":
		m.resolve(a, gate.Answer{Allow: false})
	case "e":
		m.feedbackFor = a.req.ID
		m.in.Placeholder = "why deny? (enter sends feedback to the model)"
	case "h":
		if len(a.req.Hunks) > 1 {
			a.hunkMode = true
		}
	case "s":
		a.split = !a.split
	case "pgdown":
		a.scroll += 10
	case "pgup":
		a.scroll = max(0, a.scroll-10)
	case "esc":
		m.resolve(a, gate.Answer{Allow: false, Feedback: "cancelled by user"})
	default:
		return nil, false
	}
	m.layout()
	return nil, true
}

func (m *Model) resolve(a *approvalView, ans gate.Answer) {
	if m.ag != nil {
		m.ag.Resolve(a.req.ID, ans)
	}
	for i, x := range m.approvals {
		if x == a {
			m.approvals = append(m.approvals[:i], m.approvals[i+1:]...)
			break
		}
	}
	m.layout()
}

func (m *Model) modalKey(k tea.KeyPressMsg) tea.Cmd {
	key := k.String()
	if key == "esc" {
		m.modal = modalNone
		m.layout()
		return nil
	}
	switch m.modal {
	case modalHelp:
		switch key {
		case "down", "j":
			m.modalScroll++
		case "up", "k":
			m.modalScroll = max(0, m.modalScroll-1)
		case "pgdown":
			m.modalScroll += 10
		case "pgup":
			m.modalScroll = max(0, m.modalScroll-10)
		default:
			m.modal = modalNone
		}
	case modalEngine:
		switch key {
		case "s":
			return m.runCommand("/engine sleep")
		case "w":
			return m.runCommand("/engine wake")
		case "r":
			m.modal = modalNone
			return m.runCommand("/engine restart")
		}
	case modalSessions, modalPills:
		switch key {
		case "up", "ctrl+p":
			m.mp.move(-1)
		case "down", "ctrl+n":
			m.mp.move(1)
		case "enter":
			it, ok := m.mp.selected()
			if m.modal == modalSessions && ok {
				m.modal = modalNone
				return m.runCommand("/sessions " + it.key)
			}
			if m.modal == modalPills {
				if m.mp.filter != "" && !ok {
					f := m.mp.filter
					m.mp.filter = ""
					return m.runAsync(func() error { return m.ag.Pin(f, false) }, m.reloadPills)
				}
				if ok && strings.HasPrefix(it.key, "+") {
					return m.runAsync(func() error { return m.ag.Pin(strings.TrimPrefix(it.key, "+"), false) }, m.reloadPills)
				}
			}
		case "ctrl+x", "delete":
			if it, ok := m.mp.selected(); ok {
				if m.modal == modalPills {
					return m.runAsync(func() error { return m.ag.Pin(it.key, true) }, m.reloadPills)
				}
				if it.key != m.status.session {
					return m.runAsync(func() error { return m.ag.Sessions().Delete(it.key) }, m.loadSessions())
				}
			}
		case "ctrl+f":
			if m.modal == modalSessions {
				m.modal = modalNone
				return m.runCommand("/fork")
			}
		case "backspace":
			if m.mp.filter != "" {
				m.mp.filter = m.mp.filter[:len(m.mp.filter)-1]
				if m.modal == modalPills {
					m.reloadPills()
				}
			}
		default:
			if t := k.Text; t != "" {
				m.mp.filter += t
				m.mp.cursor = 0
				if m.modal == modalPills {
					m.reloadPills()
				}
			}
		}
	}
	return nil
}

// --- submit & commands ---

func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.in.Value())
	if m.feedbackFor != "" {
		id := m.feedbackFor
		m.feedbackFor = ""
		m.in.Reset()
		m.in.Placeholder = "Ask lostra…  (/ commands · @ files · ? help)"
		for _, a := range m.approvals {
			if a.req.ID == id {
				m.resolve(a, gate.Answer{Allow: false, Feedback: text})
			}
		}
		return nil
	}
	if text == "" && len(m.attachments) == 0 {
		return nil
	}
	m.comp = nil
	m.pushHistory(text)
	m.in.Reset()
	m.layout()
	if commands.IsCommand(text) {
		return m.runCommand(text)
	}
	if m.ag == nil {
		m.tr.add(&block{kind: bNotice, level: "warn", text: "the engine is not ready yet"})
		m.refresh()
		return nil
	}
	body, atts, err := expandMentions(m.opt.Cfg.Workspace, text)
	if err != nil {
		m.tr.add(&block{kind: bNotice, level: "error", text: err.Error()})
		m.refresh()
		return nil
	}
	atts = append(m.attachments, atts...)
	m.attachments = nil
	display := ""
	if body != text {
		display = text
	}
	if err := m.ag.Submit(body, display, atts); err != nil {
		m.tr.add(&block{kind: bNotice, level: "error", text: err.Error()})
		m.refresh()
	}
	m.follow = true
	return nil
}

func (m *Model) runCommand(line string) tea.Cmd {
	if m.ag == nil {
		if strings.HasPrefix(line, "/quit") || strings.HasPrefix(line, "/exit") || line == "/q" {
			m.quitting = true
			return tea.Quit
		}
		return func() tea.Msg { return cmdDoneMsg{err: errors.New("the engine is not ready yet")} }
	}
	name, args, _ := strings.Cut(strings.TrimPrefix(line, "/"), " ")
	if uiOnly(name, strings.TrimSpace(args)) {
		// panels and clipboard: run on the UI goroutine
		ui := &uiHooks{m: m}
		env := &commands.Env{Ctx: m.ctx, Agent: m.ag, Engine: m.opt.Engine, UI: ui, Say: func(l, t string) {
			m.tr.add(&block{kind: bNotice, level: l, text: t})
		}}
		err := commands.Run(env, line)
		m.refresh()
		cmds := ui.cmds
		if err != nil {
			cmds = append(cmds, func() tea.Msg { return cmdDoneMsg{err: err} })
		}
		if m.quitting {
			return tea.Quit
		}
		return tea.Batch(cmds...)
	}
	ag, eng, ctx := m.ag, m.opt.Engine, m.ctx
	ui := &uiHooks{m: m, async: true}
	return func() tea.Msg {
		env := &commands.Env{Ctx: ctx, Agent: ag, Engine: eng, UI: ui, Say: func(l, t string) { ag.Notice(l, t) }}
		return cmdDoneMsg{err: commands.Run(env, line)}
	}
}

func uiOnly(name, args string) bool {
	switch name {
	case "help", "?", "quit", "exit", "q", "copy":
		return true
	case "sessions", "resume", "pin", "engine":
		return args == ""
	}
	return false
}

// runAsync runs fn off the UI goroutine; extra cmds run after it.
func (m *Model) runAsync(fn func() error, after ...any) tea.Cmd {
	cmds := []tea.Cmd{func() tea.Msg { return cmdDoneMsg{err: fn()} }}
	for _, a := range after {
		switch x := a.(type) {
		case tea.Cmd:
			cmds = append(cmds, x)
		case func():
			cmds = append(cmds, func() tea.Msg { time.Sleep(50 * time.Millisecond); x(); return nil })
		}
	}
	return tea.Sequence(cmds...)
}

// uiHooks implements commands.UI.
type uiHooks struct {
	m     *Model
	async bool
	cmds  []tea.Cmd
}

func (u *uiHooks) OpenSessions() {
	u.m.openSessions()
	u.cmds = append(u.cmds, u.m.loadSessions())
}
func (u *uiHooks) OpenPills()  { u.m.openPills() }
func (u *uiHooks) OpenHelp()   { u.m.OpenHelp() }
func (u *uiHooks) OpenEngine() { u.m.OpenEngine() }
func (u *uiHooks) SetInput(text string) {
	if !u.async {
		u.m.in.SetValue(text)
	}
}
func (u *uiHooks) Copy(text string) error {
	u.cmds = append(u.cmds, tea.SetClipboard(text))
	return nil
}
func (u *uiHooks) Quit() { u.m.quitting = true }

func (m *Model) openSessions() {
	m.modal = modalSessions
	m.mp = picker{}
}

func (m *Model) loadSessions() tea.Cmd {
	ag := m.ag
	cur := m.status.session
	if ag == nil {
		return nil
	}
	return func() tea.Msg {
		metas, err := ag.Sessions().List()
		if err != nil {
			return sayMsg{"error", err.Error()}
		}
		return sessionsMsg{items: sessionItems(metas, cur)}
	}
}

func (m *Model) openPills() {
	m.modal = modalPills
	m.mp = picker{}
	m.reloadPills()
}

func (m *Model) reloadPills() {
	if m.ag == nil {
		return
	}
	var items []pickItem
	for _, p := range m.ag.Pills() {
		items = append(items, pickItem{key: p, label: p, detail: "pinned · ctrl+x unpin"})
	}
	if m.mp.filter != "" {
		for _, c := range fileCompletions(m.opt.Cfg.Workspace, m.mp.filter, 10) {
			if !strings.HasSuffix(c.key, "/") {
				items = append(items, pickItem{key: "+" + c.key, label: c.key, detail: "enter to pin"})
			}
		}
	}
	m.mp.items = items
}

// OpenHelp shows the help panel.
func (m *Model) OpenHelp() { m.modal = modalHelp; m.modalScroll = 0 }

// OpenEngine shows the engine panel.
func (m *Model) OpenEngine() {
	m.modal = modalEngine
	if m.opt.Engine != nil {
		m.engineLog = m.opt.Engine.LogTail(40)
	}
}

// --- completion ---

func (m *Model) updateCompletion() {
	v := m.in.Value()
	m.comp = nil
	if strings.HasPrefix(v, "/") && !strings.Contains(v, " ") && !strings.Contains(v, "\n") {
		var items []pickItem
		for _, c := range commands.Complete(v) {
			items = append(items, pickItem{key: "/" + c.Name, label: "/" + c.Name + " " + c.Args, detail: c.Help})
		}
		if len(items) > 0 && !(len(items) == 1 && items[0].key == v) {
			m.comp = &picker{items: items}
			m.compStart = 0
		}
		return
	}
	// @ mention at the end of the input
	i := strings.LastIndexAny(v, " \n\t")
	word := v[i+1:]
	if strings.HasPrefix(word, "@") {
		items := fileCompletions(m.opt.Cfg.Workspace, word[1:], 50)
		if len(items) > 0 {
			m.comp = &picker{items: items}
			m.compStart = i + 1
		}
	}
}

func (m *Model) acceptCompletion(it pickItem, enter bool) {
	v := m.in.Value()
	if strings.HasPrefix(it.key, "/") {
		m.in.SetValue(it.key + " ")
		if enter {
			m.in.SetValue(it.key)
		}
	} else {
		m.in.SetValue(v[:m.compStart] + "@" + it.key)
		if !strings.HasSuffix(it.key, "/") {
			m.in.InsertString(" ")
		}
	}
	m.in.CursorEnd()
	m.updateCompletion()
	m.layout()
}

// --- history ---

func historyPath() string {
	return filepath.Join(config.DefaultDirs().State, "history")
}

func loadHistory() []string {
	b, err := os.ReadFile(historyPath())
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\x1e") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) > 500 {
		out = out[len(out)-500:]
	}
	return out
}

func (m *Model) pushHistory(s string) {
	m.histIdx = -1
	if s == "" || (len(m.history) > 0 && m.history[len(m.history)-1] == s) {
		return
	}
	m.history = append(m.history, s)
	_ = os.MkdirAll(filepath.Dir(historyPath()), 0o700)
	if f, err := os.OpenFile(historyPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.WriteString(s + "\x1e")
		f.Close()
	}
}

// --- mentions & media ---

// expandMentions turns @path tokens for media files into attachments; text
// file mentions stay in the prompt for the model to read.
func expandMentions(ws, text string) (string, []agent.Attachment, error) {
	var atts []agent.Attachment
	fields := strings.Fields(text)
	body := text
	for _, f := range fields {
		if !strings.HasPrefix(f, "@") || len(f) < 2 {
			continue
		}
		p := strings.TrimRight(f[1:], ",.;:)")
		mime := mediaMIME(p)
		if mime == "" {
			continue
		}
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(ws, p)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return "", nil, fmt.Errorf("attach %s: %w", p, err)
		}
		if len(data) > 64<<20 {
			return "", nil, fmt.Errorf("attach %s: larger than 64 MiB", p)
		}
		atts = append(atts, agent.Attachment{Name: filepath.Base(p), MIME: mime, Data: data})
		body = strings.Replace(body, f, "["+filepath.Base(p)+"]", 1)
	}
	return body, atts, nil
}

// clipboard image types in order of preference.
var clipImageTypes = []string{"image/png", "image/jpeg", "image/webp", "image/gif", "image/bmp"}

// pasteImage reads an image from the system clipboard (wl-paste or xclip).
// When explicit is false (an empty terminal paste) a clipboard without an
// image is ignored silently.
func pasteImage(explicit bool) tea.Cmd {
	return func() tea.Msg {
		data, mime, err := readClipboardImage()
		if err != nil {
			if !explicit && errors.Is(err, errNoClipImage) {
				return nil
			}
			return clipImgMsg{err: err}
		}
		ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif", "image/bmp": ".bmp"}[mime]
		return clipImgMsg{atts: []agent.Attachment{{Name: "clipboard-" + time.Now().Format("150405") + ext, MIME: mime, Data: data}}}
	}
}

var errNoClipImage = errors.New("no image on the clipboard")

func readClipboardImage() ([]byte, string, error) {
	wayland := os.Getenv("WAYLAND_DISPLAY") != ""
	var list *exec.Cmd
	if wayland {
		list = exec.Command("wl-paste", "--list-types")
	} else {
		list = exec.Command("xclip", "-selection", "clipboard", "-t", "TARGETS", "-o")
	}
	out, err := list.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			if wayland {
				return nil, "", errors.New("wl-paste not found (install wl-clipboard)")
			}
			return nil, "", errors.New("xclip not found (install xclip)")
		}
		return nil, "", errNoClipImage // empty clipboard
	}
	types := map[string]bool{}
	for _, t := range strings.Fields(string(out)) {
		types[t] = true
	}
	for _, t := range clipImageTypes {
		if !types[t] {
			continue
		}
		var get *exec.Cmd
		if wayland {
			get = exec.Command("wl-paste", "--no-newline", "--type", t)
		} else {
			get = exec.Command("xclip", "-selection", "clipboard", "-t", t, "-o")
		}
		data, err := get.Output()
		if err == nil && len(data) > 0 {
			if len(data) > 64<<20 {
				return nil, "", errors.New("clipboard image is larger than 64 MiB")
			}
			return data, t, nil
		}
	}
	return nil, "", errNoClipImage
}

// pastedMediaFiles attaches pasted text when every line is an existing
// image/video file (absolute, ~/, workspace-relative or file:// URI).
func pastedMediaFiles(ws, text string) []agent.Attachment {
	var atts []agent.Attachment
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		p := strings.Trim(strings.TrimSpace(line), "'\"")
		if p == "" {
			continue
		}
		if u, err := url.Parse(p); err == nil && u.Scheme == "file" {
			p = u.Path
		} else if strings.HasPrefix(p, "~/") {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, p[2:])
		} else if !filepath.IsAbs(p) {
			p = filepath.Join(ws, p)
		}
		mime := mediaMIME(p)
		if mime == "" {
			return nil
		}
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() || fi.Size() > 64<<20 {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		atts = append(atts, agent.Attachment{Name: filepath.Base(p), MIME: mime, Data: data})
	}
	return atts
}

// answerNow asks Basalt to end the reasoning phase and answer.
func (m *Model) answerNow() tea.Cmd {
	say := func(text string) {
		m.tr.add(&block{kind: bNotice, level: "info", text: text})
		m.refresh()
	}
	switch {
	case m.ag == nil || !m.ag.Busy():
		say("answer now: nothing is running")
		return nil
	case !m.tr.thinking():
		say("answer now: the model is not thinking right now")
		return nil
	case m.status.wrapping:
		return nil
	}
	m.status.wrapping = true
	say("answer now: asked the model to stop thinking and answer")
	return m.runAsync(func() error { return m.ag.AnswerNow(m.ctx) })
}
