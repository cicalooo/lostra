package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/config"
)

var effortOrder = []config.EffortLevel{
	config.EffortOff,
	config.EffortLow,
	config.EffortMedium,
	config.EffortHigh,
	config.EffortXHigh,
}

// ModelSelectorState manages the inline Ctrl+M endpoint/model/effort hot-swapper.
type ModelSelectorState struct {
	Open        bool
	Providers   []string
	ProviderIdx int
	Model       string
	EffortIdx   int
	ActiveField int // 0=provider, 1=model, 2=effort
}

// OpenWith initializes the selector with current active role settings.
func (s *ModelSelectorState) OpenWith(providers []string, currentProvider, currentModel string, currentEffort config.EffortLevel) {
	s.Open = true
	s.Providers = append([]string(nil), providers...)
	if len(s.Providers) == 0 && currentProvider != "" {
		s.Providers = []string{currentProvider}
	}
	s.ProviderIdx = 0
	for i, p := range s.Providers {
		if p == currentProvider {
			s.ProviderIdx = i
			break
		}
	}
	s.Model = currentModel
	s.EffortIdx = 2 // medium default
	for i, e := range effortOrder {
		if e == currentEffort {
			s.EffortIdx = i
			break
		}
	}
	s.ActiveField = 0
}

// SelectedProvider returns the currently highlighted provider name.
func (s ModelSelectorState) SelectedProvider() string {
	if s.ProviderIdx >= 0 && s.ProviderIdx < len(s.Providers) {
		return s.Providers[s.ProviderIdx]
	}
	return ""
}

// SelectedEffort returns the currently highlighted effort level.
func (s ModelSelectorState) SelectedEffort() config.EffortLevel {
	if s.EffortIdx >= 0 && s.EffortIdx < len(effortOrder) {
		return effortOrder[s.EffortIdx]
	}
	return config.EffortMedium
}

// CycleField moves focus between Provider, Model, and Effort rows.
func (s *ModelSelectorState) CycleField(delta int) {
	s.ActiveField = (s.ActiveField + delta + 3) % 3
}

// CycleOption cycles the active Provider or Effort selection left/right.
func (s *ModelSelectorState) CycleOption(delta int) {
	switch s.ActiveField {
	case 0:
		if len(s.Providers) > 0 {
			s.ProviderIdx = (s.ProviderIdx + delta + len(s.Providers)) % len(s.Providers)
		}
	case 2:
		s.EffortIdx = (s.EffortIdx + delta + len(effortOrder)) % len(effortOrder)
	}
}

// Render formats the inline Ctrl+M selector card.
func (s ModelSelectorState) Render(role config.RoleName, width int, theme Theme) string {
	boxWidth := max(30, width)
	title := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).
		Render(fmt.Sprintf("Hot-Swap Model & Effort [%s]  (↑/↓ field  ←/→ cycle  Enter apply  Esc cancel)", strings.ToUpper(string(role))))

	row := func(idx int, label, value string) string {
		prefix := "  "
		st := lipgloss.NewStyle().Foreground(theme.TextMuted)
		if s.ActiveField == idx {
			prefix = "▸ "
			st = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true)
		}
		return st.Render(fmt.Sprintf("%s%-10s %s", prefix, label+":", value))
	}

	lines := []string{
		title,
		row(0, "Provider", s.SelectedProvider()),
		row(1, "Model", s.Model),
		row(2, "Effort", string(s.SelectedEffort())),
	}

	return theme.RenderCard(theme.AccentPrimary, boxWidth, strings.Join(lines, "\n"))
}
