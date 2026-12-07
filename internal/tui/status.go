package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"lostra/internal/basalt"
	"lostra/internal/event"
)

// statusState is everything the status bar shows.
type statusState struct {
	engine    event.EngineStatusP
	snap      *basalt.Snapshot
	model     string
	ctxUsed   int
	ctxWindow int
	role      string
	fullRoles map[string]bool // roles with full access (shown as a warning badge)
	effort    string
	busy      bool
	queued    int
	title     string
	prefill   string
	pills     int
	session   string
	wrapping  bool // answer-now requested, waiting for the answer
}

func (s statusState) render(th Theme, width int) string {
	sep := th.Subtle.Render(" · ")
	kv := func(k, v string) string { return th.StatusKey.Render(k+" ") + th.StatusVal.Render(v) }

	var left []string
	state := "starting"
	if s.snap != nil && s.snap.Live.State != "" {
		state = s.snap.Live.State
	} else if s.engine.Phase != "" {
		state = s.engine.Phase
	}
	stStyle := th.Dim
	switch state {
	case "generating", "reading":
		stStyle = th.Key
	case "idle", "ready":
		stStyle = th.ToolOK
	case "asleep", "unloaded", "failed":
		stStyle = th.Notice.Foreground(th.Warn)
	}
	stateText := state
	if s.snap != nil && s.snap.Live.Load != nil && s.snap.Live.Load.Percent != nil {
		stateText += fmt.Sprintf(" %.0f%%", *s.snap.Live.Load.Percent)
	}
	if s.prefill != "" {
		stateText = s.prefill
	}
	if s.wrapping {
		stateText, stStyle = "wrapping up…", th.Key
	}
	left = append(left, stStyle.Render("●")+" "+th.StatusVal.Render(stateText))
	if s.snap != nil && s.snap.Live.TokS != nil && *s.snap.Live.TokS > 0 {
		left = append(left, kv("", fmt.Sprintf("%.1f tok/s", *s.snap.Live.TokS)))
	}
	if s.snap != nil && s.snap.Live.Slots != nil && s.snap.Live.Slots.Total > 1 && s.snap.Live.Slots.Active > 1 {
		sl := s.snap.Live.Slots
		txt := fmt.Sprintf("%d/%d", sl.Active, sl.Total)
		if sl.QueueDepth > 0 {
			txt += fmt.Sprintf(" +%d queued", sl.QueueDepth)
		}
		left = append(left, kv("slots", txt))
	}
	if r := lastRequest(s.snap); r != nil {
		if r.HitRate != nil {
			left = append(left, kv("hit", fmt.Sprintf("%.0f%%", *r.HitRate*100)))
		}
		if r.DraftsOffered != nil && r.DraftsAccepted != nil && *r.DraftsOffered > 0 {
			left = append(left, kv("acc", fmt.Sprintf("%.0f%%", 100*float64(*r.DraftsAccepted)/float64(*r.DraftsOffered))))
		}
	}
	if s.ctxWindow > 0 {
		pct := 100 * float64(s.ctxUsed) / float64(s.ctxWindow)
		v := fmt.Sprintf("%s/%s %.0f%%", humanInt(s.ctxUsed), humanInt(s.ctxWindow), pct)
		st := th.StatusVal
		if pct > 70 {
			st = th.Notice.Foreground(th.Warn)
		}
		left = append(left, th.StatusKey.Render("ctx ")+st.Render(v))
	}
	if s.snap != nil {
		for _, g := range s.snap.Hardware.GPUs {
			part := ""
			if g.MemUsed != nil && g.MemTotal != nil && *g.MemTotal > 0 {
				part = fmt.Sprintf("%.1f/%.0fG", float64(*g.MemUsed)/(1<<30), float64(*g.MemTotal)/(1<<30))
			}
			if g.Temp != nil {
				part += fmt.Sprintf(" %.0f°", *g.Temp)
			}
			if g.Power != nil {
				part += fmt.Sprintf(" %.0fW", *g.Power)
			}
			if part != "" {
				left = append(left, kv(fmt.Sprintf("gpu%d", g.Index), part))
			}
		}
	}
	right := []string{th.Key.Render(s.role)}
	if s.fullRoles[s.role] {
		right[0] = th.Badge.Background(th.Err).Render("YEET · full access")
	}
	if s.effort != "" {
		right = append(right, th.Dim.Render("think "+s.effort))
	}
	if s.pills > 0 {
		right = append(right, th.Dim.Render(fmt.Sprintf("%d pinned", s.pills)))
	}
	if s.queued > 0 {
		right = append(right, th.Notice.Foreground(th.Warn).Render(fmt.Sprintf("%d queued", s.queued)))
	}
	l := strings.Join(left, sep)
	r := strings.Join(right, sep)
	gap := width - ansi.StringWidth(l) - ansi.StringWidth(r)
	if gap < 1 {
		l = ansi.Truncate(l, max(0, width-ansi.StringWidth(r)-1), "…")
		gap = 1
	}
	return l + strings.Repeat(" ", gap) + r
}

func lastRequest(s *basalt.Snapshot) *basalt.RequestStat {
	if s == nil || len(s.Requests) == 0 {
		return nil
	}
	return &s.Requests[0]
}

// approvalView is a pending approval request.
type approvalView struct {
	req      event.ApprovalRequestP
	hunkMode bool
	cursor   int
	accepted map[int]bool
	split    bool
	scroll   int
}

func newApproval(p event.ApprovalRequestP) *approvalView {
	acc := map[int]bool{}
	for i := range p.Hunks {
		acc[i] = true
	}
	return &approvalView{req: p, accepted: acc}
}

func (a *approvalView) render(th Theme, width, height int) string {
	var b strings.Builder
	title := th.Badge.Render(" " + strings.ToUpper(a.req.Tool) + " ")
	b.WriteString(title + " " + th.Bold.Render(ansi.Truncate(a.req.Summary, width-12, "…")) + "\n")
	bodyH := max(3, height-4)
	var body []string
	switch {
	case a.hunkMode:
		for i, h := range a.req.Hunks {
			mark := th.ToolOK.Render("[✓]")
			if !a.accepted[i] {
				mark = th.ToolErr.Render("[ ]")
			}
			cur := "  "
			if i == a.cursor {
				cur = th.Key.Render("▸ ")
			}
			body = append(body, cur+mark+" "+th.Dim.Render(fmt.Sprintf("hunk %d/%d", i+1, len(a.req.Hunks))))
			if i == a.cursor {
				for _, l := range strings.Split(renderDiff(h, th, width-6, true, 0), "\n") {
					body = append(body, "      "+l)
				}
			}
		}
	case a.req.Diff != "" && a.split:
		body = strings.Split(splitDiff(a.req.Diff, th, width-2), "\n")
	case a.req.Diff != "":
		body = strings.Split(renderDiff(a.req.Diff, th, width-2, true, 0), "\n")
	default:
		body = strings.Split(Highlight(a.req.Target, "bash", "", th.Chroma, width-2), "\n")
		if a.req.Tool != "bash" {
			body = []string{th.Text.Render(a.req.Target)}
		}
	}
	if a.scroll > max(0, len(body)-bodyH) {
		a.scroll = max(0, len(body)-bodyH)
	}
	end := min(len(body), a.scroll+bodyH)
	b.WriteString(strings.Join(body[a.scroll:end], "\n"))
	if len(body) > bodyH {
		b.WriteString("\n" + th.Subtle.Render(fmt.Sprintf("lines %d-%d of %d (pgup/pgdn)", a.scroll+1, end, len(body))))
	}
	keys := []string{"y allow", "a always " + a.req.Pattern, "n deny", "e deny+feedback"}
	if len(a.req.Hunks) > 1 {
		if a.hunkMode {
			keys = []string{"space toggle", "j/k move", "enter apply selected", "esc back"}
		} else {
			keys = append(keys, "h pick hunks")
		}
	}
	if a.req.Diff != "" && !a.hunkMode {
		keys = append(keys, "s split/unified")
	}
	var kb []string
	for _, k := range keys {
		key, rest, _ := strings.Cut(k, " ")
		kb = append(kb, th.Key.Render(key)+" "+th.Dim.Render(rest))
	}
	b.WriteString("\n" + strings.Join(kb, th.Subtle.Render("  ")))
	return th.Panel.BorderForeground(th.Warn).Width(width).Render(b.String())
}

// splitDiff renders a unified diff side by side.
func splitDiff(diff string, th Theme, width int) string {
	col := (width - 3) / 2
	var out []string
	var dels, adds []string
	flush := func() {
		n := max(len(dels), len(adds))
		for i := 0; i < n; i++ {
			l, r := "", ""
			if i < len(dels) {
				l = th.DiffDel.Render(ansi.Truncate(dels[i], col, "…"))
			}
			if i < len(adds) {
				r = th.DiffAdd.Render(ansi.Truncate(adds[i], col, "…"))
			}
			out = append(out, padRight(l, col)+th.Subtle.Render(" │ ")+r)
		}
		dels, adds = nil, nil
	}
	for _, l := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++"):
		case strings.HasPrefix(l, "@@"):
			flush()
			out = append(out, th.DiffHunk.Render(ansi.Truncate(l, width, "…")))
		case strings.HasPrefix(l, "-"):
			dels = append(dels, l)
		case strings.HasPrefix(l, "+"):
			adds = append(adds, l)
		default:
			flush()
			c := th.DiffCtx.Render(ansi.Truncate(l, col, "…"))
			out = append(out, padRight(c, col)+th.Subtle.Render(" │ ")+c)
		}
	}
	flush()
	return strings.Join(out, "\n")
}

func padRight(s string, w int) string {
	if n := ansi.StringWidth(s); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}

// box draws a titled panel.
func box(th Theme, title, body string, width int) string {
	return th.Panel.Width(width).Render(th.PanelTitle.Render(title) + "\n" + body)
}
