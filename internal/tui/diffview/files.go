package diffview

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/aymanbagabas/go-udiff"
	"github.com/bluekeyes/go-gitdiff/gitdiff"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

type Op int

const (
	Context Op = iota
	Added
	Removed
)

type Line struct {
	Old    int
	Op     Op
	Number int
	Text   string
}

type Hunk struct {
	Header   string
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []Line
}

type expandedRange struct {
	startNew int
	endNew   int
}

type File struct {
	Path           string
	PreviousPath   string
	RepoDir        string
	RepoPath       string
	ContentRef     string
	Status         checkpoint.FileChangeStatus
	Added          int
	Removed        int
	Binary         bool
	Truncated      bool
	Snippet        bool
	ExpandDisabled bool
	FullLines      []string
	Hunks          []Hunk

	patchHash      [32]byte
	expandAll      bool
	expandedRanges []expandedRange
	needsReload    bool
}

const (
	nextFileMarker  = "\ndiff --git "
	nextHunkMarker  = "\n@@ "
	truncatedMarker = "... (diff truncated)"
)

func Files(result checkpoint.DiffResult) ([]File, error) {
	patch := result.Patch
	partialSingleFile := false
	if result.Truncated {
		patch, partialSingleFile = trimTruncatedPatch(patch)
	}
	parsed, _, err := gitdiff.Parse(strings.NewReader(patch))
	if err != nil {
		return nil, fmt.Errorf("read diff: %w", err)
	}
	defaultContentRef := result.ToCommit
	if defaultContentRef == "" && result.ToRef == "WORKING" {
		defaultContentRef = "WORKING"
	}
	if len(result.Files) == 0 {
		files := make([]File, len(parsed))
		for i, source := range parsed {
			file := fromPatch(source)
			file.Truncated = partialSingleFile
			if defaultContentRef != "" {
				file.RepoPath = file.Path
				file.ContentRef = defaultContentRef
			}
			files[i] = file
		}
		return files, nil
	}
	patched := make(map[string]File, len(parsed))
	for _, source := range parsed {
		file := fromPatch(source)
		patched[file.Path] = file
	}
	files := make([]File, len(result.Files))
	for i, stat := range result.Files {
		found, ok := patched[stat.Path]
		contentRef := cmp.Or(stat.ContentRef, defaultContentRef)
		repoPath := stat.RepoPath
		if repoPath == "" && contentRef != "" {
			repoPath = stat.Path
		}
		files[i] = File{
			Path:         stat.Path,
			PreviousPath: cmp.Or(stat.PreviousPath, found.PreviousPath),
			RepoDir:      stat.RepoDir,
			RepoPath:     repoPath,
			ContentRef:   contentRef,
			Status:       stat.Status,
			Added:        stat.Insertions,
			Removed:      stat.Deletions,
			Binary:       stat.Binary || found.Binary,
			Truncated:    result.Truncated && (!ok || partialSingleFile),
			Hunks:        found.Hunks,
		}
	}
	return files, nil
}

func trimTruncatedPatch(patch string) (string, bool) {
	if idx := strings.LastIndex(patch, nextFileMarker); idx >= 0 {
		return patch[:idx+1], false
	}
	if cut := strings.LastIndex(patch, truncatedMarker); cut >= 0 {
		patch = patch[:cut]
	}
	if !strings.HasSuffix(patch, "\n") {
		lastNL := strings.LastIndexByte(patch, '\n')
		if lastNL < 0 {
			return "", false
		}
		patch = patch[:lastNL+1]
	}
	lastHunk := strings.LastIndex(patch, nextHunkMarker)
	if lastHunk < 0 {
		return "", false
	}
	prefix := patch[:lastHunk+1]
	rebuilt, ok := repairTruncatedHunk(patch[lastHunk+1:])
	if !ok {
		if strings.Contains(prefix, nextHunkMarker) {
			return prefix, true
		}
		return "", false
	}
	return prefix + rebuilt, true
}

func repairTruncatedHunk(hunk string) (string, bool) {
	header, body, ok := strings.Cut(hunk, "\n")
	if !ok {
		return "", false
	}
	rest, ok := strings.CutPrefix(header, "@@ -")
	if !ok {
		return "", false
	}
	ranges, suffix, ok := strings.Cut(rest, " @@")
	if !ok {
		return "", false
	}
	oldRange, newRange, ok := strings.Cut(ranges, " +")
	if !ok {
		return "", false
	}
	oldStart, err1 := strconv.Atoi(strings.SplitN(oldRange, ",", 2)[0])
	newStart, err2 := strconv.Atoi(strings.SplitN(newRange, ",", 2)[0])
	if err1 != nil || oldStart < 0 || err2 != nil || newStart < 0 {
		return "", false
	}
	body = strings.TrimSuffix(body, "\n")
	if body == "" {
		return "", false
	}
	var kept []string
	var oldCount, newCount int
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			break
		}
		switch line[0] {
		case ' ':
			oldCount++
			newCount++
		case '-':
			oldCount++
		case '+':
			newCount++
		case '\\':
		default:
			return "", false
		}
		kept = append(kept, line)
	}
	if oldCount == 0 && newCount == 0 {
		return "", false
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@%s\n%s\n", oldStart, oldCount, newStart, newCount, suffix, strings.Join(kept, "\n")), true
}

func ItemFiles(item domain.TurnItem) ([]File, error) {
	if item.DiffStr != "" {
		return Files(checkpoint.DiffResult{Patch: item.DiffStr})
	}
	var files []File
	for _, edit := range item.Edits {
		parsed, err := Files(checkpoint.DiffResult{Patch: udiff.Unified(edit.Path, edit.Path, edit.Old, edit.New)})
		if err != nil {
			return nil, err
		}
		for _, file := range parsed {
			file.Snippet = true
			files = append(files, file)
		}
	}
	return files, nil
}

func fromPatch(source *gitdiff.File) File {
	file := File{
		Path:   cmp.Or(source.NewName, source.OldName),
		Status: checkpoint.FileModified,
		Binary: source.IsBinary,
		Hunks:  make([]Hunk, len(source.TextFragments)),
	}
	switch {
	case source.IsNew:
		file.Status = checkpoint.FileAdded
	case source.IsDelete:
		file.Status = checkpoint.FileDeleted
	case source.IsRename:
		file.Status, file.PreviousPath = checkpoint.FileRenamed, source.OldName
	case source.IsCopy:
		file.Status, file.PreviousPath = checkpoint.FileCopied, source.OldName
	}
	for i, fragment := range source.TextFragments {
		file.Added += int(fragment.LinesAdded)
		file.Removed += int(fragment.LinesDeleted)
		file.Hunks[i] = fromFragment(fragment)
	}
	return file
}

func fromFragment(fragment *gitdiff.TextFragment) Hunk {
	hunk := Hunk{
		Header:   ui.Sanitize(fragment.Header()),
		OldStart: int(fragment.OldPosition),
		OldCount: int(fragment.OldLines),
		NewStart: int(fragment.NewPosition),
		NewCount: int(fragment.NewLines),
		Lines:    make([]Line, len(fragment.Lines)),
	}
	before, after := int(fragment.OldPosition), int(fragment.NewPosition)
	for i, source := range fragment.Lines {
		line := Line{Old: before, Number: after, Text: strings.TrimRight(source.Line, "\r\n")}
		switch source.Op {
		case gitdiff.OpAdd:
			line.Op = Added
			line.Old = 0
			after++
		case gitdiff.OpDelete:
			line.Op, line.Number = Removed, before
			before++
		default:
			before++
			after++
		}
		hunk.Lines[i] = line
	}
	return hunk
}
