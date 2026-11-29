package ui

import (
	"cmp"
	"image/color"

	uv "github.com/charmbracelet/ultraviolet"
)

const backdropKeep = 105

func Dim(screen uv.Screen, area uv.Rectangle, defaultForeground color.Color) {
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			if cell := screen.CellAt(x, y); cell != nil {
				cell.Style.Fg = darken(cmp.Or(cell.Style.Fg, defaultForeground))
				cell.Style.Bg = darken(cell.Style.Bg)
			}
		}
	}
}

func darken(c color.Color) color.Color {
	if c == nil {
		return nil
	}
	r, g, b, _ := c.RGBA()
	scale := func(v uint32) uint8 { return uint8((v >> 8) * backdropKeep / 255) }
	return color.RGBA{R: scale(r), G: scale(g), B: scale(b), A: 255}
}
