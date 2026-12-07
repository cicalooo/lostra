package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"lostra/internal/config"
	"lostra/internal/testutil/fakebasalt"
)

func idleSup(t *testing.T, srv *fakebasalt.Server, idle time.Duration) (*Supervisor, func() []Phase) {
	t.Helper()
	p := config.EngineProfile{Name: "t", URL: srv.URL, Model: "fake-model", Launch: config.LaunchNever,
		StartupTimeout: config.Duration(5 * time.Second), IdleSleep: config.Duration(idle)}
	s, err := New(p, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var phases []Phase
	s.OnStatus = func(st Status) { mu.Lock(); phases = append(phases, st.Phase); mu.Unlock() }
	return s, func() []Phase { mu.Lock(); defer mu.Unlock(); return append([]Phase(nil), phases...) }
}

func TestIdleParkAndWake(t *testing.T) {
	srv := fakebasalt.New()
	defer srv.Close()
	s, phases := idleSup(t, srv, 150*time.Millisecond)
	if _, err := s.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var busy sync.Mutex
	isBusy := false
	go s.WatchIdle(ctx, func() bool { busy.Lock(); defer busy.Unlock(); return isBusy })

	// not owned: never parked
	time.Sleep(500 * time.Millisecond)
	if s.Parked() {
		t.Fatal("parked a server lostra does not own")
	}
	s.mu.Lock()
	s.owned = true
	s.mu.Unlock()
	// busy keeps it awake
	busy.Lock()
	isBusy = true
	busy.Unlock()
	time.Sleep(500 * time.Millisecond)
	if s.Parked() {
		t.Fatal("parked while busy")
	}
	busy.Lock()
	isBusy = false
	busy.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for !s.Parked() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !s.Parked() || !srv.Asleep.Load() {
		t.Fatal("did not park when idle")
	}
	if err := s.EnsureAwake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Parked() || srv.Asleep.Load() || srv.WakeCalls.Load() != 1 {
		t.Fatalf("wake: parked=%v asleep=%v calls=%d", s.Parked(), srv.Asleep.Load(), srv.WakeCalls.Load())
	}
	// awake: EnsureAwake is a no-op
	_ = s.EnsureAwake(context.Background())
	if srv.WakeCalls.Load() != 1 {
		t.Fatal("woke an awake server")
	}
	ph := phases()
	var saw []Phase
	for _, p := range ph {
		if p == PhaseAsleep || p == PhaseWaking {
			saw = append(saw, p)
		}
	}
	if len(saw) != 2 || saw[0] != PhaseAsleep || saw[1] != PhaseWaking {
		t.Fatalf("phases %v", ph)
	}
}

func TestEnsureWakesParkedServer(t *testing.T) {
	srv := fakebasalt.New()
	defer srv.Close()
	srv.Asleep.Store(true) // left parked by an earlier lostra
	s, _ := idleSup(t, srv, 0)
	if _, err := s.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if srv.Asleep.Load() || s.Parked() {
		t.Fatal("attach left the server asleep")
	}
}

func TestWatchHealthReportsCrash(t *testing.T) {
	srv := fakebasalt.New()
	s, phases := idleSup(t, srv, 0)
	if _, err := s.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.WatchHealth(ctx, 30*time.Millisecond, func() { t.Error("recovered without restart_on_crash") })
	time.Sleep(100 * time.Millisecond)
	srv.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ph := phases()
		if ph[len(ph)-1] == PhaseFailed {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no failure reported: %v", phases())
}
