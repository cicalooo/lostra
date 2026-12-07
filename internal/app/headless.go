package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"lostra/internal/commands"
	"lostra/internal/event"
	"lostra/internal/history"
)

// Headless runs prompts without the TUI. Text streams to out; with jsonOut
// every bus event is written as NDJSON instead. Returns non-nil when a turn
// fails.
func Headless(ctx context.Context, e *Env, prompts []string, out io.Writer, jsonOut, showReasoning bool) error {
	ag, err := e.Boot(ctx)
	if err != nil {
		return err
	}
	defer ag.Close()
	ag.SetHeadless(!e.Opt.Yes)
	sub := e.Bus.Subscribe()
	defer e.Bus.Unsubscribe(sub)
	fmt.Fprintf(os.Stderr, "lostra: session %s\n", ag.Session().ID)

	var failed error
	for _, p := range prompts {
		if commands.IsCommand(p) {
			env := &commands.Env{Ctx: ctx, Agent: ag, Engine: e.Sup, Say: func(l, t string) { fmt.Fprintln(os.Stderr, t) }}
			if err := commands.Run(env, p); err != nil {
				return err
			}
			if !ag.Pending() {
				continue
			}
			// the command started a turn (/continue, /retry): follow it
		} else if err := ag.Submit(p, "", nil); err != nil {
			return err
		}
		done := pump(ctx, sub, out, jsonOut, showReasoning)
		if done == nil {
			ag.Cancel()
			ag.WaitIdle()
			return ctx.Err()
		}
		if done.Status != "ok" {
			failed = fmt.Errorf("turn %s: %s", done.Status, done.Error)
		}
	}
	ag.WaitIdle()
	return failed
}

// pump prints events until the turn ends; nil when ctx ended first.
func pump(ctx context.Context, sub interface {
	Ready() <-chan struct{}
	Drain() []event.Envelope
}, out io.Writer, jsonOut, showReasoning bool) *event.TurnDoneP {
	enc := json.NewEncoder(out)
	inReason := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.Ready():
		}
		for _, e := range sub.Drain() {
			if jsonOut {
				_ = enc.Encode(e)
			}
			switch p := e.Typed().(type) {
			case event.DeltaP:
				if jsonOut {
					continue
				}
				if p.Kind == "reasoning" {
					if showReasoning {
						if !inReason {
							fmt.Fprint(os.Stderr, "\x1b[2m")
							inReason = true
						}
						fmt.Fprint(os.Stderr, p.Text)
					}
					continue
				}
				if inReason {
					fmt.Fprint(os.Stderr, "\x1b[0m\n")
					inReason = false
				}
				fmt.Fprint(out, p.Text)
			case event.ToolStartedP:
				if !jsonOut {
					fmt.Fprintf(os.Stderr, "\n⏵ %s %s\n", p.Name, oneLine(p.Args, 160))
				}
			case event.ToolResultP:
				if !jsonOut && p.IsError {
					fmt.Fprintf(os.Stderr, "  ✗ %s\n", oneLine(p.Output, 200))
				}
			case event.NoticeP:
				if !jsonOut {
					fmt.Fprintf(os.Stderr, "[%s] %s\n", p.Level, p.Text)
				}
			case event.CompactedP:
				if !jsonOut {
					fmt.Fprintf(os.Stderr, "[compacted] %s: %d → %d tokens\n", p.Method, p.TokensBefore, p.TokensAfter)
				}
			case event.PrunedP:
				if !jsonOut {
					fmt.Fprintf(os.Stderr, "[pruned] %d old outputs stubbed: %d → %d tokens\n", p.Outputs, p.TokensBefore, p.TokensAfter)
				}
			case event.TurnDoneP:
				if !jsonOut {
					fmt.Fprintln(out)
					if p.Status != "ok" {
						fmt.Fprintf(os.Stderr, "turn %s: %s\n", p.Status, p.Error)
					}
				}
				pp := p
				return &pp
			}
		}
	}
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Replay prints a session log: as a readable transcript, the NDJSON events,
// or (messages) the exact message list the model would see next.
func Replay(path string, e *Env, mode string, out io.Writer) error {
	var sealer event.Sealer
	if e != nil && e.Key != nil {
		sealer = e.Key
	}
	evs, err := event.ReadFile(path, sealer)
	if err != nil {
		return err
	}
	switch mode {
	case "json":
		enc := json.NewEncoder(out)
		for _, ev := range evs {
			if err := enc.Encode(ev); err != nil {
				return err
			}
		}
		return nil
	case "messages":
		msgs := history.Project(evs, history.Options{KeepReasoning: true})
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(msgs)
	}
	for _, ev := range evs {
		switch p := ev.Typed().(type) {
		case event.SessionStartedP:
			fmt.Fprintf(out, "# session %s · %s · %s · %s\n\n", ev.Session, p.Model, p.Workspace, ev.TS.Local().Format("2006-01-02 15:04"))
		case event.UserMessageP:
			t := p.Text
			if p.Display != "" {
				t = p.Display
			}
			fmt.Fprintf(out, "› %s\n\n", t)
		case event.AssistantMessageP:
			if p.Text != "" {
				fmt.Fprintf(out, "%s\n\n", strings.TrimSpace(p.Text))
			}
		case event.ToolResultP:
			status := "✓"
			if p.IsError {
				status = "✗"
			}
			fmt.Fprintf(out, "  %s %s %s\n", status, p.Name, oneLine(p.Args, 120))
		case event.TurnDoneP:
			fmt.Fprintf(out, "  — %s (%d steps)\n\n", p.Status, p.Steps)
		case event.CompactedP:
			fmt.Fprintf(out, "  ⟲ compacted (%s)\n\n", p.Method)
		case event.PrunedP:
			fmt.Fprintf(out, "  ⟲ pruned %d old outputs\n\n", p.Outputs)
		case event.UndoneP:
			fmt.Fprintf(out, "  ↶ undo to #%d\n\n", p.ToSeq)
		case event.NoticeP:
			fmt.Fprintf(out, "  · %s\n", p.Text)
		}
	}
	return nil
}
