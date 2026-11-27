// Package contextmgr manages project rule auto-injection (AGENTS.md), pinned
// @file pills, live context-window token budgeting, and surgical /compact
// <session_handoff> summarization.
package contextmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/skills"
)

const (
	maxContextFileBytes = 32 * 1024
	maxHandoffBytes     = 12 * 1024
	handoffPillID       = "handoff_latest"
)

var ruleCandidates = []string{
	"AGENTS.md",
	"CLAUDE.md",
	".lostra/RULES.md",
	".cursorrules",
}

// PillEntry pairs an event.ContextPill with its injected text payload.
type PillEntry struct {
	Pill    event.ContextPill
	Content string
}

// BudgetReport summarizes token allocation across rules, skills, pinned files,
// handoff summaries, and conversation history.
type BudgetReport struct {
	RuleTokens       int     `json:"rule_tokens"`
	SkillTokens      int     `json:"skill_tokens"`
	PinnedFileTokens int     `json:"pinned_file_tokens"`
	HandoffTokens    int     `json:"handoff_tokens"`
	HistoryTokens    int     `json:"history_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	ContextWindow    int     `json:"context_window"`
	Percent          float64 `json:"percent"`
}

// CompactionOutcome describes the result of a surgical /compact pass.
type CompactionOutcome struct {
	CompactionID string
	Summary      string
	DroppedTurns int
	KeptTurns    int
	TokensBefore int
	TokensAfter  int
}

// Manager tracks context pills and performs surgical context compaction.
type Manager struct {
	mu                 sync.RWMutex
	workspaceRoot      string
	rules              map[string]PillEntry
	skills             map[string]PillEntry
	files              map[string]PillEntry
	ruleOrder          []string
	skillOrder         []string
	fileOrder          []string
	profilePill        *PillEntry
	hideWorkspaceRules bool
	handoff            *PillEntry
}

// NewManager creates a Manager rooted at workspaceRoot.
func NewManager(workspaceRoot string) *Manager {
	return &Manager{
		workspaceRoot: workspaceRoot,
		rules:         make(map[string]PillEntry),
		skills:        make(map[string]PillEntry),
		files:         make(map[string]PillEntry),
	}
}

// DiscoverRules scans workspaceRoot for standard project rule files (AGENTS.md,
// CLAUDE.md, .lostra/RULES.md, .cursorrules) and registers them as pinned rule pills.
func (m *Manager) DiscoverRules() []event.ContextPill {
	if strings.TrimSpace(m.workspaceRoot) == "" {
		return nil
	}
	absRoot, err := filepath.Abs(m.workspaceRoot)
	if err != nil {
		return nil
	}

	var discovered []event.ContextPill
	for _, rel := range ruleCandidates {
		full := filepath.Join(absRoot, filepath.FromSlash(rel))
		content, ok := readBoundedText(full, maxContextFileBytes)
		if !ok {
			continue
		}
		id := "rule:" + rel
		pill := event.ContextPill{
			ID:     id,
			Kind:   "rule",
			Label:  rel,
			Path:   rel,
			Tokens: estimateTokens(content),
			Pinned: true,
		}
		m.mu.Lock()
		if _, exists := m.rules[id]; !exists {
			m.ruleOrder = append(m.ruleOrder, id)
		}
		m.rules[id] = PillEntry{Pill: pill, Content: content}
		m.mu.Unlock()
		discovered = append(discovered, pill)
	}
	return discovered
}

// PinFile pins a workspace-relative file into the context pill bar.
func (m *Manager) PinFile(relPath string) (event.ContextPill, error) {
	if strings.TrimSpace(m.workspaceRoot) == "" {
		return event.ContextPill{}, errors.New("contextmgr: workspaceRoot is required")
	}
	absRoot, err := filepath.Abs(m.workspaceRoot)
	if err != nil {
		return event.ContextPill{}, err
	}
	clean := filepath.ToSlash(filepath.Clean(relPath))
	if clean == "." || clean == "" || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
		return event.ContextPill{}, fmt.Errorf("contextmgr: path %q escapes workspace", relPath)
	}
	full := filepath.Join(absRoot, filepath.FromSlash(clean))
	if !strings.HasPrefix(full, absRoot+string(filepath.Separator)) {
		return event.ContextPill{}, fmt.Errorf("contextmgr: path %q escapes workspace", relPath)
	}

	content, ok := readBoundedText(full, maxContextFileBytes)
	if !ok {
		return event.ContextPill{}, fmt.Errorf("contextmgr: cannot read %s", clean)
	}

	id := "file:" + clean
	pill := event.ContextPill{
		ID:     id,
		Kind:   "file",
		Label:  clean,
		Path:   clean,
		Tokens: estimateTokens(content),
		Pinned: true,
	}

	m.mu.Lock()
	if _, exists := m.files[id]; !exists {
		m.fileOrder = append(m.fileOrder, id)
	}
	m.files[id] = PillEntry{Pill: pill, Content: content}
	m.mu.Unlock()

	return pill, nil
}

// RefreshPill reloads disk contents for a rule or file pill and updates its tokens.
func (m *Manager) RefreshPill(id string) (event.ContextPill, error) {
	m.mu.RLock()
	entry, isRule := m.rules[id]
	isFile := false
	if !isRule {
		entry, isFile = m.files[id]
	}
	root := m.workspaceRoot
	m.mu.RUnlock()

	if !isRule && !isFile {
		return event.ContextPill{}, fmt.Errorf("contextmgr: pill %q not found or not refreshable", id)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return event.ContextPill{}, err
	}
	full := filepath.Join(absRoot, filepath.FromSlash(entry.Pill.Path))
	content, ok := readBoundedText(full, maxContextFileBytes)
	if !ok {
		return event.ContextPill{}, fmt.Errorf("contextmgr: failed to reload %s", entry.Pill.Path)
	}

	entry.Content = content
	entry.Pill.Tokens = estimateTokens(content)

	m.mu.Lock()
	if isRule {
		m.rules[id] = entry
	} else {
		m.files[id] = entry
	}
	m.mu.Unlock()

	return entry.Pill, nil
}

// RestoreHandoff restores a serialized <session_handoff> checkpoint pill when
// resuming or switching into a previously compacted session.
func (m *Manager) RestoreHandoff(summary string) {
	trimmed := strings.TrimSpace(summary)
	if trimmed == "" {
		return
	}
	m.mu.Lock()
	m.handoff = &PillEntry{
		Pill: event.ContextPill{
			ID:     handoffPillID,
			Kind:   "handoff",
			Label:  "session_handoff",
			Tokens: estimateTokens(trimmed),
			Pinned: true,
		},
		Content: trimmed,
	}
	m.mu.Unlock()
}

// ActivateSkill persistently pins an @skill for the remainder of the session.
func (m *Manager) ActivateSkill(sk skills.Skill) event.ContextPill {
	id := "skill:" + sk.Name
	pill := event.ContextPill{
		ID:     id,
		Kind:   "skill",
		Label:  sk.Name,
		Path:   sk.Dir,
		Tokens: estimateTokens(sk.Content),
		Pinned: true,
	}
	content := fmt.Sprintf("<active_skill name=%q source=%q dir=%q>\n%s\n</active_skill>",
		sk.Name, sk.Source, sk.Dir, sk.Content)

	m.mu.Lock()
	if _, exists := m.skills[id]; !exists {
		m.skillOrder = append(m.skillOrder, id)
	}
	m.skills[id] = PillEntry{Pill: pill, Content: content}
	m.mu.Unlock()
	return pill
}

// SetProfilePrompts configures custom system prompt, rules, and mode (append
// or replace) from an active YAML profile. Returns the resulting profile pill if any.
func (m *Manager) SetProfilePrompts(profileName, baseDir string, prompts config.ProfilePromptsConfig) *event.ContextPill {
	labelName := strings.TrimSpace(profileName)
	if labelName == "" {
		labelName = "custom"
	}
	hideWS := strings.EqualFold(strings.TrimSpace(prompts.Mode), "replace")

	var bodyParts []string
	if sp := strings.TrimSpace(prompts.SystemPrompt); sp != "" {
		bodyParts = append(bodyParts, sp)
	}
	if spFile := strings.TrimSpace(prompts.SystemPromptFile); spFile != "" {
		if content, ok := m.readProfileText(baseDir, spFile); ok && strings.TrimSpace(content) != "" {
			bodyParts = append(bodyParts, strings.TrimSpace(content))
		}
	}
	if len(prompts.Rules) > 0 {
		var rb strings.Builder
		rb.WriteString("<rules>\n")
		for _, r := range prompts.Rules {
			if tr := strings.TrimSpace(r); tr != "" {
				rb.WriteString("- " + tr + "\n")
			}
		}
		rb.WriteString("</rules>")
		if rb.Len() > len("<rules>\n</rules>") {
			bodyParts = append(bodyParts, rb.String())
		}
	}
	for _, rf := range prompts.RuleFiles {
		if tr := strings.TrimSpace(rf); tr != "" {
			if content, ok := m.readProfileText(baseDir, tr); ok && strings.TrimSpace(content) != "" {
				bodyParts = append(bodyParts, fmt.Sprintf("<profile_rule_file path=%q>\n%s\n</profile_rule_file>", tr, strings.TrimSpace(content)))
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.hideWorkspaceRules = hideWS
	if len(bodyParts) == 0 {
		m.profilePill = nil
		return nil
	}
	rendered := fmt.Sprintf("<profile_instructions profile=%q>\n%s\n</profile_instructions>", labelName, strings.Join(bodyParts, "\n\n"))
	pill := event.ContextPill{
		ID:     "profile:" + labelName,
		Kind:   "profile",
		Label:  labelName,
		Path:   prompts.SystemPromptFile,
		Tokens: estimateTokens(rendered),
		Pinned: true,
	}
	m.profilePill = &PillEntry{Pill: pill, Content: rendered}
	cp := pill
	return &cp
}

func (m *Manager) readProfileText(baseDir, target string) (string, bool) {
	p := strings.TrimSpace(target)
	if p == "" {
		return "", false
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	var candidates []string
	if filepath.IsAbs(p) {
		candidates = append(candidates, p)
	} else {
		if strings.TrimSpace(baseDir) != "" {
			candidates = append(candidates, filepath.Join(baseDir, filepath.FromSlash(p)))
		}
		if strings.TrimSpace(m.workspaceRoot) != "" {
			candidates = append(candidates, filepath.Join(m.workspaceRoot, filepath.FromSlash(p)))
		}
	}
	for _, cand := range candidates {
		if content, ok := readBoundedText(cand, maxContextFileBytes); ok {
			return content, true
		}
	}
	return "", false
}

// DropPill removes a pill from active context by ID.
func (m *Manager) DropPill(id string) (event.ContextPill, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.profilePill != nil && m.profilePill.Pill.ID == id {
		pill := m.profilePill.Pill
		m.profilePill = nil
		return pill, true
	}
	if entry, ok := m.rules[id]; ok {
		delete(m.rules, id)
		m.ruleOrder = removeString(m.ruleOrder, id)
		return entry.Pill, true
	}
	if entry, ok := m.skills[id]; ok {
		delete(m.skills, id)
		m.skillOrder = removeString(m.skillOrder, id)
		return entry.Pill, true
	}
	if entry, ok := m.files[id]; ok {
		delete(m.files, id)
		m.fileOrder = removeString(m.fileOrder, id)
		return entry.Pill, true
	}
	if m.handoff != nil && m.handoff.Pill.ID == id {
		pill := m.handoff.Pill
		m.handoff = nil
		return pill, true
	}
	return event.ContextPill{}, false
}

// Pills returns all active context pills in deterministic order.
func (m *Manager) Pills() []event.ContextPill {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]event.ContextPill, 0, len(m.ruleOrder)+len(m.skillOrder)+len(m.fileOrder)+2)
	if m.profilePill != nil {
		out = append(out, m.profilePill.Pill)
	}
	if !m.hideWorkspaceRules {
		for _, id := range m.ruleOrder {
			if entry, ok := m.rules[id]; ok {
				out = append(out, entry.Pill)
			}
		}
	}
	for _, id := range m.skillOrder {
		if entry, ok := m.skills[id]; ok {
			out = append(out, entry.Pill)
		}
	}
	for _, id := range m.fileOrder {
		if entry, ok := m.files[id]; ok {
			out = append(out, entry.Pill)
		}
	}
	if m.handoff != nil {
		out = append(out, m.handoff.Pill)
	}
	return out
}

// BuildSystemMessage renders profile instructions, active rule files, active skills,
// pinned files, and any <session_handoff> summary into a single system prompt string.
func (m *Manager) BuildSystemMessage() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var parts []string
	if m.profilePill != nil && strings.TrimSpace(m.profilePill.Content) != "" {
		parts = append(parts, m.profilePill.Content)
	}
	if !m.hideWorkspaceRules {
		for _, id := range m.ruleOrder {
			if entry, ok := m.rules[id]; ok {
				parts = append(parts, fmt.Sprintf("<project_rule path=%q>\n%s\n</project_rule>", entry.Pill.Path, entry.Content))
			}
		}
	}
	for _, id := range m.skillOrder {
		if entry, ok := m.skills[id]; ok {
			parts = append(parts, entry.Content)
		}
	}
	for _, id := range m.fileOrder {
		if entry, ok := m.files[id]; ok {
			parts = append(parts, fmt.Sprintf("<pinned_context path=%q>\n%s\n</pinned_context>", entry.Pill.Path, entry.Content))
		}
	}
	if m.handoff != nil && strings.TrimSpace(m.handoff.Content) != "" {
		parts = append(parts, m.handoff.Content)
	}
	return strings.Join(parts, "\n\n")
}

// Budget computes the token breakdown across rules, skills, pinned files,
// handoff, and conversation history against contextWindow.
func (m *Manager) Budget(history []llm.Message, contextWindow int) BudgetReport {
	m.mu.RLock()
	var ruleTok, skillTok, fileTok, handoffTok int
	if m.profilePill != nil {
		ruleTok += m.profilePill.Pill.Tokens
	}
	if !m.hideWorkspaceRules {
		for _, id := range m.ruleOrder {
			if entry, ok := m.rules[id]; ok {
				ruleTok += entry.Pill.Tokens
			}
		}
	}
	for _, id := range m.skillOrder {
		if entry, ok := m.skills[id]; ok {
			skillTok += entry.Pill.Tokens
		}
	}
	for _, id := range m.fileOrder {
		if entry, ok := m.files[id]; ok {
			fileTok += entry.Pill.Tokens
		}
	}
	if m.handoff != nil {
		handoffTok = m.handoff.Pill.Tokens
	}
	m.mu.RUnlock()

	histTok := estimateMessagesTokens(history)
	total := ruleTok + skillTok + fileTok + handoffTok + histTok
	var pct float64
	if contextWindow > 0 && total > 0 {
		pct = float64(total) / float64(contextWindow) * 100.0
	}
	return BudgetReport{
		RuleTokens:       ruleTok,
		SkillTokens:      skillTok,
		PinnedFileTokens: fileTok,
		HandoffTokens:    handoffTok,
		HistoryTokens:    histTok,
		TotalTokens:      total,
		ContextWindow:    contextWindow,
		Percent:          pct,
	}
}

// Compact summarizes older turns and verbose tool results into a structured
// <session_handoff> checkpoint while keeping pinned rules/skills/files and the
// most recent turns verbatim (and always succeeding cleanly even on 1-turn
// tool-heavy histories or interrupted streams).
func (m *Manager) Compact(history []llm.Message, keepRecentTurns int) (CompactionOutcome, []llm.Message) {
	if keepRecentTurns <= 0 {
		keepRecentTurns = 2
	}

	beforeBudget := m.Budget(history, 0)

	// Identify start indices of user turns.
	var turnStarts []int
	for i, msg := range history {
		if msg.Role == "user" {
			turnStarts = append(turnStarts, i)
		}
	}

	var older []llm.Message
	var recent []llm.Message
	droppedTurns := 0
	keptTurns := len(turnStarts)

	switch {
	case len(turnStarts) > keepRecentTurns:
		splitIdx := turnStarts[len(turnStarts)-keepRecentTurns]
		older = history[:splitIdx]
		recent = append([]llm.Message(nil), history[splitIdx:]...)
		droppedTurns = len(turnStarts) - keepRecentTurns
		keptTurns = keepRecentTurns

	case len(turnStarts) > 1:
		// Fewer turns than keepRecentTurns, but still multiple turns: keep last 1 turn.
		splitIdx := turnStarts[len(turnStarts)-1]
		older = history[:splitIdx]
		recent = append([]llm.Message(nil), history[splitIdx:]...)
		droppedTurns = len(turnStarts) - 1
		keptTurns = 1

	case len(turnStarts) == 1 && len(history) > 3:
		// Single long turn with tool-call loops: keep initial user message + tail,
		// without splitting a multi-tool batch away from its assistant tool_calls.
		tailStart := len(history) - 2
		for tailStart > 1 && history[tailStart].Role == "tool" {
			tailStart--
		}
		if tailStart <= 1 {
			tailStart = 1
		}
		older = history[1:tailStart]
		recent = append([]llm.Message{history[0]}, history[tailStart:]...)
		if tailStart == 1 {
			for i := range recent {
				if recent[i].Role == "tool" && len(recent[i].Content) > 2048 {
					recent[i].Content = recent[i].Content[:2048] + "\n...[compacted]"
				}
			}
		}
		keptTurns = 1

	default:
		// Short or empty history: summarize current messages without dropping turns,
		// and truncate oversized tool outputs in recent.
		older = history
		for _, msg := range history {
			cp := msg
			if cp.Role == "tool" && len(cp.Content) > 1024 {
				cp.Content = cp.Content[:1024] + "\n...[compacted]"
			}
			recent = append(recent, cp)
		}
	}

	recent = sanitizeCompactedHistory(recent)

	summary := m.recordHandoff(older)

	afterBudget := m.Budget(recent, 0)
	return CompactionOutcome{
		CompactionID: event.NewID("cmp"),
		Summary:      summary,
		DroppedTurns: droppedTurns,
		KeptTurns:    keptTurns,
		TokensBefore: beforeBudget.TotalTokens,
		TokensAfter:  afterBudget.TotalTokens,
	}, recent
}

// CompactToTarget runs multi-stage compaction (2 turns -> 1 turn -> intra-turn
// middle-step trim -> progressive payload truncation) until estimated prompt
// usage (history + pinned pills + extraPromptTokens) is at or below
// targetPercent of contextWindow.
func (m *Manager) CompactToTarget(history []llm.Message, contextWindow, extraPromptTokens int, targetPercent float64) (CompactionOutcome, []llm.Message) {
	if contextWindow <= 0 || len(history) == 0 {
		return m.Compact(history, 2)
	}
	if targetPercent <= 0 {
		targetPercent = 55.0
	}
	if targetPercent < 20.0 {
		targetPercent = 20.0
	} else if targetPercent > 80.0 {
		targetPercent = 80.0
	}

	targetTokens := int(float64(contextWindow) * targetPercent / 100.0)
	currentTokens := func(h []llm.Message) int {
		return m.Budget(h, contextWindow).TotalTokens + extraPromptTokens
	}

	origTokens := currentTokens(history)

	// Stage 1: Standard 2-turn compaction.
	out, cur := m.Compact(history, 2)
	if currentTokens(cur) <= targetTokens {
		out.TokensBefore = origTokens
		out.TokensAfter = currentTokens(cur)
		return out, cur
	}

	// Stage 2: Tighten to the most recent 1 turn.
	if countUserTurns(cur) > 1 {
		out2, cur2 := m.Compact(cur, 1)
		cur = cur2
		out.DroppedTurns += out2.DroppedTurns
		out.KeptTurns = out2.KeptTurns
		if out2.Summary != "" {
			out.Summary = out2.Summary
		}
		if currentTokens(cur) <= targetTokens {
			out.TokensBefore = origTokens
			out.TokensAfter = currentTokens(cur)
			return out, cur
		}
	}

	// Stage 3: Intra-turn surgical trim — retain turn prompt cur[0] plus the
	// most recent tool batch (or last 2 messages) while summarizing middle steps.
	if len(cur) > 3 {
		batchStart := -1
		for i := len(cur) - 1; i >= 1; i-- {
			if cur[i].Role == "assistant" && len(cur[i].ToolCalls) > 0 {
				batchStart = i
				break
			}
		}
		if batchStart <= 1 && len(cur) > 3 {
			batchStart = len(cur) - 2
			for batchStart > 1 && cur[batchStart].Role == "tool" {
				batchStart--
			}
		}
		if batchStart > 1 && batchStart < len(cur) {
			dropped := cur[1:batchStart]
			kept := make([]llm.Message, 0, 1+len(cur)-batchStart)
			kept = append(kept, cur[0])
			kept = append(kept, cur[batchStart:]...)
			cur = sanitizeCompactedHistory(kept)
			if sum := m.recordHandoff(dropped); sum != "" {
				out.Summary = sum
			}
		}
		if currentTokens(cur) <= targetTokens {
			out.TokensBefore = origTokens
			out.TokensAfter = currentTokens(cur)
			return out, cur
		}
	}

	// Stage 4: Progressive payload truncation on remaining oversized messages.
	type truncPass struct {
		toolMax int
		textMax int
	}
	passes := []truncPass{
		{toolMax: 4096, textMax: 16384},
		{toolMax: 1536, textMax: 6144},
		{toolMax: 512, textMax: 2048},
	}
	for _, p := range passes {
		changed := false
		next := make([]llm.Message, len(cur))
		for i, msg := range cur {
			cp := msg
			limit := 0
			switch cp.Role {
			case "tool":
				limit = p.toolMax
			case "user", "assistant":
				limit = p.textMax
			}
			if limit > 0 && len(cp.Content) > limit {
				cp.Content = truncateMiddleBytes(cp.Content, limit)
				changed = true
			}
			next[i] = cp
		}
		if changed {
			cur = sanitizeCompactedHistory(next)
		}
		if currentTokens(cur) <= targetTokens {
			break
		}
	}

	if out.Summary == "" {
		out.Summary = m.recordHandoff(cur)
	}
	out.TokensBefore = origTokens
	out.TokensAfter = currentTokens(cur)
	return out, cur
}

func countUserTurns(history []llm.Message) int {
	n := 0
	for _, m := range history {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

func (m *Manager) recordHandoff(older []llm.Message) string {
	var userGoals []string
	var assistantNotes []string
	var toolOutcomes []string
	for _, msg := range older {
		switch msg.Role {
		case "user":
			userGoals = append(userGoals, "- "+truncateOneLine(msg.Content, 140))
		case "assistant":
			if strings.TrimSpace(msg.Content) != "" {
				assistantNotes = append(assistantNotes, "- "+truncateOneLine(msg.Content, 140))
			}
		case "tool":
			toolOutcomes = append(toolOutcomes, "- "+truncateOneLine(msg.Content, 120))
		}
	}

	userGoals = tailStrings(userGoals, 10)
	assistantNotes = tailStrings(assistantNotes, 12)
	toolOutcomes = tailStrings(toolOutcomes, 16)

	m.mu.RLock()
	var pinnedLabels []string
	for _, id := range m.ruleOrder {
		if e, ok := m.rules[id]; ok {
			pinnedLabels = append(pinnedLabels, e.Pill.Label)
		}
	}
	for _, id := range m.skillOrder {
		if e, ok := m.skills[id]; ok {
			pinnedLabels = append(pinnedLabels, "@"+e.Pill.Label)
		}
	}
	for _, id := range m.fileOrder {
		if e, ok := m.files[id]; ok {
			pinnedLabels = append(pinnedLabels, e.Pill.Label)
		}
	}
	prevHandoff := ""
	if m.handoff != nil {
		prevHandoff = m.handoff.Content
	}
	m.mu.RUnlock()

	summary := buildBoundedHandoffXML(prevHandoff != "", userGoals, assistantNotes, toolOutcomes, pinnedLabels, maxHandoffBytes)

	m.mu.Lock()
	m.handoff = &PillEntry{
		Pill: event.ContextPill{
			ID:     handoffPillID,
			Kind:   "handoff",
			Label:  "session_handoff",
			Tokens: estimateTokens(summary),
			Pinned: true,
		},
		Content: summary,
	}
	m.mu.Unlock()
	return summary
}

func buildBoundedHandoffXML(hasPrior bool, userGoals, assistantNotes, toolOutcomes, pinnedLabels []string, maxBytes int) string {
	render := func(goals, notes, tools []string) string {
		var hb strings.Builder
		hb.WriteString("<session_handoff>\n")
		if hasPrior {
			hb.WriteString("  <prior_handoff_carried>true</prior_handoff_carried>\n")
		}
		if len(goals) > 0 {
			hb.WriteString("  <completed_turns>\n")
			for _, g := range goals {
				hb.WriteString("    " + g + "\n")
			}
			hb.WriteString("  </completed_turns>\n")
		}
		if len(notes) > 0 {
			hb.WriteString("  <decisions>\n")
			for _, n := range notes {
				hb.WriteString("    " + n + "\n")
			}
			hb.WriteString("  </decisions>\n")
		}
		if len(tools) > 0 {
			hb.WriteString("  <key_tool_outcomes>\n")
			for _, t := range tools {
				hb.WriteString("    " + t + "\n")
			}
			hb.WriteString("  </key_tool_outcomes>\n")
		}
		if len(pinnedLabels) > 0 {
			hb.WriteString("  <pinned_context>" + strings.Join(pinnedLabels, ", ") + "</pinned_context>\n")
		}
		if len(goals) == 0 && len(notes) == 0 && len(tools) == 0 {
			hb.WriteString("  <status>compacted active session state</status>\n")
		}
		hb.WriteString("</session_handoff>")
		return hb.String()
	}

	goals := append([]string(nil), userGoals...)
	notes := append([]string(nil), assistantNotes...)
	tools := append([]string(nil), toolOutcomes...)

	out := render(goals, notes, tools)
	for maxBytes > 0 && len(out) > maxBytes {
		switch {
		case len(tools) > 1:
			tools = tools[1:]
		case len(notes) > 1:
			notes = notes[1:]
		case len(goals) > 1:
			goals = goals[1:]
		default:
			const closing = "\n</session_handoff>"
			keep := maxBytes - len(closing)
			if keep < 0 {
				keep = 0
			}
			if keep < len(out) {
				out = strings.ToValidUTF8(out[:keep], "") + closing
			}
			return out
		}
		out = render(goals, notes, tools)
	}
	return out
}

func tailStrings(items []string, limit int) []string {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[len(items)-limit:]
}

func truncateMiddleBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	const marker = "\n[... compacted to fit context window ...]\n"
	if maxBytes <= len(marker)+32 {
		return strings.ToValidUTF8(s[:maxBytes], "")
	}
	budget := maxBytes - len(marker)
	headLen := (budget * 2) / 3
	tailLen := budget - headLen
	head := strings.ToValidUTF8(s[:headLen], "")
	tail := strings.ToValidUTF8(s[len(s)-tailLen:], "")
	return head + marker + tail
}

// sanitizeCompactedHistory guarantees that compacted conversation history
// starts with a user message and contains no unpaired tool calls or orphaned
// tool results (which would cause chat template errors on the next turn).
func sanitizeCompactedHistory(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return nil
	}
	firstUser := -1
	for i, m := range msgs {
		if m.Role == "user" {
			firstUser = i
			break
		}
	}
	if firstUser == -1 {
		return nil
	}
	trimmed := msgs[firstUser:]

	toolResultIDs := make(map[string]bool)
	for _, m := range trimmed {
		if m.Role == "tool" && m.ToolCallID != "" {
			toolResultIDs[m.ToolCallID] = true
		}
	}

	validCallIDs := make(map[string]bool)
	out := make([]llm.Message, 0, len(trimmed))
	for _, m := range trimmed {
		switch m.Role {
		case "assistant":
			cp := m
			if len(cp.ToolCalls) > 0 {
				var kept []llm.ToolCall
				for _, tc := range cp.ToolCalls {
					if !toolResultIDs[tc.ID] {
						continue
					}
					if tc.RawArgs == "" || !json.Valid([]byte(tc.RawArgs)) {
						if tc.Arguments != nil {
							if _, hasRaw := tc.Arguments["_raw"]; !hasRaw {
								if b, err := json.Marshal(tc.Arguments); err == nil {
									tc.RawArgs = string(b)
								}
							}
						}
						if tc.RawArgs == "" || !json.Valid([]byte(tc.RawArgs)) {
							tc.RawArgs = `{"_compacted":true}`
							tc.Arguments = map[string]any{"_compacted": true}
						}
					}
					kept = append(kept, tc)
					validCallIDs[tc.ID] = true
				}
				cp.ToolCalls = kept
				if strings.TrimSpace(cp.Content) == "" && len(cp.ToolCalls) == 0 {
					continue
				}
			}
			out = append(out, cp)
		case "tool":
			if m.ToolCallID != "" && validCallIDs[m.ToolCallID] {
				out = append(out, m)
			}
		default:
			out = append(out, m)
		}
	}
	return out
}

func readBoundedText(path string, maxBytes int64) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	if int64(len(data)) > maxBytes {
		data = data[:maxBytes]
	}
	return string(data), true
}

func estimateTokens(s string) int {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return 0
	}
	return max(1, (n+2)/3)
}

// EstimateMessagesTokens estimates prompt tokens across conversation messages,
// tool calls, and attached images.
func EstimateMessagesTokens(msgs []llm.Message) int {
	return estimateMessagesTokens(msgs)
}

// EstimateToolDefsTokens estimates prompt tokens consumed by JSON tool schemas.
func EstimateToolDefsTokens(defs []llm.ToolDefinition) int {
	if len(defs) == 0 {
		return 0
	}
	if data, err := json.Marshal(defs); err == nil {
		return estimateTokens(string(data))
	}
	total := 0
	for _, d := range defs {
		total += 16 + estimateTokens(d.Name) + estimateTokens(d.Description)
		if d.Parameters != nil {
			if p, err := json.Marshal(d.Parameters); err == nil {
				total += estimateTokens(string(p))
			}
		}
	}
	return total
}

func estimateMessagesTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += 4 + estimateTokens(m.Content) + len(m.Images)*1024
		for _, tc := range m.ToolCalls {
			total += 8 + estimateTokens(tc.Name) + estimateTokens(tc.RawArgs)
		}
	}
	return total
}

func truncateOneLine(s string, maxRunes int) string {
	one := strings.Join(strings.Fields(s), " ")
	runes := []rune(one)
	if len(runes) <= maxRunes {
		return one
	}
	return string(runes[:maxRunes-3]) + "..."
}

func removeString(slice []string, target string) []string {
	out := slice[:0]
	for _, s := range slice {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}
