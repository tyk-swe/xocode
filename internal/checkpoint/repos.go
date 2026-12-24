package checkpoint

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxRepoDiscoveryDepth = 4

type DiscoveredRepo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Tracked bool   `json:"tracked,omitempty"`
}

var defaultSkippedDirNames = map[string]struct{}{
	".git":              {},
	".hg":               {},
	".svn":              {},
	".xocode-worktrees": {},
	"node_modules":      {},
	"vendor":            {},
}

func DiscoverRepositories(
	ctx context.Context,
	workspaceRoot string,
	trackedFolders []string,
	ignoredPatterns []string,
) ([]DiscoveredRepo, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("checkpoint: workspaceRoot is required")
	}
	canonicalRoot, err := CanonicalizePath(workspaceRoot)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(canonicalRoot)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrNotGitRepo, canonicalRoot)
	}

	seenPaths := make(map[string]struct{})
	var repos []DiscoveredRepo

	addRepo := func(rawDir string, tracked bool) error {
		root, err := RepoRoot(ctx, rawDir)
		if err != nil {
			if errors.Is(err, ErrNotGitRepo) || errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if _, dup := seenPaths[root]; dup {
			return nil
		}
		rel := repoRelativeLabel(canonicalRoot, root)
		if isIgnoredRepo(canonicalRoot, root, rel, ignoredPatterns) {
			return nil
		}
		seenPaths[root] = struct{}{}
		repos = append(repos, DiscoveredRepo{
			Name:    rel,
			Path:    root,
			Tracked: tracked,
		})
		return nil
	}

	if rootIsRepo, err := IsGitRepo(ctx, canonicalRoot); err != nil {
		return nil, err
	} else if rootIsRepo {
		if err := addRepo(canonicalRoot, false); err != nil {
			return nil, err
		}
	} else {
		nested, err := scanNestedGitRepos(ctx, canonicalRoot, maxRepoDiscoveryDepth)
		if err != nil {
			return nil, err
		}
		for _, dir := range nested {
			if err := addRepo(dir, false); err != nil {
				return nil, err
			}
		}
	}

	for _, rawTracked := range trackedFolders {
		trimmed := strings.TrimSpace(rawTracked)
		if trimmed == "" {
			continue
		}
		target := trimmed
		if !filepath.IsAbs(target) {
			target = filepath.Join(canonicalRoot, target)
		}
		canonTarget, err := CanonicalizePath(target)
		if err != nil {
			continue
		}
		if fi, statErr := os.Stat(canonTarget); statErr != nil || !fi.IsDir() {
			continue
		}
		isRepo, err := IsGitRepo(ctx, canonTarget)
		if err != nil {
			return nil, err
		}
		if isRepo {
			if err := addRepo(canonTarget, true); err != nil {
				return nil, err
			}
			continue
		}
		nested, err := scanNestedGitRepos(ctx, canonTarget, 2)
		if err != nil {
			return nil, err
		}
		for _, dir := range nested {
			if err := addRepo(dir, true); err != nil {
				return nil, err
			}
		}
	}

	slices.SortFunc(repos, func(a, b DiscoveredRepo) int {
		if a.Tracked != b.Tracked {
			if !a.Tracked {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return deduplicateRepoNames(repos), nil
}

func scanNestedGitRepos(ctx context.Context, root string, maxDepth int) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path == root {
			return nil
		}
		name := d.Name()
		if _, skip := defaultSkippedDirNames[name]; skip {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return filepath.SkipDir
		}
		depth := strings.Count(filepath.ToSlash(rel), "/") + 1
		if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
			found = append(found, path)
			return filepath.SkipDir
		}
		if depth >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	return found, err
}

func repoRelativeLabel(workspaceRoot, repoRoot string) string {
	if repoRoot == workspaceRoot {
		return filepath.Base(repoRoot)
	}
	if PathContains(workspaceRoot, repoRoot) {
		if rel, err := filepath.Rel(workspaceRoot, repoRoot); err == nil && rel != "." && rel != "" {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(repoRoot)
}

func isIgnoredRepo(workspaceRoot, repoRoot, label string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	base := filepath.Base(repoRoot)
	slashLabel := filepath.ToSlash(label)
	slashRoot := filepath.ToSlash(repoRoot)
	for _, raw := range patterns {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		cleanPat := strings.Trim(filepath.ToSlash(pat), "/")
		if cleanPat == "" {
			continue
		}
		if cleanPat == base || cleanPat == slashLabel || cleanPat == slashRoot {
			return true
		}
		if matched, err := filepath.Match(cleanPat, base); err == nil && matched {
			return true
		}
		if matched, err := filepath.Match(cleanPat, slashLabel); err == nil && matched {
			return true
		}
		if !filepath.IsAbs(pat) {
			if absPat, err := CanonicalizePath(filepath.Join(workspaceRoot, pat)); err == nil && absPat == repoRoot {
				return true
			}
		} else if absPat, err := CanonicalizePath(pat); err == nil && absPat == repoRoot {
			return true
		}
	}
	return false
}

func deduplicateRepoNames(repos []DiscoveredRepo) []DiscoveredRepo {
	used := make(map[string]int, len(repos))
	out := make([]DiscoveredRepo, len(repos))
	for i, r := range repos {
		name := cmp.Or(strings.TrimSpace(r.Name), filepath.Base(r.Path), fmt.Sprintf("repo-%d", i+1))
		count := used[name]
		used[name] = count + 1
		if count > 0 {
			name = fmt.Sprintf("%s-%d", name, count+1)
		}
		r.Name = name
		out[i] = r
	}
	return out
}
