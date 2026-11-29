package checkpoint

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxPatchBytes mirrors T3 Code's 10 MB unified diff patch cap.
	DefaultMaxPatchBytes = 10 * 1024 * 1024

	diffTruncatedMarker = "\n... (diff truncated)\n"
)

// FileChangeStatus represents the kind of change made to a file between two checkpoints.
type FileChangeStatus string

const (
	FileAdded       FileChangeStatus = "added"
	FileModified    FileChangeStatus = "modified"
	FileDeleted     FileChangeStatus = "deleted"
	FileRenamed     FileChangeStatus = "renamed"
	FileCopied      FileChangeStatus = "copied"
	FileTypeChanged FileChangeStatus = "type_changed"
)

// FileDiffStat summarizes line-level and status changes for one file.
type FileDiffStat struct {
	Path         string           `json:"path"`
	PreviousPath string           `json:"previous_path,omitempty"`
	Status       FileChangeStatus `json:"status"`
	Insertions   int              `json:"insertions"`
	Deletions    int              `json:"deletions"`
	Binary       bool             `json:"binary,omitempty"`
}

// DiffResult contains both per-file diff statistics and unified patch output.
type DiffResult struct {
	FromRef         string         `json:"from_ref"`
	ToRef           string         `json:"to_ref"`
	FromCommit      string         `json:"from_commit"`
	ToCommit        string         `json:"to_commit"`
	Files           []FileDiffStat `json:"files"`
	TotalInsertions int            `json:"total_insertions"`
	TotalDeletions  int            `json:"total_deletions"`
	Patch           string         `json:"patch"`
	Truncated       bool           `json:"truncated,omitempty"`
}

// DiffOption configures DiffRefs, DiffTurn, and DiffThread.
type DiffOption func(*diffConfig)

type diffConfig struct {
	ignoreWhitespace bool
	excludePaths     []string
	filePaths        []string
	maxPatchBytes    int
	skipPatch        bool
}

// WithIgnoreWhitespace ignores all whitespace differences when computing diffs.
func WithIgnoreWhitespace(ignore bool) DiffOption {
	return func(c *diffConfig) {
		c.ignoreWhitespace = ignore
	}
}

// WithDiffExcludePaths excludes the specified relative paths from the diff.
func WithDiffExcludePaths(paths ...string) DiffOption {
	return func(c *diffConfig) {
		c.excludePaths = append(c.excludePaths, paths...)
	}
}

// WithDiffFilePaths restricts the diff to the specified repository-relative paths.
func WithDiffFilePaths(paths ...string) DiffOption {
	return func(c *diffConfig) {
		c.filePaths = append(c.filePaths, paths...)
	}
}

// WithMaxPatchBytes caps the unified patch output size in bytes.
func WithMaxPatchBytes(maxBytes int) DiffOption {
	return func(c *diffConfig) {
		c.maxPatchBytes = maxBytes
	}
}

// WithStatOnly omits unified patch generation and returns file stats only.
func WithStatOnly(statOnly bool) DiffOption {
	return func(c *diffConfig) {
		c.skipPatch = statOnly
	}
}

// DiffRefs computes file statistics (--numstat + --name-status) and unified patch text
// between fromRef and toRef in repoDir.
func (s *Store) DiffRefs(ctx context.Context, repoDir, fromRef, toRef string, opts ...DiffOption) (*DiffResult, error) {
	if err := validateRefArg(fromRef); err != nil {
		return nil, err
	}
	if err := validateRefArg(toRef); err != nil {
		return nil, err
	}

	cfg := diffConfig{
		maxPatchBytes: DefaultMaxPatchBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	workspaceDir, err := resolveWorkingDir(ctx, repoDir, s.commandTimeout())
	if err != nil {
		return nil, err
	}

	fromOID, ok, err := resolveCommitRef(ctx, workspaceDir, fromRef, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, fromRef)
	}

	toOID, ok, err := resolveCommitRef(ctx, workspaceDir, toRef, s.commandTimeout())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, toRef)
	}

	result := &DiffResult{
		FromRef:    fromRef,
		ToRef:      toRef,
		FromCommit: fromOID,
		ToCommit:   toOID,
		Files:      []FileDiffStat{},
	}

	if fromOID == toOID {
		return result, nil
	}

	pathspecs := buildDiffPathspecs(cfg.filePaths, cfg.excludePaths)

	// 1. Numstat (-z for unambiguous NUL-delimited filenames and renames).
	numstatArgs := buildBaseDiffArgs(cfg.ignoreWhitespace)
	numstatArgs = append(numstatArgs, "--numstat", "-z", "-M", fromOID+"^{commit}", toOID+"^{commit}")
	numstatArgs = append(numstatArgs, pathspecs...)

	numstatRes, err := runGit(ctx, gitExecOptions{
		op:      "diff.numstat",
		dir:     workspaceDir,
		args:    numstatArgs,
		timeout: s.commandTimeout(),
	})
	if err != nil {
		return nil, err
	}

	// 2. Name-status (-z for exact A/M/D/R/C/T classification).
	statusArgs := buildBaseDiffArgs(cfg.ignoreWhitespace)
	statusArgs = append(statusArgs, "--name-status", "-z", "-M", fromOID+"^{commit}", toOID+"^{commit}")
	statusArgs = append(statusArgs, pathspecs...)

	statusRes, err := runGit(ctx, gitExecOptions{
		op:      "diff.name-status",
		dir:     workspaceDir,
		args:    statusArgs,
		timeout: s.commandTimeout(),
	})
	if err != nil {
		return nil, err
	}

	files := mergeNumstatAndStatus(parseNumstatZ(numstatRes.stdout), parseNameStatusZ(statusRes.stdout))
	result.Files = files
	for _, f := range files {
		result.TotalInsertions += f.Insertions
		result.TotalDeletions += f.Deletions
	}

	// 3. Unified patch text (unless StatOnly requested or no files changed).
	if !cfg.skipPatch && len(files) > 0 {
		patchArgs := buildBaseDiffArgs(cfg.ignoreWhitespace)
		patchArgs = append(patchArgs, "--patch", "-M", fromOID+"^{commit}", toOID+"^{commit}")
		patchArgs = append(patchArgs, pathspecs...)

		maxBytes := cfg.maxPatchBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxPatchBytes
		}

		// Read one extra byte to distinguish exact fit from truncation.
		patchRes, err := runGit(ctx, gitExecOptions{
			op:             "diff.patch",
			dir:            workspaceDir,
			args:           patchArgs,
			timeout:        s.commandTimeout(),
			maxStdoutBytes: maxBytes + 1,
			truncateStdout: true,
		})
		if err != nil {
			return nil, err
		}

		if patchRes.stdoutTruncated || len(patchRes.stdout) > maxBytes {
			result.Truncated = true
			result.Patch = truncateUTF8WithMarker(patchRes.stdout, maxBytes, diffTruncatedMarker)
		} else {
			result.Patch = string(patchRes.stdout)
		}
	}

	return result, nil
}

// DiffTurn computes the per-turn diff between checkpoint (ordinal - 1) and ordinal.
func (s *Store) DiffTurn(ctx context.Context, repoDir, threadID string, ordinal int, opts ...DiffOption) (*DiffResult, error) {
	if ordinal < 1 {
		return nil, fmt.Errorf("%w: turn diff ordinal must be >= 1, got %d", ErrInvalidOrdinal, ordinal)
	}
	fromRef, err := RefName(threadID, ordinal-1)
	if err != nil {
		return nil, err
	}
	toRef, err := RefName(threadID, ordinal)
	if err != nil {
		return nil, err
	}
	return s.DiffRefs(ctx, repoDir, fromRef, toRef, opts...)
}

// DiffThread computes the full-thread diff from the earliest checkpoint (normally baseline ordinal 0)
// to the latest captured checkpoint for threadID.
func (s *Store) DiffThread(ctx context.Context, repoDir, threadID string, opts ...DiffOption) (*DiffResult, error) {
	refs, err := s.ListRefs(ctx, repoDir, threadID)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		ref, _ := RefName(threadID, 0)
		return nil, fmt.Errorf("%w: no checkpoints found for thread %s (%s)", ErrCheckpointNotFound, threadID, ref)
	}
	first := refs[0]
	last := refs[len(refs)-1]
	return s.DiffRefs(ctx, repoDir, first.Ref, last.Ref, opts...)
}

func buildBaseDiffArgs(ignoreWhitespace bool) []string {
	args := []string{
		"-c", "diff.relative=false",
		"-c", "diff.suppressBlankEmpty=false",
		"-c", "diff.mnemonicPrefix=false",
		"diff",
		"--no-color",
		"--no-ext-diff",
		"--no-textconv",
		"--submodule=short",
		"--src-prefix=a/",
		"--dst-prefix=b/",
	}
	if ignoreWhitespace {
		args = append(args, "--ignore-all-space")
	}
	return args
}

func buildDiffPathspecs(filePaths, excludePaths []string) []string {
	excludes := normalizeExcludePathspecs(excludePaths)
	if len(filePaths) == 0 && len(excludes) == 0 {
		return nil
	}
	specs := []string{"--"}
	if len(filePaths) > 0 {
		for _, p := range filePaths {
			clean := strings.TrimPrefix(strings.TrimSpace(p), "./")
			if clean == "" {
				continue
			}
			specs = append(specs, ":(top,literal)"+clean)
		}
	} else {
		specs = append(specs, ":(top)")
	}
	specs = append(specs, excludes...)
	return specs
}

type numstatEntry struct {
	path         string
	previousPath string
	insertions   int
	deletions    int
	binary       bool
}

// parseNumstatZ parses `git diff --numstat -z` output.
// Standard records: "<add>\t<del>\t<path>\0"
// Rename/copy records: "<add>\t<del>\t\0<oldpath>\0<newpath>\0"
func parseNumstatZ(data []byte) []numstatEntry {
	if len(data) == 0 {
		return nil
	}
	records := bytes.Split(data, []byte{0})
	entries := make([]numstatEntry, 0, len(records))

	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) == 0 {
			continue
		}
		firstTab := bytes.IndexByte(rec, '\t')
		if firstTab < 0 {
			continue
		}
		secondTabRel := bytes.IndexByte(rec[firstTab+1:], '\t')
		if secondTabRel < 0 {
			continue
		}
		secondTab := firstTab + 1 + secondTabRel

		addStr := string(rec[:firstTab])
		delStr := string(rec[firstTab+1 : secondTab])
		pathPart := string(rec[secondTab+1:])

		var prevPath string
		if pathPart == "" {
			if i+2 >= len(records) {
				break
			}
			prevPath = string(records[i+1])
			pathPart = string(records[i+2])
			i += 2
		}
		if pathPart == "" {
			continue
		}

		binary := addStr == "-" && delStr == "-"
		var ins, del int
		if !binary {
			ins, _ = strconv.Atoi(addStr)
			del, _ = strconv.Atoi(delStr)
		}

		entries = append(entries, numstatEntry{
			path:         pathPart,
			previousPath: prevPath,
			insertions:   ins,
			deletions:    del,
			binary:       binary,
		})
	}
	return entries
}

type nameStatusEntry struct {
	path         string
	previousPath string
	status       FileChangeStatus
}

// parseNameStatusZ parses `git diff --name-status -z` output.
// Standard records: "<status>\0<path>\0"
// Rename/copy records: "R100\0<oldpath>\0<newpath>\0" or "C100\0<oldpath>\0<newpath>\0"
func parseNameStatusZ(data []byte) []nameStatusEntry {
	if len(data) == 0 {
		return nil
	}
	fields := bytes.Split(data, []byte{0})
	entries := make([]nameStatusEntry, 0, len(fields)/2)

	for i := 0; i < len(fields); {
		code := string(fields[i])
		if code == "" {
			i++
			continue
		}
		switch code[0] {
		case 'R', 'C':
			if i+2 >= len(fields) {
				return entries
			}
			status := FileRenamed
			if code[0] == 'C' {
				status = FileCopied
			}
			entries = append(entries, nameStatusEntry{
				previousPath: string(fields[i+1]),
				path:         string(fields[i+2]),
				status:       status,
			})
			i += 3
		default:
			if i+1 >= len(fields) {
				return entries
			}
			var status FileChangeStatus
			switch code[0] {
			case 'A':
				status = FileAdded
			case 'D':
				status = FileDeleted
			case 'T':
				status = FileTypeChanged
			default:
				status = FileModified
			}
			entries = append(entries, nameStatusEntry{
				path:   string(fields[i+1]),
				status: status,
			})
			i += 2
		}
	}
	return entries
}

func mergeNumstatAndStatus(numstats []numstatEntry, statuses []nameStatusEntry) []FileDiffStat {
	statusByPath := make(map[string]nameStatusEntry, len(statuses))
	for _, st := range statuses {
		statusByPath[st.path] = st
	}

	out := make([]FileDiffStat, 0, max(len(numstats), len(statuses)))
	seen := make(map[string]struct{}, len(numstats))

	for _, ns := range numstats {
		seen[ns.path] = struct{}{}
		stat := FileDiffStat{
			Path:         ns.path,
			PreviousPath: ns.previousPath,
			Status:       FileModified,
			Insertions:   ns.insertions,
			Deletions:    ns.deletions,
			Binary:       ns.binary,
		}
		if st, ok := statusByPath[ns.path]; ok {
			stat.Status = st.status
			if stat.PreviousPath == "" {
				stat.PreviousPath = st.previousPath
			}
		} else if ns.previousPath != "" {
			stat.Status = FileRenamed
		}
		out = append(out, stat)
	}

	for _, st := range statuses {
		if _, ok := seen[st.path]; ok {
			continue
		}
		out = append(out, FileDiffStat{
			Path:         st.path,
			PreviousPath: st.previousPath,
			Status:       st.status,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}

func truncateUTF8WithMarker(raw []byte, maxBytes int, marker string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(marker) >= maxBytes {
		return marker[:maxBytes]
	}
	limit := maxBytes - len(marker)
	if limit > len(raw) {
		limit = len(raw)
	}
	prefix := raw[:limit]
	// Trim any trailing incomplete multi-byte UTF-8 sequence.
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		// Only trim up to 3 bytes if the tail is an incomplete UTF-8 rune.
		r, size := utf8.DecodeLastRune(prefix)
		if r == utf8.RuneError && size == 1 {
			prefix = prefix[:len(prefix)-1]
		} else {
			break
		}
	}
	return string(prefix) + marker
}

// Package-level convenience wrappers using DefaultStore.

func DiffRefs(ctx context.Context, repoDir, fromRef, toRef string, opts ...DiffOption) (*DiffResult, error) {
	return DefaultStore.DiffRefs(ctx, repoDir, fromRef, toRef, opts...)
}

func DiffTurn(ctx context.Context, repoDir, threadID string, ordinal int, opts ...DiffOption) (*DiffResult, error) {
	return DefaultStore.DiffTurn(ctx, repoDir, threadID, ordinal, opts...)
}

func DiffThread(ctx context.Context, repoDir, threadID string, opts ...DiffOption) (*DiffResult, error) {
	return DefaultStore.DiffThread(ctx, repoDir, threadID, opts...)
}
