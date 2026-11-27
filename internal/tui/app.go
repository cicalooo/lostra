package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/bus"
	"lostra/internal/clipboard"
	"lostra/internal/config"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/files"
	"lostra/internal/runtime"
	"lostra/internal/sessioncrypto"
	"lostra/internal/sessions"
	"lostra/internal/skills"
	"lostra/internal/state"
	"lostra/internal/tools"
)

type eventMsg struct {
	env event.Envelope
}

type busClosedMsg struct{}

type frameTickMsg struct{}

type activityTickMsg struct{}

type fileIndexReadyMsg struct{}

type engineLimitsAppliedMsg struct {
	err       error
	restarted bool
}

type profileAppliedMsg struct {
	prof      config.Profile
	restarted bool
	err       error
}

type newSessionMsg struct {
	sessionID string
	err       error
}

type sessionSwitchedMsg struct {
	state *state.SessionState
	title string
	err   error
}

type clipboardCopiedMsg struct {
	label string
	chars int
	err   error
}

var mentionRegexp = regexp.MustCompile(`@([A-Za-z0-9_./\\-]+)`)

// Model is the reactive Bubble Tea v2 TUI client for lostra.
type Model struct {
	cfg     config.Config
	theme   Theme
	sub     *bus.Subscription
	rt      *runtime.Runtime
	indexer *files.Indexer
	state   *state.SessionState

	viewport viewport.Model
	drawerVP viewport.Model
	input    textarea.Model
	cards    *cardRenderer

	width  int
	height int

	autoFollow            bool
	dirty                 bool
	tickScheduled         bool
	activityTickScheduled bool
	spinFrame             int
	activityStart         time.Time
	lastEventAt           time.Time
	focusedCardID         string
	diffReview            *DiffReviewState

	selector          ModelSelectorState
	switcher          SessionSwitcherState
	vramModal         VRAMModalState
	profileModal      ProfileModalState
	helpOpen          bool
	sessionIdx        *sessions.Indexer
	sessionCodec      *sessioncrypto.Codec
	pillBarFocused    bool
	pillSelectedIdx   int
	drawerOpen        bool
	drawerUserToggled bool

	pickerOpen    bool
	pickerQuery   string
	pickerSkills  []skills.Skill
	pickerMatches []files.Match
	pickerIdx     int
	cwd           string

	slashMatches []SlashCommand
	slashIdx     int

	cmdHistory   []string
	historyIdx   int
	historyDraft string

	stagedImages     []StagedImage
	stagedImageCache map[string]StagedImage

	toast      string
	toastUntil time.Time

	selection     TextSelection
	lastClickTime time.Time
	lastClickX    int
	lastClickY    int
	clickCount    int
	copyClipboard func(string) error
}

// NewModel creates a Bubble Tea v2 Model wired to cfg, SessionState, bus
// subscription, optional Runtime, and optional workspace file Indexer.
func NewModel(cfg config.Config, st *state.SessionState, sub *bus.Subscription, rt *runtime.Runtime, indexer *files.Indexer) Model {
	if st == nil {
		st = state.NewSessionState()
	}

	vp := viewport.New(viewport.WithWidth(80), viewport.WithHeight(16))
	vp.SoftWrap = true
	vp.MouseWheelEnabled = true
	vp.MouseWheelDelta = 3

	dvp := viewport.New(viewport.WithWidth(30), viewport.WithHeight(16))
	dvp.SoftWrap = false
	dvp.MouseWheelEnabled = true
	dvp.MouseWheelDelta = 3

	ta := textarea.New()
	ta.Placeholder = "Ask lostra... (Enter: send/queue, Ctrl+Enter: steer, Tab: default/PLAN/YEET, Ctrl+M: model, Alt+V: paste)"
	ta.ShowLineNumbers = false
	ta.Prompt = "┃ "
	ta.SetHeight(3)
	ta.SetWidth(76)
	ta.KeyMap.InsertNewline = key.NewBinding(
		key.WithKeys("shift+enter", "alt+enter"),
		key.WithHelp("shift+enter", "insert newline"),
	)
	ta.Focus()

	theme := ThemeByName(cfg.UI.Theme)
	applyInputTheme(&ta, theme)

	initHistory := seedCommandHistory(st)
	var sessionCodec *sessioncrypto.Codec
	if rt != nil {
		sessionCodec = rt.SessionCodec()
	}
	m := Model{
		cfg:              cfg,
		theme:            theme,
		sub:              sub,
		rt:               rt,
		indexer:          indexer,
		sessionCodec:     sessionCodec,
		state:            st.Clone(),
		viewport:         vp,
		drawerVP:         dvp,
		input:            ta,
		cards:            newCardRenderer(),
		width:            80,
		height:           24,
		autoFollow:       true,
		dirty:            true,
		cwd:              st.CWD,
		cmdHistory:       initHistory,
		historyIdx:       len(initHistory),
		stagedImageCache: make(map[string]StagedImage),
	}
	if m.state.PendingDiff != nil {
		m.diffReview = NewDiffReviewState(*m.state.PendingDiff)
	}
	m.layout()
	m.syncViewport()
	return m
}

// SetSessionIndexer attaches a persistent session indexer for /sessions (Ctrl+R).
func (m *Model) SetSessionIndexer(idx *sessions.Indexer) {
	m.sessionIdx = idx
}

// SetSessionCodec attaches a session encryption codec for clipboard images.
func (m *Model) SetSessionCodec(codec *sessioncrypto.Codec) {
	m.sessionCodec = codec
}

// Init starts listening for bus events and refreshes the @file workspace index.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitForBusEvent(m.sub)}
	if m.indexer != nil {
		cmds = append(cmds, func() tea.Msg {
			_ = m.indexer.Refresh()
			return fileIndexReadyMsg{}
		})
	}
	return tea.Batch(cmds...)
}

func waitForBusEvent(sub *bus.Subscription) tea.Cmd {
	if sub == nil {
		return nil
	}
	return func() tea.Msg {
		env, ok := <-sub.Events()
		if !ok {
			return busClosedMsg{}
		}
		return eventMsg{env: env}
	}
}

func scheduleFrameTick(fps int) tea.Cmd {
	if fps < 30 {
		fps = 30
	} else if fps > 60 {
		fps = 60
	}
	interval := time.Second / time.Duration(fps)
	return tea.Tick(interval, func(time.Time) tea.Msg {
		return frameTickMsg{}
	})
}

func scheduleActivityTick() tea.Cmd {
	return tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg {
		return activityTickMsg{}
	})
}

func hasRunningSubagent(st *state.SessionState) bool {
	if st == nil {
		return false
	}
	for _, sa := range st.SubAgents {
		if sa != nil && !sa.Done {
			return true
		}
	}
	return false
}

func (m Model) isActivityActive() bool {
	if m.state == nil {
		return false
	}
	return m.state.Streaming ||
		m.state.Engine.State == "loading" ||
		m.state.Engine.State == "busy" ||
		hasRunningSubagent(m.state)
}

func (m Model) activityStatus() ActivityStatus {
	var act ActivityStatus
	act.SpinFrame = m.spinFrame
	if m.isActivityActive() {
		now := time.Now()
		if !m.activityStart.IsZero() {
			act.Elapsed = now.Sub(m.activityStart)
		}
		if !m.lastEventAt.IsZero() {
			act.IdleDuration = now.Sub(m.lastEventAt)
		} else if !m.activityStart.IsZero() {
			act.IdleDuration = now.Sub(m.activityStart)
		}
	}
	return act
}

// Update handles terminal resize, scrolling, role/model switching, context pill
// bar controls, sub-agent drawer, inline permission/diff review, @file picker,
// and prompt input.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.selection.Clear()
		m.layout()
		m.dirty = true
		m.syncViewport()
		return m, nil

	case fileIndexReadyMsg:
		if m.pickerOpen {
			m.refreshPicker()
		}
		return m, nil

	case frameTickMsg:
		m.tickScheduled = false
		if m.dirty {
			m.syncViewport()
			m.dirty = false
		}
		if m.state.Streaming && !m.tickScheduled {
			m.tickScheduled = true
			return m, scheduleFrameTick(m.cfg.UI.FPS)
		}
		return m, nil

	case activityTickMsg:
		m.activityTickScheduled = false
		if m.isActivityActive() {
			m.spinFrame++
			m.syncViewport()
			m.activityTickScheduled = true
			return m, scheduleActivityTick()
		}
		return m, nil

	case eventMsg:
		m.lastEventAt = time.Now()
		m.applyEnvelope(msg.env)
		if m.sub != nil {
			for i := 0; i < 64; i++ {
				select {
				case nextEnv, ok := <-m.sub.Events():
					if !ok {
						m.syncViewport()
						m.dirty = false
						return m, nil
					}
					m.applyEnvelope(nextEnv)
				default:
					i = 64
				}
			}
		}
		if m.isActivityActive() {
			if m.activityStart.IsZero() {
				m.activityStart = time.Now()
			}
		} else {
			m.activityStart = time.Time{}
		}
		m.layout()
		m.dirty = true
		cmds := []tea.Cmd{waitForBusEvent(m.sub)}
		if !m.tickScheduled {
			m.tickScheduled = true
			cmds = append(cmds, scheduleFrameTick(m.cfg.UI.FPS))
		}
		if m.isActivityActive() && !m.activityTickScheduled {
			m.activityTickScheduled = true
			cmds = append(cmds, scheduleActivityTick())
		}
		return m, tea.Batch(cmds...)

	case busClosedMsg:
		m.syncViewport()
		m.dirty = false
		return m, nil

	case engineLimitsAppliedMsg:
		if msg.err != nil {
			m.setToast("VRAM limits error: " + msg.err.Error())
		} else if msg.restarted {
			m.setToast("Applied VRAM limits & restarted UnbiasedStrata")
		} else {
			m.setToast("Applied VRAM limits")
		}
		m.layout()
		return m, nil

	case profileAppliedMsg:
		if msg.err != nil {
			m.setToast("Profile error: " + msg.err.Error())
		} else {
			m.applyLocalProfileUIState(msg.prof)
			if msg.restarted {
				m.setToast("Applied profile " + msg.prof.Name + " & restarted engine")
			} else {
				m.setToast("Applied profile " + msg.prof.Name)
			}
		}
		m.layout()
		return m, nil

	case newSessionMsg:
		if msg.err != nil {
			m.setToast("New session failed: " + msg.err.Error())
		} else if m.sessionIdx != nil {
			_, _ = m.sessionIdx.Refresh()
		}
		m.layout()
		return m, nil

	case sessionSwitchedMsg:
		if msg.err != nil {
			m.setToast("Load session failed: " + msg.err.Error())
			m.layout()
			return m, nil
		}
		if msg.state != nil {
			var prevEngine event.EngineStatusPayload
			if m.state != nil {
				prevEngine = m.state.Engine
			}
			m.state = msg.state.Clone()
			m.state.Engine = prevEngine
			m.focusedCardID = ""
			m.diffReview = nil
			m.pillSelectedIdx = 0
			m.pillBarFocused = false
			m.stagedImages = nil
			m.cmdHistory = seedCommandHistory(m.state)
			m.historyIdx = len(m.cmdHistory)
			m.historyDraft = ""
			m.autoFollow = true
			m.cards = newCardRenderer()
			m.selection.Clear()
			m.syncViewport()
		}
		if m.sessionIdx != nil {
			_, _ = m.sessionIdx.Refresh()
		}
		label := msg.title
		if label == "" && m.state != nil {
			label = m.state.SessionID
		}
		if label != "" {
			m.setToast("Loaded session: " + label)
		}
		m.layout()
		return m, nil

	case clipboardCopiedMsg:
		if msg.err != nil {
			m.setToast(fmt.Sprintf("Copied %s (%d chars via OSC52)", msg.label, msg.chars))
		}
		return m, nil

	case tea.MouseClickMsg:
		return m.handleMouseClick(msg)

	case tea.MouseMotionMsg:
		return m.handleMouseMotion(msg)

	case tea.MouseReleaseMsg:
		return m.handleMouseRelease(msg)

	case tea.MouseWheelMsg:
		mouse := msg.Mouse()
		if m.drawerWidth(m.width) > 0 && mouse.X >= m.mainColumnWidth() {
			var cmd tea.Cmd
			m.drawerVP, cmd = m.drawerVP.Update(msg)
			return m, cmd
		}
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		if mouse.Button == tea.MouseWheelUp {
			m.autoFollow = false
		} else if m.viewport.AtBottom() {
			m.autoFollow = true
		}
		return m, cmd

	case tea.KeyPressMsg:
		if isCtrlShiftC(msg) {
			if m.selection.HasSelection() {
				if txt := m.selectedText(); txt != "" {
					return m, m.copyTextCmd(txt, "selection")
				}
			}
			txt := ExtractLastCopyableText(m.state)
			if txt == "" {
				m.setToast("Nothing to copy yet")
				return m, nil
			}
			return m, m.copyTextCmd(txt, "last reply")
		}

		switch msg.String() {
		case "ctrl+c":
			if m.selection.HasSelection() {
				txt := m.selectedText()
				m.selection.Clear()
				if txt != "" {
					return m, m.copyTextCmd(txt, "selection (Ctrl+C again to quit)")
				}
				return m, nil
			}
			return m, tea.Quit

		case "ctrl+b":
			m.drawerOpen = !m.drawerOpen
			m.drawerUserToggled = true
			m.layout()
			m.syncViewport()
			return m, nil

		case "ctrl+v":
			if m.rt != nil && !m.vramModal.Open && m.cfg.Vision.ClipboardEnabled && clipboard.HasImage() {
				m.pasteClipboard()
				return m, nil
			}
			if m.vramModal.Open {
				m.vramModal.Open = false
			} else {
				m.openVRAMModal()
			}
			m.layout()
			return m, nil

		case "alt+v":
			m.pasteClipboard()
			return m, nil

		case "ctrl+y":
			if m.selection.HasSelection() {
				if txt := m.selectedText(); txt != "" {
					return m, m.copyTextCmd(txt, "selection")
				}
			}
			txt := ExtractLastCopyableText(m.state)
			if txt == "" {
				m.setToast("Nothing to copy yet")
				return m, nil
			}
			return m, m.copyTextCmd(txt, "last reply")

		case "f2":
			m.toggleMouseCapture()
			return m, nil

		case "f1":
			m.helpOpen = !m.helpOpen
			m.layout()
			return m, nil

		case "ctrl+m":
			if m.selector.Open {
				m.selector.Open = false
			} else {
				role := m.activeRole()
				prov, mod, eff := m.activeModelInfo(role)
				var providers []string
				if m.rt != nil {
					providers = m.rt.AvailableProviders()
				} else {
					for k := range m.cfg.Providers {
						providers = append(providers, k)
					}
				}
				m.selector.OpenWith(providers, prov, mod, config.EffortLevel(eff))
			}
			m.layout()
			return m, nil

		case "ctrl+r":
			if m.switcher.Open {
				m.switcher.Open = false
			} else {
				activeID := ""
				if m.state != nil {
					activeID = m.state.SessionID
				}
				m.switcher.OpenWithActive(m.sessionIdx, activeID)
			}
			m.layout()
			return m, nil

		case "ctrl+l":
			if m.profileModal.Open {
				m.profileModal.Open = false
			} else {
				m.openProfileModal()
			}
			m.layout()
			return m, nil

		case "ctrl+p":
			if len(m.state.ContextPills) > 0 {
				m.pillBarFocused = !m.pillBarFocused
				if m.pillSelectedIdx >= len(m.state.ContextPills) {
					m.pillSelectedIdx = 0
				}
			} else {
				m.pillBarFocused = false
			}
			m.layout()
			return m, nil

		case "ctrl+x":
			if m.rt != nil {
				m.rt.CancelAllSubagents()
			}
			return m, nil

		case "ctrl+t":
			m.toggleFocusedCard(state.ItemThought)
			return m, nil

		case "ctrl+o":
			m.toggleFocusedCard(state.ItemTool)
			return m, nil

		case "alt+up":
			if m.switcher.Open {
				return m, m.handleSwitcherKey(msg)
			}
			m.cycleFocusedCard(-1)
			return m, nil

		case "alt+down":
			if m.switcher.Open {
				return m, m.handleSwitcherKey(msg)
			}
			m.cycleFocusedCard(1)
			return m, nil

		case "pgup", "ctrl+u":
			if m.switcher.Open {
				return m, m.handleSwitcherKey(msg)
			}
			m.viewport.PageUp()
			m.autoFollow = false
			return m, nil

		case "pgdown", "ctrl+d":
			if m.switcher.Open {
				return m, m.handleSwitcherKey(msg)
			}
			m.viewport.PageDown()
			if m.viewport.AtBottom() {
				m.autoFollow = true
			}
			return m, nil

		case "alt+pgup", "shift+pgup":
			if m.drawerWidth(m.width) > 0 {
				m.drawerVP.PageUp()
			}
			return m, nil

		case "alt+pgdown", "shift+pgdown":
			if m.drawerWidth(m.width) > 0 {
				m.drawerVP.PageDown()
			}
			return m, nil

		case "end", "ctrl+g":
			m.viewport.GotoBottom()
			m.autoFollow = true
			return m, nil
		}

		if m.helpOpen {
			switch msg.String() {
			case "esc", "f1", "enter":
				m.helpOpen = false
				m.layout()
			}
			return m, nil
		}

		if m.vramModal.Open {
			return m.handleVRAMKey(msg)
		}

		if m.profileModal.Open {
			return m.handleProfileKey(msg)
		}

		if m.switcher.Open {
			return m, m.handleSwitcherKey(msg)
		}

		if m.selector.Open {
			m.handleSelectorKey(msg)
			return m, nil
		}

		if m.pillBarFocused {
			if m.handlePillBarKey(msg.String()) {
				return m, nil
			}
		}

		if m.state.PendingPermission != nil {
			if handled := m.handlePermissionKey(msg.String()); handled {
				return m, nil
			}
		}

		if m.diffReview != nil {
			if handled := m.handleDiffKey(msg.String()); handled {
				return m, nil
			}
		}

		if len(m.slashMatches) > 0 {
			switch msg.String() {
			case "up":
				m.slashIdx = (m.slashIdx - 1 + len(m.slashMatches)) % len(m.slashMatches)
				return m, nil
			case "down":
				m.slashIdx = (m.slashIdx + 1) % len(m.slashMatches)
				return m, nil
			case "tab":
				if m.slashIdx >= 0 && m.slashIdx < len(m.slashMatches) {
					m.input.Reset()
					m.input.InsertString(m.slashMatches[m.slashIdx].Name + " ")
					m.slashMatches = nil
					m.slashIdx = 0
					m.syncStagedImages()
					m.layout()
				}
				return m, nil
			case "enter":
				if m.slashIdx >= 0 && m.slashIdx < len(m.slashMatches) && strings.TrimSpace(m.input.Value()) != m.slashMatches[m.slashIdx].Name {
					m.input.Reset()
					m.input.InsertString(m.slashMatches[m.slashIdx].Name)
				}
				m.slashMatches = nil
				m.slashIdx = 0
				cmd := m.submitInput(false)
				return m, cmd
			case "esc":
				m.slashMatches = nil
				m.slashIdx = 0
				m.layout()
				return m, nil
			}
		}

		if m.pickerOpen {
			totalPicker := len(m.pickerSkills) + len(m.pickerMatches)
			switch msg.String() {
			case "up":
				if totalPicker > 0 {
					m.pickerIdx = (m.pickerIdx - 1 + totalPicker) % totalPicker
				}
				return m, nil
			case "down":
				if totalPicker > 0 {
					m.pickerIdx = (m.pickerIdx + 1) % totalPicker
				}
				return m, nil
			case "tab", "enter":
				if totalPicker > 0 {
					m.applyPickerSelection()
				} else {
					m.pickerOpen = false
				}
				m.syncStagedImages()
				m.layout()
				return m, nil
			case "esc":
				m.pickerOpen = false
				m.layout()
				return m, nil
			}
		}

		switch msg.String() {
		case "up":
			if len(m.cmdHistory) > 0 && (m.historyIdx < len(m.cmdHistory) || m.input.LineCount() <= 1 || m.input.Line() == 0) {
				if m.historyIdx == len(m.cmdHistory) {
					m.historyDraft = m.input.Value()
				}
				if m.historyIdx > 0 {
					m.historyIdx--
				}
				m.setInputText(m.cmdHistory[m.historyIdx])
				return m, nil
			}

		case "down":
			if m.historyIdx < len(m.cmdHistory) && (m.input.LineCount() <= 1 || m.input.Line() >= m.input.LineCount()-1) {
				m.historyIdx++
				if m.historyIdx >= len(m.cmdHistory) {
					m.historyIdx = len(m.cmdHistory)
					m.setInputText(m.historyDraft)
					m.historyDraft = ""
				} else {
					m.setInputText(m.cmdHistory[m.historyIdx])
				}
				return m, nil
			}

		case "tab":
			m.toggleRole()
			return m, nil

		case "esc":
			if m.selection.HasSelection() {
				m.selection.Clear()
				return m, nil
			}
			m.stopAgent()
			return m, nil

		case "ctrl+enter", "ctrl+j":
			cmd := m.submitInput(true)
			return m, cmd

		case "enter":
			cmd := m.submitInput(false)
			return m, cmd
		}

		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.refreshPicker()
		m.refreshSlashPalette()
		m.syncStagedImages()
		m.layout()
		return m, cmd
	}

	var cmds []tea.Cmd
	var vpCmd, inCmd tea.Cmd
	m.viewport, vpCmd = m.viewport.Update(msg)
	m.input, inCmd = m.input.Update(msg)
	if vpCmd != nil {
		cmds = append(cmds, vpCmd)
	}
	if inCmd != nil {
		cmds = append(cmds, inCmd)
	}
	return m, tea.Batch(cmds...)
}

func (m *Model) resetUIForNewSession() {
	var prevEngine event.EngineStatusPayload
	if m.state != nil {
		prevEngine = m.state.Engine
	}
	m.state = state.NewSessionState()
	m.state.Engine = prevEngine
	m.state.CWD = m.effectiveCWD()
	m.focusedCardID = ""
	m.diffReview = nil
	m.pillSelectedIdx = 0
	m.pillBarFocused = false
	m.stagedImages = nil
	m.stagedImageCache = make(map[string]StagedImage)
	m.cmdHistory = nil
	m.historyIdx = 0
	m.historyDraft = ""
	m.autoFollow = true
	m.cards = newCardRenderer()
	m.selection.Clear()
}

func (m *Model) applyEnvelope(env event.Envelope) {
	if env.Type == event.TypeSessionStarted && env.SessionID != "" && m.state != nil && m.state.SessionID != "" && env.SessionID != m.state.SessionID {
		m.resetUIForNewSession()
		m.setToast("New session: " + env.SessionID)
	}
	_ = m.state.Apply(env)
	if env.Type == event.TypeSessionStarted || env.Type == event.TypeSessionTitled {
		m.syncViewport()
	}
	switch env.Type {
	case event.TypeThoughtDelta, event.TypeThoughtDone:
		m.ensureFocusedCard(state.ItemThought)
	case event.TypeToolCall, event.TypeToolOutputDelta, event.TypeToolResult:
		m.ensureFocusedCard(state.ItemTool)
	case event.TypeSubagentStarted, event.TypeFileDiff:
		if m.cfg.UI.AutoExpandDrawer && !m.drawerUserToggled {
			m.drawerOpen = true
		}
	case event.TypeTurnDone:
		if p, err := event.DecodePayload[event.TurnDonePayload](env); err == nil && p.FinishReason == "cancelled" {
			m.diffReview = nil
			m.setToast("Agent stopped")
		}
	}
	if m.state.PendingDiff != nil {
		if m.diffReview == nil || m.diffReview.DiffID != m.state.PendingDiff.DiffID {
			m.diffReview = NewDiffReviewState(*m.state.PendingDiff)
		}
	} else {
		m.diffReview = nil
	}
	if m.pillSelectedIdx >= len(m.state.ContextPills) {
		m.pillSelectedIdx = max(0, len(m.state.ContextPills)-1)
	}
}

func (m *Model) stopAgent() bool {
	stoppedRT := false
	busyUI := m.state != nil && (m.state.Streaming ||
		len(m.state.QueuedPrompts) > 0 ||
		m.state.PendingPermission != nil ||
		m.diffReview != nil ||
		hasRunningSubagent(m.state))
	if m.rt != nil {
		stoppedRT = m.rt.StopAgent()
	}
	if !stoppedRT && !busyUI {
		return false
	}
	wasStreaming := m.state != nil && m.state.Streaming
	if m.state != nil {
		m.state.PendingPermission = nil
		m.state.PendingDiff = nil
		m.state.QueuedPrompts = nil
		if m.rt == nil {
			m.state.Streaming = false
			m.state.ActiveTurnID = ""
			for i := range m.state.Items {
				if !m.state.Items[i].Done && (m.state.Items[i].Kind == state.ItemAssistant || m.state.Items[i].Kind == state.ItemThought || m.state.Items[i].Kind == state.ItemTool) {
					m.state.Items[i].Done = true
				}
			}
		}
	}
	m.diffReview = nil
	if m.rt != nil && wasStreaming {
		m.setToast("Stopping agent...")
	} else {
		m.setToast("Agent stopped")
	}
	m.layout()
	m.syncViewport()
	return true
}

func (m *Model) toggleRole() {
	if m.rt != nil {
		next, err := m.rt.CycleMode(context.Background())
		if err == nil {
			_, rc := m.rt.ActiveRole()
			m.state.ActiveRole = string(next)
			m.state.ActiveProvider = rc.Provider
			m.state.ActiveModel = rc.Model
			m.state.ActiveEffort = string(rc.Effort)
			m.state.ReadOnly = rc.ReadOnly
		}
		return
	}
	switch m.activeRole() {
	case config.RoleBuild:
		m.state.ActiveRole = string(config.RolePlan)
		m.state.ReadOnly = true
	case config.RolePlan:
		m.state.ActiveRole = string(config.RoleYeet)
		m.state.ReadOnly = false
	default:
		m.state.ActiveRole = string(config.RoleBuild)
		m.state.ReadOnly = false
	}
}

func (m *Model) handleSwitcherKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key != "ctrl+d" {
		m.switcher.ConfirmDeleteID = ""
	}
	switch key {
	case "esc":
		m.switcher.Open = false
		m.layout()
	case "up":
		m.switcher.Move(-1)
	case "down":
		m.switcher.Move(1)
	case "pgup", "alt+up":
		m.switcher.ScrollPreview(-4)
	case "pgdown", "alt+down":
		m.switcher.ScrollPreview(4)
	case "ctrl+e":
		m.switcher.ToggleShowEmpty(m.sessionIdx)
		m.layout()
	case "ctrl+d":
		_, statusMsg, deleted := m.switcher.RequestDelete(m.sessionIdx)
		if statusMsg != "" {
			m.setToast(statusMsg)
		}
		if deleted {
			m.layout()
		}
	case "enter":
		sel, hasSel := m.switcher.Selected()
		if !hasSel {
			m.switcher.Open = false
			m.layout()
			return nil
		}
		if m.rt != nil {
			rt := m.rt
			evPath := sel.EventsPath
			title := sessionDisplayTitle(sel)
			m.switcher.Open = false
			m.setToast("Loading session: " + title)
			m.layout()
			return func() tea.Msg {
				st, err := rt.SwitchSession(context.Background(), evPath)
				if err != nil {
					return sessionSwitchedMsg{err: err}
				}
				if st != nil && st.Title != "" {
					title = st.Title
				}
				return sessionSwitchedMsg{state: st, title: title}
			}
		}
		if m.switcher.Preview != nil {
			m.state = m.switcher.Preview.Clone()
			m.cmdHistory = seedCommandHistory(m.state)
			m.historyIdx = len(m.cmdHistory)
			m.historyDraft = ""
			m.autoFollow = true
			m.selection.Clear()
			m.syncViewport()
		}
		m.switcher.Open = false
		m.layout()
	case "backspace":
		if len(m.switcher.Query) > 0 {
			runes := []rune(m.switcher.Query)
			m.switcher.Query = string(runes[:len(runes)-1])
			m.switcher.Refresh(m.sessionIdx)
		}
	default:
		if msg.Text != "" {
			m.switcher.Query += msg.Text
			m.switcher.Refresh(m.sessionIdx)
		}
	}
	return nil
}

func (m *Model) handleSelectorKey(msg tea.KeyPressMsg) {
	switch msg.String() {
	case "esc":
		m.selector.Open = false
		m.layout()
	case "up":
		m.selector.CycleField(-1)
	case "down":
		m.selector.CycleField(1)
	case "left":
		m.selector.CycleOption(-1)
	case "right":
		m.selector.CycleOption(1)
	case "enter":
		prov := m.selector.SelectedProvider()
		mod := strings.TrimSpace(m.selector.Model)
		eff := m.selector.SelectedEffort()
		m.selector.Open = false
		m.layout()
		if mod != "" {
			if m.rt != nil {
				_ = m.rt.HotSwapModelEffort(context.Background(), prov, mod, eff)
			}
			m.state.ActiveProvider = prov
			m.state.ActiveModel = mod
			m.state.ActiveEffort = string(eff)
		}
	case "backspace":
		if m.selector.ActiveField == 1 && len(m.selector.Model) > 0 {
			runes := []rune(m.selector.Model)
			m.selector.Model = string(runes[:len(runes)-1])
		}
	default:
		if m.selector.ActiveField == 1 && msg.Text != "" {
			m.selector.Model += msg.Text
		}
	}
}

func (m *Model) handlePillBarKey(k string) bool {
	if len(m.state.ContextPills) == 0 {
		m.pillBarFocused = false
		return false
	}
	switch k {
	case "esc":
		m.pillBarFocused = false
		return true
	case "left":
		m.pillSelectedIdx = (m.pillSelectedIdx - 1 + len(m.state.ContextPills)) % len(m.state.ContextPills)
		return true
	case "right":
		m.pillSelectedIdx = (m.pillSelectedIdx + 1) % len(m.state.ContextPills)
		return true
	case "r":
		pill := m.state.ContextPills[m.pillSelectedIdx]
		if m.rt != nil {
			_ = m.rt.RefreshContextPill(context.Background(), pill.ID)
		}
		return true
	case "d", "backspace", "delete":
		pill := m.state.ContextPills[m.pillSelectedIdx]
		if m.rt != nil {
			_ = m.rt.DropContextPill(context.Background(), pill.ID)
		}
		m.state.ContextPills = append(m.state.ContextPills[:m.pillSelectedIdx], m.state.ContextPills[m.pillSelectedIdx+1:]...)
		if len(m.state.ContextPills) == 0 {
			m.pillBarFocused = false
			m.pillSelectedIdx = 0
		} else if m.pillSelectedIdx >= len(m.state.ContextPills) {
			m.pillSelectedIdx = len(m.state.ContextPills) - 1
		}
		return true
	default:
		return false
	}
}

func (m *Model) handlePermissionKey(k string) bool {
	req := m.state.PendingPermission
	if req == nil {
		return false
	}
	var decision string
	switch k {
	case "y":
		decision = "allow_once"
	case "a":
		decision = "allow_always"
	case "n":
		decision = "deny"
	default:
		return false
	}
	m.state.PendingPermission = nil
	m.layout()
	if m.rt != nil {
		rt := m.rt
		dec := event.PermissionDecisionPayload{
			RequestID: req.RequestID,
			CallID:    req.CallID,
			Decision:  decision,
		}
		go rt.ResolvePermission(dec)
	}
	return true
}

func (m *Model) handleDiffKey(k string) bool {
	if m.diffReview == nil {
		return false
	}
	dr := m.diffReview

	if !dr.HunkMode {
		switch k {
		case "y":
			for i := range dr.Hunks {
				dr.Decisions[i] = true
			}
			res := dr.Finalize()
			m.finishDiffReview(res)
			return true
		case "n":
			res := dr.Finalize()
			res.Decision = "rejected"
			m.finishDiffReview(res)
			return true
		case "h":
			dr.HunkMode = true
			dr.CurrentHunk = 0
			m.layout()
			return true
		default:
			return false
		}
	}

	switch k {
	case "y":
		if res, done := dr.DecideCurrentHunk(true); done {
			m.finishDiffReview(res)
		}
		return true
	case "n":
		if res, done := dr.DecideCurrentHunk(false); done {
			m.finishDiffReview(res)
		}
		return true
	case "left":
		if dr.CurrentHunk > 0 {
			dr.CurrentHunk--
		}
		return true
	case "right":
		if dr.CurrentHunk+1 < len(dr.Hunks) {
			dr.CurrentHunk++
		}
		return true
	case "esc":
		dr.HunkMode = false
		m.layout()
		return true
	default:
		return false
	}
}

func (m *Model) finishDiffReview(res tools.DiffReviewResult) {
	if m.diffReview == nil {
		return
	}
	diffID := m.diffReview.DiffID
	path := m.diffReview.Path
	m.diffReview = nil
	m.state.PendingDiff = nil
	m.layout()
	if m.rt != nil {
		rt := m.rt
		go rt.ResolveDiff(diffID, path, res)
	}
}

func (m *Model) setToast(msg string) {
	m.toast = msg
	m.toastUntil = time.Now().Add(4 * time.Second)
}

func (m *Model) defaultProviderName() string {
	if m.state.ActiveProvider != "" {
		return m.state.ActiveProvider
	}
	if rc, ok := m.cfg.Roles[config.RoleName(m.state.ActiveRole)]; ok && rc.Provider != "" {
		return rc.Provider
	}
	if rc, ok := m.cfg.Roles[config.RoleBuild]; ok && rc.Provider != "" {
		return rc.Provider
	}
	return config.DefaultProviderName
}

func (m *Model) openVRAMModal() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var (
		gpu    engine.GPUInfo
		ram    engine.RAMInfo
		limits = config.DefaultResourceLimits()
	)
	if m.rt != nil {
		gpu, ram, limits = m.rt.HardwareSnapshot(ctx)
	} else {
		gpu, _ = engine.DefaultProber{}.ProbeGPU(ctx)
		ram, _ = engine.DefaultProber{}.ProbeRAM(ctx)
		provName := m.defaultProviderName()
		if p, ok := m.cfg.Providers[provName]; ok && p.Strata != nil {
			limits = p.Strata.Limits
		} else if p, ok := m.cfg.Providers[config.DefaultProviderName]; ok && p.Strata != nil {
			limits = p.Strata.Limits
		}
	}
	modelDir := ""
	provName := m.defaultProviderName()
	if p, ok := m.cfg.Providers[provName]; ok && p.Strata != nil {
		modelDir = p.Strata.ModelStoreDir
	} else if p, ok := m.cfg.Providers[config.DefaultProviderName]; ok && p.Strata != nil {
		modelDir = p.Strata.ModelStoreDir
	}
	m.vramModal.OpenWith(gpu, ram, limits, modelDir)
}

func (m *Model) openProfileModal() {
	var profiles []config.Profile
	if m.rt != nil {
		profiles, _ = m.rt.AvailableProfiles()
	} else {
		profiles, _ = config.DiscoverProfilesWithStores(m.effectiveCWD(), m.cfg.ModelStores)
	}
	m.profileModal.OpenWith(profiles, m.cfg.ActiveProfile)
}

func (m Model) handleProfileKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+l":
		m.profileModal.Open = false
		m.layout()
		return m, nil
	case "up":
		m.profileModal.Move(-1)
		return m, nil
	case "down":
		m.profileModal.Move(1)
		return m, nil
	case "v":
		prof, ok := m.profileModal.Selected()
		m.profileModal.Open = false
		m.openVRAMModal()
		if ok && prof.Limits != nil {
			m.vramModal.Limits = *prof.Limits
			m.vramModal.RecomputePreview()
		}
		m.layout()
		return m, nil
	case "enter", "r", "s":
		prof, ok := m.profileModal.Selected()
		if !ok {
			m.profileModal.Open = false
			m.layout()
			return m, nil
		}
		restart := msg.String() == "r" || msg.String() == "s"
		m.profileModal.Open = false
		m.layout()
		if m.rt == nil {
			_ = config.ApplyProfile(&m.cfg, prof)
			m.applyLocalProfileUIState(prof)
			m.setToast("Applied profile " + prof.Name)
			return m, nil
		}
		rt := m.rt
		if restart {
			m.setToast("Starting " + prof.Name + "...")
		} else {
			m.setToast("Applied profile " + prof.Name + "...")
		}
		return m, func() tea.Msg {
			applied, err := rt.ApplyProfile(context.Background(), prof.Name, restart)
			if err == nil {
				_ = config.SaveActiveProfileName(config.DefaultUserConfigPath(), applied.Name)
			}
			return profileAppliedMsg{prof: applied, restarted: restart, err: err}
		}
	}
	return m, nil
}

func (m *Model) applyLocalProfileUIState(prof config.Profile) {
	m.cfg.ActiveProfile = prof.Name
	if prof.Limits != nil {
		provName := prof.Engine.Provider
		if provName == "" {
			provName = m.defaultProviderName()
		}
		if p, ok := m.cfg.Providers[provName]; ok && p.Strata != nil {
			sc := *p.Strata
			sc.Limits = *prof.Limits
			p.Strata = &sc
			m.cfg.Providers[provName] = p
		}
	}
	if prof.Engine.Provider != "" {
		m.state.ActiveProvider = prof.Engine.Provider
	}
	if prof.Engine.Model != "" {
		m.state.ActiveModel = prof.Engine.Model
	}
	if prof.Generation.DefaultMode != "" {
		m.state.ActiveRole = string(prof.Generation.DefaultMode)
		m.state.ReadOnly = prof.Generation.DefaultMode == config.RolePlan || prof.Generation.DefaultMode == config.RoleExplore
	}
	if prof.Generation.Effort != "" {
		m.state.ActiveEffort = string(prof.Generation.Effort)
	}
	if prof.UI != nil && prof.UI.Theme != "" {
		next := ThemeByName(prof.UI.Theme)
		m.theme = next
		m.cfg.UI.Theme = next.Name
		applyInputTheme(&m.input, next)
		m.cards = newCardRenderer()
		m.syncViewport()
	}
}

func (m Model) handleVRAMKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+v":
		m.vramModal.Open = false
		m.layout()
		return m, nil
	case "up":
		m.vramModal.MoveRow(-1)
		return m, nil
	case "down":
		m.vramModal.MoveRow(1)
		return m, nil
	case "left":
		m.vramModal.Adjust(-1)
		return m, nil
	case "right":
		m.vramModal.Adjust(1)
		return m, nil
	case "s":
		prov := m.defaultProviderName()
		if err := config.SaveProviderLimits(config.DefaultUserConfigPath(), prov, m.vramModal.Limits); err != nil {
			m.setToast("Save failed: " + err.Error())
		} else {
			m.setToast("Saved VRAM limits to " + config.DefaultUserConfigPath())
		}
		return m, nil
	case "enter":
		limits := m.vramModal.Limits
		m.vramModal.Open = false
		m.layout()
		if m.rt == nil {
			m.setToast("Limits previewed (no runtime attached)")
			return m, nil
		}
		rt := m.rt
		m.setToast("Applying VRAM limits & restarting engine...")
		return m, func() tea.Msg {
			_, err := rt.UpdateResourceLimits(context.Background(), limits, true)
			return engineLimitsAppliedMsg{err: err, restarted: true}
		}
	}
	return m, nil
}

func (m *Model) refreshSlashPalette() {
	val := m.input.Value()
	if strings.Contains(val, "\n") {
		m.slashMatches = nil
		m.slashIdx = 0
		return
	}
	m.slashMatches = MatchSlashCommands(val)
	if m.slashIdx >= len(m.slashMatches) {
		m.slashIdx = max(0, len(m.slashMatches)-1)
	}
}

func (m *Model) submitInput(steer bool) tea.Cmd {
	raw := strings.TrimSpace(m.input.Value())
	if raw == "" {
		return nil
	}
	m.recordHistory(raw)
	m.slashMatches = nil
	m.slashIdx = 0

	switch raw {
	case "/sessions":
		m.input.Reset()
		m.stagedImages = nil
		activeID := ""
		if m.state != nil {
			activeID = m.state.SessionID
		}
		m.switcher.OpenWithActive(m.sessionIdx, activeID)
		m.layout()
		return nil
	case "/vram", "/limits":
		m.input.Reset()
		m.stagedImages = nil
		m.openVRAMModal()
		m.layout()
		return nil
	case "/profile":
		m.input.Reset()
		m.stagedImages = nil
		m.openProfileModal()
		m.layout()
		return nil
	case "/help":
		m.input.Reset()
		m.stagedImages = nil
		m.helpOpen = true
		m.layout()
		return nil
	case "/model":
		m.input.Reset()
		m.stagedImages = nil
		role := m.activeRole()
		prov, mod, eff := m.activeModelInfo(role)
		var providers []string
		if m.rt != nil {
			providers = m.rt.AvailableProviders()
		}
		m.selector.OpenWith(providers, prov, mod, config.EffortLevel(eff))
		m.layout()
		return nil
	case "/role":
		m.input.Reset()
		m.stagedImages = nil
		m.toggleRole()
		m.layout()
		return nil
	case "/new":
		m.input.Reset()
		m.stagedImages = nil
		m.pickerOpen = false
		m.pickerSkills = nil
		m.pickerMatches = nil
		if m.rt == nil {
			var role, prov, mod, eff string
			var readOnly bool
			if m.state != nil {
				role = m.state.ActiveRole
				prov = m.state.ActiveProvider
				mod = m.state.ActiveModel
				eff = m.state.ActiveEffort
				readOnly = m.state.ReadOnly
			}
			m.resetUIForNewSession()
			m.state.SessionID = event.NewID("ses")
			m.state.ActiveRole = role
			m.state.ActiveProvider = prov
			m.state.ActiveModel = mod
			m.state.ActiveEffort = eff
			m.state.ReadOnly = readOnly
			m.setToast("New session: " + m.state.SessionID)
			m.syncViewport()
			m.layout()
			return nil
		}
		rt := m.rt
		m.setToast("Starting new session...")
		m.layout()
		return func() tea.Msg {
			id, err := rt.NewSession(context.Background())
			return newSessionMsg{sessionID: id, err: err}
		}
	case "/clear":
		m.input.Reset()
		m.stagedImages = nil
		m.state.Items = nil
		m.focusedCardID = ""
		m.selection.Clear()
		m.syncViewport()
		m.layout()
		return nil
	case "/copy":
		m.input.Reset()
		m.stagedImages = nil
		m.layout()
		if m.selection.HasSelection() {
			if txt := m.selectedText(); txt != "" {
				return m.copyTextCmd(txt, "selection")
			}
		}
		txt := ExtractLastCopyableText(m.state)
		if txt == "" {
			m.setToast("Nothing to copy yet")
			return nil
		}
		return m.copyTextCmd(txt, "last reply")
	case "/mouse":
		m.input.Reset()
		m.stagedImages = nil
		m.toggleMouseCapture()
		m.layout()
		return nil
	case "/paste":
		m.input.Reset()
		m.stagedImages = nil
		m.pasteClipboard()
		return nil
	case "/stop":
		m.input.Reset()
		m.stagedImages = nil
		if !m.stopAgent() {
			m.setToast("No active agent run to stop")
			m.layout()
		}
		return nil
	}

	if raw == "/theme" || strings.HasPrefix(raw, "/theme ") {
		arg := strings.TrimSpace(strings.TrimPrefix(raw, "/theme"))
		m.input.Reset()
		m.stagedImages = nil
		var next Theme
		if arg == "" {
			next = NextTheme(m.theme.Name)
		} else {
			next = ThemeByName(arg)
		}
		m.theme = next
		m.cfg.UI.Theme = next.Name
		applyInputTheme(&m.input, next)
		m.cards = newCardRenderer()
		m.syncViewport()
		m.layout()
		if err := config.SaveUITheme(config.DefaultUserConfigPath(), next.Name); err != nil {
			m.setToast("Theme: " + next.Name + " (save err)")
		} else {
			m.setToast("Theme: " + next.Name)
		}
		return nil
	}

	pinned := extractMentions(raw)
	m.input.Reset()
	m.stagedImages = nil
	m.pickerOpen = false
	m.pickerSkills = nil
	m.pickerMatches = nil
	m.autoFollow = true
	m.layout()

	if m.rt == nil {
		return nil
	}
	rt := m.rt
	return func() tea.Msg {
		if steer {
			_ = rt.SteerPrompt(context.Background(), raw, pinned)
		} else {
			_ = rt.SubmitPrompt(context.Background(), raw, pinned)
		}
		return nil
	}
}

func extractMentions(text string) []string {
	matches := mentionRegexp.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	var out []string
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		p := match[1]
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func (m *Model) effectiveCWD() string {
	if strings.TrimSpace(m.cwd) != "" {
		return m.cwd
	}
	if m.state != nil && strings.TrimSpace(m.state.CWD) != "" {
		return m.state.CWD
	}
	return "."
}

func (m *Model) pasteClipboard() {
	if m.cfg.Vision.ClipboardEnabled && clipboard.HasImage() {
		saveDir := filepath.Join(m.effectiveCWD(), ".lostra", "clipboard")
		saved, _, err := clipboard.ReadImageWithCodec(saveDir, m.sessionCodec)
		if err != nil {
			m.setToast("Clipboard image error: " + err.Error())
			m.layout()
			return
		}
		ref := saved
		if absRoot, aErr := filepath.Abs(m.effectiveCWD()); aErr == nil {
			if rel, rErr := filepath.Rel(absRoot, saved); rErr == nil && !strings.HasPrefix(rel, "..") {
				ref = filepath.ToSlash(rel)
			}
		}
		m.input.InsertString("@" + ref + " ")
		m.syncStagedImages()
		m.setToast("Attached clipboard image: " + filepath.Base(saved))
		m.layout()
		return
	}
	txt, err := clipboard.ReadText()
	if err != nil || txt == "" {
		m.setToast("Clipboard empty")
		m.layout()
		return
	}
	m.input.InsertString(txt)
	m.syncStagedImages()
	m.setToast("Pasted clipboard text")
	m.layout()
}

func seedCommandHistory(st *state.SessionState) []string {
	if st == nil {
		return nil
	}
	var out []string
	for _, it := range st.Items {
		if it.Kind != state.ItemUser {
			continue
		}
		t := strings.TrimSpace(it.Text)
		if t == "" {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != t {
			out = append(out, t)
		}
	}
	return out
}

func (m *Model) recordHistory(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	if len(m.cmdHistory) == 0 || m.cmdHistory[len(m.cmdHistory)-1] != cmd {
		m.cmdHistory = append(m.cmdHistory, cmd)
	}
	m.historyIdx = len(m.cmdHistory)
	m.historyDraft = ""
}

func (m *Model) setInputText(txt string) {
	m.input.Reset()
	if txt != "" {
		m.input.InsertString(txt)
	}
	m.slashMatches = nil
	m.slashIdx = 0
	m.pickerOpen = false
	m.pickerSkills = nil
	m.pickerMatches = nil
	m.pickerIdx = 0
	m.syncStagedImages()
	m.layout()
}

func (m *Model) syncStagedImages() {
	refs := ExtractStagedImageRefs(m.input.Value())
	if len(refs) == 0 {
		m.stagedImages = nil
		return
	}
	if m.stagedImageCache == nil {
		m.stagedImageCache = make(map[string]StagedImage)
	}
	cwd := m.effectiveCWD()
	var staged []StagedImage
	for _, ref := range refs {
		cacheKey := cwd + "|" + ref
		if cached, ok := m.stagedImageCache[cacheKey]; ok {
			staged = append(staged, cached)
			continue
		}
		if img, ok := LoadStagedImageWithCodec(cwd, ref, m.sessionCodec); ok {
			m.stagedImageCache[cacheKey] = img
			staged = append(staged, img)
		}
	}
	m.stagedImages = staged
}

func (m *Model) refreshPicker() {
	query, ok := m.activeMentionQuery()
	if !ok {
		m.pickerOpen = false
		m.pickerQuery = ""
		m.pickerSkills = nil
		m.pickerMatches = nil
		m.pickerIdx = 0
		return
	}
	m.pickerQuery = query
	m.pickerSkills = skills.Match(m.effectiveCWD(), query, 4)
	if m.indexer != nil {
		m.pickerMatches = m.indexer.Match(query, 6)
	} else {
		m.pickerMatches = nil
	}
	total := len(m.pickerSkills) + len(m.pickerMatches)
	m.pickerOpen = total > 0 || m.indexer != nil
	if m.pickerIdx >= total {
		m.pickerIdx = max(0, total-1)
	}
}

func (m Model) activeMentionQuery() (string, bool) {
	lines := strings.Split(m.input.Value(), "\n")
	row := m.input.Line()
	if row < 0 || row >= len(lines) {
		return "", false
	}
	li := m.input.LineInfo()
	col := li.StartColumn + li.ColumnOffset
	runes := []rune(lines[row])
	if col > len(runes) {
		col = len(runes)
	}
	if col == 0 {
		return "", false
	}
	i := col - 1
	for i >= 0 {
		r := runes[i]
		if r == '@' {
			if i == 0 || runes[i-1] == ' ' || runes[i-1] == '\t' {
				return string(runes[i+1 : col]), true
			}
			return "", false
		}
		if r == ' ' || r == '\t' {
			return "", false
		}
		i--
	}
	return "", false
}

func (m *Model) applyPickerSelection() {
	total := len(m.pickerSkills) + len(m.pickerMatches)
	if m.pickerIdx < 0 || m.pickerIdx >= total {
		m.pickerOpen = false
		return
	}
	var selected string
	if m.pickerIdx < len(m.pickerSkills) {
		selected = m.pickerSkills[m.pickerIdx].Name
	} else {
		selected = m.pickerMatches[m.pickerIdx-len(m.pickerSkills)].Path
	}
	delCount := len([]rune(m.pickerQuery)) + 1
	for i := 0; i < delCount; i++ {
		m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	m.input.InsertString("@" + selected + " ")
	m.pickerOpen = false
	m.pickerQuery = ""
	m.pickerSkills = nil
	m.pickerMatches = nil
	m.pickerIdx = 0
}

func (m *Model) ensureFocusedCard(kind state.ItemKind) {
	for i := len(m.state.Items) - 1; i >= 0; i-- {
		if m.state.Items[i].Kind == kind {
			m.focusedCardID = m.state.Items[i].ID
			return
		}
	}
}

func (m *Model) toggleFocusedCard(kind state.ItemKind) {
	var indices []int
	for i := range m.state.Items {
		if m.state.Items[i].Kind == kind {
			indices = append(indices, i)
		}
	}
	if len(indices) == 0 {
		return
	}
	target := indices[len(indices)-1]
	if m.focusedCardID != "" {
		for _, idx := range indices {
			if m.state.Items[idx].ID == m.focusedCardID {
				target = idx
				break
			}
		}
	} else {
		m.focusedCardID = m.state.Items[target].ID
	}
	m.state.Items[target].Collapsed = !m.state.Items[target].Collapsed
	m.syncViewport()
}

func (m *Model) cycleFocusedCard(delta int) {
	var ids []string
	for _, item := range m.state.Items {
		if item.Kind == state.ItemThought || item.Kind == state.ItemTool {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	cur := len(ids) - 1
	for i, id := range ids {
		if id == m.focusedCardID {
			cur = i
			break
		}
	}
	next := (cur + delta + len(ids)) % len(ids)
	m.focusedCardID = ids[next]
	m.syncViewport()
}

func (m Model) drawerWidth(totalW int) int {
	w := max(30, totalW)
	if !m.drawerOpen || w < 88 {
		return 0
	}
	return clampInt(w/3, 32, 42)
}

func (m Model) mainColumnWidth() int {
	w := max(30, m.width)
	return w - m.drawerWidth(w)
}

func (m *Model) layout() {
	w := m.mainColumnWidth()
	h := max(10, m.height)

	inputHeight := clampInt(m.input.LineCount()+1, 3, 6)
	m.input.SetWidth(max(20, w-3))
	m.input.SetHeight(inputHeight)

	extraHeight := 1 // Context Pill Bar
	if strips := RenderSubagentStrips(m.state.SubAgents, w, m.theme); strips != "" {
		extraHeight += lipgloss.Height(strips)
	}
	if m.selector.Open {
		extraHeight += 5
	}
	if m.switcher.Open {
		maxSwitchH := max(12, h-9)
		m.switcher.SetLayoutBounds(w, maxSwitchH)
		extraHeight += min(maxSwitchH, lipgloss.Height(m.switcher.RenderSized(w, maxSwitchH, m.theme)))
	}
	if m.vramModal.Open {
		extraHeight += 15
	}
	if m.profileModal.Open {
		extraHeight += 11
	}
	if m.helpOpen {
		extraHeight += 14
	}
	if len(m.slashMatches) > 0 {
		extraHeight += min(len(m.slashMatches), 6) + 2
	}
	if m.pickerOpen {
		totalPicker := len(m.pickerSkills) + len(m.pickerMatches)
		if totalPicker == 0 {
			extraHeight += 3
		} else {
			extraHeight += min(totalPicker, 8) + 2
		}
	}
	if m.state.PendingPermission != nil {
		extraHeight += 3
	}
	if m.diffReview != nil {
		extraHeight += min(14, lipgloss.Height(m.diffReview.Render(w, m.theme))+1)
	}
	if imgCard := RenderStagedImages(m.stagedImages, w, m.theme); imgCard != "" {
		extraHeight += lipgloss.Height(imgCard)
	}

	inputBoxHeight := inputHeight + 2
	statusHeight := 1
	vpHeight := max(4, h-inputBoxHeight-extraHeight-statusHeight)

	m.viewport.SetWidth(w)
	m.viewport.SetHeight(vpHeight)
	m.syncDrawer()
}

func (m *Model) syncDrawer() {
	railW := m.drawerWidth(m.width)
	if railW <= 0 {
		return
	}
	railH := max(4, m.height-1)
	innerW := max(18, railW-3)
	content := RenderRightRailContent(m.state, railW, m.theme, m.activityStatus())
	lineCount := len(strings.Split(content, "\n"))
	vpH := max(2, railH-2)
	if lineCount > vpH {
		vpH = max(2, railH-3)
	}
	prevOffset := m.drawerVP.YOffset()
	m.drawerVP.SetWidth(innerW)
	m.drawerVP.SetHeight(vpH)
	m.drawerVP.SetContent(content)
	maxOff := max(0, m.drawerVP.TotalLineCount()-m.drawerVP.Height())
	if prevOffset > maxOff {
		prevOffset = maxOff
	}
	m.drawerVP.SetYOffset(prevOffset)
}

func (m *Model) syncViewport() {
	w := m.mainColumnWidth()
	content := m.cards.renderTranscriptWithActivity(m.state, w, m.focusedCardID, m.theme, m.activityStatus())
	m.viewport.SetContent(content)
	if m.autoFollow {
		m.viewport.GotoBottom()
	}
	m.syncDrawer()
}

// View renders the single-column focus viewport (or 2-pane split with Ctrl+B
// right rail), docked sub-agent strips, interactive context pill bar, prompt
// input, and live telemetry status strip.
func (m Model) View() tea.View {
	totalW := max(30, m.width)
	h := max(10, m.height)
	mainW := m.mainColumnWidth()

	var mainSections []string
	vpView := m.viewport.View()
	if m.selection.HasSelection() && m.selection.Pane == selectionPaneMain {
		hlStyle := lipgloss.NewStyle().Background(m.theme.AccentPrimary).Foreground(m.theme.CanvasBg)
		vpView = applySelectionHighlight(vpView, m.viewport.YOffset(), m.viewport.XOffset(), m.selection, hlStyle)
	}
	mainSections = append(mainSections, vpView)

	if strips := RenderSubagentStrips(m.state.SubAgents, mainW, m.theme); strips != "" {
		mainSections = append(mainSections, strips)
	}
	if m.selector.Open {
		mainSections = append(mainSections, m.selector.Render(m.activeRole(), mainW, m.theme))
	}
	if m.switcher.Open {
		maxSwitchH := max(12, h-9)
		mainSections = append(mainSections, m.switcher.RenderSized(mainW, maxSwitchH, m.theme))
	}
	if m.vramModal.Open {
		mainSections = append(mainSections, m.vramModal.Render(mainW, m.theme))
	}
	if m.profileModal.Open {
		mainSections = append(mainSections, m.profileModal.Render(mainW, m.theme))
	}
	if m.helpOpen {
		mainSections = append(mainSections, RenderHelpOverlay(mainW, m.theme))
	}
	if m.state.PendingPermission != nil {
		mainSections = append(mainSections, m.renderPermissionPrompt(mainW))
	}
	if m.diffReview != nil {
		mainSections = append(mainSections, m.diffReview.Render(mainW, m.theme))
	}
	if len(m.slashMatches) > 0 {
		mainSections = append(mainSections, RenderSlashPalette(m.slashMatches, m.slashIdx, mainW, m.theme))
	}
	if m.pickerOpen {
		mainSections = append(mainSections, m.renderPicker(mainW))
	}
	if imgCard := RenderStagedImages(m.stagedImages, mainW, m.theme); imgCard != "" {
		mainSections = append(mainSections, imgCard)
	}

	mainSections = append(mainSections, RenderContextPillBar(m.state, mainW, m.pillBarFocused, m.pillSelectedIdx, m.theme))
	mainSections = append(mainSections, m.renderInputBox(mainW))

	mainCol := lipgloss.JoinVertical(lipgloss.Left, mainSections...)
	body := mainCol
	if railW := m.drawerWidth(totalW); railW > 0 {
		rail := RenderRightRailFrameWithSelection(m.drawerVP, railW, max(4, h-1), m.theme, m.selection)
		body = lipgloss.JoinHorizontal(lipgloss.Top, mainCol, rail)
	}

	status := m.renderStatusStrip(totalW)
	full := lipgloss.NewStyle().
		Background(m.theme.CanvasBg).
		Width(totalW).
		Height(h).
		Render(lipgloss.JoinVertical(lipgloss.Left, body, status))

	v := tea.NewView(full)
	v.AltScreen = true
	v.ReportFocus = true
	v.WindowTitle = "lostra"
	if m.state != nil && strings.TrimSpace(m.state.Title) != "" {
		v.WindowTitle = "lostra — " + m.state.Title
	}
	if m.cfg.UI.Mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

func applyInputTheme(ta *textarea.Model, theme Theme) {
	if ta == nil {
		return
	}
	styles := ta.Styles()
	applyState := func(st textarea.StyleState) textarea.StyleState {
		st.Base = st.Base.Background(theme.InputBg).Foreground(theme.TextPrimary)
		st.Text = st.Text.Background(theme.InputBg).Foreground(theme.TextPrimary)
		st.Placeholder = st.Placeholder.Background(theme.InputBg).Foreground(theme.TextDim)
		st.Prompt = st.Prompt.Background(theme.InputBg).Foreground(theme.AccentPrimary)
		st.CursorLine = st.CursorLine.Background(theme.InputBg)
		st.EndOfBuffer = st.EndOfBuffer.Background(theme.InputBg).Foreground(theme.InputBg)
		return st
	}
	styles.Focused = applyState(styles.Focused)
	styles.Blurred = applyState(styles.Blurred)
	ta.SetStyles(styles)
}

func (m Model) renderPermissionPrompt(width int) string {
	req := m.state.PendingPermission
	boxWidth := max(24, width)
	title := lipgloss.NewStyle().Foreground(m.theme.StatusWarn).Bold(true).
		Render(fmt.Sprintf("Permission Required (%s): %s", req.Tool, req.Command))
	keys := lipgloss.NewStyle().Foreground(m.theme.TextPrimary).
		Render("[y] Allow once   [a] Allow always (session)   [n] Deny")
	return m.theme.RenderCard(m.theme.StatusWarn, boxWidth, title+"\n"+keys)
}

func (m Model) renderPicker(width int) string {
	boxWidth := max(24, width)
	type pickerEntry struct {
		text  string
		style lipgloss.Style
	}
	var entries []pickerEntry
	idx := 0
	for _, sk := range m.pickerSkills {
		prefix := "  "
		style := lipgloss.NewStyle().Foreground(m.theme.AccentPlan)
		if idx == m.pickerIdx {
			prefix = "▸ "
			style = lipgloss.NewStyle().Foreground(m.theme.AccentExplore).Bold(true)
		}
		desc := sk.Description
		if len(desc) > 48 {
			desc = desc[:45] + "..."
		}
		entries = append(entries, pickerEntry{
			text:  fmt.Sprintf("%s★ @%-16s [skill] %s", prefix, sk.Name, desc),
			style: style,
		})
		idx++
	}
	for _, match := range m.pickerMatches {
		prefix := "  "
		style := lipgloss.NewStyle().Foreground(m.theme.TextMuted)
		if idx == m.pickerIdx {
			prefix = "▸ "
			style = lipgloss.NewStyle().Foreground(m.theme.AccentPrimary).Bold(true)
		}
		entries = append(entries, pickerEntry{
			text:  prefix + match.Path,
			style: style,
		})
		idx++
	}

	total := len(entries)
	posLabel := ""
	if total > 0 {
		sel := clampInt(m.pickerIdx, 0, total-1)
		posLabel = fmt.Sprintf(" [%d/%d]", sel+1, total)
	}
	title := lipgloss.NewStyle().Foreground(m.theme.AccentExplore).Bold(true).
		Render(fmt.Sprintf("@skill / @file completion (%s)%s", m.pickerQuery, posLabel))
	lines := []string{title}
	if total == 0 {
		lines = append(lines, lipgloss.NewStyle().Foreground(m.theme.TextDim).Render("  no matching skills or files"))
	} else {
		limit := min(total, 8)
		sel := clampInt(m.pickerIdx, 0, total-1)
		start := 0
		if sel >= limit {
			start = sel - limit + 1
		}
		if start+limit > total {
			start = max(0, total-limit)
		}
		for i := start; i < start+limit; i++ {
			lines = append(lines, entries[i].style.Render(entries[i].text))
		}
	}
	return m.theme.RenderBox(m.theme.AccentExplore, m.theme.SurfaceBg, boxWidth, strings.Join(lines, "\n"))
}

func (m Model) renderInputBox(width int) string {
	role := m.activeRole()
	accent := m.theme.RoleColor(role)
	if m.state.Streaming {
		accent = m.theme.AccentExplore
	}
	return m.theme.RenderBox(accent, m.theme.InputBg, max(24, width), m.input.View())
}

func (m Model) renderStatusStrip(width int) string {
	role := m.activeRole()
	provider, model, effort := m.activeModelInfo(role)

	roleBadge := lipgloss.NewStyle().Foreground(m.theme.RoleColor(role)).Bold(true).Render("●")
	if label := ModeDisplayName(role); label != "" {
		roleBadge = m.theme.RoleBadgeStyle(role).Render(label)
	}

	stateTag := ""
	switch m.state.Engine.State {
	case "online":
		stateTag += lipgloss.NewStyle().Foreground(m.theme.StatusOK).Render(" ● online")
	case "loading":
		stateTag += lipgloss.NewStyle().Foreground(m.theme.StatusWarn).Render(" ◌ loading")
	case "warning":
		stateTag += lipgloss.NewStyle().Foreground(m.theme.StatusWarn).Render(" ▲ low-vram")
	case "offline":
		stateTag += lipgloss.NewStyle().Foreground(m.theme.TextDim).Render(" ○ offline")
	}
	if m.state.Telemetry.PrefillTotal > 0 && m.state.Telemetry.PrefillProcessed < m.state.Telemetry.PrefillTotal {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.StatusWarn).
			Render(fmt.Sprintf(" prefill:%d/%d", m.state.Telemetry.PrefillProcessed, m.state.Telemetry.PrefillTotal))
	}
	if m.state.Streaming {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.AccentExplore).Bold(true).Render(" ● running · Esc:stop")
	}
	if len(m.state.QueuedPrompts) > 0 {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.StatusWarn).Render(fmt.Sprintf(" Q:%d", len(m.state.QueuedPrompts)))
	}
	if !m.autoFollow {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.AccentPlan).Render(" ↓paused")
	}
	if !m.cfg.UI.Mouse {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.AccentPlan).Render(" select-mode")
	}
	if m.toast != "" && time.Now().Before(m.toastUntil) {
		stateTag += lipgloss.NewStyle().Foreground(m.theme.AccentExplore).Render(" [" + m.toast + "]")
	}

	vramNote := ""
	freeVRAM := m.state.Telemetry.VRAMFreeMiB
	if freeVRAM == 0 {
		freeVRAM = m.state.Engine.VRAMFreeMiB
	}
	if freeVRAM > 0 {
		vramNote = fmt.Sprintf(" │ vram:%dM", freeVRAM)
	}
	mtpNote := ""
	if m.state.Telemetry.DraftOffered > 0 {
		pct := float64(m.state.Telemetry.DraftAccepted) * 100.0 / float64(m.state.Telemetry.DraftOffered)
		mtpNote = fmt.Sprintf(" │ mtp:%.0f%%", pct)
	}

	meta := fmt.Sprintf(" %s/%s │ effort:%s │ ctx:%.1f%% │ TTFT:%dms │ %.1f tok/s%s%s",
		provider, model, effort,
		m.state.Telemetry.ContextPercent,
		m.state.Telemetry.TTFTMs,
		m.state.Telemetry.TokensPerSec,
		mtpNote,
		vramNote,
	)
	availMeta := max(0, width-2-ansi.StringWidth(roleBadge)-ansi.StringWidth(stateTag))
	truncMeta := ansi.Truncate(meta, availMeta, "…")
	line := ansi.Truncate(roleBadge+truncMeta+stateTag, max(10, width-2), "…")
	return m.theme.RenderStatusStrip(width, line)
}

func (m Model) activeRole() config.RoleName {
	if m.state != nil && m.state.ActiveRole != "" {
		return config.RoleName(m.state.ActiveRole)
	}
	return config.RoleBuild
}

func (m Model) activeModelInfo(role config.RoleName) (provider, model, effort string) {
	if m.state != nil {
		provider = m.state.ActiveProvider
		model = m.state.ActiveModel
		effort = m.state.ActiveEffort
	}
	if rc, ok := m.cfg.Roles[role]; ok {
		if provider == "" {
			provider = rc.Provider
		}
		if model == "" {
			model = rc.Model
		}
		if effort == "" {
			effort = string(rc.Effort)
		}
	}
	return provider, model, effort
}

func (m *Model) toggleMouseCapture() {
	m.cfg.UI.Mouse = !m.cfg.UI.Mouse
	m.selection.Clear()
	if m.cfg.UI.Mouse {
		m.setToast("Mouse capture ON (in-TUI highlight & scroll)")
	} else {
		m.setToast("Mouse capture OFF (native terminal select + Ctrl+Shift+C)")
	}
}

func (m Model) selectedText() string {
	if !m.selection.HasSelection() {
		return ""
	}
	switch m.selection.Pane {
	case selectionPaneMain:
		return extractSelectedText(m.viewport.GetContent(), m.viewport.Width(), m.viewport.SoftWrap, m.selection)
	case selectionPaneDrawer:
		return extractSelectedText(m.drawerVP.GetContent(), m.drawerVP.Width(), m.drawerVP.SoftWrap, m.selection)
	default:
		return ""
	}
}

func (m *Model) copyTextCmd(txt, label string) tea.Cmd {
	if txt == "" {
		return nil
	}
	chars := len([]rune(txt))
	m.setToast(fmt.Sprintf("Copied %s (%d chars)", label, chars))
	writer := m.copyClipboard
	if writer == nil {
		writer = clipboard.WriteText
	}
	sysCmd := func() tea.Msg {
		return clipboardCopiedMsg{
			label: label,
			chars: chars,
			err:   writer(txt),
		}
	}
	return tea.Batch(sysCmd, tea.SetClipboard(txt))
}

func (m Model) handleMouseClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	mouse := msg.Mouse()
	if !m.cfg.UI.Mouse || mouse.Button != tea.MouseLeft {
		return m, nil
	}

	var pane selectionPane
	var docLine, col int
	var content string
	var vpW int
	var softWrap bool

	mainW := m.mainColumnWidth()
	if mouse.X >= 0 && mouse.X < mainW && mouse.Y >= 0 && mouse.Y < m.viewport.Height() {
		pane = selectionPaneMain
		docLine = mouse.Y + m.viewport.YOffset()
		col = mouse.X + m.viewport.XOffset()
		content = m.viewport.GetContent()
		vpW = m.viewport.Width()
		softWrap = m.viewport.SoftWrap
	} else if railW := m.drawerWidth(m.width); railW > 0 {
		drawerX0 := mainW + 2
		if mouse.X >= drawerX0 && mouse.X < drawerX0+m.drawerVP.Width() && mouse.Y >= 2 && mouse.Y < 2+m.drawerVP.Height() {
			pane = selectionPaneDrawer
			docLine = (mouse.Y - 2) + m.drawerVP.YOffset()
			col = (mouse.X - drawerX0) + m.drawerVP.XOffset()
			content = m.drawerVP.GetContent()
			vpW = m.drawerVP.Width()
			softWrap = m.drawerVP.SoftWrap
		}
	}

	if pane == selectionPaneNone {
		m.selection.Clear()
		m.clickCount = 0
		return m, nil
	}

	visLines := viewportVisualLines(content, vpW, softWrap)
	if len(visLines) == 0 {
		m.selection.Clear()
		m.clickCount = 0
		return m, nil
	}
	docLine = clampInt(docLine, 0, len(visLines)-1)
	lineW := ansi.StringWidth(visLines[docLine])
	col = clampInt(col, 0, max(0, lineW-1))

	now := time.Now()
	if now.Sub(m.lastClickTime) <= 400*time.Millisecond && mouse.X == m.lastClickX && mouse.Y == m.lastClickY {
		m.clickCount++
		if m.clickCount > 3 {
			m.clickCount = 1
		}
	} else {
		m.clickCount = 1
	}
	m.lastClickTime = now
	m.lastClickX = mouse.X
	m.lastClickY = mouse.Y

	switch m.clickCount {
	case 2:
		sc, ec := wordBoundsAt(visLines[docLine], col)
		m.selection = TextSelection{
			Pane:       pane,
			Active:     true,
			Selecting:  false,
			AnchorLine: docLine,
			AnchorCol:  sc,
			EndLine:    docLine,
			EndCol:     ec,
		}
		if txt := m.selectedText(); txt != "" {
			return m, m.copyTextCmd(txt, "word")
		}
		return m, nil
	case 3:
		sc, ec := lineBounds(visLines[docLine])
		m.selection = TextSelection{
			Pane:       pane,
			Active:     true,
			Selecting:  false,
			AnchorLine: docLine,
			AnchorCol:  sc,
			EndLine:    docLine,
			EndCol:     ec,
		}
		if txt := m.selectedText(); txt != "" {
			return m, m.copyTextCmd(txt, "line")
		}
		return m, nil
	default:
		m.selection = TextSelection{
			Pane:       pane,
			Active:     false,
			Selecting:  true,
			AnchorLine: docLine,
			AnchorCol:  col,
			EndLine:    docLine,
			EndCol:     col,
		}
		return m, nil
	}
}

func (m Model) handleMouseMotion(msg tea.MouseMotionMsg) (tea.Model, tea.Cmd) {
	if !m.cfg.UI.Mouse || !m.selection.Selecting {
		return m, nil
	}
	mouse := msg.Mouse()
	var docLine, col int
	var content string
	var vpW int
	var softWrap bool

	switch m.selection.Pane {
	case selectionPaneMain:
		vpH := max(1, m.viewport.Height())
		localY := mouse.Y
		if localY < 0 {
			m.viewport.ScrollUp(1)
			m.autoFollow = false
			localY = 0
		} else if localY >= vpH {
			m.viewport.ScrollDown(1)
			if m.viewport.AtBottom() {
				m.autoFollow = true
			}
			localY = vpH - 1
		}
		localX := clampInt(mouse.X, 0, max(0, m.mainColumnWidth()-1))
		docLine = localY + m.viewport.YOffset()
		col = localX + m.viewport.XOffset()
		content = m.viewport.GetContent()
		vpW = m.viewport.Width()
		softWrap = m.viewport.SoftWrap

	case selectionPaneDrawer:
		vpH := max(1, m.drawerVP.Height())
		drawerX0 := m.mainColumnWidth() + 2
		localY := mouse.Y - 2
		if localY < 0 {
			m.drawerVP.ScrollUp(1)
			localY = 0
		} else if localY >= vpH {
			m.drawerVP.ScrollDown(1)
			localY = vpH - 1
		}
		localX := clampInt(mouse.X-drawerX0, 0, max(0, m.drawerVP.Width()-1))
		docLine = localY + m.drawerVP.YOffset()
		col = localX + m.drawerVP.XOffset()
		content = m.drawerVP.GetContent()
		vpW = m.drawerVP.Width()
		softWrap = m.drawerVP.SoftWrap

	default:
		return m, nil
	}

	visLines := viewportVisualLines(content, vpW, softWrap)
	if len(visLines) == 0 {
		return m, nil
	}
	docLine = clampInt(docLine, 0, len(visLines)-1)
	m.selection.EndLine = docLine
	m.selection.EndCol = col
	m.selection.Active = m.selection.EndLine != m.selection.AnchorLine || m.selection.EndCol != m.selection.AnchorCol
	return m, nil
}

func (m Model) handleMouseRelease(_ tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if !m.selection.Selecting {
		return m, nil
	}
	m.selection.Selecting = false
	if !m.selection.Active {
		m.selection.Clear()
		return m, nil
	}
	if txt := m.selectedText(); txt != "" {
		return m, m.copyTextCmd(txt, "selection")
	}
	return m, nil
}

func clampInt(v, low, high int) int {
	if v < low {
		return low
	}
	if v > high {
		return high
	}
	return v
}

// Run launches the Bubble Tea v2 program wired to Bus, Runtime, and workspace files.
func Run(ctx context.Context, cfg config.Config, b *bus.Bus, st *state.SessionState, rt *runtime.Runtime, cwd string) error {
	var sub *bus.Subscription
	if b != nil {
		var err error
		sub, err = b.Subscribe()
		if err != nil {
			return err
		}
		defer sub.Close()
	}

	var indexer *files.Indexer
	if strings.TrimSpace(cwd) != "" {
		indexer, _ = files.NewIndexer(cwd)
	}

	model := NewModel(cfg, st, sub, rt, indexer)
	if strings.TrimSpace(cwd) != "" {
		model.cwd = cwd
		var codec *sessioncrypto.Codec
		if rt != nil {
			codec = rt.SessionCodec()
		}
		sIdx := sessions.NewIndexerWithCodec(filepath.Join(cwd, ".lostra", "sessions"), codec)
		_, _ = sIdx.Refresh()
		model.SetSessionIndexer(sIdx)
	}
	prog := tea.NewProgram(
		model,
		tea.WithContext(ctx),
		tea.WithFPS(cfg.UI.FPS),
		tea.WithoutSignalHandler(),
	)
	_, err := prog.Run()
	return err
}
