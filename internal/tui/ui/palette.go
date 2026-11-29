package ui

import (
	"image/color"

	"charm.land/lipgloss/v2"
)

type Palette struct {
	Screen    color.Color
	Panel     color.Color
	Element   color.Color
	Hover     color.Color
	Border    color.Color
	Scrollbar color.Color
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
	Added            color.Color
	AddedBg          color.Color
	AddedGutter      color.Color
	AddedHighlight   color.Color
	Removed          color.Color
	RemovedBg        color.Color
	RemovedGutter    color.Color
	RemovedHighlight color.Color
	LineNumber       color.Color
	Hunk             color.Color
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
		Hover:     lipgloss.Color("#303030"),
		Border:    lipgloss.Color("#484848"),
		Scrollbar: lipgloss.Color("#606060"),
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
			Added:            lipgloss.Color("#4fd6be"),
			AddedBg:          lipgloss.Color("#20303b"),
			AddedGutter:      lipgloss.Color("#1b2b34"),
			AddedHighlight:   lipgloss.Color("#b8db87"),
			Removed:          lipgloss.Color("#c53b53"),
			RemovedBg:        lipgloss.Color("#37222c"),
			RemovedGutter:    lipgloss.Color("#2d1f26"),
			RemovedHighlight: lipgloss.Color("#e26a75"),
			LineNumber:       lipgloss.Color("#8f8f8f"),
			Hunk:             lipgloss.Color("#828bb8"),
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
