package tui

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"lostra/internal/event"
)

type blockKind int

const (
	bUser blockKind = iota
	bAssistant
	bTool
	bNotice
	bFooter
	bCompacted
)

type block struct {
	kind blockKind
	seq  int64 // persisted seq that created it (0 while streaming)
	turn string

	text, reasoning string
	streaming       bool
	level           string

	callID, tool, args string
	live               strings.Builder // streamed tool output
	result             *event.ToolResultP
	started            time.Time

	atts []event.Attachment // user message media

	done   *event.TurnDoneP
	stats  string
	expand bool

	rendered string
	width    int
	dirty    bool
}

// Transcript turns events into renderable blocks.
type Transcript struct {
	blocks     []*block
	byCall     map[string]*block
	showReason bool
	lastAssist *event.AssistantMessageP
	turnTiming map[string]time.Time
	prefill    string // prompt progress of the running turn
	// media loads a session attachment for previews (nil: names only).
	media func(event.Attachment) ([]byte, error)
}

func newTranscript(showReason bool) *Transcript {
	return &Transcript{byCall: map[string]*block{}, showReason: showReason, turnTiming: map[string]time.Time{}}
}

func (t *Transcript) add(b *block) *block {
	b.dirty = true
	t.blocks = append(t.blocks, b)
	return b
}

// streamingAssistant returns the open assistant block of turn, creating it.
func (t *Transcript) streamingAssistant(turn string) *block {
	if b := t.openAssistant(turn); b != nil {
		return b
	}
	return t.add(&block{kind: bAssistant, turn: turn, streaming: true})
}

// thinking reports whether the model is streaming reasoning without an answer yet.
func (t *Transcript) thinking() bool {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		b := t.blocks[i]
		if b.kind == bNotice {
			continue
		}
		return b.kind == bAssistant && b.streaming && b.reasoning != "" && strings.TrimSpace(b.text) == ""
	}
	return false
}

// openAssistant finds the streaming assistant block of turn; tool cards for
// calls started early may sit after it.
func (t *Transcript) openAssistant(turn string) *block {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		b := t.blocks[i]
		if b.kind == bAssistant && b.streaming && b.turn == turn {
			return b
		}
		if b.kind != bTool && b.kind != bNotice {
			return nil
		}
	}
	return nil
}

// Apply folds one event into the transcript. It returns true when the view changed.
func (t *Transcript) Apply(e event.Envelope) bool {
	switch p := e.Typed().(type) {
	case event.UserMessageP:
		text := p.Text
		if p.Display != "" {
			text = p.Display
		}
		t.add(&block{kind: bUser, seq: e.Seq, turn: e.Turn, text: text, atts: p.Attachments})
		t.turnTiming[e.Turn] = e.TS
	case event.DeltaP:
		b := t.streamingAssistant(e.Turn)
		if p.Kind == "reasoning" {
			b.reasoning += p.Text
		} else {
			b.text += p.Text
		}
		b.dirty = true
		t.prefill = ""
	case event.PromptProgressP:
		if p.Total > 0 && p.Processed < p.Total {
			t.prefill = fmt.Sprintf("reading prompt %d/%d", p.Processed, p.Total)
		} else {
			t.prefill = ""
		}
	case event.AssistantMessageP:
		b := t.openAssistant(e.Turn)
		if b == nil && (p.Text != "" || p.Reasoning != "") {
			b = t.add(&block{kind: bAssistant, turn: e.Turn})
		}
		if b != nil {
			b.text, b.reasoning, b.streaming, b.seq, b.dirty = p.Text, p.Reasoning, false, e.Seq, true
			if p.Partial {
				b.text += "\n\n_(interrupted)_"
			}
		}
		pp := p
		t.lastAssist = &pp
		// tool calls show up as pending cards (results fill them in)
		for _, tc := range p.ToolCalls {
			if _, ok := t.byCall[tc.ID]; !ok {
				tb := t.add(&block{kind: bTool, turn: e.Turn, seq: e.Seq, callID: tc.ID, tool: tc.Function.Name, args: tc.Function.Arguments})
				t.byCall[tc.ID] = tb
			}
		}
	case event.ToolStartedP:
		b, ok := t.byCall[p.CallID]
		if !ok {
			b = t.add(&block{kind: bTool, turn: e.Turn, callID: p.CallID, tool: p.Name, args: p.Args})
			t.byCall[p.CallID] = b
		}
		b.started, b.dirty = e.TS, true
	case event.ToolOutputP:
		if b, ok := t.byCall[p.CallID]; ok {
			if b.live.Len() < 64*1024 {
				b.live.WriteString(p.Text)
			}
			b.dirty = true
		}
	case event.ToolResultP:
		b, ok := t.byCall[p.CallID]
		if !ok {
			b = t.add(&block{kind: bTool, turn: e.Turn, callID: p.CallID, tool: p.Name, args: p.Args})
			t.byCall[p.CallID] = b
		}
		pp := p
		b.result, b.seq, b.dirty = &pp, e.Seq, true
	case event.TurnDoneP:
		// close any streaming block (cancelled mid-stream without a message)
		for _, b := range t.blocks {
			if b.streaming && b.turn == e.Turn {
				b.streaming, b.dirty = false, true
			}
		}
		pp := p
		fb := &block{kind: bFooter, seq: e.Seq, turn: e.Turn, done: &pp}
		fb.stats = t.footerStats(e)
		t.add(fb)
		t.prefill = ""
	case event.NoticeP:
		t.add(&block{kind: bNotice, seq: e.Seq, text: p.Text, level: p.Level})
	case event.CompactedP:
		t.add(&block{kind: bCompacted, seq: e.Seq, text: p.Summary,
			stats: fmt.Sprintf("context compacted (%s): %d → %d tokens", p.Method, p.TokensBefore, p.TokensAfter)})
	case event.PrunedP:
		t.add(&block{kind: bCompacted, seq: e.Seq,
			stats: fmt.Sprintf("context pruned: %d old outputs stubbed, %d → %d tokens", p.Outputs, p.TokensBefore, p.TokensAfter)})
	case event.UndoneP:
		var keep []*block
		for _, b := range t.blocks {
			if b.seq == 0 || b.seq <= p.ToSeq {
				keep = append(keep, b)
			}
		}
		t.blocks = keep
		msg := "undid last turn"
		if len(p.Restored) > 0 {
			msg += fmt.Sprintf("; restored %d file(s)", len(p.Restored))
		}
		t.add(&block{kind: bNotice, seq: e.Seq, text: msg, level: "info"})
	case event.SettingChangedP:
		// shown in the status bar
		return false
	case event.TitleSetP, event.PillsChangedP, event.CheckpointedP, event.SessionStartedP, event.TurnStartedP:
		return false
	default:
		return false
	}
	return true
}

func (t *Transcript) footerStats(e event.Envelope) string {
	var parts []string
	if start, ok := t.turnTiming[e.Turn]; ok {
		parts = append(parts, fmtDur(e.TS.Sub(start)))
	}
	if a := t.lastAssist; a != nil {
		if a.Timings != nil && a.Timings.PredictedPerSecond > 0 {
			parts = append(parts, fmt.Sprintf("%.1f tok/s", a.Timings.PredictedPerSecond))
			if r := a.Timings.AcceptRate(); r >= 0 {
				parts = append(parts, fmt.Sprintf("acc %.0f%%", r*100))
			}
		}
		if a.TTFTMS > 0 {
			parts = append(parts, "ttft "+fmtDur(time.Duration(a.TTFTMS)*time.Millisecond))
		}
		if a.Usage.PromptTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s in", humanInt(a.Usage.PromptTokens)))
			if a.Usage.Details.CachedTokens > 0 {
				parts = append(parts, fmt.Sprintf("%s cached", humanInt(a.Usage.Details.CachedTokens)))
			}
		}
	}
	return strings.Join(parts, " · ")
}

// Invalidate forces a re-render (width or theme change).
func (t *Transcript) Invalidate() {
	for _, b := range t.blocks {
		b.dirty = true
	}
}

// ToggleReasoning flips reasoning visibility.
func (t *Transcript) ToggleReasoning() {
	t.showReason = !t.showReason
	t.Invalidate()
}

// ToggleExpandLast expands/collapses the last tool or compaction block.
func (t *Transcript) ToggleExpandLast() {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		b := t.blocks[i]
		if b.kind == bTool || b.kind == bCompacted {
			b.expand = !b.expand
			b.dirty = true
			return
		}
	}
}

// Render returns the full transcript.
func (t *Transcript) Render(th Theme, md Markdown, width int) string {
	var parts []string
	for _, b := range t.blocks {
		if b.dirty || b.width != width {
			b.rendered = t.renderBlock(b, th, md, width)
			b.width, b.dirty = width, false
		}
		if b.rendered != "" {
			parts = append(parts, b.rendered)
		}
	}
	return strings.Join(parts, "\n\n")
}

func (t *Transcript) renderBlock(b *block, th Theme, md Markdown, width int) string {
	switch b.kind {
	case bUser:
		w := width - 2
		lines := strings.Split(ansi.Wrap(b.text, w, ""), "\n")
		if strings.TrimSpace(b.text) == "" {
			lines = nil
		}
		for i, l := range lines {
			lines[i] = th.User.Width(width).Render(l)
		}
		if len(b.atts) > 0 {
			var cards [][]string
			for _, a := range b.atts {
				var data []byte
				if t.media != nil && a.Kind != "video" {
					data, _ = t.media(a)
				}
				cw := min(64, (width-2)/len(b.atts)-2)
				cards = append(cards, mediaCard(th, a.File, a.Name, a.MIME, data, max(16, cw), 16))
			}
			for _, l := range cardRow(cards, 2) {
				lines = append(lines, " "+l)
			}
		}
		return th.Key.Render("›") + "\n" + strings.Join(lines, "\n")
	case bAssistant:
		var out []string
		if b.reasoning != "" {
			if t.showReason {
				r := ansi.Wrap(strings.TrimSpace(b.reasoning), width-2, "")
				var rl []string
				for _, l := range strings.Split(r, "\n") {
					rl = append(rl, th.Subtle.Render("┊ ")+th.Reasoning.Render(l))
				}
				out = append(out, strings.Join(rl, "\n"))
			} else {
				label := fmt.Sprintf("thought · %d words", len(strings.Fields(b.reasoning)))
				if b.streaming && b.text == "" {
					label = "thinking… " + fmt.Sprintf("%d words", len(strings.Fields(b.reasoning)))
				}
				out = append(out, th.Reasoning.Render("✻ "+label))
			}
		}
		if b.text != "" {
			out = append(out, md.Render(strings.TrimSpace(b.text), width))
		}
		if b.streaming {
			out = append(out, th.Subtle.Render("▍"))
		}
		return strings.Join(out, "\n")
	case bTool:
		return t.renderTool(b, th, width)
	case bNotice:
		st := th.Notice
		icon := "·"
		switch b.level {
		case "warn":
			st, icon = th.Notice.Foreground(th.Warn), "!"
		case "error":
			st, icon = th.Error, "✗"
		}
		return st.Render(ansi.Wrap(icon+" "+b.text, width, ""))
	case bFooter:
		d := b.done
		status := ""
		switch d.Status {
		case "ok":
			status = th.ToolOK.Render("✓")
		case "cancelled":
			status = th.Notice.Foreground(th.Warn).Render("■ cancelled")
		default:
			status = th.Error.Render("✗ " + d.Status)
		}
		line := status
		if b.stats != "" {
			line += th.Subtle.Render("  " + b.stats)
		}
		if d.Error != "" {
			line += "\n" + th.Error.Render(ansi.Wrap(d.Error, width, ""))
		}
		return line
	case bCompacted:
		s := th.Dim.Render("⟲ " + b.stats)
		if b.expand {
			s += "\n" + md.Render(b.text, width-2)
		}
		return s
	}
	return ""
}

func (t *Transcript) renderTool(b *block, th Theme, width int) string {
	icon := th.Subtle.Render("◌")
	if b.result != nil {
		if b.result.IsError {
			icon = th.ToolErr.Render("✗")
		} else {
			icon = th.ToolOK.Render("✓")
		}
	} else if !b.started.IsZero() {
		icon = th.Key.Render("●")
	}
	head := icon + " " + th.ToolName.Render(b.tool) + " " + th.ToolArg.Render(ansi.Truncate(argLine(b.tool, b.args), max(10, width-len(b.tool)-4), "…"))
	if b.result != nil && b.result.MS > 500 {
		head += th.Subtle.Render(" " + fmtDur(time.Duration(b.result.MS)*time.Millisecond))
	}
	var body string
	switch {
	case b.result != nil && b.result.Diff != "":
		body = renderDiff(b.result.Diff, th, width-2, b.expand, 24)
		if b.result.IsError {
			body = th.Error.Render(firstLines(b.result.Output, 3)) + "\n" + body
		}
	case b.result != nil:
		n := 4
		if b.expand {
			n = 400
		}
		out := b.result.Output
		if b.tool == "read" && !b.expand && !b.result.IsError {
			out = summarizeRead(b.result)
		}
		body = clipLines(out, n, width-2)
		if b.result.IsError {
			body = th.Error.Render(body)
		} else {
			body = th.Dim.Render(body)
		}
	case b.live.Len() > 0:
		body = th.Dim.Render(tailLines(b.live.String(), 6, width-2))
	}
	if body == "" {
		return head
	}
	var ind []string
	for _, l := range strings.Split(body, "\n") {
		ind = append(ind, th.Subtle.Render("│ ")+l)
	}
	return head + "\n" + strings.Join(ind, "\n")
}

func summarizeRead(r *event.ToolResultP) string {
	if n, ok := r.Meta["lines"].(float64); ok {
		return fmt.Sprintf("%d lines", int(n))
	}
	if n, ok := r.Meta["lines"].(int); ok {
		return fmt.Sprintf("%d lines", n)
	}
	return firstLines(r.Output, 1)
}

// argLine summarizes JSON tool args for a header.
func argLine(tool, args string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return oneLine(args)
	}
	for _, k := range []string{"command", "path", "pattern", "task", "url", "query", "name"} {
		if v, ok := m[k].(string); ok {
			s := oneLine(v)
			if k == "path" {
				s = filepath.Clean(s)
			}
			if g, ok := m["glob"].(string); ok && tool == "grep" {
				s += "  " + g
			}
			return s
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func renderDiff(diff string, th Theme, width int, expand bool, maxLines int) string {
	lines := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++") {
			continue
		}
		l = ansi.Truncate(l, width, "…")
		switch {
		case strings.HasPrefix(l, "@@"):
			out = append(out, th.DiffHunk.Render(l))
		case strings.HasPrefix(l, "+"):
			out = append(out, th.DiffAdd.Render(l))
		case strings.HasPrefix(l, "-"):
			out = append(out, th.DiffDel.Render(l))
		default:
			out = append(out, th.DiffCtx.Render(l))
		}
	}
	if !expand && len(out) > maxLines {
		more := len(out) - maxLines
		out = append(out[:maxLines], th.Subtle.Render(fmt.Sprintf("… %d more lines (ctrl+o expands)", more)))
	}
	return strings.Join(out, "\n")
}

func clipLines(s string, n, width int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	extra := 0
	if len(lines) > n {
		extra = len(lines) - n
		lines = lines[:n]
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(strings.ReplaceAll(l, "\t", "  "), width, "…")
	}
	if extra > 0 {
		lines = append(lines, fmt.Sprintf("… %d more lines", extra))
	}
	return strings.Join(lines, "\n")
}

func tailLines(s string, n, width int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(ansi.Strip(l), width, "…")
	}
	return strings.Join(lines, "\n")
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func fmtDur(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
}

func humanInt(n int) string {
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
