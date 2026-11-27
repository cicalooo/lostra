package bus

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"lostra/internal/event"
)

func TestBusRoundTripWithStore(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session.ndjson")
	store, err := event.OpenStore(storePath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	b := New(WithStore(store))
	defer b.Close()

	sub1, err := b.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe 1: %v", err)
	}
	defer sub1.Close()

	sub2, err := b.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe 2: %v", err)
	}
	defer sub2.Close()

	types := []event.Type{
		event.TypeSessionStarted,
		event.TypeUserMsg,
		event.TypeThoughtDelta,
		event.TypeToolCall,
		event.TypeToolResult,
		event.TypeFileDiff,
		event.TypeCheckpoint,
		event.TypeRoleSwitch,
		event.TypeCompaction,
	}

	ctx := context.Background()
	for _, typ := range types {
		env, err := event.NewEnvelope("ses_rt", "trn_1", typ, map[string]string{"kind": string(typ)})
		if err != nil {
			t.Fatalf("NewEnvelope(%s): %v", typ, err)
		}
		committed, err := b.Publish(ctx, env)
		if err != nil {
			t.Fatalf("Publish(%s): %v", typ, err)
		}
		if committed.Seq == 0 {
			t.Fatalf("expected non-zero seq for %s", typ)
		}
	}

	for i, wantType := range types {
		wantSeq := uint64(i + 1)
		e1 := <-sub1.Events()
		e2 := <-sub2.Events()
		if e1.Seq != wantSeq || e1.Type != wantType {
			t.Fatalf("sub1[%d] = (seq=%d, type=%s), want (seq=%d, type=%s)", i, e1.Seq, e1.Type, wantSeq, wantType)
		}
		if e2.Seq != wantSeq || e2.Type != wantType {
			t.Fatalf("sub2[%d] = (seq=%d, type=%s), want (seq=%d, type=%s)", i, e2.Seq, e2.Type, wantSeq, wantType)
		}
	}

	persisted, err := event.ReadAll(storePath)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(persisted) != len(types) {
		t.Fatalf("persisted count = %d, want %d", len(persisted), len(types))
	}
	for i, p := range persisted {
		if p.Seq != uint64(i+1) || p.Type != types[i] {
			t.Fatalf("persisted[%d] = (seq=%d, type=%s), want (seq=%d, type=%s)", i, p.Seq, p.Type, i+1, types[i])
		}
	}
}

func TestBusNonBlockingAndCloseSafety(t *testing.T) {
	b := New()

	subNB, err := b.Subscribe(WithSubBuffer(1), NonBlocking())
	if err != nil {
		t.Fatalf("Subscribe non-blocking: %v", err)
	}

	ctx := context.Background()
	for i := 0; i < 10; i++ {
		env, _ := event.NewEnvelope("ses_nb", "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
			BlockID: "blk_1",
			Delta:   "x",
		})
		if _, err := b.Publish(ctx, env); err != nil {
			t.Fatalf("Publish %d: %v", i, err)
		}
	}

	if subNB.Dropped() != 9 {
		t.Fatalf("Dropped() = %d, want 9", subNB.Dropped())
	}

	// Concurrent publishers while closing must not panic.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			env, _ := event.NewEnvelope("ses_nb", "trn_1", event.TypeTextDelta, map[string]string{"delta": "a"})
			_, _ = b.Publish(ctx, env)
		}()
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	wg.Wait()

	env, _ := event.NewEnvelope("ses_nb", "trn_1", event.TypeUserMsg, event.UserMsgPayload{Text: "after close"})
	if _, err := b.Publish(ctx, env); !errors.Is(err, ErrClosed) {
		t.Fatalf("Publish after close err = %v, want ErrClosed", err)
	}
	if _, err := b.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Subscribe after close err = %v, want ErrClosed", err)
	}
}
