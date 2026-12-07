package bus

import (
	"path/filepath"
	"testing"

	"lostra/internal/event"
)

func TestPersistAndCoalesce(t *testing.T) {
	st, err := event.Open(filepath.Join(t.TempDir(), "e.ndjson"), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := New(st, "s1")
	sub := b.Subscribe()
	for _, txt := range []string{"a", "b", "c"} {
		b.Emit("t", event.Delta, event.DeltaP{Kind: "content", Text: txt})
	}
	b.Emit("t", event.Delta, event.DeltaP{Kind: "reasoning", Text: "r"})
	e, _ := b.Emit("t", event.Notice, event.NoticeP{Text: "n"})
	if e.Seq != 1 {
		t.Fatalf("seq %d", e.Seq)
	}
	q := sub.Drain()
	if len(q) != 3 {
		t.Fatalf("want 3 queued (merged content, reasoning, notice), got %d", len(q))
	}
	if p := q[0].Typed().(event.DeltaP); p.Text != "abc" {
		t.Fatalf("merged %q", p.Text)
	}
	if got := st.Events(); len(got) != 1 || got[0].Type != event.Notice {
		t.Fatalf("persisted %+v", got)
	}
	st.Close()
	back, err := event.ReadFile(filepath.Join(filepath.Dir(st.Path()), "e.ndjson"), nil)
	if err != nil || len(back) != 1 {
		t.Fatalf("reread %v %v", back, err)
	}
	b.Unsubscribe(sub)
	if sub.Next() != nil {
		t.Fatal("closed sub returned events")
	}
}
