package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"lostra/internal/basalt"
	"lostra/internal/commands"
	"lostra/internal/session"
)

// picker is a filterable list used by modals and completions.
type picker struct {
	items  []pickItem
	filter string
	cursor int
}

type pickItem struct {
	key, label, detail string
}

func (p *picker) visible() []pickItem {
	if p.filter == "" {
		return p.items
	}
	f := strings.ToLower(p.filter)
	type scored struct {
		it    pickItem
		score int
	}
	var out []scored
	for _, it := range p.items {
		if s := fuzzy(strings.ToLower(it.label+" "+it.key), f); s >= 0 {
			out = append(out, scored{it, s})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score < out[j].score })
	res := make([]pickItem, len(out))
	for i, s := range out {
		res[i] = s.it
	}
	return res
}

// fuzzy returns a match score (lower is better) or -1.
func fuzzy(s, pat string) int {
	if i := strings.Index(s, pat); i >= 0 {
		return i
	}
	score, pos := 1000, 0
	for _, r := range pat {
		i := strings.IndexRune(s[pos:], r)
		if i < 0 {
			return -1
		}
		score += i
		pos += i + 1
	}
	return score
}

func (p *picker) move(d int) {
	n := len(p.visible())
	if n == 0 {
		p.cursor = 0
		return
	}
	p.cursor = (p.cursor + d + n) % n
}

func (p *picker) selected() (pickItem, bool) {
	v := p.visible()
	if p.cursor >= len(v) || p.cursor < 0 {
		return pickItem{}, false
	}
	return v[p.cursor], true
}

func (p *picker) render(th Theme, width, rows int) string {
	v := p.visible()
	if p.cursor >= len(v) {
		p.cursor = max(0, len(v)-1)
	}
	start := 0
	if p.cursor >= rows {
		start = p.cursor - rows + 1
	}
	var lines []string
	for i := start; i < len(v) && i < start+rows; i++ {
		it := v[i]
		label := ansi.Truncate(it.label, width/2, "…")
		line := padRight(label, min(width/2, max(12, ansi.StringWidth(label))))
		if it.detail != "" {
			line += "  " + th.Dim.Render(ansi.Truncate(it.detail, max(0, width-ansi.StringWidth(line)-4), "…"))
		}
		if i == p.cursor {
			line = th.Selected.Render(padRight(line, width-2))
		}
		lines = append(lines, line)
	}
	if len(v) == 0 {
		lines = append(lines, th.Dim.Render("no matches"))
	}
	return strings.Join(lines, "\n")
}

type modalKind int

const (
	modalNone modalKind = iota
	modalSessions
	modalPills
	modalHelp
	modalEngine
)

func sessionItems(metas []session.Meta, current string) []pickItem {
	var out []pickItem
	for _, m := range metas {
		title := m.Title
		if title == "" {
			title = m.Preview
		}
		if title == "" {
			title = "(untitled)"
		}
		if m.ID == current {
			title = "● " + title
		}
		detail := fmt.Sprintf("%s · %d turns", ago(m.Updated), m.Turns)
		if m.Parent != "" {
			detail += " · fork"
		}
		out = append(out, pickItem{key: m.ID, label: title, detail: detail})
	}
	return out
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.IsZero():
		return "?"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Local().Format("Jan 2")
	}
}

func helpText(th Theme) string {
	keys := [][2]string{
		{"enter", "send (queues while busy)"}, {"alt+enter / ctrl+j", "newline"},
		{"esc", "cancel turn / close panel"}, {"ctrl+c", "cancel · clear · quit"},
		{"ctrl+g", "answer now (stop thinking)"}, {"ctrl+t", "cycle reasoning effort"},
		{"shift+tab", "cycle role"}, {"ctrl+o", "expand last tool/diff"},
		{"ctrl+y", "show/hide reasoning"}, {"ctrl+r", "sessions"},
		{"ctrl+p", "pinned files"}, {"ctrl+e", "engine panel"},
		{"ctrl+v", "paste image from clipboard"}, {"@path", "attach image/video or mention file"},
		{"pgup/pgdn, wheel", "scroll"}, {"up/down", "prompt history"},
	}
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", th.Key.Render(padRight(k[0], 20)), th.Dim.Render(k[1]))
	}
	b.WriteString("\n")
	for _, c := range commands.All() {
		args := ""
		if c.Args != "" {
			args = " " + th.Subtle.Render(c.Args)
		}
		fmt.Fprintf(&b, "%s %s%s\n", th.Key.Render(padRight("/"+c.Name, 20)), th.Dim.Render(c.Help), args)
	}
	return strings.TrimRight(b.String(), "\n")
}

func engineText(th Theme, s *basalt.Snapshot, model basalt.Model, url, log string, width int) string {
	var b strings.Builder
	kv := func(k, v string) {
		fmt.Fprintf(&b, "%s %s\n", th.StatusKey.Render(padRight(k, 14)), th.StatusVal.Render(v))
	}
	kv("server", url)
	kv("model", fmt.Sprintf("%s · ctx %s · %s", model.ID, humanInt(model.MaxModelLen), strings.Join(model.Architecture.InputModalities, "+")))
	if s != nil {
		kv("state", s.Live.State)
		if s.Live.TokS != nil {
			kv("decode", fmt.Sprintf("%.1f tok/s", *s.Live.TokS))
		}
		if s.Live.PrefillTokSMean != nil {
			kv("prefill", fmt.Sprintf("%.0f tok/s (mean)", *s.Live.PrefillTokSMean))
		}
		if s.Engine.ExpertSlots != nil {
			v := fmt.Sprint(*s.Engine.ExpertSlots)
			if s.Engine.ExpertTotal != nil {
				v += fmt.Sprintf(" / %d experts", *s.Engine.ExpertTotal)
			}
			kv("expert cache", v)
		}
		for _, g := range s.Hardware.GPUs {
			v := g.Name
			if g.MemUsed != nil && g.MemTotal != nil {
				v += fmt.Sprintf(" · %.1f/%.1f GiB", float64(*g.MemUsed)/(1<<30), float64(*g.MemTotal)/(1<<30))
			}
			if g.Util != nil {
				v += fmt.Sprintf(" · %.0f%% util", *g.Util)
			}
			if g.Temp != nil {
				v += fmt.Sprintf(" · %.0f°C", *g.Temp)
			}
			if g.Power != nil {
				v += fmt.Sprintf(" · %.0f W", *g.Power)
			}
			kv(fmt.Sprintf("gpu %d", g.Index), v)
		}
		if s.Hardware.RAMUsed != nil && s.Hardware.RAMTotal != nil {
			kv("ram", fmt.Sprintf("%.1f/%.1f GiB", float64(*s.Hardware.RAMUsed)/(1<<30), float64(*s.Hardware.RAMTotal)/(1<<30)))
		}
		for i, r := range s.Requests {
			if i == 5 {
				break
			}
			v := ""
			if r.DecodeTokS != nil {
				v += fmt.Sprintf("%.1f tok/s", *r.DecodeTokS)
			}
			if r.TTFT != nil {
				v += fmt.Sprintf(" · ttft %.1fs", *r.TTFT)
			}
			if r.HitRate != nil {
				v += fmt.Sprintf(" · hit %.0f%%", *r.HitRate*100)
			}
			if r.PCIeShare != nil {
				v += fmt.Sprintf(" · pcie %.0f%%", *r.PCIeShare*100)
			}
			kv(fmt.Sprintf("request -%d", i), v)
		}
	}
	if log != "" {
		b.WriteString("\n" + th.Dim.Render("engine log") + "\n")
		b.WriteString(th.Subtle.Render(tailLines(log, 12, width-4)))
	}
	b.WriteString("\n\n" + th.Key.Render("s") + th.Dim.Render(" sleep  ") + th.Key.Render("w") + th.Dim.Render(" wake  ") +
		th.Key.Render("r") + th.Dim.Render(" restart  ") + th.Key.Render("esc") + th.Dim.Render(" close"))
	return b.String()
}

// fileCompletions lists workspace files matching an @ prefix.
func fileCompletions(ws, prefix string, limit int) []pickItem {
	dir, base := filepath.Split(prefix)
	abs := filepath.Join(ws, dir)
	if filepath.IsAbs(prefix) {
		abs = dir
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []pickItem
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(name), strings.ToLower(base)) {
			continue
		}
		p := dir + name
		detail := ""
		if e.IsDir() {
			p += "/"
			detail = "dir"
		} else if mediaMIME(name) != "" {
			detail = "attach " + mediaMIME(name)
		}
		out = append(out, pickItem{key: p, label: p, detail: detail})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// mediaMIME returns the MIME type for image/video files lostra can attach.
func mediaMIME(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".mp4":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	}
	return ""
}
