package ui

import (
	"image/color"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func plainText(lines [][]Span) string {
	rows := make([]string, len(lines))
	for i, line := range lines {
		var b strings.Builder
		for _, span := range line {
			b.WriteString(span.Text)
		}
		rows[i] = b.String()
	}
	return strings.Join(rows, "\n")
}

func colorOf(lines [][]Span, fragment string) color.Color {
	for _, line := range lines {
		for _, span := range line {
			if strings.Contains(span.Text, fragment) {
				return span.Color
			}
		}
	}
	return nil
}

func TestHighlightColorsTokensAndKeepsEveryLine(t *testing.T) {
	t.Parallel()
	p := Dark()
	source := "package main\n\n/* first\n   second */\nfunc greet() string { return \"hi\" }\n"
	lines := p.Highlight(source, "go")
	if got := plainText(lines); got != source {
		t.Fatalf("highlighting changed the text: %q", got)
	}
	for fragment, want := range map[string]color.Color{
		"second": p.Syntax.Comment,
		"func":   p.Syntax.Keyword,
		"greet":  p.Syntax.Function,
		"hi":     p.Syntax.String,
	} {
		if got := colorOf(lines, fragment); got != want {
			t.Errorf("%q color = %v, want %v", fragment, got, want)
		}
	}
}

func TestHighlightFallsBackToPlainText(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("func a() {}\n", highlightByteLimit/8)
	for name, tc := range map[string]struct{ source, language string }{
		"unknown language": {source: "func a() {}\r\nreturn", language: "no-such-language"},
		"no language":      {source: "func a() {}"},
		"oversized source": {source: huge, language: "go"},
	} {
		lines := Dark().Highlight(tc.source, tc.language)
		if got, want := plainText(lines), strings.ReplaceAll(tc.source, "\r\n", "\n"); got != want {
			t.Errorf("%s: text changed", name)
		}
		if got := colorOf(lines, "func"); got != nil {
			t.Errorf("%s: expected uncolored text, got %v", name, got)
		}
	}
}

func TestWrapKeepsTextColorAndIndentWithinWidth(t *testing.T) {
	t.Parallel()
	p := Dark()
	line := p.Highlight(`    name := "a very long string value 你好 that has to wrap"`, "go")[0]
	rows := Wrap(line, 20)
	var rejoined strings.Builder
	for i, row := range rows {
		text := plainText([][]Span{row})
		if w := ansi.StringWidth(text); w > 20 {
			t.Fatalf("row %d is %d cells wide: %q", i, w, text)
		}
		if !strings.HasPrefix(text, "    ") {
			t.Fatalf("row %d lost the indent: %q", i, text)
		}
		rejoined.WriteString(strings.TrimPrefix(text, "    "))
	}
	if want := strings.TrimPrefix(plainText([][]Span{line}), "    "); rejoined.String() != want {
		t.Fatalf("wrapping changed the text: %q, want %q", rejoined.String(), want)
	}
	if got := colorOf(rows[1:], "wrap"); got != p.Syntax.String {
		t.Fatalf("continuation row lost its color: %v", got)
	}
}
