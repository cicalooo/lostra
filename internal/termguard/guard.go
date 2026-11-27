// Package termguard manages terminal raw-mode, alternate screen, mouse,
// bracketed paste, focus reporting, and unconditional cleanup on normal exit,
// OS signals (SIGINT/SIGTERM), and panics.
package termguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

// Backend abstracts low-level terminal state syscalls so lifecycle and panic
// recovery can be tested deterministically without a real PTY.
type Backend interface {
	IsTerminal(fd uintptr) bool
	GetState(fd uintptr) (*term.State, error)
	MakeRaw(fd uintptr) (*term.State, error)
	Restore(fd uintptr, state *term.State) error
}

type realBackend struct{}

func (realBackend) IsTerminal(fd uintptr) bool { return term.IsTerminal(fd) }
func (realBackend) GetState(fd uintptr) (*term.State, error) {
	return term.GetState(fd)
}
func (realBackend) MakeRaw(fd uintptr) (*term.State, error) {
	return term.MakeRaw(fd)
}
func (realBackend) Restore(fd uintptr, state *term.State) error {
	return term.Restore(fd, state)
}

// Options configures which terminal modes EnterSequence enables.
type Options struct {
	AltScreen      bool
	Mouse          bool
	BracketedPaste bool
	ReportFocus    bool
	Backend        Backend
	SignalChan     <-chan os.Signal // Optional override for testing signal handling.
}

// DefaultOptions returns standard full-screen interactive TUI terminal modes.
func DefaultOptions() Options {
	return Options{
		AltScreen:      true,
		Mouse:          true,
		BracketedPaste: true,
		ReportFocus:    true,
	}
}

// PanicError wraps a recovered panic value after terminal state has been restored.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("termguard: panic recovered: %v", e.Value)
}

// SignalError reports termination via an OS signal after terminal restoration.
type SignalError struct {
	Signal os.Signal
}

func (e *SignalError) Error() string {
	return fmt.Sprintf("termguard: terminated by signal %s", e.Signal)
}

// EnterSequence builds the ANSI escape sequence used when entering raw TUI mode.
func EnterSequence(opts Options) string {
	var seq string
	if opts.AltScreen {
		seq += ansi.SetModeAltScreenSaveCursor
	}
	if opts.Mouse {
		seq += ansi.SetModeMouseButtonEvent + ansi.SetModeMouseExtSgr
	}
	if opts.BracketedPaste {
		seq += ansi.SetModeBracketedPaste
	}
	if opts.ReportFocus {
		seq += ansi.SetModeFocusEvent
	}
	return seq
}

// RestoreSequence returns an unconditional ANSI reset sequence that disables
// synchronized output, Kitty keyboard enhancements, mouse tracking, bracketed
// paste, focus reporting, restores text styles and cursor visibility, and exits
// alternate screen.
func RestoreSequence() string {
	return ansi.ResetModeSynchronizedOutput +
		ansi.PopKittyKeyboard(1) +
		ansi.ResetModeMouseAnyEvent +
		ansi.ResetModeMouseButtonEvent +
		ansi.ResetModeMouseNormal +
		ansi.ResetModeMouseExtSgr +
		ansi.ResetModeBracketedPaste +
		ansi.ResetModeFocusEvent +
		ansi.ShowCursor +
		ansi.ResetStyle +
		ansi.ResetModeAltScreenSaveCursor
}

// Guard captures and unconditionally restores terminal state around TUI execution.
type Guard struct {
	fd      uintptr
	out     io.Writer
	errOut  io.Writer
	opts    Options
	backend Backend

	mu         sync.Mutex
	isTTY      bool
	savedState *term.State
	entered    bool
	restored   bool
}

// New creates a Guard bound to fd, writing ANSI sequences to out and panic
// diagnostics to errOut.
func New(fd uintptr, out, errOut io.Writer, opts Options) *Guard {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	backend := opts.Backend
	if backend == nil {
		backend = realBackend{}
	}
	return &Guard{
		fd:      fd,
		out:     out,
		errOut:  errOut,
		opts:    opts,
		backend: backend,
	}
}

// Snapshot captures the terminal's original cooked termios state without
// putting fd into raw mode. Useful when an inner TUI runner (like Bubble Tea v2)
// manages MakeRaw itself while Guard guarantees restoration on panic/signal.
func (g *Guard) Snapshot() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.isTTY = g.backend.IsTerminal(g.fd)
	g.restored = false
	if !g.isTTY {
		return nil
	}
	st, err := g.backend.GetState(g.fd)
	if err != nil {
		return fmt.Errorf("termguard: get terminal state: %w", err)
	}
	g.savedState = st
	g.entered = true
	return nil
}

// Enter captures the original terminal state, switches fd to raw mode, and
// emits EnterSequence. On partial failure, it restores before returning.
func (g *Guard) Enter() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.isTTY = g.backend.IsTerminal(g.fd)
	g.restored = false
	if !g.isTTY {
		return nil
	}

	st, err := g.backend.MakeRaw(g.fd)
	if err != nil {
		return fmt.Errorf("termguard: make raw: %w", err)
	}
	g.savedState = st
	g.entered = true

	if seq := EnterSequence(g.opts); seq != "" {
		if _, err := io.WriteString(g.out, seq); err != nil {
			_ = g.restoreLocked()
			return fmt.Errorf("termguard: write enter sequence: %w", err)
		}
	}
	return nil
}

// Restore unconditionally restores ANSI terminal modes and saved termios state.
// Safe and idempotent to call multiple times from defer, signal handlers, and
// panic recovery hooks.
func (g *Guard) Restore() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.restoreLocked()
}

func (g *Guard) restoreLocked() error {
	if !g.isTTY || !g.entered || g.restored {
		return nil
	}
	g.restored = true

	var errs []error
	if _, err := io.WriteString(g.out, RestoreSequence()); err != nil {
		errs = append(errs, fmt.Errorf("termguard: write restore sequence: %w", err))
	}
	if g.savedState != nil {
		if err := g.backend.Restore(g.fd, g.savedState); err != nil {
			errs = append(errs, fmt.Errorf("termguard: restore termios: %w", err))
		}
	}
	return errors.Join(errs...)
}

// RunProtected snapshots the terminal without calling MakeRaw itself, installs
// SIGINT/SIGTERM handlers, runs fn, and guarantees terminal restoration before
// reporting panics or signals.
func (g *Guard) RunProtected(ctx context.Context, fn func(context.Context) error) error {
	if err := g.Snapshot(); err != nil {
		return err
	}
	return g.runWithGuards(ctx, fn)
}

// RunRaw puts the terminal into raw mode + EnterSequence, installs SIGINT/SIGTERM
// handlers, runs fn, and unconditionally restores the terminal on exit, signal,
// or panic.
func (g *Guard) RunRaw(ctx context.Context, fn func(context.Context) error) error {
	if err := g.Enter(); err != nil {
		return err
	}
	return g.runWithGuards(ctx, fn)
}

func (g *Guard) runWithGuards(ctx context.Context, fn func(context.Context) error) (runErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var sigMu sync.Mutex
	var caughtSig os.Signal

	var sigCh <-chan os.Signal
	var ownedSigCh chan os.Signal
	if g.opts.SignalChan != nil {
		sigCh = g.opts.SignalChan
	} else {
		ownedSigCh = make(chan os.Signal, 2)
		signal.Notify(ownedSigCh, syscall.SIGINT, syscall.SIGTERM)
		sigCh = ownedSigCh
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case s, ok := <-sigCh:
			if !ok {
				return
			}
			sigMu.Lock()
			caughtSig = s
			sigMu.Unlock()
			cancel()
			_ = g.Restore()
		case <-stopWatch:
		}
	}()

	defer func() {
		close(stopWatch)
		if ownedSigCh != nil {
			signal.Stop(ownedSigCh)
		}
		<-watchDone

		if r := recover(); r != nil {
			stack := debug.Stack()
			_ = g.Restore()
			_, _ = fmt.Fprintf(g.errOut, "\npanic: %v\n%s\n", r, stack)
			runErr = &PanicError{Value: r, Stack: stack}
			return
		}

		restoreErr := g.Restore()
		sigMu.Lock()
		sig := caughtSig
		sigMu.Unlock()

		if sig != nil && runErr == nil {
			runErr = &SignalError{Signal: sig}
		}
		if restoreErr != nil {
			runErr = errors.Join(runErr, restoreErr)
		}
	}()

	return fn(runCtx)
}
