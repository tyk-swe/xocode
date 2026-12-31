package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	RebuildableCacheMinBytes int64 = 50 * 1024 * 1024
	CacheDirTagFileName            = "CACHEDIR.TAG"
	CacheDirTagSignature           = "Signature: 8a477f597d28d172789f06886806bc55"
)

type RebuildableCacheReclaimResult struct {
	RemovedDirs    int
	ReclaimedBytes int64
}

func ReclaimRebuildableWorktreeCaches(ctx context.Context, worktreePath string, minBytes int64) (RebuildableCacheReclaimResult, error) {
	var result RebuildableCacheReclaimResult
	if strings.TrimSpace(worktreePath) == "" {
		return result, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threshold := minBytes
	if threshold <= 0 {
		threshold = RebuildableCacheMinBytes
	}

	canonRoot, err := CanonicalizePath(worktreePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return result, err
	}
	info, err := os.Lstat(canonRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return result, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return result, nil
	}
	dirs, err := resolveRepoDirs(ctx, canonRoot, defaultCommandTimeout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return result, err
	}
	if dirs.repoRoot != canonRoot {
		return result, nil
	}

	var candidates []string
	walkErr := filepath.WalkDir(canonRoot, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if path == canonRoot {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == ".git" {
			return filepath.SkipDir
		}
		if name == "node_modules" {
			candidates = append(candidates, path)
			return filepath.SkipDir
		}
		if hasValidCacheDirTag(path) {
			candidates = append(candidates, path)
			return filepath.SkipDir
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
		return result, walkErr
	}

	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if !isSafeWorktreeSubdir(canonRoot, candidate) {
			continue
		}
		rel, err := filepath.Rel(canonRoot, candidate)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		gitRel := filepath.ToSlash(rel)
		if filepath.Base(candidate) == "node_modules" && !hasValidCacheDirTag(candidate) {
			ignored, err := isGitIgnoredPath(ctx, canonRoot, gitRel)
			if err != nil || !ignored {
				continue
			}
		}
		tracked, err := hasGitTrackedFiles(ctx, canonRoot, gitRel)
		if err != nil || tracked {
			continue
		}
		size, err := measureDirRegularBytes(ctx, candidate)
		if err != nil || size < threshold {
			continue
		}
		if !isSafeWorktreeSubdir(canonRoot, candidate) {
			continue
		}
		if err := os.RemoveAll(candidate); err != nil {
			continue
		}
		result.RemovedDirs++
		result.ReclaimedBytes += size
	}
	return result, nil
}

func hasValidCacheDirTag(dir string) bool {
	tagPath := filepath.Join(dir, CacheDirTagFileName)
	info, err := os.Lstat(tagPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(tagPath)
	if err != nil {
		return false
	}
	defer f.Close()

	buf := make([]byte, len(CacheDirTagSignature))
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, []byte(CacheDirTagSignature))
}

func isSafeWorktreeSubdir(canonRoot, candidate string) bool {
	if !PathContains(canonRoot, candidate) || candidate == canonRoot {
		return false
	}
	info, err := os.Lstat(candidate)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	resolved = filepath.Clean(resolved)
	return PathContains(canonRoot, resolved) && resolved != canonRoot
}

func isGitIgnoredPath(ctx context.Context, repoRoot, gitRel string) (bool, error) {
	res, err := runGitArgs(ctx, repoRoot, "worktree.check-ignore", defaultCommandTimeout,
		"--no-optional-locks", "check-ignore", "-q", "--", gitRel)
	if err == nil {
		return true, nil
	}
	if res != nil && res.exitCode == 1 {
		return false, nil
	}
	return false, err
}

func hasGitTrackedFiles(ctx context.Context, repoRoot, gitRel string) (bool, error) {
	res, err := runGitArgs(ctx, repoRoot, "worktree.ls-files", defaultCommandTimeout,
		"--no-optional-locks", "ls-files", "-z", "--", gitRel)
	if err != nil {
		return true, err
	}
	return len(res.stdout) > 0, nil
}

func measureDirRegularBytes(ctx context.Context, root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total, err
}
