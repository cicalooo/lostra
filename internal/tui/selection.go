package tui

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type selectionPane int

const (
	selectionPaneNone selectionPane = iota
	selectionPaneMain
	selectionPaneDrawer
)

// TextSelection tracks an active mouse-drag, double-click, or triple-click
// text selection inside either the main transcript viewport or the right drawer.
type TextSelection struct {
	Pane       selectionPane
	Active     bool
	Selecting  bool
	AnchorLine int
	AnchorCol  int
	EndLine    int
	EndCol     int
}

// Clear resets the selection state.
func (s *TextSelection) Clear() {
	*s = TextSelection{}
}

// HasSelection reports whether a non-empty text selection is active.
func (s TextSelection) HasSelection() bool {
	return s.Active && s.Pane != selectionPaneNone
}

// Normalized returns the ordered (startLine, startCol, endLine, endCol) bounds
// regardless of whether the user dragged forward or backward.
func (s TextSelection) Normalized() (startLine, startCol, endLine, endCol int) {
	if s.AnchorLine < s.EndLine || (s.AnchorLine == s.EndLine && s.AnchorCol <= s.EndCol) {
		return s.AnchorLine, s.AnchorCol, s.EndLine, s.EndCol
	}
	return s.EndLine, s.EndCol, s.AnchorLine, s.AnchorCol
}

func viewportVisualLines(content string, width int, softWrap bool) []string {
	if content == "" {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if !softWrap || width <= 0 {
		return rawLines
	}
	out := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		w := ansi.StringWidth(line)
		if w <= width {
			out = append(out, line)
			continue
		}
		for idx := 0; idx < w; idx += width {
			out = append(out, ansi.Cut(line, idx, idx+width))
		}
	}
	return out
}

func selectionRangeForLine(docLine, lineWidth int, sel TextSelection) (int, int, bool) {
	if !sel.HasSelection() || lineWidth <= 0 {
		return 0, 0, false
	}
	startLine, startCol, endLine, endCol := sel.Normalized()
	if docLine < startLine || docLine > endLine {
		return 0, 0, false
	}
	c0 := 0
	if docLine == startLine {
		c0 = startCol
	}
	c1 := lineWidth
	if docLine == endLine {
		c1 = endCol + 1
	}
	c0 = clampInt(c0, 0, lineWidth)
	c1 = clampInt(c1, 0, lineWidth)
	if c1 <= c0 {
		return 0, 0, false
	}
	return c0, c1, true
}

func stripCardPrefix(line string) string {
	if strings.HasPrefix(line, "┃ ") {
		return strings.TrimPrefix(line, "┃ ")
	}
	if strings.HasPrefix(line, "┃") {
		return strings.TrimPrefix(line, "┃")
	}
	return line
}

func extractSelectedText(content string, width int, softWrap bool, sel TextSelection) string {
	if !sel.HasSelection() {
		return ""
	}
	visLines := viewportVisualLines(content, width, softWrap)
	if len(visLines) == 0 {
		return ""
	}
	startLine, _, endLine, _ := sel.Normalized()
	startLine = clampInt(startLine, 0, len(visLines)-1)
	endLine = clampInt(endLine, 0, len(visLines)-1)
	if endLine < startLine {
		return ""
	}

	var out []string
	for lineIdx := startLine; lineIdx <= endLine; lineIdx++ {
		line := visLines[lineIdx]
		lineW := ansi.StringWidth(line)
		c0, c1, ok := selectionRangeForLine(lineIdx, lineW, sel)
		if !ok {
			if lineIdx > startLine && lineIdx < endLine {
				out = append(out, "")
			}
			continue
		}
		plain := ansi.Strip(ansi.Cut(line, c0, c1))
		if c0 == 0 {
			plain = stripCardPrefix(plain)
		}
		plain = strings.TrimRight(plain, " ")
		out = append(out, plain)
	}
	return strings.Join(out, "\n")
}

func applySelectionHighlight(renderedView string, yOffset, xOffset int, sel TextSelection, style lipgloss.Style) string {
	if !sel.HasSelection() || renderedView == "" {
		return renderedView
	}
	lines := strings.Split(renderedView, "\n")
	for i, visLine := range lines {
		lineW := ansi.StringWidth(visLine)
		if lineW <= 0 {
			continue
		}
		docLine := yOffset + i
		c0, c1, ok := selectionRangeForLine(docLine, lineW+xOffset, sel)
		if !ok {
			continue
		}
		visC0 := clampInt(c0-xOffset, 0, lineW)
		visC1 := clampInt(c1-xOffset, 0, lineW)
		if visC1 <= visC0 {
			continue
		}
		prefix := ansi.Cut(visLine, 0, visC0)
		selectedPlain := ansi.Strip(ansi.Cut(visLine, visC0, visC1))
		suffix := ansi.Cut(visLine, visC1, lineW)
		lines[i] = prefix + style.Render(selectedPlain) + suffix
	}
	return strings.Join(lines, "\n")
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == '/' || r == ':'
}

// wordBoundsAt returns inclusive [startCol, endCol] visual cell columns for the
// word under col on a rendered line.
func wordBoundsAt(line string, col int) (int, int) {
	plain := ansi.Strip(line)
	lineW := ansi.StringWidth(plain)
	if lineW <= 0 {
		return 0, 0
	}
	col = clampInt(col, 0, lineW-1)
	cellAt := func(c int) rune {
		seg := ansi.Cut(plain, c, c+1)
		for _, r := range seg {
			return r
		}
		return ' '
	}
	targetWord := isWordRune(cellAt(col))
	start := col
	for start > 0 && isWordRune(cellAt(start-1)) == targetWord {
		start--
	}
	end := col
	for end+1 < lineW && isWordRune(cellAt(end+1)) == targetWord {
		end++
	}
	return start, end
}

// lineBounds returns inclusive [startCol, endCol] visual cell columns for a
// line, skipping any decorative leading card border ("┃ ") and trailing spaces.
func lineBounds(line string) (int, int) {
	plain := ansi.Strip(line)
	lineW := ansi.StringWidth(plain)
	if lineW <= 0 {
		return 0, 0
	}
	start := 0
	if strings.HasPrefix(plain, "┃ ") {
		start = 2
	} else if strings.HasPrefix(plain, "┃") {
		start = 1
	}
	for start < lineW && ansi.Cut(plain, start, start+1) == " " {
		start++
	}
	trimmed := strings.TrimRight(plain, " ")
	end := ansi.StringWidth(trimmed) - 1
	if end < start {
		return 0, max(0, lineW-1)
	}
	return start, end
}

func isCtrlShiftC(msg tea.KeyPressMsg) bool {
	if msg.Keystroke() == "ctrl+shift+c" || msg.String() == "ctrl+shift+c" {
		return true
	}
	k := msg.Key()
	return (k.Code == 'c' || k.Code == 'C') && k.Mod.Contains(tea.ModCtrl|tea.ModShift)
}
