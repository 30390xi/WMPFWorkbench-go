package login

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strings"
)

const (
	qrQuietZone      = 2
	fallbackMaxGrid  = 64
	ansiBlackOnWhite = "\x1b[30;107m"
	ansiReset        = "\x1b[0m"
)

// DecodeQRImage decodes a PNG or JPEG QR image and extracts its boolean module
// matrix (true = dark module, false = light module), without quiet-zone border.
// For standard QR images it detects the exact 21+4k module grid from the
// top-left finder pattern; otherwise it falls back to box-averaged downsampling.
func DecodeQRImage(data []byte) ([][]bool, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode QR image: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("QR image is empty")
	}

	luma := make([]uint8, w*h)
	minL, maxL := uint8(255), uint8(0)
	for y := range h {
		rowOff := y * w
		for x := range w {
			r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			// Composite premultiplied RGBA over white so transparent margins stay light.
			invA := 65535 - a
			r8 := (r + invA) >> 8
			g8 := (g + invA) >> 8
			b8 := (bl + invA) >> 8
			lum := uint8((299*r8 + 587*g8 + 114*b8 + 500) / 1000)
			luma[rowOff+x] = lum
			if lum < minL {
				minL = lum
			}
			if lum > maxL {
				maxL = lum
			}
		}
	}
	if int(maxL)-int(minL) < 16 {
		return nil, errors.New("QR image has insufficient contrast")
	}
	thresh := uint8((int(minL) + int(maxL)) / 2)
	dark := func(x, y int) bool { return luma[y*w+x] < thresh }

	minX, minY, maxX, maxY := w, h, -1, -1
	for y := range h {
		for x := range w {
			if dark(x, y) {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < minX || maxY < minY {
		return nil, errors.New("QR image contains no dark modules")
	}

	if grid, ok := extractQRGrid(luma, w, minX, minY, maxX, maxY, thresh); ok {
		return grid, nil
	}
	return downsampleGrid(luma, w, minX, minY, maxX, maxY, thresh), nil
}

// RenderHalfBlocks formats a boolean module matrix (true = dark, false = light)
// with a quiet-zone border using Unicode half-block characters so each cell
// encodes two vertical modules with roughly 1:1 square aspect ratio.
// When ansi is true, every row sets explicit black foreground on bright-white
// background so the code scans identically on light and dark terminals.
// When ansi is false, plain Unicode half-blocks use white-foreground polarity
// (light = █, dark = space) for readability on dark terminals and in logs.
func RenderHalfBlocks(grid [][]bool, ansi bool) string {
	rows := len(grid)
	if rows == 0 {
		return ""
	}
	cols := len(grid[0])
	totalRows := rows + 2*qrQuietZone
	totalCols := cols + 2*qrQuietZone

	isDark := func(r, c int) bool {
		gr, gc := r-qrQuietZone, c-qrQuietZone
		if gr < 0 || gr >= rows || gc < 0 || gc >= cols {
			return false
		}
		return grid[gr][gc]
	}

	var out strings.Builder
	for r := 0; r < totalRows; r += 2 {
		if ansi {
			out.WriteString(ansiBlackOnWhite)
		}
		for c := range totalCols {
			topDark := isDark(r, c)
			botDark := isDark(r+1, c)
			topFg, botFg := !topDark, !botDark
			if ansi {
				topFg, botFg = topDark, botDark
			}
			switch {
			case topFg && botFg:
				out.WriteRune('█')
			case topFg && !botFg:
				out.WriteRune('▀')
			case !topFg && botFg:
				out.WriteRune('▄')
			default:
				out.WriteByte(' ')
			}
		}
		if ansi {
			out.WriteString(ansiReset)
		}
		out.WriteByte('\n')
	}
	return out.String()
}

// RenderImageHalfBlocks decodes a PNG or JPEG QR image and renders it to
// terminal-scannable Unicode half-blocks.
func RenderImageHalfBlocks(data []byte, ansi bool) (string, error) {
	grid, err := DecodeQRImage(data)
	if err != nil {
		return "", err
	}
	return RenderHalfBlocks(grid, ansi), nil
}

func extractQRGrid(luma []uint8, stride, minX, minY, maxX, maxY int, thresh uint8) ([][]bool, bool) {
	dark := func(x, y int) bool { return luma[y*stride+x] < thresh }
	boxW := maxX - minX + 1
	boxH := maxY - minY + 1

	// Measure the 7-module outer bar of the top-left finder pattern.
	r0 := 0
	for x := minX; x <= maxX && dark(x, minY); x++ {
		r0++
	}
	c0 := 0
	for y := minY; y <= maxY && dark(minX, y); y++ {
		c0++
	}
	if r0 < 7 || c0 < 7 {
		return nil, false
	}

	// Re-measure along the vertical/horizontal center of the 1-module-thick
	// outer bar to avoid JPEG ringing at the outermost pixel row/column.
	midY := minY + r0/14
	if midY > maxY {
		midY = maxY
	}
	topRun := 0
	for x := minX; x <= maxX && dark(x, midY); x++ {
		topRun++
	}
	midX := minX + c0/14
	if midX > maxX {
		midX = maxX
	}
	leftRun := 0
	for y := minY; y <= maxY && dark(midX, y); y++ {
		leftRun++
	}
	if topRun < 7 || leftRun < 7 {
		return nil, false
	}

	modX := float64(topRun) / 7.0
	modY := float64(leftRun) / 7.0
	cols := int(math.Round(float64(boxW) / modX))
	rows := int(math.Round(float64(boxH) / modY))
	if cols != rows || cols < 21 || cols > 177 || (cols-17)%4 != 0 {
		return nil, false
	}

	n := cols
	grid := make([][]bool, n)
	for r := range n {
		row := make([]bool, n)
		y0 := minY + int(math.Round(float64(r)*float64(boxH)/float64(n)))
		y1 := minY + int(math.Round(float64(r+1)*float64(boxH)/float64(n)))
		cy0, cy1 := centerSpan(y0, y1, minY, maxY+1)
		for c := range n {
			x0 := minX + int(math.Round(float64(c)*float64(boxW)/float64(n)))
			x1 := minX + int(math.Round(float64(c+1)*float64(boxW)/float64(n)))
			cx0, cx1 := centerSpan(x0, x1, minX, maxX+1)
			row[c] = meanLuma(luma, stride, cx0, cy0, cx1, cy1) < thresh
		}
		grid[r] = row
	}
	if !verifyFinders(grid) {
		return nil, false
	}
	return grid, true
}

func centerSpan(lo, hi, clampLo, clampHi int) (int, int) {
	if hi <= lo {
		hi = lo + 1
	}
	margin := (hi - lo) / 4
	a, b := lo+margin, hi-margin
	if b <= a {
		mid := (lo + hi) / 2
		a, b = mid, mid+1
	}
	if a < clampLo {
		a = clampLo
	}
	if b > clampHi {
		b = clampHi
	}
	if b <= a {
		b = a + 1
	}
	return a, b
}

func meanLuma(luma []uint8, stride, x0, y0, x1, y1 int) uint8 {
	var sum, count int
	for y := y0; y < y1; y++ {
		off := y * stride
		for x := x0; x < x1; x++ {
			sum += int(luma[off+x])
			count++
		}
	}
	if count == 0 {
		return 255
	}
	return uint8(sum / count)
}

// verifyFinders checks the three 7x7 QR finder patterns at top-left, top-right,
// and bottom-left. Allowing up to 3 mismatched cells tolerates minor noise
// while rejecting non-QR grids.
func verifyFinders(grid [][]bool) bool {
	n := len(grid)
	origins := [3][2]int{{0, 0}, {0, n - 7}, {n - 7, 0}}
	mismatches := 0
	for _, o := range origins {
		for dr := range 7 {
			for dc := range 7 {
				want := dr == 0 || dr == 6 || dc == 0 || dc == 6 ||
					(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
				if grid[o[0]+dr][o[1]+dc] != want {
					mismatches++
				}
			}
		}
	}
	return mismatches <= 3
}

func downsampleGrid(luma []uint8, stride, minX, minY, maxX, maxY int, thresh uint8) [][]bool {
	boxW := maxX - minX + 1
	boxH := maxY - minY + 1
	outW, outH := boxW, boxH
	if outW > fallbackMaxGrid || outH > fallbackMaxGrid {
		if outW >= outH {
			outH = max(1, int(math.Round(float64(boxH)*float64(fallbackMaxGrid)/float64(boxW))))
			outW = fallbackMaxGrid
		} else {
			outW = max(1, int(math.Round(float64(boxW)*float64(fallbackMaxGrid)/float64(boxH))))
			outH = fallbackMaxGrid
		}
	}
	grid := make([][]bool, outH)
	for r := range outH {
		row := make([]bool, outW)
		y0 := minY + r*boxH/outH
		y1 := minY + (r+1)*boxH/outH
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for c := range outW {
			x0 := minX + c*boxW/outW
			x1 := minX + (c+1)*boxW/outW
			if x1 <= x0 {
				x1 = x0 + 1
			}
			row[c] = meanLuma(luma, stride, x0, y0, x1, y1) < thresh
		}
		grid[r] = row
	}
	return grid
}
