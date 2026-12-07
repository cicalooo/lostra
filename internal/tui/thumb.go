package tui

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	_ "image/gif"  // decoders
	_ "image/jpeg" // for
	"image/png"    // previews
	"os"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Image preview modes.
const (
	imagesKitty  = "kitty"  // Kitty graphics with Unicode placeholders: full resolution
	imagesBlocks = "blocks" // truecolor half blocks: works everywhere
	imagesOff    = "off"
)

// imageMode is chosen once at startup (see detectImageMode).
var imageMode = imagesBlocks

// detectImageMode resolves ui.images. "auto" picks Kitty graphics on
// terminals known to support Unicode placeholders, outside multiplexers.
func detectImageMode(setting string) string {
	switch setting {
	case imagesKitty, imagesBlocks, imagesOff:
		return setting
	}
	if os.Getenv("TMUX") != "" || os.Getenv("ZELLIJ") != "" || strings.HasPrefix(os.Getenv("TERM"), "screen") {
		return imagesBlocks
	}
	switch strings.ToLower(os.Getenv("TERM_PROGRAM")) {
	case "kwi", "ghostty", "kitty":
		return imagesKitty
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" || os.Getenv("GHOSTTY_RESOURCES_DIR") != "" || strings.Contains(os.Getenv("TERM"), "kitty") {
		return imagesKitty
	}
	return imagesBlocks
}

// decoded caches decoded images by key.
var decoded sync.Map // key -> decodedImage

type decodedImage struct {
	img image.Image
	err error
}

func decodeCached(key string, data []byte) (image.Image, error) {
	ck := fmt.Sprintf("%s|%d", key, len(data))
	if v, ok := decoded.Load(ck); ok {
		d := v.(decodedImage)
		return d.img, d.err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	decoded.Store(ck, decodedImage{img, err})
	return img, err
}

// thumb is a rendered preview.
type thumb struct {
	lines  []string
	iw, ih int
	err    error
}

var thumbCache sync.Map // key -> *thumb

// thumbnail renders data into at most maxW×maxH cells in the current mode.
func thumbnail(key string, data []byte, maxW, maxH int) *thumb {
	ck := fmt.Sprintf("%s|%s|%d|%d|%d", imageMode, key, len(data), maxW, maxH)
	if v, ok := thumbCache.Load(ck); ok {
		return v.(*thumb)
	}
	t := &thumb{}
	img, err := decodeCached(key, data)
	switch {
	case err != nil:
		t.err = err
	case img.Bounds().Dx() == 0 || img.Bounds().Dy() == 0 || maxW < 1 || maxH < 1:
		t.err = fmt.Errorf("empty image")
	default:
		t.iw, t.ih = img.Bounds().Dx(), img.Bounds().Dy()
		cols, rows := fitCells(t.iw, t.ih, maxW, maxH)
		if imageMode == imagesKitty {
			t.lines = kittyLines(ck, img, cols, rows)
		} else {
			t.lines = blockLines(img, cols, rows)
		}
	}
	thumbCache.Store(ck, t)
	return t
}

// fitCells sizes an image into a cell box, assuming cells twice as tall as wide.
func fitCells(iw, ih, maxW, maxH int) (cols, rows int) {
	cols = min(maxW, max(1, iw/8)) // don't blow tiny images up past ~8px per cell
	rows = max(1, (cols*ih+iw)/(2*iw))
	if rows > maxH {
		rows = maxH
		cols = max(1, min(maxW, (2*rows*iw+ih/2)/ih))
	}
	return cols, rows
}

// --- Kitty graphics (Unicode placeholders) ---------------------------------

var (
	kittyMu      sync.Mutex
	kittyPending []string         // transmissions not yet written to the terminal
	kittyIDs     = map[int]bool{} // images sent this run
)

// kittyLines transmits the image (once) and returns placeholder rows. Each
// cell is U+10EEEE + row and column diacritics, coloured with the image id,
// so the terminal draws the image there and it scrolls like text.
func kittyLines(key string, img image.Image, cols, rows int) []string {
	h := fnv.New32a()
	h.Write([]byte(key))
	id := int(h.Sum32()&0xFFFFFF) | 1
	kittyMu.Lock()
	if !kittyIDs[id] {
		kittyIDs[id] = true
		kittyPending = append(kittyPending, kittyTransmit(id, img, cols, rows))
	}
	kittyMu.Unlock()
	fg := fmt.Sprintf("\x1b[38;2;%d;%d;%dm", id>>16&0xFF, id>>8&0xFF, id&0xFF)
	lines := make([]string, rows)
	var sb strings.Builder
	for r := 0; r < rows; r++ {
		sb.Reset()
		sb.WriteString(fg)
		for c := 0; c < cols; c++ {
			sb.WriteRune(kitty.Placeholder)
			sb.WriteRune(kitty.Diacritic(r))
			sb.WriteRune(kitty.Diacritic(c))
		}
		sb.WriteString("\x1b[39m")
		lines[r] = sb.String()
	}
	return lines
}

// kittyTransmit encodes the image as PNG (downscaled to about 24×48 px per
// cell, enough for HiDPI) and builds transmit + virtual-placement commands.
func kittyTransmit(id int, img image.Image, cols, rows int) string {
	b := img.Bounds()
	maxPW, maxPH := min(2048, cols*24), min(2048, rows*48)
	if b.Dx() > maxPW || b.Dy() > maxPH {
		sw, sh := maxPW, b.Dy()*maxPW/b.Dx()
		if sh > maxPH {
			sw, sh = b.Dx()*maxPH/b.Dy(), maxPH
		}
		img = scale(img, max(1, sw), max(1, sh))
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	_ = enc.Encode(&buf, img)
	data := base64.StdEncoding.EncodeToString(buf.Bytes())
	var out strings.Builder
	for i := 0; i < len(data); i += kitty.MaxChunkSize {
		end := min(len(data), i+kitty.MaxChunkSize)
		more := "m=1"
		if end == len(data) {
			more = "m=0"
		}
		if i == 0 {
			out.WriteString(ansi.KittyGraphics([]byte(data[i:end]), "a=t", "f=100", "t=d", fmt.Sprintf("i=%d", id), "q=2", more))
		} else {
			out.WriteString(ansi.KittyGraphics([]byte(data[i:end]), more))
		}
	}
	out.WriteString(ansi.KittyGraphics(nil, "a=p", "U=1", fmt.Sprintf("i=%d", id), fmt.Sprintf("c=%d", cols), fmt.Sprintf("r=%d", rows), "q=2"))
	return out.String()
}

// takeKittyPending returns queued transmissions (to write before the frame
// that shows their placeholders).
func takeKittyPending() string {
	kittyMu.Lock()
	defer kittyMu.Unlock()
	s := strings.Join(kittyPending, "")
	kittyPending = nil
	return s
}

// kittyCleanup frees every image sent this run.
func kittyCleanup() string {
	kittyMu.Lock()
	defer kittyMu.Unlock()
	var sb strings.Builder
	for id := range kittyIDs {
		sb.WriteString(ansi.KittyGraphics(nil, "a=d", "d=I", fmt.Sprintf("i=%d", id), "q=2"))
	}
	kittyIDs = map[int]bool{}
	return sb.String()
}

// --- half blocks -------------------------------------------------------------

// blockLines resamples (Catmull-Rom) to cols × 2·rows pixels and draws each
// cell as "▀" with the upper pixel as foreground and the lower as background.
func blockLines(img image.Image, cols, rows int) []string {
	px := scale(img, cols, rows*2)
	lines := make([]string, rows)
	var sb strings.Builder
	for r := 0; r < rows; r++ {
		sb.Reset()
		for c := 0; c < cols; c++ {
			u, l := px.RGBAAt(c, 2*r), px.RGBAAt(c, 2*r+1)
			fmt.Fprintf(&sb, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀", u.R, u.G, u.B, l.R, l.G, l.B)
		}
		sb.WriteString("\x1b[0m")
		lines[r] = sb.String()
	}
	return lines
}

// scale resizes with Catmull-Rom over a dark backdrop (for transparency).
func scale(img image.Image, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.RGBA{0x1e, 0x1e, 0x1e, 0xff}}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	return dst
}

// --- cards -------------------------------------------------------------------

// mediaCard renders a preview with a caption below; videos, undecodable
// images and ui.images: off get a placeholder.
func mediaCard(th Theme, key, name, mime string, data []byte, maxW, maxH int) []string {
	caption := name
	var lines []string
	if strings.HasPrefix(mime, "image/") && data != nil {
		img, err := decodeCached(key, data)
		if err == nil {
			caption = fmt.Sprintf("%s · %d×%d", name, img.Bounds().Dx(), img.Bounds().Dy())
			if imageMode != imagesOff {
				if t := thumbnail(key, data, maxW, maxH); t.err == nil {
					lines = append(lines, t.lines...)
				}
			}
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
		caption += " · " + humanBytes(len(data))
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
