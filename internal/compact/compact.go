// Package compact shrinks a session's context: older turns are replaced by a
// summary (written by the model, or a deterministic handoff as fallback) and
// the most recent turns stay verbatim.
package compact

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"lostra/internal/basalt"
	"lostra/internal/event"
)

// Boundary returns the seq through which history may be summarized so that
// the last keepTurns user turns stay verbatim. ok is false when there is
// nothing older to compact. Boundaries always sit just before a user message,
// so tool calls and their results are never split.
func Boundary(evs []event.Envelope, keepTurns int) (through int64, ok bool) {
	// only events after the newest compaction count
	start := 0
	for i, e := range evs {
		if e.Type == event.Compacted {
			start = i + 1
		}
	}
	var users []int
	for i := start; i < len(evs); i++ {
		if evs[i].Type == event.UserMessage {
			users = append(users, i)
		}
	}
	if keepTurns < 0 {
		keepTurns = 0
	}
	if len(users) <= keepTurns {
		if keepTurns == 0 && len(evs) > start {
			return evs[len(evs)-1].Seq, true
		}
		return 0, false
	}
	cut := len(evs) // keepTurns == 0: everything
	if keepTurns > 0 {
		cut = users[len(users)-keepTurns]
	}
	if cut == 0 {
		return 0, false
	}
	// the last persisted event before cut
	for i := cut - 1; i >= start; i-- {
		if evs[i].Seq > 0 {
			return evs[i].Seq, true
		}
	}
	return 0, false
}

// StepBoundary is Boundary for one long turn: it returns the seq through
// which history may be summarized or pruned so that the newest keepSteps
// assistant steps (with their tool results) stay verbatim. Boundaries sit
// just before an assistant message, so a tool call and its results are
// never split.
func StepBoundary(evs []event.Envelope, keepSteps int) (through int64, ok bool) {
	start := 0
	for i, e := range evs {
		if e.Type == event.Compacted {
			start = i + 1
		}
	}
	var steps []int
	for i := start; i < len(evs); i++ {
		if evs[i].Type == event.AssistantMessage {
			steps = append(steps, i)
		}
	}
	if keepSteps < 1 {
		keepSteps = 1
	}
	if len(steps) <= keepSteps {
		return 0, false
	}
	cut := steps[len(steps)-keepSteps]
	for i := cut - 1; i >= start; i-- {
		if evs[i].Seq > 0 {
			return evs[i].Seq, true
		}
	}
	return 0, false
}

// OpenTask returns the newest user message when history through seq would
// swallow it: the request still being worked on, which a summary must carry
// word for word rather than paraphrase.
func OpenTask(evs []event.Envelope, through int64) string {
	for i := len(evs) - 1; i >= 0; i-- {
		if p, ok := evs[i].Typed().(event.UserMessageP); ok {
			if evs[i].Seq > through {
				return ""
			}
			return clip(strings.TrimSpace(p.Text), 12000)
		}
	}
	return ""
}

// LatestPlan returns the newest todo list in evs through seq while it still
// has open items (the plan being worked on), or "".
func LatestPlan(evs []event.Envelope, through int64) string {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Seq > through {
			continue
		}
		if p, ok := evs[i].Typed().(event.ToolResultP); ok && p.Name == "todo" && !p.IsError {
			if strings.Contains(p.Output, "[ ]") || strings.Contains(p.Output, "[>]") {
				return strings.TrimSpace(p.Output)
			}
			return ""
		}
	}
	return ""
}

// SummaryPrompt is the instruction for model-written summaries.
const SummaryPrompt = `Summarize the conversation so far into a handoff note that lets you continue the work without the original messages. Write plain Markdown with these sections:

## Goal
What the user wants overall, including constraints and preferences they stated.

## Done
Concrete changes made (files, functions) and facts established (test results, errors, decisions).

## Open
What remains, known problems, and the very next step.

## Key details
Exact names, paths, commands, values and snippets that will be needed again.

Be specific and complete but concise. Do not call tools.`

// Handoff builds a deterministic summary from events up to through.
func Handoff(evs []event.Envelope, through int64) string {
	var goals []string
	var notes []string
	files := map[string]int{}
	var outcomes []string
	for _, e := range evs {
		if e.Seq > through {
			break
		}
		switch p := e.Typed().(type) {
		case event.CompactedP:
			goals, notes, outcomes = nil, []string{clip(p.Summary, 2000)}, nil
		case event.UserMessageP:
			goals = append(goals, clip(p.Text, 400))
		case event.AssistantMessageP:
			if t := strings.TrimSpace(p.Text); t != "" {
				notes = append(notes, clip(t, 300))
			}
		case event.ToolResultP:
			for _, f := range p.Paths {
				if p.Name != "read" && p.Name != "glob" && p.Name != "grep" {
					files[f]++
				}
			}
			status := "ok"
			if p.IsError {
				status = "error"
			}
			outcomes = append(outcomes, fmt.Sprintf("%s %s → %s: %s", p.Name, argSummary(p.Args), status, clip(firstLine(p.Output), 160)))
		}
	}
	var b strings.Builder
	b.WriteString("## Goal\n")
	for _, g := range lastN(goals, 6) {
		b.WriteString("- " + oneLine(g) + "\n")
	}
	if len(files) > 0 {
		b.WriteString("\n## Files changed\n")
		var fs []string
		for f := range files {
			fs = append(fs, f)
		}
		sort.Strings(fs)
		for _, f := range fs {
			b.WriteString("- " + f + "\n")
		}
	}
	if len(notes) > 0 {
		b.WriteString("\n## Notes\n")
		for _, n := range lastN(notes, 6) {
			b.WriteString("- " + oneLine(n) + "\n")
		}
	}
	if len(outcomes) > 0 {
		b.WriteString("\n## Recent tool outcomes\n")
		for _, o := range lastN(outcomes, 15) {
			b.WriteString("- " + o + "\n")
		}
	}
	return b.String()
}

// Transcript renders messages as text for the summarizer (tool output clipped).
func Transcript(msgs []basalt.Message, budget int) string {
	var parts []string
	for _, m := range msgs {
		text := m.Text
		for _, p := range m.Parts {
			if p.Type == "text" {
				text += p.Text
			} else {
				text += "[" + p.Type + "]"
			}
		}
		switch m.Role {
		case basalt.RoleTool:
			parts = append(parts, fmt.Sprintf("[tool %s result]\n%s", m.Name, clip(text, 1500)))
		case basalt.RoleAssistant:
			for _, tc := range m.ToolCalls {
				text += fmt.Sprintf("\n[calls %s %s]", tc.Function.Name, clip(tc.Function.Arguments, 300))
			}
			parts = append(parts, "[assistant]\n"+text)
		default:
			parts = append(parts, "["+m.Role+"]\n"+clip(text, 4000))
		}
	}
	// keep the newest material when over budget
	out := strings.Join(parts, "\n\n")
	if len(out) > budget {
		out = "…\n" + out[len(out)-budget:]
	}
	return out
}

func argSummary(args string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return ""
	}
	for _, k := range []string{"path", "command", "pattern", "url", "query"} {
		if v, ok := m[k].(string); ok {
			return clip(v, 80)
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func lastN(xs []string, n int) []string {
	if len(xs) > n {
		return xs[len(xs)-n:]
	}
	return xs
}
