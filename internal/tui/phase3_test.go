package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/state"
)

func TestRoleToggleModelSelectorPillsAndDrawer(t *testing.T) {
	st := state.NewSessionState()
	st.ActiveRole = "build"
	st.ContextPills = []event.ContextPill{
		{ID: "rule:AGENTS.md", Kind: "rule", Label: "AGENTS.md", Tokens: 120, Pinned: true},
		{ID: "file:main.go", Kind: "file", Label: "main.go", Tokens: 45, Pinned: true},
	}

	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	m := NewModel(config.DefaultConfig(), st, sub, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	m = updated.(Model)

	// 1. Tab toggles Build -> Plan.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = updated.(Model)
	if m.activeRole() != config.RolePlan || !strings.Contains(ansi.Strip(m.View().Content), "PLAN") {
		t.Fatalf("expected PLAN role after Tab, got role=%s", m.activeRole())
	}

	// 2. Ctrl+M opens selector, Down twice selects Effort, Right cycles effort, Enter applies.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'm', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.selector.Open {
		t.Fatal("expected Ctrl+M to open model selector")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(Model)
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(Model)
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m = updated.(Model)
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.selector.Open || m.state.ActiveEffort != "xhigh" {
		t.Fatalf("expected selector closed and effort=xhigh, open=%v effort=%s", m.selector.Open, m.state.ActiveEffort)
	}

	// 3. Ctrl+P focuses pill bar and 'd' drops first pill (AGENTS.md).
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.pillBarFocused {
		t.Fatal("expected pillBarFocused=true after Ctrl+P")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m = updated.(Model)
	if len(m.state.ContextPills) != 1 || m.state.ContextPills[0].Label != "main.go" {
		t.Fatalf("expected AGENTS.md dropped, remaining=%+v", m.state.ContextPills)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = updated.(Model)

	// 4. Sub-agent event renders docked task strip and auto-expands Ctrl+B right rail.
	saEnv, _ := event.NewEnvelope("ses_tui", "", event.TypeSubagentStarted, event.SubagentStartedPayload{
		AgentID: "sub_1", Role: "explore", Task: "scan tests",
	})
	committed, _ := b.Publish(context.Background(), saEnv)
	updated, _ = m.Update(eventMsg{env: committed})
	m = updated.(Model)

	rendered := ansi.Strip(m.View().Content)
	if !strings.Contains(rendered, "explore: scan tests") {
		t.Fatalf("expected docked sub-agent task strip in View, got:\n%s", rendered)
	}
	if !m.drawerOpen || !strings.Contains(rendered, "Session Drawer") {
		t.Fatalf("expected right rail drawer open and rendered, drawerOpen=%v", m.drawerOpen)
	}

	// Ctrl+B toggles drawer closed.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.drawerOpen {
		t.Fatal("expected Ctrl+B to close right rail drawer")
	}
}
