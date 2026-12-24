package diffview

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func patch(path, hunks string) string {
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n%[2]s", path, hunks)
}

func view(t *testing.T, result checkpoint.DiffResult, width, height int) View {
	t.Helper()
	files, err := Files(result)
	if err != nil {
		t.Fatal(err)
	}
	return New(ui.Dark()).Resize(width, height).WithFiles(files)
}

func rows(v View) []string {
	return strings.Split(ansi.Strip(v.Render()), "\n")
}

func TestRowsAreNumberedFromTheSideTheyBelongTo(t *testing.T) {
	t.Parallel()
	v := view(t, checkpoint.DiffResult{Patch: patch("m.go", "@@ -7,3 +9,3 @@\n keep\n-beta\n+BETA\n tail\n")}, 80, 8)
	var got []string
	for _, row := range rows(v)[2:6] {
		got = append(got, strings.Join(strings.Fields(row), " "))
	}
	if want := []string{"9 keep", "8 - beta", "10 + BETA", "11 tail"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestTruncatedDiffKeepsCompleteFiles(t *testing.T) {
	t.Parallel()
	cut := patch("b.go", "@@ -1,40 +1,40 @@\n-partial\n... (diff truncated)\n")
	v := view(t, checkpoint.DiffResult{
		Truncated: true,
		Patch:     patch("a.go", "@@ -1 +1 @@\n-before\n+complete\n") + cut,
		Files: []checkpoint.FileDiffStat{
			{Path: "a.go", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			{Path: "b.go", Status: checkpoint.FileModified, Insertions: 40, Deletions: 40},
		},
	}, 80, 20)
	got := strings.Join(rows(v), "\n")
	for _, want := range []string{"complete", "b.go", "Not shown because the diff was truncated"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "partial") {
		t.Errorf("a cut file must not be shown as if it were complete:\n%s", got)
	}
}

func TestSingleFileTruncatedDiffPreservesCompleteHunksAndLines(t *testing.T) {
	t.Parallel()
	t.Run("multi-hunk single file keeps earlier hunks and complete lines of cut hunk", func(t *testing.T) {
		t.Parallel()
		cut := patch("only.go", "@@ -1,2 +1,2 @@\n-old1\n+new1\n ctx\n@@ -20,30 +20,30 @@\n-old2\n+new2\n+half_li\n... (diff truncated)\n")
		v := view(t, checkpoint.DiffResult{
			Truncated: true,
			Patch:     cut,
			Files: []checkpoint.FileDiffStat{
				{Path: "only.go", Status: checkpoint.FileModified, Insertions: 31, Deletions: 31},
			},
		}, 80, 20)
		got := strings.Join(rows(v), "\n")
		for _, want := range []string{"only.go", "new1", "new2", "Diff truncated"} {
			if !strings.Contains(got, want) {
				t.Errorf("expected %q in:\n%s", want, got)
			}
		}
	})

	t.Run("single hunk truncated mid-line keeps complete lines", func(t *testing.T) {
		t.Parallel()
		cut := patch("big.go", "@@ -0,0 +1,500 @@\n+first line\n+second line\n+cut_mid_line... (diff truncated)\n")
		v := view(t, checkpoint.DiffResult{
			Truncated: true,
			Patch:     cut,
		}, 80, 20)
		got := strings.Join(rows(v), "\n")
		for _, want := range []string{"big.go", "first line", "second line", "Diff truncated"} {
			if !strings.Contains(got, want) {
				t.Errorf("expected %q in:\n%s", want, got)
			}
		}
		if strings.Contains(got, "cut_mid_line") {
			t.Errorf("incomplete cut line must not appear:\n%s", got)
		}
	})

	t.Run("cut before any hunk falls back to truncated notice", func(t *testing.T) {
		t.Parallel()
		v := view(t, checkpoint.DiffResult{
			Truncated: true,
			Patch:     "diff --git a/header.go b/header.go\n... (diff truncated)\n",
			Files: []checkpoint.FileDiffStat{
				{Path: "header.go", Status: checkpoint.FileModified, Insertions: 10, Deletions: 2},
			},
		}, 80, 20)
		got := strings.Join(rows(v), "\n")
		if !strings.Contains(got, "Not shown because the diff was truncated") {
			t.Fatalf("expected truncated fallback note, got:\n%s", got)
		}
	})
}

func TestFileContentCannotDriveTheTerminal(t *testing.T) {
	t.Parallel()
	v := view(t, checkpoint.DiffResult{Patch: patch("e.txt", "@@ -0,0 +1 @@\n+\x1b]0;owned\x07\x1b[2Jtext\n")}, 80, 8)
	got := v.Render()
	if strings.Contains(got, "\x1b]") || strings.Contains(got, "\x1b[2J") || !strings.Contains(ansi.Strip(got), "+ text") {
		t.Fatalf("expected escapes removed and the text kept: %q", got)
	}
}

func TestNavigationMovesBetweenFilesAndHunks(t *testing.T) {
	t.Parallel()
	long := "@@ -1,6 +1,6 @@\n a\n b\n c\n d\n e\n-f\n+F\n@@ -40 +40 @@\n-late\n+LATE\n"
	result := checkpoint.DiffResult{Patch: patch("first.go", long) + patch("second.go", long)}
	top := func(v View) string { return rows(v)[0] }
	press := func(v View, key string) View {
		t.Helper()
		next, ok := v.Key(key)
		if !ok {
			t.Fatalf("key %q was not handled", key)
		}
		return next
	}

	narrow := view(t, result, 80, 5)
	if got := top(press(narrow, "n")); !strings.Contains(got, "second.go") {
		t.Fatalf("n must scroll to the next file, top row %q", got)
	}
	if got := top(press(press(narrow, "n"), "p")); !strings.Contains(got, "first.go") {
		t.Fatalf("p must scroll back to the previous file, top row %q", got)
	}
	hunk := press(press(narrow, "]"), "]")
	if got := top(hunk); !strings.Contains(got, "@@ -40") {
		t.Fatalf("] must scroll to the next hunk, top row %q", got)
	}
	if got := top(press(hunk, "[")); !strings.Contains(got, "@@ -1,6") {
		t.Fatalf("[ must scroll to the previous hunk, top row %q", got)
	}
	single := press(press(narrow, "s"), "n")
	for range 40 {
		single = press(single, "j")
	}
	if got := strings.Join(rows(single), "\n"); strings.Contains(got, "first.go") || !strings.Contains(got, "LATE") {
		t.Fatalf("single file mode must show only the chosen file:\n%s", got)
	}

	wide := view(t, result, 120, 5)
	if got := rows(wide)[1]; !strings.Contains(got, "second.go") {
		t.Fatalf("a wide terminal must list the files, got %q", got)
	}
	if got := top(wide.Click(2, 1)); !strings.Contains(got, "M second.go  +2 -2") {
		t.Fatalf("clicking a listed file must show it, top row %q", got)
	}
	if got := rows(press(wide, "b"))[1]; strings.Contains(got, "second.go") {
		t.Fatalf("b must hide the file list, got %q", got)
	}

	shortWide := view(t, result, 120, 1)
	if got := rows(shortWide)[0]; !strings.Contains(got, "first.go") {
		t.Fatalf("expected first.go at top of 1-row file list, got %q", got)
	}
	scrolled := shortWide.ScrollList(1)
	if got := rows(scrolled)[0]; !strings.Contains(got, "second.go") {
		t.Fatalf("ScrollList(1) must scroll file list to second.go, got %q", got)
	}
}

func TestSelectionCapturesBothSidesOfRenamesAndRetainsCodeAcrossRefresh(t *testing.T) {
	t.Parallel()
	raw := "diff --git a/one.go b/two.go\nsimilarity index 60%\nrename from one.go\nrename to two.go\n--- a/one.go\n+++ b/two.go\n@@ -4,3 +4,3 @@\n-old\n-older\n+new\n+newer\n tail\n" + patch("three.go", "@@ -0,0 +1 @@\n+third\n")
	v := view(t, checkpoint.DiffResult{Patch: raw}, 90, 18)
	keyboard, _ := v.Key("j")
	keyboard, _ = keyboard.Key("j")
	keyboard, _ = keyboard.Key("v")
	line, err := keyboard.Selection()
	if err != nil || line.Side != "new" || line.Code != "new" {
		t.Fatalf("keyboard selection %+v %v", line, err)
	}
	v, _ = v.Key("v")
	v, _ = v.Key("j")
	removed, err := v.Selection()
	if err != nil || removed.Side != "old" || removed.File != "two.go" || removed.Previous != "one.go" || removed.Start != 4 || removed.End != 5 || removed.Code != "old\nolder" {
		t.Fatalf("old side %+v %v", removed, err)
	}
	v = v.ClearSelection().Click(20, 4).Click(20, 5)
	added, err := v.Selection()
	if err != nil || added.Side != "new" || added.Code != "new\nnewer" {
		t.Fatalf("new side %+v %v", added, err)
	}
	v = v.ClearSelection().Click(20, 10)
	third, err := v.Selection()
	if err != nil || third.File != "three.go" || third.Code != "third" {
		t.Fatalf("second file %+v %v\n%s", third, err, ansi.Strip(v.Render()))
	}
	changed, _ := Files(checkpoint.DiffResult{Patch: patch("two.go", "@@ -4 +4 @@\n-old\n+changed\n")})
	v = v.WithFiles(changed)
	if _, err := v.Selection(); err == nil || !strings.Contains(added.Feedback("branch", "edit"), "newer") {
		t.Fatal("selection was silently retargeted")
	}
	if _, err := Capture(changed, "two.go", "new", 4, 7); err == nil {
		t.Fatal("accepted a missing line")
	}
	if _, err := Capture([]File{{Path: "binary", Binary: true}}, "binary", "old", 1, 1); err == nil {
		t.Fatal("accepted a binary diff")
	}
}

func TestSplitLayoutPairsChangesAndFallsBackWhenNarrow(t *testing.T) {
	t.Parallel()
	diff := checkpoint.DiffResult{
		Patch: patch("m.go", "@@ -7,4 +9,3 @@\n keep\n-beta\n-extra\n+BETA\n tail\n"),
	}

	wide := view(t, diff, 90, 10)
	split, ok := wide.Key("S")
	if !ok || !split.Split() {
		t.Fatalf("expected S to toggle split mode")
	}
	gotRows := rows(split)
	if !strings.Contains(gotRows[2], "│") || !strings.Contains(gotRows[2], "7") || !strings.Contains(gotRows[2], "9") {
		t.Fatalf("expected context row with both gutters and divider, got %q", gotRows[2])
	}
	if !strings.Contains(gotRows[3], "- beta") || !strings.Contains(gotRows[3], "+ BETA") || !strings.Contains(gotRows[3], "│") {
		t.Fatalf("expected paired removed/added row, got %q", gotRows[3])
	}
	leftHalf, rightHalf, hasDiv := strings.Cut(gotRows[4], "│")
	if !hasDiv || !strings.Contains(leftHalf, "- extra") || strings.TrimSpace(rightHalf) != "" {
		t.Fatalf("expected unmatched removed line on left with blank right column, got %q", gotRows[4])
	}

	selected, _ := split.Key("j")
	selected, _ = selected.Key("v")
	sel, err := selected.Selection()
	if err != nil || sel.Side != "new" || sel.Code != "BETA" {
		t.Fatalf("expected paired row selection on new side, got %+v err=%v", sel, err)
	}
	oldOnly, _ := split.Key("j")
	oldOnly, _ = oldOnly.Key("j")
	oldOnly, _ = oldOnly.Key("v")
	selOld, err := oldOnly.Selection()
	if err != nil || selOld.Side != "old" || selOld.Code != "extra" {
		t.Fatalf("expected left-only row selection on old side, got %+v err=%v", selOld, err)
	}

	narrow := view(t, diff, 79, 10)
	narrowSplit, _ := narrow.Key("S")
	narrowText := strings.Join(rows(narrowSplit), "\n")
	if strings.Contains(narrowText, "│") {
		t.Fatalf("expected width < 80 to fall back to unified layout:\n%s", narrowText)
	}
	if !strings.Contains(narrowText, "- beta") || !strings.Contains(narrowText, "+ BETA") {
		t.Fatalf("expected unified lines preserved on narrow fallback:\n%s", narrowText)
	}

	withList := view(t, diff, 110, 10)
	withList, _ = withList.Key("S")
	if strings.Contains(strings.Join(rows(withList), "\n"), "│") {
		t.Fatalf("expected bodyWidth < 80 (with file list visible) to fall back to unified")
	}
	listHidden, _ := withList.Key("b")
	if !strings.Contains(strings.Join(rows(listHidden), "\n"), "│") {
		t.Fatalf("expected hiding file list to activate split layout when bodyWidth >= 80")
	}
}

func TestCrossFileSearchHighlightsAndRevealsMatchesInSingleMode(t *testing.T) {
	t.Parallel()
	diff := checkpoint.DiffResult{
		Patch: patch("alpha.go", "@@ -1,3 +1,3 @@\n keep\n-oldNeedle\n+newValue\n tail\n") +
			patch("needle_second.go", "@@ -1,3 +1,3 @@\n intro\n-other\n+NEEDLE_MATCH\n end\n"),
	}

	v := view(t, diff, 90, 8)
	v, _ = v.Key("s")
	v = v.Search("needle")
	q, cur, total := v.SearchStatus()
	if q != "needle" || cur != 1 || total != 3 {
		t.Fatalf("SearchStatus() = (%q, %d, %d), want (%q, 1, 3)", q, cur, total, "needle")
	}
	rawRender := v.Render()
	plainRender := ansi.Strip(rawRender)
	if !strings.Contains(plainRender, "alpha.go") || !strings.Contains(plainRender, "oldNeedle") {
		t.Fatalf("expected first match in alpha.go, got:\n%s", plainRender)
	}
	if rawRender == plainRender {
		t.Fatalf("expected ANSI styling in highlighted render")
	}

	v = v.NextMatch()
	_, cur, total = v.SearchStatus()
	if cur != 2 || total != 3 {
		t.Fatalf("after NextMatch: (%d, %d), want (2, 3)", cur, total)
	}
	if got := strings.Join(rows(v), "\n"); !strings.Contains(got, "needle_second.go") || strings.Contains(got, "alpha.go") {
		t.Fatalf("expected single-file mode to reveal second file on path match, got:\n%s", got)
	}

	v = v.NextMatch()
	_, cur, _ = v.SearchStatus()
	if cur != 3 {
		t.Fatalf("expected match 3/3, got %d", cur)
	}
	if got := strings.Join(rows(v), "\n"); !strings.Contains(got, "NEEDLE_MATCH") {
		t.Fatalf("expected case-insensitive hunk match visible, got:\n%s", got)
	}

	v = v.NextMatch()
	_, cur, _ = v.SearchStatus()
	if cur != 1 {
		t.Fatalf("expected NextMatch to wrap to 1, got %d", cur)
	}

	v = v.PrevMatch()
	_, cur, _ = v.SearchStatus()
	if cur != 3 {
		t.Fatalf("expected PrevMatch to wrap to 3, got %d", cur)
	}

	v = v.ClearSearch()
	q, cur, total = v.SearchStatus()
	if q != "" || cur != 0 || total != 0 {
		t.Fatalf("ClearSearch() status = (%q, %d, %d), want (\"\", 0, 0)", q, cur, total)
	}

	split := view(t, diff, 90, 12)
	split, _ = split.Key("S")
	split = split.Search("needle")
	_, cur, total = split.SearchStatus()
	if cur != 1 || total != 3 {
		t.Fatalf("split search status = (%d, %d), want (1, 3)", cur, total)
	}
	if got := strings.Join(rows(split), "\n"); !strings.Contains(got, "│") || !strings.Contains(got, "oldNeedle") {
		t.Fatalf("expected split search to preserve split layout and show match:\n%s", got)
	}
}
