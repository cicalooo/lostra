package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/event"
	"lostra/internal/tools"
)

// ParsedHunk represents a single unified diff hunk parsed for inline review.
type ParsedHunk struct {
	Index  int
	Header string
	Lines  []string
}

// DiffReviewState tracks an interactive inline file/hunk diff review session.
type DiffReviewState struct {
	DiffID      string
	Path        string
	Additions   int
	Deletions   int
	Unified     string
	Hunks       []ParsedHunk
	HunkMode    bool
	CurrentHunk int
	Decisions   map[int]bool
}

// NewDiffReviewState builds a DiffReviewState from a pending FileDiffPayload.
func NewDiffReviewState(p event.FileDiffPayload) *DiffReviewState {
	return &DiffReviewState{
		DiffID:    p.DiffID,
		Path:      p.Path,
		Additions: p.Additions,
		Deletions: p.Deletions,
		Unified:   p.Unified,
		Hunks:     ParseUnifiedHunks(p.Unified),
		Decisions: make(map[int]bool),
	}
}

// ParseUnifiedHunks splits a unified diff string into individual hunk blocks.
func ParseUnifiedHunks(unified string) []ParsedHunk {
	if strings.TrimSpace(unified) == "" {
		return nil
	}
	var hunks []ParsedHunk
	var current *ParsedHunk
	for _, line := range strings.Split(strings.ReplaceAll(unified, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			if current != nil {
				hunks = append(hunks, *current)
			}
			current = &ParsedHunk{
				Index:  len(hunks),
				Header: line,
			}
			continue
		}
		if current != nil {
			current.Lines = append(current.Lines, line)
		}
	}
	if current != nil {
		hunks = append(hunks, *current)
	}
	return hunks
}

// DecideCurrentHunk records accept/reject for the active hunk and advances to
// the next undecided hunk. Returns (result, true) once all hunks are decided.
func (d *DiffReviewState) DecideCurrentHunk(accept bool) (tools.DiffReviewResult, bool) {
	if len(d.Hunks) == 0 {
		dec := "rejected"
		if accept {
			dec = "accepted"
		}
		return tools.DiffReviewResult{Decision: dec}, true
	}
	d.Decisions[d.CurrentHunk] = accept
	if len(d.Decisions) >= len(d.Hunks) {
		return d.Finalize(), true
	}
	for i := 1; i <= len(d.Hunks); i++ {
		next := (d.CurrentHunk + i) % len(d.Hunks)
		if _, done := d.Decisions[next]; !done {
			d.CurrentHunk = next
			break
		}
	}
	return tools.DiffReviewResult{}, false
}

// Finalize computes the aggregate file/partial diff decision across hunks.
func (d *DiffReviewState) Finalize() tools.DiffReviewResult {
	var accepted, rejected []int
	for _, h := range d.Hunks {
		if d.Decisions[h.Index] {
			accepted = append(accepted, h.Index)
		} else {
			rejected = append(rejected, h.Index)
		}
	}
	decision := "partial"
	if len(accepted) == len(d.Hunks) {
		decision = "accepted"
	} else if len(accepted) == 0 {
		decision = "rejected"
	}
	return tools.DiffReviewResult{
		Decision:      decision,
		AcceptedHunks: accepted,
		RejectedHunks: rejected,
	}
}

// Render formats the inline diff review card with semantic +/- tinting.
func (d *DiffReviewState) Render(width int, theme Theme) string {
	boxWidth := max(30, width)
	title := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPlan).
		Render(fmt.Sprintf("Diff Review: %s (+%d -%d)", d.Path, d.Additions, d.Deletions))

	var controls string
	if !d.HunkMode || len(d.Hunks) == 0 {
		controls = lipgloss.NewStyle().Foreground(theme.TextMuted).
			Render("  [y] accept file  [n] reject  [h] step hunks")
	} else {
		controls = lipgloss.NewStyle().Foreground(theme.AccentExplore).
			Render(fmt.Sprintf("  Hunk %d/%d  [y] accept  [n] reject  [←/→] nav  [esc] file view",
				d.CurrentHunk+1, len(d.Hunks)))
	}

	var diffLines []string
	if d.HunkMode && d.CurrentHunk >= 0 && d.CurrentHunk < len(d.Hunks) {
		h := d.Hunks[d.CurrentHunk]
		diffLines = append(diffLines, lipgloss.NewStyle().Foreground(theme.AccentPrimary).Render(h.Header))
		diffLines = append(diffLines, styleDiffLines(h.Lines, boxWidth-4, theme)...)
	} else {
		for _, h := range d.Hunks {
			diffLines = append(diffLines, lipgloss.NewStyle().Foreground(theme.AccentPrimary).Render(h.Header))
			diffLines = append(diffLines, styleDiffLines(h.Lines, boxWidth-4, theme)...)
		}
	}

	if len(diffLines) > 12 {
		diffLines = append(diffLines[:11], lipgloss.NewStyle().Foreground(theme.TextDim).Render("  ... (use [h] to step through hunks)"))
	}

	body := strings.Join(append([]string{title + controls}, diffLines...), "\n")
	return theme.RenderCard(theme.AccentPlan, boxWidth, body)
}

func styleDiffLines(lines []string, maxWidth int, theme Theme) []string {
	out := make([]string, 0, len(lines))
	addStyle := lipgloss.NewStyle().Foreground(theme.DiffAddFg).Background(theme.DiffAddBg).Width(max(12, maxWidth))
	delStyle := lipgloss.NewStyle().Foreground(theme.DiffDelFg).Background(theme.DiffDelBg).Width(max(12, maxWidth))
	ctxStyle := lipgloss.NewStyle().Foreground(theme.TextMuted)
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "+"):
			out = append(out, addStyle.Render(ln))
		case strings.HasPrefix(ln, "-"):
			out = append(out, delStyle.Render(ln))
		default:
			out = append(out, ctxStyle.Render(ln))
		}
	}
	return out
}
