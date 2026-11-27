// Package tui implements the reactive Bubble Tea v2 terminal client and
// semantic card layout with high-contrast themes for lostra.
package tui

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/config"
)

// Theme defines a high-contrast 24-bit truecolor semantic token palette.
// Foreground and accent colors avoid washed-out/pastel tones, while card
// backgrounds may use darker-shade tinted surfaces for visual separation.
type Theme struct {
	Name          string
	CanvasBg      color.Color
	SurfaceBg     color.Color
	CardBg        color.Color
	CardActiveBg  color.Color
	InputBg       color.Color
	BorderSubtle  color.Color
	BorderActive  color.Color
	AccentPrimary color.Color
	AccentPlan    color.Color
	AccentBuild   color.Color
	AccentYeet    color.Color
	AccentExplore color.Color
	TextPrimary   color.Color
	TextMuted     color.Color
	TextDim       color.Color
	DiffAddBg     color.Color
	DiffAddFg     color.Color
	DiffDelBg     color.Color
	DiffDelFg     color.Color
	StatusOK      color.Color
	StatusWarn    color.Color
	StatusErr     color.Color
}

var themeOrder = []string{
	"high-contrast",
	"cyber-neon",
	"amber-crt",
	"crimson-forge",
	"cobalt-matrix",
}

// AvailableThemes returns all built-in high-contrast theme names in cycle order.
func AvailableThemes() []string {
	out := make([]string, len(themeOrder))
	copy(out, themeOrder)
	return out
}

// ThemeByName returns the named high-contrast theme, defaulting to high-contrast.
func ThemeByName(name string) Theme {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cyber-neon", "cyber", "neon":
		return CyberNeonTheme()
	case "amber-crt", "amber", "crt":
		return AmberCRTTheme()
	case "crimson-forge", "crimson", "forge":
		return CrimsonForgeTheme()
	case "cobalt-matrix", "cobalt", "matrix":
		return CobaltMatrixTheme()
	case "", "high-contrast", "opencode-dark", "default":
		return HighContrastTheme()
	default:
		return HighContrastTheme()
	}
}

// NextTheme returns the next theme in the cycle after current.
func NextTheme(current string) Theme {
	cur := strings.ToLower(strings.TrimSpace(current))
	for i, name := range themeOrder {
		if name == cur {
			return ThemeByName(themeOrder[(i+1)%len(themeOrder)])
		}
	}
	return ThemeByName(themeOrder[1])
}

// DefaultDarkTheme returns the default high-contrast theme.
func DefaultDarkTheme() Theme {
	return HighContrastTheme()
}

// HighContrastTheme is a crisp OLED-dark high-contrast palette with vivid
// non-pastel accents and subtle dark-tinted card backgrounds.
func HighContrastTheme() Theme {
	return Theme{
		Name:          "high-contrast",
		CanvasBg:      lipgloss.Color("#07090D"),
		SurfaceBg:     lipgloss.Color("#0E131D"),
		CardBg:        lipgloss.Color("#141B29"),
		CardActiveBg:  lipgloss.Color("#1C273D"),
		InputBg:       lipgloss.Color("#0D121C"),
		BorderSubtle:  lipgloss.Color("#2D3B55"),
		BorderActive:  lipgloss.Color("#00D4FF"),
		AccentPrimary: lipgloss.Color("#38BDF8"),
		AccentPlan:    lipgloss.Color("#FFB000"),
		AccentBuild:   lipgloss.Color("#00E676"),
		AccentYeet:    lipgloss.Color("#FF2E63"),
		AccentExplore: lipgloss.Color("#00F0FF"),
		TextPrimary:   lipgloss.Color("#FFFFFF"),
		TextMuted:     lipgloss.Color("#D6E0F0"),
		TextDim:       lipgloss.Color("#94A3B8"),
		DiffAddBg:     lipgloss.Color("#0B2E1B"),
		DiffAddFg:     lipgloss.Color("#00FF7F"),
		DiffDelBg:     lipgloss.Color("#360D17"),
		DiffDelFg:     lipgloss.Color("#FF3B6B"),
		StatusOK:      lipgloss.Color("#00E676"),
		StatusWarn:    lipgloss.Color("#FFB000"),
		StatusErr:     lipgloss.Color("#FF2E63"),
	}
}

// CyberNeonTheme pairs deep midnight-indigo dark-shade card surfaces with sharp
// electric cyan, magenta, and lime highlights.
func CyberNeonTheme() Theme {
	return Theme{
		Name:          "cyber-neon",
		CanvasBg:      lipgloss.Color("#06060C"),
		SurfaceBg:     lipgloss.Color("#100E1E"),
		CardBg:        lipgloss.Color("#17142B"),
		CardActiveBg:  lipgloss.Color("#231D42"),
		InputBg:       lipgloss.Color("#0E0C1A"),
		BorderSubtle:  lipgloss.Color("#3B2F63"),
		BorderActive:  lipgloss.Color("#00F5D4"),
		AccentPrimary: lipgloss.Color("#00F5D4"),
		AccentPlan:    lipgloss.Color("#FFE600"),
		AccentBuild:   lipgloss.Color("#00FF85"),
		AccentYeet:    lipgloss.Color("#FF1E8A"),
		AccentExplore: lipgloss.Color("#3A86FF"),
		TextPrimary:   lipgloss.Color("#F8FAFC"),
		TextMuted:     lipgloss.Color("#D4D8F0"),
		TextDim:       lipgloss.Color("#8B92B8"),
		DiffAddBg:     lipgloss.Color("#082D20"),
		DiffAddFg:     lipgloss.Color("#00FF85"),
		DiffDelBg:     lipgloss.Color("#380B22"),
		DiffDelFg:     lipgloss.Color("#FF1E8A"),
		StatusOK:      lipgloss.Color("#00FF85"),
		StatusWarn:    lipgloss.Color("#FFE600"),
		StatusErr:     lipgloss.Color("#FF1E8A"),
	}
}

// AmberCRTTheme is a high-contrast phosphor amber/gold workstation theme with
// dark bronze-charcoal card backgrounds.
func AmberCRTTheme() Theme {
	return Theme{
		Name:          "amber-crt",
		CanvasBg:      lipgloss.Color("#090704"),
		SurfaceBg:     lipgloss.Color("#141008"),
		CardBg:        lipgloss.Color("#1D170B"),
		CardActiveBg:  lipgloss.Color("#2A210F"),
		InputBg:       lipgloss.Color("#120E07"),
		BorderSubtle:  lipgloss.Color("#523F17"),
		BorderActive:  lipgloss.Color("#FFB000"),
		AccentPrimary: lipgloss.Color("#FFB000"),
		AccentPlan:    lipgloss.Color("#FFD500"),
		AccentBuild:   lipgloss.Color("#76FF03"),
		AccentYeet:    lipgloss.Color("#FF3D00"),
		AccentExplore: lipgloss.Color("#00E5FF"),
		TextPrimary:   lipgloss.Color("#FFF8E7"),
		TextMuted:     lipgloss.Color("#F0D9A8"),
		TextDim:       lipgloss.Color("#B89B5E"),
		DiffAddBg:     lipgloss.Color("#122B09"),
		DiffAddFg:     lipgloss.Color("#76FF03"),
		DiffDelBg:     lipgloss.Color("#381107"),
		DiffDelFg:     lipgloss.Color("#FF3D00"),
		StatusOK:      lipgloss.Color("#76FF03"),
		StatusWarn:    lipgloss.Color("#FFD500"),
		StatusErr:     lipgloss.Color("#FF3D00"),
	}
}

// CrimsonForgeTheme features dark obsidian-burgundy card surfaces and fierce
// crimson, gold, and bright cyan contrast.
func CrimsonForgeTheme() Theme {
	return Theme{
		Name:          "crimson-forge",
		CanvasBg:      lipgloss.Color("#080507"),
		SurfaceBg:     lipgloss.Color("#140B10"),
		CardBg:        lipgloss.Color("#1E1118"),
		CardActiveBg:  lipgloss.Color("#2C1722"),
		InputBg:       lipgloss.Color("#120A0E"),
		BorderSubtle:  lipgloss.Color("#57243A"),
		BorderActive:  lipgloss.Color("#FF2A55"),
		AccentPrimary: lipgloss.Color("#FF2A55"),
		AccentPlan:    lipgloss.Color("#FFC400"),
		AccentBuild:   lipgloss.Color("#00E676"),
		AccentYeet:    lipgloss.Color("#FF003C"),
		AccentExplore: lipgloss.Color("#00E5FF"),
		TextPrimary:   lipgloss.Color("#FFFFFF"),
		TextMuted:     lipgloss.Color("#F0D4DE"),
		TextDim:       lipgloss.Color("#B38496"),
		DiffAddBg:     lipgloss.Color("#0A2D1C"),
		DiffAddFg:     lipgloss.Color("#00E676"),
		DiffDelBg:     lipgloss.Color("#3B0A16"),
		DiffDelFg:     lipgloss.Color("#FF2A55"),
		StatusOK:      lipgloss.Color("#00E676"),
		StatusWarn:    lipgloss.Color("#FFC400"),
		StatusErr:     lipgloss.Color("#FF003C"),
	}
}

// CobaltMatrixTheme uses deep navy-slate dark-shade cards with high-contrast
// electric cobalt, emerald, and orange accents.
func CobaltMatrixTheme() Theme {
	return Theme{
		Name:          "cobalt-matrix",
		CanvasBg:      lipgloss.Color("#040812"),
		SurfaceBg:     lipgloss.Color("#0B1326"),
		CardBg:        lipgloss.Color("#101D38"),
		CardActiveBg:  lipgloss.Color("#172A50"),
		InputBg:       lipgloss.Color("#091122"),
		BorderSubtle:  lipgloss.Color("#274073"),
		BorderActive:  lipgloss.Color("#2979FF"),
		AccentPrimary: lipgloss.Color("#2979FF"),
		AccentPlan:    lipgloss.Color("#FF9100"),
		AccentBuild:   lipgloss.Color("#00E676"),
		AccentYeet:    lipgloss.Color("#FF1744"),
		AccentExplore: lipgloss.Color("#00E5FF"),
		TextPrimary:   lipgloss.Color("#FFFFFF"),
		TextMuted:     lipgloss.Color("#D2E2FF"),
		TextDim:       lipgloss.Color("#88A4D6"),
		DiffAddBg:     lipgloss.Color("#092E1C"),
		DiffAddFg:     lipgloss.Color("#00E676"),
		DiffDelBg:     lipgloss.Color("#360A15"),
		DiffDelFg:     lipgloss.Color("#FF1744"),
		StatusOK:      lipgloss.Color("#00E676"),
		StatusWarn:    lipgloss.Color("#FF9100"),
		StatusErr:     lipgloss.Color("#FF1744"),
	}
}

var leftAccentBorder = lipgloss.Border{
	Left: "┃",
}

func bgSequence(bg color.Color) string {
	if bg == nil {
		return ""
	}
	r, g, b, _ := bg.RGBA()
	return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", uint8(r>>8), uint8(g>>8), uint8(b>>8))
}

// withBg preserves a constant 24-bit background color across every line and
// across any inner SGR reset sequences emitted by nested styles.
func withBg(content string, bg color.Color) string {
	seq := bgSequence(bg)
	if seq == "" {
		return content
	}
	replaced := strings.ReplaceAll(content, "\x1b[0m", "\x1b[0m"+seq)
	replaced = strings.ReplaceAll(replaced, "\x1b[m", "\x1b[m"+seq)
	replaced = strings.ReplaceAll(replaced, "\x1b[49m", seq)
	lines := strings.Split(replaced, "\n")
	for i, line := range lines {
		lines[i] = seq + line
	}
	return strings.Join(lines, "\n")
}

// CardStyle constructs a borderless card with a semantic left accent bar (`┃`)
// and dark-tinted card background.
func (t Theme) CardStyle(accent color.Color, width int) lipgloss.Style {
	st := lipgloss.NewStyle().
		Background(t.CardBg).
		Foreground(t.TextPrimary).
		Border(leftAccentBorder, false, false, false, true).
		BorderForeground(accent).
		BorderBackground(t.CardBg).
		Padding(0, 1)
	if width > 0 {
		st = st.Width(width)
	}
	return st
}

// RenderCard renders content inside a full-width card while preserving CardBg
// across inner styled spans.
func (t Theme) RenderCard(accent color.Color, width int, content string) string {
	return t.CardStyle(accent, width).Render(withBg(content, t.CardBg))
}

// RenderBox renders content inside a left-accented bordered box with explicit
// background preservation across inner resets.
func (t Theme) RenderBox(accent, bg color.Color, width int, content string) string {
	st := lipgloss.NewStyle().
		Background(bg).
		Foreground(t.TextPrimary).
		Border(leftAccentBorder, false, false, false, true).
		BorderForeground(accent).
		BorderBackground(bg).
		Padding(0, 1)
	if width > 0 {
		st = st.Width(width)
	}
	return st.Render(withBg(content, bg))
}

// RenderStatusStrip renders the bottom telemetry strip at full width with
// continuous SurfaceBg across inner styled spans.
func (t Theme) RenderStatusStrip(width int, content string) string {
	return t.StatusStripStyle(width).Render(withBg(content, t.SurfaceBg))
}

// ModeDisplayName returns the TAB-controlled mode label. The default mode
// (RoleBuild) intentionally has no name ("").
func ModeDisplayName(role config.RoleName) string {
	switch role {
	case config.RolePlan:
		return "PLAN"
	case config.RoleYeet:
		return "YEET"
	case config.RoleExplore:
		return "EXPLORE"
	default:
		return ""
	}
}

// RoleColor returns the semantic accent color for an agent role/mode.
func (t Theme) RoleColor(role config.RoleName) color.Color {
	switch role {
	case config.RolePlan:
		return t.AccentPlan
	case config.RoleYeet:
		if t.AccentYeet != nil {
			return t.AccentYeet
		}
		return t.StatusErr
	case config.RoleExplore:
		return t.AccentExplore
	default:
		return t.AccentBuild
	}
}

// RoleBadgeStyle styles the compact footer mode badge.
func (t Theme) RoleBadgeStyle(role config.RoleName) lipgloss.Style {
	accent := t.RoleColor(role)
	return lipgloss.NewStyle().
		Bold(true).
		Foreground(t.CanvasBg).
		Background(accent).
		Padding(0, 1)
}

// StatusStripStyle styles the high-density bottom telemetry strip.
func (t Theme) StatusStripStyle(width int) lipgloss.Style {
	st := lipgloss.NewStyle().
		Background(t.SurfaceBg).
		Foreground(t.TextMuted).
		Padding(0, 1)
	if width > 0 {
		st = st.Width(width)
	}
	return st
}

// PillStyle styles an interactive context pill chip.
func (t Theme) PillStyle(pinned bool) lipgloss.Style {
	bg := t.SurfaceBg
	fg := t.TextMuted
	if pinned {
		bg = t.CardActiveBg
		fg = t.AccentPrimary
	}
	return lipgloss.NewStyle().
		Background(bg).
		Foreground(fg).
		Padding(0, 1)
}
