//go:build unix

package runtime

import (
	"image"
	"image/color"
	"image/draw"
	"iter"
	"strconv"
)

// gridTicks maps each original window coordinate to the output pixel whose
// source box contains it (see windowFrame.resize). Thin the lines only when
// fewer than four output pixels would separate them.
func gridTicks(source, size int) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		step := 100
		for step*size < 4*source {
			step *= 2
		}
		for n := step; n < source; n += step {
			if !yield(n, ((n+1)*size-1)/source) {
				return
			}
		}
	}
}

// Paint after resizing so the labels stay readable and the overlay never
// contributes to source luminance. The light edge keeps lines visible on red.
func drawWindowGrid(img *image.RGBA, width, height int) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	xTicks, yTicks := gridTicks(width, w), gridTicks(height, h)
	line := image.NewUniform(color.NRGBA{226, 30, 54, 166})
	edge := image.NewUniform(color.NRGBA{255, 255, 255, 104})
	for _, x := range xTicks {
		draw.Draw(img, image.Rect(x, 0, x+1, h), line, image.Point{}, draw.Over)
		draw.Draw(img, image.Rect(x+1, 0, x+2, h), edge, image.Point{}, draw.Over)
	}
	for _, y := range yTicks {
		draw.Draw(img, image.Rect(0, y, w, y+1), line, image.Point{}, draw.Over)
		draw.Draw(img, image.Rect(0, y+1, w, y+2), edge, image.Point{}, draw.Over)
	}

	// Keep labels centered on their ticks. Skip crowded or clipped numbers
	// rather than shifting them away from the indicated window coordinate.
	const labelHeight = 18
	nextX := 0
	for n, x := range xTicks {
		text := strconv.Itoa(n)
		left := x - gridLabelWidth(text)/2
		if left >= nextX && left+gridLabelWidth(text) <= w && labelHeight <= h {
			drawGridLabel(img, left, 0, text)
			nextX = left + gridLabelWidth(text) + 4
		}
	}
	nextY := labelHeight + 4
	for n, y := range yTicks {
		text := strconv.Itoa(n)
		top := y - labelHeight/2
		if top >= nextY && top+labelHeight <= h && gridLabelWidth(text) <= w {
			drawGridLabel(img, 0, top, text)
			nextY = top + labelHeight + 4
		}
	}
}

// Four columns per digit, most significant bit on the left. Each bit is a
// 2x2 output block so even a JPEG can show the strokes without a font server.
var gridDigits = [10][7]byte{
	{6, 9, 9, 9, 9, 9, 6},
	{2, 6, 2, 2, 2, 2, 7},
	{6, 9, 1, 2, 4, 8, 15},
	{14, 1, 1, 6, 1, 1, 14},
	{2, 6, 10, 10, 15, 2, 2},
	{15, 8, 8, 14, 1, 1, 14},
	{6, 8, 8, 14, 9, 9, 6},
	{15, 1, 1, 2, 4, 4, 4},
	{6, 9, 9, 6, 9, 9, 6},
	{6, 9, 9, 7, 1, 1, 6},
}

func gridLabelWidth(text string) int { return 10*len(text) + 4 }

func drawGridLabel(img *image.RGBA, x, y int, text string) {
	bg := image.NewUniform(color.RGBA{23, 34, 53, 255})
	draw.Draw(img, image.Rect(x, y, x+gridLabelWidth(text), y+18), bg, image.Point{}, draw.Src)
	for i, digit := range text {
		for row, bits := range gridDigits[digit-'0'] {
			for col := range 4 {
				if bits&(8>>col) != 0 {
					left, top := x+3+i*10+col*2, y+2+row*2
					draw.Draw(img, image.Rect(left, top, left+2, top+2), image.White, image.Point{}, draw.Src)
				}
			}
		}
	}
}
