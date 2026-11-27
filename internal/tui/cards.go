package tui

import (
	"fmt"
	"image/color"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/state"
)

const streamingThinkingMaxLines = 16

// ActivityStatus carries live spinner/timer/stall telemetry for rendering
// active processing status in the welcome card, transcript footer, and drawer.
type ActivityStatus struct {
	SpinFrame    int
	Elapsed      time.Duration
	IdleDuration time.Duration
}

var brailleSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func spinnerGlyph(frame int) string {
	if frame < 0 {
		frame = 0
	}
	return brailleSpinnerFrames[frame%len(brailleSpinnerFrames)]
}

func formatElapsed(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
}

func renderMiniBar(pct float64, barWidth int, fillColor, emptyColor color.Color) string {
	if barWidth < 4 {
		barWidth = 4
	}
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	filled := int((pct / 100.0 * float64(barWidth)) + 0.5)
	if filled > barWidth {
		filled = barWidth
	}
	fillStr := ""
	if filled > 0 {
		fillStr = lipgloss.NewStyle().Foreground(fillColor).Render(strings.Repeat("━", filled))
	}
	emptyStr := ""
	if barWidth-filled > 0 {
		emptyStr = lipgloss.NewStyle().Foreground(emptyColor).Render(strings.Repeat("─", barWidth-filled))
	}
	return fillStr + emptyStr
}

type cardCacheKey struct {
	id         string
	textLen    int
	done       bool
	collapsed  bool
	focused    bool
	diffStatus string
	width      int
}

type cardRenderer struct {
	cache map[string]cachedCard
}

type cachedCard struct {
	key      cardCacheKey
	rendered string
}

func newCardRenderer() *cardRenderer {
	return &cardRenderer{
		cache: make(map[string]cachedCard),
	}
}

func (cr *cardRenderer) renderTranscript(st *state.SessionState, width int, focusedCardID string, theme Theme) string {
	return cr.renderTranscriptWithActivity(st, width, focusedCardID, theme, ActivityStatus{})
}

func (cr *cardRenderer) renderTranscriptWithActivity(st *state.SessionState, width int, focusedCardID string, theme Theme, act ActivityStatus) string {
	if st == nil || len(st.Items) == 0 {
		return renderWelcomeCardWithActivity(st, width, theme, act)
	}

	parts := make([]string, 0, len(st.Items)+1)
	for _, item := range st.Items {
		focused := (item.Kind == state.ItemThought || item.Kind == state.ItemTool) && item.ID == focusedCardID
		key := cardCacheKey{
			id:         item.ID,
			textLen:    len(item.Text),
			done:       item.Done,
			collapsed:  item.Collapsed,
			focused:    focused,
			diffStatus: item.DiffStatus,
			width:      width,
		}
		if cached, ok := cr.cache[item.ID]; ok && cached.key == key {
			parts = append(parts, cached.rendered)
			continue
		}
		rendered := renderTranscriptItem(item, width, focused, theme)
		cr.cache[item.ID] = cachedCard{key: key, rendered: rendered}
		parts = append(parts, rendered)
	}
	if st.Streaming || st.Engine.State == "loading" || st.Engine.State == "busy" {
		parts = append(parts, renderActiveStatusCard(st, width, theme, act))
	}
	return strings.Join(parts, "\n\n")
}

func renderWelcomeCard(st *state.SessionState, width int, theme Theme) string {
	return renderWelcomeCardWithActivity(st, width, theme, ActivityStatus{})
}

func renderWelcomeCardWithActivity(st *state.SessionState, width int, theme Theme, act ActivityStatus) string {
	cardWidth := max(24, width)
	innerW := max(16, cardWidth-3)

	accent, badgeText, detailText, active := resolveStatusSummary(st, act)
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

	header := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render("lostra") +
		"  " + lipgloss.NewStyle().Bold(true).Foreground(badgeColor).Render(badgeText)
	header = ansi.Truncate(header, innerW, "…")

	sid := "session"
	if st != nil && st.SessionID != "" {
		sid = st.SessionID
	}

	var lines []string
	lines = append(lines, header)
	if detailText != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Truncate(detailText, innerW, "…")))
	}
	if st != nil && st.Telemetry.PrefillTotal > 0 && st.Telemetry.PrefillProcessed < st.Telemetry.PrefillTotal {
		pct := float64(st.Telemetry.PrefillProcessed) / float64(st.Telemetry.PrefillTotal) * 100.0
		bar := renderMiniBar(pct, min(18, max(8, innerW/3)), theme.AccentExplore, theme.BorderSubtle)
		prefillLine := fmt.Sprintf("Prefill %s %d/%d (%.0f%%)", bar, st.Telemetry.PrefillProcessed, st.Telemetry.PrefillTotal, pct)
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.AccentExplore).Render(ansi.Truncate(prefillLine, innerW, "…")))
	}
	if active && act.IdleDuration >= 15*time.Second {
		stall := fmt.Sprintf("⚠ No engine updates for %s — prefilling large context or stalled (Esc to cancel)", formatElapsed(act.IdleDuration))
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.StatusWarn).Render(ansi.Truncate(stall, innerW, "…")))
	}
	if st != nil && len(st.Errors) > 0 {
		lastErr := st.Errors[len(st.Errors)-1]
		errMsg := fmt.Sprintf("✗ %s: %s", lastErr.Code, lastErr.Message)
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.StatusErr).Render(ansi.Truncate(errMsg, innerW, "…")))
	}

	meta := fmt.Sprintf("Session: %s", sid)
	if st != nil && st.ActiveModel != "" {
		meta += fmt.Sprintf("  •  %s", st.ActiveModel)
	}
	lines = append(lines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Truncate(meta, innerW, "…")))
	if st != nil && st.CWD != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate("Dir: "+st.CWD, innerW, "…")))
	}
	hint := "Enter: send/queue  •  Ctrl+Enter: steer  •  Ctrl+B: drawer  •  /new  /help"
	lines = append(lines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate(hint, innerW, "…")))

	cardAccent := theme.AccentPrimary
	if active {
		cardAccent = badgeColor
	}
	return theme.RenderCard(cardAccent, cardWidth, strings.Join(lines, "\n"))
}

func renderActiveStatusCard(st *state.SessionState, width int, theme Theme, act ActivityStatus) string {
	cardWidth := max(24, width)
	innerW := max(16, cardWidth-3)

	accent, badgeText, detailText, _ := resolveStatusSummary(st, act)
	cardColor := theme.AccentExplore
	if accent == "warn" {
		cardColor = theme.StatusWarn
	} else if accent == "err" {
		cardColor = theme.StatusErr
	}

	var lines []string
	head := lipgloss.NewStyle().Bold(true).Foreground(cardColor).Render(badgeText)
	if detailText != "" {
		head += lipgloss.NewStyle().Foreground(theme.TextMuted).Render("  " + detailText)
	}
	if st != nil && st.Streaming {
		head += lipgloss.NewStyle().Foreground(theme.TextDim).Render("  [Esc to stop]")
	}
	lines = append(lines, ansi.Truncate(head, innerW, "…"))

	if st != nil && st.Telemetry.PrefillTotal > 0 && st.Telemetry.PrefillProcessed < st.Telemetry.PrefillTotal {
		pct := float64(st.Telemetry.PrefillProcessed) / float64(st.Telemetry.PrefillTotal) * 100.0
		bar := renderMiniBar(pct, min(20, max(8, innerW/3)), theme.AccentExplore, theme.BorderSubtle)
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.AccentExplore).Render(
			ansi.Truncate(fmt.Sprintf("Prefill %s %d/%d (%.0f%%)", bar, st.Telemetry.PrefillProcessed, st.Telemetry.PrefillTotal, pct), innerW, "…"),
		))
	}
	if act.IdleDuration >= 15*time.Second {
		stall := fmt.Sprintf("⚠ No engine updates for %s — large prefill or stalled (Esc to stop)", formatElapsed(act.IdleDuration))
		lines = append(lines, lipgloss.NewStyle().Foreground(theme.StatusWarn).Render(ansi.Truncate(stall, innerW, "…")))
	}
	return theme.RenderCard(cardColor, cardWidth, strings.Join(lines, "\n"))
}

func activeRunningToolTitle(st *state.SessionState) string {
	if st == nil || st.ActiveTurnID == "" {
		return ""
	}
	for i := len(st.Items) - 1; i >= 0; i-- {
		it := st.Items[i]
		if it.TurnID != st.ActiveTurnID {
			continue
		}
		if it.Kind == state.ItemTool && !it.Done {
			if it.Title != "" {
				return it.Title
			}
			return "tool"
		}
		if it.Kind == state.ItemThought || it.Kind == state.ItemAssistant {
			return ""
		}
	}
	return ""
}

func resolveStatusSummary(st *state.SessionState, act ActivityStatus) (accent, badge, detail string, active bool) {
	spin := spinnerGlyph(act.SpinFrame)
	elapsed := formatElapsed(act.Elapsed)
	suffix := ""
	if elapsed != "" {
		suffix = " (" + elapsed + ")"
	}

	if st == nil {
		return "primary", "● Ready", "", false
	}

	if st.Streaming {
		if toolName := activeRunningToolTitle(st); toolName != "" {
			return "explore", fmt.Sprintf("%s Running %s%s", spin, toolName, suffix), st.Engine.Message, true
		}
		if st.Telemetry.PrefillTotal > 0 && st.Telemetry.PrefillProcessed < st.Telemetry.PrefillTotal {
			pct := float64(st.Telemetry.PrefillProcessed) / float64(st.Telemetry.PrefillTotal) * 100.0
			return "explore", fmt.Sprintf("%s Prefilling %.0f%%%s", spin, pct, suffix), st.Engine.Message, true
		}
		if st.Engine.State == "busy" {
			return "warn", spin + " Engine busy" + suffix, st.Engine.Message, true
		}
		if st.Telemetry.TokensPerSec > 0 {
			return "explore", fmt.Sprintf("%s Generating%s", spin, suffix), fmt.Sprintf("%.1f tok/s", st.Telemetry.TokensPerSec), true
		}
		return "explore", spin + " Processing" + suffix, st.Engine.Message, true
	}

	switch st.Engine.State {
	case "online":
		var parts []string
		if st.Engine.Model != "" {
			parts = append(parts, st.Engine.Model)
		}
		if st.Engine.MaxContext > 0 {
			parts = append(parts, fmt.Sprintf("%dk ctx", st.Engine.MaxContext/1024))
		}
		if st.Engine.VRAMFreeMiB > 0 {
			parts = append(parts, fmt.Sprintf("%d MiB VRAM free", st.Engine.VRAMFreeMiB))
		}
		return "ok", "● Engine online", strings.Join(parts, " • "), false
	case "loading":
		return "warn", spin + " Loading engine" + suffix, st.Engine.Message, true
	case "busy":
		return "warn", spin + " Engine busy" + suffix, st.Engine.Message, true
	case "warning":
		return "warn", "▲ Engine warning", st.Engine.Message, false
	case "offline":
		msg := st.Engine.Message
		if msg == "" {
			msg = "run /engine start or press Ctrl+V"
		}
		return "dim", "○ Engine offline", msg, false
	default:
		return "primary", "● Ready", st.Engine.Message, false
	}
}

func renderTranscriptItem(item state.TranscriptItem, width int, focused bool, theme Theme) string {
	cardWidth := max(24, width)
	innerWidth := max(16, cardWidth-3)

	switch item.Kind {
	case state.ItemUser:
		label := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render("You")
		body := ansi.Wordwrap(item.Text, innerWidth, "")
		return theme.RenderCard(theme.AccentPrimary, cardWidth, label+"\n"+body)

	case state.ItemThought:
		return renderThinkingCard(item, cardWidth, innerWidth, focused, theme)

	case state.ItemAssistant:
		rendered := RenderMarkdown(item.Text, max(20, width-2), theme)
		if rendered == "" && !item.Done {
			rendered = lipgloss.NewStyle().Foreground(theme.TextDim).Render("◌ ...")
		}
		return lipgloss.NewStyle().PaddingLeft(1).Render(rendered)

	case state.ItemTool:
		return renderToolCard(item, cardWidth, innerWidth, focused, theme)

	case state.ItemDiff:
		accent := theme.AccentPlan
		statusLabel := item.DiffStatus
		if statusLabel == "" {
			statusLabel = "pending"
		}
		if statusLabel == "accepted" || statusLabel == "partial" {
			accent = theme.StatusOK
		} else if statusLabel == "rejected" {
			accent = theme.StatusErr
		}
		summary := lipgloss.NewStyle().Foreground(accent).Bold(true).Render(
			fmt.Sprintf("Δ %s (+%d -%d) [%s]", item.Title, item.Additions, item.Deletions, statusLabel),
		)
		return theme.RenderCard(accent, cardWidth, summary)

	case state.ItemSystem:
		title := lipgloss.NewStyle().Foreground(theme.AccentPlan).Bold(true).Render(item.Title)
		if !item.OK {
			title = lipgloss.NewStyle().Foreground(theme.StatusErr).Bold(true).Render(item.Title)
		}
		accent := theme.AccentPlan
		if !item.OK {
			accent = theme.StatusErr
		}
		if !item.Collapsed && strings.TrimSpace(item.Text) != "" {
			body := lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ansi.Wordwrap(strings.TrimSpace(item.Text), innerWidth, ""))
			return theme.RenderCard(accent, cardWidth, title+"\n"+body)
		}
		return theme.RenderCard(accent, cardWidth, title)

	default:
		return theme.RenderCard(theme.BorderSubtle, cardWidth, item.Title+"\n"+item.Text)
	}
}

func renderThinkingCard(item state.TranscriptItem, cardWidth, innerWidth int, focused bool, theme Theme) string {
	accent := theme.TextDim
	if focused {
		accent = theme.AccentExplore
	}

	durSec := float64(item.DurationMs) / 1000.0
	if item.Collapsed {
		summary := fmt.Sprintf("▸ Thought for %.1fs (%d tok)", durSec, item.TokenCount)
		if !item.Done {
			summary = "▸ Thinking... (collapsed)"
		} else if item.TokenCount == 0 {
			summary = fmt.Sprintf("▸ Thought for %.1fs", durSec)
		}
		if focused {
			summary += "  [Ctrl+T]"
		}
		style := lipgloss.NewStyle().Foreground(theme.TextMuted)
		if focused {
			style = style.Foreground(theme.AccentExplore).Bold(true)
		}
		return theme.RenderCard(accent, cardWidth, style.Render(summary))
	}

	var headerText string
	var body string
	if !item.Done {
		headerText = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true).Render("◌ Thinking...")
		body = tailWrappedLines(item.Text, innerWidth, streamingThinkingMaxLines)
	} else {
		headerText = lipgloss.NewStyle().Foreground(theme.TextMuted).Bold(true).Render(
			fmt.Sprintf("▾ Thought for %.1fs (%d tok)", durSec, item.TokenCount),
		)
		body = ansi.Wordwrap(strings.TrimSpace(item.Text), innerWidth, "")
	}

	if body == "" {
		return theme.RenderCard(accent, cardWidth, headerText)
	}
	styledBody := lipgloss.NewStyle().Foreground(theme.TextMuted).Render(body)
	return theme.RenderCard(accent, cardWidth, headerText+"\n"+styledBody)
}

func renderToolCard(item state.TranscriptItem, cardWidth, innerWidth int, focused bool, theme Theme) string {
	accent := theme.StatusWarn
	if item.Done {
		if item.OK {
			accent = theme.StatusOK
		} else {
			accent = theme.StatusErr
		}
	}
	if focused {
		accent = theme.AccentExplore
	}

	if item.Done && item.Collapsed {
		icon := "✓"
		if !item.OK {
			icon = "✗"
		}
		label := fmt.Sprintf("%s %s", icon, item.Title)
		if focused {
			label += "  [Ctrl+O]"
		}
		return theme.RenderCard(accent, cardWidth, lipgloss.NewStyle().Foreground(accent).Render(label))
	}

	var header string
	var body string
	if !item.Done {
		header = lipgloss.NewStyle().Foreground(accent).Bold(true).Render("◌ " + item.Title)
		body = tailWrappedLines(item.Text, innerWidth, 3)
	} else {
		icon := "✓"
		if !item.OK {
			icon = "✗"
		}
		header = lipgloss.NewStyle().Foreground(accent).Bold(true).Render(fmt.Sprintf("%s %s", icon, item.Title))
		body = ansi.Wordwrap(strings.TrimSpace(item.Text), innerWidth, "")
	}

	if body == "" {
		return theme.RenderCard(accent, cardWidth, header)
	}
	return theme.RenderCard(accent, cardWidth, header+"\n"+lipgloss.NewStyle().Foreground(theme.TextMuted).Render(body))
}

// tailWrappedLines wraps text to width and returns at most the last maxLines
// lines, implementing the 3-line rolling viewport for streaming blocks.
func tailWrappedLines(text string, width, maxLines int) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || maxLines <= 0 {
		return ""
	}
	wrapped := ansi.Wordwrap(trimmed, max(8, width), "")
	lines := strings.Split(wrapped, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}
