package export

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const redactedPlaceholder = "[REDACTED]"

func SanitizeText(text, homeDir string) string {
	if text == "" {
		return ""
	}
	out := redactSecrets(text)
	return redactHomePaths(out, resolveHomeDir(homeDir))
}

func SanitizeProjection(proj domain.ThreadProjection, homeDir string) (domain.ThreadProjection, error) {
	raw, err := json.Marshal(proj)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return domain.ThreadProjection{}, err
	}
	resolvedHome := resolveHomeDir(homeDir)
	sanitized := sanitizeJSONValue(tree, resolvedHome)
	encoded, err := json.Marshal(sanitized)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	var out domain.ThreadProjection
	if err := json.Unmarshal(encoded, &out); err != nil {
		return domain.ThreadProjection{}, err
	}
	return out, nil
}

func redactSecrets(text string) string {
	matches := secrets.Detect(text)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for _, m := range matches {
		if m.Start < cursor || m.End > len(text) {
			continue
		}
		b.WriteString(text[cursor:m.Start])
		segment := text[m.Start:m.End]
		if m.Name != "" && m.Value != "" {
			if idx := strings.LastIndex(segment, m.Value); idx >= 0 {
				b.WriteString(segment[:idx])
				b.WriteString(redactedPlaceholder)
				b.WriteString(segment[idx+len(m.Value):])
			} else {
				b.WriteString(redactedPlaceholder)
			}
		} else {
			b.WriteString(redactedPlaceholder)
		}
		cursor = m.End
	}
	b.WriteString(text[cursor:])
	return b.String()
}

func resolveHomeDir(explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(home)
}

func redactHomePaths(text, homeDir string) string {
	if homeDir == "" || text == "" {
		return text
	}
	clean := strings.TrimRight(filepath.Clean(homeDir), `/\`)
	if clean == "" || clean == "/" || clean == `\` {
		return text
	}
	candidates := []string{clean}
	if slashed := filepath.ToSlash(clean); slashed != clean {
		candidates = append(candidates, slashed)
	}
	out := text
	for _, prefix := range candidates {
		out = replacePathPrefix(out, prefix)
	}
	return out
}

func replacePathPrefix(text, prefix string) string {
	if !strings.Contains(text, prefix) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		idx := strings.Index(text[i:], prefix)
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		start := i + idx
		end := start + len(prefix)
		b.WriteString(text[i:start])
		if isPathBoundary(text, end) {
			b.WriteByte('~')
		} else {
			b.WriteString(prefix)
		}
		i = end
	}
	return b.String()
}

func isPathBoundary(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	switch s[pos] {
	case '/', '\\', ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', ':', ')', ']', '}', '>':
		return true
	default:
		return false
	}
}

func sanitizeJSONValue(v any, homeDir string) any {
	switch val := v.(type) {
	case string:
		return SanitizeText(val, homeDir)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = sanitizeJSONValue(elem, homeDir)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			out[k] = sanitizeJSONValue(elem, homeDir)
		}
		return out
	default:
		return v
	}
}
