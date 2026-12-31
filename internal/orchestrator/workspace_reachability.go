package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

func CheckWorkspaceReachable(path string) error {
	return CheckWorkspaceReachableFor(path, "", WorkspaceTargetProjectRoot)
}

func CheckWorkspaceReachableFor(path string, projectID domain.ProjectID, kind WorkspaceTargetKind) error {
	if kind == "" {
		kind = WorkspaceTargetProjectRoot
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return &WorkspaceMissingError{Path: path, ProjectID: projectID, Kind: kind}
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		if IsUnreachableFolderError(err) {
			return &WorkspaceMissingError{Path: trimmed, ProjectID: projectID, Kind: kind, Err: err}
		}
		return err
	}
	if !info.IsDir() {
		return &WorkspaceMissingError{Path: trimmed, ProjectID: projectID, Kind: kind, Err: fmt.Errorf("path is not a directory")}
	}
	return nil
}

func CheckRelocateTarget(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return &InvalidRelocateTargetError{Path: path}
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		if IsUnreachableFolderError(err) {
			return &InvalidRelocateTargetError{Path: trimmed, Err: err}
		}
		return err
	}
	if !info.IsDir() {
		return &InvalidRelocateTargetError{Path: trimmed, NotDir: true}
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
