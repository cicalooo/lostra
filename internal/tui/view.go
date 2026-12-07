package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// View renders the screen.
func (m *Model) View() tea.View {
	if m.w == 0 {
		return tea.NewView("")
	}
	var parts []string
	if m.modal != modalNone {
		parts = append(parts, m.modalView(m.h-m.chromeHeight()))
	} else {
		parts = append(parts, m.vp.View())
	}
	if len(m.approvals) > 0 {
		parts = append(parts, m.approvals[0].render(m.th, m.w-2, m.approvalHeight()-2))
	}
	if m.comp != nil {
		parts = append(parts, m.comp.render(m.th, m.w-2, 8))
	}
	if pane := m.attachPane(); len(pane) > 0 {
		parts = append(parts, strings.Join(pane, "\n"))
	}
	inBorder := m.th.Border
	if m.feedbackFor != "" {
		inBorder = m.th.Warn
	} else if m.status.busy {
		inBorder = m.th.Accent2
	}
	input := m.th.Panel.Padding(0).BorderForeground(inBorder).Width(m.w).Render(m.in.View())
	parts = append(parts, input)
	st := m.status
	st.busy = m.ag != nil && m.ag.Busy()
	parts = append(parts, " "+st.render(m.th, m.w-2))
	v := tea.NewView(strings.Join(parts, "\n"))
	v.AltScreen = true
	if m.opt.Cfg.UI.Mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	title := "lostra"
	if m.status.title != "" {
		title += " · " + m.status.title
	}
	v.WindowTitle = title
	return v
}

func (m *Model) modalView(height int) string {
	width := m.w - 2
	height = max(5, height)
	switch m.modal {
	case modalHelp:
		lines := strings.Split(helpText(m.th), "\n")
		if m.modalScroll > max(0, len(lines)-(height-3)) {
			m.modalScroll = max(0, len(lines)-(height-3))
		}
		end := min(len(lines), m.modalScroll+height-3)
		return fit(box(m.th, "help  (esc closes · j/k scroll)", strings.Join(lines[m.modalScroll:end], "\n"), width), height)
	case modalEngine:
		body := "engine not ready"
		if m.ag != nil {
			body = engineText(m.th, m.status.snap, m.ag.Model(), m.ag.Client().BaseURL, m.engineLog, width)
		}
		return fit(box(m.th, "engine", body, width), height)
	case modalSessions:
		filter := m.th.Dim.Render("filter: ") + m.mp.filter + m.th.Key.Render("▏")
		keys := m.th.Dim.Render("enter switch · ctrl+f fork current · ctrl+x delete · esc close")
		return fit(box(m.th, "sessions", filter+"\n"+m.mp.render(m.th, width-2, height-5)+"\n"+keys, width), height)
	case modalPills:
		filter := m.th.Dim.Render("add file: ") + m.mp.filter + m.th.Key.Render("▏")
		keys := m.th.Dim.Render("type a path · enter pin · ctrl+x unpin · esc close")
		return fit(box(m.th, "pinned files", filter+"\n"+m.mp.render(m.th, width-2, height-5)+"\n"+keys, width), height)
	}
	return ""
}

// fit pads or cuts s to exactly h lines.
func fit(s string, h int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > h {
		lines = lines[:h]
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, 10000, "")
	}
	return strings.Join(lines, "\n")
}

// attachPane shows pending attachments as thumbnail cards above the input.
func (m *Model) attachPane() []string {
	if len(m.attachments) == 0 {
		return nil
	}
	maxW, maxH := 40, 10
	if m.h < 36 {
		maxW, maxH = 24, 5
	}
	var cards [][]string
	used := 0
	for i, a := range m.attachments {
		c := mediaCard(m.th, fmt.Sprintf("pending-%d-%s", i, a.Name), a.Name, a.MIME, a.Data, maxW, maxH)
		w := 0
		for _, l := range c {
			w = max(w, ansi.StringWidth(l))
		}
		if used+w+2 > m.w-2 && len(cards) > 0 {
			cards = append(cards, []string{m.th.Dim.Render(fmt.Sprintf("+%d more", len(m.attachments)-i))})
			break
		}
		used += w + 2
		cards = append(cards, c)
	}
	out := []string{m.th.Key.Render(" ⎘ attached") + m.th.Dim.Render(fmt.Sprintf(" (%d) · enter sends · backspace on empty input removes last · esc clears", len(m.attachments)))}
	for _, l := range cardRow(cards, 2) {
		out = append(out, " "+l)
	}
	return out
}
