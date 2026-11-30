package antigravity

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const ClientFileMaxBytes = 8 * 1024 * 1024

func ReadClientTextFile(req acp.ReadTextFileRequest, cwd string, allowedRoots []string) (*acp.ReadTextFileResponse, *acp.RPCError) {
	resolved, rpcErr := resolveClientFilePath(req.Path, cwd, allowedRoots)
	if rpcErr != nil {
		return nil, rpcErr
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, acp.NewRPCError(acp.ErrCodeResourceNotFound, fmt.Sprintf("File '%s' not found.", req.Path))
	}
	if !info.Mode().IsRegular() || info.Size() > ClientFileMaxBytes {
		return nil, acp.NewRPCError(
			acp.ErrCodeInvalidParams,
			fmt.Sprintf("File '%s' is not a readable text file under %d bytes.", req.Path, ClientFileMaxBytes),
		)
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, acp.NewRPCError(acp.ErrCodeInternalError, fmt.Sprintf("Could not read '%s'.", req.Path))
	}
	if int64(len(data)) > ClientFileMaxBytes {
		return nil, acp.NewRPCError(
			acp.ErrCodeInvalidParams,
			fmt.Sprintf("File '%s' is not a readable text file under %d bytes.", req.Path, ClientFileMaxBytes),
		)
	}
	if !utf8.Valid(data) {
		return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("File '%s' is not a UTF-8 text file.", req.Path))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("File '%s' contains binary data.", req.Path))
	}

	text := string(data)
	if req.Line == nil && req.Limit == nil {
		return &acp.ReadTextFileResponse{Content: text}, nil
	}
	lines := strings.Split(text, "\n")
	start := 0
	if req.Line != nil && *req.Line > 1 {
		start = *req.Line - 1
	}
	if start >= len(lines) {
		return &acp.ReadTextFileResponse{Content: ""}, nil
	}
	end := len(lines)
	if req.Limit != nil {
		if *req.Limit <= 0 {
			return &acp.ReadTextFileResponse{Content: ""}, nil
		}
		if start+*req.Limit < end {
			end = start + *req.Limit
		}
	}
	return &acp.ReadTextFileResponse{Content: strings.Join(lines[start:end], "\n")}, nil
}

func resolveClientFilePath(requestPath, cwd string, allowedRoots []string) (string, *acp.RPCError) {
	outside := acp.NewRPCError(acp.ErrCodeInvalidParams, fmt.Sprintf("Path '%s' is outside the session workspace.", requestPath))
	if strings.TrimSpace(requestPath) == "" || strings.ContainsRune(requestPath, '\x00') {
		return "", outside
	}

	var candidate string
	if filepath.IsAbs(requestPath) {
		candidate = filepath.Clean(requestPath)
	} else if strings.TrimSpace(cwd) != "" {
		candidate = filepath.Clean(filepath.Join(cwd, requestPath))
	} else {
		return "", outside
	}

	real, ok := canonicalizeForContainment(candidate)
	if !ok {
		return "", outside
	}

	for _, root := range allowedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		canonRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			canonRoot = filepath.Clean(root)
		}
		if isInsideRoot(canonRoot, real) {
			return real, nil
		}
	}
	return "", outside
}

func canonicalizeForContainment(path string) (string, bool) {
	cur := path
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, 1+len(missing))
			parts = append(parts, resolved)
			parts = append(parts, missing...)
			return filepath.Clean(filepath.Join(parts...)), true
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		if _, lerr := os.Lstat(cur); lerr == nil || !os.IsNotExist(lerr) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		missing = append([]string{filepath.Base(cur)}, missing...)
		cur = parent
	}
}

func isInsideRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
