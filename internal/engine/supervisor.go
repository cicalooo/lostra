package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/config"
)

// Phase is a supervisor lifecycle step.
type Phase string

// Lifecycle phases.
const (
	PhaseProbing   Phase = "probing"
	PhaseLaunching Phase = "launching"
	PhaseLoading   Phase = "loading"
	PhaseReady     Phase = "ready"
	PhaseFailed    Phase = "failed"
	PhaseStopping  Phase = "stopping"
	PhaseStopped   Phase = "stopped"
)

// Status is a progress report from the supervisor.
type Status struct {
	Phase   Phase
	Message string
	Percent float64 // load percent, -1 if unknown
	LogLine string  // latest "[server]" line, if any
	Owned   bool    // lostra started this server
}

// Supervisor attaches to or launches one Basalt server.
type Supervisor struct {
	Profile config.EngineProfile
	Client  *basalt.Client
	// StateDir holds the engine log and pid file.
	StateDir string
	// OnStatus receives progress (may be nil). Called from supervisor goroutines.
	OnStatus func(Status)

	mu      sync.Mutex
	cmd     *exec.Cmd
	exited  chan struct{}
	exitErr error
	owned   bool
	model   basalt.Model

	// idle parking (see idle.go)
	parked     bool
	lastActive time.Time
	wakeMu     sync.Mutex
}

// New builds a supervisor for profile p.
func New(p config.EngineProfile, stateDir string) (*Supervisor, error) {
	c := basalt.New(p.URL)
	c.StallTimeout = p.StallTimeout.D()
	key, err := p.APIKey()
	if err != nil {
		return nil, fmt.Errorf("engine %s api key: %w", p.Name, err)
	}
	c.APIKey = key
	return &Supervisor{Profile: p, Client: c, StateDir: stateDir}, nil
}

// LogPath is where a launched server's output goes.
func (s *Supervisor) LogPath() string {
	return filepath.Join(s.StateDir, "engines", s.Profile.Name+".log")
}

func (s *Supervisor) pidPath() string {
	return filepath.Join(s.StateDir, "engines", s.Profile.Name+".pid")
}

func (s *Supervisor) report(st Status) {
	s.mu.Lock()
	st.Owned = s.owned
	s.mu.Unlock()
	if s.OnStatus != nil {
		s.OnStatus(st)
	}
}

// Model returns the served model after Ensure succeeded.
func (s *Supervisor) Model() basalt.Model {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// Owned reports whether lostra launched the running server (this process or an earlier one via pid file).
func (s *Supervisor) Owned() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owned
}

// Ensure attaches to a running server or launches one per the profile, and
// waits until the model reports loaded.
func (s *Supervisor) Ensure(ctx context.Context) (basalt.Model, error) {
	p := s.Profile
	ctx, cancel := context.WithTimeout(ctx, p.StartupTimeout.D())
	defer cancel()

	s.report(Status{Phase: PhaseProbing, Message: "probing " + p.URL, Percent: -1})
	_, err := s.Client.Health(ctx)
	up := err == nil
	if !up {
		switch p.Launch {
		case config.LaunchNever:
			return s.fail(fmt.Errorf("no Basalt server at %s (launch: never): %w", p.URL, err))
		case config.LaunchAttach:
			s.report(Status{Phase: PhaseProbing, Message: "waiting for a server at " + p.URL, Percent: -1})
		case config.LaunchAuto:
			if err := s.launch(); err != nil {
				return s.fail(err)
			}
		}
	} else {
		if pid := s.readPid(); pid > 0 {
			s.mu.Lock()
			s.owned = true
			s.mu.Unlock()
		}
		// a server left parked (external sleep) never loads on its own
		if st, err := s.Client.Status(ctx); err == nil && st.Asleep {
			s.mu.Lock()
			s.parked = true
			s.mu.Unlock()
			if err := s.EnsureAwake(ctx); err != nil {
				return s.fail(err)
			}
		}
	}
	m, err := s.waitLoaded(ctx)
	if err != nil {
		return s.fail(err)
	}
	s.mu.Lock()
	s.model = m
	s.mu.Unlock()
	s.report(Status{Phase: PhaseReady, Message: fmt.Sprintf("%s ready · ctx %d · %s", m.ID, m.MaxModelLen,
		strings.Join(m.Architecture.InputModalities, "+")), Percent: 100})
	return m, nil
}

func (s *Supervisor) fail(err error) (basalt.Model, error) {
	s.report(Status{Phase: PhaseFailed, Message: err.Error(), Percent: -1})
	return basalt.Model{}, err
}

// CheckPack verifies the configured pack against the profile's build.
func (s *Supervisor) CheckPack() (PackReport, string, error) {
	b, err := LookupBuild(s.Profile.Build)
	if err != nil {
		return PackReport{}, "", err
	}
	sc, err := s.Profile.ReadServeConfig()
	if err != nil {
		return PackReport{}, "", err
	}
	path := s.Profile.PackPath(sc)
	if path == "" {
		return PackReport{}, "", fmt.Errorf("model %q not in %s", s.Profile.Model, s.Profile.Config)
	}
	h, err := basalt.ReadPackHeader(path)
	if err != nil {
		return PackReport{}, path, err
	}
	return b.CheckPack(h), path, nil
}

func (s *Supervisor) launch() error {
	p := s.Profile
	if _, err := os.Stat(p.Binary()); err != nil {
		return fmt.Errorf("basalt launcher: %w", err)
	}
	rep, pack, err := s.CheckPack()
	if err != nil {
		return fmt.Errorf("pack check: %w", err)
	}
	if !rep.Compatible {
		return fmt.Errorf("pack %s is not compatible with build %s: %s", pack, p.Build, strings.Join(rep.Reasons, "; "))
	}
	if err := os.MkdirAll(filepath.Dir(s.LogPath()), 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(s.LogPath(), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	args := append([]string{"serve", "--config", p.Config}, p.ExtraArgs...)
	cmd := exec.Command(p.Binary(), args...)
	cmd.Dir = p.Root
	// The server writes straight to the log file, so it keeps running if lostra
	// exits (stop_on_exit: false) and nothing blocks on a pipe.
	cmd.Stdout, cmd.Stderr = logf, logf
	// Its own process group: terminal Ctrl+C reaches lostra, not the server.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.report(Status{Phase: PhaseLaunching, Message: p.Binary() + " " + strings.Join(args, " "), Percent: -1})
	if err := cmd.Start(); err != nil {
		logf.Close()
		return fmt.Errorf("start basalt: %w", err)
	}
	logf.Close()
	_ = os.WriteFile(s.pidPath(), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	exited := make(chan struct{})
	s.mu.Lock()
	s.cmd, s.owned, s.exited = cmd, true, exited
	s.mu.Unlock()
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.exitErr = err
		s.mu.Unlock()
		_ = os.Remove(s.pidPath())
		close(exited)
	}()
	go s.tailLog(exited)
	return nil
}

// tailLog follows the server log and reports "[server]" lines until exit.
func (s *Supervisor) tailLog(done <-chan struct{}) {
	f, err := os.Open(s.LogPath())
	if err != nil {
		return
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	var partial string
	for {
		line, err := rd.ReadString('\n')
		partial += line
		if err == nil {
			if l := strings.TrimSpace(partial); strings.HasPrefix(l, "[server]") {
				s.report(Status{Phase: PhaseLoading, Message: describeServerLine(l), Percent: -1, LogLine: l})
			}
			partial = ""
			continue
		}
		if err != io.EOF {
			return
		}
		select {
		case <-done:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// describeServerLine turns "[server] loaded   19.7GiB 28.7s" into "loaded 19.7GiB 28.7s".
func describeServerLine(l string) string {
	return strings.Join(strings.Fields(strings.TrimPrefix(l, "[server]")), " ")
}

func (s *Supervisor) waitLoaded(ctx context.Context) (basalt.Model, error) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	lastPct := -2.0
	for {
		s.mu.Lock()
		exited := s.exited
		s.mu.Unlock()
		if exited != nil {
			select {
			case <-exited:
				s.mu.Lock()
				exitErr := s.exitErr
				s.mu.Unlock()
				return basalt.Model{}, fmt.Errorf("basalt exited during startup (%v); log tail:\n%s", exitErr, s.LogTail(20))
			default:
			}
		}
		h, herr := s.Client.Health(ctx)
		if herr == nil && h.Status == "ok" {
			m, err := s.Client.FindModel(ctx, s.Profile.Model)
			if err == nil && m.Loaded() {
				return m, nil
			}
			if errors.Is(err, basalt.ErrNotFound) && !h.Loading {
				return basalt.Model{}, err
			}
			pct := -1.0
			if h.Percent != nil {
				pct = *h.Percent
			}
			if pct != lastPct {
				s.report(Status{Phase: PhaseLoading, Message: "loading weights", Percent: pct})
				lastPct = pct
			}
		}
		select {
		case <-ctx.Done():
			return basalt.Model{}, fmt.Errorf("model not loaded within %s: %w", s.Profile.StartupTimeout.D(), ctx.Err())
		case <-tick.C:
		}
	}
}

// Stop ends a server lostra owns: SIGTERM, then a second SIGTERM (Basalt
// kills its engine on the second signal), then SIGKILL to the group.
func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	cmd, exited, owned := s.cmd, s.exited, s.owned
	s.mu.Unlock()
	if !owned {
		return errors.New("server was not started by lostra; stop it where it was started")
	}
	var pid int
	if cmd != nil {
		pid = cmd.Process.Pid
	} else {
		pid = s.readPid()
	}
	if pid <= 0 {
		return errors.New("no pid for owned server")
	}
	s.report(Status{Phase: PhaseStopping, Message: fmt.Sprintf("stopping basalt (pid %d)", pid), Percent: -1})
	wait := func(d time.Duration) bool {
		deadline := time.After(d)
		for {
			if exited != nil {
				select {
				case <-exited:
					return true
				default:
				}
			} else if syscall.Kill(pid, 0) != nil {
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case <-deadline:
				return false
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	if !wait(30 * time.Second) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		if !wait(15 * time.Second) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			wait(5 * time.Second)
		}
	}
	_ = os.Remove(s.pidPath())
	s.mu.Lock()
	s.owned, s.cmd, s.exited = false, nil, nil
	s.mu.Unlock()
	s.report(Status{Phase: PhaseStopped, Message: "basalt stopped", Percent: -1})
	return nil
}

// StopIfConfigured stops an owned server when the profile asks for it.
func (s *Supervisor) StopIfConfigured(ctx context.Context) error {
	if !s.Profile.StopOnExit || !s.Owned() {
		return nil
	}
	return s.Stop(ctx)
}

// readPid returns the recorded pid of a server an earlier lostra launched, if still alive.
func (s *Supervisor) readPid() int {
	b, err := os.ReadFile(s.pidPath())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 || syscall.Kill(pid, 0) != nil {
		_ = os.Remove(s.pidPath())
		return 0
	}
	return pid
}

// LogTail returns the last n lines of the server log.
func (s *Supervisor) LogTail(n int) string {
	b, err := os.ReadFile(s.LogPath())
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
