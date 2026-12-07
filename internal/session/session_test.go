package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/basalt"
	"lostra/internal/crypto"
	"lostra/internal/event"
	"lostra/internal/history"
)

func TestCreateResumeForkEncrypted(t *testing.T) {
	state := t.TempDir()
	key, err := crypto.Generate(filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(state, "/work/proj", key)
	s, err := m.Create(event.SessionStartedP{Engine: "e", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	att, err := s.SaveMedia("red.png", "image/png", []byte("PNGDATA"))
	if err != nil {
		t.Fatal(err)
	}
	add := func(tp event.Type, p any) int64 {
		e, err := s.Store.Append(event.New(s.ID, "t1", tp, p))
		if err != nil {
			t.Fatal(err)
		}
		return e.Seq
	}
	add(event.UserMessage, event.UserMessageP{Text: "look", Attachments: []event.Attachment{att}})
	mid := add(event.AssistantMessage, event.AssistantMessageP{ToolCalls: []basalt.ToolCall{{ID: "c1", Type: "function",
		Function: basalt.FunctionCall{Name: "read", Arguments: `{"path":"a"}`}}}})
	add(event.ToolResult, event.ToolResultP{CallID: "c1", Name: "read", Output: "SECRET-CONTENT"})
	add(event.AssistantMessage, event.AssistantMessageP{Text: "done"})
	s.UpdateMeta(func(m *Meta) { m.Title = "my title" })
	s.Close()

	raw, _ := os.ReadFile(filepath.Join(s.Dir, "events.ndjson"))
	if strings.Contains(string(raw), "SECRET-CONTENT") {
		t.Fatal("event log not encrypted")
	}

	r, err := m.Open(s.ID[:12])
	if err != nil {
		t.Fatal(err)
	}
	msgs := history.Project(r.Store.Events(), history.Options{Media: r.LoadMedia})
	if len(msgs) != 4 || msgs[2].Role != "tool" || msgs[2].Text != "SECRET-CONTENT" || len(msgs[0].Parts) != 3 || msgs[0].Parts[2].ImageURL == nil {
		t.Fatalf("resumed history wrong: %+v", msgs)
	}
	if r.Meta().Title != "my title" {
		t.Fatalf("meta %+v", r.Meta())
	}

	f, err := m.Fork(r, mid)
	if err != nil {
		t.Fatal(err)
	}
	fm := history.Project(f.Store.Events(), history.Options{})
	// fork at the tool-call step: the dangling call gets a synthetic result
	if len(fm) != 3 || fm[2].Role != "tool" || !strings.Contains(fm[2].Text, "interrupted") {
		t.Fatalf("fork history: %+v", fm)
	}
	list, _ := m.List()
	if len(list) != 2 || list[0].Parent != s.ID {
		t.Fatalf("list %+v", list)
	}

	// without the key, events cannot be read
	nm := NewManager(state, "/work/proj", nil)
	if _, err := nm.Open(s.ID); err == nil {
		t.Fatal("opened encrypted session without key")
	}
}
