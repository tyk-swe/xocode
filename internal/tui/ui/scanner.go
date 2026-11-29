package ui

import (
	"image/color"
	"math"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
)

const (
	ScannerInterval = 40 * time.Millisecond
	scannerCells    = 8
	scannerTrail    = 6
	holdAtEnd       = 9
	holdAtStart     = 30
	scannerFrames   = scannerCells + holdAtEnd + scannerCells - 1 + holdAtStart
)

type scannerPhase struct {
	position int
	held     int
	forward  bool
	holding  bool
	progress float64
}

func phaseAt(frame int) scannerPhase {
	f := frame % scannerFrames
	if f < scannerCells {
		return scannerPhase{position: f, forward: true, progress: float64(f) / (scannerCells - 1)}
	}
	if f -= scannerCells; f < holdAtEnd {
		return scannerPhase{position: scannerCells - 1, held: f, forward: true, holding: true, progress: float64(f) / holdAtEnd}
	}
	if f -= holdAtEnd; f < scannerCells-1 {
		return scannerPhase{position: scannerCells - 2 - f, progress: float64(f) / (scannerCells - 2)}
	}
	f -= scannerCells - 1
	return scannerPhase{held: f, holding: true, progress: float64(f) / holdAtStart}
}

func (p Palette) Scanner(frame int, accent color.Color) string {
	phase := phaseAt(frame)
	fade := 0.3 + phase.progress*0.7
	if phase.holding {
		fade = max(0.3, 1-phase.progress*0.7)
	}
	var cells strings.Builder
	for cell := range scannerCells {
		distance := cell - phase.position
		if phase.forward {
			distance = phase.position - cell
		}
		if phase.holding {
			distance += phase.held
		}
		glyph, tint := "⬝", Blend(accent, p.Screen, 0.6*fade)
		if distance >= 0 && distance < scannerTrail {
			glyph, tint = "■", trailColor(accent, p.Screen, distance)
		}
		cells.WriteString(lipgloss.NewStyle().Foreground(tint).Render(glyph))
	}
	return cells.String()
}

func trailColor(accent, screen color.Color, distance int) color.Color {
	switch distance {
	case 0:
		return accent
	case 1:
		return Blend(Blend(accent, color.Black, 1.15), screen, 0.9)
	default:
		return Blend(accent, screen, math.Pow(0.65, float64(distance-1)))
	}
}
