package dialog

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func TestConfirmDialogNoSearchKeyboardAndMouse(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	confirm := NewConfirm(ui.Dark(), "Delete item?", "This removes the item permanently.", Medium, []ConfirmOption[string]{
		{Label: "Cancel", Intent: "cancel"},
		{Label: "Delete", Hint: "cannot undo", Destructive: true, Intent: "delete"},
	})

	panel := confirm.Panel(screen)
	plain := ansi.Strip(panel.Content)
	if strings.Contains(plain, "Search") {
		t.Fatalf("confirm dialog must not render a Search input:\n%s", plain)
	}
	if !strings.Contains(plain, "Delete item?") || !strings.Contains(plain, "Cancel") || !strings.Contains(plain, "Delete") {
		t.Fatalf("missing confirm dialog content:\n%s", plain)
	}

	next, _, res := confirm.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	if res.Close || res.Chosen {
		t.Fatalf("navigation must not close or choose: %+v", res)
	}
	_, _, res = next.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || !res.Chosen || res.Intent != "delete" {
		t.Fatalf("expected delete intent on enter, got %+v", res)
	}

	_, _, res = confirm.Update(tea.KeyPressMsg{Code: tea.KeyEscape}, screen)
	if !res.Close || res.Chosen {
		t.Fatalf("expected esc to dismiss without choosing, got %+v", res)
	}

	_, _, res = confirm.Update(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft}, screen)
	if !res.Close || res.Chosen {
		t.Fatalf("expected outside click to dismiss without choosing, got %+v", res)
	}

	optionY := panel.Area.Min.Y + slices.IndexFunc(strings.Split(plain, "\n"), func(line string) bool { return strings.Contains(line, "cannot undo") })
	_, _, res = confirm.Update(tea.MouseClickMsg{X: panel.Area.Min.X + inset, Y: optionY, Button: tea.MouseLeft}, screen)
	if !res.Close || !res.Chosen || res.Intent != "delete" {
		t.Fatalf("expected clicking second option to choose delete, got %+v", res)
	}
}

func TestLongConfirmationCanBeReadWithoutMovingTheChoice(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 38, Height: 12}
	body := "Remove worktree\n" + strings.Repeat("File to remove\n", 7) + "Cannot undo"
	var panel Dialog[string] = NewConfirm(ui.Dark(), "Delete?", body, Medium, []ConfirmOption[string]{
		{Label: "Cancel", Intent: "cancel"},
		{Label: "Delete", Intent: "delete", Destructive: true},
	})
	start := ansi.Strip(panel.Panel(screen).Content)
	if !strings.Contains(start, "Remove worktree") || !strings.Contains(start, "pgdn") {
		t.Fatalf("expected the beginning of the warning and scrolling hint:\n%s", start)
	}
	for range 3 {
		panel, _, _ = panel.Update(tea.KeyPressMsg{Code: tea.KeyPgDown}, screen)
	}
	view := panel.Panel(screen)
	end := ansi.Strip(view.Content)
	if !strings.Contains(end, "Cannot undo") || !strings.Contains(end, "Delete") || strings.Count(end, "\n")+1 > view.Area.Dy() {
		t.Fatalf("expected final warning and choices to remain visible:\n%s", end)
	}
	_, _, result := panel.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !result.Chosen || result.Intent != "cancel" {
		t.Fatalf("scrolling changed the default action: %+v", result)
	}
}

func TestSuggestedActionsOnlyAppearOnceWhenBrowsing(t *testing.T) {
	t.Parallel()
	list, _ := NewSelect(ui.Dark(), "Commands", Medium, []Item[string]{
		{Title: "Switch thread", Suggested: true, Category: "Thread", Intent: "switch"},
		{Title: "Rename thread", Category: "Thread", Intent: "rename"},
	})
	screen := Size{Width: 80, Height: 32}
	next, _, _ := list.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	_, _, result := next.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if result.Intent != "rename" {
		t.Fatalf("moving past the suggested command selected %q", result.Intent)
	}
}

func TestConfirmDialogDefaultsToFirstNonDestructiveOption(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}

	confirm := NewConfirm(ui.Dark(), "Terminate process?", "Choose an action.", Medium, []ConfirmOption[string]{
		{Label: "Terminate", Destructive: true, Intent: "terminate"},
		{Label: "Cancel", Intent: "cancel"},
	})
	if confirm.cursor != 1 {
		t.Fatalf("initial cursor = %d, want 1", confirm.cursor)
	}
	_, _, res := confirm.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || !res.Chosen || res.Intent != "cancel" {
		t.Fatalf("expected immediate enter to choose safe option, got %+v", res)
	}

	allDestructive := NewConfirm(ui.Dark(), "Force action?", "All options are destructive.", Medium, []ConfirmOption[string]{
		{Label: "Stop", Destructive: true, Intent: "stop"},
		{Label: "Kill", Destructive: true, Intent: "kill"},
	})
	if allDestructive.cursor != 0 {
		t.Fatalf("all-destructive initial cursor = %d, want 0", allDestructive.cursor)
	}
	_, _, res = allDestructive.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || !res.Chosen || res.Intent != "stop" {
		t.Fatalf("expected fallback enter to choose index 0, got %+v", res)
	}
}

func TestFormChoicesCycleWithoutFreeTyping(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	form, _ := NewForm(ui.Dark(), "Update", "save", []Field{
		{Label: "State", Choices: []string{"Todo", "In Progress", "Done"}, Required: true},
		{Label: "Draft", Value: "no", Choices: []string{"no", "yes"}, Required: true},
		{Label: "Ready", Choices: []string{"ready", "draft"}},
	}, func(values []string) []string { return values })

	plain := ansi.Strip(form.Panel(screen).Content)
	if !strings.Contains(plain, "Todo") || !strings.Contains(plain, "In Progress") || !strings.Contains(plain, "unchanged") {
		t.Fatalf("expected choice options to be rendered:\n%s", plain)
	}

	var cur Dialog[[]string] = form
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyRight}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'x', Text: "x"}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyTab}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeySpace}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyTab}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyRight}, screen)

	_, _, res := cur.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || !res.Chosen {
		t.Fatalf("expected form submit to succeed, got %+v", res)
	}
	want := []string{"In Progress", "yes", "ready"}
	if !slices.Equal(res.Intent, want) {
		t.Fatalf("submitted choices = %v, want %v", res.Intent, want)
	}
}

func TestEditorMouseOutsideDismissAndInlineValidation(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	editor, _ := NewEditor(ui.Dark(), "JSON value", "save", "", func(v string) string { return v })
	editor = editor.WithValidator(func(v string) string {
		if !strings.HasPrefix(v, "{") {
			return "Enter valid JSON"
		}
		return ""
	})

	next, _, res := editor.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}, screen)
	if res.Close || res.Chosen {
		t.Fatalf("empty required submit must not close: %+v", res)
	}
	if plain := ansi.Strip(next.Panel(screen).Content); !strings.Contains(plain, "Value is required") {
		t.Fatalf("expected inline required error:\n%s", plain)
	}

	next, _, _ = next.Update(tea.KeyPressMsg{Code: 'b', Text: "bad"}, screen)
	next, _, res = next.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}, screen)
	if res.Close || res.Chosen {
		t.Fatalf("invalid submit must not close: %+v", res)
	}
	if plain := ansi.Strip(next.Panel(screen).Content); !strings.Contains(plain, "Enter valid JSON") {
		t.Fatalf("expected inline validation error:\n%s", plain)
	}

	_, _, res = next.Update(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft}, screen)
	if !res.Close || res.Chosen {
		t.Fatalf("expected outside mouse click to close editor, got %+v", res)
	}
	if res.Effect() != TransitionCloseAll {
		t.Fatalf("expected outside mouse click to dismiss full stack, got %v", res.Effect())
	}
}

func TestBreadcrumbHeaderHintsAndNarrowTruncation(t *testing.T) {
	t.Parallel()
	palette := ui.Dark()

	root := ansi.Strip(Header(palette, []string{"Pull requests"}, 60))
	if !strings.Contains(root, "Pull requests") || !strings.Contains(root, "esc") || strings.Contains(root, "esc back") {
		t.Fatalf("root header should show title and esc only: %q", root)
	}

	nested := ansi.Strip(Header(palette, []string{"Pull requests", "#17 Fix dialog layout", "Checks"}, 88))
	if !strings.Contains(nested, "Pull requests › #17 Fix dialog layout › Checks") || !strings.Contains(nested, "esc back") {
		t.Fatalf("nested header should show full breadcrumb trail and esc back: %q", nested)
	}

	narrow := ansi.Strip(Header(palette, []string{"Pull requests", "Search results", "#17 Fix dialog layout", "Checks"}, 44))
	if !strings.Contains(narrow, "Checks") || !strings.Contains(narrow, "esc back") {
		t.Fatalf("narrow breadcrumb header must keep current title and esc back readable: %q", narrow)
	}
	if got := ansi.StringWidth(narrow); got > 44 {
		t.Fatalf("narrow header width = %d, exceeds 44: %q", got, narrow)
	}
}

func TestSelectEmptyStateVsNoResultsAndTransitions(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}

	defaultEmpty, _ := NewSelect[string](ui.Dark(), "Empty", Medium, nil)
	plain := ansi.Strip(defaultEmpty.Panel(screen).Content)
	if strings.Contains(plain, "No results found") || !strings.Contains(plain, "Nothing to show") {
		t.Fatalf("unfiltered empty select should show default empty state:\n%s", plain)
	}

	customEmpty, _ := NewSelectWithConfig(SelectConfig[string]{
		Palette: ui.Dark(),
		Title:   "Checks",
		Width:   Medium,
		Empty:   "No checks reported",
	})
	plain = ansi.Strip(customEmpty.Panel(screen).Content)
	if !strings.Contains(plain, "No checks reported") || strings.Contains(plain, "No results found") {
		t.Fatalf("unfiltered empty select should show custom empty copy:\n%s", plain)
	}

	filtered, _, _ := customEmpty.Update(tea.KeyPressMsg{Code: 'z', Text: "z"}, screen)
	plain = ansi.Strip(filtered.Panel(screen).Content)
	if !strings.Contains(plain, "No results found") || strings.Contains(plain, "No checks reported") {
		t.Fatalf("filtered select with zero matches should show No results found:\n%s", plain)
	}

	sel, _ := NewSelect(ui.Dark(), "Menu", Medium, []Item[string]{
		{Key: "drill", Title: "Drill down", KeepOpen: true, Intent: "drill"},
		{Key: "pop", Title: "Pop one", Transition: TransitionPop, Intent: "pop"},
		{Key: "close", Title: "Close all", Transition: TransitionCloseAll, Intent: "close"},
	})
	var cur Dialog[string] = sel
	_, _, res := cur.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if res.Close || res.Effect() != TransitionKeep || !res.Chosen || res.Intent != "drill" {
		t.Fatalf("expected KeepOpen item to keep dialog open, got %+v", res)
	}
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	_, _, res = cur.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || res.Effect() != TransitionPop || res.Intent != "pop" {
		t.Fatalf("expected TransitionPop item to pop one level, got %+v", res)
	}
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	_, _, res = cur.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || res.Effect() != TransitionCloseAll || res.Intent != "close" {
		t.Fatalf("expected TransitionCloseAll item to close stack, got %+v", res)
	}

	_, _, res = cur.Update(tea.KeyPressMsg{Code: tea.KeyEscape}, screen)
	if res.Effect() != TransitionPop {
		t.Fatalf("expected esc to pop one level, got %v", res.Effect())
	}
	_, _, res = cur.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}, screen)
	if res.Effect() != TransitionCloseAll {
		t.Fatalf("expected ctrl+c to dismiss full stack, got %v", res.Effect())
	}
}

func TestEditorPaletteStylingAndThemedFooter(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	dark, light := ui.Dark(), ui.Light()

	ed, _ := NewEditor(dark, "Comment", "save", "hello", func(v string) string { return v })
	if ed.input.Styles().Cursor.Color != dark.Text {
		t.Fatalf("cursor color = %v, want dark text %v", ed.input.Styles().Cursor.Color, dark.Text)
	}
	if ed.input.Styles().Focused.Text.GetForeground() != dark.Text {
		t.Fatalf("focused text color = %v, want dark text %v", ed.input.Styles().Focused.Text.GetForeground(), dark.Text)
	}
	if ed.input.Styles().Focused.Placeholder.GetForeground() != dark.Muted {
		t.Fatalf("placeholder color = %v, want dark muted %v", ed.input.Styles().Focused.Placeholder.GetForeground(), dark.Muted)
	}
	if ed.input.Styles().Focused.Prompt.GetForeground() != dark.Text {
		t.Fatalf("prompt color = %v, want dark text %v", ed.input.Styles().Focused.Prompt.GetForeground(), dark.Text)
	}

	darkPanel := ed.Panel(screen).Content
	if !strings.Contains(ansi.Strip(darkPanel), "save ctrl+s") || !strings.Contains(ansi.Strip(darkPanel), "cancel esc") {
		t.Fatalf("expected editor footer labels and key hints:\n%s", ansi.Strip(darkPanel))
	}

	updated := ed.SetPalette(light).(Editor[string])
	if updated.input.Styles().Cursor.Color != light.Text {
		t.Fatalf("cursor color after SetPalette = %v, want light text %v", updated.input.Styles().Cursor.Color, light.Text)
	}
	if updated.input.Styles().Focused.Text.GetForeground() != light.Text {
		t.Fatalf("focused text color after SetPalette = %v, want light text %v", updated.input.Styles().Focused.Text.GetForeground(), light.Text)
	}
	if updated.input.Styles().Focused.Placeholder.GetForeground() != light.Muted {
		t.Fatalf("placeholder color after SetPalette = %v, want light muted %v", updated.input.Styles().Focused.Placeholder.GetForeground(), light.Muted)
	}
	lightPanel := updated.Panel(screen).Content
	if darkPanel == lightPanel {
		t.Fatal("expected editor rendering to change when switching from dark to light palette")
	}
}

func TestSelectRoutesReservedReadlineKeysToInputBeforeActions(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	items := []Item[string]{
		{Key: "one", Title: "Alpha Beta"},
		{Key: "two", Title: "Gamma Delta"},
	}
	actions := []Action[string]{
		{Key: "ctrl+d", Label: "delete", Intent: func(string) string { return "action:ctrl+d" }},
		{Key: "ctrl+f", Label: "find", Intent: func(string) string { return "action:ctrl+f" }},
		{Key: "alt+b", Label: "back", Intent: func(string) string { return "action:alt+b" }},
		{Key: "alt+x", Label: "cancel", Intent: func(string) string { return "action:alt+x" }},
	}
	sel, _ := NewSelect(ui.Dark(), "Test Picker", Medium, items, actions...)
	var cur Dialog[string] = sel

	for _, r := range "alpha beta" {
		var res Result[string]
		cur, _, res = cur.Update(tea.KeyPressMsg{Code: r, Text: string(r)}, screen)
		if res.Chosen || res.Close {
			t.Fatalf("typing %q should not fire an action or close: %+v", string(r), res)
		}
	}

	var res Result[string]
	cur, _, res = cur.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModAlt}, screen)
	if res.Chosen {
		t.Fatalf("alt+b must edit query instead of firing action, got %+v", res)
	}
	cur, _, res = cur.Update(tea.KeyPressMsg{Code: 'f', Mod: tea.ModCtrl}, screen)
	if res.Chosen {
		t.Fatalf("ctrl+f must edit query instead of firing action, got %+v", res)
	}
	cur, _, res = cur.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}, screen)
	if res.Chosen {
		t.Fatalf("ctrl+d must edit query instead of firing action, got %+v", res)
	}
	if got := cur.(Select[string]).Query(); got != "alpha bta" {
		t.Fatalf("expected alt+b, ctrl+f, ctrl+d to delete 'e' in \"alpha beta\", got %q", got)
	}

	cur, _, res = cur.Update(tea.KeyPressMsg{Code: 'x', Mod: tea.ModAlt}, screen)
	if !res.Chosen || res.Intent != "action:alt+x" {
		t.Fatalf("non-readline action alt+x should still fire, got %+v", res)
	}
}

func TestTextDialogCachesBodyByWidthAndInvalidates(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 24}

	var calls atomic.Int64
	makeBody := func(prefix string, counter *atomic.Int64) func(int) []string {
		return func(width int) []string {
			counter.Add(1)
			lines := make([]string, 60)
			for i := range lines {
				lines[i] = fmt.Sprintf("%s-%02d-w%d", prefix, i, width)
			}
			return lines
		}
	}

	dlg := NewText[string](ui.Dark(), "Output", Large, makeBody("line", &calls), Action[string]{
		Key:    "c",
		Label:  "copy",
		Intent: func(string) string { return "copy" },
	})

	for _, tc := range []struct {
		msg        tea.KeyPressMsg
		transition Transition
	}{
		{tea.KeyPressMsg{Code: tea.KeyEscape}, TransitionPop},
		{tea.KeyPressMsg{Code: tea.KeyEnter}, TransitionPop},
		{tea.KeyPressMsg{Code: 'q', Text: "q"}, TransitionPop},
		{tea.KeyPressMsg{Code: '?', Text: "?"}, TransitionPop},
		{tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}, TransitionCloseAll},
	} {
		_, _, res := dlg.Update(tc.msg, screen)
		if !res.Close || res.Effect() != tc.transition {
			t.Fatalf("close key %q: got %+v, want close with %v", tc.msg.String(), res, tc.transition)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("close keys invoked body %d times, want 0", got)
	}

	var cur Dialog[string] = dlg
	firstPanel := cur.Panel(screen)
	if got := calls.Load(); got != 1 {
		t.Fatalf("initial Panel invoked body %d times, want 1", got)
	}
	for range 4 {
		if p := cur.Panel(screen); p.Content != firstPanel.Content || p.Area != firstPanel.Area {
			t.Fatal("repeated Panel at same size changed output")
		}
	}

	scrollMsgs := []tea.Msg{
		tea.KeyPressMsg{Code: tea.KeyDown},
		tea.KeyPressMsg{Code: 'j', Text: "j"},
		tea.KeyPressMsg{Code: tea.KeyPgDown},
		tea.KeyPressMsg{Code: tea.KeySpace},
		tea.KeyPressMsg{Code: tea.KeyUp},
		tea.KeyPressMsg{Code: 'k', Text: "k"},
		tea.KeyPressMsg{Code: tea.KeyPgUp},
		tea.KeyPressMsg{Code: 'G', Text: "G"},
		tea.KeyPressMsg{Code: tea.KeyEnd},
		tea.KeyPressMsg{Code: 'g', Text: "g"},
		tea.KeyPressMsg{Code: tea.KeyHome},
		tea.MouseWheelMsg{Button: tea.MouseWheelDown},
		tea.MouseWheelMsg{Button: tea.MouseWheelDown},
		tea.MouseWheelMsg{Button: tea.MouseWheelUp},
	}
	for _, msg := range scrollMsgs {
		var res Result[string]
		cur, _, res = cur.Update(msg, screen)
		if res.Close || res.Chosen {
			t.Fatalf("scroll msg %T unexpectedly closed or chose: %+v", msg, res)
		}
		_ = cur.Panel(screen)
	}
	if !strings.Contains(ansi.Strip(cur.Panel(screen).Content), "line-01-") {
		t.Fatalf("expected scroll offset 1 to show line-01:\n%s", ansi.Strip(cur.Panel(screen).Content))
	}

	area := cur.Panel(screen).Area
	_, _, res := cur.Update(tea.MouseClickMsg{X: area.Min.X + inset, Y: area.Max.Y - 2, Button: tea.MouseLeft}, screen)
	if !res.Chosen || res.Intent != "copy" {
		t.Fatalf("clicking footer action: got %+v, want copy intent", res)
	}
	_, _, res = cur.Update(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft}, screen)
	if !res.Close || res.Effect() != TransitionCloseAll {
		t.Fatalf("clicking outside dialog: got %+v, want TransitionCloseAll", res)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("scrolling, mouse events, and repeated Panel invoked body %d times, want 1", got)
	}

	narrow := Size{Width: 60, Height: 24}
	narrowPanel := cur.Panel(narrow)
	if !strings.Contains(ansi.Strip(narrowPanel.Content), "-w50") {
		t.Fatalf("expected narrow render to recompute for width 50:\n%s", ansi.Strip(narrowPanel.Content))
	}
	_ = cur.Panel(narrow)
	if got := calls.Load(); got != 2 {
		t.Fatalf("width change invoked body %d times, want 2", got)
	}

	beforeBodyChange := cur.(Text[string])
	var updatedCalls atomic.Int64
	withNewBody := beforeBodyChange.WithBody(makeBody("fresh", &updatedCalls))
	if !strings.Contains(ansi.Strip(withNewBody.Panel(narrow).Content), "fresh-") {
		t.Fatalf("WithBody did not render updated content")
	}
	_ = withNewBody.Panel(narrow)
	if got := updatedCalls.Load(); got != 1 {
		t.Fatalf("WithBody invoked new body %d times, want 1", got)
	}
	_ = beforeBodyChange.Panel(narrow)
	if got := calls.Load(); got != 2 {
		t.Fatalf("WithBody mutated prior copy cache: calls = %d, want 2", got)
	}

	withNewPalette := withNewBody.SetPalette(ui.Light())
	_ = withNewPalette.Panel(narrow)
	_ = withNewPalette.Panel(narrow)
	if got := updatedCalls.Load(); got != 2 {
		t.Fatalf("SetPalette invoked body %d times total, want 2", got)
	}
	_ = withNewBody.Panel(narrow)
	if got := updatedCalls.Load(); got != 2 {
		t.Fatalf("SetPalette mutated prior copy cache: updatedCalls = %d, want 2", got)
	}

	var wg sync.WaitGroup
	shared := withNewPalette.(Text[string])
	for range 8 {
		wg.Add(1)
		go func(copyDlg Text[string]) {
			defer wg.Done()
			for range 10 {
				_ = copyDlg.Panel(screen)
			}
		}(shared)
	}
	wg.Wait()
}

func BenchmarkTextDialogScrollAndRender(b *testing.B) {
	screen := Size{Width: 120, Height: 40}
	var sb strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&sb, "line %04d: build step output with enough detail to wrap cleanly across the modal content width\n", i)
	}
	raw := sb.String()
	var cur Dialog[string] = NewText[string](ui.Dark(), "Build log", Large, func(width int) []string {
		return strings.Split(ansi.Wrap(raw, max(width, 1), ""), "\n")
	})
	_ = cur.Panel(screen)

	down := tea.KeyPressMsg{Code: tea.KeyDown}
	up := tea.KeyPressMsg{Code: tea.KeyUp}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		key := down
		if i%2 == 1 {
			key = up
		}
		cur, _, _ = cur.Update(key, screen)
		_ = cur.Panel(screen)
	}
}

func rowKeys[I any](sel Select[I], rows []row) []string {
	keys := make([]string, len(rows))
	for i, r := range rows {
		if r.item < 0 {
			if r.header == "" {
				keys[i] = "sep"
			} else {
				keys[i] = "header:" + r.header
			}
			continue
		}
		keys[i] = sel.items[r.item].Key
	}
	return keys
}

func TestSelectMatchRowsRankingAndParity(t *testing.T) {
	t.Parallel()

	items := []Item[string]{
		{Key: "browse-exact", Title: "alpha beta", BrowseOnly: true, Starred: true},
		{Key: "fuzzy-plain-1", Title: "a_l_p_h_a b_e_t_a"},
		{Key: "fuzzy-starred", Title: "a_l_p_h_a b_e_t_a", Starred: true},
		{Key: "fuzzy-plain-2", Title: "a_l_p_h_a b_e_t_a"},
		{Key: "elsewhere-plain", Title: "Deploy", Description: "alpha", Keywords: "beta", Disabled: true},
		{Key: "elsewhere-starred", Title: "Release", Category: "alpha beta", Starred: true},
		{Key: "intitle-plain", Title: "Run alpha beta now"},
		{Key: "intitle-starred", Title: "Preview beta alpha", Starred: true, Disabled: true},
		{Key: "exact-padded-plain", Title: "  Alpha   Beta  "},
		{Key: "exact-starred", Title: "ALPHA BETA", Starred: true},
		{Key: "nomatch", Title: "gamma delta", Description: "unrelated"},
	}

	sel, _ := NewSelect(ui.Dark(), "Search", Medium, items)
	rows := sel.matchRows("alpha beta")

	wantKeys := []string{
		"exact-starred",
		"exact-padded-plain",
		"intitle-starred",
		"intitle-plain",
		"elsewhere-starred",
		"elsewhere-plain",
		"fuzzy-starred",
		"fuzzy-plain-1",
		"fuzzy-plain-2",
	}
	if got := rowKeys(sel, rows); !slices.Equal(got, wantKeys) {
		t.Fatalf("matchRows keys = %v, want %v", got, wantKeys)
	}

	wantDisabled := map[string]bool{
		"intitle-starred": true,
		"elsewhere-plain": true,
	}
	for _, r := range rows {
		key := sel.items[r.item].Key
		if r.disabled != wantDisabled[key] {
			t.Fatalf("row %q disabled = %v, want %v", key, r.disabled, wantDisabled[key])
		}
	}

	fuzzyItems := []Item[string]{
		{Key: "lower", Title: "foobarbaz"},
		{Key: "camel", Title: "FooBarBaz"},
		{Key: "tie-first", Title: "f_x_b_x_b"},
		{Key: "tie-second", Title: "f_x_b_x_b"},
	}
	fuzzySel, _ := NewSelect(ui.Dark(), "Fuzzy", Medium, fuzzyItems)
	gotFuzzy := rowKeys(fuzzySel, fuzzySel.matchRows("fbb"))
	if slices.Index(gotFuzzy, "camel") > slices.Index(gotFuzzy, "lower") {
		t.Fatalf("expected CamelCase title to outrank lowercase title, got %v", gotFuzzy)
	}
	if slices.Index(gotFuzzy, "tie-first") > slices.Index(gotFuzzy, "tie-second") {
		t.Fatalf("expected equal-score fuzzy matches to keep base index order, got %v", gotFuzzy)
	}
}

func TestSelectIndexRefreshesOnWithItemsWithTabsAndQueryItems(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}

	initial := []Item[string]{
		{Key: "old-1", Title: "Alpha Old", Tabs: []string{"one"}},
		{Key: "old-2", Title: "Beta Old", Tabs: []string{"two"}},
	}
	sel, _ := NewSelectWithConfig(SelectConfig[string]{
		Palette: ui.Dark(),
		Title:   "Picker",
		Width:   Medium,
		Items:   initial,
		Tabs: []Tab{
			{Key: "one", Label: "One"},
			{Key: "two", Label: "Two"},
		},
		Query: func(q string) []Item[string] {
			return []Item[string]{{Key: "typed:" + q, Category: "Custom", Title: "Use " + q}}
		},
	})

	typed, _, _ := sel.Update(tea.KeyPressMsg{Code: 'a', Text: "alpha"}, screen)
	filtered := typed.(Select[string])
	if got := rowKeys(filtered, filtered.rows); !slices.Equal(got, []string{"old-1", "sep", "header:Custom", "typed:alpha"}) {
		t.Fatalf("initial filtered rows = %v", got)
	}

	updated := filtered.WithItems([]Item[string]{
		{Key: "new-browse", Title: "Alpha Hidden", BrowseOnly: true},
		{Key: "new-1", Title: "Alpha Fresh"},
	})
	if got := rowKeys(updated, updated.rows); !slices.Equal(got, []string{"new-1", "sep", "header:Custom", "typed:alpha"}) {
		t.Fatalf("rows after WithItems = %v", got)
	}
	if got := rowKeys(filtered, filtered.matchRows("alpha")); !slices.Equal(got, []string{"old-1"}) {
		t.Fatalf("original Select copy was mutated by WithItems: %v", got)
	}

	retabbed := updated.WithTabsAndItems(
		[]Tab{{Key: "all", Label: "All"}},
		"all",
		[]Item[string]{
			{Key: "tab-1", Title: "Gamma", Description: "alpha note", Tabs: []string{"all"}},
			{Key: "tab-2", Title: "Alpha Star", Starred: true, Tabs: []string{"all"}},
		},
	)
	if got := rowKeys(retabbed, retabbed.rows); !slices.Equal(got, []string{"tab-2", "tab-1", "sep", "header:Custom", "typed:alpha"}) {
		t.Fatalf("rows after WithTabsAndItems = %v", got)
	}
	if got := rowKeys(updated, updated.matchRows("alpha")); !slices.Equal(got, []string{"new-1"}) {
		t.Fatalf("previous Select copy was mutated by WithTabsAndItems: %v", got)
	}

	prioritized := retabbed.WithQuery("alpha")
	if got := rowKeys(prioritized, prioritized.rows); !slices.Equal(got, []string{"header:Custom", "typed:alpha", "tab-2", "tab-1"}) {
		t.Fatalf("rows after WithQuery = %v", got)
	}
}

func TestSelectMatchRowsLinearAllocationRegression(t *testing.T) {
	items := benchmarkSelectItems(5000)
	sel, _ := NewSelect(ui.Dark(), "Large", Medium, items)

	var rows []row
	allocs := testing.AllocsPerRun(5, func() {
		rows = sel.matchRows("a")
	})

	wantCount := 5000 - 5000/25
	if len(rows) != wantCount {
		t.Fatalf("len(rows) = %d, want %d", len(rows), wantCount)
	}
	if allocs > 200 {
		t.Fatalf("matchRows on 5000 items allocated %.0f times per run, want <= 200 (linear allocation bound)", allocs)
	}
}

func benchmarkSelectItems(n int) []Item[int] {
	titles := []string{
		"Thread %d alpha",
		"Checkpoint %d beta",
		"Refactor handler %d",
		"Deploy config %d",
		"Workspace file %d",
	}
	categories := []string{"Threads", "Checkpoints", "Commands", "Files"}
	items := make([]Item[int], n)
	for i := range n {
		items[i] = Item[int]{
			Key:         fmt.Sprintf("item-%d", i),
			Category:    categories[i%len(categories)],
			Title:       fmt.Sprintf(titles[i%len(titles)], i),
			Description: fmt.Sprintf("path/to/workspace/entry_%d", i),
			Keywords:    fmt.Sprintf("kw%d branch", i%50),
			Starred:     i%11 == 0,
			Disabled:    i%17 == 0,
			BrowseOnly:  i%25 == 0,
			Intent:      i,
		}
	}
	return items
}

func BenchmarkSelectMatchRows(b *testing.B) {
	sizes := []int{500, 2000, 5000}
	queries := []string{"a", "th"}
	for _, n := range sizes {
		sel, _ := NewSelect(ui.Dark(), "Bench", Medium, benchmarkSelectItems(n))
		for _, query := range queries {
			b.Run(fmt.Sprintf("N=%d/q=%s", n, query), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_ = sel.matchRows(query)
				}
			})
		}
	}
}

func TestSelectMultiSelectStateTransitionsAndRendering(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}

	var singleChosen string
	var multiChosen []string
	items := []Item[string]{
		{Key: "t1", Category: "Active", Title: "Alpha thread", Tabs: []string{"threads"}, Intent: "open:t1"},
		{Key: "toggle", Category: "Active", Title: "Group toggle", Tabs: []string{"threads"}, NoMultiSelect: true, Intent: "toggle"},
		{Key: "t2", Category: "Active", Title: "Beta thread", Tabs: []string{"threads"}, Intent: "open:t2"},
		{Key: "disabled", Category: "Active", Title: "Disabled thread", Tabs: []string{"threads"}, Disabled: true, Intent: "disabled"},
		{Key: "t3", Category: "Settled", Title: "Alpha settled", Tabs: []string{"threads"}, Intent: "open:t3"},
		{Key: "p1", Title: "Project one", Tabs: []string{"projects"}, Intent: "open:p1"},
	}

	sel, _ := NewSelectWithConfig(SelectConfig[string]{
		Palette:         ui.Dark(),
		Title:           "Switch",
		Width:           Large,
		Items:           items,
		Tabs:            []Tab{{Key: "threads", Label: "Threads"}, {Key: "projects", Label: "Projects"}},
		Tab:             "threads",
		MultiSelect:     true,
		MultiSelectTabs: []string{"threads"},
		Actions: []Action[string]{
			{
				Key:   "alt+m",
				Label: "actions",
				Tabs:  []string{"threads"},
				Intent: func(selected string) string {
					singleChosen = selected
					return "single:" + selected
				},
				MultiIntent: func(selected []string) string {
					multiChosen = slices.Clone(selected)
					return "multi:" + strings.Join(selected, ",")
				},
			},
		},
	})

	var cur Dialog[string] = sel

	_, _, res := cur.Update(tea.KeyPressMsg{Code: 'm', Mod: tea.ModAlt}, screen)
	if !res.Chosen || res.Intent != "single:t1" || singleChosen != "t1" {
		t.Fatalf("with zero selected, expected single action on cursor t1, got res=%+v single=%q", res, singleChosen)
	}
	if plain := ansi.Strip(cur.Panel(screen).Content); strings.Contains(plain, "[✓]") || strings.Contains(plain, "selected)") {
		t.Fatalf("zero selection should not render selection markers or count:\n%s", plain)
	}

	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModAlt}, screen)
	curSel := cur.(Select[string])
	if !slices.Equal(curSel.SelectedKeys(), []string{"t1"}) {
		t.Fatalf("after alt+s toggle, selected = %v, want [t1]", curSel.SelectedKeys())
	}

	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModAlt}, screen)
	curSel = cur.(Select[string])
	if !slices.Equal(curSel.SelectedKeys(), []string{"t1"}) {
		t.Fatalf("NoMultiSelect row must not be selected, got %v", curSel.SelectedKeys())
	}

	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: tea.KeyDown}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModAlt}, screen)
	curSel = cur.(Select[string])
	if !slices.Equal(curSel.SelectedKeys(), []string{"t1", "t2", "t3"}) {
		t.Fatalf("range select should select t1, t2, t3 while skipping toggle/disabled/headers, got %v", curSel.SelectedKeys())
	}

	plain := ansi.Strip(cur.Panel(screen).Content)
	if !strings.Contains(plain, "Switch (3 selected)") {
		t.Fatalf("expected header to show selected count:\n%s", plain)
	}
	if !strings.Contains(plain, "[✓]") {
		t.Fatalf("expected rendered rows to show [✓] marker:\n%s", plain)
	}

	_, _, res = cur.Update(tea.KeyPressMsg{Code: 'm', Mod: tea.ModAlt}, screen)
	if !res.Chosen || res.Intent != "multi:t1,t2,t3" || !slices.Equal(multiChosen, []string{"t1", "t2", "t3"}) {
		t.Fatalf("expected MultiIntent with [t1 t2 t3], got res=%+v multi=%v", res, multiChosen)
	}

	cur, _, res = cur.Update(tea.KeyPressMsg{Code: tea.KeyEscape}, screen)
	if res.Close {
		t.Fatalf("first esc with non-empty selection should clear selection instead of closing")
	}
	if cur.(Select[string]).SelectedCount() != 0 {
		t.Fatalf("expected esc to clear selection, got %d", cur.(Select[string]).SelectedCount())
	}
	_, _, res = cur.Update(tea.KeyPressMsg{Code: tea.KeyEscape}, screen)
	if !res.Close {
		t.Fatalf("second esc with empty selection should close dialog")
	}

	for _, r := range "Alpha" {
		cur, _, _ = cur.Update(tea.KeyPressMsg{Code: r, Text: string(r)}, screen)
	}
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModAlt}, screen)
	curSel = cur.(Select[string])
	if !slices.Equal(curSel.SelectedKeys(), []string{"t1", "t3"}) {
		t.Fatalf("select-all on filtered rows should select [t1 t3], got %v", curSel.SelectedKeys())
	}
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModAlt}, screen)
	if cur.(Select[string]).SelectedCount() != 0 {
		t.Fatalf("second alt+l should deselect visible rows, got %v", cur.(Select[string]).SelectedKeys())
	}

	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModAlt}, screen)
	cur, _, _ = cur.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModAlt}, screen)
	if cur.(Select[string]).SelectedCount() != 0 {
		t.Fatalf("alt+c should clear selection, got %v", cur.(Select[string]).SelectedKeys())
	}

	curSel = sel
	curSel = curSel.toggleCurrentSelection()
	curSel = curSel.WithItems(items[1:])
	if curSel.SelectedCount() != 0 {
		t.Fatalf("WithItems should prune removed keys from selection, got %v", curSel.SelectedKeys())
	}

	var tabCur Dialog[string] = sel
	tabCur, _, _ = tabCur.Update(tea.KeyPressMsg{Code: tea.KeyTab}, screen)
	tabCur, _, _ = tabCur.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModAlt}, screen)
	if tabCur.(Select[string]).SelectedCount() != 0 {
		t.Fatalf("projects tab must not allow multi-selection, got %v", tabCur.(Select[string]).SelectedKeys())
	}
}

func TestFormSecretFieldMasksRenderedValueAndSubmitsRaw(t *testing.T) {
	t.Parallel()
	screen := Size{Width: 100, Height: 30}
	secret := "sk-live-super-secret-value"
	form, _ := NewForm(ui.Dark(), "API Key", "save", []Field{
		{Label: "MY_API_KEY", Placeholder: "Enter secret", Required: true, Secret: true},
	}, func(values []string) []string { return values })

	var cur Dialog[[]string] = form
	for _, r := range secret {
		cur, _, _ = cur.Update(tea.KeyPressMsg{Code: r, Text: string(r)}, screen)
	}

	plain := ansi.Strip(cur.Panel(screen).Content)
	if strings.Contains(plain, secret) || strings.Contains(plain, "super-secret") {
		t.Fatalf("secret form must mask rendered input, got:\n%s", plain)
	}

	_, _, res := cur.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, screen)
	if !res.Close || !res.Chosen {
		t.Fatalf("expected secret form submit to succeed, got %+v", res)
	}
	if len(res.Intent) != 1 || res.Intent[0] != secret {
		t.Fatalf("submitted secret = %v, want [%q]", res.Intent, secret)
	}
}
