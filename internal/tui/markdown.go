package tui

import (
	"regexp"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/charmbracelet/x/ansi"
)

// Markdown renders a pragmatic subset of Markdown for the terminal: headings,
// emphasis, inline code, fenced code (chroma highlighted), lists, quotes,
// rules and links. Unclosed fences (while streaming) render as code.
type Markdown struct {
	t Theme
}

var (
	reBold   = regexp.MustCompile(`\*\*([^*\n]+)\*\*|__([^_\n]+)__`)
	reItalic = regexp.MustCompile(`(^|[\s(])\*([^*\s][^*\n]*?)\*|(^|[\s(])_([^_\s][^_\n]*?)_`)
	reCode   = regexp.MustCompile("`([^`\n]+)`")
	reLink   = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
	reList   = regexp.MustCompile(`^(\s*)([-*+]|\d+[.)])\s+(.*)$`)
	reHead   = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
)

// Render renders md wrapped to width.
func (m Markdown) Render(md string, width int) string {
	if width < 20 {
		width = 20
	}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			fence := trim[:3]
			lang := strings.TrimSpace(trim[3:])
			var code []string
			j := i + 1
			for ; j < len(lines); j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), fence) {
					break
				}
				code = append(code, lines[j])
			}
			out = append(out, m.code(strings.Join(code, "\n"), lang, width))
			i = j
			continue
		}
		switch {
		case trim == "":
			out = append(out, "")
		case reHead.MatchString(trim):
			g := reHead.FindStringSubmatch(trim)
			out = append(out, m.t.Heading.Render(ansi.Wrap(m.inline(g[2]), width, "")))
		case trim == "---" || trim == "***" || trim == "___":
			out = append(out, m.t.Subtle.Render(strings.Repeat("─", min(width, 40))))
		case strings.HasPrefix(trim, ">"):
			body := strings.TrimSpace(strings.TrimPrefix(trim, ">"))
			wrapped := ansi.Wrap(m.inline(body), width-2, "")
			for _, w := range strings.Split(wrapped, "\n") {
				out = append(out, m.t.Subtle.Render("│ ")+m.t.Quote.Render(w))
			}
		case reList.MatchString(line):
			g := reList.FindStringSubmatch(line)
			indent := len(strings.ReplaceAll(g[1], "\t", "  "))
			bullet := g[2]
			if bullet == "-" || bullet == "*" || bullet == "+" {
				bullet = "•"
			}
			prefix := strings.Repeat(" ", indent) + bullet + " "
			pw := ansi.StringWidth(prefix)
			wrapped := ansi.Wrap(m.inline(g[3]), width-pw, "")
			for k, w := range strings.Split(wrapped, "\n") {
				if k == 0 {
					out = append(out, m.t.Dim.Render(prefix)+w)
				} else {
					out = append(out, strings.Repeat(" ", pw)+w)
				}
			}
		case strings.HasPrefix(trim, "|") && strings.Count(trim, "|") >= 2:
			// tables: keep as-is but dim the separator row
			if strings.Trim(trim, "|-: ") == "" {
				out = append(out, m.t.Subtle.Render(ansi.Truncate(trim, width, "…")))
			} else {
				out = append(out, ansi.Truncate(m.inline(trim), width, "…"))
			}
		default:
			out = append(out, ansi.Wrap(m.inline(line), width, ""))
		}
	}
	return strings.Join(out, "\n")
}

func (m Markdown) inline(s string) string {
	// protect code spans from other rules
	var codes []string
	s = reCode.ReplaceAllStringFunc(s, func(x string) string {
		codes = append(codes, m.t.Code.Render(strings.Trim(x, "`")))
		return "\x00" + string(rune('a'+len(codes)-1)) + "\x00"
	})
	s = reLink.ReplaceAllStringFunc(s, func(x string) string {
		g := reLink.FindStringSubmatch(x)
		return m.t.Link.Render(g[1]) + m.t.Subtle.Render(" ("+g[2]+")")
	})
	s = reBold.ReplaceAllStringFunc(s, func(x string) string {
		g := reBold.FindStringSubmatch(x)
		return m.t.Bold.Render(g[1] + g[2])
	})
	s = reItalic.ReplaceAllStringFunc(s, func(x string) string {
		g := reItalic.FindStringSubmatch(x)
		lead, body := g[1]+g[3], g[2]+g[4]
		return lead + m.t.Text.Italic(true).Render(body)
	})
	for i, c := range codes {
		s = strings.Replace(s, "\x00"+string(rune('a'+i))+"\x00", c, 1)
	}
	return s
}

func (m Markdown) code(code, lang string, width int) string {
	return m.t.CodeBlock.Render(Highlight(code, lang, "", m.t.Chroma, width-2))
}

// Highlight colours code with chroma; filename helps pick a lexer.
func Highlight(code, lang, filename, style string, width int) string {
	var lexer chroma.Lexer
	if lang != "" {
		lexer = lexers.Get(lang)
	}
	if lexer == nil && filename != "" {
		lexer = lexers.Match(filename)
	}
	if lexer == nil {
		lexer = lexers.Analyse(code)
	}
	var out string
	if lexer != nil {
		lexer = chroma.Coalesce(lexer)
		it, err := lexer.Tokenise(nil, code)
		if err == nil {
			var b strings.Builder
			st := styles.Get(style)
			if st == nil {
				st = styles.Fallback
			}
			if formatters.TTY256.Format(&b, st, it) == nil {
				out = b.String()
			}
		}
	}
	if out == "" {
		out = code
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i, l := range lines {
		if width > 0 && ansi.StringWidth(l) > width {
			lines[i] = ansi.Truncate(l, width, "…")
		}
	}
	return strings.Join(lines, "\n")
}
