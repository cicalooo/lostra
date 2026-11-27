package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/config"
	"lostra/internal/engine"
)

// ProfileModalState manages the Ctrl+L / /profile YAML preset switcher modal.
type ProfileModalState struct {
	Open        bool
	Profiles    []config.Profile
	SelectedIdx int
	ActiveName  string
}

// OpenWith initializes the modal with discovered YAML profiles.
func (p *ProfileModalState) OpenWith(profiles []config.Profile, activeName string) {
	p.Open = true
	p.Profiles = append([]config.Profile(nil), profiles...)
	p.ActiveName = strings.TrimSpace(activeName)
	p.SelectedIdx = 0
	for i, prof := range p.Profiles {
		if strings.EqualFold(prof.Name, p.ActiveName) {
			p.SelectedIdx = i
			break
		}
	}
}

// Move cycles the selected profile with wrap-around.
func (p *ProfileModalState) Move(delta int) {
	if len(p.Profiles) == 0 {
		return
	}
	p.SelectedIdx = (p.SelectedIdx + delta + len(p.Profiles)) % len(p.Profiles)
}

// Selected returns the currently highlighted Profile.
func (p ProfileModalState) Selected() (config.Profile, bool) {
	if p.SelectedIdx < 0 || p.SelectedIdx >= len(p.Profiles) {
		return config.Profile{}, false
	}
	return p.Profiles[p.SelectedIdx], true
}

// Render formats the 2-pane YAML profile preset switcher & inspector modal.
func (p ProfileModalState) Render(width int, theme Theme) string {
	boxWidth := max(44, width)
	leftW := max(22, boxWidth/2-4)
	rightW := max(20, boxWidth-leftW-5)

	header := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).
		Render("YAML Profiles [Ctrl+L]  (↑/↓ wrap  Enter attach  s/r start/switch  v VRAM  Esc close)")

	var leftLines []string
	if len(p.Profiles) == 0 {
		leftLines = append(leftLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render("  no profiles found (~/.config/lostra/profiles/ or .lostra/profiles/)"))
	} else {
		limit := min(len(p.Profiles), 8)
		start := 0
		if p.SelectedIdx >= limit {
			start = p.SelectedIdx - limit + 1
		}
		if start+limit > len(p.Profiles) {
			start = max(0, len(p.Profiles)-limit)
		}
		for i := start; i < start+limit; i++ {
			prof := p.Profiles[i]
			prefix := "  "
			if strings.EqualFold(prof.Name, p.ActiveName) {
				prefix = "★ "
			}
			st := lipgloss.NewStyle().Foreground(theme.TextMuted)
			if i == p.SelectedIdx {
				prefix = "▸ "
				st = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true)
			}
			badge := engine.DriverDisplayName(prof.Engine.Kind, prof.Engine.EngineBin)
			label := fmt.Sprintf("%s%s [%s]", prefix, prof.Name, badge)
			leftLines = append(leftLines, st.Render(truncateStr(label, max(12, leftW-1))))
		}
	}

	var rightLines []string
	if prof, ok := p.Selected(); ok {
		rightLines = append(rightLines, lipgloss.NewStyle().Bold(true).Foreground(theme.AccentExplore).Render(prof.Name))
		if prof.Description != "" {
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(truncateStr(prof.Description, rightW-2)))
		}
		drvName := engine.DriverDisplayName(prof.Engine.Kind, prof.Engine.EngineBin)
		modeTag := "managed"
		if prof.Engine.Kind == config.ProviderLocalOpenAI {
			modeTag = "attach-only"
		}
		engLabel := fmt.Sprintf("Backend: %s (%s)  Model: %s", drvName, modeTag, prof.Engine.Model)
		rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextPrimary).Render(truncateStr(engLabel, rightW-2)))
		if prof.Limits != nil {
			vramCap := "full GPU"
			if mb := prof.Limits.EffectiveVRAMMaxBudgetMiB(); mb > 0 {
				vramCap = fmt.Sprintf("%.1f GB (%d MiB)", float64(mb)/1024.0, mb)
			}
			ramCap := "full host"
			if sd := prof.Limits.SystemdMemoryMaxArg(); sd != "" {
				ramCap = fmt.Sprintf("%g GiB (%s)", prof.Limits.SystemdMemoryMaxGiB, sd)
			}
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.StatusOK).Render(
				truncateStr(fmt.Sprintf("VRAM: %s  (res %dM)  │  RAM: %s  (res %dM)",
					vramCap, prof.Limits.VRAMReserveMiB, ramCap, prof.Limits.RAMReserveMiB), rightW-2),
			))
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(
				fmt.Sprintf("KV: %d (%s)  Ctx: %d  Spec: %d  Workers: %d",
					prof.Limits.KVResident, prof.Limits.KVType, prof.Limits.MaxContext, prof.Limits.SpecWindow, prof.Limits.PoolWorkers),
			))
		}
		if prof.Generation.DefaultMode != "" || prof.Generation.Effort != "" {
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextMuted).Render(
				fmt.Sprintf("Mode: %s  Effort: %s  MaxTok: %d", prof.Generation.DefaultMode, prof.Generation.Effort, prof.Generation.MaxTokens),
			))
		}
		if prof.Prompts.SystemPrompt != "" || len(prof.Prompts.Rules) > 0 || prof.Prompts.SystemPromptFile != "" {
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.AccentPlan).Render(
				fmt.Sprintf("Prompts (%s): %d rules, prompt=%v",
					prof.Prompts.Mode, len(prof.Prompts.Rules), prof.Prompts.SystemPrompt != "" || prof.Prompts.SystemPromptFile != ""),
			))
		}
		if prof.SourcePath != "" {
			rightLines = append(rightLines, lipgloss.NewStyle().Foreground(theme.TextDim).Render(truncateStr(prof.SourcePath, rightW-2)))
		}
	}

	leftPane := lipgloss.NewStyle().Width(leftW).Render(strings.Join(leftLines, "\n"))
	rightPane := lipgloss.NewStyle().Width(rightW).Border(leftAccentBorder, false, false, false, true).
		BorderForeground(theme.BorderSubtle).PaddingLeft(1).Render(strings.Join(rightLines, "\n"))
	body := lipgloss.JoinHorizontal(lipgloss.Top, leftPane, rightPane)
	return theme.RenderCard(theme.AccentPrimary, boxWidth, header+"\n"+body)
}
