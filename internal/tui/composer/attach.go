package composer

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var shellEscape = regexp.MustCompile(`\\(.)`)

func AttachableFile(content, workspaceRoot string) (string, bool) {
	candidate := strings.TrimSpace(content)
	if candidate == "" || strings.ContainsRune(candidate, '\n') {
		return "", false
	}
	for _, path := range pastedPaths(candidate) {
		if !filepath.IsAbs(path) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		return path, isImageName(path) || !inside(workspaceRoot, path)
	}
	return "", false
}

func ResolveAttachmentPath(rawPath, workspaceRoot string) (string, error) {
	candidate := strings.TrimSpace(rawPath)
	if candidate == "" {
		return "", fmt.Errorf("file path is required")
	}
	for _, path := range pastedPaths(candidate) {
		resolved := path
		if !filepath.IsAbs(resolved) && workspaceRoot != "" {
			resolved = filepath.Join(workspaceRoot, resolved)
		}
		if abs, err := filepath.Abs(resolved); err == nil {
			resolved = abs
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		return resolved, nil
	}
	return "", fmt.Errorf("file not found: %s", candidate)
}

func pastedPaths(candidate string) []string {
	if parsed, err := url.Parse(candidate); err == nil && parsed.Scheme == "file" {
		return []string{parsed.Path}
	}
	unquoted := candidate
	for _, quote := range []string{"'", `"`} {
		if len(candidate) > 1 && strings.HasPrefix(candidate, quote) && strings.HasSuffix(candidate, quote) {
			unquoted = candidate[1 : len(candidate)-1]
		}
	}
	if rest, ok := strings.CutPrefix(unquoted, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			unquoted = filepath.Join(home, rest)
		}
	}
	if filepath.Separator == '\\' {
		return []string{unquoted}
	}
	return []string{unquoted, shellEscape.ReplaceAllString(unquoted, "$1")}
}

func isImageName(path string) bool {
	return slices.Contains([]string{".png", ".jpg", ".jpeg", ".gif", ".webp"}, strings.ToLower(filepath.Ext(path)))
}

func inside(root, path string) bool {
	if root == "" {
		return false
	}
	relative, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(relative)
}
