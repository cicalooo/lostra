// Command lostra is a local-inference coding agent for the terminal, built on Basalt.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"lostra/internal/agent"
	"lostra/internal/app"
	"lostra/internal/config"
	"lostra/internal/crypto"
	"lostra/internal/engine"
	"lostra/internal/tui"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "lostra:", err)
		os.Exit(1)
	}
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ", ") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func run(args []string) error {
	fs := flag.NewFlagSet("lostra", flag.ContinueOnError)
	var (
		opt          app.Options
		prompts      stringList
		headless     = fs.Bool("headless", false, "run prompts without the TUI (prompt from --prompt or stdin)")
		jsonOut      = fs.Bool("json", false, "headless: write bus events as NDJSON")
		showReason   = fs.Bool("show-reasoning", false, "headless: print reasoning to stderr")
		replay       = fs.String("replay", "", "print a session log (path to events.ndjson or a session id)")
		replayMode   = fs.String("replay-mode", "text", "replay output: text | json | messages")
		checkConfig  = fs.Bool("check-config", false, "validate config, engine profile, pack and server")
		listEngines  = fs.Bool("list-engines", false, "list engine profiles")
		listSessions = fs.Bool("list-sessions", false, "list sessions of this workspace")
		startEngine  = fs.Bool("start-engine", false, "start (or attach to) the engine, wait until loaded, and exit")
		stopEngine   = fs.Bool("stop-engine", false, "stop an engine lostra started")
		engineStatus = fs.Bool("engine-status", false, "probe the engine and print its state")
		initEngine   = fs.String("init-engine", "", "write an engine profile `name` (with --root, --serve-config, --build)")
		root         = fs.String("root", "", "init-engine: Basalt install root (holds bin/basalt)")
		serveConfig  = fs.String("serve-config", "", "init-engine: basalt serve --config JSON")
		build        = fs.String("build", "sm86", "init-engine: engine build (sm86 | sm120)")
		genKey       = fs.Bool("gen-key", false, "create a session encryption key")
		version      = fs.Bool("version", false, "print version")
		promptStats  = fs.Bool("prompt-stats", false, "tokenize the next request (system prompt, tools, history) and print a breakdown")
	)
	fs.StringVar(&opt.Workspace, "C", "", "workspace directory (default: current directory)")
	fs.StringVar(&opt.Engine, "engine", "", "engine profile name")
	fs.StringVar(&opt.Role, "role", "", "start in role (build, plan, chat, …)")
	fs.StringVar(&opt.Effort, "effort", "", "reasoning effort (none, low, medium, high, xhigh, max)")
	fs.BoolVar(&opt.Continue, "c", false, "continue the most recent session")
	fs.StringVar(&opt.SessionID, "session", "", "resume a session by id (or unique prefix)")
	yeet := fs.Bool("yeet", false, "start in yeet mode: full access, no approval prompts (deny rules still apply)")
	fs.BoolVar(&opt.Yes, "yes", false, "headless: approve every tool call not denied by a rule")
	fs.BoolVar(&opt.NoLaunch, "no-launch", false, "never start the engine; only attach")
	fs.Var(&prompts, "prompt", "prompt to run (repeatable; implies --headless)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "lostra %s — local coding agent on Basalt\n\nusage: lostra [flags]\n\n", agent.Version)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *yeet {
		if opt.Role != "" && opt.Role != "yeet" {
			return errors.New("--yeet and --role are exclusive")
		}
		opt.Role = "yeet"
	}
	if fs.NArg() > 0 {
		prompts = append(prompts, strings.Join(fs.Args(), " "))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch {
	case *version:
		fmt.Println("lostra", agent.Version)
		return nil
	case *genKey:
		path := config.DefaultDirs().Config + "/session.key"
		if _, err := crypto.Generate(path); err != nil {
			return err
		}
		fmt.Println("wrote", path, "— set sessions.encrypt: true in config.yaml to use it")
		return nil
	case *initEngine != "":
		if *root == "" || *serveConfig == "" {
			return errors.New("--init-engine needs --root and --serve-config")
		}
		path, err := app.InitEngine(*initEngine, *root, *serveConfig, *build)
		if err != nil {
			return err
		}
		fmt.Println("wrote", path)
		return nil
	case *checkConfig:
		return app.CheckConfig(opt, func(s string) { fmt.Println(s) })
	case *listEngines:
		dirs := config.DefaultDirs()
		ws, _ := os.Getwd()
		if opt.Workspace != "" {
			ws = opt.Workspace
		}
		engines, err := config.LoadEngines(dirs, ws)
		if err != nil {
			return err
		}
		for _, n := range config.EngineNames(engines) {
			p := engines[n]
			fmt.Printf("%-16s %-6s %-7s %s  (%s)\n", n, p.Build, p.Launch, p.URL, p.Path)
		}
		return nil
	}

	e, err := app.Setup(opt)
	if err != nil {
		return err
	}

	switch {
	case *replay != "":
		path := *replay
		if _, err := os.Stat(path); err != nil {
			s, oerr := e.Sessions.Open(path)
			if oerr != nil {
				return err
			}
			path = s.Store.Path()
			s.Close()
		}
		return app.Replay(path, e, *replayMode, os.Stdout)
	case *listSessions:
		metas, err := e.Sessions.List()
		if err != nil {
			return err
		}
		for _, m := range metas {
			title := m.Title
			if title == "" {
				title = m.Preview
			}
			fmt.Printf("%s  %s  %3d turns  %s\n", m.ID, m.Updated.Local().Format("2006-01-02 15:04"), m.Turns, title)
		}
		return nil
	case *engineStatus:
		c := e.Sup.Client
		h, err := c.Health(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", c.BaseURL, err)
		}
		fmt.Printf("%s: %s (loaded=%v loading=%v)\n", c.BaseURL, h.Status, h.Loaded, h.Loading)
		if ms, err := c.Models(ctx); err == nil {
			for _, m := range ms {
				fmt.Printf("  %s  %s  ctx %d  %s\n", m.ID, m.Status.Value, m.MaxModelLen, strings.Join(m.Architecture.InputModalities, "+"))
			}
		}
		return nil
	case *startEngine:
		e.Sup.OnStatus = printStatus
		m, err := e.Sup.Ensure(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("ready: %s at %s (ctx %d)\n", m.ID, e.Profile.URL, m.MaxModelLen)
		return nil
	case *stopEngine:
		e.Sup.OnStatus = printStatus
		// adopt a server an earlier lostra started
		if _, err := e.Sup.Client.Health(ctx); err != nil {
			return fmt.Errorf("no server at %s", e.Profile.URL)
		}
		if _, err := e.Sup.Ensure(ctx); err != nil {
			return err
		}
		return e.Sup.Stop(ctx)
	}

	if *promptStats {
		defer shutdown(e)
		ag, err := e.Boot(ctx)
		if err != nil {
			return err
		}
		defer func() {
			id, turns := ag.Session().ID, ag.Session().Meta().Turns
			ag.Close()
			if turns == 0 && opt.SessionID == "" && !opt.Continue {
				_ = e.Sessions.Delete(id) // measuring only: don't leave an empty session
			}
		}()
		parts, err := ag.PromptStats(ctx)
		if err != nil {
			return err
		}
		total := 0
		for _, p := range parts {
			if !strings.HasPrefix(p.Name, "=") {
				total += p.Tokens
			}
		}
		for _, p := range parts {
			if strings.HasPrefix(p.Name, "=") {
				fmt.Printf("%6d          %s\n", p.Tokens, strings.TrimPrefix(p.Name, "= "))
				continue
			}
			fmt.Printf("%6d  %5.1f%%  %s\n", p.Tokens, 100*float64(p.Tokens)/float64(max(1, total)), p.Name)
		}
		fmt.Printf("%6d          sum of parts (raw text, without chat-template overhead)\n", total)
		return nil
	}

	if *headless || len(prompts) > 0 {
		if len(prompts) == 0 {
			b, err := io.ReadAll(bufio.NewReader(os.Stdin))
			if err != nil {
				return err
			}
			if s := strings.TrimSpace(string(b)); s != "" {
				prompts = append(prompts, s)
			}
		}
		if len(prompts) == 0 {
			return errors.New("--headless needs --prompt or text on stdin")
		}
		defer shutdown(e)
		return app.Headless(ctx, e, prompts, os.Stdout, *jsonOut, *showReason)
	}

	defer shutdown(e)
	return tui.Run(ctx, tui.Options{Cfg: e.Cfg, Bus: e.Bus, Engine: e.Sup, Boot: e.Boot})
}

func shutdown(e *app.Env) {
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	e.Shutdown(ctx)
}

func printStatus(st engine.Status) {
	switch {
	case st.Percent >= 0 && st.Phase == engine.PhaseLoading:
		fmt.Fprintf(os.Stderr, "%s %.0f%% %s\n", st.Phase, st.Percent, st.Message)
	default:
		fmt.Fprintf(os.Stderr, "%s: %s\n", st.Phase, st.Message)
	}
}
