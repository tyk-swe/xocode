package keymap

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/config"
)

const (
	DialogCancel         = "alt+x"
	DialogRefresh        = "ctrl+r"
	DialogDoctor         = "alt+h"
	DialogConnect        = "alt+c"
	DialogResume         = "alt+g"
	DialogMoveUp         = "shift+up"
	DialogMoveDown       = "shift+down"
	DialogFavorite       = "alt+s"
	DialogEffort         = "ctrl+t"
	DialogAdd            = "alt+a"
	DialogLogout         = "ctrl+l"
	DialogTest           = "alt+t"
	DialogTools          = "alt+t"
	DialogRevert         = "alt+r"
	DialogFork           = "alt+k"
	DialogSteer          = "alt+s"
	DialogStart          = "alt+r"
	DialogActions        = "alt+m"
	DialogMatches        = "alt+v"
	DialogFilterProject  = "alt+p"
	DialogFilterTags     = "alt+t"
	DialogToggleArchived = "alt+a"
	DialogToggleGroup    = "alt+g"
	DialogUndo           = "ctrl+z"
	DialogRetry          = "alt+r"
	DialogRelocate       = "alt+r"
	DialogInspect        = "alt+i"
	DialogSelect         = "alt+s"
	DialogSelectRange    = "alt+r"
	DialogSelectAll      = "alt+l"
	DialogSelectClear    = "alt+c"
)

var reservedReadlineKeys = []string{
	"ctrl+a",
	"ctrl+b",
	"ctrl+d",
	"ctrl+e",
	"ctrl+f",
	"ctrl+h",
	"ctrl+k",
	"ctrl+u",
	"ctrl+w",
	"alt+b",
	"alt+d",
	"alt+f",
}

var reservedSelectNavKeys = []string{
	"esc",
	"ctrl+c",
	"up",
	"down",
	"ctrl+p",
	"ctrl+n",
	"pgup",
	"pgdown",
	"tab",
	"shift+tab",
	"enter",
}

func ReservedReadlineKeys() []string {
	return slices.Clone(reservedReadlineKeys)
}

func IsReservedReadlineKey(key string) bool {
	return slices.Contains(reservedReadlineKeys, config.NormalizeKeyToken(key))
}

func ReservedSelectNavKeys() []string {
	return slices.Clone(reservedSelectNavKeys)
}

func IsReservedSelectNavKey(key string) bool {
	return slices.Contains(reservedSelectNavKeys, config.NormalizeKeyToken(key))
}

func ValidateSelectActions(dialogName string, keys []string) []string {
	var problems []string
	seen := make(map[string]struct{}, len(keys))
	for _, raw := range keys {
		key := config.NormalizeKeyToken(raw)
		if key == "" {
			problems = append(problems, fmt.Sprintf("%s: empty action key", dialogName))
			continue
		}
		if IsReservedReadlineKey(key) {
			problems = append(problems, fmt.Sprintf("%s: action key %q shadows reserved readline key", dialogName, raw))
		}
		if IsReservedSelectNavKey(key) {
			problems = append(problems, fmt.Sprintf("%s: action key %q conflicts with picker navigation key", dialogName, raw))
		}
		if !strings.Contains(key, "+") && utf8.RuneCountInString(key) == 1 {
			problems = append(problems, fmt.Sprintf("%s: plain single-character key %q shadows filter typing", dialogName, raw))
		}
		if _, dup := seen[key]; dup {
			problems = append(problems, fmt.Sprintf("%s: duplicate action key %q", dialogName, raw))
		}
		seen[key] = struct{}{}
	}
	return problems
}
