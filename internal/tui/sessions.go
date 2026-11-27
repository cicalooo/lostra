package tui

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/sessioncrypto"
	"lostra/internal/sessions"
	"lostra/internal/state"
)

var previewCodeFenceRe = regexp.MustCompile("(?s)```([a-zA-Z0-9_-]*)\\n(.*?)```")

// SessionSwitcherState manages the /sessions (Ctrl+R) fuzzy session switcher
// with live scrollable transcript preview, empty-session filtering, and safe deletion.
type SessionSwitcherState struct {
	Open            bool
	Query           string
	ActiveSessionID string
	ShowEmpty       bool
	HiddenEmpty     int
	Matches         []sessions.SessionSummary
	SelectedIdx     int
	Preview         *state.SessionState
	PreviewOffset   int
	ConfirmDeleteID string
	lastRightW      int
	lastBodyH       int
	codec           *sessioncrypto.Codec
}

// OpenWith refreshes session matches and loads the initial preview.
func (s *SessionSwitcherState) OpenWith(idx *sessions.Indexer) {
	s.OpenWithActive(idx, s.ActiveSessionID)
}

// OpenWithActive refreshes session matches while highlighting activeSessionID.
func (s *SessionSwitcherState) OpenWithActive(idx *sessions.Indexer, activeSessionID string) {
	s.Open = true
	s.Query = ""
	s.SelectedIdx = 0
	s.PreviewOffset = 0
	s.ConfirmDeleteID = ""
	if activeSessionID != "" {
		s.ActiveSessionID = activeSessionID
	}
	if idx != nil {
		s.codec = idx.Codec()
	}
	s.Refresh(idx)
}

// Refresh updates Matches for the current Query and loads the highlighted preview.
func (s *SessionSwitcherState) Refresh(idx *sessions.Indexer) {
	if idx == nil {
		s.Matches = nil
		s.Preview = nil
		s.HiddenEmpty = 0
		return
	}
	prevSelectedID := ""
	if sel, ok := s.Selected(); ok {
		prevSelectedID = sel.SessionID
	}
	s.codec = idx.Codec()
	_, _ = idx.Refresh()
	raw := idx.Search(s.Query, 60)

	s.HiddenEmpty = 0
	if !s.ShowEmpty && strings.TrimSpace(s.Query) == "" {
		nonEmpty := make([]sessions.SessionSummary, 0, len(raw))
		for _, item := range raw {
			if item.TurnCount > 0 {
				nonEmpty = append(nonEmpty, item)
			} else {
				s.HiddenEmpty++
			}
		}
		if len(nonEmpty) > 0 {
			raw = nonEmpty
		} else {
			s.HiddenEmpty = 0
		}
	}

	s.Matches = raw
	if len(s.Matches) == 0 {
		s.SelectedIdx = 0
		s.Preview = nil
		s.PreviewOffset = 0
		s.ConfirmDeleteID = ""
		return
	}
	if prevSelectedID != "" {
		found := false
		for i, m := range s.Matches {
			if m.SessionID == prevSelectedID {
				s.SelectedIdx = i
				found = true
				break
			}
		}
		if !found && s.SelectedIdx >= len(s.Matches) {
			s.SelectedIdx = max(0, len(s.Matches)-1)
		}
	} else if s.SelectedIdx >= len(s.Matches) {
		s.SelectedIdx = max(0, len(s.Matches)-1)
	}

	if sel, ok := s.Selected(); ok && sel.SessionID != prevSelectedID {
		s.PreviewOffset = 0
		s.ConfirmDeleteID = ""
	}
	s.loadPreview()
}

// Move moves the selection cursor by delta and reloads the live preview.
func (s *SessionSwitcherState) Move(delta int) {
	if len(s.Matches) == 0 {
		return
	}
	s.SelectedIdx = (s.SelectedIdx + delta + len(s.Matches)) % len(s.Matches)
	s.PreviewOffset = 0
	s.ConfirmDeleteID = ""
	s.loadPreview()
}

// ScrollPreview scrolls the right-pane transcript preview by delta lines.
func (s *SessionSwitcherState) ScrollPreview(delta int) {
	if s.Preview == nil {
		s.PreviewOffset = 0
		return
	}
	next := s.PreviewOffset + delta
	if next < 0 {
		next = 0
	}
	w := s.lastRightW
	if w <= 0 {
		w = 50
	}
	h := s.lastBodyH
	if h <= 0 {
		h = 10
	}
	totalLines := len(buildPlainPreviewLines(s.Preview, w))
	maxOff := max(0, totalLines-h)
	if next > maxOff {
		next = maxOff
	}
	s.PreviewOffset = next
}

// ToggleShowEmpty toggles visibility of 0-turn empty sessions and refreshes matches.
func (s *SessionSwitcherState) ToggleShowEmpty(idx *sessions.Indexer) {
	s.ShowEmpty = !s.ShowEmpty
	s.SelectedIdx = 0
	s.PreviewOffset = 0
	s.ConfirmDeleteID = ""
	s.Refresh(idx)
}

// RequestDelete implements two-step Ctrl+D confirmation to delete the selected session.
func (s *SessionSwitcherState) RequestDelete(idx *sessions.Indexer) (deletedTitle, statusMsg string, deleted bool) {
	sum, ok := s.Selected()
	if !ok {
		return "", "No session selected", false
	}
	if sum.SessionID == s.ActiveSessionID && s.ActiveSessionID != "" {
		s.ConfirmDeleteID = ""
		return "", "Cannot delete the currently active session", false
	}
	title := sessionDisplayTitle(sum)
	if s.ConfirmDeleteID != sum.SessionID {
		s.ConfirmDeleteID = sum.SessionID
		return "", fmt.Sprintf("Press Ctrl+D again to delete %q", title), false
	}
	s.ConfirmDeleteID = ""
	if idx == nil {
		return "", "Session indexer unavailable", false
	}
	if err := idx.Delete(sum.SessionID); err != nil {
		return "", "Delete failed: " + err.Error(), false
	}
	s.Refresh(idx)
	return title, fmt.Sprintf("Deleted session: %s", title), true
}

// Selected returns the currently highlighted SessionSummary.
func (s SessionSwitcherState) Selected() (sessions.SessionSummary, bool) {
	if s.SelectedIdx < 0 || s.SelectedIdx >= len(s.Matches) {
		return sessions.SessionSummary{}, false
	}
	return s.Matches[s.SelectedIdx], true
}

func (s *SessionSwitcherState) loadPreview() {
	sum, ok := s.Selected()
	if !ok {
		s.Preview = nil
		return
	}
	st, _, err := sessions.LoadTranscriptWithCodec(sum.EventsPath, s.codec)
	if err != nil {
		s.Preview = nil
		return
	}
	if st.Title == "" && sum.Title != "" {
		st.Title = sum.Title
		st.TitleSource = sum.TitleSource
	}
	s.Preview = st
}

// SetLayoutBounds stores the latest switcher container dimensions for accurate
// PgUp/PgDn preview scroll clamping.
func (s *SessionSwitcherState) SetLayoutBounds(width, maxHeight int) {
	boxWidth := max(52, width)
	innerW := max(46, boxWidth-4)
	if maxHeight < 12 {
		maxHeight = 12
	}
	if maxHeight > 24 {
		maxHeight = 24
	}
	leftW := clampInt((innerW*42)/100, 26, 48)
	rightW := max(22, innerW-leftW-2)
	rightInnerW := max(18, rightW-2)
	bodyH := max(6, maxHeight-6)
	s.lastRightW = rightInnerW
	s.lastBodyH = max(3, bodyH-3)
}

// Render formats the 2-pane /sessions (Ctrl+R) fuzzy switcher + transcript preview.
func (s SessionSwitcherState) Render(width int, theme Theme) string {
	return s.RenderSized(width, 20, theme)
}

// RenderSized formats the 2-pane /sessions modal sized cleanly within maxHeight.
func (s SessionSwitcherState) RenderSized(width, maxHeight int, theme Theme) string {
	boxWidth := max(52, width)
	innerW := max(46, boxWidth-4)
	if maxHeight < 12 {
		maxHeight = 12
	}
	if maxHeight > 24 {
		maxHeight = 24
	}

	leftW := clampInt((innerW*42)/100, 26, 48)
	rightW := max(22, innerW-leftW-2)
	rightInnerW := max(18, rightW-2)

	// Top header bar with live search prompt and match count.
	badge := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render("Sessions [Ctrl+R]")
	qText := s.Query
	if qText == "" {
		qText = lipgloss.NewStyle().Foreground(theme.TextDim).Render("search title, prompt, or model...")
	} else {
		qText = lipgloss.NewStyle().Foreground(theme.TextPrimary).Bold(true).Render(qText)
	}
	cursor := lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true).Render("▏")
	searchBox := lipgloss.NewStyle().Foreground(theme.TextMuted).Render("  ⌕ ") + qText + cursor

	var countParts []string
	if len(s.Matches) > 0 {
		countParts = append(countParts, fmt.Sprintf("[%d/%d]", s.SelectedIdx+1, len(s.Matches)))
	} else {
		countParts = append(countParts, "[0/0]")
	}
	if s.HiddenEmpty > 0 {
		countParts = append(countParts, fmt.Sprintf("+%d empty", s.HiddenEmpty))
	} else if s.ShowEmpty {
		countParts = append(countParts, "all shown")
	}
	countStr := lipgloss.NewStyle().Foreground(theme.TextDim).Render("  " + strings.Join(countParts, " · "))
	header := ansi.Truncate(badge+searchBox+countStr, innerW, "…")
	topDivider := lipgloss.NewStyle().Foreground(theme.BorderSubtle).Render(strings.Repeat("─", innerW))

	// Body height minus header (2), meta/footer (2), card border (2).
	bodyH := max(6, maxHeight-6)

	// Left pane: 2-line session cards with scroll window.
	var leftLines []string
	if len(s.Matches) == 0 {
		leftLines = append(leftLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render("  no matching sessions"))
		if s.Query != "" {
			leftLines = append(leftLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render("  try clearing search query"))
		}
	} else {
		slots := max(2, (bodyH-1)/2)
		if slots > len(s.Matches) {
			slots = len(s.Matches)
		}
		start := 0
		if s.SelectedIdx >= slots {
			start = s.SelectedIdx - slots + 1
		}
		if start+slots > len(s.Matches) {
			start = max(0, len(s.Matches)-slots)
		}
		end := min(len(s.Matches), start+slots)

		for i := start; i < end; i++ {
			m := s.Matches[i]
			selected := i == s.SelectedIdx
			isActive := s.ActiveSessionID != "" && m.SessionID == s.ActiveSessionID

			prefix := "  "
			titleStyle := lipgloss.NewStyle().Foreground(theme.TextPrimary)
			if selected {
				prefix = "▸ "
				titleStyle = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true)
			}
			activeDot := ""
			if isActive {
				activeDot = lipgloss.NewStyle().Foreground(theme.StatusOK).Render("● ")
			}
			title := sessionDisplayTitle(m)
			availTitle := max(10, leftW-ansi.StringWidth(prefix)-ansi.StringWidth(activeDot)-1)
			line1 := titleStyle.Render(prefix) + activeDot + titleStyle.Render(ansi.Truncate(title, availTitle, "…"))

			metaParts := []string{
				formatRelativeTime(m.UpdatedAt),
				fmt.Sprintf("%dt", m.TurnCount),
			}
			if sm := shortenModelName(m.Model); sm != "" {
				metaParts = append(metaParts, sm)
			}
			if m.CheckpointCount > 0 {
				metaParts = append(metaParts, fmt.Sprintf("⚑%d", m.CheckpointCount))
			}
			if m.CompactionCount > 0 {
				metaParts = append(metaParts, fmt.Sprintf("◈%d", m.CompactionCount))
			}
			metaText := "  " + strings.Join(metaParts, " · ")
			metaStyle := lipgloss.NewStyle().Foreground(theme.TextDim)
			if selected {
				metaStyle = lipgloss.NewStyle().Foreground(theme.TextMuted)
			}
			line2 := metaStyle.Render(ansi.Truncate(metaText, leftW-1, "…"))
			leftLines = append(leftLines, line1, line2)
		}
		if len(s.Matches) > slots {
			scrollNote := fmt.Sprintf("  %d–%d of %d", start+1, end, len(s.Matches))
			leftLines = append(leftLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate(scrollNote, leftW-1, "…")))
		}
	}

	// Right pane: Metadata header + rich scrollable transcript preview.
	var rightLines []string
	sel, hasSel := s.Selected()
	if !hasSel || s.Preview == nil {
		rightLines = append(rightLines, lipgloss.NewStyle().Bold(true).Foreground(theme.TextMuted).Render("Transcript Preview"))
		rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render("  Select a session to inspect its transcript."))
	} else {
		title := sessionDisplayTitle(sel)
		var titleBadges []string
		if s.ActiveSessionID != "" && sel.SessionID == s.ActiveSessionID {
			titleBadges = append(titleBadges, lipgloss.NewStyle().Foreground(theme.StatusOK).Render("[active]"))
		}
		if sel.TitleSource == "user" {
			titleBadges = append(titleBadges, lipgloss.NewStyle().Foreground(theme.AccentPlan).Render("[custom]"))
		}
		rightHead := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render(
			ansi.Truncate(title, max(12, rightInnerW-16), "…"),
		)
		if len(titleBadges) > 0 {
			rightHead += " " + strings.Join(titleBadges, " ")
		}

		// Metadata line: role · model · turns · tools · dir · shortID
		var info []string
		if s.Preview.ActiveRole != "" {
			info = append(info, strings.ToUpper(s.Preview.ActiveRole))
		}
		if sm := shortenModelName(s.Preview.ActiveModel); sm != "" {
			info = append(info, sm)
		}
		info = append(info, fmt.Sprintf("%d turns", s.Preview.TurnCount))
		if sel.ToolCallCount > 0 {
			info = append(info, fmt.Sprintf("%d tools", sel.ToolCallCount))
		}
		if s.Preview.CWD != "" {
			base := filepath.Base(s.Preview.CWD)
			if base != "" && base != "." && base != "/" {
				info = append(info, "dir:"+base)
			}
		}
		info = append(info, shortenSessionID(sel.SessionID))

		previewBodyH := max(3, bodyH-3)
		renderedPreview := buildStyledPreviewLines(s.Preview, rightInnerW, theme)
		offset := s.PreviewOffset
		maxOff := max(0, len(renderedPreview)-previewBodyH)
		if offset > maxOff {
			offset = maxOff
		}
		if len(renderedPreview) > previewBodyH {
			pct := 0
			if maxOff > 0 {
				pct = (offset * 100) / maxOff
			}
			scrollBadge := fmt.Sprintf(" [%d%%]", pct)
			if offset == 0 {
				scrollBadge = " [top]"
			} else if offset == maxOff {
				scrollBadge = " [end]"
			}
			rightHead += lipgloss.NewStyle().Foreground(theme.TextDim).Render(scrollBadge)
		}

		rightLines = append(rightLines, ansi.Truncate(rightHead, rightInnerW, "…"))
		rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(
			ansi.Truncate(strings.Join(info, " · "), rightInnerW, "…"),
		))
		rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.BorderSubtle).Render(strings.Repeat("─", rightInnerW)))

		if len(renderedPreview) == 0 {
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render("  (empty session — no messages yet)"))
		} else {
			endIdx := min(len(renderedPreview), offset+previewBodyH)
			rightLines = append(rightLines, renderedPreview[offset:endIdx]...)
		}
	}

	leftPane := lipgloss.NewStyle().Width(leftW).Render(strings.Join(leftLines, "\n"))
	rightPane := lipgloss.NewStyle().Width(rightW).Border(leftAccentBorder, false, false, false, true).
		BorderForeground(theme.BorderSubtle).PaddingLeft(1).Render(strings.Join(rightLines, "\n"))

	body := lipgloss.JoinHorizontal(lipgloss.Top, leftPane, rightPane)

	var footer string
	if s.ConfirmDeleteID != "" && hasSel && s.ConfirmDeleteID == sel.SessionID {
		warn := fmt.Sprintf("⚠ Press Ctrl+D again to permanently delete %q (any other key cancels)", sessionDisplayTitle(sel))
		footer = lipgloss.NewStyle().Bold(true).Foreground(theme.StatusWarn).Render(ansi.Truncate(warn, innerW, "…"))
	} else {
		hints := "↑/↓ select  ·  Enter load  ·  PgUp/PgDn scroll preview  ·  Ctrl+E empty  ·  Ctrl+D delete  ·  Esc close"
		footer = lipgloss.NewStyle().Foreground(theme.TextDim).Render(ansi.Truncate(hints, innerW, "…"))
	}

	content := header + "\n" + topDivider + "\n" + body + "\n" + topDivider + "\n" + footer
	return theme.RenderCard(theme.AccentPrimary, boxWidth, content)
}

func buildPlainPreviewLines(st *state.SessionState, width int) []string {
	return buildPreviewLinesWithTheme(st, width, Theme{}, false)
}

func buildStyledPreviewLines(st *state.SessionState, width int, theme Theme) []string {
	return buildPreviewLinesWithTheme(st, width, theme, true)
}

func buildPreviewLinesWithTheme(st *state.SessionState, width int, theme Theme, styled bool) []string {
	if st == nil || len(st.Items) == 0 {
		return nil
	}
	w := max(16, width)
	var lines []string

	renderLine := func(stStyle lipgloss.Style, text string) string {
		if !styled {
			return text
		}
		return stStyle.Render(text)
	}

	i := 0
	for i < len(st.Items) {
		item := st.Items[i]
		switch item.Kind {
		case state.ItemUser:
			badge := renderLine(lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary), "▸ You")
			lines = append(lines, badge)
			wrapped := wrapBoundedLines(compactPreviewProse(item.Text), max(12, w-2), 4)
			for _, wl := range wrapped {
				lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(theme.TextPrimary), "  "+wl))
			}
			lines = append(lines, "")

		case state.ItemAssistant:
			if strings.TrimSpace(item.Text) != "" {
				badge := renderLine(lipgloss.NewStyle().Bold(true).Foreground(theme.AccentExplore), "◆ AI")
				lines = append(lines, badge)
				wrapped := wrapBoundedLines(compactPreviewProse(item.Text), max(12, w-2), 5)
				for _, wl := range wrapped {
					lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(theme.TextMuted), "  "+wl))
				}
				lines = append(lines, "")
			}

		case state.ItemTool:
			j := i
			var names []string
			okCount := 0
			failCount := 0
			for j < len(st.Items) && st.Items[j].Kind == state.ItemTool {
				tItem := st.Items[j]
				names = append(names, strings.TrimSpace(tItem.Title))
				if tItem.OK {
					okCount++
				} else if tItem.Done {
					failCount++
				}
				j++
			}
			count := j - i
			if count == 1 {
				mark := "✓"
				col := theme.StatusOK
				if !item.OK && item.Done {
					mark = "✗"
					col = theme.StatusErr
				}
				detail := strings.Join(strings.Fields(item.Text), " ")
				if detail == "" {
					detail = item.Title
				}
				line := fmt.Sprintf("  %s %s", mark, ansi.Truncate(detail, max(10, w-5), "…"))
				lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(col), line))
			} else {
				summary := summarizeToolGroupNames(names, 3)
				col := theme.TextDim
				if failCount > 0 {
					col = theme.StatusWarn
				}
				line := fmt.Sprintf("  ⚙ %d tools: %s (%d ok", count, summary, okCount)
				if failCount > 0 {
					line += fmt.Sprintf(", %d err", failCount)
				}
				line += ")"
				lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(col), ansi.Truncate(line, w, "…")))
			}
			i = j
			continue

		case state.ItemDiff:
			label := item.Title
			if label == "" {
				label = "diff"
			}
			line := fmt.Sprintf("  ± %s (+%d/-%d)", label, item.Additions, item.Deletions)
			lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(theme.AccentPlan), ansi.Truncate(line, w, "…")))

		case state.ItemThought:
			// Show reasoning only when no assistant text follows in the same turn.
			hasReply := false
			for k := i + 1; k < len(st.Items) && st.Items[k].TurnID == item.TurnID; k++ {
				if st.Items[k].Kind == state.ItemAssistant || st.Items[k].Kind == state.ItemTool {
					hasReply = true
					break
				}
			}
			if !hasReply && strings.TrimSpace(item.Text) != "" {
				line := fmt.Sprintf("  💭 %s", strings.Join(strings.Fields(item.Text), " "))
				lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(theme.TextDim), ansi.Truncate(line, w, "…")))
			}

		case state.ItemSystem:
			if strings.TrimSpace(item.Text) != "" {
				line := fmt.Sprintf("  ◈ %s: %s", item.Title, strings.Join(strings.Fields(item.Text), " "))
				lines = append(lines, renderLine(lipgloss.NewStyle().Foreground(theme.TextDim), ansi.Truncate(line, w, "…")))
			}
		}
		i++
	}

	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func compactPreviewProse(raw string) string {
	s := previewCodeFenceRe.ReplaceAllStringFunc(raw, func(block string) string {
		m := previewCodeFenceRe.FindStringSubmatch(block)
		lang := "code"
		if len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
			lang = strings.TrimSpace(m[1])
		}
		return fmt.Sprintf(" [code:%s] ", lang)
	})
	return strings.Join(strings.Fields(s), " ")
}

func wrapBoundedLines(text string, width, maxLines int) []string {
	if text == "" {
		return nil
	}
	wrapped := strings.Split(ansi.Wordwrap(text, max(10, width), ""), "\n")
	if len(wrapped) > maxLines {
		last := wrapped[maxLines-1]
		wrapped = wrapped[:maxLines]
		wrapped[maxLines-1] = ansi.Truncate(last, max(4, width-1), "") + "…"
	}
	return wrapped
}

func summarizeToolGroupNames(names []string, maxShow int) string {
	seen := make(map[string]bool)
	var unique []string
	for _, n := range names {
		if n == "" {
			n = "tool"
		}
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}
	if len(unique) <= maxShow {
		return strings.Join(unique, ", ")
	}
	return strings.Join(unique[:maxShow], ", ") + fmt.Sprintf(" +%d", len(unique)-maxShow)
}

func sessionDisplayTitle(sum sessions.SessionSummary) string {
	if strings.TrimSpace(sum.Title) != "" {
		return strings.TrimSpace(sum.Title)
	}
	if strings.TrimSpace(sum.FirstPrompt) != "" {
		return strings.Join(strings.Fields(sum.FirstPrompt), " ")
	}
	return sum.SessionID
}

func shortenModelName(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return ""
	}
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx < len(m)-1 {
		m = m[idx+1:]
	}
	m = strings.TrimSuffix(m, ".gguf")
	if len(m) > 22 {
		return m[:21] + "…"
	}
	return m
}

func shortenSessionID(id string) string {
	if len(id) <= 18 {
		return id
	}
	return id[len(id)-12:]
}

func formatRelativeTime(ts time.Time) string {
	if ts.IsZero() {
		return "unknown"
	}
	d := time.Since(ts)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 48*time.Hour:
		return "yesterday"
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return ts.Local().Format("Jan 2")
	}
}
