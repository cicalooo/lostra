package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/event"
	"lostra/internal/state"
)

// RenderContextPillBar renders the interactive pill bar above the prompt input
// displaying active rules (AGENTS.md), pinned @files, handoff checkpoints, and
// live context-window %.
func RenderContextPillBar(st *state.SessionState, width int, focused bool, selectedIdx int, theme Theme) string {
	var chips []string
	var pills []event.ContextPill
	var pct float64
	if st != nil {
		pills = st.ContextPills
		pct = st.Telemetry.ContextPercent
	}

	for i, pill := range pills {
		isSel := focused && i == selectedIdx
		label := pill.Label
		if pill.Tokens > 0 {
			label = fmt.Sprintf("%s (%dt)", pill.Label, pill.Tokens)
		}
		switch pill.Kind {
		case "rule":
			label = "§ " + label
		case "profile":
			label = "⚙ " + label
		case "skill":
			label = "★ @" + label
		case "handoff":
			label = "⇄ " + label
		default:
			label = "@" + label
		}
		chips = append(chips, theme.PillStyle(pill.Pinned || isSel).
			Underline(isSel).
			Bold(isSel).
			Render(label))
	}

	ctxChip := lipgloss.NewStyle().
		Background(theme.SurfaceBg).
		Foreground(theme.TextMuted).
		Padding(0, 1).
		Render(fmt.Sprintf("ctx %.1f%%", pct))
	chips = append(chips, ctxChip)

	if focused {
		hint := lipgloss.NewStyle().Foreground(theme.AccentExplore).
			Render("  [←/→ select  r refresh  d drop  esc done]")
		chips = append(chips, hint)
	} else if len(pills) > 0 {
		hint := lipgloss.NewStyle().Foreground(theme.TextDim).
			Render("  [Ctrl+P pills]")
		chips = append(chips, hint)
	}

	bar := strings.Join(chips, " ")
	return lipgloss.NewStyle().
		Background(theme.CanvasBg).
		Width(max(20, width)).
		Padding(0, 1).
		Render(bar)
}
