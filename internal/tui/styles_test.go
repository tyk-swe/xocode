package tui

import (
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/tyk-swe/xocode/internal/domain"
)

func newTrueColorTheme() Theme {
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.TrueColor)
	base := DefaultTheme()

	bind := func(s lipgloss.Style) lipgloss.Style {
		return s.Renderer(r)
	}

	base.PaneTitle = bind(base.PaneTitle)
	base.TabActive = bind(base.TabActive)
	base.TabInactive = bind(base.TabInactive)
	base.PillApproval = bind(base.PillApproval)
	base.PillInput = bind(base.PillInput)
	base.PillWorking = bind(base.PillWorking)
	base.PillFailed = bind(base.PillFailed)
	base.PillPlanReady = bind(base.PillPlanReady)
	base.PillDone = bind(base.PillDone)
	base.PillWorktree = bind(base.PillWorktree)
	base.Muted = bind(base.Muted)
	base.Subtle = bind(base.Subtle)
	base.DiffAdd = bind(base.DiffAdd)
	base.MdH1 = bind(base.MdH1)
	base.MdH2 = bind(base.MdH2)
	base.MdH3 = bind(base.MdH3)
	base.MdBold = bind(base.MdBold)
	base.MdItalic = bind(base.MdItalic)
	base.MdStrike = bind(base.MdStrike)
	base.MdInlineCode = bind(base.MdInlineCode)
	base.MdLinkText = bind(base.MdLinkText)
	base.MdLinkURL = bind(base.MdLinkURL)
	base.MdFileChip = bind(base.MdFileChip)
	base.MdBlockquote = bind(base.MdBlockquote)
	base.MdRule = bind(base.MdRule)
	base.MdCodeBlock = bind(base.MdCodeBlock)
	base.MdCodeLang = bind(base.MdCodeLang)
	base.MdTableHeader = bind(base.MdTableHeader)
	base.MdTableBorder = bind(base.MdTableBorder)
	base.MdTableCell = bind(base.MdTableCell)
	return base
}

func assertBalancedCSI(t *testing.T, s string) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Fatalf("invalid UTF-8 in %q", s)
	}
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
		i = j
	}
	if strings.Contains(s, "\x1b[") {
		if active := updateActiveSGR("", s); active != "" {
			t.Fatalf("unclosed SGR state %q remaining at end of %q", active, s)
		}
	}
}

func TestTruncateStringANSISafe(t *testing.T) {
	t.Parallel()
	theme := newTrueColorTheme()

	t.Run("sidebar THREADS (0) header is not prematurely truncated", func(t *testing.T) {
		t.Parallel()
		styledHeader := theme.PaneTitle.Render("THREADS (0)")
		if !strings.Contains(styledHeader, "\x1b[") {
			t.Fatalf("expected TrueColor ANSI sequences in styled header, got %q", styledHeader)
		}

		got := truncateString(styledHeader, 24)
		if ansi.Strip(got) != "THREADS (0)" {
			t.Fatalf("expected intact header 'THREADS (0)', got %q (raw %q)", ansi.Strip(got), got)
		}
		assertBalancedCSI(t, got)

		short := truncateString(styledHeader, 8)
		if gotW := ansi.StringWidth(short); gotW > 8 {
			t.Fatalf("expected width <= 8, got %d (%q)", gotW, short)
		}
		if ansi.Strip(short) != "THREADS…" {
			t.Fatalf("expected 'THREADS…', got %q", ansi.Strip(short))
		}
		assertBalancedCSI(t, short)
	})

	t.Run("inspector tab bar never blanks or corrupts escape sequences", func(t *testing.T) {
		t.Parallel()
		tabs := strings.Join([]string{
			theme.TabActive.Render("Checkpoints"),
			theme.TabInactive.Render("Info"),
			theme.TabInactive.Render("Subagents"),
			theme.TabInactive.Render("Workflows"),
		}, " ")

		for _, width := range []int{46, 34, 24, 16, 10, 4, 1} {
			got := truncateString(tabs, width)
			if gotW := ansi.StringWidth(got); gotW > width {
				t.Fatalf("width=%d: exceeded limit with visual width %d (%q)", width, gotW, got)
			}
			plain := strings.TrimSpace(ansi.Strip(got))
			if width >= 4 && plain == "" {
				t.Fatalf("width=%d: inspector tab bar rendered blank (%q)", width, got)
			}
			assertBalancedCSI(t, got)
		}

		full := truncateString(tabs, 60)
		plainFull := ansi.Strip(full)
		for _, want := range []string{"Checkpoints", "Info", "Subagents", "Workflows"} {
			if !strings.Contains(plainFull, want) {
				t.Fatalf("expected %q in wide tab bar, got %q", want, plainFull)
			}
		}
	})

	t.Run("wide Unicode glyphs respect cell widths", func(t *testing.T) {
		t.Parallel()
		sample := theme.PillWorktree.Render("⎇ feat/offline-sync") + " " + theme.PillWorking.Render("⚡ Working ✓ ◈")
		for width := 0; width <= 40; width++ {
			got := truncateString(sample, width)
			if gotW := ansi.StringWidth(got); gotW > width {
				t.Fatalf("width=%d: got visual width %d for %q", width, gotW, got)
			}
			assertBalancedCSI(t, got)
		}
	})
}

func TestAlignLeftRightAndWidthHelpers(t *testing.T) {
	t.Parallel()
	theme := newTrueColorTheme()

	t.Run("padRightVisual pads styled and wide text accurately", func(t *testing.T) {
		t.Parallel()
		styled := theme.PillWorking.Render("⚡ Fast")
		padded := padRightVisual(styled, 20)
		if gotW := visualWidth(padded); gotW != 20 {
			t.Fatalf("expected padded width 20, got %d (%q)", gotW, padded)
		}
		assertBalancedCSI(t, padded)

		unchanged := padRightVisual("already-wider-text", 5)
		if unchanged != "already-wider-text" {
			t.Fatalf("expected padRightVisual not to shrink wider text, got %q", unchanged)
		}
	})

	t.Run("alignLeftRight handles wide glyphs, ANSI styles, and narrow widths", func(t *testing.T) {
		t.Parallel()
		left := theme.PaneTitle.Render("XOCODE · xocode · Implement T3 UX")
		right := theme.PillWorktree.Render("⎇ feat/tui") + " " + theme.PillWorking.Render("⚡ Fast")

		wide := alignLeftRight(left, right, 80)
		if gotW := visualWidth(wide); gotW != 80 {
			t.Fatalf("expected exact width 80 when both fit, got %d", gotW)
		}
		plainWide := ansi.Strip(wide)
		if !strings.HasPrefix(plainWide, "XOCODE") || !strings.HasSuffix(plainWide, "⚡ Fast ") {
			t.Fatalf("expected left prefix and right suffix in %q", plainWide)
		}
		assertBalancedCSI(t, wide)

		for _, w := range []int{0, 1, 2, 3, 4, 8, 12, 20, 32, 48} {
			got := alignLeftRight(left, right, w)
			if gotW := visualWidth(got); gotW > w {
				t.Fatalf("width=%d: alignLeftRight overflowed to %d (%q)", w, gotW, got)
			}
			assertBalancedCSI(t, got)
		}

		rightOnly := alignLeftRight("", "◈ 24m", 12)
		if gotW := visualWidth(rightOnly); gotW != 12 {
			t.Fatalf("expected right-aligned width 12, got %d (%q)", gotW, rightOnly)
		}
		if !strings.HasSuffix(rightOnly, "◈ 24m") {
			t.Fatalf("expected right-aligned suffix, got %q", rightOnly)
		}
	})

	t.Run("clipLinesToWidth clips every line safely", func(t *testing.T) {
		t.Parallel()
		multiline := strings.Join([]string{
			theme.PaneTitle.Render("Short line"),
			theme.PillApproval.Render("Very long styled approval banner ⚡ ✓ ◈"),
		}, "\n")
		clipped := clipLinesToWidth(multiline, 14)
		lines := strings.Split(clipped, "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines, got %d", len(lines))
		}
		for i, line := range lines {
			if gotW := visualWidth(line); gotW > 14 {
				t.Fatalf("line %d exceeded width 14: got %d (%q)", i, gotW, line)
			}
			assertBalancedCSI(t, line)
		}
	})
}

func TestThreadStatusBadgePriorityHierarchy(t *testing.T) {
	t.Parallel()
	theme := DefaultTheme()
	now := time.Now().UTC()
	runID := domain.RunID("run_1")

	cases := []struct {
		name      string
		shell     domain.ThreadShell
		wantLabel string
	}{
		{
			name: "approval beats running and failed",
			shell: domain.ThreadShell{
				Status:            domain.ShellStatusRunning,
				HasActionablePlan: true,
				PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
					ID:   "req_1",
					Kind: domain.RequestKindCommand,
				},
			},
			wantLabel: "Approval",
		},
		{
			name: "input beats running",
			shell: domain.ThreadShell{
				Status: domain.ShellStatusRunning,
				PendingRuntimeRequest: &domain.PendingRuntimeRequestSummary{
					ID:   "req_2",
					Kind: domain.RequestKindUserInput,
				},
			},
			wantLabel: "Input",
		},
		{
			name: "working beats plan ready",
			shell: domain.ThreadShell{
				Status:            domain.ShellStatusRunning,
				ActiveRunID:       &runID,
				HasActionablePlan: true,
			},
			wantLabel: "Working",
		},
		{
			name: "failed beats plan ready",
			shell: domain.ThreadShell{
				Status:            domain.ShellStatusFailed,
				HasActionablePlan: true,
			},
			wantLabel: "Failed",
		},
		{
			name: "plan ready beats completed",
			shell: domain.ThreadShell{
				Status:            domain.ShellStatusCompleted,
				InteractionMode:   domain.InteractionModePlan,
				HasActionablePlan: true,
			},
			wantLabel: "Plan Ready",
		},
		{
			name: "completed renders Done",
			shell: domain.ThreadShell{
				Status: domain.ShellStatusCompleted,
			},
			wantLabel: "Done",
		},
		{
			name: "waiting renders Waiting",
			shell: domain.ThreadShell{
				Status: domain.ShellStatusWaiting,
			},
			wantLabel: "Waiting",
		},
		{
			name: "archived idle renders Settled",
			shell: domain.ThreadShell{
				Status:     domain.ShellStatusIdle,
				ArchivedAt: &now,
			},
			wantLabel: "Settled",
		},
		{
			name: "plain idle has no badge",
			shell: domain.ThreadShell{
				Status: domain.ShellStatusIdle,
			},
			wantLabel: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			label, _, _ := theme.ThreadStatusBadge(tc.shell)
			if label != tc.wantLabel {
				t.Fatalf("expected label %q, got %q", tc.wantLabel, label)
			}
			rendered := ansi.Strip(theme.RenderInboxStatusPill(tc.shell))
			if tc.wantLabel == "" && rendered != "" {
				t.Fatalf("expected empty pill for idle, got %q", rendered)
			}
			if tc.wantLabel != "" && !strings.Contains(rendered, tc.wantLabel) {
				t.Fatalf("expected rendered pill to contain %q, got %q", tc.wantLabel, rendered)
			}
		})
	}
}

func TestWrapTextPreserveIndent(t *testing.T) {
	t.Parallel()
	input := "    indented paragraph with multiple words that must wrap cleanly across lines\n" +
		"  second level with a_very_long_unbroken_identifier_that_exceeds_line_width"

	got := wrapTextPreserveIndent(input, 28)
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
	theme := newTrueColorTheme()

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

		out := renderMarkdownWithTheme(md, 40, theme)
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
			"See [T3 Code](https://github.com/pingdotgg/t3code) and edit `internal/tui/styles.go` or internal/tui/markdown.go:42.",
			"",
			"> Blockquote with **styled** text that wraps across lines nicely.",
			"",
			"---",
		}, "\n")

		out := renderMarkdownWithTheme(md, 48, theme)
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
			"internal/tui/styles.go",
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

		out := renderMarkdownWithTheme(md, 34, theme)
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
			"| `styles.go` | `a | b` | Ready |",
			"| `markdown.go` | Long description value that wraps | Done |",
		}, "\n")

		for _, maxW := range []int{60, 36, 18, 12} {
			out := renderMarkdownWithTheme(md, maxW, theme)
			plain := ansi.Strip(out)
			if maxW >= 36 {
				for _, want := range []string{"Component", "styles.go", "a | b", "Ready", "markdown.go", "Done"} {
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

		wrappedNarrow := ansi.Strip(renderMarkdownWithTheme("| File |\n| --- |\n| `styles.go` |", 4, theme))
		var joined strings.Builder
		for _, line := range strings.Split(wrappedNarrow, "\n") {
			if strings.HasPrefix(line, "─") || strings.HasPrefix(line, "File") {
				continue
			}
			joined.WriteString(strings.TrimSpace(line))
		}
		if joined.String() != "styles.go" {
			t.Fatalf("expected lossless cell wrapping at width 4, got %q (raw:\n%s)", joined.String(), wrappedNarrow)
		}
	})

	t.Run("strict width invariant across kitchen-sink markdown and narrow widths", func(t *testing.T) {
		t.Parallel()
		doc := strings.Join([]string{
			"# Orchestrator V2 Summary ⚡",
			"",
			"Updated `internal/tui/styles.go` and [docs](https://example.com/very/long/documentation/path/with/segments).",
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
			out := renderMarkdownWithTheme(doc, maxW, theme)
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

		if got := renderMarkdown("Hello **world**", 40); !strings.Contains(ansi.Strip(got), "Hello world") {
			t.Fatalf("expected default renderMarkdown to render inline bold, got %q", got)
		}
	})
}
