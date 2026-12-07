// Package history projects a session's persisted events into the message
// list sent to the model. It is the only place conversation state is derived,
// so resume, fork and replay always see exactly what a live session saw,
// including tool calls and their results.
package history

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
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
	// count of messages after each persisted seq, for undo truncation
	after := map[int64]int{}
	pending := map[string]string{} // tool call id -> name, awaiting result
	var pendingOrder []string

	closePending := func() {
		// a tool call without a result (crash, cancel) would make the next
		// request invalid; answer it explicitly
		for _, id := range pendingOrder {
			if name, ok := pending[id]; ok {
				msgs = append(msgs, basalt.Message{Role: basalt.RoleTool, ToolCallID: id, Name: name,
					Text: "error: tool call was interrupted before it returned"})
			}
		}
		pending, pendingOrder = map[string]string{}, nil
	}

	for _, e := range evs {
		switch p := e.Typed().(type) {
		case event.UserMessageP:
			closePending()
			msgs = append(msgs, userMessage(p, opt.Media))
		case event.AssistantMessageP:
			closePending()
			if p.Text == "" && len(p.ToolCalls) == 0 {
				break
			}
			m := basalt.Message{Role: basalt.RoleAssistant, Text: p.Text, ReasoningContent: p.Reasoning, ToolCalls: p.ToolCalls}
			msgs = append(msgs, m)
			for _, tc := range p.ToolCalls {
				pending[tc.ID] = tc.Function.Name
				pendingOrder = append(pendingOrder, tc.ID)
			}
		case event.ToolResultP:
			if _, ok := pending[p.CallID]; !ok {
				break // orphan (e.g. after undo)
			}
			delete(pending, p.CallID)
			msgs = append(msgs, toolMessage(p, opt.Media)...)
		case event.CompactedP:
			closePending()
			keep := msgs[:0:0]
			if n, ok := after[p.ThroughSeq]; ok && n <= len(msgs) {
				keep = append(keep, msgs[n:]...)
			}
			msgs = append([]basalt.Message{{Role: basalt.RoleUser,
				Text: fmt.Sprintf("<%s>\n%s\n</%s>", HandoffTag, p.Summary, HandoffTag)}}, keep...)
			// seq→count offsets before the compaction are now meaningless
			after = map[int64]int{}
		case event.UndoneP:
			pending, pendingOrder = map[string]string{}, nil
			if n, ok := after[p.ToSeq]; ok && n <= len(msgs) {
				msgs = msgs[:n]
			}
		}
		if e.Seq > 0 {
			after[e.Seq] = len(msgs)
		}
	}
	closePending()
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
