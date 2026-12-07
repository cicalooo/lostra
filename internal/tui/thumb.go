package tui

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"  // decoders
	_ "image/jpeg" // for
	_ "image/png"  // thumbnails
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"
)

// thumb is a rendered image preview.
type thumb struct {
	lines  []string // ANSI truecolor half-block rows
	w      int      // cells
	iw, ih int      // source pixels
	err    error
}

var thumbCache sync.Map // key -> *thumb

// thumbnail renders data into at most maxW×maxH cells using "▀" half blocks
// (one cell = two vertical pixels). Results are cached by key.
func thumbnail(key string, data []byte, maxW, maxH int) *thumb {
	ck := fmt.Sprintf("%s|%d|%d|%d", key, len(data), maxW, maxH)
	if v, ok := thumbCache.Load(ck); ok {
		return v.(*thumb)
	}
	t := renderThumb(data, maxW, maxH)
	thumbCache.Store(ck, t)
	return t
}

func renderThumb(data []byte, maxW, maxH int) *thumb {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return &thumb{err: err}
	}
	b := img.Bounds()
	iw, ih := b.Dx(), b.Dy()
	if iw == 0 || ih == 0 || maxW < 1 || maxH < 1 {
		return &thumb{err: fmt.Errorf("empty image"), iw: iw, ih: ih}
	}
	// target pixel grid: w columns × 2h rows, aspect preserved
	pw, ph := maxW, maxH*2
	if iw*ph > ih*pw {
		ph = max(2, ih*pw/iw)
	} else {
		pw = max(1, iw*ph/ih)
	}
	if ph%2 == 1 {
		ph++
	}
	px := make([][3]uint8, pw*ph)
	for y := 0; y < ph; y++ {
		y0, y1 := b.Min.Y+y*ih/ph, b.Min.Y+(y+1)*ih/ph
		y1 = max(y1, y0+1)
		for x := 0; x < pw; x++ {
			x0, x1 := b.Min.X+x*iw/pw, b.Min.X+(x+1)*iw/pw
			x1 = max(x1, x0+1)
			px[y*pw+x] = average(img, x0, y0, x1, y1)
		}
	}
	t := &thumb{w: pw, iw: iw, ih: ih}
	var sb strings.Builder
	for y := 0; y < ph; y += 2 {
		sb.Reset()
		for x := 0; x < pw; x++ {
			u, l := px[y*pw+x], px[(y+1)*pw+x]
			fmt.Fprintf(&sb, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀", u[0], u[1], u[2], l[0], l[1], l[2])
		}
		sb.WriteString("\x1b[0m")
		t.lines = append(t.lines, sb.String())
	}
	return t
}

// average box-filters a region (sampling at most 8×8 points), blending
// transparency over a dark background.
func average(img image.Image, x0, y0, x1, y1 int) [3]uint8 {
	sx, sy := max(1, (x1-x0)/8), max(1, (y1-y0)/8)
	var r, g, bl, n uint64
	for y := y0; y < y1; y += sy {
		for x := x0; x < x1; x += sx {
			cr, cg, cb, ca := img.At(x, y).RGBA()
			const bg = 0x1e1e * 1 // dark backdrop for transparent pixels
			inv := 0xffff - uint64(ca)
			r += uint64(cr) + inv*bg/0xffff
			g += uint64(cg) + inv*bg/0xffff
			bl += uint64(cb) + inv*bg/0xffff
			n++
		}
	}
	return [3]uint8{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8)}
}

// mediaCard renders a thumbnail with a caption below it; videos and
// undecodable images get a placeholder.
func mediaCard(th Theme, key, name, mime string, data []byte, maxW, maxH int) []string {
	caption := name
	var lines []string
	if strings.HasPrefix(mime, "image/") && data != nil {
		t := thumbnail(key, data, maxW, maxH)
		if t.err == nil {
			lines = append(lines, t.lines...)
			caption = fmt.Sprintf("%s · %d×%d", name, t.iw, t.ih)
		}
	}
	if len(lines) == 0 {
		icon := "▣ image"
		if strings.HasPrefix(mime, "video/") {
			icon = "▶ video"
		}
		lines = append(lines, th.Key.Render(icon))
	}
	if data != nil {
		caption += fmt.Sprintf(" · %s", humanBytes(len(data)))
	}
	return append(lines, th.Dim.Render(truncate(caption, max(maxW, 16))))
}

func humanBytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n/1024)
	}
	return fmt.Sprintf("%d B", n)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// cardRow lays cards side by side with a gap, padding each to its width.
func cardRow(cards [][]string, gap int) []string {
	h := 0
	widths := make([]int, len(cards))
	for i, c := range cards {
		h = max(h, len(c))
		for _, l := range c {
			widths[i] = max(widths[i], ansi.StringWidth(l))
		}
	}
	out := make([]string, h)
	for row := 0; row < h; row++ {
		var sb strings.Builder
		for i, c := range cards {
			if i > 0 {
				sb.WriteString(strings.Repeat(" ", gap))
			}
			l := ""
			if row < len(c) {
				l = c[row]
			}
			sb.WriteString(l + strings.Repeat(" ", max(0, widths[i]-ansi.StringWidth(l))))
		}
		out[row] = strings.TrimRight(sb.String(), " ")
	}
	return out
}
