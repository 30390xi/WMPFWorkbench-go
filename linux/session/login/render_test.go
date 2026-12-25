package login

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"unicode/utf8"
)

func syntheticQRGrid(n int) [][]bool {
	grid := make([][]bool, n)
	for r := range n {
		grid[r] = make([]bool, n)
		for c := range n {
			// Deterministic checkerboard-like payload outside finder patterns.
			grid[r][c] = ((r*7 + c*13 + r*c) % 3) == 0
		}
	}
	// Clear 8x8 separator zones around the three 7x7 finder patterns.
	clearRect := func(r0, c0, h, w int) {
		for r := r0; r < r0+h && r < n; r++ {
			if r < 0 {
				continue
			}
			for c := c0; c < c0+w && c < n; c++ {
				if c < 0 {
					continue
				}
				grid[r][c] = false
			}
		}
	}
	clearRect(0, 0, 8, 8)
	clearRect(0, n-8, 8, 8)
	clearRect(n-8, 0, 8, 8)

	drawFinder := func(r0, c0 int) {
		for dr := range 7 {
			for dc := range 7 {
				dark := dr == 0 || dr == 6 || dc == 0 || dc == 6 ||
					(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
				grid[r0+dr][c0+dc] = dark
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, n-7)
	drawFinder(n-7, 0)
	return grid
}

func encodeGridImage(grid [][]bool, modPx, marginPx int, transparentBg bool) *image.NRGBA {
	n := len(grid)
	size := n*modPx + 2*marginPx
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	if transparentBg {
		bg = color.NRGBA{R: 0, G: 0, B: 0, A: 0}
	}
	fg := color.NRGBA{R: 0, G: 0, B: 0, A: 255}
	for y := range size {
		for x := range size {
			img.SetNRGBA(x, y, bg)
		}
	}
	for r := range n {
		for c := range n {
			if !grid[r][c] {
				continue
			}
			for dy := range modPx {
				for dx := range modPx {
					img.SetNRGBA(marginPx+c*modPx+dx, marginPx+r*modPx+dy, fg)
				}
			}
		}
	}
	return img
}

func TestDecodeQRImageExactGridJPEGAndPNG(t *testing.T) {
	want := syntheticQRGrid(41)

	var jpgBuf bytes.Buffer
	// Match WeChat's 470x470 JPEG geometry: 41x41 modules, 10px/module, 30px quiet zone.
	if err := jpeg.Encode(&jpgBuf, encodeGridImage(want, 10, 30, false), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, encodeGridImage(want, 4, 12, true)); err != nil {
		t.Fatal(err)
	}

	for name, data := range map[string][]byte{"jpeg": jpgBuf.Bytes(), "png": pngBuf.Bytes()} {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeQRImage(data)
			if err != nil {
				t.Fatalf("DecodeQRImage failed: %v", err)
			}
			if len(got) != len(want) || len(got[0]) != len(want[0]) {
				t.Fatalf("grid size = %dx%d, want %dx%d", len(got), len(got[0]), len(want), len(want[0]))
			}
			for r := range want {
				for c := range want[r] {
					if got[r][c] != want[r][c] {
						t.Fatalf("mismatch at (%d,%d): got %v, want %v", r, c, got[r][c], want[r][c])
					}
				}
			}
		})
	}
}

func TestRenderHalfBlocksDimensionsAndModes(t *testing.T) {
	grid := syntheticQRGrid(41)

	plain := RenderHalfBlocks(grid, false)
	if strings.Contains(plain, "\x1b[") {
		t.Fatal("plain output must not contain ANSI escape codes")
	}
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	wantRows := (41 + 2*qrQuietZone + 1) / 2
	wantCols := 41 + 2*qrQuietZone
	if len(lines) != wantRows {
		t.Fatalf("lines = %d, want %d", len(lines), wantRows)
	}
	for i, line := range lines {
		if gotCols := utf8.RuneCountInString(line); gotCols != wantCols {
			t.Fatalf("line %d width = %d runes, want %d", i, gotCols, wantCols)
		}
	}
	// First row is the top quiet zone: solid light blocks in plain mode.
	if lines[0] != strings.Repeat("█", wantCols) {
		t.Fatalf("top quiet zone = %q, want solid light blocks", lines[0])
	}
	if !strings.ContainsAny(plain, "▀▄") {
		t.Fatal("expected half-block glyphs in rendered QR")
	}

	ansi := RenderHalfBlocks(grid, true)
	ansiLines := strings.Split(strings.TrimSuffix(ansi, "\n"), "\n")
	if len(ansiLines) != wantRows {
		t.Fatalf("ansi lines = %d, want %d", len(ansiLines), wantRows)
	}
	if !strings.HasPrefix(ansiLines[0], ansiBlackOnWhite) || !strings.HasSuffix(ansiLines[0], ansiReset) {
		t.Fatalf("ansi line missing color wrapper: %q", ansiLines[0])
	}
}

func TestDecodeQRImageErrors(t *testing.T) {
	if _, err := DecodeQRImage([]byte("not an image")); err == nil {
		t.Fatal("expected error for corrupt image bytes")
	}
	blank := image.NewGray(image.Rect(0, 0, 20, 20))
	var buf bytes.Buffer
	if err := png.Encode(&buf, blank); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeQRImage(buf.Bytes()); err == nil {
		t.Fatal("expected error for flat/blank image")
	}
}
