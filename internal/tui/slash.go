package tui

import (
	"fmt"
	"regexp"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/state"
)

// SlashCommand describes an interactive /command entry in the palette.
type SlashCommand struct {
	Name string
	Hint string
}

var builtinSlashCommands = []SlashCommand{
	{Name: "/vram", Hint: "Open VRAM & RAM headroom handshake limits (Ctrl+V)"},
	{Name: "/limits", Hint: "Configure user-inducted engine limits"},
	{Name: "/profile", Hint: "Switch or save YAML engine/model/VRAM/prompt presets (Ctrl+L)"},
	{Name: "/engine", Hint: "Control UnbiasedStrata: /engine [status|start|stop|restart]"},
	{Name: "/model", Hint: "Hot-swap local model profile & effort (Ctrl+M)"},
	{Name: "/role", Hint: "Cycle modes: default -> PLAN -> YEET (Tab)"},
	{Name: "/skills", Hint: "List or activate @skills persistently for this session"},
	{Name: "/theme", Hint: "Switch high-contrast themes (/theme [name])"},
	{Name: "/paste", Hint: "Paste clipboard image/text into prompt (Alt+V)"},
	{Name: "/firecrawl", Hint: "Check or configure NAS Firecrawl Local (/firecrawl set <url> [token])"},
	{Name: "/new", Hint: "Clear context and start a new session in current directory"},
	{Name: "/rename", Hint: "Rename current session (/rename <title>)"},
	{Name: "/compact", Hint: "Compact older turns into <session_handoff>"},
	{Name: "/undo", Hint: "Revert latest shadow checkpoint batch"},
	{Name: "/fork", Hint: "Branch session at sequence number"},
	{Name: "/explore", Hint: "Queue a read-only background Explore sub-agent"},
	{Name: "/sessions", Hint: "Fuzzy search past sessions (Ctrl+R)"},
	{Name: "/copy", Hint: "Copy highlighted selection or last code block (Ctrl+Shift+C / Ctrl+Y)"},
	{Name: "/mouse", Hint: "Toggle TUI mouse capture vs native terminal select (F2)"},
	{Name: "/clear", Hint: "Clear transcript display"},
	{Name: "/stop", Hint: "Stop the running agent, queued prompts & sub-agents (Esc)"},
	{Name: "/help", Hint: "Show keybinding & command cheat-sheet"},
}

var fencedBlockRe = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\\n(.*?)\\n```")

// MatchSlashCommands returns matching slash commands for a raw input starting with '/'.
func MatchSlashCommands(input string) []SlashCommand {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, " ") {
		return nil
	}
	q := strings.ToLower(trimmed)
	var out []SlashCommand
	for _, cmd := range builtinSlashCommands {
		if strings.HasPrefix(cmd.Name, q) || strings.Contains(cmd.Name, strings.TrimPrefix(q, "/")) {
			out = append(out, cmd)
		}
	}
	return out
}

// RenderSlashPalette renders the docked /command completion card above input.
func RenderSlashPalette(matches []SlashCommand, selectedIdx, width int, theme Theme) string {
	if len(matches) == 0 {
		return ""
	}
	boxWidth := max(30, width)
	limit := min(len(matches), 6)
	if selectedIdx < 0 {
		selectedIdx = 0
	}
	if selectedIdx >= len(matches) {
		selectedIdx = len(matches) - 1
	}
	start := 0
	if selectedIdx >= limit {
		start = selectedIdx - limit + 1
	}
	if start+limit > len(matches) {
		start = max(0, len(matches)-limit)
	}

	lines := make([]string, 0, limit+1)
	lines = append(lines, lipgloss.NewStyle().Foreground(theme.AccentPrimary).Bold(true).
		Render(fmt.Sprintf("Commands [%d/%d] (↑/↓ wrap, Tab/Enter complete, Esc dismiss)", selectedIdx+1, len(matches))))
	for i := start; i < start+limit; i++ {
		c := matches[i]
		prefix := "  "
		st := lipgloss.NewStyle().Foreground(theme.TextMuted)
		if i == selectedIdx {
			prefix = "▸ "
			st = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true)
		}
		lines = append(lines, st.Render(fmt.Sprintf("%s%-11s %s", prefix, c.Name, c.Hint)))
	}
	return theme.RenderBox(theme.AccentPrimary, theme.SurfaceBg, boxWidth, strings.Join(lines, "\n"))
}

// ExtractLastCopyableText returns the most recent fenced code block from
// assistant messages, or the full last assistant message if no code block exists.
func ExtractLastCopyableText(st *state.SessionState) string {
	if st == nil {
		return ""
	}
	for i := len(st.Items) - 1; i >= 0; i-- {
		it := st.Items[i]
		if it.Kind != state.ItemAssistant || strings.TrimSpace(it.Text) == "" {
			continue
		}
		blocks := fencedBlockRe.FindAllStringSubmatch(it.Text, -1)
		if len(blocks) > 0 {
			last := blocks[len(blocks)-1]
			if len(last) >= 2 {
				return strings.TrimSpace(last[1])
			}
		}
		return strings.TrimSpace(it.Text)
	}
	return ""
}

// RenderHelpOverlay returns a concise keybinding & command cheat-sheet card.
func RenderHelpOverlay(width int, theme Theme) string {
	boxWidth := max(40, width)
	lines := []string{
		lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).Render("lostra Keybindings & Commands  [Esc / F1 to close]"),
		"  Enter / Ctrl+Enter   Send or queue prompt / Steer immediately",
		"  Esc or /stop         Stop active agent, tools, queue & Explore sub-agents",
		"  Tab / Ctrl+M         Cycle default->PLAN->YEET / Hot-swap model & effort",
		"  Alt+V or /paste      Paste clipboard image/text (Ctrl+V if image on clipboard)",
		"  Ctrl+L or /profile   Switch/save YAML engine, VRAM/RAM & prompt profiles",
		"  Ctrl+V or /vram      VRAM & RAM Handshake limits & live headroom",
		"  Ctrl+B / Ctrl+P      Toggle Session Drawer / Focus Context Pill Bar",
		"  Alt+PgUp / Alt+PgDn  Scroll Session Drawer (or mouse wheel over drawer)",
		"  Ctrl+T / Ctrl+O      Toggle Thinking card / Toggle Tool card",
		"  Drag + Ctrl+Shift+C  Highlight text & copy (also Ctrl+Y / /copy; F2 or /mouse for native select)",
		"  Ctrl+R / Ctrl+Y      Sessions fuzzy switcher / Copy selection or last code block",
		"  @skill  /skills      Activate persistent session skill (incl. @skill-creator)",
		"  /theme  /firecrawl   Cycle high-contrast themes / Configure Firecrawl Local",
		"  /engine /compact     Engine control / Surgical <session_handoff>",
		"  /new /rename /fork   New / Rename / Branch session (/undo to rollback)",
	}
	return theme.RenderCard(theme.AccentPrimary, boxWidth, strings.Join(lines, "\n"))
}
