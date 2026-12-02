package markdown_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/markdown"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func assertBalancedCSI(t *testing.T, s string) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Fatalf("invalid UTF-8 in %q", s)
	}
	styled := false
	for i := 0; i < len(s); i++ {
		if s[i] != '\x1b' {
			continue
		}
		if i+1 >= len(s) || s[i+1] != '[' {
			t.Fatalf("truncated or malformed ESC sequence at %d in %q", i, s)
		}
		j := i + 2
		for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
			j++
		}
		if j >= len(s) {
			t.Fatalf("unterminated CSI escape sequence starting at %d in %q", i, s)
		}
		if s[j] == 'm' {
			parameters := s[i+2 : j]
			styled = parameters != "" && parameters != "0"
		}
		i = j
	}
	if styled {
		t.Fatalf("unclosed style remaining at end of %q", s)
	}
}

func TestWrapTextPreserveIndent(t *testing.T) {
	t.Parallel()
	input := "    indented paragraph with multiple words that must wrap cleanly across lines\n" +
		"  second level with a_very_long_unbroken_identifier_that_exceeds_line_width"

	got := markdown.Wrap(input, 28)
	lines := strings.Split(got, "\n")
	if len(lines) < 4 {
		t.Fatalf("expected wrapped lines, got %d:\n%s", len(lines), got)
	}
	for i, line := range lines {
		if gotW := ansi.StringWidth(line); gotW > 28 {
			t.Fatalf("line %d exceeded width 28 (got %d): %q", i, gotW, line)
		}
	}
	if !strings.HasPrefix(lines[0], "    ") || !strings.HasPrefix(lines[1], "    ") {
		t.Fatalf("expected 4-space indent preserved on wrapped continuation lines, got:\n%q\n%q", lines[0], lines[1])
	}
}

func TestRenderMarkdownConstructsAndWidthInvariant(t *testing.T) {
	t.Parallel()
	renderer := markdown.New(ui.Dark())

	t.Run("nested lists preserve indentation and hanging indent", func(t *testing.T) {
		t.Parallel()
		md := strings.Join([]string{
			"- Top level item with enough text to wrap onto another line cleanly",
			"  - Second level nested bullet item",
			"    - Third level deeply nested item",
			"  1. Ordered nested first item",
			"  2. Ordered nested second item",
			"- [x] Completed task item",
			"- [ ] Open task item",
		}, "\n")

		out := renderer.Render(md, 40)
		lines := strings.Split(out, "\n")

		var foundL1, foundL2, foundL3, foundOrdered bool
		for _, line := range lines {
			if gotW := ansi.StringWidth(line); gotW > 40 {
				t.Fatalf("list line exceeded width 40 (%d): %q", gotW, line)
			}
			assertBalancedCSI(t, line)
			plain := ansi.Strip(line)
			switch {
			case strings.HasPrefix(plain, "• Top level"):
				foundL1 = true
			case strings.HasPrefix(plain, "  ◦ Second level"):
				foundL2 = true
			case strings.HasPrefix(plain, "    ▪ Third level"):
				foundL3 = true
			case strings.HasPrefix(plain, "  1. Ordered nested"):
				foundOrdered = true
			}
		}
		if !foundL1 || !foundL2 || !foundL3 || !foundOrdered {
			t.Fatalf("nested list indentation not preserved (l1=%v l2=%v l3=%v ord=%v):\n%s",
				foundL1, foundL2, foundL3, foundOrdered, ansi.Strip(out))
		}
	})

	t.Run("headings, inline formatting, links, file chips, blockquotes, rules", func(t *testing.T) {
		t.Parallel()
		md := strings.Join([]string{
			"# Main Title",
			"## Section Heading",
			"### Subsection",
			"",
			"Use **bold**, *italic*, ~~strike~~, `inlineCode()`, and check snake_case_var plus 2 * 3 * 4.",
			"See [T3 Code](https://github.com/pingdotgg/t3code) and edit `internal/tui/markdown.go` or internal/tui/markdown.go:42.",
			"",
			"> Blockquote with **styled** text that wraps across lines nicely.",
			"",
			"---",
		}, "\n")

		out := renderer.Render(md, 48)
		plain := ansi.Strip(out)
		unwrapped := strings.ReplaceAll(plain, "\n", "")
		for _, mustContain := range []string{
			"Main Title",
			"Section Heading",
			"Subsection",
			"bold",
			"italic",
			"strike",
			"inlineCode()",
			"snake_case_var",
			"2 * 3 * 4",
			"T3 Code",
			"https://github.com/pingdotgg/t3code",
			"internal/tui/markdown.go",
			"internal/tui/markdown.go:42",
			"│",
			"────",
		} {
			if !strings.Contains(plain, mustContain) && !strings.Contains(unwrapped, mustContain) {
				t.Fatalf("expected rendered markdown to contain %q; got:\n%s", mustContain, plain)
			}
		}
		for _, rawSyntax := range []string{"# Main", "## Section", "**bold**", "~~strike~~", "`inlineCode()`"} {
			if strings.Contains(plain, rawSyntax) {
				t.Fatalf("expected raw markdown delimiter %q to be stripped; got:\n%s", rawSyntax, plain)
			}
		}
		for i, line := range strings.Split(out, "\n") {
			if gotW := ansi.StringWidth(line); gotW > 48 {
				t.Fatalf("line %d exceeded width 48 (%d): %q", i, gotW, line)
			}
			assertBalancedCSI(t, line)
		}
	})

	t.Run("fenced code block wraps long lines without truncation", func(t *testing.T) {
		t.Parallel()
		longCode := "const message = \"prefix_segment_middle_segment_tail_sentinel_value\""
		md := "```go\n" + longCode + "\n```"

		out := renderer.Render(md, 34)
		plain := ansi.Strip(out)
		if !strings.Contains(plain, "go") {
			t.Fatalf("expected language badge 'go' in fenced code block:\n%s", plain)
		}
		var rejoinedCode strings.Builder
		for _, line := range strings.Split(plain, "\n") {
			if strings.HasPrefix(line, "│ ") {
				rejoinedCode.WriteString(strings.TrimPrefix(line, "│ "))
			}
		}
		if rejoinedCode.String() != longCode {
			t.Fatalf("expected lossless wrapped code %q, got %q\nfull output:\n%s", longCode, rejoinedCode.String(), plain)
		}
		for i, line := range strings.Split(out, "\n") {
			if gotW := ansi.StringWidth(line); gotW > 34 {
				t.Fatalf("code block line %d exceeded width 34 (%d): %q", i, gotW, line)
			}
			assertBalancedCSI(t, line)
		}
	})

	t.Run("tables size to maxWidth and preserve pipes inside inline code", func(t *testing.T) {
		t.Parallel()
		md := strings.Join([]string{
			"| Component | Expression | Status |",
			"| :--- | :---: | ---: |",
			"| `render.go` | `a | b` | Ready |",
			"| `markdown.go` | Long description value that wraps | Done |",
		}, "\n")

		for _, maxW := range []int{60, 36, 18, 12} {
			out := renderer.Render(md, maxW)
			plain := ansi.Strip(out)
			if maxW >= 36 {
				for _, want := range []string{"Component", "render.go", "a | b", "Ready", "markdown.go", "Done"} {
					if !strings.Contains(plain, want) {
						t.Fatalf("width=%d: expected %q in table output:\n%s", maxW, want, plain)
					}
				}
			}
			for i, line := range strings.Split(out, "\n") {
				if gotW := ansi.StringWidth(line); gotW > maxW {
					t.Fatalf("width=%d line %d exceeded limit (%d): %q", maxW, i, gotW, line)
				}
				assertBalancedCSI(t, line)
			}
		}

		wrappedNarrow := ansi.Strip(renderer.Render("| File |\n| --- |\n| `render.go` |", 4))
		var joined strings.Builder
		for _, line := range strings.Split(wrappedNarrow, "\n") {
			if strings.HasPrefix(line, "─") || strings.HasPrefix(line, "File") {
				continue
			}
			joined.WriteString(strings.TrimSpace(line))
		}
		if joined.String() != "render.go" {
			t.Fatalf("expected lossless cell wrapping at width 4, got %q (raw:\n%s)", joined.String(), wrappedNarrow)
		}
	})

	t.Run("strict width invariant across kitchen-sink markdown and narrow widths", func(t *testing.T) {
		t.Parallel()
		doc := strings.Join([]string{
			"# Orchestrator V2 Summary ⚡",
			"",
			"Updated `internal/tui/markdown.go` and [docs](https://example.com/very/long/documentation/path/with/segments).",
			"",
			"- Parent item with **bold styled wrapping phrase** and `code_token_here`",
			"  - Child item referencing internal/tui/markdown.go:10-40 ⎇ ✓",
			"    1. Deeply nested numbered step with https://example.com/unbroken/url/segment/1234567890",
			"",
			"> Nested quote:",
			"> > Inner quote with *italic text* and ~~deprecated~~ notes.",
			"",
			"```ts",
			"export function computeVeryLongFunctionName(firstParameter: string, secondParameter: number): boolean {",
			"  return firstParameter.length > secondParameter;",
			"}",
			"```",
			"",
			"| Status | Color | Notes |",
			"| --- | --- | --- |",
			"| Approval | `#F59E0B` | Pending tool approval |",
			"| Working | `#38BDF8` | Active turn streaming ⚡ |",
			"",
			"---",
		}, "\n")

		for _, maxW := range []int{12, 20, 32, 48, 80, 120} {
			out := renderer.Render(doc, maxW)
			if strings.TrimSpace(ansi.Strip(out)) == "" {
				t.Fatalf("width=%d: expected non-empty output", maxW)
			}
			for i, line := range strings.Split(out, "\n") {
				if gotW := ansi.StringWidth(line); gotW > maxW {
					t.Fatalf("width=%d line %d exceeded limit (%d): %q", maxW, i, gotW, line)
				}
				assertBalancedCSI(t, line)
			}
		}

	})

	t.Run("headings differentiate H1 H2 H3 visually", func(t *testing.T) {
		t.Parallel()
		h1 := renderer.Render("# Title", 40)
		h2 := renderer.Render("## Title", 40)
		h3 := renderer.Render("### Title", 40)
		if h1 == h2 || h2 == h3 || h1 == h3 {
			t.Fatalf("expected distinct ANSI styles for H1, H2, H3:\nh1=%q\nh2=%q\nh3=%q", h1, h2, h3)
		}
		for _, out := range []string{h1, h2, h3} {
			assertBalancedCSI(t, out)
		}
	})
}
