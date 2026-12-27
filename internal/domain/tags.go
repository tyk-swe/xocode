package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const MaxThreadTagLength = 64

func NormalizeThreadTag(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("thread tag must be a single line")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("thread tag must not be empty")
	}
	if utf8.RuneCountInString(trimmed) > MaxThreadTagLength {
		return "", fmt.Errorf("thread tag must be at most %d characters", MaxThreadTagLength)
	}
	return trimmed, nil
}

func NormalizeThreadTags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		tag, err := NormalizeThreadTag(entry)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out, nil
}

func SanitizeStoredThreadTags(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		tag, err := NormalizeThreadTag(entry)
		if err != nil {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func DecodeStoredThreadTags(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			continue
		}
		tag, err := NormalizeThreadTag(s)
		if err != nil {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func inheritedParentThreadID(l ThreadLineage, self ThreadID) (ThreadID, bool) {
	if l.SideChat {
		if l.SideChatContextThreadID != nil && *l.SideChatContextThreadID != "" && *l.SideChatContextThreadID != self {
			return *l.SideChatContextThreadID, true
		}
		if l.ParentThreadID != nil && *l.ParentThreadID != "" && *l.ParentThreadID != self {
			return *l.ParentThreadID, true
		}
		if l.RootThreadID != "" && l.RootThreadID != self {
			return l.RootThreadID, true
		}
		return "", false
	}
	if l.IsDelegatedTask() {
		if l.ParentThreadID != nil && *l.ParentThreadID != "" && *l.ParentThreadID != self {
			return *l.ParentThreadID, true
		}
		if l.RootThreadID != "" && l.RootThreadID != self {
			return l.RootThreadID, true
		}
	}
	return "", false
}

func HiddenThreadIDs(shells []ThreadShell, hiddenTags []string) map[ThreadID]struct{} {
	sanitizedHidden := SanitizeStoredThreadTags(hiddenTags)
	if len(sanitizedHidden) == 0 || len(shells) == 0 {
		return nil
	}
	hiddenTagSet := make(map[string]struct{}, len(sanitizedHidden))
	for _, tag := range sanitizedHidden {
		hiddenTagSet[tag] = struct{}{}
	}
	byID := make(map[ThreadID]ThreadShell, len(shells))
	for i := range shells {
		byID[shells[i].ID] = shells[i]
	}

	memo := make(map[ThreadID]bool, len(shells))
	visiting := make(map[ThreadID]bool, len(shells))

	var isHidden func(id ThreadID) bool
	isHidden = func(id ThreadID) bool {
		if hidden, ok := memo[id]; ok {
			return hidden
		}
		if visiting[id] {
			return false
		}
		shell, ok := byID[id]
		if !ok {
			return false
		}
		visiting[id] = true
		defer delete(visiting, id)

		for _, tag := range SanitizeStoredThreadTags(shell.Tags) {
			if _, match := hiddenTagSet[tag]; match {
				memo[id] = true
				return true
			}
		}
		if parentID, hasParent := inheritedParentThreadID(shell.Lineage, id); hasParent {
			if isHidden(parentID) {
				memo[id] = true
				return true
			}
		}
		memo[id] = false
		return false
	}

	var result map[ThreadID]struct{}
	for i := range shells {
		if isHidden(shells[i].ID) {
			if result == nil {
				result = make(map[ThreadID]struct{})
			}
			result[shells[i].ID] = struct{}{}
		}
	}
	return result
}
