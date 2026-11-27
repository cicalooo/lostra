package tui

import (
	"bytes"
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2/quick"
	"github.com/charmbracelet/x/ansi"
)

type checklistEntry struct {
	indent int
	status rune // ' ', 'x', '/', '-'
	body   string
	sub    bool // true for indented sub-bullet under a checklist item
}

// RenderMarkdown renders markdown prose, headings, OMP-inspired plan checklists,
// ordered/unordered lists, blockquotes, inline emphasis/code, and fenced code
// blocks (including unclosed streaming blocks) syntax-highlighted with chroma
// and wrapped cleanly to width.
func RenderMarkdown(src string, width int, theme Theme) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	if width < 16 {
		width = 16
	}

	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []string

	inFence := false
	fenceLang := ""
	var fenceLines []string

	flushFence := func() {
		out = append(out, renderCodeBlock(strings.Join(fenceLines, "\n"), fenceLang, width, theme))
		fenceLines = nil
		fenceLang = ""
		inFence = false
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !inFence {
				inFence = true
				fenceLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				fenceLines = nil
			} else {
				flushFence()
			}
			continue
		}

		if inFence {
			fenceLines = append(fenceLines, line)
			continue
		}

		// Group consecutive checklist items (and indented sub-items) into a cleanly
		// spaced OMP-style checklist block.
		if _, _, _, ok := parseChecklistLine(line); ok {
			entries, endIdx := collectChecklistBlock(lines, i)
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			out = append(out, renderChecklistBlock(entries, width, theme))
			i = endIdx
			continue
		}

		if (strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "### ")) &&
			len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}

		out = append(out, renderMarkdownLine(line, width, theme))
	}

	if inFence {
		// Gracefully highlight unclosed fenced code blocks while streaming.
		flushFence()
	}

	return strings.Join(out, "\n")
}

func collectChecklistBlock(lines []string, start int) ([]checklistEntry, int) {
	var entries []checklistEntry
	endIdx := start
	for i := start; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			break
		}
		if indent, status, body, ok := parseChecklistLine(line); ok {
			entries = append(entries, checklistEntry{
				indent: indent,
				status: status,
				body:   body,
			})
			endIdx = i
			continue
		}
		// Allow indented non-checklist sub-bullets inside an active checklist block.
		if indent, body, ok := parseUnorderedListLine(line); ok && indent > 0 {
			entries = append(entries, checklistEntry{
				indent: indent,
				body:   body,
				sub:    true,
			})
			endIdx = i
			continue
		}
		// Allow single blank lines between checklist items if followed by another checklist item.
		if trimmed == "" && i+1 < len(lines) {
			if _, _, _, nextOK := parseChecklistLine(lines[i+1]); nextOK {
				endIdx = i
				continue
			}
			if nextIndent, _, nextSubOK := parseUnorderedListLine(lines[i+1]); nextSubOK && nextIndent > 0 {
				endIdx = i
				continue
			}
		}
		break
	}
	return entries, endIdx
}

func renderChecklistBlock(entries []checklistEntry, width int, theme Theme) string {
	total := 0
	done := 0
	for _, e := range entries {
		if e.sub {
			continue
		}
		total++
		if e.status == 'x' {
			done++
		}
	}

	boxed := total >= 2
	contentW := width
	if boxed {
		contentW = max(16, width-3)
	}

	var itemLines []string
	seenTopLevel := false
	for _, e := range entries {
		if !e.sub && e.indent == 0 {
			if seenTopLevel {
				// Extra blank line between top-level plan items so each task is clearly separated.
				itemLines = append(itemLines, "")
			}
			seenTopLevel = true
		}

		pad := strings.Repeat("  ", min(e.indent, 4))
		var glyph string
		var textStyle lipgloss.Style
		if e.sub {
			glyph = lipgloss.NewStyle().Foreground(theme.TextDim).Render("↳ ")
			textStyle = lipgloss.NewStyle().Foreground(theme.TextMuted)
		} else {
			switch e.status {
			case 'x':
				glyph = lipgloss.NewStyle().Foreground(theme.StatusOK).Bold(true).Render("☑ ")
				textStyle = lipgloss.NewStyle().Foreground(theme.TextDim)
			case '/':
				glyph = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true).Render("◐ ")
				textStyle = lipgloss.NewStyle().Foreground(theme.TextPrimary).Bold(true)
			case '-':
				glyph = lipgloss.NewStyle().Foreground(theme.TextDim).Render("⊘ ")
				textStyle = lipgloss.NewStyle().Foreground(theme.TextDim)
			default:
				glyph = lipgloss.NewStyle().Foreground(theme.AccentPlan).Bold(true).Render("☐ ")
				textStyle = lipgloss.NewStyle().Foreground(theme.TextPrimary)
			}
		}

		prefixW := ansi.StringWidth(pad) + 2
		bodyW := max(12, contentW-prefixW)
		styledBody := textStyle.Render(renderInlineMarkdown(e.body, theme))
		wrapped := ansi.Wordwrap(styledBody, bodyW, "")
		parts := strings.Split(wrapped, "\n")
		hang := strings.Repeat(" ", prefixW)
		for idx, p := range parts {
			if idx == 0 {
				itemLines = append(itemLines, pad+glyph+p)
			} else {
				itemLines = append(itemLines, hang+p)
			}
		}
	}

	body := strings.Join(itemLines, "\n")
	if !boxed {
		return body
	}

	pct := 0.0
	if total > 0 {
		pct = float64(done) / float64(total) * 100.0
	}
	bar := renderMiniBar(pct, 10, theme.StatusOK, theme.BorderSubtle)
	header := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPlan).Render("Plan Checklist") +
		lipgloss.NewStyle().Foreground(theme.TextMuted).Render(fmt.Sprintf("  %d/%d  ", done, total)) +
		bar
	return theme.RenderBox(theme.AccentPlan, theme.CardBg, width, header+"\n\n"+body)
}

func leadingIndentSpaces(line string) int {
	spaces := 0
	for _, r := range line {
		if r == ' ' {
			spaces++
		} else if r == '\t' {
			spaces += 2
		} else {
			break
		}
	}
	return spaces
}

func parseChecklistLine(line string) (indent int, status rune, body string, ok bool) {
	spaces := leadingIndentSpaces(line)
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 6 {
		return 0, 0, "", false
	}
	if (trimmed[0] != '-' && trimmed[0] != '*') || trimmed[1] != ' ' || trimmed[2] != '[' || trimmed[4] != ']' || trimmed[5] != ' ' {
		return 0, 0, "", false
	}
	var norm rune
	switch trimmed[3] {
	case ' ':
		norm = ' '
	case 'x', 'X':
		norm = 'x'
	case '/', '~', '>':
		norm = '/'
	case '-':
		norm = '-'
	default:
		return 0, 0, "", false
	}
	return spaces / 2, norm, strings.TrimSpace(trimmed[6:]), true
}

func parseUnorderedListLine(line string) (indent int, body string, ok bool) {
	if _, _, _, isChk := parseChecklistLine(line); isChk {
		return 0, "", false
	}
	spaces := leadingIndentSpaces(line)
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
		return spaces / 2, strings.TrimSpace(trimmed[2:]), true
	}
	return 0, "", false
}

func parseOrderedListLine(line string) (indent int, num string, body string, ok bool) {
	spaces := leadingIndentSpaces(line)
	trimmed := strings.TrimSpace(line)
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(trimmed) {
		return 0, "", "", false
	}
	if (trimmed[i] == '.' || trimmed[i] == ')') && trimmed[i+1] == ' ' {
		return spaces / 2, trimmed[:i+1], strings.TrimSpace(trimmed[i+2:]), true
	}
	return 0, "", "", false
}

func renderMarkdownLine(line string, width int, theme Theme) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	if trimmed == "---" || trimmed == "***" || trimmed == "___" {
		return lipgloss.NewStyle().Foreground(theme.BorderSubtle).Render(strings.Repeat("─", min(width, 48)))
	}

	// Headings.
	if strings.HasPrefix(trimmed, "### ") {
		text := renderInlineMarkdown(strings.TrimPrefix(trimmed, "### "), theme)
		return lipgloss.NewStyle().Bold(true).Foreground(theme.AccentExplore).Render(ansi.Wordwrap(text, width, ""))
	}
	if strings.HasPrefix(trimmed, "## ") {
		text := renderInlineMarkdown(strings.TrimPrefix(trimmed, "## "), theme)
		return lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render(ansi.Wordwrap(text, width, ""))
	}
	if strings.HasPrefix(trimmed, "# ") {
		text := renderInlineMarkdown(strings.TrimPrefix(trimmed, "# "), theme)
		return lipgloss.NewStyle().Bold(true).Underline(true).Foreground(theme.AccentPrimary).Render(ansi.Wordwrap(text, width, ""))
	}

	// Blockquotes.
	if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
		body := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
		wrapped := ansi.Wordwrap(renderInlineMarkdown(body, theme), max(8, width-3), "")
		bar := lipgloss.NewStyle().Foreground(theme.BorderActive).Render("│ ")
		parts := strings.Split(wrapped, "\n")
		for i, p := range parts {
			parts[i] = bar + lipgloss.NewStyle().Foreground(theme.TextMuted).Italic(true).Render(p)
		}
		return strings.Join(parts, "\n")
	}

	// Ordered list items with hanging indent.
	if indent, num, body, ok := parseOrderedListLine(line); ok {
		pad := strings.Repeat("  ", min(indent, 4))
		marker := lipgloss.NewStyle().Foreground(theme.AccentPrimary).Bold(true).Render(num + " ")
		prefixW := ansi.StringWidth(pad) + len(num) + 1
		wrapped := ansi.Wordwrap(renderInlineMarkdown(body, theme), max(8, width-prefixW), "")
		hang := strings.Repeat(" ", prefixW)
		parts := strings.Split(wrapped, "\n")
		for i, p := range parts {
			if i == 0 {
				parts[i] = pad + marker + p
			} else {
				parts[i] = hang + p
			}
		}
		return strings.Join(parts, "\n")
	}

	// Unordered list items with nested indentation and hanging indent.
	if indent, body, ok := parseUnorderedListLine(line); ok {
		pad := strings.Repeat("  ", min(indent, 4))
		glyph := "• "
		if indent == 1 {
			glyph = "◦ "
		} else if indent >= 2 {
			glyph = "▪ "
		}
		bullet := lipgloss.NewStyle().Foreground(theme.AccentPrimary).Render(glyph)
		prefixW := ansi.StringWidth(pad) + 2
		wrapped := ansi.Wordwrap(renderInlineMarkdown(body, theme), max(8, width-prefixW), "")
		hang := strings.Repeat(" ", prefixW)
		parts := strings.Split(wrapped, "\n")
		for i, p := range parts {
			if i == 0 {
				parts[i] = pad + bullet + p
			} else {
				parts[i] = hang + p
			}
		}
		return strings.Join(parts, "\n")
	}

	// Standard prose line.
	styled := renderInlineMarkdown(line, theme)
	return ansi.Wordwrap(styled, width, "")
}

func renderInlineMarkdown(s string, theme Theme) string {
	var b strings.Builder
	codeStyle := lipgloss.NewStyle().Foreground(theme.AccentExplore).Background(theme.SurfaceBg)
	boldStyle := lipgloss.NewStyle().Bold(true).Foreground(theme.TextPrimary)
	italicStyle := lipgloss.NewStyle().Italic(true).Foreground(theme.TextMuted)

	i := 0
	for i < len(s) {
		switch {
		case s[i] == '`':
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				b.WriteString(codeStyle.Render(" " + s[i+1:i+1+end] + " "))
				i += end + 2
				continue
			}
		case strings.HasPrefix(s[i:], "**"):
			if end := strings.Index(s[i+2:], "**"); end >= 0 {
				b.WriteString(boldStyle.Render(s[i+2 : i+2+end]))
				i += end + 4
				continue
			}
		case s[i] == '*' && (i+1 < len(s) && s[i+1] != ' '):
			if end := strings.IndexByte(s[i+1:], '*'); end > 0 {
				b.WriteString(italicStyle.Render(s[i+1 : i+1+end]))
				i += end + 2
				continue
			}
		}

		// Consume up to next special marker for efficiency.
		next := len(s)
		for _, ch := range []byte{'`', '*'} {
			if idx := strings.IndexByte(s[i+1:], ch); idx >= 0 && i+1+idx < next {
				next = i + 1 + idx
			}
		}
		b.WriteString(s[i:next])
		i = next
	}
	return b.String()
}

func renderCodeBlock(code, lang string, width int, theme Theme) string {
	codeWidth := max(16, width-4)
	highlighted := code
	if strings.TrimSpace(code) != "" {
		var buf bytes.Buffer
		lexer := lang
		if lexer == "" {
			lexer = "plaintext"
		}
		if err := quick.Highlight(&buf, code, lexer, "terminal16m", "tokyonight-night"); err == nil && buf.Len() > 0 {
			highlighted = strings.TrimSuffix(buf.String(), "\n")
		} else {
			highlighted = lipgloss.NewStyle().Foreground(theme.TextPrimary).Render(code)
		}
	}

	label := lang
	if label == "" {
		label = "code"
	}
	header := lipgloss.NewStyle().Foreground(theme.TextDim).Italic(true).Render(label)
	body := ansi.Hardwrap(highlighted, codeWidth, true)

	boxWidth := max(16, width)
	if body == "" {
		return theme.RenderBox(theme.BorderActive, theme.SurfaceBg, boxWidth, header)
	}
	return theme.RenderBox(theme.BorderActive, theme.SurfaceBg, boxWidth, header+"\n"+body)
}
