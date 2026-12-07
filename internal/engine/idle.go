package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Idle parking phases.
const (
	PhaseAsleep Phase = "asleep"
	PhaseWaking Phase = "waking"
)

// ErrSleepUnsupported means the engine cannot park its model.
var ErrSleepUnsupported = errors.New("this engine cannot sleep (unsupported)")

// Touch records activity (a turn, a keypress) for the idle timer.
func (s *Supervisor) Touch() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

// Parked reports whether lostra put the engine to sleep.
func (s *Supervisor) Parked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parked
}

// Park puts the model to sleep: its state stays in host RAM and VRAM is
// freed. Basalt holds an external sleep until POST /wake.
func (s *Supervisor) Park(ctx context.Context) error {
	if err := s.Client.Sleep(ctx); err != nil {
		if strings.Contains(err.Error(), "unsupported") || strings.Contains(err.Error(), " 501") {
			return ErrSleepUnsupported
		}
		return err
	}
	s.mu.Lock()
	s.parked = true
	s.mu.Unlock()
	s.report(Status{Phase: PhaseAsleep, Message: "model parked in RAM, VRAM freed; it wakes when you type", Percent: -1})
	return nil
}

// EnsureAwake wakes a parked engine and waits until the model serves again.
// It is cheap when awake (one status probe) and safe to call concurrently.
func (s *Supervisor) EnsureAwake(ctx context.Context) error {
	s.Touch()
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	parked := s.Parked()
	if !parked {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		st, err := s.Client.Status(pctx)
		cancel()
		if err != nil || !st.Asleep {
			return nil // awake, or unknown: let the request speak for itself
		}
	}
	start := time.Now()
	s.report(Status{Phase: PhaseWaking, Message: "waking the model", Percent: -1})
	if err := s.Client.Wake(ctx); err != nil {
		return fmt.Errorf("wake: %w", err)
	}
	deadline := time.Now().Add(s.Profile.StartupTimeout.D())
	for {
		st, err := s.Client.Status(ctx)
		if err == nil && st.Loaded && !st.Asleep {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the model did not wake in time")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	s.mu.Lock()
	s.parked = false
	s.lastActive = time.Now()
	s.mu.Unlock()
	s.report(Status{Phase: PhaseReady, Message: fmt.Sprintf("awake in %.1fs", time.Since(start).Seconds()), Percent: -1})
	return nil
}

// WatchIdle parks the engine after Profile.IdleSleep without activity while
// busy() is false. Only servers lostra started are parked: others may have
// clients lostra knows nothing about. Returns when ctx ends.
func (s *Supervisor) WatchIdle(ctx context.Context, busy func() bool) {
	idle := s.Profile.IdleSleep.D()
	if idle <= 0 {
		return
	}
	s.Touch()
	tick := min(30*time.Second, max(time.Second, idle/4))
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if busy() {
			s.Touch()
			continue
		}
		s.mu.Lock()
		due := !s.parked && s.owned && time.Since(s.lastActive) >= idle
		s.mu.Unlock()
		if due {
			// "busy" (another client mid-request) just retries next tick
			if err := s.Park(ctx); errors.Is(err, ErrSleepUnsupported) {
				s.report(Status{Phase: "info", Message: "idle_sleep disabled: " + err.Error(), Percent: -1})
				return
			}
		}
	}
}
