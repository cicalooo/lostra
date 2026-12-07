package engine

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// WatchHealth polls the server and reports when it goes away and when it
// comes back. When an owned server dies and Profile.RestartOnCrash is set it
// is relaunched, and recovered (if non-nil) runs once it serves again.
// Returns when ctx ends.
func (s *Supervisor) WatchHealth(ctx context.Context, every time.Duration, recovered func()) {
	if every <= 0 {
		every = 3 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	fails, down := 0, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		exited := s.exited
		s.mu.Unlock()
		dead := false
		if exited != nil {
			select {
			case <-exited:
				dead = true
			default:
			}
		}
		if !dead {
			hctx, cancel := context.WithTimeout(ctx, every)
			_, err := s.Client.Health(hctx)
			cancel()
			if err == nil {
				if down {
					down = false
					s.report(Status{Phase: PhaseReady, Message: "engine reachable again", Percent: -1})
				}
				fails = 0
				continue
			}
			fails++
			if fails < 2 {
				continue
			}
		}
		if down {
			continue
		}
		down = true
		msg := "engine went away"
		s.mu.Lock()
		if dead && s.exitErr != nil {
			msg = fmt.Sprintf("basalt exited (%v)", s.exitErr)
		}
		owned := s.owned
		s.mu.Unlock()
		tail := strings.TrimSpace(s.LogTail(8))
		if tail != "" {
			msg += "; log tail:\n" + tail
		}
		if !(owned && s.Profile.RestartOnCrash) {
			s.report(Status{Phase: PhaseFailed, Message: msg + "\n/engine restart relaunches it; /retry re-runs the failed turn", Percent: -1})
			continue
		}
		s.report(Status{Phase: PhaseFailed, Message: msg + "\nrestarting (restart_on_crash)…", Percent: -1})
		if err := s.Restart(ctx); err != nil {
			s.report(Status{Phase: PhaseFailed, Message: "restart failed: " + err.Error(), Percent: -1})
			continue
		}
		down, fails = false, 0
		if recovered != nil {
			recovered()
		}
	}
}

// Restart stops the server if it still runs (owned only) and starts or
// re-attaches per the profile, waiting until the model is loaded.
func (s *Supervisor) Restart(ctx context.Context) error {
	s.mu.Lock()
	exited, owned := s.exited, s.owned
	s.mu.Unlock()
	alive := owned
	if exited != nil {
		select {
		case <-exited:
			alive = false
		default:
		}
	}
	if alive {
		if err := s.Stop(ctx); err != nil {
			return err
		}
	} else {
		s.mu.Lock()
		s.cmd, s.exited, s.parked = nil, nil, false
		s.mu.Unlock()
	}
	_, err := s.Ensure(ctx)
	return err
}
