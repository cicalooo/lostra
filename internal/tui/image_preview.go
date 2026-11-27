package tui

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/clipboard"
	"lostra/internal/sessioncrypto"
)

const (
	previewMaxCols = 28
	previewMaxRows = 8
	previewMinCols = 10
	previewMinRows = 4
)

var stagedImagePathRe = regexp.MustCompile(`(?i)(?:~|/)?[^\s"'<>]+\.(?:png|jpe?g|webp|gif|bmp)`)

// StagedImage holds metadata and a high-resolution sub-cell terminal thumbnail
// for an image currently referenced in the prompt input bar.
type StagedImage struct {
	Ref       string
	AbsPath   string
	Name      string
	Format    string
	WidthPx   int
	HeightPx  int
	SizeBytes int64
	FromClip  bool
	ThumbCols int
	Thumbnail string // multi-line Unicode sextant/half-block 24-bit color preview
}

// ExtractStagedImageRefs extracts unique image path/mention tokens from prompt text.
func ExtractStagedImageRefs(text string) []string {
	var refs []string
	seen := make(map[string]struct{})
	add := func(r string) {
		r = strings.TrimSpace(strings.TrimPrefix(r, "@"))
		if r == "" {
			return
		}
		if _, ok := seen[r]; !ok {
			seen[r] = struct{}{}
			refs = append(refs, r)
		}
	}
	for _, m := range mentionRegexp.FindAllStringSubmatch(text, -1) {
		if len(m) >= 2 && isImageExt(filepath.Ext(m[1])) {
			add(m[1])
		}
	}
	for _, m := range stagedImagePathRe.FindAllString(text, -1) {
		add(m)
	}
	return refs
}

// LoadStagedImage resolves rawRef against cwd, reads file info, and builds a
// box-supersampled, aspect-ratio-preserving 2x3 Unicode sextant + half-block preview.
func LoadStagedImage(cwd, rawRef string) (StagedImage, bool) {
	return LoadStagedImageWithCodec(cwd, rawRef, nil)
}

// LoadStagedImageWithCodec resolves rawRef against cwd, transparently decrypts
// encrypted clipboard images when codec is provided, and builds a preview.
func LoadStagedImageWithCodec(cwd, rawRef string, codec *sessioncrypto.Codec) (StagedImage, bool) {
	ref := strings.TrimSpace(strings.TrimPrefix(rawRef, "@"))
	if ref == "" || !isImageExt(filepath.Ext(ref)) {
		return StagedImage{}, false
	}

	absPath := resolveImagePath(cwd, ref)
	if absPath == "" {
		return StagedImage{}, false
	}
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return StagedImage{}, false
	}

	ext := strings.TrimPrefix(strings.ToUpper(filepath.Ext(absPath)), ".")
	if ext == "JPG" {
		ext = "JPEG"
	}

	st := StagedImage{
		Ref:       filepath.ToSlash(ref),
		AbsPath:   absPath,
		Name:      filepath.Base(absPath),
		Format:    ext,
		SizeBytes: info.Size(),
		FromClip:  strings.Contains(filepath.ToSlash(absPath), "/.lostra/clipboard/"),
	}

	if info.Size() <= 16*1024*1024+1024 {
		if data, rErr := clipboard.ReadImageFile(absPath, codec); rErr == nil && len(data) <= 16*1024*1024 {
			st.SizeBytes = int64(len(data))
			if img, fmtName, dErr := image.Decode(bytes.NewReader(data)); dErr == nil {
				b := img.Bounds()
				st.WidthPx = b.Dx()
				st.HeightPx = b.Dy()
				if fmtName != "" {
					st.Format = strings.ToUpper(fmtName)
				}
				cols, rows := fitThumbnailGrid(st.WidthPx, st.HeightPx)
				st.ThumbCols = cols
				st.Thumbnail = renderSextantThumbnail(img, cols, rows)
			} else {
				st.WidthPx, st.HeightPx = fallbackImageDimensions(data, ext)
			}
		}
	}
	if st.Thumbnail == "" {
		st.ThumbCols = previewMinCols
		st.Thumbnail = fallbackThumbnailBox(ext)
	}
	return st, true
}

// RenderStagedImages renders file metadata and high-detail thumbnail previews
// directly above the chat input box.
func RenderStagedImages(images []StagedImage, width int, theme Theme) string {
	if len(images) == 0 {
		return ""
	}
	boxWidth := max(24, width)
	innerW := max(16, boxWidth-3)

	var blocks []string
	limit := min(len(images), 3)
	for i := 0; i < limit; i++ {
		im := images[i]
		kindLabel := "Image Attached"
		if im.FromClip {
			kindLabel = "Clipboard Image"
		}
		dimStr := "unknown px"
		if im.WidthPx > 0 && im.HeightPx > 0 {
			dimStr = fmt.Sprintf("%d×%d px", im.WidthPx, im.HeightPx)
		}
		thumbW := im.ThumbCols
		if thumbW <= 0 {
			thumbW = previewMinCols
		}
		infoMaxW := max(14, innerW-thumbW-3)
		header := lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true).Render("📎 "+kindLabel+": ") +
			lipgloss.NewStyle().Foreground(theme.TextPrimary).Bold(true).Render(ansi.Truncate(im.Name, max(8, infoMaxW-18), "…"))
		pathLine := lipgloss.NewStyle().Foreground(theme.TextMuted).Render("File: " + ansi.Truncate(im.Ref, max(8, infoMaxW-6), "…"))
		metaLine := lipgloss.NewStyle().Foreground(theme.TextMuted).Render(fmt.Sprintf("%s  •  %s  •  %s", im.Format, dimStr, formatByteSize(im.SizeBytes)))
		hintLine := lipgloss.NewStyle().Foreground(theme.TextDim).Render("Staged for vision prompt (delete @ref to detach)")

		infoBlock := strings.Join([]string{header, pathLine, metaLine, hintLine}, "\n")
		row := lipgloss.JoinHorizontal(lipgloss.Top, im.Thumbnail, "  ", infoBlock)
		blocks = append(blocks, row)
	}
	if len(images) > limit {
		blocks = append(blocks, lipgloss.NewStyle().Foreground(theme.TextDim).Render(
			fmt.Sprintf("+ %d more staged image(s)", len(images)-limit),
		))
	}
	return theme.RenderCard(theme.AccentExplore, boxWidth, strings.Join(blocks, "\n"))
}

// fitThumbnailGrid picks terminal (cols, rows) preserving image aspect ratio
// assuming a standard ~1:2 terminal character aspect ratio.
func fitThumbnailGrid(srcW, srcH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return 16, 6
	}
	// Each terminal cell is ~1 unit wide and ~2 units tall in visual pixels.
	targetVisualRatio := float64(srcW) / float64(srcH)
	cols := previewMaxCols
	rows := int(float64(cols)/(2.0*targetVisualRatio) + 0.5)
	if rows > previewMaxRows {
		rows = previewMaxRows
		cols = int(float64(rows)*2.0*targetVisualRatio + 0.5)
	}
	if cols > previewMaxCols {
		cols = previewMaxCols
	}
	if cols < previewMinCols {
		cols = previewMinCols
	}
	if rows < previewMinRows {
		rows = previewMinRows
	}
	return cols, rows
}

// renderSextantThumbnail downsamples img via box-integration onto a (cols*2)x(rows*3)
// sub-pixel grid and solves the best 2-color Unicode sextant (2x3) or half-block
// (1x2) glyph per terminal cell.
func renderSextantThumbnail(img image.Image, cols, rows int) string {
	subW := cols * 2
	subH := rows * 3
	grid := downsampleBox(img, subW, subH)
	if len(grid) == 0 {
		return ""
	}

	lines := make([]string, 0, rows)
	for r := 0; r < rows; r++ {
		var sb strings.Builder
		for c := 0; c < cols; c++ {
			var cell [6][3]uint8
			for dy := 0; dy < 3; dy++ {
				for dx := 0; dx < 2; dx++ {
					cell[dy*2+dx] = grid[(r*3+dy)*subW+(c*2+dx)]
				}
			}
			ch, fg, bg := solveCellSextant(cell)
			fmt.Fprintf(&sb, "\x1b[38;2;%d;%d;%d;48;2;%d;%d;%dm%c", fg[0], fg[1], fg[2], bg[0], bg[1], bg[2], ch)
		}
		sb.WriteString("\x1b[0m")
		lines = append(lines, sb.String())
	}
	return strings.Join(lines, "\n")
}

// downsampleBox averages source pixels in each target sub-pixel box using
// bounded stride sampling for fast anti-aliased downscaling even on 4K images.
func downsampleBox(img image.Image, dstW, dstH int) [][3]uint8 {
	b := img.Bounds()
	srcW := b.Dx()
	srcH := b.Dy()
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return nil
	}
	out := make([][3]uint8, dstW*dstH)
	for dy := 0; dy < dstH; dy++ {
		y0 := b.Min.Y + (dy*srcH)/dstH
		y1 := b.Min.Y + ((dy+1)*srcH)/dstH
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > b.Max.Y {
			y1 = b.Max.Y
		}
		stepY := max(1, (y1-y0)/8)

		for dx := 0; dx < dstW; dx++ {
			x0 := b.Min.X + (dx*srcW)/dstW
			x1 := b.Min.X + ((dx+1)*srcW)/dstW
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > b.Max.X {
				x1 = b.Max.X
			}
			stepX := max(1, (x1-x0)/8)

			var sumR, sumG, sumB, count uint64
			for sy := y0; sy < y1; sy += stepY {
				for sx := x0; sx < x1; sx += stepX {
					r, g, bl := sampleOpaqueRGB(img.At(sx, sy))
					sumR += uint64(r)
					sumG += uint64(g)
					sumB += uint64(bl)
					count++
				}
			}
			if count == 0 {
				count = 1
			}
			out[dy*dstW+dx] = [3]uint8{
				uint8(sumR / count),
				uint8(sumG / count),
				uint8(sumB / count),
			}
		}
	}
	return out
}

// solveCellSextant finds the optimal 2-color partition across the 6 sub-pixels
// of a 2x3 cell, comparing 2-means sextant bitmasks against a 1x2 half-block.
func solveCellSextant(px [6][3]uint8) (rune, [3]uint8, [3]uint8) {
	// Find the two most distant sub-pixels as 2-means seeds.
	bestDist := -1
	seedA, seedB := px[0], px[0]
	for i := 0; i < 6; i++ {
		for j := i + 1; j < 6; j++ {
			d := colorDistSq(px[i], px[j])
			if d > bestDist {
				bestDist = d
				seedA = px[i]
				seedB = px[j]
			}
		}
	}
	if bestDist <= 0 {
		return ' ', seedA, seedA
	}

	// Run 2 iterations of 2-means clustering on the 6 sub-pixels.
	cA, cB := seedA, seedB
	var mask uint8
	for iter := 0; iter < 2; iter++ {
		var sumA, sumB [3]int
		var cntA, cntB int
		mask = 0
		for i := 0; i < 6; i++ {
			if colorDistSq(px[i], cA) <= colorDistSq(px[i], cB) {
				mask |= 1 << uint(i)
				sumA[0] += int(px[i][0])
				sumA[1] += int(px[i][1])
				sumA[2] += int(px[i][2])
				cntA++
			} else {
				sumB[0] += int(px[i][0])
				sumB[1] += int(px[i][1])
				sumB[2] += int(px[i][2])
				cntB++
			}
		}
		if cntA > 0 {
			cA = [3]uint8{uint8(sumA[0] / cntA), uint8(sumA[1] / cntA), uint8(sumA[2] / cntA)}
		}
		if cntB > 0 {
			cB = [3]uint8{uint8(sumB[0] / cntB), uint8(sumB[1] / cntB), uint8(sumB[2] / cntB)}
		}
	}

	sextErr := 0
	for i := 0; i < 6; i++ {
		if mask&(1<<uint(i)) != 0 {
			sextErr += colorDistSq(px[i], cA)
		} else {
			sextErr += colorDistSq(px[i], cB)
		}
	}

	// Also evaluate a clean horizontal half-block ('▀', top 3 vs bottom 3).
	topAvg := avgColors(px[0], px[1], px[2])
	botAvg := avgColors(px[3], px[4], px[5])
	halfErr := 0
	for i := 0; i < 3; i++ {
		halfErr += colorDistSq(px[i], topAvg)
		halfErr += colorDistSq(px[i+3], botAvg)
	}

	if halfErr < sextErr {
		return '▀', topAvg, botAvg
	}
	return sextantRune(mask), cA, cB
}

func sextantRune(mask uint8) rune {
	switch {
	case mask == 0:
		return ' '
	case mask == 21:
		return '▌'
	case mask == 42:
		return '▐'
	case mask == 63:
		return '█'
	case mask < 21:
		return rune(0x1FB00 + int(mask) - 1)
	case mask < 42:
		return rune(0x1FB00 + int(mask) - 2)
	default:
		return rune(0x1FB00 + int(mask) - 3)
	}
}

func avgColors(a, b, c [3]uint8) [3]uint8 {
	return [3]uint8{
		uint8((int(a[0]) + int(b[0]) + int(c[0])) / 3),
		uint8((int(a[1]) + int(b[1]) + int(c[1])) / 3),
		uint8((int(a[2]) + int(b[2]) + int(c[2])) / 3),
	}
}

func colorDistSq(a, b [3]uint8) int {
	dr := int(a[0]) - int(b[0])
	dg := int(a[1]) - int(b[1])
	db := int(a[2]) - int(b[2])
	// Perceptual luma-weighted RGB distance squared.
	return 2*dr*dr + 4*dg*dg + db*db
}

func sampleOpaqueRGB(c color.Color) (uint8, uint8, uint8) {
	r16, g16, b16, a16 := c.RGBA()
	if a16 == 0 {
		// Dark neutral fallback for transparent pixels.
		return 20, 27, 41
	}
	// Blend premultiplied RGBA over dark card surface (20, 27, 41).
	const bgR, bgG, bgB = 20, 27, 41
	invA := 65535 - a16
	r := uint8((r16 + bgR*invA/255) >> 8)
	g := uint8((g16 + bgG*invA/255) >> 8)
	b := uint8((b16 + bgB*invA/255) >> 8)
	return r, g, b
}

func fallbackThumbnailBox(ext string) string {
	label := ext
	if len(label) > 6 {
		label = label[:6]
	}
	pad := strings.Repeat(" ", max(0, (previewMinCols-len(label))/2))
	top := "┌" + strings.Repeat("─", previewMinCols-2) + "┐"
	mid := "│" + pad + label + strings.Repeat(" ", max(0, previewMinCols-2-len(pad)-len(label))) + "│"
	empty := "│" + strings.Repeat(" ", previewMinCols-2) + "│"
	bot := "└" + strings.Repeat("─", previewMinCols-2) + "┘"
	return strings.Join([]string{top, mid, empty, bot}, "\n")
}

func fallbackImageDimensions(data []byte, ext string) (int, int) {
	// BMP: width @ 18..22, height @ 22..26 (little-endian int32).
	if ext == "BMP" && len(data) >= 26 && data[0] == 'B' && data[1] == 'M' {
		w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
		h := int(int32(binary.LittleEndian.Uint32(data[22:26])))
		if h < 0 {
			h = -h
		}
		if w > 0 && h > 0 {
			return w, h
		}
	}
	// WebP VP8X: width-1 @ 24..27, height-1 @ 27..30.
	if ext == "WEBP" && len(data) >= 30 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		if string(data[12:16]) == "VP8X" {
			w := 1 + int(data[24]) + int(data[25])<<8 + int(data[26])<<16
			h := 1 + int(data[27]) + int(data[28])<<8 + int(data[29])<<16
			return w, h
		}
		if string(data[12:16]) == "VP8 " && len(data) >= 30 {
			w := int(binary.LittleEndian.Uint16(data[26:28])) & 0x3fff
			h := int(binary.LittleEndian.Uint16(data[28:30])) & 0x3fff
			return w, h
		}
	}
	return 0, 0
}

func resolveImagePath(cwd, ref string) string {
	expanded := ref
	if expanded == "~" || strings.HasPrefix(expanded, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if expanded == "~" {
				expanded = home
			} else {
				expanded = filepath.Join(home, expanded[2:])
			}
		}
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded)
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	absRoot, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(expanded)
	}
	return filepath.Clean(filepath.Join(absRoot, expanded))
}

func isImageExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp":
		return true
	default:
		return false
	}
}

func formatByteSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024.0*1024.0))
	}
}
