package acp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type ClientFS struct {
	RootDir string
}

func (f *ClientFS) ReadTextFile(req ReadTextFileRequest) (*ReadTextFileResponse, *RPCError) {
	resolved, rpcErr := f.resolveContainedPath(req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, NewRPCError(ErrCodeResourceNotFound, fmt.Sprintf("file not found: %s", req.Path))
		}
		return nil, NewRPCError(ErrCodeInternalError, fmt.Sprintf("read file: %v", err))
	}
	content := string(data)
	if req.Line != nil || req.Limit != nil {
		content = sliceFileLines(content, req.Line, req.Limit)
	}
	return &ReadTextFileResponse{Content: content}, nil
}

func (f *ClientFS) WriteTextFile(req WriteTextFileRequest) (*WriteTextFileResponse, *RPCError) {
	resolved, rpcErr := f.resolveContainedPath(req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return nil, NewRPCError(ErrCodeInternalError, fmt.Sprintf("create parent dirs: %v", err))
	}
	if err := os.WriteFile(resolved, []byte(req.Content), 0o644); err != nil {
		return nil, NewRPCError(ErrCodeInternalError, fmt.Sprintf("write file: %v", err))
	}
	return &WriteTextFileResponse{}, nil
}

func (f *ClientFS) resolveContainedPath(rawPath string) (string, *RPCError) {
	return resolveContainedPathInRoot(f.RootDir, rawPath)
}

func resolveContainedPathInRoot(rootDir, rawPath string) (string, *RPCError) {
	if strings.TrimSpace(rawPath) == "" || strings.ContainsRune(rawPath, '\x00') {
		return "", NewRPCError(ErrCodeInvalidParams, "invalid file path")
	}
	if strings.TrimSpace(rootDir) == "" {
		return "", NewRPCError(ErrCodeInvalidParams, "workspace root not configured")
	}

	rootCanon, err := canonicalPathWithMissingSuffix(rootDir)
	if err != nil {
		return "", NewRPCError(ErrCodeInternalError, fmt.Sprintf("resolve workspace root: %v", err))
	}

	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(rootCanon, candidate)
	}
	canon, err := canonicalPathWithMissingSuffix(candidate)
	if err != nil {
		return "", NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("cannot resolve path %q: %v", rawPath, err))
	}

	rel, err := filepath.Rel(rootCanon, canon)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("path %q escapes workspace root", rawPath))
	}
	return canon, nil
}

// canonicalPathWithMissingSuffix resolves symlinks on the deepest existing ancestor
// so newly created paths and symlinked workspaces (e.g. /tmp -> /private/tmp) are
// evaluated honestly without allowing symlink escapes.
func canonicalPathWithMissingSuffix(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := abs
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := append([]string{resolved}, suffix...)
			return filepath.Join(parts...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, lstatErr := os.Lstat(cur); lstatErr == nil {
			return "", fmt.Errorf("dangling symlink %q", cur)
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return "", lstatErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
	}
}

// sliceFileLines applies ACP's 1-based line offset and optional line limit.
func sliceFileLines(content string, startLine *int, limit *int) string {
	lines := strings.Split(content, "\n")
	start := 0
	if startLine != nil && *startLine > 1 {
		start = *startLine - 1
	}
	if start >= len(lines) {
		return ""
	}
	end := len(lines)
	if limit != nil && *limit >= 0 && start+*limit < end {
		end = start + *limit
	}
	return strings.Join(lines[start:end], "\n")
}
