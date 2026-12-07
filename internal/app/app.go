// Package app wires configuration, engine, sessions, tools and front-ends.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"lostra/internal/agent"
	"lostra/internal/basalt"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/crypto"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/gate"
	"lostra/internal/session"
	"lostra/internal/tools"
)

// Options are the CLI choices that affect wiring.
type Options struct {
	Workspace string
	Engine    string // profile override
	Role      string
	Effort    string
	Continue  bool
	SessionID string
	Yes       bool // auto-approve (headless)
	NoLaunch  bool // never start the engine, only attach
}

// Env is the wired application.
type Env struct {
	Opt      Options
	Dirs     config.Dirs
	Cfg      config.Config
	Engines  map[string]config.EngineProfile
	Profile  config.EngineProfile
	Sup      *engine.Supervisor
	Bus      *bus.Bus
	Gate     *gate.Gate
	Registry *tools.Registry
	Sessions *session.Manager
	Key      *crypto.Key
	Ext      *Extensions

	cancelTelemetry context.CancelFunc
}

// Setup loads config and builds everything that does not need the engine.
func Setup(opt Options) (*Env, error) {
	ws := opt.Workspace
	if ws == "" {
		var err error
		if ws, err = os.Getwd(); err != nil {
			return nil, err
		}
	}
	ws, err := filepath.Abs(ws)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(ws); err == nil {
		ws = real
	}
	opt.Workspace = ws
	dirs := config.DefaultDirs()
	cfg, err := config.Load(dirs, ws)
	if err != nil {
		return nil, err
	}
	if opt.Role != "" {
		if _, ok := cfg.Roles[opt.Role]; !ok {
			return nil, fmt.Errorf("unknown role %q", opt.Role)
		}
		cfg.Agent.Role = opt.Role
	}
	engines, err := config.LoadEngines(dirs, ws)
	if err != nil {
		return nil, err
	}
	e := &Env{Opt: opt, Dirs: dirs, Cfg: cfg, Engines: engines}
	if e.Profile, err = e.pickProfile(); err != nil {
		return e, err
	}
	if opt.NoLaunch && e.Profile.Launch == config.LaunchAuto {
		e.Profile.Launch = config.LaunchAttach
	}
	if e.Sup, err = engine.New(e.Profile, dirs.State); err != nil {
		return e, err
	}
	if cfg.Sessions.Encrypt {
		if e.Key, err = crypto.LoadKey(cfg.Sessions.KeyFile); err != nil {
			return e, fmt.Errorf("sessions.encrypt is on but the key cannot be loaded: %w (create one with lostra --gen-key)", err)
		}
	}
	e.Sessions = session.NewManager(cfg.Sessions.Dir, ws, e.Key)
	e.Bus = bus.New(nil, "")
	if e.Gate, err = gate.New(cfg.Permissions); err != nil {
		return e, err
	}
	e.Gate.SetAuto(opt.Yes)
	e.Registry = tools.NewRegistry()
	e.Registry.Add(tools.Core()...)
	e.Registry.Add(tools.Explore{})
	e.Ext = NewExtensions(e)
	e.Ext.RegisterTools()
	e.Sup.OnStatus = func(st engine.Status) {
		e.Bus.Emit("", event.EngineStatus, event.EngineStatusP{Phase: string(st.Phase), Message: st.Message, Percent: st.Percent, Owned: st.Owned})
	}
	return e, nil
}

func (e *Env) pickProfile() (config.EngineProfile, error) {
	name := e.Opt.Engine
	if name == "" {
		name = e.Cfg.Engine
	}
	if name == "" {
		switch len(e.Engines) {
		case 0:
			return config.EngineProfile{}, fmt.Errorf("no engine profile: create %s (see lostra --init-engine)",
				filepath.Join(e.Dirs.Config, "engines", "<name>.yaml"))
		case 1:
			for _, p := range e.Engines {
				return p, nil
			}
		default:
			return config.EngineProfile{}, fmt.Errorf("several engine profiles (%s): set engine: in config.yaml or pass --engine",
				strings.Join(config.EngineNames(e.Engines), ", "))
		}
	}
	p, ok := e.Engines[name]
	if !ok {
		return p, fmt.Errorf("engine profile %q not found (have: %s)", name, strings.Join(config.EngineNames(e.Engines), ", "))
	}
	return p, nil
}

// Boot ensures the engine is up and returns an agent on a new or resumed session.
func (e *Env) Boot(ctx context.Context) (*agent.Agent, error) {
	model, err := e.Sup.Ensure(ctx)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithCancel(context.Background())
	e.cancelTelemetry = cancel
	go e.Sup.Client.WatchState(tctx, func(s basalt.Snapshot) {
		e.Bus.Emit("", event.Telemetry, event.TelemetryP{Snapshot: s})
	})
	sess, err := e.openSession(model)
	if err != nil {
		return nil, err
	}
	e.Ext.Start(ctx)
	ag := agent.New(agent.Deps{Cfg: e.Cfg, Dirs: e.Dirs, Engine: e.Profile.Name, Client: e.Sup.Client, Model: model,
		Sessions: e.Sessions, Registry: e.Registry, Gate: e.Gate, Bus: e.Bus, AfterEdit: e.Ext.AfterEdit,
		BeforeRequest: e.Sup.EnsureAwake}, sess)
	go e.Sup.WatchIdle(tctx, ag.Busy)
	go e.Sup.WatchHealth(tctx, 3*time.Second, func() {
		if ag.LastTurnFailed() {
			_ = ag.Retry(tctx)
		}
	})
	if e.Opt.Effort != "" {
		if _, err := ag.SetEffort(e.Opt.Effort); err != nil {
			return nil, err
		}
	}
	return ag, nil
}

func (e *Env) openSession(model basalt.Model) (*session.Session, error) {
	id := e.Opt.SessionID
	if e.Opt.Continue && id == "" {
		latest, err := e.Sessions.Latest()
		if err != nil {
			return nil, err
		}
		id = latest
	}
	if id != "" {
		return e.Sessions.Open(id)
	}
	return e.Sessions.Create(event.SessionStartedP{Engine: e.Profile.Name, Model: model.ID, Role: e.Cfg.Agent.Role,
		Effort: e.Cfg.Roles[e.Cfg.Agent.Role].Effort, LostraVers: agent.Version})
}

// Shutdown stops background work and, if configured, the engine.
func (e *Env) Shutdown(ctx context.Context) {
	if e.cancelTelemetry != nil {
		e.cancelTelemetry()
	}
	if e.Ext != nil {
		e.Ext.Stop()
	}
	if e.Sup != nil {
		if e.Sup.Parked() && !(e.Profile.StopOnExit && e.Sup.Owned()) {
			// leave the server as we found it: awake for its other clients
			_ = e.Sup.EnsureAwake(ctx)
		}
		if err := e.Sup.StopIfConfigured(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "lostra: stopping engine:", err)
		}
	}
}

// CheckConfig validates configuration, profile, pack and server, printing a report.
func CheckConfig(opt Options, w func(string)) error {
	var problems []error
	ok := func(s string) { w("  ✓ " + s) }
	bad := func(err error) { w("  ✗ " + err.Error()); problems = append(problems, err) }
	warn := func(s string) { w("  ! " + s) }

	dirs := config.DefaultDirs()
	w("lostra " + agent.Version)
	w("config dir: " + dirs.Config)
	w("state dir:  " + dirs.State)
	if _, err := os.Stat(filepath.Join(filepath.Dir(dirs.Config), "config.yaml")); err == nil {
		warn("found " + filepath.Join(filepath.Dir(dirs.Config), "config.yaml") +
			" in another format — it is not read; move MCP servers and web settings to " + filepath.Join(dirs.Config, "config.yaml"))
	}
	e, err := Setup(opt)
	if e == nil {
		bad(err)
		return errors.Join(problems...)
	}
	if len(e.Cfg.Sources) == 0 {
		warn("no config files found; using defaults")
	}
	for _, s := range e.Cfg.Sources {
		ok("config " + s)
	}
	names := config.EngineNames(e.Engines)
	if len(names) == 0 {
		bad(errors.New("no engine profiles in " + filepath.Join(dirs.Config, "engines")))
	}
	if err != nil {
		bad(err)
		return errors.Join(problems...)
	}
	p := e.Profile
	ok(fmt.Sprintf("engine profile %s (%s, build %s, launch %s) → %s", p.Name, p.Path, p.Build, p.Launch, p.URL))
	if b, err := engine.LookupBuild(p.Build); err != nil {
		bad(err)
	} else {
		ok("build " + b.ID + ": " + b.Description)
	}
	if p.Root != "" {
		if _, err := os.Stat(p.Binary()); err != nil {
			bad(fmt.Errorf("launcher %s: %w", p.Binary(), err))
		} else {
			ok("launcher " + p.Binary())
		}
		if _, err := os.Stat(filepath.Join(p.Root, ".venv", "bin", "python")); err != nil {
			warn("no .venv under " + p.Root + " (basalt serve needs Python 3.12+ with its requirements)")
		}
	}
	if p.Config != "" {
		rep, pack, err := e.Sup.CheckPack()
		switch {
		case err != nil:
			bad(fmt.Errorf("pack: %w", err))
		case !rep.Compatible:
			bad(fmt.Errorf("pack %s incompatible with %s: %s", pack, p.Build, strings.Join(rep.Reasons, "; ")))
		default:
			var secs []string
			for _, s := range rep.Header.Sections {
				secs = append(secs, s.Name)
			}
			sort.Strings(secs)
			ok(fmt.Sprintf("pack %s (%.2f GiB, %d sections)", filepath.Base(pack), float64(rep.Header.FileBytes)/(1<<30), len(secs)))
			for _, wn := range rep.Warnings {
				warn(wn)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3e9)
	defer cancel()
	if h, err := e.Sup.Client.Health(ctx); err != nil {
		warn("server not reachable at " + p.URL + " (it will be started on launch: " + p.Launch + ")")
	} else {
		m, merr := e.Sup.Client.FindModel(ctx, p.Model)
		if merr != nil {
			bad(merr)
		} else {
			ok(fmt.Sprintf("server %s: %s %s, ctx %d, inputs %s", h.Status, m.ID, m.Status.Value, m.MaxModelLen,
				strings.Join(m.Architecture.InputModalities, "+")))
		}
	}
	if e.Cfg.Sessions.Encrypt {
		ok("session encryption on, key " + e.Cfg.Sessions.KeyFile)
	}
	for name, s := range e.Cfg.MCP.Servers {
		if s.On() {
			ok("mcp server " + name + ": " + s.Command)
		}
	}
	if e.Cfg.Web.Enabled {
		ok("web tools on (firecrawl: " + orNone(e.Cfg.Web.FirecrawlURL) + ", search: " + orNone(e.Cfg.Web.SearchURL) + ")")
	}
	return errors.Join(problems...)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// InitEngine writes an engine profile template.
func InitEngine(name, root, serveConfig, build string) (string, error) {
	dirs := config.DefaultDirs()
	path := filepath.Join(dirs.Config, "engines", name+".yaml")
	if _, err := os.Stat(path); err == nil {
		return path, fmt.Errorf("%s already exists", path)
	}
	if build == "" {
		build = "sm86"
	}
	abs := func(p string) string {
		if p == "" {
			return p
		}
		a, err := filepath.Abs(p)
		if err != nil {
			return p
		}
		return a
	}
	body := fmt.Sprintf(`# lostra engine profile
kind: basalt
build: %s                 # sm86 (RTX 30xx port) | sm120 (RTX 50xx upstream)
root: %s
config: %s
# model: <alias>          # default: the only model in the config
launch: auto              # auto: attach or start · attach: wait for a server · never: attach only
stop_on_exit: false       # leave the server running for the next lostra
startup_timeout: 5m
stall_timeout: 3m
`, build, abs(root), abs(serveConfig))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, err
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return path, err
	}
	p, err := config.LoadEngine(path)
	if err != nil {
		return path, fmt.Errorf("wrote %s but it does not validate: %w", path, err)
	}
	_ = p
	cfgPath := filepath.Join(dirs.Config, "config.yaml")
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		_ = os.WriteFile(cfgPath, []byte("engine: "+name+"\n"), 0o644)
	}
	return path, nil
}
