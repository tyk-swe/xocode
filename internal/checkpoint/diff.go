package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/aymanbagabas/go-udiff"
)

const (
	DefaultMaxPatchBytes    = 10 * 1024 * 1024
	DefaultMaxDiffFileBytes = 2 * 1024 * 1024
	diffTruncatedMarker     = "\n... (diff truncated)\n"
	binaryCheckBytes        = 8000
	maxUTF16DiffCandidates  = 32
)

type FileChangeStatus string

const (
	FileAdded       FileChangeStatus = "added"
	FileModified    FileChangeStatus = "modified"
	FileDeleted     FileChangeStatus = "deleted"
	FileRenamed     FileChangeStatus = "renamed"
	FileCopied      FileChangeStatus = "copied"
	FileTypeChanged FileChangeStatus = "type_changed"
)

type FileDiffStat struct {
	Path         string           `json:"path"`
	PreviousPath string           `json:"previous_path,omitempty"`
	Status       FileChangeStatus `json:"status"`
	Insertions   int              `json:"insertions"`
	Deletions    int              `json:"deletions"`
	Binary       bool             `json:"binary,omitempty"`
	RepoDir      string           `json:"repo_dir,omitempty"`
	RepoPath     string           `json:"repo_path,omitempty"`
	ContentRef   string           `json:"content_ref,omitempty"`
}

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

type DiffFileContents struct {
	Path      string   `json:"path"`
	Lines     []string `json:"lines"`
	Binary    bool     `json:"binary,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

func ReadDiffFileContents(ctx context.Context, workdir, ref, filePath string) (DiffFileContents, error) {
	relPath := cleanRelativePath(filePath)
	if !isSafeRepoRelativePath(relPath) {
		return DiffFileContents{}, fmt.Errorf("checkpoint: invalid file path %q", filePath)
	}
	dirs, err := resolveRepoDirs(ctx, workdir, defaultCommandTimeout)
	if err != nil {
		return DiffFileContents{}, err
	}
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef == "" || trimmedRef == "WORKING" {
		fullPath, safe := safeRepoChildPath(dirs.repoRoot, relPath)
		if !safe {
			return DiffFileContents{}, fmt.Errorf("checkpoint: file path %q escapes repository root", filePath)
		}
		f, err := os.Open(fullPath)
		if err != nil {
			return DiffFileContents{}, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return DiffFileContents{}, err
		}
		if info.IsDir() {
			return DiffFileContents{}, fmt.Errorf("checkpoint: %q is a directory", relPath)
		}
		data, err := io.ReadAll(io.LimitReader(f, DefaultMaxDiffFileBytes+1))
		if err != nil {
			return DiffFileContents{}, err
		}
		return buildDiffFileContents(relPath, data, len(data) > DefaultMaxDiffFileBytes), nil
	}
	if err := validateRefArg(trimmedRef); err != nil {
		return DiffFileContents{}, err
	}
	res, err := runGit(ctx, gitExecOptions{
		op:             "diff.file-contents",
		dir:            dirs.repoRoot,
		args:           []string{"--no-optional-locks", "cat-file", "blob", trimmedRef + ":" + relPath},
		timeout:        defaultCommandTimeout,
		maxStdoutBytes: DefaultMaxDiffFileBytes + 1,
		truncateStdout: true,
	})
	if err != nil {
		if errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
			return DiffFileContents{}, err
		}
		return DiffFileContents{}, fmt.Errorf("checkpoint: read %s at %s: %w", relPath, trimmedRef, err)
	}
	truncated := res.stdoutTruncated || len(res.stdout) > DefaultMaxDiffFileBytes
	return buildDiffFileContents(relPath, res.stdout, truncated), nil
}

func buildDiffFileContents(relPath string, data []byte, truncated bool) DiffFileContents {
	if truncated {
		return DiffFileContents{Path: relPath, Truncated: true}
	}
	if text, ok := decodeUTF16Text(data); ok {
		return DiffFileContents{Path: relPath, Lines: splitDiffFileLines(text)}
	}
	sample := data[:min(len(data), binaryCheckBytes)]
	if bytes.IndexByte(sample, 0) >= 0 {
		return DiffFileContents{Path: relPath, Binary: true}
	}
	return DiffFileContents{
		Path:  relPath,
		Lines: splitDiffFileLines(data),
	}
}

func decodeUTF16Text(data []byte) ([]byte, bool) {
	var bigEndian bool
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		bigEndian = true
	default:
		return nil, false
	}
	body := data[2:]
	if len(body)%2 != 0 {
		return nil, false
	}
	unit := func(i int) rune {
		if bigEndian {
			return rune(body[2*i])<<8 | rune(body[2*i+1])
		}
		return rune(body[2*i+1])<<8 | rune(body[2*i])
	}
	count := len(body) / 2
	out := make([]byte, 0, count)
	for i := 0; i < count; i++ {
		r := unit(i)
		if r == 0 {
			return nil, false
		}
		if utf16.IsSurrogate(r) {
			if i+1 >= count {
				return nil, false
			}
			r = utf16.DecodeRune(r, unit(i+1))
			if r == unicode.ReplacementChar {
				return nil, false
			}
			i++
		}
		out = utf8.AppendRune(out, r)
	}
	return out, true
}

func splitDiffFileLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	trimmed := bytes.TrimSuffix(data, []byte{'\n'})
	rawLines := bytes.Split(trimmed, []byte{'\n'})
	lines := make([]string, len(rawLines))
	for i, raw := range rawLines {
		lines[i] = string(bytes.TrimSuffix(raw, []byte{'\r'}))
	}
	return lines
}

type DiffOption func(*diffConfig)

type diffConfig struct {
	ignoreWhitespace bool
	excludePaths     []string
	filePaths        []string
	allowedPaths     []string
	hasAllowedPaths  bool
	maxPatchBytes    int
	skipPatch        bool
}

func WithIgnoreWhitespace(ignore bool) DiffOption {
	return func(c *diffConfig) { c.ignoreWhitespace = ignore }
}

func WithDiffExcludePaths(paths ...string) DiffOption {
	return func(c *diffConfig) { c.excludePaths = append(c.excludePaths, paths...) }
}

func WithDiffFilePaths(paths ...string) DiffOption {
	return func(c *diffConfig) { c.filePaths = append(c.filePaths, paths...) }
}

func WithDiffAllowedPaths(paths ...string) DiffOption {
	return func(c *diffConfig) {
		c.hasAllowedPaths = true
		c.allowedPaths = append(c.allowedPaths, paths...)
	}
}

func WithMaxPatchBytes(maxBytes int) DiffOption {
	return func(c *diffConfig) { c.maxPatchBytes = maxBytes }
}

func WithStatOnly(statOnly bool) DiffOption {
	return func(c *diffConfig) { c.skipPatch = statOnly }
}

func resolveDiffConfig(opts []DiffOption) diffConfig {
	cfg := diffConfig{maxPatchBytes: DefaultMaxPatchBytes}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func effectiveDiffFiles(cfg diffConfig) ([]string, bool) {
	if !cfg.hasAllowedPaths {
		return cfg.filePaths, false
	}
	if len(cfg.allowedPaths) == 0 {
		return nil, true
	}
	if len(cfg.filePaths) == 0 {
		return cfg.allowedPaths, false
	}
	allowed := make(map[string]struct{}, len(cfg.allowedPaths))
	for _, p := range cfg.allowedPaths {
		allowed[p] = struct{}{}
	}
	var out []string
	for _, p := range cfg.filePaths {
		if _, ok := allowed[p]; ok {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, false
}

func (s *Store) DiffRefs(ctx context.Context, repoDir, fromRef, toRef string, opts ...DiffOption) (*DiffResult, error) {
	if err := validateRefArg(fromRef); err != nil {
		return nil, err
	}
	if err := validateRefArg(toRef); err != nil {
		return nil, err
	}

	timeout := s.commandTimeout()
	dirs, err := resolveRepoDirs(ctx, repoDir, timeout)
	if err != nil {
		return nil, err
	}

	fromOID, ok, err := resolveCommitRef(ctx, dirs.repoRoot, fromRef, timeout)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, fromRef)
	}

	toOID, ok, err := resolveCommitRef(ctx, dirs.repoRoot, toRef, timeout)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, toRef)
	}

	result, err := diffTreeRefs(ctx, dirs.repoRoot, fromOID+"^{commit}", toOID+"^{commit}", fromRef, toRef, fromOID, toOID, resolveDiffConfig(opts), timeout)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (s *Store) DiffTurn(ctx context.Context, repoDir, threadID string, ordinal int, opts ...DiffOption) (*DiffResult, error) {
	if ordinal < 1 {
		return nil, fmt.Errorf("%w: turn diff ordinal must be >= 1, got %d", ErrInvalidOrdinal, ordinal)
	}
	toRef, err := RefName(threadID, ordinal)
	if err != nil {
		return nil, err
	}
	fromRef, err := s.previousRef(ctx, repoDir, threadID, ordinal)
	if err != nil {
		return nil, err
	}
	return s.DiffRefs(ctx, repoDir, fromRef, toRef, opts...)
}

func (s *Store) DiffThread(ctx context.Context, repoDir, threadID string, opts ...DiffOption) (*DiffResult, error) {
	refs, err := s.ListRefs(ctx, repoDir, threadID)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		ref, _ := RefName(threadID, 0)
		return nil, fmt.Errorf("%w: no checkpoints found for thread %s (%s)", ErrCheckpointNotFound, threadID, ref)
	}
	return s.DiffRefs(ctx, repoDir, refs[0].Ref, refs[len(refs)-1].Ref, opts...)
}

func (s *Store) AuthoredPathsBetween(ctx context.Context, repoDir, fromRef, toRef string) ([]string, bool, error) {
	if err := validateRefArg(fromRef); err != nil {
		return nil, false, err
	}
	if err := validateRefArg(toRef); err != nil {
		return nil, false, err
	}
	if fromRef == toRef {
		return nil, false, nil
	}
	timeout := s.commandTimeout()
	dirs, err := resolveRepoDirs(ctx, repoDir, timeout)
	if err != nil {
		return nil, false, err
	}
	fromHead, toHead, err := checkpointHeadOIDs(ctx, dirs.repoRoot, fromRef, toRef, timeout)
	if err != nil || fromHead == "" || toHead == "" || fromHead == toHead {
		return nil, false, err
	}
	allRes, err := runGitArgs(ctx, dirs.repoRoot, "authored.range", timeout, "rev-list", fromHead+".."+toHead)
	if err != nil {
		return nil, false, nil
	}
	allCommits := nonEmptyLines(string(allRes.stdout))
	if len(allCommits) == 0 {
		return nil, false, nil
	}
	localRes, err := runGitArgs(ctx, dirs.repoRoot, "authored.local", timeout, "rev-list", fromHead+".."+toHead, "--not", "--remotes")
	if err != nil {
		return nil, false, nil
	}
	localCommits := nonEmptyLines(string(localRes.stdout))
	localSet := make(map[string]struct{}, len(localCommits))
	for _, c := range localCommits {
		localSet[c] = struct{}{}
	}
	if len(localSet) == len(allCommits) {
		return nil, false, nil
	}
	remaining := make(map[string]struct{}, len(allCommits)-len(localSet))
	for _, c := range allCommits {
		if _, ok := localSet[c]; !ok {
			remaining[c] = struct{}{}
		}
	}
	if reflogRes, rErr := runGitArgs(ctx, dirs.repoRoot, "authored.reflog", timeout, "-c", "log.showSignature=false", "reflog", "--format=%H %gs"); rErr == nil {
		for line := range strings.Lines(string(reflogRes.stdout)) {
			oid, subject, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			if _, ok := remaining[oid]; !ok {
				continue
			}
			lower := strings.ToLower(subject)
			if strings.HasPrefix(lower, "commit") ||
				strings.HasPrefix(lower, "cherry-pick") ||
				strings.HasPrefix(lower, "rebase (pick)") ||
				strings.HasPrefix(lower, "rebase (squash)") ||
				strings.HasPrefix(lower, "rebase (fixup)") ||
				strings.HasPrefix(lower, "rebase (reword)") {
				localSet[oid] = struct{}{}
				delete(remaining, oid)
				if len(remaining) == 0 {
					break
				}
			}
		}
	}
	if len(remaining) == 0 {
		return nil, false, nil
	}
	authored := make(map[string]struct{})
	addDiffPaths := func(stdin []byte, args ...string) error {
		res, err := runGit(ctx, gitExecOptions{
			op:      "authored.paths",
			dir:     dirs.repoRoot,
			args:    append([]string{"-c", "diff.relative=false", "-c", "log.showSignature=false"}, args...),
			stdin:   stdin,
			timeout: timeout,
		})
		if err != nil {
			return err
		}
		for p := range bytes.SplitSeq(res.stdout, []byte{0}) {
			if len(p) > 0 {
				authored[string(p)] = struct{}{}
			}
		}
		return nil
	}
	var localStdin bytes.Buffer
	for _, commit := range allCommits {
		if _, ok := localSet[commit]; ok {
			localStdin.WriteString(commit)
			localStdin.WriteByte('\n')
		}
	}
	if localStdin.Len() > 0 {
		if err := addDiffPaths(localStdin.Bytes(), "diff-tree", "--stdin", "--no-commit-id", "--name-only", "-r", "-z"); err != nil {
			return nil, false, err
		}
	}
	if err := addDiffPaths(nil, "diff", "--name-only", "-z", toHead+"^{tree}", toRef+"^{tree}"); err != nil {
		return nil, false, err
	}
	if err := addDiffPaths(nil, "diff", "--name-only", "-z", fromHead+"^{tree}", fromRef+"^{tree}"); err != nil {
		return nil, false, err
	}
	out := make([]string, 0, len(authored))
	for p := range authored {
		out = append(out, p)
	}
	slices.Sort(out)
	return out, true, nil
}

func checkpointHeadOIDs(ctx context.Context, repoRoot, fromRef, toRef string, timeout time.Duration) (string, string, error) {
	res, err := runGit(ctx, gitExecOptions{
		op:      "authored.head",
		dir:     repoRoot,
		args:    []string{"cat-file", "--batch"},
		stdin:   []byte(fromRef + "^{commit}\n" + toRef + "^{commit}\n"),
		timeout: timeout,
	})
	if err != nil {
		return "", "", err
	}
	data := res.stdout
	refs := [2]string{fromRef, toRef}
	var heads [2]string
	for i, ref := range refs {
		header, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			return "", "", fmt.Errorf("%w: %s", ErrCheckpointNotFound, ref)
		}
		fields := strings.Fields(string(header))
		if len(fields) != 3 || fields[1] != "commit" {
			return "", "", fmt.Errorf("%w: %s", ErrCheckpointNotFound, ref)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || len(rest) < size {
			return "", "", fmt.Errorf("checkpoint: malformed cat-file output for %s", ref)
		}
		obj := rest[:size]
		data = rest[size:]
		if len(data) > 0 && data[0] == '\n' {
			data = data[1:]
		}
		if _, body, hasBody := bytes.Cut(obj, []byte("\n\n")); hasBody {
			heads[i] = parseCheckpointHeadOID(string(body))
		}
	}
	return heads[0], heads[1], nil
}

func parseCheckpointHeadOID(body string) string {
	for field := range strings.FieldsSeq(body) {
		if oid, ok := strings.CutPrefix(field, "head="); ok && oid != "" {
			return oid
		}
	}
	return ""
}

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.Lines(s) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func diffTreeRefs(
	ctx context.Context,
	repoRoot, fromTree, toTree, fromRef, toRef, fromCommit, toCommit string,
	cfg diffConfig,
	timeout time.Duration,
) (DiffResult, error) {
	result := DiffResult{
		FromRef:    fromRef,
		ToRef:      toRef,
		FromCommit: fromCommit,
		ToCommit:   toCommit,
		Files:      []FileDiffStat{},
	}
	if fromTree == toTree {
		return result, nil
	}
	return executeGitDiff(
		ctx, repoRoot, "diff",
		slices.Concat([]string{"--no-optional-locks"}, buildBaseDiffArgs(cfg.ignoreWhitespace)),
		[]string{fromTree, toTree},
		nil, cfg, timeout, result,
	)
}

func executeGitDiff(
	ctx context.Context,
	repoRoot, opPrefix string,
	baseArgs, targetArgs []string,
	env map[string]string,
	cfg diffConfig,
	timeout time.Duration,
	result DiffResult,
) (DiffResult, error) {
	timeout = positiveDuration(timeout, defaultCommandTimeout)
	effectiveFiles, emptyIntersection := effectiveDiffFiles(cfg)
	if emptyIntersection {
		return result, nil
	}
	pathspecs := buildDiffPathspecs(effectiveFiles, cfg.excludePaths)
	diffArgs := func(mode ...string) []string {
		return slices.Concat(baseArgs, mode, targetArgs, pathspecs)
	}

	numstatRes, err := runGit(ctx, gitExecOptions{
		op: opPrefix + ".numstat", dir: repoRoot, args: diffArgs("--numstat", "-z", "-M"), env: env, timeout: timeout,
	})
	if err != nil {
		return DiffResult{}, err
	}
	statusRes, err := runGit(ctx, gitExecOptions{
		op: opPrefix + ".name-status", dir: repoRoot, args: diffArgs("--name-status", "-z", "-M"), env: env, timeout: timeout,
	})
	if err != nil {
		return DiffResult{}, err
	}

	files, utf16Sections, err := convertUTF16BinaryFiles(
		ctx, repoRoot, opPrefix, env, diffArgs("--raw", "-z", "-M", "--no-abbrev"),
		mergeNumstatAndStatus(parseNumstatZ(numstatRes.stdout), parseNameStatusZ(statusRes.stdout)), timeout,
	)
	if err != nil {
		return DiffResult{}, err
	}
	result.Files = files
	contentRef := diffResultContentRef(result)
	for i := range result.Files {
		result.Files[i].RepoDir = repoRoot
		result.Files[i].RepoPath = result.Files[i].Path
		result.Files[i].ContentRef = contentRef
		result.TotalInsertions += result.Files[i].Insertions
		result.TotalDeletions += result.Files[i].Deletions
	}

	if !cfg.skipPatch && len(result.Files) > 0 {
		maxBytes := cfg.maxPatchBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxPatchBytes
		}
		patchRes, err := runGit(ctx, gitExecOptions{
			op:             "diff.patch",
			dir:            repoRoot,
			args:           diffArgs("--patch", "-M"),
			env:            env,
			timeout:        timeout,
			maxStdoutBytes: maxBytes + 1,
			truncateStdout: true,
		})
		if err != nil {
			return DiffResult{}, err
		}
		if patchRes.stdoutTruncated || len(patchRes.stdout) > maxBytes {
			result.Patch = truncateUTF8WithMarker(patchRes.stdout, maxBytes, diffTruncatedMarker)
			result.Truncated = true
		} else {
			result.Patch = spliceUTF16Sections(string(patchRes.stdout), utf16Sections)
		}
	}
	return result, nil
}

type rawDiffEntry struct {
	oldMode string
	newMode string
	oldOID  string
	newOID  string
}

func convertUTF16BinaryFiles(
	ctx context.Context,
	repoRoot, opPrefix string,
	env map[string]string,
	rawArgs []string,
	files []FileDiffStat,
	timeout time.Duration,
) ([]FileDiffStat, map[string]string, error) {
	if !slices.ContainsFunc(files, func(f FileDiffStat) bool { return f.Binary }) {
		return files, nil, nil
	}
	rawRes, err := runGit(ctx, gitExecOptions{op: opPrefix + ".raw", dir: repoRoot, args: rawArgs, env: env, timeout: timeout})
	if err != nil {
		return nil, nil, err
	}
	entries := parseRawZ(rawRes.stdout)
	readSide := func(oid string) (string, bool, error) {
		return readUTF16Blob(ctx, repoRoot, opPrefix, env, oid, timeout)
	}
	out := slices.Clone(files)
	sections := make(map[string]string)
	candidates := 0
	for i, file := range out {
		entry, ok := entries[file.Path]
		if !file.Binary || !ok || !isRegularBlobMode(entry.oldMode) || !isRegularBlobMode(entry.newMode) {
			continue
		}
		if candidates == maxUTF16DiffCandidates {
			break
		}
		candidates++
		before, ok, err := readSide(entry.oldOID)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		after, ok, err := readSide(entry.newOID)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		unified, err := udiff.ToUnified("", "", before, udiff.Lines(before, after), udiff.DefaultContextLines)
		if err != nil {
			return nil, nil, err
		}
		_, afterHeaders, _ := strings.Cut(unified, "\n+++ \n")
		if afterHeaders == "" {
			continue
		}
		insertions, deletions := 0, 0
		for line := range strings.Lines(afterHeaders) {
			switch line[0] {
			case '+':
				insertions++
			case '-':
				deletions++
			}
		}
		out[i].Binary = false
		out[i].Insertions = insertions
		out[i].Deletions = deletions
		oldLabel, newLabel := "a/"+cmp.Or(file.PreviousPath, file.Path), "b/"+file.Path
		if isZeroOID(entry.oldOID) {
			oldLabel = "/dev/null"
		}
		if isZeroOID(entry.newOID) {
			newLabel = "/dev/null"
		}
		for _, labels := range [][2]string{{oldLabel, newLabel}, {gitQuotePath(oldLabel), gitQuotePath(newLabel)}} {
			sections["Binary files "+labels[0]+" and "+labels[1]+" differ\n"] = "--- " + labels[0] + "\n+++ " + labels[1] + "\n" + afterHeaders
		}
	}
	return out, sections, nil
}

func readUTF16Blob(ctx context.Context, repoRoot, opPrefix string, env map[string]string, oid string, timeout time.Duration) (string, bool, error) {
	if isZeroOID(oid) {
		return "", true, nil
	}
	res, err := runGit(ctx, gitExecOptions{
		op:             opPrefix + ".utf16-blob",
		dir:            repoRoot,
		args:           []string{"--no-optional-locks", "cat-file", "blob", oid},
		env:            env,
		timeout:        timeout,
		maxStdoutBytes: DefaultMaxDiffFileBytes + 1,
		truncateStdout: true,
	})
	if err != nil {
		if isContextError(err) {
			return "", false, err
		}
		return "", false, nil
	}
	if res.stdoutTruncated || len(res.stdout) > DefaultMaxDiffFileBytes {
		return "", false, nil
	}
	if len(res.stdout) == 0 {
		return "", true, nil
	}
	text, ok := decodeUTF16Text(res.stdout)
	return string(text), ok, nil
}

func parseRawZ(data []byte) map[string]rawDiffEntry {
	fields := bytes.Split(data, []byte{0})
	entries := make(map[string]rawDiffEntry, len(fields)/2)
	for i := 0; i < len(fields); {
		meta := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		if len(meta) != 5 || meta[4] == "" {
			i++
			continue
		}
		pathIdx := i + 1
		if meta[4][0] == 'R' || meta[4][0] == 'C' {
			pathIdx = i + 2
		}
		if pathIdx >= len(fields) {
			break
		}
		entries[string(fields[pathIdx])] = rawDiffEntry{oldMode: meta[0], newMode: meta[1], oldOID: meta[2], newOID: meta[3]}
		i = pathIdx + 1
	}
	return entries
}

func isRegularBlobMode(mode string) bool {
	return mode == "000000" || strings.HasPrefix(mode, "100")
}

func isZeroOID(oid string) bool {
	return strings.Trim(oid, "0") == ""
}

func gitQuotePath(name string) string {
	if !strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == '"' || r == '\\' || r >= 0x7f }) {
		return name
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(name) {
		c := name[i]
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if c < 0x20 || c >= 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
				continue
			}
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func spliceUTF16Sections(patch string, sections map[string]string) string {
	if len(sections) == 0 {
		return patch
	}
	var b strings.Builder
	b.Grow(len(patch))
	for line := range strings.Lines(patch) {
		if section, ok := sections[line]; ok {
			b.WriteString(section)
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

func diffResultContentRef(result DiffResult) string {
	if result.ToCommit != "" {
		return result.ToCommit
	}
	if result.ToRef == "WORKING" {
		return "WORKING"
	}
	return ""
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
			if clean := strings.TrimPrefix(strings.TrimSpace(p), "./"); clean != "" {
				specs = append(specs, ":(top,literal)"+clean)
			}
		}
	} else {
		specs = append(specs, ":(top)")
	}
	return append(specs, excludes...)
}

type numstatEntry struct {
	path         string
	previousPath string
	insertions   int
	deletions    int
	binary       bool
}

func parseNumstatZ(data []byte) []numstatEntry {
	if len(data) == 0 {
		return nil
	}
	records := bytes.Split(data, []byte{0})
	entries := make([]numstatEntry, 0, len(records))
	for i := 0; i < len(records); i++ {
		addB, rest, ok := bytes.Cut(records[i], []byte{'\t'})
		if !ok {
			continue
		}
		delB, pathB, ok := bytes.Cut(rest, []byte{'\t'})
		if !ok {
			continue
		}
		addStr, delStr, pathPart := string(addB), string(delB), string(pathB)
		var prevPath string
		if pathPart == "" {
			if i+2 >= len(records) {
				break
			}
			prevPath, pathPart = string(records[i+1]), string(records[i+2])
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
			path: pathPart, previousPath: prevPath, insertions: ins, deletions: del, binary: binary,
		})
	}
	return entries
}

type nameStatusEntry struct {
	path         string
	previousPath string
	status       FileChangeStatus
}

var singleCharFileStatus = map[byte]FileChangeStatus{
	'A': FileAdded,
	'D': FileDeleted,
	'T': FileTypeChanged,
}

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
		if code[0] == 'R' || code[0] == 'C' {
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
			continue
		}
		if i+1 >= len(fields) {
			return entries
		}
		status, ok := singleCharFileStatus[code[0]]
		if !ok {
			status = FileModified
		}
		entries = append(entries, nameStatusEntry{path: string(fields[i+1]), status: status})
		i += 2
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
		out = append(out, FileDiffStat{Path: st.path, PreviousPath: st.previousPath, Status: st.status})
	}
	slices.SortFunc(out, func(a, b FileDiffStat) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func truncateUTF8WithMarker(raw []byte, maxBytes int, marker string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(marker) >= maxBytes {
		return marker[:maxBytes]
	}
	prefix := raw[:min(len(raw), maxBytes-len(marker))]
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		r, size := utf8.DecodeLastRune(prefix)
		if r == utf8.RuneError && size == 1 {
			prefix = prefix[:len(prefix)-1]
		} else {
			break
		}
	}
	return string(prefix) + marker
}
