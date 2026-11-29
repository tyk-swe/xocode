package diffview

import (
	"cmp"
	"fmt"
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
	Op     Op
	Number int
	Text   string
}

type Hunk struct {
	Header string
	Lines  []Line
}

type File struct {
	Path         string
	PreviousPath string
	Status       checkpoint.FileChangeStatus
	Added        int
	Removed      int
	Binary       bool
	Truncated    bool
	Snippet      bool
	Hunks        []Hunk
}

const nextFileMarker = "\ndiff --git "

func Files(result checkpoint.DiffResult) ([]File, error) {
	patch := result.Patch
	if result.Truncated {
		patch = patch[:strings.LastIndex(patch, nextFileMarker)+1]
	}
	parsed, _, err := gitdiff.Parse(strings.NewReader(patch))
	if err != nil {
		return nil, fmt.Errorf("read diff: %w", err)
	}
	if len(result.Files) == 0 {
		files := make([]File, len(parsed))
		for i, source := range parsed {
			files[i] = fromPatch(source)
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
		files[i] = File{
			Path:         stat.Path,
			PreviousPath: stat.PreviousPath,
			Status:       stat.Status,
			Added:        stat.Insertions,
			Removed:      stat.Deletions,
			Binary:       stat.Binary,
			Truncated:    !ok && result.Truncated,
			Hunks:        found.Hunks,
		}
	}
	return files, nil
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
	hunk := Hunk{Header: ui.Sanitize(fragment.Header()), Lines: make([]Line, len(fragment.Lines))}
	before, after := int(fragment.OldPosition), int(fragment.NewPosition)
	for i, source := range fragment.Lines {
		line := Line{Number: after, Text: ui.Sanitize(strings.TrimRight(source.Line, "\r\n"))}
		switch source.Op {
		case gitdiff.OpAdd:
			line.Op = Added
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
