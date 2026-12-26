package tui

import "github.com/tyk-swe/xocode/internal/usererr"

func formatError(err error) string {
	return usererr.Format(usererr.TUI, err)
}

func formatErrorWithContext(prefix string, err error) string {
	return usererr.FormatWithContext(usererr.TUI, prefix, err)
}
