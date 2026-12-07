package main

import (
	"image"
	"image/color"
	"testing"
)

// A flat gray between two levels must dither to a mix of both whose mean
// matches the input, not round every pixel to one level.
func TestDitherPreservesMeanGray(t *testing.T) {
	const w, h = 64, 64
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 128, G: 128, B: 128, A: 255})
		}
	}
	out := ditherFloydSteinberg(img)
	if len(out) != w*h {
		t.Fatalf("len = %d, want %d", len(out), w*h)
	}
	seen := map[uint8]bool{}
	sum := 0
	for _, v := range out {
		seen[v] = true
		sum += int(v)
	}
	if len(seen) < 2 {
		t.Errorf("got only levels %v, want a mix", seen)
	}
	if mean := float64(sum) / float64(w*h); mean < 7.3 || mean > 7.8 {
		t.Errorf("mean level = %.3f, want ~7.53 (128/255*15)", mean)
	}
}
