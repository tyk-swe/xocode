package diffview

import (
	"fmt"
	"image/color"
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
	if got := rows(press(shortWide, "n"))[0]; strings.Contains(got, "first.go") {
		t.Fatalf("n must scroll the file list to keep the selected file visible, got %q", got)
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
	if !withList.EffectiveSplit() || withList.ListColumns() != 0 || !strings.Contains(strings.Join(rows(withList), "\n"), "│") {
		t.Fatalf("expected S at 110 columns to auto-hide file list and render split layout")
	}
	listShown, _ := withList.Key("b")
	if listShown.EffectiveSplit() || listShown.ListColumns() == 0 || strings.Contains(strings.Join(rows(listShown), "\n"), "│") {
		t.Fatalf("expected showing file list at 110 columns to fall back to unified when bodyWidth < 80")
	}
}

func TestSplitFeedbackUsesTheClickedOrSearchedSide(t *testing.T) {
	t.Parallel()
	diff := checkpoint.DiffResult{Patch: patch("m.go", "@@ -9,4 +19,4 @@\n keep\n-old_one\n-old_two\n+new_one\n+new_two\n tail\n")}
	split, _ := view(t, diff, 130, 20).Key("S")
	expect := func(v View, side, code string, start int) {
		t.Helper()
		sel, err := v.Selection()
		if err != nil || sel.Side != side || sel.Code != code || sel.Start != start {
			t.Fatalf("wanted %s line %d with %q, got %+v, err=%v", side, start, code, sel, err)
		}
	}
	left := split.Click(50, 3)
	expect(left, "old", "old_one", 10)
	expect(left.Click(50, 4), "old", "old_one\nold_two", 10)
	narrow := left.Click(50, 4).Resize(72, 6)
	expect(narrow, "old", "old_one\nold_two", 10)
	expect(narrow.Resize(130, 20), "old", "old_one\nold_two", 10)
	expect(split.Click(104, 4).Resize(72, 6), "new", "new_two", 21)
	expect(split.Click(50, 2).Resize(72, 6), "old", "keep", 9)
	expect(split.Click(104, 2).Click(104, 4).Resize(72, 6), "new", "keep\nnew_one\nnew_two", 19)
	expect(left.Click(104, 3), "new", "new_one", 20)
	removed, _ := split.Search("old_two").Key("v")
	expect(removed, "old", "old_two", 11)
	added, _ := split.Search("new_two").Key("v")
	expect(added, "new", "new_two", 21)

	long := strings.Repeat("removed ", 12) + "end"
	wrapped, _ := view(t, checkpoint.DiffResult{Patch: patch("m.go", "@@ -1 +1 @@\n-"+long+"\n+short\n")}, 90, 12).Key("S")
	continued, _ := wrapped.Key("j")
	selected, _ := continued.Key("v")
	expect(selected, "old", long, 1)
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

func fgRGB(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("38;2;%d;%d;%d", r>>8, g>>8, b>>8)
}

func bgRGB(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("48;2;%d;%d;%d", r>>8, g>>8, b>>8)
}

func TestCursorAndSelectionPreserveSyntaxAndDiffColors(t *testing.T) {
	t.Parallel()
	palette := ui.Dark()
	diff := checkpoint.DiffResult{
		Patch: patch("main.go", "@@ -1,3 +1,3 @@\n keep := 1\n-func oldName() string { return \"old\" }\n+func newName() string { return \"new\" }\n tail := 2\n"),
	}
	v := view(t, diff, 90, 10)
	normalRows := strings.Split(v.Render(), "\n")

	cursorRemoved, _ := v.Key("j")
	removedRow := strings.Split(cursorRemoved.Render(), "\n")[3]
	if removedRow == normalRows[3] {
		t.Fatalf("expected cursor row to be visually distinct from normal row")
	}
	for _, seq := range []string{fgRGB(palette.Syntax.Keyword), fgRGB(palette.Syntax.String), fgRGB(palette.Diff.Removed), bgRGB(palette.Diff.RemovedGutter)} {
		if !strings.Contains(removedRow, seq) {
			t.Fatalf("expected removed cursor row to keep ANSI sequence %q, got %q", seq, removedRow)
		}
	}

	cursorAdded, _ := cursorRemoved.Key("j")
	addedRow := strings.Split(cursorAdded.Render(), "\n")[4]
	if addedRow == normalRows[4] {
		t.Fatalf("expected added cursor row to be visually distinct from normal row")
	}
	for _, seq := range []string{fgRGB(palette.Syntax.Keyword), fgRGB(palette.Syntax.String), fgRGB(palette.Diff.Added), bgRGB(palette.Diff.AddedGutter)} {
		if !strings.Contains(addedRow, seq) {
			t.Fatalf("expected added cursor row to keep ANSI sequence %q, got %q", seq, addedRow)
		}
	}

	selectedRemoved, _ := cursorRemoved.Key("v")
	selRemovedRow := strings.Split(selectedRemoved.Render(), "\n")[3]
	wantRemovedBlend := bgRGB(ui.Blend(palette.Selected, palette.Diff.RemovedBg, selectionBodyAlpha))
	for _, seq := range []string{fgRGB(palette.Syntax.Keyword), fgRGB(palette.Syntax.String), fgRGB(palette.Diff.Removed), wantRemovedBlend} {
		if !strings.Contains(selRemovedRow, seq) {
			t.Fatalf("expected selected removed row to keep ANSI sequence %q, got %q", seq, selRemovedRow)
		}
	}

	selectedAdded, _ := cursorAdded.Key("v")
	selAddedRow := strings.Split(selectedAdded.Render(), "\n")[4]
	wantAddedBlend := bgRGB(ui.Blend(palette.Selected, palette.Diff.AddedBg, selectionBodyAlpha))
	for _, seq := range []string{fgRGB(palette.Syntax.Keyword), fgRGB(palette.Syntax.String), fgRGB(palette.Diff.Added), wantAddedBlend} {
		if !strings.Contains(selAddedRow, seq) {
			t.Fatalf("expected selected added row to keep ANSI sequence %q, got %q", seq, selAddedRow)
		}
	}
	if wantRemovedBlend == wantAddedBlend {
		t.Fatalf("expected blended backgrounds for added and removed selections to remain distinct")
	}

	split, _ := v.Key("S")
	splitSelected, _ := split.Key("j")
	splitSelected, _ = splitSelected.Key("v")
	splitRow := strings.Split(splitSelected.Render(), "\n")[3]
	for _, seq := range []string{fgRGB(palette.Syntax.Keyword), fgRGB(palette.Diff.Removed), fgRGB(palette.Diff.Added)} {
		if !strings.Contains(splitRow, seq) {
			t.Fatalf("expected selected split row to keep ANSI sequence %q, got %q", seq, splitRow)
		}
	}
}

func TestScrollPreservesActiveSelectionAndCursorExtendsAfterScroll(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	lines.WriteString("@@ -0,0 +1,20 @@\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&lines, "+line_%02d\n", i)
	}
	diff := checkpoint.DiffResult{
		Patch: patch("first.go", lines.String()) + patch("second.go", "@@ -0,0 +1 @@\n+other_file\n"),
	}

	v := view(t, diff, 80, 6)
	v, _ = v.Key("v")
	v, _ = v.Key("j")
	before, err := v.Selection()
	if err != nil || before.Start != 1 || before.End != 2 {
		t.Fatalf("initial selection = %+v, err = %v", before, err)
	}

	scrolled := v.Scroll(12)
	if !scrolled.Selecting() {
		t.Fatal("Scroll must preserve active selection")
	}
	after, err := scrolled.Selection()
	if err != nil || after != before {
		t.Fatalf("selection after Scroll = %+v (err=%v), want %+v", after, err, before)
	}

	paged, _ := v.Key("pgdown")
	if !paged.Selecting() {
		t.Fatal("pgdown must preserve active selection")
	}
	pagedSel, err := paged.Selection()
	if err != nil || pagedSel != before {
		t.Fatalf("selection after pgdown = %+v (err=%v), want %+v", pagedSel, err, before)
	}

	for _, key := range []string{"ctrl+d", "G", "]"} {
		moved, _ := v.Key(key)
		if !moved.Selecting() {
			t.Fatalf("%s must preserve active selection", key)
		}
		movedSel, err := moved.Selection()
		if err != nil || movedSel != before {
			t.Fatalf("selection after %s = %+v (err=%v), want %+v", key, movedSel, err, before)
		}
	}

	extended, _ := scrolled.Key("j")
	if !extended.Selecting() {
		t.Fatal("j after scrolling away must keep selection active")
	}
	extSel, err := extended.Selection()
	if err != nil || extSel.Start != 1 || extSel.End != 3 {
		t.Fatalf("extended selection = %+v (err=%v), want lines 1-3", extSel, err)
	}
	if got := strings.Join(rows(extended), "\n"); !strings.Contains(got, "line_03") {
		t.Fatalf("j after scrolling away must bring cursor row back into viewport:\n%s", got)
	}

	if cleared := extended.ClearSelection(); cleared.Selecting() {
		t.Fatal("ClearSelection must end selection")
	}
	if toggled, _ := extended.Key("v"); toggled.Selecting() {
		t.Fatal("toggling v must clear active selection")
	}
	if nextFile, _ := extended.Key("n"); nextFile.Selecting() {
		t.Fatal("switching files with n must clear active selection")
	}
	if prevFile, _ := extended.Key("p"); prevFile.Selecting() {
		t.Fatal("switching files with p must clear active selection")
	}
	reloaded, _ := Files(diff)
	if fresh := extended.WithFiles(reloaded); fresh.Selecting() {
		t.Fatal("WithFiles must clear active selection")
	}
}

func TestScrollClearsCursorWhenNotSelecting(t *testing.T) {
	t.Parallel()
	var first, second strings.Builder
	first.WriteString("@@ -0,0 +1,20 @@\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&first, "+line_%02d\n", i)
	}
	first.WriteString("@@ -40,0 +40,5 @@\n")
	for i := 40; i < 45; i++ {
		fmt.Fprintf(&first, "+hunk2_%d\n", i)
	}
	second.WriteString("@@ -0,0 +1,8 @@\n")
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&second, "+other_%02d\n", i)
	}
	diff := checkpoint.DiffResult{
		Patch: patch("first.go", first.String()) + patch("second.go", second.String()),
	}

	v := view(t, diff, 80, 6)
	v, _ = v.Key("j")
	if path, line, ok := v.Target(); !ok || path != "first.go" || line != 2 {
		t.Fatalf("initial cursor target = (%q, %d, %v), want (first.go, 2, true)", path, line, ok)
	}

	paged, _ := v.Key("pgdown")
	path, line, ok := paged.Target()
	if !ok || path != "first.go" || line != 5 {
		t.Fatalf("target after pgdown = (%q, %d, %v), want (first.go, 5, true)", path, line, ok)
	}

	selected, _ := paged.Key("v")
	sel, err := selected.Selection()
	if err != nil || sel.File != "first.go" || sel.Start != 5 || sel.End != 5 {
		t.Fatalf("v after pgdown = %+v (err=%v), want first.go line 5", sel, err)
	}

	moved, _ := paged.Key("j")
	if path, line, ok := moved.Target(); !ok || path != "first.go" || line != 6 {
		t.Fatalf("j after pgdown target = (%q, %d, %v), want (first.go, 6, true)", path, line, ok)
	}
	if got := strings.Join(rows(moved), "\n"); !strings.Contains(got, "line_06") || strings.Contains(got, "line_02") {
		t.Fatalf("j after pgdown must stay in scrolled viewport:\n%s", got)
	}

	bottom, _ := v.Key("G")
	if path, line, ok := bottom.Target(); !ok || path != "second.go" || line != 3 {
		t.Fatalf("target after G = (%q, %d, %v), want (second.go, 3, true)", path, line, ok)
	}
	bottomSelView, _ := bottom.Key("v")
	bottomSel, err := bottomSelView.Selection()
	if err != nil || bottomSel.File != "second.go" || bottomSel.Start != 3 {
		t.Fatalf("v after G = %+v (err=%v), want second.go line 3", bottomSel, err)
	}

	hunk, _ := v.Key("]")
	hunk, _ = hunk.Key("]")
	if path, line, ok := hunk.Target(); !ok || path != "first.go" || line != 40 {
		t.Fatalf("target after hunk jump = (%q, %d, %v), want (first.go, 40, true)", path, line, ok)
	}
	hunkNext, _ := hunk.Key("j")
	if path, line, ok := hunkNext.Target(); !ok || path != "first.go" || line != 41 {
		t.Fatalf("j after hunk jump target = (%q, %d, %v), want (first.go, 41, true)", path, line, ok)
	}
}

func TestContextExpansionUnifiedAndSplitPreservesCursorSearchAndSelection(t *testing.T) {
	t.Parallel()
	fullLines := make([]string, 30)
	for i := range fullLines {
		fullLines[i] = fmt.Sprintf("ctx_line_%02d", i+1)
	}
	fullLines[9] = "changed_ten_new"
	fullLines[19] = "changed_twenty_new"
	fullLines[4] = "needle_in_expanded_top"

	diff := checkpoint.DiffResult{
		Patch: patch("sample.go",
			"@@ -9,3 +9,3 @@\n ctx_line_09\n-changed_ten_old\n+changed_ten_new\n ctx_line_11\n"+
				"@@ -19,3 +19,3 @@\n ctx_line_19\n-changed_twenty_old\n+changed_twenty_new\n ctx_line_21\n"),
	}

	v := view(t, diff, 90, 40)
	target := v.ExpandTarget()
	if !target.CanExpand || target.HasLines || target.FilePath != "sample.go" {
		t.Fatalf("initial ExpandTarget = %+v, want CanExpand=true HasLines=false", target)
	}
	if _, handled := v.Key("x"); handled {
		t.Fatal("x must return handled=false before file lines are loaded")
	}

	v = v.WithFileLines(0, fullLines)
	// Place cursor on changed_ten_new, start selection, and activate search before expanding.
	v, _ = v.Key("j")
	v, _ = v.Key("j")
	v, _ = v.Key("v")
	beforeSel, err := v.Selection()
	if err != nil || beforeSel.Code != "changed_ten_new" {
		t.Fatalf("before selection = %+v, err=%v", beforeSel, err)
	}
	v = v.Search("needle_in_expanded_top")
	if _, _, total := v.SearchStatus(); total != 0 {
		t.Fatalf("expected 0 matches before expansion, got %d", total)
	}

	expanded, ok := v.Key("x")
	if !ok {
		t.Fatal("expected x to expand context once file lines are loaded")
	}
	plain := strings.Join(rows(expanded), "\n")
	for _, want := range []string{"ctx_line_01", "needle_in_expanded_top", "ctx_line_15", "changed_twenty_new"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected %q in expanded unified view:\n%s", want, plain)
		}
	}
	if _, _, total := expanded.SearchStatus(); total != 1 {
		t.Fatalf("expected search to find newly expanded match, got total=%d", total)
	}
	afterSel, err := expanded.Selection()
	if err != nil || afterSel.Code != "changed_ten_new" {
		t.Fatalf("selection after expand = %+v (err=%v), want changed_ten_new", afterSel, err)
	}

	// Expand remaining trailing lines with X and verify split mode renders expanded context on both sides.
	fullView, ok := expanded.Key("X")
	if !ok {
		t.Fatal("expected X to expand all remaining lines")
	}
	splitView, _ := fullView.Key("S")
	splitPlain := strings.Join(rows(splitView), "\n")
	for _, want := range []string{"ctx_line_01", "ctx_line_30", "│"} {
		if !strings.Contains(splitPlain, want) {
			t.Fatalf("expected %q in expanded split view:\n%s", want, splitPlain)
		}
	}
}

func TestContextExpansionDisabledForBinaryTruncatedDeletedAndSnippets(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file File
	}{
		{name: "binary", file: File{Path: "a.bin", Binary: true, Hunks: []Hunk{{Header: "@@ -1 +1 @@"}}}},
		{name: "truncated", file: File{Path: "big.go", Truncated: true, Hunks: []Hunk{{Header: "@@ -1 +1 @@"}}}},
		{name: "deleted", file: File{Path: "old.go", Status: checkpoint.FileDeleted, Hunks: []Hunk{{Header: "@@ -1 +0,0 @@"}}}},
		{name: "snippet", file: File{Path: "edit.go", Snippet: true, Hunks: []Hunk{{Header: "@@ -1 +1 @@"}}}},
		{name: "empty_hunks", file: File{Path: "empty.go"}},
	}
	for _, tc := range cases {
		v := New(ui.Dark()).Resize(80, 12).WithFiles([]File{tc.file})
		if target := v.ExpandTarget(); target.CanExpand {
			t.Errorf("%s: expected CanExpand=false, got %+v", tc.name, target)
		}
	}
}

func TestWithFilesPreservesExpansionsCursorAndScrollOnUnchangedFiles(t *testing.T) {
	t.Parallel()
	fullLines := make([]string, 30)
	for i := range fullLines {
		fullLines[i] = fmt.Sprintf("second_ctx_%02d", i+1)
	}
	fullLines[9] = "changed_ten_new"

	baseDiff := checkpoint.DiffResult{
		ToCommit: "commit_1",
		Patch: patch("first.go", "@@ -1,3 +1,3 @@\n a1\n-a2\n+A2\n a3\n") +
			patch("second.go", "@@ -9,3 +9,3 @@\n second_ctx_09\n-changed_ten_old\n+changed_ten_new\n second_ctx_11\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "first.go", RepoDir: "/repo", RepoPath: "first.go", ContentRef: "commit_1", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			{Path: "second.go", RepoDir: "/repo", RepoPath: "second.go", ContentRef: "commit_1", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
		},
	}

	v := view(t, baseDiff, 100, 14)
	v = v.SelectFile(1)
	v = v.WithFileLines(1, fullLines)
	v, _ = v.Key("j")
	v, _ = v.Key("j")
	v, ok := v.Key("x")
	if !ok {
		t.Fatal("expected x to expand second.go")
	}
	beforePath, beforeLine, beforeOK := v.Target()
	if !beforeOK || beforePath != "second.go" {
		t.Fatalf("Target before refresh = (%q, %d, %v), want second.go", beforePath, beforeLine, beforeOK)
	}
	beforeOffset := v.offset

	refreshedDiff := checkpoint.DiffResult{
		ToCommit: "commit_1",
		Patch: patch("aaa.go", "@@ -1,2 +1,2 @@\n-old\n+new\n tail\n") +
			baseDiff.Patch,
		Files: []checkpoint.FileDiffStat{
			{Path: "aaa.go", RepoDir: "/repo", RepoPath: "aaa.go", ContentRef: "commit_1", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
			baseDiff.Files[0],
			baseDiff.Files[1],
		},
	}
	refreshedFiles, err := Files(refreshedDiff)
	if err != nil {
		t.Fatalf("Files(refreshedDiff): %v", err)
	}
	v = v.WithFiles(refreshedFiles)

	if reloads := v.FilesNeedingReload(); len(reloads) != 0 {
		t.Fatalf("expected no reloads for unchanged expanded file, got %+v", reloads)
	}
	target := v.ExpandTarget()
	if !target.HasLines || target.FilePath != "second.go" || target.RepoDir != "/repo" || target.RepoPath != "second.go" || target.ContentRef != "commit_1" {
		t.Fatalf("ExpandTarget after refresh = %+v, want preserved lines and metadata for second.go", target)
	}
	afterPath, afterLine, afterOK := v.Target()
	if !afterOK || afterPath != beforePath || afterLine != beforeLine {
		t.Fatalf("Target after refresh = (%q, %d, %v), want (%q, %d, true)", afterPath, afterLine, afterOK, beforePath, beforeLine)
	}
	if v.offset < beforeOffset {
		t.Fatalf("expected scroll offset to track shifted row (>= %d), got %d", beforeOffset, v.offset)
	}
	plain := strings.Join(rows(v), "\n")
	if !strings.Contains(plain, "second_ctx_01") {
		t.Fatalf("expected expanded context to remain visible after WithFiles:\n%s", plain)
	}
}

func TestWithFilesInvalidatesStaleLinesAndReappliesOnReload(t *testing.T) {
	t.Parallel()
	v1Lines := make([]string, 35)
	v2Lines := make([]string, 35)
	for i := range v1Lines {
		v1Lines[i] = fmt.Sprintf("v1_line_%02d", i+1)
		v2Lines[i] = fmt.Sprintf("v2_line_%02d", i+1)
	}
	v1Lines[9] = "changed_ten_new"
	v2Lines[9] = "changed_ten_new"
	v2Lines[29] = "added_thirty_new"

	diffV1 := checkpoint.DiffResult{
		ToRef: "WORKING",
		Patch: patch("api/sample.go", "@@ -9,3 +9,3 @@\n v1_line_09\n-changed_ten_old\n+changed_ten_new\n v1_line_11\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "api/sample.go", RepoDir: "/repos/api", RepoPath: "sample.go", ContentRef: "WORKING", Status: checkpoint.FileModified, Insertions: 1, Deletions: 1},
		},
	}
	v := view(t, diffV1, 100, 40)
	v = v.WithFileLines(0, v1Lines)
	v, ok := v.Key("x")
	if !ok {
		t.Fatal("expected x to expand api/sample.go")
	}

	diffV2 := checkpoint.DiffResult{
		ToRef: "WORKING",
		Patch: patch("api/sample.go",
			"@@ -9,3 +9,3 @@\n v2_line_09\n-changed_ten_old\n+changed_ten_new\n v2_line_11\n"+
				"@@ -29,3 +29,3 @@\n v2_line_29\n-added_thirty_old\n+added_thirty_new\n v2_line_31\n"),
		Files: []checkpoint.FileDiffStat{
			{Path: "api/sample.go", RepoDir: "/repos/api", RepoPath: "sample.go", ContentRef: "WORKING", Status: checkpoint.FileModified, Insertions: 2, Deletions: 2},
		},
	}
	filesV2, err := Files(diffV2)
	if err != nil {
		t.Fatalf("Files(diffV2): %v", err)
	}
	v = v.WithFiles(filesV2)
	if v.ExpandTarget().HasLines {
		t.Fatal("expected stale FullLines to be invalidated when patch changes")
	}
	reloads := v.FilesNeedingReload()
	if len(reloads) != 1 || reloads[0].FilePath != "api/sample.go" || reloads[0].RepoDir != "/repos/api" || reloads[0].RepoPath != "sample.go" || reloads[0].ContentRef != "WORKING" {
		t.Fatalf("FilesNeedingReload = %+v, want api/sample.go", reloads)
	}

	v = v.WithReloadedFileLines(0, v2Lines)
	if len(v.FilesNeedingReload()) != 0 {
		t.Fatal("expected FilesNeedingReload to clear after WithReloadedFileLines")
	}
	plain := strings.Join(rows(v), "\n")
	for _, want := range []string{"v2_line_01", "v2_line_20", "added_thirty_new"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected %q after reloading expanded file:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "v1_line_01") {
		t.Fatalf("stale v1 lines leaked after reload:\n%s", plain)
	}
}

func TestSearchRevealSetsCursorAndClearSearchPreservesIt(t *testing.T) {
	t.Parallel()
	diff := checkpoint.DiffResult{
		Patch: patch("alpha.go", "@@ -1,4 +1,4 @@\n line1\n line2\n-oldNeedle\n+newNeedle\n line5\n") +
			patch("needle_file.go", "@@ -10,3 +10,3 @@\n intro\n-before\n+afterNeedle\n outro\n"),
	}

	v := view(t, diff, 90, 12)
	v = v.Search("needle")
	if path, line, ok := v.Target(); !ok || path != "alpha.go" || line != 3 {
		t.Fatalf("Target() after first match = (%q, %d, %v), want (alpha.go, 3, true)", path, line, ok)
	}
	selected, _ := v.Key("v")
	sel, err := selected.Selection()
	if err != nil || sel.File != "alpha.go" || sel.Side != "old" || sel.Code != "oldNeedle" {
		t.Fatalf("v on first match = %+v (err=%v), want alpha.go old oldNeedle", sel, err)
	}

	v = v.NextMatch()
	if path, line, ok := v.Target(); !ok || path != "alpha.go" || line != 3 {
		t.Fatalf("Target() after second match = (%q, %d, %v), want (alpha.go, 3, true)", path, line, ok)
	}
	selected2, _ := v.Key("v")
	sel2, err := selected2.Selection()
	if err != nil || sel2.File != "alpha.go" || sel2.Side != "new" || sel2.Code != "newNeedle" {
		t.Fatalf("v on second match = %+v (err=%v), want alpha.go new newNeedle", sel2, err)
	}

	v = v.NextMatch()
	if path, _, ok := v.Target(); !ok || path != "needle_file.go" {
		t.Fatalf("Target() after file-header match = (%q, _, %v), want needle_file.go", path, ok)
	}

	v = v.NextMatch()
	if path, line, ok := v.Target(); !ok || path != "needle_file.go" || line != 11 {
		t.Fatalf("Target() after fourth match = (%q, %d, %v), want (needle_file.go, 11, true)", path, line, ok)
	}

	cleared := v.ClearSearch()
	if cleared.HasSearch() {
		t.Fatal("ClearSearch must clear HasSearch")
	}
	if path, line, ok := cleared.Target(); !ok || path != "needle_file.go" || line != 11 {
		t.Fatalf("Target() after ClearSearch = (%q, %d, %v), want (needle_file.go, 11, true)", path, line, ok)
	}
	selAfterClear, err := func() (Selection, error) {
		sv, _ := cleared.Key("v")
		return sv.Selection()
	}()
	if err != nil || selAfterClear.File != "needle_file.go" || selAfterClear.Code != "afterNeedle" {
		t.Fatalf("v after ClearSearch = %+v (err=%v), want needle_file.go afterNeedle", selAfterClear, err)
	}
}

func TestSplitAutoCollapseRestoreAndWidthGuard(t *testing.T) {
	t.Parallel()
	diff := checkpoint.DiffResult{
		Patch: patch("m.go", "@@ -1,3 +1,3 @@\n keep\n-old\n+new\n tail\n"),
	}

	narrow := view(t, diff, 79, 10)
	if narrow.CanSplit() || narrow.EffectiveSplit() {
		t.Fatalf("79-col view must not allow split: CanSplit=%v EffectiveSplit=%v", narrow.CanSplit(), narrow.EffectiveSplit())
	}
	rejected, res := narrow.ToggleSplit()
	if res != SplitTooNarrow || rejected.Split() || rejected.EffectiveSplit() {
		t.Fatalf("ToggleSplit at 79 cols = (%v, split=%v, eff=%v), want (SplitTooNarrow, false, false)", res, rejected.Split(), rejected.EffectiveSplit())
	}

	mid := view(t, diff, 105, 10)
	if !mid.CanSplit() || mid.ListColumns() == 0 {
		t.Fatalf("105-col view must support split and start with file list open: CanSplit=%v ListColumns=%d", mid.CanSplit(), mid.ListColumns())
	}
	collapsed, res := mid.ToggleSplit()
	if res != SplitAutoHidList || !collapsed.EffectiveSplit() || collapsed.ListColumns() != 0 {
		t.Fatalf("ToggleSplit at 105 cols = (%v, eff=%v, listCols=%d), want (SplitAutoHidList, true, 0)", res, collapsed.EffectiveSplit(), collapsed.ListColumns())
	}
	if !strings.Contains(strings.Join(rows(collapsed), "\n"), "│") {
		t.Fatalf("expected split divider after auto-collapsing file list")
	}

	restored, res := collapsed.ToggleSplit()
	if res != SplitToggled || restored.EffectiveSplit() || restored.ListColumns() == 0 {
		t.Fatalf("second ToggleSplit at 105 cols = (%v, eff=%v, listCols=%d), want (SplitToggled, false, >0)", res, restored.EffectiveSplit(), restored.ListColumns())
	}

	manualB, _ := collapsed.Key("b")
	if manualB.ListColumns() == 0 || manualB.EffectiveSplit() {
		t.Fatalf("manual b at 105 cols must show file list and drop EffectiveSplit: listCols=%d eff=%v", manualB.ListColumns(), manualB.EffectiveSplit())
	}
	reSplit, res := manualB.ToggleSplit()
	if res != SplitAutoHidList || !reSplit.EffectiveSplit() || reSplit.ListColumns() != 0 {
		t.Fatalf("ToggleSplit after manual b must re-enable split by auto-hiding list: res=%v eff=%v listCols=%d", res, reSplit.EffectiveSplit(), reSplit.ListColumns())
	}

	manualHide, _ := mid.Key("b")
	splitAlreadyHidden, res := manualHide.ToggleSplit()
	if res != SplitToggled || !splitAlreadyHidden.EffectiveSplit() || splitAlreadyHidden.ListColumns() != 0 {
		t.Fatalf("ToggleSplit with manually hidden list = (%v, eff=%v, listCols=%d)", res, splitAlreadyHidden.EffectiveSplit(), splitAlreadyHidden.ListColumns())
	}
	backUnified, _ := splitAlreadyHidden.ToggleSplit()
	if backUnified.ListColumns() != 0 {
		t.Fatalf("returning to unified must not restore a file list that was hidden manually")
	}
}

func TestSearchHighlightsFileHeadersAndActiveMatchesAtRenderTime(t *testing.T) {
	t.Parallel()
	palette := ui.Dark()
	activeBg := bgRGB(palette.Warning)
	inactiveBg := bgRGB(palette.Selected)

	diff := checkpoint.DiffResult{
		Patch: patch("alpha_needle.go", "@@ -1,3 +1,3 @@\n keep\n-removedNeedle\n+addedNeedle\n tail\n") +
			patch("beta_needle.go", "@@ -1,2 +1,2 @@\n intro\n-old\n+betaNeedle\n"),
	}

	v := view(t, diff, 90, 20)
	v = v.Search("needle")
	first := v
	rendered := strings.Split(v.Render(), "\n")
	if !strings.Contains(rendered[0], activeBg) {
		t.Fatalf("expected active highlight on alpha_needle.go header, got %q", rendered[0])
	}
	if !strings.Contains(rendered[7], inactiveBg) || strings.Contains(rendered[7], activeBg) {
		t.Fatalf("expected inactive highlight on beta_needle.go header, got %q", rendered[7])
	}

	v = v.NextMatch()
	if first.Render() != strings.Join(rendered, "\n") {
		t.Fatal("stepping a copy changed the original search highlight")
	}
	rendered = strings.Split(v.Render(), "\n")
	if !strings.Contains(rendered[0], inactiveBg) || strings.Contains(rendered[0], activeBg) {
		t.Fatalf("expected alpha_needle.go header to become inactive after stepping to body match, got %q", rendered[0])
	}
	if !strings.Contains(rendered[3], activeBg) {
		t.Fatalf("expected active highlight on removedNeedle body row, got %q", rendered[3])
	}

	v = v.NextMatch()
	v = v.NextMatch()
	rendered = strings.Split(v.Render(), "\n")
	if !strings.Contains(rendered[7], activeBg) {
		t.Fatalf("expected active highlight on beta_needle.go header, got %q", rendered[7])
	}
	if !strings.Contains(rendered[0], inactiveBg) || strings.Contains(rendered[0], activeBg) {
		t.Fatalf("expected alpha_needle.go header to remain inactive, got %q", rendered[0])
	}

	cleared := v.ClearSearch()
	clearedRows := strings.Split(cleared.Render(), "\n")
	for _, idx := range []int{0, 3, 4, 7} {
		if strings.Contains(clearedRows[idx], activeBg) || strings.Contains(clearedRows[idx], inactiveBg) {
			t.Fatalf("expected ClearSearch to remove highlights on row %d, got %q", idx, clearedRows[idx])
		}
	}

	split, _ := view(t, diff, 90, 20).Key("S")
	split = split.Search("needle").NextMatch()
	splitPaired := strings.Split(split.Render(), "\n")[3]
	leftHalf, rightHalf, ok := strings.Cut(splitPaired, "│")
	if !ok {
		t.Fatalf("expected split divider in row %q", splitPaired)
	}
	if !strings.Contains(leftHalf, activeBg) || strings.Contains(rightHalf, activeBg) || !strings.Contains(rightHalf, inactiveBg) {
		t.Fatalf("expected active highlight on left removed cell and inactive on right added cell:\nleft=%q\nright=%q", leftHalf, rightHalf)
	}

	split = split.NextMatch()
	splitPaired = strings.Split(split.Render(), "\n")[3]
	leftHalf, rightHalf, ok = strings.Cut(splitPaired, "│")
	if !ok {
		t.Fatalf("expected split divider in row %q", splitPaired)
	}
	if strings.Contains(leftHalf, activeBg) || !strings.Contains(leftHalf, inactiveBg) || !strings.Contains(rightHalf, activeBg) {
		t.Fatalf("expected active highlight on right added cell and inactive on left removed cell:\nleft=%q\nright=%q", leftHalf, rightHalf)
	}
}

func benchmarkDiffView(b *testing.B) View {
	b.Helper()
	var patchBuilder strings.Builder
	for fileIdx := range 20 {
		var hunks strings.Builder
		hunks.WriteString("@@ -1,36 +1,36 @@\n")
		for lineIdx := range 40 {
			switch {
			case lineIdx%10 == 3:
				fmt.Fprintf(&hunks, "-func oldHandler%d_%d(ctx context.Context, target string) error { return fmt.Errorf(\"needle_%d\") }\n", fileIdx, lineIdx, lineIdx)
			case lineIdx%10 == 4:
				fmt.Fprintf(&hunks, "+func newHandler%d_%d(ctx context.Context, target string) error { return fmt.Errorf(\"needle_%d\") }\n", fileIdx, lineIdx, lineIdx)
			default:
				fmt.Fprintf(&hunks, " var value%d_%d = fmt.Sprintf(\"item-%%d\", %d)\n", fileIdx, lineIdx, lineIdx)
			}
		}
		patchBuilder.WriteString(patch(fmt.Sprintf("internal/pkg%02d/handler_%02d.go", fileIdx, fileIdx), hunks.String()))
	}
	files, err := Files(checkpoint.DiffResult{Patch: patchBuilder.String()})
	if err != nil {
		b.Fatal(err)
	}
	return New(ui.Dark()).Resize(140, 40).WithFiles(files)
}

func BenchmarkDiffViewSearch(b *testing.B) {
	base := benchmarkDiffView(b)

	b.Run("Search", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v := base.Search("needle")
			_ = v.Render()
		}
	})

	b.Run("NextMatch", func(b *testing.B) {
		v := base.Search("needle")
		b.ReportAllocs()
		for b.Loop() {
			v = v.NextMatch()
			_ = v.Render()
		}
	})

	b.Run("ClearSearch", func(b *testing.B) {
		searched := base.Search("needle")
		b.ReportAllocs()
		for b.Loop() {
			v := searched.ClearSearch()
			_ = v.Render()
		}
	})
}
