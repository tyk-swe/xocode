package ui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
)

const highlightByteLimit = 32 << 10

type Span struct {
	Text  string
	Color color.Color
}

func (p Palette) Highlight(source, language string) [][]Span {
	lines := strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n")
	out := make([][]Span, len(lines))
	tokenLines := chroma.SplitTokensIntoLines(tokenize(strings.Join(lines, "\n"), language))
	for i, line := range lines {
		if i >= len(tokenLines) {
			if line != "" {
				out[i] = []Span{{Text: line}}
			}
			continue
		}
		for _, token := range tokenLines[i] {
			if text := strings.TrimSuffix(token.Value, "\n"); text != "" {
				out[i] = append(out[i], Span{Text: text, Color: p.Syntax.colorOf(token.Type)})
			}
		}
	}
	return out
}

func tokenize(source, language string) []chroma.Token {
	if language == "" || len(source) > highlightByteLimit {
		return nil
	}
	lexer := lexers.Get(language)
	if lexer == nil {
		return nil
	}
	tokens, err := chroma.Tokenise(chroma.Coalesce(lexer), nil, source)
	if err != nil {
		return nil
	}
	return tokens
}

func (s SyntaxPalette) colorOf(t chroma.TokenType) color.Color {
	switch {
	case t.InCategory(chroma.Comment):
		return s.Comment
	case t == chroma.KeywordType, t == chroma.NameClass, t == chroma.NameBuiltin:
		return s.Type
	case t.InCategory(chroma.Keyword):
		return s.Keyword
	case t == chroma.NameFunction, t == chroma.NameFunctionMagic:
		return s.Function
	case t == chroma.NameAttribute, t == chroma.NameTag, t.InSubCategory(chroma.NameVariable):
		return s.Variable
	case t.InSubCategory(chroma.LiteralString):
		return s.String
	case t.InSubCategory(chroma.LiteralNumber):
		return s.Number
	case t.InCategory(chroma.Operator):
		return s.Operator
	case t.InCategory(chroma.Punctuation):
		return s.Punctuation
	default:
		return nil
	}
}

func Wrap(line []Span, width int) [][]Span {
	limit := max(width, 1)
	indent := leadingSpaces(line)
	if indent >= limit/2 {
		indent = 0
	}
	var indentText string
	if indent > 0 {
		indentText = strings.Repeat(" ", indent)
	}
	var rows [][]Span
	var row []Span
	var buf strings.Builder
	var bufColor color.Color
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		row = append(row, Span{Text: buf.String(), Color: bufColor})
		buf.Reset()
	}
	used := 0
	for _, span := range line {
		for rest := span.Text; rest != ""; {
			cluster, w := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
			rest = rest[len(cluster):]
			if w > limit-indent {
				cluster, w = "…", 1
			}
			if used+w > limit {
				flush()
				rows = append(rows, row)
				row, used = nil, indent
				if indent > 0 {
					buf.WriteString(indentText)
					bufColor = nil
				}
			}
			if buf.Len() == 0 {
				bufColor = span.Color
			} else if bufColor != span.Color {
				flush()
				bufColor = span.Color
			}
			buf.WriteString(cluster)
			used += w
		}
	}
	flush()
	return append(rows, row)
}

func leadingSpaces(line []Span) int {
	count := 0
	for _, span := range line {
		trimmed := strings.TrimLeft(span.Text, " ")
		count += len(span.Text) - len(trimmed)
		if trimmed != "" {
			break
		}
	}
	return count
}

func Render(line []Span, base lipgloss.Style) string {
	var b strings.Builder
	for _, span := range line {
		style := base
		if span.Color != nil {
			style = base.Foreground(span.Color)
		}
		b.WriteString(style.Render(span.Text))
	}
	return b.String()
}
