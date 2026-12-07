package tui

import (
	"image/color"

	"charm.land/lipgloss/v2"
)

// Theme is the palette and derived styles.
type Theme struct {
	Name                                         string
	FG, Muted, Faint, Accent, Accent2, Border    color.Color
	OK, Warn, Err, Add, Del, Reason, UserBG, Sel color.Color
	Chroma                                       string

	Text, Dim, Subtle, Bold, Title, Key       lipgloss.Style
	User, Assistant, Reasoning, Notice, Error lipgloss.Style
	ToolName, ToolArg, ToolOK, ToolErr        lipgloss.Style
	DiffAdd, DiffDel, DiffHunk, DiffCtx       lipgloss.Style
	Status, StatusKey, StatusVal, Badge       lipgloss.Style
	Panel, PanelTitle, Selected               lipgloss.Style
	Code, CodeBlock, Quote, Heading, Link     lipgloss.Style
}

// NewTheme returns "dark" or "light".
func NewTheme(name string) Theme {
	t := Theme{Name: name}
	if name == "light" {
		t.FG, t.Muted, t.Faint = lipgloss.Color("#1f2328"), lipgloss.Color("#59636e"), lipgloss.Color("#8c959f")
		t.Accent, t.Accent2, t.Border = lipgloss.Color("#0969da"), lipgloss.Color("#8250df"), lipgloss.Color("#d0d7de")
		t.OK, t.Warn, t.Err = lipgloss.Color("#1a7f37"), lipgloss.Color("#9a6700"), lipgloss.Color("#cf222e")
		t.Add, t.Del, t.Reason = lipgloss.Color("#1a7f37"), lipgloss.Color("#cf222e"), lipgloss.Color("#6e7781")
		t.UserBG, t.Sel = lipgloss.Color("#f0f3f6"), lipgloss.Color("#ddf4ff")
		t.Chroma = "github"
	} else {
		t.Name = "dark"
		t.FG, t.Muted, t.Faint = lipgloss.Color("#d6dbe1"), lipgloss.Color("#8b949e"), lipgloss.Color("#5c636b")
		t.Accent, t.Accent2, t.Border = lipgloss.Color("#7aa2f7"), lipgloss.Color("#bb9af7"), lipgloss.Color("#3b4048")
		t.OK, t.Warn, t.Err = lipgloss.Color("#9ece6a"), lipgloss.Color("#e0af68"), lipgloss.Color("#f7768e")
		t.Add, t.Del, t.Reason = lipgloss.Color("#9ece6a"), lipgloss.Color("#f7768e"), lipgloss.Color("#737aa2")
		t.UserBG, t.Sel = lipgloss.Color("#22262e"), lipgloss.Color("#2d3343")
		t.Chroma = "tokyonight-night"
	}
	s := lipgloss.NewStyle
	t.Text = s().Foreground(t.FG)
	t.Dim = s().Foreground(t.Muted)
	t.Subtle = s().Foreground(t.Faint)
	t.Bold = s().Foreground(t.FG).Bold(true)
	t.Title = s().Foreground(t.Accent).Bold(true)
	t.Key = s().Foreground(t.Accent2).Bold(true)
	t.User = s().Foreground(t.FG).Background(t.UserBG).Padding(0, 1)
	t.Assistant = s().Foreground(t.FG)
	t.Reasoning = s().Foreground(t.Reason).Italic(true)
	t.Notice = s().Foreground(t.Muted)
	t.Error = s().Foreground(t.Err)
	t.ToolName = s().Foreground(t.Accent).Bold(true)
	t.ToolArg = s().Foreground(t.Muted)
	t.ToolOK = s().Foreground(t.OK)
	t.ToolErr = s().Foreground(t.Err)
	t.DiffAdd = s().Foreground(t.Add)
	t.DiffDel = s().Foreground(t.Del)
	t.DiffHunk = s().Foreground(t.Accent2)
	t.DiffCtx = s().Foreground(t.Muted)
	t.Status = s().Foreground(t.Muted)
	t.StatusKey = s().Foreground(t.Faint)
	t.StatusVal = s().Foreground(t.FG)
	t.Badge = s().Foreground(t.UserBG).Background(t.Accent).Bold(true).Padding(0, 1)
	t.Panel = s().Border(lipgloss.RoundedBorder()).BorderForeground(t.Border).Padding(0, 1)
	t.PanelTitle = s().Foreground(t.Accent).Bold(true)
	t.Selected = s().Background(t.Sel).Foreground(t.FG)
	t.Code = s().Foreground(t.Accent2)
	t.CodeBlock = s().PaddingLeft(2)
	t.Quote = s().Foreground(t.Muted).Italic(true)
	t.Heading = s().Foreground(t.Accent).Bold(true)
	t.Link = s().Foreground(t.Accent).Underline(true)
	return t
}
