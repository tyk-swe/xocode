package ui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

const (
	tabWidth    = 4
	SpinnerSlot = "\ue000"
)

func Sanitize(line string) string {
	expanded := strings.ReplaceAll(ansi.Strip(line), "\t", strings.Repeat(" ", tabWidth))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || string(r) == SpinnerSlot {
			return -1
		}
		return r
	}, expanded)
}

func SanitizeText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = Sanitize(line)
	}
	return strings.Join(lines, "\n")
}

func SpinnerFrame(frame int) string {
	frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	return string(frames[frame%len(frames)])
}
