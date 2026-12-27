package dialog

import (
	"slices"
	"strings"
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

	optionY := panel.Area.Min.Y + headerLines + len(confirm.messageLines(screen)) + 1
	_, _, res = confirm.Update(tea.MouseClickMsg{X: panel.Area.Min.X + inset, Y: optionY, Button: tea.MouseLeft}, screen)
	if !res.Close || !res.Chosen || res.Intent != "delete" {
		t.Fatalf("expected clicking second option to choose delete, got %+v", res)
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
