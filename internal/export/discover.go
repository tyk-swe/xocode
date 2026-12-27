package export

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const maxDiscoveredSessions = 20

type DiscoveredSession struct {
	SourceFormat SourceFormat
	SessionID    string
	Path         string
	Title        string
	Cwd          string
	UpdatedAt    time.Time
	MessageCount int
}

func DiscoverClaudeSessions(homeDir, projectDir string) ([]DiscoveredSession, error) {
	resolvedHome := resolveHomeDir(homeDir)
	if resolvedHome == "" || strings.TrimSpace(projectDir) == "" {
		return nil, nil
	}
	cleanProject := filepath.Clean(strings.TrimSpace(projectDir))
	if abs, err := filepath.Abs(cleanProject); err == nil {
		cleanProject = abs
	}

	projectsRoot := filepath.Join(resolvedHome, ".claude", "projects")
	candidates := claudeProjectDirCandidates(cleanProject)
	seenPaths := make(map[string]struct{})
	var sessions []DiscoveredSession

	for _, dirName := range candidates {
		dirPath := filepath.Join(projectsRoot, dirName)
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
				continue
			}
			fullPath := filepath.Join(dirPath, entry.Name())
			if _, dup := seenPaths[fullPath]; dup {
				continue
			}
			seenPaths[fullPath] = struct{}{}
			info, err := entry.Info()
			if err != nil || info.Size() == 0 || info.Size() > MaxImportBytes {
				continue
			}
			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			parsed, err := parseClaudeSession(data)
			if err != nil || len(parsed.Messages) == 0 {
				continue
			}
			sessionID := cmp.Or(parsed.SourceSessionID, strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
			sessions = append(sessions, DiscoveredSession{
				SourceFormat: SourceClaude,
				SessionID:    sessionID,
				Path:         fullPath,
				Title:        parsed.Title,
				Cwd:          cmp.Or(parsed.Cwd, cleanProject),
				UpdatedAt:    info.ModTime().UTC(),
				MessageCount: len(parsed.Messages),
			})
		}
	}

	slices.SortFunc(sessions, func(a, b DiscoveredSession) int {
		if a.UpdatedAt.After(b.UpdatedAt) {
			return -1
		}
		if a.UpdatedAt.Before(b.UpdatedAt) {
			return 1
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(sessions) > maxDiscoveredSessions {
		sessions = sessions[:maxDiscoveredSessions]
	}
	return sessions, nil
}

func claudeProjectDirCandidates(projectDir string) []string {
	primary := encodeClaudeProjectPath(projectDir, false)
	alt := encodeClaudeProjectPath(projectDir, true)
	if alt == primary {
		return []string{primary}
	}
	return []string{primary, alt}
}

func encodeClaudeProjectPath(projectDir string, replaceDotsAndUnderscores bool) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':':
			return '-'
		case '.', '_':
			if replaceDotsAndUnderscores {
				return '-'
			}
			return r
		default:
			return r
		}
	}, projectDir)
}
