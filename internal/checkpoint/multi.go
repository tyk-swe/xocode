package checkpoint

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type RepoTarget struct {
	Name string
	Dir  string
}

func (s *Store) CaptureMulti(
	ctx context.Context,
	repos []RepoTarget,
	threadID string,
	ordinal int,
	parentRef string,
	skipIfExists bool,
) (map[string]*Checkpoint, error) {
	if len(repos) == 0 {
		return nil, fmt.Errorf("%w: no repositories to capture", ErrNotGitRepo)
	}
	results := make(map[string]*Checkpoint, len(repos))
	for _, repo := range repos {
		cp, err := s.Capture(ctx, CaptureOptions{
			RepoDir:      repo.Dir,
			ThreadID:     threadID,
			Ordinal:      ordinal,
			ParentRef:    parentRef,
			SkipIfExists: skipIfExists,
		})
		if err != nil {
			return nil, fmt.Errorf("checkpoint capture repo %q: %w", repo.Name, err)
		}
		results[repo.Name] = cp
	}
	return results, nil
}

func (s *Store) CaptureRedoMulti(
	ctx context.Context,
	repos []RepoTarget,
	threadID string,
) (map[string]*Checkpoint, error) {
	if len(repos) == 0 {
		return nil, fmt.Errorf("%w: no repositories to capture", ErrNotGitRepo)
	}
	results := make(map[string]*Checkpoint, len(repos))
	for _, repo := range repos {
		cp, err := s.CaptureRedo(ctx, repo.Dir, threadID)
		if err != nil {
			return nil, fmt.Errorf("redo snapshot capture repo %q: %w", repo.Name, err)
		}
		results[repo.Name] = cp
	}
	return results, nil
}

func (s *Store) DiffRefsMulti(
	ctx context.Context,
	repos []RepoTarget,
	fromRef, toRef string,
	opts ...DiffOption,
) (*DiffResult, error) {
	if len(repos) == 0 {
		return nil, fmt.Errorf("%w: no repositories to diff", ErrNotGitRepo)
	}
	cfg := resolveDiffConfig(opts)
	combined := &DiffResult{
		FromRef: fromRef,
		ToRef:   toRef,
		Files:   []FileDiffStat{},
	}
	var patchBuilder strings.Builder
	maxBytes := cfg.maxPatchBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPatchBytes
	}

	for _, repo := range repos {
		repoOpts, include := filterDiffOptsForRepo(repo.Name, opts, cfg)
		if !include {
			continue
		}
		res, err := s.DiffRefs(ctx, repo.Dir, fromRef, toRef, repoOpts...)
		if err != nil {
			if errors.Is(err, ErrCheckpointNotFound) || errors.Is(err, ErrNotGitRepo) {
				continue
			}
			return nil, fmt.Errorf("checkpoint diff repo %q: %w", repo.Name, err)
		}
		appendRepoDiffResult(combined, repo.Name, repo.Dir, res, &patchBuilder, maxBytes, cfg.skipPatch)
	}

	slices.SortFunc(combined.Files, func(a, b FileDiffStat) int { return cmp.Compare(a.Path, b.Path) })
	if !cfg.skipPatch {
		combined.Patch = patchBuilder.String()
	}
	return combined, nil
}

func UncommittedDiffMulti(ctx context.Context, repos []RepoTarget, opts ...DiffOption) (DiffResult, error) {
	if len(repos) == 0 {
		return DiffResult{}, fmt.Errorf("%w: no repositories to diff", ErrNotGitRepo)
	}
	cfg := resolveDiffConfig(opts)
	combined := DiffResult{
		FromRef: "HEAD",
		ToRef:   "WORKING",
		Files:   []FileDiffStat{},
	}
	var patchBuilder strings.Builder
	maxBytes := cfg.maxPatchBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPatchBytes
	}

	for _, repo := range repos {
		repoOpts, include := filterDiffOptsForRepo(repo.Name, opts, cfg)
		if !include {
			continue
		}
		res, err := UncommittedDiff(ctx, repo.Dir, repoOpts...)
		if err != nil {
			if errors.Is(err, ErrNotGitRepo) {
				continue
			}
			return DiffResult{}, fmt.Errorf("uncommitted diff repo %q: %w", repo.Name, err)
		}
		appendRepoDiffResult(&combined, repo.Name, repo.Dir, &res, &patchBuilder, maxBytes, cfg.skipPatch)
	}

	slices.SortFunc(combined.Files, func(a, b FileDiffStat) int { return cmp.Compare(a.Path, b.Path) })
	if !cfg.skipPatch {
		combined.Patch = patchBuilder.String()
	}
	return combined, nil
}

func (s *Store) RestoreRefMulti(ctx context.Context, repos []RepoTarget, targetRef string, opts ...RestoreOption) error {
	if err := validateRefArg(targetRef); err != nil {
		return err
	}
	if len(repos) == 0 {
		return fmt.Errorf("%w: no repositories to restore", ErrNotGitRepo)
	}

	cfg := resolveRestoreConfig(opts)
	if cfg.currentRef != "" {
		if err := validateRefArg(cfg.currentRef); err != nil {
			return err
		}
	}
	timeout := s.commandTimeout()
	type plannedRepoRestore struct {
		repo     RepoTarget
		excludes []string
	}
	planned := make([]plannedRepoRestore, 0, len(repos))
	for _, repo := range repos {
		repoExcludes, skip := childExcludePaths(repo.Name, cfg.excludePaths)
		if skip {
			continue
		}
		dirs, err := resolveRepoDirs(ctx, repo.Dir, timeout)
		if err != nil {
			return fmt.Errorf("rollback precondition failed for repo %q: %w", repo.Name, err)
		}
		commitOID, ok, err := resolveCommitRef(ctx, dirs.repoRoot, targetRef, timeout)
		if err != nil {
			return fmt.Errorf("rollback precondition failed for repo %q: %w", repo.Name, err)
		}
		if !ok {
			return fmt.Errorf("rollback precondition failed for repo %q: %w: %s", repo.Name, ErrCheckpointNotFound, targetRef)
		}
		if _, err := s.collectSubRestoreTargets(ctx, dirs.repoRoot, commitOID, targetRef, repoExcludes, timeout); err != nil {
			return fmt.Errorf("rollback precondition failed for repo %q: %w", repo.Name, err)
		}
		planned = append(planned, plannedRepoRestore{repo: repo, excludes: repoExcludes})
	}

	for _, item := range planned {
		var repoOpts []RestoreOption
		if len(item.excludes) > 0 {
			repoOpts = append(repoOpts, WithRestoreExcludePaths(item.excludes...))
		}
		if cfg.currentRef != "" {
			repoOpts = append(repoOpts, WithRestoreCurrentRef(cfg.currentRef))
		}
		if err := s.RestoreRef(ctx, item.repo.Dir, targetRef, repoOpts...); err != nil {
			return fmt.Errorf("checkpoint restore repo %q: %w", item.repo.Name, err)
		}
	}
	return nil
}

func (s *Store) DeleteRefsAfterMulti(ctx context.Context, repos []RepoTarget, threadID string, keepOrdinal int) ([]string, error) {
	var deleted []string
	for _, repo := range repos {
		removed, err := s.DeleteRefsAfter(ctx, repo.Dir, threadID, keepOrdinal)
		if err != nil {
			if errors.Is(err, ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			return deleted, err
		}
		deleted = append(deleted, removed...)
	}
	return deleted, nil
}

func (s *Store) DeleteThreadRefsMulti(ctx context.Context, repos []RepoTarget, threadID string) ([]string, error) {
	return s.DeleteRefsAfterMulti(ctx, repos, threadID, -1)
}

func (s *Store) DeleteRedoRefMulti(ctx context.Context, repos []RepoTarget, threadID string) error {
	for _, repo := range repos {
		if err := s.DeleteRedoRef(ctx, repo.Dir, threadID); err != nil {
			if errors.Is(err, ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
	}
	return nil
}

func filterDiffOptsForRepo(repoName string, opts []DiffOption, cfg diffConfig) ([]DiffOption, bool) {
	if !cfg.hasAllowedPaths && len(cfg.filePaths) == 0 && len(cfg.excludePaths) == 0 {
		return opts, true
	}
	prefix := strings.Trim(filepath.ToSlash(repoName), "/") + "/"
	stripPrefix := func(paths []string) []string {
		var out []string
		for _, p := range paths {
			if rest, ok := strings.CutPrefix(filepath.ToSlash(strings.TrimPrefix(p, "./")), prefix); ok && rest != "" {
				out = append(out, rest)
			}
		}
		return out
	}
	out := []DiffOption{
		WithIgnoreWhitespace(cfg.ignoreWhitespace),
		WithMaxPatchBytes(cfg.maxPatchBytes),
		WithStatOnly(cfg.skipPatch),
	}
	if len(cfg.excludePaths) > 0 {
		if stripped := stripPrefix(cfg.excludePaths); len(stripped) > 0 {
			out = append(out, WithDiffExcludePaths(stripped...))
		}
	}
	if len(cfg.filePaths) > 0 {
		stripped := stripPrefix(cfg.filePaths)
		if len(stripped) == 0 {
			return nil, false
		}
		out = append(out, WithDiffFilePaths(stripped...))
	}
	if cfg.hasAllowedPaths {
		stripped := stripPrefix(cfg.allowedPaths)
		if len(stripped) == 0 {
			return nil, false
		}
		out = append(out, WithDiffAllowedPaths(stripped...))
	}
	return out, true
}

func appendRepoDiffResult(
	combined *DiffResult,
	repoName string,
	repoDir string,
	res *DiffResult,
	patchBuilder *strings.Builder,
	maxBytes int,
	skipPatch bool,
) {
	if res == nil {
		return
	}
	prefix := strings.Trim(filepath.ToSlash(repoName), "/") + "/"
	fallbackRef := diffResultContentRef(*res)
	for _, f := range res.Files {
		prefixed := f
		if prefixed.RepoDir == "" {
			prefixed.RepoDir = repoDir
		}
		if prefixed.RepoPath == "" {
			prefixed.RepoPath = f.Path
		}
		if prefixed.ContentRef == "" {
			prefixed.ContentRef = fallbackRef
		}
		prefixed.Path = prefix + f.Path
		if prefixed.PreviousPath != "" {
			prefixed.PreviousPath = prefix + f.PreviousPath
		}
		combined.Files = append(combined.Files, prefixed)
	}
	combined.TotalInsertions += res.TotalInsertions
	combined.TotalDeletions += res.TotalDeletions
	if res.Truncated {
		combined.Truncated = true
	}
	if skipPatch || res.Patch == "" || combined.Truncated && patchBuilder.Len() >= maxBytes {
		return
	}
	rewritten := prefixUnifiedDiffPatch(res.Patch, prefix)
	if patchBuilder.Len()+len(rewritten) > maxBytes {
		remaining := maxBytes - patchBuilder.Len()
		if remaining > 0 {
			patchBuilder.WriteString(truncateUTF8WithMarker([]byte(rewritten), remaining, diffTruncatedMarker))
		}
		combined.Truncated = true
		return
	}
	patchBuilder.WriteString(rewritten)
}

func prefixUnifiedDiffPatch(patch, prefix string) string {
	var b strings.Builder
	b.Grow(len(patch) + 64)
	for line := range strings.Lines(patch) {
		switch {
		case strings.HasPrefix(line, "diff --git a/"):
			rest := strings.TrimPrefix(line, "diff --git a/")
			if left, right, ok := strings.Cut(rest, " b/"); ok {
				b.WriteString("diff --git a/")
				b.WriteString(prefix)
				b.WriteString(left)
				b.WriteString(" b/")
				b.WriteString(prefix)
				b.WriteString(right)
				continue
			}
		case strings.HasPrefix(line, "--- a/"):
			b.WriteString("--- a/")
			b.WriteString(prefix)
			b.WriteString(strings.TrimPrefix(line, "--- a/"))
			continue
		case strings.HasPrefix(line, "+++ b/"):
			b.WriteString("+++ b/")
			b.WriteString(prefix)
			b.WriteString(strings.TrimPrefix(line, "+++ b/"))
			continue
		case strings.HasPrefix(line, "rename from "):
			b.WriteString("rename from ")
			b.WriteString(prefix)
			b.WriteString(strings.TrimPrefix(line, "rename from "))
			continue
		case strings.HasPrefix(line, "rename to "):
			b.WriteString("rename to ")
			b.WriteString(prefix)
			b.WriteString(strings.TrimPrefix(line, "rename to "))
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}
