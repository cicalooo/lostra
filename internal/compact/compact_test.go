package compact

import (
	"strings"
	"testing"

	"lostra/internal/event"
)

func seqEvents(types ...event.Type) []event.Envelope {
	var out []event.Envelope
	for i, tp := range types {
		var p any = event.NoticeP{}
		switch tp {
		case event.UserMessage:
			p = event.UserMessageP{Text: "u"}
		case event.ToolResult:
			p = event.ToolResultP{Name: "edit", Paths: []string{"a.go"}, Output: "applied"}
		case event.Compacted:
			p = event.CompactedP{Summary: "old"}
		}
		e := event.New("s", "", tp, p)
		e.Seq = int64(i + 1)
		out = append(out, e)
	}
	return out
}

func TestBoundary(t *testing.T) {
	U, A, R := event.UserMessage, event.AssistantMessage, event.ToolResult
	evs := seqEvents(U, A, R, A, U, A, U, A)
	if s, ok := Boundary(evs, 2); !ok || s != 4 {
		t.Fatalf("keep 2: %d %v", s, ok)
	}
	if s, ok := Boundary(evs, 0); !ok || s != 8 {
		t.Fatalf("keep 0: %d %v", s, ok)
	}
	if _, ok := Boundary(evs, 3); ok {
		t.Fatal("keep 3 of 3 turns: nothing to compact")
	}
	// only events after the last compaction count
	evs = seqEvents(U, A, event.Compacted, U, A, U, A)
	if s, ok := Boundary(evs, 1); !ok || s != 5 {
		t.Fatalf("after compaction: %d %v", s, ok)
	}
}

func TestHandoff(t *testing.T) {
	evs := seqEvents(event.UserMessage, event.AssistantMessage, event.ToolResult)
	h := Handoff(evs, 3)
	if !strings.Contains(h, "## Goal") || !strings.Contains(h, "a.go") || !strings.Contains(h, "edit") {
		t.Fatal(h)
	}
}
