// Package history projects a session's persisted events into the message
// list sent to the model. It is the only place conversation state is derived,
// so resume, fork and replay always see exactly what a live session saw,
// including tool calls and their results.
package history

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"lostra/internal/basalt"
	"lostra/internal/event"
)

// MediaLoader returns the bytes of an attachment (session media dir, maybe encrypted).
type MediaLoader func(a event.Attachment) ([]byte, error)

// DirLoader reads attachments from dir unencrypted.
func DirLoader(dir string) MediaLoader {
	return func(a event.Attachment) ([]byte, error) { return os.ReadFile(filepath.Join(dir, a.File)) }
}

// Options control projection.
type Options struct {
	Media MediaLoader
	// KeepReasoning sends reasoning for assistant steps after the last user
	// message (the in-flight turn), as Qwen-family templates expect.
	KeepReasoning bool
}

// HandoffTag wraps compaction summaries in the history.
const HandoffTag = "session_handoff"

// Project builds the message list (without the system prompt).
func Project(evs []event.Envelope, opt Options) []basalt.Message {
	var msgs []basalt.Message
	var origin []int64 // seq of the event each message came from (pruning)
	push := func(seq int64, ms ...basalt.Message) {
		msgs = append(msgs, ms...)
		for range ms {
			origin = append(origin, seq)
		}
	}
	// count of messages after each persisted seq, for undo truncation
	after := map[int64]int{}
	pending := map[string]string{} // tool call id -> name, awaiting result
	var pendingOrder []string

	closePending := func(seq int64) {
		// a tool call without a result (crash, cancel) would make the next
		// request invalid; answer it explicitly
		for _, id := range pendingOrder {
			if name, ok := pending[id]; ok {
				push(seq, basalt.Message{Role: basalt.RoleTool, ToolCallID: id, Name: name,
					Text: "error: tool call was interrupted before it returned"})
			}
		}
		pending, pendingOrder = map[string]string{}, nil
	}

	for _, e := range evs {
		switch p := e.Typed().(type) {
		case event.UserMessageP:
			closePending(e.Seq)
			push(e.Seq, userMessage(p, opt.Media))
		case event.AssistantMessageP:
			closePending(e.Seq)
			if p.Text == "" && len(p.ToolCalls) == 0 {
				break
			}
			push(e.Seq, basalt.Message{Role: basalt.RoleAssistant, Text: p.Text, ReasoningContent: p.Reasoning, ToolCalls: p.ToolCalls})
			for _, tc := range p.ToolCalls {
				pending[tc.ID] = tc.Function.Name
				pendingOrder = append(pendingOrder, tc.ID)
			}
		case event.ToolResultP:
			if _, ok := pending[p.CallID]; !ok {
				break // orphan (e.g. after undo)
			}
			delete(pending, p.CallID)
			push(e.Seq, toolMessage(p, opt.Media)...)
		case event.CompactedP:
			closePending(e.Seq)
			var keep []basalt.Message
			var keepOrigin []int64
			if n, ok := after[p.ThroughSeq]; ok && n <= len(msgs) {
				keep, keepOrigin = msgs[n:], origin[n:]
			}
			msgs = append([]basalt.Message{{Role: basalt.RoleUser,
				Text: fmt.Sprintf("<%s>\n%s\n</%s>", HandoffTag, p.Summary, HandoffTag)}}, keep...)
			origin = append([]int64{e.Seq}, keepOrigin...)
			// seq→count offsets before the compaction are now meaningless
			after = map[int64]int{}
		case event.PrunedP:
			for i := range msgs {
				if origin[i] > 0 && origin[i] <= p.ThroughSeq {
					msgs[i] = Prune(msgs[i])
				}
			}
		case event.UndoneP:
			pending, pendingOrder = map[string]string{}, nil
			if n, ok := after[p.ToSeq]; ok && n <= len(msgs) {
				msgs, origin = msgs[:n], origin[:n]
			}
		}
		if e.Seq > 0 {
			after[e.Seq] = len(msgs)
		}
	}
	closePending(0)
	upto := len(msgs)
	if opt.KeepReasoning {
		upto = 0
		for i, m := range msgs {
			if m.Role == basalt.RoleUser {
				upto = i + 1
			}
		}
	}
	for i := 0; i < upto; i++ {
		msgs[i].ReasoningContent = ""
	}
	return msgs
}

// PruneMin is the size from which pruning stubs a tool output or a file
// content argument; anything shorter stays verbatim.
const PruneMin = 600

// keepOutput reports tool outputs pruning leaves alone: the plan, and
// sub-agent findings unless they are huge.
func keepOutput(name, text string) bool {
	switch name {
	case "todo":
		return true
	case "explore":
		return len(text) <= 6000
	}
	return false
}

// Prune returns m as a Pruned event leaves it: reasoning dropped, a long
// tool output replaced by a stub saying what it was, and file contents in
// write/edit arguments (and very long bash commands) replaced the same way.
func Prune(m basalt.Message) basalt.Message {
	m.ReasoningContent = ""
	switch m.Role {
	case basalt.RoleTool:
		if len(m.Text) > PruneMin && !keepOutput(m.Name, m.Text) {
			m.Text = stubOutput(m.Text)
		}
	case basalt.RoleAssistant:
		if len(m.ToolCalls) > 0 {
			calls := make([]basalt.ToolCall, len(m.ToolCalls)) // never alias the event's slice
			copy(calls, m.ToolCalls)
			for i := range calls {
				calls[i].Function.Arguments = stubArgs(calls[i].Function.Arguments)
			}
			m.ToolCalls = calls
		}
	}
	return m
}

func stubOutput(text string) string {
	first := strings.TrimSpace(text)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	if len(first) > 120 {
		first = first[:120] + "…"
	}
	return fmt.Sprintf("[output pruned to save context: %d lines, %s; it began %q. Re-read or re-run only if you still need it.]",
		strings.Count(text, "\n")+1, size(len(text)), first)
}

func stubArgs(args string) string {
	if len(args) <= PruneMin {
		return args
	}
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return args
	}
	changed := false
	stub := func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok || len(s) <= PruneMin {
			return v, false
		}
		return fmt.Sprintf(contentStub, strings.Count(s, "\n")+1, size(len(s))), true
	}
	if v, ok := stub(m["content"]); ok {
		m["content"], changed = v, true
	}
	if ops, ok := m["ops"].([]any); ok {
		for _, o := range ops {
			if op, ok := o.(map[string]any); ok {
				if v, ok := stub(op["content"]); ok {
					op["content"], changed = v, true
				}
			}
		}
	}
	if c, ok := m["command"].(string); ok && len(c) > 2000 {
		m["command"], changed = c[:300]+fmt.Sprintf(commandStub, size(len(c)-300)), true
	}
	if !changed {
		return args
	}
	b, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return string(b)
}

// Placeholders that stand in for pruned tool-call arguments. Models copy
// patterns from their own history, so the wording says what they are, and
// the tools refuse a call that sends one back (IsPlaceholder).
const (
	contentStub = "[placeholder: %d lines (%s) pruned from history to save context; the file has them. Never send a placeholder as content]"
	commandStub = "\n[placeholder: %s more of this command pruned from history to save context. Never send a placeholder as a command]"
)

var (
	reContentStub = regexp.MustCompile(`^\[placeholder: \d+ lines \([\d.]+ (?:B|KiB)\) pruned from history to save context; the file has them\. Never send a placeholder as content\]\n?$`)
	reCommandStub = regexp.MustCompile(`\n\[placeholder: [\d.]+ (?:B|KiB) more of this command pruned from history to save context\. Never send a placeholder as a command\]\s*$`)
)

// IsPlaceholder reports text that is (or, for a command, ends in) one of
// pruning's placeholders: a model copying its pruned history instead of
// sending real content.
func IsPlaceholder(s string) bool {
	return reContentStub.MatchString(s) || reCommandStub.MatchString(s)
}

func size(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/1024)
}

func userMessage(p event.UserMessageP, load MediaLoader) basalt.Message {
	if len(p.Attachments) == 0 || load == nil {
		return basalt.Message{Role: basalt.RoleUser, Text: p.Text}
	}
	var parts []basalt.Part
	if strings.TrimSpace(p.Text) != "" {
		parts = append(parts, basalt.TextPart(p.Text))
	}
	parts = append(parts, basalt.TextPart(attachNote(p.Attachments)))
	parts = append(parts, mediaParts(p.Attachments, load)...)
	return basalt.Message{Role: basalt.RoleUser, Parts: parts}
}

func toolMessage(p event.ToolResultP, load MediaLoader) []basalt.Message {
	out := []basalt.Message{{Role: basalt.RoleTool, ToolCallID: p.CallID, Name: p.Name, Text: p.Output}}
	// tool messages cannot carry images in OpenAI's schema: follow with a user
	// message holding the media the tool produced (view_media)
	if len(p.Media) > 0 && load != nil {
		parts := append([]basalt.Part{basalt.TextPart(fmt.Sprintf("[media returned by %s]", p.Name))}, mediaParts(p.Media, load)...)
		out = append(out, basalt.Message{Role: basalt.RoleUser, Parts: parts})
	}
	return out
}

func mediaParts(atts []event.Attachment, load MediaLoader) []basalt.Part {
	var parts []basalt.Part
	for _, a := range atts {
		data, err := load(a)
		if err != nil {
			parts = append(parts, basalt.TextPart(fmt.Sprintf("[attachment %s unavailable: %v]", a.Name, err)))
			continue
		}
		url := "data:" + a.MIME + ";base64," + base64.StdEncoding.EncodeToString(data)
		switch a.Kind {
		case "video":
			parts = append(parts, basalt.Part{Type: "video_url", VideoURL: &basalt.MediaURL{URL: url, FPS: a.FPS, MaxFrames: a.MaxFrames}})
		default:
			parts = append(parts, basalt.Part{Type: "image_url", ImageURL: &basalt.MediaURL{URL: url}})
		}
	}
	return parts
}

// LastUsage returns the prompt+completion tokens of the newest assistant step
// after the last compaction (a good estimate of the current context use).
func LastUsage(evs []event.Envelope) int {
	for i := len(evs) - 1; i >= 0; i-- {
		switch p := evs[i].Typed().(type) {
		case event.AssistantMessageP:
			if p.Usage.TotalTokens > 0 {
				return p.Usage.TotalTokens
			}
		case event.CompactedP:
			return p.TokensAfter
		case event.PrunedP:
			return p.TokensAfter
		}
	}
	return 0
}

// attachNote tells the model the media is inline, so it looks at it instead
// of searching the workspace for a file.
func attachNote(atts []event.Attachment) string {
	var names []string
	for _, a := range atts {
		names = append(names, a.Kind+" "+a.Name)
	}
	return fmt.Sprintf("[The user attached %s; it is included inline right here. Look at it directly; it is not a file in the workspace.]", strings.Join(names, ", "))
}
