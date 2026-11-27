package termguard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

type fakeBackend struct {
	mu           sync.Mutex
	isTTY        bool
	state        *term.State
	makeRawCalls int
	getCalls     int
	restoreCalls int
	lastRestored *term.State
	onRestore    func()
}

func (f *fakeBackend) IsTerminal(uintptr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isTTY
}

func (f *fakeBackend) GetState(uintptr) (*term.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	return f.state, nil
}

func (f *fakeBackend) MakeRaw(uintptr) (*term.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.makeRawCalls++
	return f.state, nil
}

func (f *fakeBackend) Restore(_ uintptr, st *term.State) error {
	f.mu.Lock()
	f.restoreCalls++
	f.lastRestored = st
	cb := f.onRestore
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return nil
}

func TestRunRawNormalExitAndIdempotency(t *testing.T) {
	saved := &term.State{}
	fb := &fakeBackend{isTTY: true, state: saved}
	var out, errOut bytes.Buffer

	opts := DefaultOptions()
	opts.Backend = fb
	g := New(0, &out, &errOut, opts)

	err := g.RunRaw(context.Background(), func(context.Context) error {
		return nil
	})
	if err != nil {
		t.Fatalf("RunRaw: %v", err)
	}
	// Calling Restore again must be a no-op.
	if err := g.Restore(); err != nil {
		t.Fatalf("second Restore: %v", err)
	}

	if fb.makeRawCalls != 1 || fb.restoreCalls != 1 || fb.lastRestored != saved {
		t.Fatalf("unexpected backend calls: makeRaw=%d restore=%d", fb.makeRawCalls, fb.restoreCalls)
	}
	got := out.String()
	if !strings.Contains(got, ansi.SetModeAltScreenSaveCursor) {
		t.Fatalf("missing enter altscreen sequence in %q", got)
	}
	if !strings.Contains(got, ansi.ResetModeAltScreenSaveCursor) || !strings.Contains(got, ansi.ShowCursor) {
		t.Fatalf("missing restore sequence in %q", got)
	}
}

func TestRunRawPanicRestoresBeforeWritingPanicOutput(t *testing.T) {
	saved := &term.State{}
	var out, errOut bytes.Buffer
	var errOutLenAtRestore int

	fb := &fakeBackend{
		isTTY: true,
		state: saved,
		onRestore: func() {
			errOutLenAtRestore = errOut.Len()
		},
	}

	opts := DefaultOptions()
	opts.Backend = fb
	g := New(0, &out, &errOut, opts)

	err := g.RunRaw(context.Background(), func(context.Context) error {
		panic("boom-tui-crash")
	})
	var pErr *PanicError
	if !errors.As(err, &pErr) {
		t.Fatalf("expected *PanicError, got %v", err)
	}
	if fb.restoreCalls != 1 {
		t.Fatalf("expected 1 restore call on panic, got %d", fb.restoreCalls)
	}
	if errOutLenAtRestore != 0 {
		t.Fatalf("panic text was written before terminal restore (len=%d)", errOutLenAtRestore)
	}
	if !strings.Contains(errOut.String(), "boom-tui-crash") {
		t.Fatalf("expected panic message in errOut, got %q", errOut.String())
	}
	if !strings.Contains(out.String(), ansi.ResetModeAltScreenSaveCursor) {
		t.Fatalf("missing alt-screen exit in out: %q", out.String())
	}
}

func TestRunProtectedSignalCancellationAndRestore(t *testing.T) {
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			saved := &term.State{}
			fb := &fakeBackend{isTTY: true, state: saved}
			sigCh := make(chan os.Signal, 1)
			var out, errOut bytes.Buffer

			opts := DefaultOptions()
			opts.Backend = fb
			opts.SignalChan = sigCh
			g := New(0, &out, &errOut, opts)

			err := g.RunProtected(context.Background(), func(ctx context.Context) error {
				sigCh <- sig
				<-ctx.Done()
				return nil
			})

			var sErr *SignalError
			if !errors.As(err, &sErr) || sErr.Signal != sig {
				t.Fatalf("expected *SignalError(%s), got %v", sig, err)
			}
			if fb.getCalls != 1 || fb.makeRawCalls != 0 || fb.restoreCalls != 1 {
				t.Fatalf("unexpected RunProtected backend counts: get=%d makeRaw=%d restore=%d",
					fb.getCalls, fb.makeRawCalls, fb.restoreCalls)
			}
			if !strings.Contains(out.String(), ansi.ResetModeAltScreenSaveCursor) {
				t.Fatalf("expected restore sequence on signal, got %q", out.String())
			}
		})
	}
}

func TestNonTTYFallback(t *testing.T) {
	fb := &fakeBackend{isTTY: false}
	var out, errOut bytes.Buffer
	opts := DefaultOptions()
	opts.Backend = fb

	g := New(0, &out, &errOut, opts)
	if err := g.RunRaw(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("RunRaw non-TTY: %v", err)
	}
	if fb.makeRawCalls != 0 || fb.restoreCalls != 0 || out.Len() != 0 {
		t.Fatalf("expected no terminal syscalls/writes for non-TTY, got makeRaw=%d restore=%d out=%q",
			fb.makeRawCalls, fb.restoreCalls, out.String())
	}
}
