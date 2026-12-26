package orchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func NormalizeAdditionalDir(rawPath, baseDir string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("additional directory path must not be empty")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("additional directory path %q contains a NUL byte", rawPath)
	}
	expanded, err := expandHomePath(trimmed)
	if err != nil {
		return "", err
	}
	candidate := expanded
	if !filepath.IsAbs(candidate) {
		if strings.TrimSpace(baseDir) != "" {
			candidate = filepath.Join(baseDir, candidate)
		}
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve additional directory %q: %w", rawPath, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("additional directory %q does not exist", rawPath)
		}
		return "", fmt.Errorf("stat additional directory %q: %w", rawPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("additional directory %q is not a directory", rawPath)
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("canonicalize additional directory %q: %w", rawPath, err)
	}
	return filepath.Clean(canon), nil
}

func NormalizeAdditionalDirs(dirs []string, baseDir string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(dirs))
	normalized := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		canon, err := NormalizeAdditionalDir(raw, baseDir)
		if err != nil {
			return nil, err
		}
		if _, exists := seen[canon]; exists {
			continue
		}
		seen[canon] = struct{}{}
		normalized = append(normalized, canon)
	}
	return normalized, nil
}

func expandHomePath(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, "~\\") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for %q: %w", path, err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}
