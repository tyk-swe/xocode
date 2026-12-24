package ui

import (
	"image/color"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func Fg(c color.Color) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(c)
}

func Truncate(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(s, width, "…")
}

type Palette struct {
	Screen    color.Color
	Panel     color.Color
	Element   color.Color
	Border    color.Color
	Text      color.Color
	Muted     color.Color
	Build     color.Color
	Plan      color.Color
	Selected  color.Color
	Secondary color.Color
	Error     color.Color
	Warning   color.Color
	Success   color.Color
	Diff      DiffPalette
	Markdown  MarkdownPalette
	Syntax    SyntaxPalette
}

type SyntaxPalette struct {
	Comment     color.Color
	Keyword     color.Color
	Function    color.Color
	Variable    color.Color
	String      color.Color
	Number      color.Color
	Type        color.Color
	Operator    color.Color
	Punctuation color.Color
}

type DiffPalette struct {
	Added         color.Color
	AddedBg       color.Color
	AddedGutter   color.Color
	Removed       color.Color
	RemovedBg     color.Color
	RemovedGutter color.Color
	LineNumber    color.Color
	Hunk          color.Color
}

type MarkdownPalette struct {
	Text     color.Color
	Heading  color.Color
	Link     color.Color
	LinkText color.Color
	Code     color.Color
	Emphasis color.Color
	Strong   color.Color
}

func Dark() Palette {
	return Palette{
		Screen:    lipgloss.Color("#080808"),
		Panel:     lipgloss.Color("#141414"),
		Element:   lipgloss.Color("#202020"),
		Border:    lipgloss.Color("#484848"),
		Text:      lipgloss.Color("#ffffff"),
		Muted:     lipgloss.Color("#808080"),
		Build:     lipgloss.Color("#7699fe"),
		Plan:      lipgloss.Color("#a383e2"),
		Selected:  lipgloss.Color("#23344b"),
		Secondary: lipgloss.Color("#93a2b7"),
		Error:     lipgloss.Color("#ef6c6c"),
		Warning:   lipgloss.Color("#f5a742"),
		Success:   lipgloss.Color("#9ee77a"),
		Diff: DiffPalette{
			Added:         lipgloss.Color("#4fd6be"),
			AddedBg:       lipgloss.Color("#20303b"),
			AddedGutter:   lipgloss.Color("#1b2b34"),
			Removed:       lipgloss.Color("#ff7b8a"),
			RemovedBg:     lipgloss.Color("#37222c"),
			RemovedGutter: lipgloss.Color("#2d1f26"),
			LineNumber:    lipgloss.Color("#8f8f8f"),
			Hunk:          lipgloss.Color("#828bb8"),
		},
		Markdown: MarkdownPalette{
			Text:     lipgloss.Color("#eeeeee"),
			Heading:  lipgloss.Color("#9d7cd8"),
			Link:     lipgloss.Color("#fab283"),
			LinkText: lipgloss.Color("#56b6c2"),
			Code:     lipgloss.Color("#7fd88f"),
			Emphasis: lipgloss.Color("#e5c07b"),
			Strong:   lipgloss.Color("#f5a742"),
		},
		Syntax: SyntaxPalette{
			Comment:     lipgloss.Color("#808080"),
			Keyword:     lipgloss.Color("#9d7cd8"),
			Function:    lipgloss.Color("#fab283"),
			Variable:    lipgloss.Color("#e06c75"),
			String:      lipgloss.Color("#7fd88f"),
			Number:      lipgloss.Color("#f5a742"),
			Type:        lipgloss.Color("#e5c07b"),
			Operator:    lipgloss.Color("#56b6c2"),
			Punctuation: lipgloss.Color("#eeeeee"),
		},
	}
}

func Light() Palette {
	return Palette{
		Screen:    lipgloss.Color("#ffffff"),
		Panel:     lipgloss.Color("#f3f4f6"),
		Element:   lipgloss.Color("#e6e9ef"),
		Border:    lipgloss.Color("#bcc3ce"),
		Text:      lipgloss.Color("#1a1b26"),
		Muted:     lipgloss.Color("#5c6370"),
		Build:     lipgloss.Color("#1d5bbf"),
		Plan:      lipgloss.Color("#6d3fc0"),
		Selected:  lipgloss.Color("#dbe7fa"),
		Secondary: lipgloss.Color("#3d4759"),
		Error:     lipgloss.Color("#c92a2a"),
		Warning:   lipgloss.Color("#a65b00"),
		Success:   lipgloss.Color("#1e7e34"),
		Diff: DiffPalette{
			Added:         lipgloss.Color("#116329"),
			AddedBg:       lipgloss.Color("#dafbe1"),
			AddedGutter:   lipgloss.Color("#c2f0cc"),
			Removed:       lipgloss.Color("#a40e26"),
			RemovedBg:     lipgloss.Color("#ffebe9"),
			RemovedGutter: lipgloss.Color("#ffd8d5"),
			LineNumber:    lipgloss.Color("#6e7781"),
			Hunk:          lipgloss.Color("#4c5d8a"),
		},
		Markdown: MarkdownPalette{
			Text:     lipgloss.Color("#1f2328"),
			Heading:  lipgloss.Color("#6d3fc0"),
			Link:     lipgloss.Color("#b54708"),
			LinkText: lipgloss.Color("#0969da"),
			Code:     lipgloss.Color("#116329"),
			Emphasis: lipgloss.Color("#7c4d00"),
			Strong:   lipgloss.Color("#9a3412"),
		},
		Syntax: SyntaxPalette{
			Comment:     lipgloss.Color("#6e7781"),
			Keyword:     lipgloss.Color("#7c3aed"),
			Function:    lipgloss.Color("#b45309"),
			Variable:    lipgloss.Color("#be123c"),
			String:      lipgloss.Color("#15803d"),
			Number:      lipgloss.Color("#c2410c"),
			Type:        lipgloss.Color("#854d0e"),
			Operator:    lipgloss.Color("#0369a1"),
			Punctuation: lipgloss.Color("#24292f"),
		},
	}
}

func (p Palette) IsLight() bool {
	if p.Screen == nil {
		return false
	}
	r, g, b, _ := p.Screen.RGBA()
	luminance := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(b>>8)
	return luminance >= 128
}
