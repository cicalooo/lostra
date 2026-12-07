package event

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/crypto"
)

func TestStoreRoundTripTornAndSealed(t *testing.T) {
	dir := t.TempDir()
	key, _ := crypto.Generate(filepath.Join(dir, "k"))
	for _, sealer := range []Sealer{nil, key} {
		path := filepath.Join(dir, "e.ndjson")
		os.Remove(path)
		s, err := Open(path, sealer)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := s.Append(New("s", "t1", UserMessage, UserMessageP{Text: "secret words"}))
		b, _ := s.Append(New("s", "t1", Notice, NoticeP{Text: "n"}))
		if a.Seq != 1 || b.Seq != 2 || s.LastSeq() != 2 {
			t.Fatalf("seq %d %d", a.Seq, b.Seq)
		}
		s.Close()
		// torn tail after a crash
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(`{"v":1,"seq":3,"ty`)
		f.Close()
		evs, err := ReadFile(path, sealer)
		if err != nil || len(evs) != 2 {
			t.Fatalf("sealer=%v: %d %v", sealer != nil, len(evs), err)
		}
		if p, ok := evs[0].Typed().(UserMessageP); !ok || p.Text != "secret words" {
			t.Fatalf("%+v", evs[0].Typed())
		}
		raw, _ := os.ReadFile(path)
		if sealer != nil {
			if strings.Contains(string(raw), "secret") {
				t.Fatal("plaintext on disk")
			}
			if _, err := ReadFile(path, nil); err == nil {
				t.Fatal("sealed log read without key")
			}
		}
		// reopening continues the sequence
		s, _ = Open(path, sealer)
		c, _ := s.Append(New("s", "t2", Notice, NoticeP{Text: "again"}))
		s.Close()
		if c.Seq != 3 {
			t.Fatalf("reopen seq %d", c.Seq)
		}
	}
}
