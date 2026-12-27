package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

func CheckWorkspaceReachable(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return &WorkspaceMissingError{Path: path}
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		if IsUnreachableFolderError(err) {
			return &WorkspaceMissingError{Path: trimmed, Err: err}
		}
		return err
	}
	if !info.IsDir() {
		return &WorkspaceMissingError{Path: trimmed, Err: fmt.Errorf("path is not a directory")}
	}
	return nil
}

func IsUnreachableFolderError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return isOSUnreachableFolderError(err)
}
