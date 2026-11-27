package tui

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/state"
)

// RenderSubagentStrips renders compact docked progress bars above the input bar
// for background Explore sub-agents so they never flood the main transcript.
func RenderSubagentStrips(subAgents map[string]*state.SubagentStatus, width int, theme Theme) string {
	if len(subAgents) == 0 {
		return ""
	}
	ids := sortedSubagentIDs(subAgents)
	boxWidth := max(30, width)
	innerW := max(20, boxWidth-3)

	var lines []string
	for _, id := range ids {
		sa := subAgents[id]
		if sa == nil {
			continue
		}
		icon := "◌"
		accent := theme.AccentExplore
		if sa.Done {
			if sa.OK {
				icon = "✓"
				accent = theme.StatusOK
			} else {
				icon = "✗"
				accent = theme.StatusErr
			}
		}

		progress := ""
		if sa.TotalSteps > 0 {
			progress = fmt.Sprintf("[%d/%d] ", sa.CompletedSteps, sa.TotalSteps)
		}
		detail := sa.Detail
		if sa.Done && sa.Summary != "" {
			detail = sa.Summary
		}
		row := fmt.Sprintf("%s explore: %s  %s%s", icon, sa.Task, progress, detail)
		lines = append(lines, lipgloss.NewStyle().Foreground(accent).Render(ansi.Truncate(row, innerW, "…")))
	}

	if len(lines) == 0 {
		return ""
	}
	return theme.RenderBox(theme.AccentExplore, theme.SurfaceBg, boxWidth, strings.Join(lines, "\n"))
}

// RenderRightRailContent renders the scrollable body of the Session Drawer
// (active status, Engine & VRAM telemetry, Context Budget & pills, Explore
// Sub-Agents, and Checkpoints) wrapped cleanly to width.
func RenderRightRailContent(st *state.SessionState, width int, theme Theme, act ActivityStatus) string {
	if width < 22 {
		width = 22
	}
	innerW := max(18, width-3)
	divider := lipgloss.NewStyle().Foreground(theme.BorderSubtle).Render(strings.Repeat("─", innerW))

	var sections []string

	// 1. Live Status & Session summary.
	accent, badge, detail, active := resolveStatusSummary(st, act)
	badgeColor := theme.AccentPrimary
	switch accent {
	case "ok":
		badgeColor = theme.StatusOK
	case "warn":
		badgeColor = theme.StatusWarn
	case "err":
		badgeColor = theme.StatusErr
	case "explore":
		badgeColor = theme.AccentExplore
	case "dim":
		badgeColor = theme.TextDim
	}

	var statusLines []string
	statusLines = append(statusLines, lipgloss.NewStyle().Bold(true).Foreground(badgeColor).Render(ansi.Truncate(badge, innerW, "…")))
	if detail != "" {
		statusLines = append(statusLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Wordwrap(detail, innerW, "")))
	}
	if active && act.IdleDuration >= 15*time.Second {
		warn := fmt.Sprintf("⚠ No updates for %s (Esc to cancel)", formatElapsed(act.IdleDuration))
		statusLines = append(statusLines, lipgloss.NewStyle().Foreground(theme.StatusWarn).Render(ansi.Wordwrap(warn, innerW, "")))
	}
	if st != nil {
		if strings.TrimSpace(st.Title) != "" {
			statusLines = append(statusLines, lipgloss.NewStyle().Bold(true).Foreground(theme.TextPrimary).Render(ansi.Truncate(st.Title, innerW, "…")))
		}
		if st.SessionID != "" {
			statusLines = append(statusLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate("id: "+st.SessionID, innerW, "…")))
		}
		if st.CWD != "" {
			base := filepath.Base(st.CWD)
			if base == "" || base == "." || base == "/" {
				base = st.CWD
			}
			statusLines = append(statusLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate("dir: "+base, innerW, "…")))
		}
		if len(st.Errors) > 0 {
			lastErr := st.Errors[len(st.Errors)-1]
			statusLines = append(statusLines, lipgloss.NewStyle().Foreground(theme.StatusErr).Render(
				ansi.Wordwrap("✗ "+lastErr.Code+": "+lastErr.Message, innerW, ""),
			))
		}
	}
	sections = append(sections, strings.Join(statusLines, "\n"))

	// 2. Engine & VRAM Handshake.
	if st != nil && (st.Engine.State != "" || st.Engine.VRAMFreeMiB > 0 || st.Engine.VRAMTotalMiB > 0 || st.Telemetry.VRAMFreeMiB > 0 || st.Telemetry.DraftOffered > 0) {
		engHdr := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentExplore).Render("Engine & VRAM")
		var engLines []string
		stateLabel := st.Engine.State
		if stateLabel == "" {
			stateLabel = "local"
		}
		engLines = append(engLines, drawerKV("state", stateLabel, innerW, theme))
		if st.Engine.VRAMTotalMiB > 0 {
			used := max(0, st.Engine.VRAMTotalMiB-st.Engine.VRAMFreeMiB)
			pct := float64(used) / float64(st.Engine.VRAMTotalMiB) * 100.0
			bar := renderMiniBar(pct, min(12, max(6, innerW-16)), theme.AccentExplore, theme.BorderSubtle)
			engLines = append(engLines, "  "+bar+lipgloss.NewStyle().Foreground(theme.TextMuted).Render(fmt.Sprintf(" %d/%d MiB", used, st.Engine.VRAMTotalMiB)))
			engLines = append(engLines, drawerKV("free/res", fmt.Sprintf("%d / %d MiB", st.Engine.VRAMFreeMiB, st.Engine.VRAMReserveMiB), innerW, theme))
		} else if st.Engine.VRAMFreeMiB > 0 {
			engLines = append(engLines, drawerKV("VRAM free", fmt.Sprintf("%d MiB (res %d)", st.Engine.VRAMFreeMiB, st.Engine.VRAMReserveMiB), innerW, theme))
		}
		if st.Engine.RAMAvailMiB > 0 {
			engLines = append(engLines, drawerKV("RAM avail", fmt.Sprintf("%.1f GiB", float64(st.Engine.RAMAvailMiB)/1024.0), innerW, theme))
		}
		if st.Telemetry.CachedTokens > 0 {
			engLines = append(engLines, drawerKV("KV cached", fmt.Sprintf("%d tok", st.Telemetry.CachedTokens), innerW, theme))
		}
		if st.Telemetry.DraftOffered > 0 {
			pct := float64(st.Telemetry.DraftAccepted) / float64(st.Telemetry.DraftOffered) * 100.0
			engLines = append(engLines, drawerKV("MTP draft", fmt.Sprintf("%d/%d (%.0f%%)", st.Telemetry.DraftAccepted, st.Telemetry.DraftOffered, pct), innerW, theme))
		}
		sections = append(sections, engHdr+"\n"+strings.Join(engLines, "\n"))
	}

	// 3. Context Budget & Pills.
	ctxHdr := lipgloss.NewStyle().Bold(true).Foreground(theme.TextMuted).Render("Context")
	var ctxLines []string
	if st != nil {
		ctxBar := renderMiniBar(st.Telemetry.ContextPercent, min(12, max(6, innerW-16)), theme.AccentPrimary, theme.BorderSubtle)
		ctxSummary := fmt.Sprintf("  %s %.1f%% (%d tok)", ctxBar, st.Telemetry.ContextPercent, st.Telemetry.PromptTokens)
		ctxLines = append(ctxLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Truncate(ctxSummary, innerW, "…")))
		for _, p := range st.ContextPills {
			kindTag := p.Kind
			if kindTag == "" {
				kindTag = "pill"
			}
			line := fmt.Sprintf("  • [%s] %s (%dt)", kindTag, p.Label, p.Tokens)
			ctxLines = append(ctxLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate(line, innerW, "…")))
		}
	}
	sections = append(sections, ctxHdr+"\n"+strings.Join(ctxLines, "\n"))

	// 4. Sub-Agents.
	if st != nil && len(st.SubAgents) > 0 {
		saHdr := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentExplore).Render("Explore Sub-Agents")
		var saLines []string
		for _, id := range sortedSubagentIDs(st.SubAgents) {
			sa := st.SubAgents[id]
			if sa == nil {
				continue
			}
			icon := "◌"
			col := theme.AccentExplore
			if sa.Done {
				if sa.OK {
					icon = "✓"
					col = theme.StatusOK
				} else {
					icon = "✗"
					col = theme.StatusErr
				}
			}
			stepInfo := sa.Status
			if sa.TotalSteps > 0 {
				stepInfo = fmt.Sprintf("%s %d/%d", sa.Status, sa.CompletedSteps, sa.TotalSteps)
			}
			titleLine := fmt.Sprintf("  %s %s [%s]", icon, sa.Task, stepInfo)
			saLines = append(saLines, lipgloss.NewStyle().Foreground(col).Render(ansi.Truncate(titleLine, innerW, "…")))
			detailTxt := sa.Detail
			if sa.Summary != "" {
				detailTxt = sa.Summary
			}
			if detailTxt != "" {
				wrapped := ansi.Wordwrap(detailTxt, max(10, innerW-4), "")
				for _, wl := range strings.Split(wrapped, "\n") {
					saLines = append(saLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render("    "+wl))
				}
			}
		}
		sections = append(sections, saHdr+"\n"+strings.Join(saLines, "\n"))
	}

	// 5. Checkpoints.
	if st != nil && len(st.Checkpoints) > 0 {
		chkHdr := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPlan).Render("Checkpoints")
		var chkLines []string
		for i, chk := range st.Checkpoints {
			mark := "•"
			col := theme.TextMuted
			if chk.Restored {
				mark = "↺"
				col = theme.AccentPlan
			}
			label := fmt.Sprintf("  %s #%d %s", mark, i+1, chk.BatchLabel)
			chkLines = append(chkLines, lipgloss.NewStyle().Foreground(col).Render(ansi.Truncate(label, innerW, "…")))
		}
		sections = append(sections, chkHdr+"\n"+strings.Join(chkLines, "\n"))
	}

	return strings.Join(sections, "\n"+divider+"\n")
}

func drawerKV(key, val string, innerW int, theme Theme) string {
	line := fmt.Sprintf("  %-10s %s", key+":", val)
	return lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Truncate(line, innerW, "…"))
}

// RenderRightRailFrame frames a scrollable viewport inside the Ctrl+B drawer
// with a fixed header, scroll indicator, and optional footer hint.
func RenderRightRailFrame(vp viewport.Model, width, height int, theme Theme) string {
	return RenderRightRailFrameWithSelection(vp, width, height, theme, TextSelection{})
}

// RenderRightRailFrameWithSelection frames the Ctrl+B drawer viewport and
// applies in-TUI selection highlighting when a drawer selection is active.
func RenderRightRailFrameWithSelection(vp viewport.Model, width, height int, theme Theme, sel TextSelection) string {
	if width < 22 {
		width = 22
	}
	innerW := max(18, width-3)

	scrollTag := ""
	if vp.TotalLineCount() > vp.Height() {
		pct := int(vp.ScrollPercent()*100 + 0.5)
		scrollTag = fmt.Sprintf(" %d%%", pct)
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render("Session Drawer  [Ctrl+B]") +
		lipgloss.NewStyle().Foreground(theme.TextDim).Render(scrollTag)
	rule := lipgloss.NewStyle().Foreground(theme.BorderSubtle).Render(strings.Repeat("─", innerW))

	vpView := vp.View()
	if sel.HasSelection() && sel.Pane == selectionPaneDrawer {
		hlStyle := lipgloss.NewStyle().Background(theme.AccentPrimary).Foreground(theme.CanvasBg)
		vpView = applySelectionHighlight(vpView, vp.YOffset(), vp.XOffset(), sel, hlStyle)
	}

	parts := []string{
		ansi.Truncate(title, innerW, "…"),
		rule,
		vpView,
	}
	if vp.TotalLineCount() > vp.Height() {
		footer := lipgloss.NewStyle().Foreground(theme.TextDim).Render("↑↓ scroll: wheel / Alt+PgUp/Dn")
		parts = append(parts, ansi.Truncate(footer, innerW, "…"))
	}

	body := withBg(strings.Join(parts, "\n"), theme.SurfaceBg)
	return lipgloss.NewStyle().
		Background(theme.SurfaceBg).
		Border(leftAccentBorder, false, false, false, true).
		BorderForeground(theme.BorderActive).
		BorderBackground(theme.SurfaceBg).
		Padding(0, 1).
		Width(width).
		Height(max(4, height)).
		Render(body)
}

// RenderRightRail renders the toggleable Ctrl+B side drawer showing Engine &
// VRAM Handshake telemetry, Context Budget, Sub-Agent details, and Checkpoints.
func RenderRightRail(st *state.SessionState, width, height int, theme Theme) string {
	if width < 22 {
		width = 22
	}
	h := max(4, height)
	innerW := max(18, width-3)
	content := RenderRightRailContent(st, width, theme, ActivityStatus{})
	vpHeight := max(2, h-2)
	if len(strings.Split(content, "\n")) > vpHeight {
		vpHeight = max(2, h-3)
	}
	vp := viewport.New(viewport.WithWidth(innerW), viewport.WithHeight(vpHeight))
	vp.SoftWrap = false
	vp.SetContent(content)
	return RenderRightRailFrame(vp, width, h, theme)
}

func sortedSubagentIDs(m map[string]*state.SubagentStatus) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func truncateStr(s string, maxLen int) string {
	if maxLen <= 3 {
		return s
	}
	return ansi.Truncate(s, maxLen, "...")
}
