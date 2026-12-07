package main

import (
	"image"
	"image/color"
)

// @brief Convert an image to 4-bit gray with Floyd-Steinberg error diffusion (a pv3.Panel.Quantize hook).
//
// @details A browser anti-aliases small text into partial-gray edge pixels. Rounding each pixel to
// the nearest of 16 levels throws that away: on real hardware (2026-08-29) bold headers stayed
// legible but small tile text turned jittery, with strokes partly vanishing. Diffusing each pixel's
// rounding error to its unprocessed neighbors keeps a thin stroke's average darkness. pv3 calls this
// before its scan-order packing, so neighbors here are true screen neighbors.
//
// @param src Rotated, scaled panel-size image.
// @return One value (0 to 15) per pixel, row-major.
func ditherFloydSteinberg(src *image.NRGBA) []uint8 {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()

	// float32 carries the diffused error without re-rounding it at each step.
	work := make([]float32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			gray := color.GrayModel.Convert(src.NRGBAAt(b.Min.X+x, b.Min.Y+y)).(color.Gray)
			work[y*w+x] = float32(gray.Y)
		}
	}

	out := make([]uint8, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := y*w + x
			old := min(max(work[i], 0), 255)
			level := uint8((old*15 + 127) / 255)
			out[i] = level
			errVal := old - float32(level)*255/15

			if x+1 < w {
				work[i+1] += errVal * 7 / 16
			}
			if y+1 < h {
				if x > 0 {
					work[i+w-1] += errVal * 3 / 16
				}
				work[i+w] += errVal * 5 / 16
				if x+1 < w {
					work[i+w+1] += errVal * 1 / 16
				}
			}
		}
	}
	return out
}
