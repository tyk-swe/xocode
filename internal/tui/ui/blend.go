package ui

import "image/color"

func Blend(front, back color.Color, alpha float64) color.Color {
	if front == nil || back == nil {
		return front
	}
	fr, fg, fb, _ := front.RGBA()
	br, bg, bb, _ := back.RGBA()
	mix := func(f, b uint32) uint8 {
		value := float64(b>>8) + (float64(f>>8)-float64(b>>8))*alpha
		return uint8(min(max(value, 0), 255))
	}
	return color.RGBA{R: mix(fr, br), G: mix(fg, bg), B: mix(fb, bb), A: 255}
}
