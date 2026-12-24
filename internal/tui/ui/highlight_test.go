package ui

import (
	"image/color"
	"reflect"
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

func TestWrapEdgeCases(t *testing.T) {
	t.Parallel()
	p := Dark()
	strColor := p.Syntax.String
	kwColor := p.Syntax.Keyword

	tests := []struct {
		name  string
		line  []Span
		width int
		want  [][]Span
	}{
		{
			name:  "nil line",
			line:  nil,
			width: 10,
			want:  [][]Span{nil},
		},
		{
			name:  "empty slice",
			line:  []Span{},
			width: 10,
			want:  [][]Span{nil},
		},
		{
			name:  "empty spans",
			line:  []Span{{Text: "", Color: strColor}, {Text: ""}},
			width: 10,
			want:  [][]Span{nil},
		},
		{
			name:  "adjacent same-color spans merge",
			line:  []Span{{Text: "foo", Color: strColor}, {Text: "bar", Color: strColor}, {Text: "baz", Color: kwColor}},
			width: 20,
			want: [][]Span{
				{{Text: "foobar", Color: strColor}, {Text: "baz", Color: kwColor}},
			},
		},
		{
			name:  "uncolored continuation merges with indent",
			line:  []Span{{Text: "  abcdef"}},
			width: 6,
			want: [][]Span{
				{{Text: "  abcd"}},
				{{Text: "  ef"}},
			},
		},
		{
			name:  "colored continuation flushes indent first",
			line:  []Span{{Text: "  "}, {Text: "abcdef", Color: strColor}},
			width: 6,
			want: [][]Span{
				{{Text: "  "}, {Text: "abcd", Color: strColor}},
				{{Text: "  "}, {Text: "ef", Color: strColor}},
			},
		},
		{
			name:  "wide graphemes wrap by display width",
			line:  []Span{{Text: "a你好b", Color: strColor}},
			width: 4,
			want: [][]Span{
				{{Text: "a你", Color: strColor}},
				{{Text: "好b", Color: strColor}},
			},
		},
		{
			name:  "oversized grapheme replaced with ellipsis",
			line:  []Span{{Text: "你", Color: strColor}},
			width: 1,
			want: [][]Span{
				{{Text: "…", Color: strColor}},
			},
		},
		{
			name:  "zero width clamps to 1",
			line:  []Span{{Text: "ab你", Color: strColor}},
			width: 0,
			want: [][]Span{
				{{Text: "a", Color: strColor}},
				{{Text: "b", Color: strColor}},
				{{Text: "…", Color: strColor}},
			},
		},
		{
			name:  "negative width clamps to 1",
			line:  []Span{{Text: "xy", Color: kwColor}},
			width: -5,
			want: [][]Span{
				{{Text: "x", Color: kwColor}},
				{{Text: "y", Color: kwColor}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Wrap(tc.line, tc.width)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Wrap(%#v, %d) = %#v, want %#v", tc.line, tc.width, got, tc.want)
			}
		})
	}
}

func TestWrapLongSingleSpanAllocs(t *testing.T) {
	line := []Span{{Text: strings.Repeat("a", 240), Color: Dark().Syntax.String}}
	allocs := testing.AllocsPerRun(100, func() {
		_ = Wrap(line, 80)
	})
	if allocs > 40 {
		t.Fatalf("Wrap allocated %.1f times per run for a 240-byte single-span line, want <= 40", allocs)
	}
}

func BenchmarkWrap(b *testing.B) {
	p := Dark()
	single := []Span{{Text: strings.Repeat("abcdefghij", 24), Color: p.Syntax.String}}
	highlighted := p.Highlight(`    result := fmt.Sprintf("value=%s count=%d status=%s extra=%s", name, count, status, details)`, "go")[0]

	b.Run("long_single_span", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = Wrap(single, 80)
		}
	})

	b.Run("highlighted_code", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = Wrap(highlighted, 40)
		}
	})
}
