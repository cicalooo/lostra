package tui

import (
	"context"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
)

// Run starts the TUI and blocks until it exits.
func Run(ctx context.Context, opt Options) error {
	if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("stdout is not a terminal; use --headless")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := New(ctx, opt)
	fps := opt.Cfg.UI.FPS
	if fps <= 0 || fps > 120 {
		fps = 60
	}
	p := tea.NewProgram(m, tea.WithContext(ctx), tea.WithFPS(fps))
	_, err := p.Run()
	if imageMode == imagesKitty {
		_, _ = os.Stdout.WriteString(kittyCleanup())
	}
	opt.Bus.Unsubscribe(m.sub)
	if m.ag != nil {
		m.ag.Close()
	}
	if err == tea.ErrProgramKilled && ctx.Err() != nil {
		return nil
	}
	return err
}
