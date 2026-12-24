package ui

import (
	"cmp"
	"image/color"

	uv "github.com/charmbracelet/ultraviolet"
)

const (
	backdropKeep        = 105
	lightBackdropKeep   = 0.82
	lightForegroundKeep = 0.45
)

func Dim(screen uv.Screen, area uv.Rectangle, palette Palette) {
	light := palette.IsLight()
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			cell := screen.CellAt(x, y)
			if cell == nil {
				continue
			}
			if light {
				bg := Blend(cmp.Or(cell.Style.Bg, palette.Screen), color.Black, lightBackdropKeep)
				fg := Blend(cmp.Or(cell.Style.Fg, palette.Text), bg, lightForegroundKeep)
				cell.Style.Bg = bg
				cell.Style.Fg = fg
				continue
			}
			cell.Style.Fg = darken(cmp.Or(cell.Style.Fg, palette.Text))
			cell.Style.Bg = darken(cell.Style.Bg)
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
