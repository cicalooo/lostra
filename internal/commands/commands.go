// Package commands is the single slash-command registry, used by the TUI and
// by headless runs.
package commands

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"lostra/internal/agent"
	"lostra/internal/basalt"
	"lostra/internal/engine"
	"lostra/internal/event"
)

// UI is implemented by front-ends that can show panels; headless passes nil.
type UI interface {
	OpenSessions()
	OpenPills()
	OpenHelp()
	OpenEngine()
	SetInput(text string)
	Copy(text string) error
	Quit()
}

// Env is what a command can use.
type Env struct {
	Ctx    context.Context
	Agent  *agent.Agent
	Engine *engine.Supervisor // nil if not supervised
	UI     UI                 // nil when headless
	// Say prints a line to the user (transcript notice or stderr).
	Say func(level, text string)
}

// Command is one slash command.
type Command struct {
	Name    string
	Aliases []string
	Args    string
	Help    string
	Run     func(e *Env, args string) error
}

var registry []Command

func register(c Command) { registry = append(registry, c) }

// All lists commands sorted by name.
func All() []Command {
	out := append([]Command(nil), registry...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Lookup finds a command by name or alias.
func Lookup(name string) (Command, bool) {
	name = strings.TrimPrefix(name, "/")
	for _, c := range registry {
		if c.Name == name {
			return c, true
		}
		for _, a := range c.Aliases {
			if a == name {
				return c, true
			}
		}
	}
	return Command{}, false
}

// Complete returns commands whose name starts with prefix.
func Complete(prefix string) []Command {
	prefix = strings.TrimPrefix(prefix, "/")
	var out []Command
	for _, c := range All() {
		if strings.HasPrefix(c.Name, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// IsCommand reports whether input is a slash command (not a path like /tmp/x).
func IsCommand(input string) bool {
	if !strings.HasPrefix(input, "/") {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(input, "/"), " ")
	_, ok := Lookup(name)
	return ok
}

// Run executes a slash command line.
func Run(e *Env, line string) error {
	line = strings.TrimSpace(line)
	name, args, _ := strings.Cut(strings.TrimPrefix(line, "/"), " ")
	c, ok := Lookup(name)
	if !ok {
		return fmt.Errorf("unknown command /%s (try /help)", name)
	}
	return c.Run(e, strings.TrimSpace(args))
}

var errNeedsUI = errors.New("this command needs the interactive UI")

func init() {
	register(Command{Name: "help", Aliases: []string{"?"}, Help: "show commands and keys", Run: func(e *Env, _ string) error {
		if e.UI != nil {
			e.UI.OpenHelp()
			return nil
		}
		var b strings.Builder
		for _, c := range All() {
			fmt.Fprintf(&b, "/%-10s %-16s %s\n", c.Name, c.Args, c.Help)
		}
		e.Say("info", b.String())
		return nil
	}})
	register(Command{Name: "new", Aliases: []string{"clear"}, Help: "start a new session", Run: func(e *Env, _ string) error {
		s, err := e.Agent.NewSession()
		if err == nil {
			e.Say("info", "new session "+s.ID)
		}
		return err
	}})
	register(Command{Name: "sessions", Aliases: []string{"resume"}, Args: "[id]", Help: "switch session (picker without id)", Run: func(e *Env, args string) error {
		if args != "" {
			s, err := e.Agent.SwitchSession(args)
			if err == nil {
				e.Say("info", "resumed "+s.ID)
			}
			return err
		}
		if e.UI == nil {
			metas, err := e.Agent.Sessions().List()
			if err != nil {
				return err
			}
			var b strings.Builder
			for _, m := range metas {
				fmt.Fprintf(&b, "%s  %s  %s\n", m.ID, m.Updated.Local().Format("01-02 15:04"), m.Title)
			}
			e.Say("info", b.String())
			return nil
		}
		e.UI.OpenSessions()
		return nil
	}})
	register(Command{Name: "fork", Help: "copy this session and continue in the copy", Run: func(e *Env, _ string) error {
		s, err := e.Agent.Fork(e.Ctx, 0)
		if err == nil {
			e.Say("info", "forked into "+s.ID)
		}
		return err
	}})
	register(Command{Name: "continue", Help: "keep going after a turn paused at the step limit", Run: func(e *Env, _ string) error {
		return e.Agent.Submit("Continue the task from where you stopped. Briefly recall what is done and what is left, then take the next step.", "/continue", nil)
	}})
	register(Command{Name: "retry", Help: "re-run the last turn if it failed (undoes it first)", Run: func(e *Env, _ string) error {
		return e.Agent.Retry(e.Ctx)
	}})
	register(Command{Name: "undo", Help: "rewind the last turn and restore files it changed", Run: func(e *Env, _ string) error {
		r, err := e.Agent.Undo(e.Ctx)
		if err != nil {
			return err
		}
		msg := "undid last turn"
		if r.HadFiles {
			msg += fmt.Sprintf("; restored %d file(s)", len(r.Restored))
		}
		e.Say("info", msg)
		if e.UI != nil && r.Prompt != "" {
			e.UI.SetInput(r.Prompt)
		}
		return nil
	}})
	register(Command{Name: "compact", Help: "summarize older turns to free context", Run: func(e *Env, _ string) error {
		used, window := e.Agent.ContextUse(e.Ctx)
		if err := e.Agent.Compact(e.Ctx); err != nil {
			return err
		}
		after, _ := e.Agent.ContextUse(e.Ctx)
		e.Say("info", fmt.Sprintf("compacted: %s → %s of %s tokens", human(used), human(after), human(window)))
		return nil
	}})
	register(Command{Name: "context", Help: "show context usage, rules, pins", Run: func(e *Env, _ string) error {
		used, window := e.Agent.ContextUse(e.Ctx)
		var b strings.Builder
		pct := 0.0
		if window > 0 {
			pct = 100 * float64(used) / float64(window)
		}
		fmt.Fprintf(&b, "context: %s / %s tokens (%.0f%%)\n", human(used), human(window), pct)
		for _, r := range e.Agent.Rules() {
			fmt.Fprintf(&b, "rules: %s\n", r.Path)
		}
		for _, p := range e.Agent.Pills() {
			fmt.Fprintf(&b, "pinned: %s\n", p)
		}
		for _, s := range e.Agent.Skills() {
			fmt.Fprintf(&b, "skill: %s — %s\n", s.Name, s.Description)
		}
		e.Say("info", strings.TrimRight(b.String(), "\n"))
		return nil
	}})
	register(Command{Name: "role", Args: "[name]", Help: "show or switch role (build, plan, chat, …)", Run: func(e *Env, args string) error {
		if args == "" {
			cur, eff := e.Agent.Role()
			var names []string
			for n, r := range e.Agent.Config().Roles {
				mark := " "
				if n == cur {
					mark = "*"
				}
				names = append(names, fmt.Sprintf("%s %-8s %s", mark, n, r.Description))
			}
			sort.Strings(names)
			e.Say("info", fmt.Sprintf("role %s, effort %s\n%s", cur, eff, strings.Join(names, "\n")))
			return nil
		}
		if err := e.Agent.SetRole(args); err != nil {
			return err
		}
		_, eff := e.Agent.Role()
		e.Say("info", "role "+args+" (effort "+eff+")")
		return nil
	}})
	register(Command{Name: "effort", Aliases: []string{"think"}, Args: "[" + strings.Join(basalt.Efforts, "|") + "]",
		Help: "set reasoning effort (cycles without argument)", Run: func(e *Env, args string) error {
			eff, err := e.Agent.SetEffort(args)
			if err == nil {
				e.Say("info", "reasoning effort "+eff)
			}
			return err
		}})
	register(Command{Name: "pin", Args: "<path>", Help: "pin a file into context (kept fresh)", Run: func(e *Env, args string) error {
		if args == "" {
			if e.UI != nil {
				e.UI.OpenPills()
				return nil
			}
			return errors.New("usage: /pin <path>")
		}
		return e.Agent.Pin(args, false)
	}})
	register(Command{Name: "unpin", Args: "<path>", Help: "unpin a file", Run: func(e *Env, args string) error {
		return e.Agent.Pin(args, true)
	}})
	register(Command{Name: "title", Args: "<text>", Help: "rename this session", Run: func(e *Env, args string) error {
		return e.Agent.SetTitle(args)
	}})
	register(Command{Name: "reload", Help: "re-read rules files and skills", Run: func(e *Env, _ string) error {
		e.Agent.ReloadContext()
		e.Say("info", fmt.Sprintf("reloaded %d rules file(s), %d skill(s)", len(e.Agent.Rules()), len(e.Agent.Skills())))
		return nil
	}})
	register(Command{Name: "grants", Help: "list permissions granted this session", Run: func(e *Env, _ string) error {
		g := e.Agent.Gate().Grants()
		if len(g) == 0 {
			e.Say("info", "no session grants")
			return nil
		}
		e.Say("info", "session grants:\n"+strings.Join(g, "\n"))
		return nil
	}})
	register(Command{Name: "tools", Help: "list available tools", Run: func(e *Env, _ string) error {
		e.Say("info", strings.Join(e.Agent.Registry().Names(), ", "))
		return nil
	}})
	register(Command{Name: "copy", Help: "copy the last answer to the clipboard", Run: func(e *Env, _ string) error {
		if e.UI == nil {
			return errNeedsUI
		}
		evs := e.Agent.Session().Store.Events()
		for i := len(evs) - 1; i >= 0; i-- {
			if p, ok := evs[i].Typed().(event.AssistantMessageP); ok && strings.TrimSpace(p.Text) != "" {
				if err := e.UI.Copy(p.Text); err != nil {
					return err
				}
				e.Say("info", "copied last answer")
				return nil
			}
		}
		return errors.New("no answer to copy")
	}})
	register(Command{Name: "engine", Args: "[status|sleep|wake|restart|stop|log]", Help: "Basalt engine control", Run: engineCmd})
	register(Command{Name: "quit", Aliases: []string{"exit", "q"}, Help: "leave lostra", Run: func(e *Env, _ string) error {
		if e.UI != nil {
			e.UI.Quit()
		}
		return nil
	}})
}

func engineCmd(e *Env, args string) error {
	c := e.Agent.Client()
	switch args {
	case "", "status":
		if e.UI != nil && args == "" {
			e.UI.OpenEngine()
			return nil
		}
		s, err := c.Metrics(e.Ctx)
		if err != nil {
			return err
		}
		m := e.Agent.Model()
		line := fmt.Sprintf("%s · %s · ctx %s · state %s", c.BaseURL, m.ID, human(m.MaxModelLen), s.Live.State)
		for _, g := range s.Hardware.GPUs {
			if g.MemUsed != nil && g.MemTotal != nil {
				line += fmt.Sprintf(" · GPU%d %.1f/%.1f GiB", g.Index, gib(*g.MemUsed), gib(*g.MemTotal))
			}
		}
		e.Say("info", line)
	case "sleep":
		if e.Engine == nil {
			return errors.New("engine is not supervised by lostra")
		}
		if err := e.Engine.Park(e.Ctx); err != nil {
			return err
		}
		e.Say("info", "engine asleep: model parked in RAM, VRAM freed; it wakes on your next message (or /engine wake)")
	case "wake":
		if e.Engine == nil {
			return errors.New("engine is not supervised by lostra")
		}
		if err := e.Engine.EnsureAwake(e.Ctx); err != nil {
			return err
		}
		e.Say("info", "engine awake")
	case "stop", "restart":
		if e.Engine == nil {
			return errors.New("engine is not supervised by lostra")
		}
		if e.Agent.Busy() {
			return agent.ErrBusy
		}
		if args == "restart" {
			go func() {
				if err := e.Engine.Restart(context.Background()); err != nil {
					e.Say("error", "restart failed: "+err.Error())
				}
			}()
			return nil
		}
		if err := e.Engine.Stop(e.Ctx); err != nil {
			return err
		}
	case "log":
		if e.Engine == nil {
			return errors.New("engine is not supervised by lostra")
		}
		tail := e.Engine.LogTail(30)
		if tail == "" {
			tail = "(no log: the server was not started by lostra)"
		}
		e.Say("info", tail)
	default:
		return fmt.Errorf("unknown /engine action %q", args)
	}
	return nil
}

func gib(b int64) float64 { return float64(b) / (1 << 30) }

func human(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%dk", n/1000)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}
