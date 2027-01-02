package transcript

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DefaultMaxFiles          = 200
	DefaultMaxWalkEntries    = 4000
	DefaultMaxScanBytesFile  = 256 * 1024
	DefaultMaxTotalScanBytes = 16 * 1024 * 1024
	DefaultMaxImportBytes    = 32 * 1024 * 1024
	DefaultMaxLineBytes      = 4 * 1024 * 1024
	DefaultScanTimeout       = 5 * time.Second
	maxTitleRunes            = 120
)

type Budget struct {
	MaxFiles          int
	MaxWalkEntries    int
	MaxScanBytesFile  int64
	MaxTotalScanBytes int64
	MaxImportBytes    int64
	MaxLineBytes      int
	Timeout           time.Duration
}

func DefaultBudget() Budget {
	return Budget{
		MaxFiles:          DefaultMaxFiles,
		MaxWalkEntries:    DefaultMaxWalkEntries,
		MaxScanBytesFile:  DefaultMaxScanBytesFile,
		MaxTotalScanBytes: DefaultMaxTotalScanBytes,
		MaxImportBytes:    DefaultMaxImportBytes,
		MaxLineBytes:      DefaultMaxLineBytes,
		Timeout:           DefaultScanTimeout,
	}
}

func (b Budget) normalized() Budget {
	def := DefaultBudget()
	if b.MaxFiles <= 0 {
		b.MaxFiles = def.MaxFiles
	}
	if b.MaxWalkEntries <= 0 {
		b.MaxWalkEntries = def.MaxWalkEntries
	}
	if b.MaxScanBytesFile <= 0 {
		b.MaxScanBytesFile = def.MaxScanBytesFile
	}
	if b.MaxTotalScanBytes <= 0 {
		b.MaxTotalScanBytes = def.MaxTotalScanBytes
	}
	if b.MaxImportBytes <= 0 {
		b.MaxImportBytes = def.MaxImportBytes
	}
	if b.MaxLineBytes <= 0 {
		b.MaxLineBytes = def.MaxLineBytes
	}
	if b.Timeout <= 0 {
		b.Timeout = def.Timeout
	}
	return b
}

type parsedTranscript struct {
	SessionID   string
	AlternateID string
	Cwd         string
	Title       string
	Model       string
	UpdatedAt   time.Time
	Messages    []provider.ImportedMessage
	BytesRead   int64
}

func (p *parsedTranscript) fillIdentity(sessionID, cwd, model string) {
	if sessionID != "" && p.SessionID == "" {
		p.SessionID = strings.TrimSpace(sessionID)
	}
	if cwd != "" && p.Cwd == "" {
		p.Cwd = strings.TrimSpace(cwd)
	}
	if model != "" && p.Model == "" {
		p.Model = strings.TrimSpace(model)
	}
}

type candidateFile struct {
	path    string
	modTime time.Time
}

func Scan(
	ctx context.Context,
	driver domain.ProviderDriverKind,
	rootDir string,
	cwdFilter string,
	budget Budget,
) ([]provider.NativeSessionInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	b := budget.normalized()
	scanCtx, cancel := withBudgetTimeout(ctx, b.Timeout)
	defer cancel()

	root := strings.TrimSpace(rootDir)
	if root == "" {
		return nil, nil
	}
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}

	candidates := discoverJSONLFiles(scanCtx, root, driver, b.MaxWalkEntries, b.MaxFiles)
	if len(candidates) == 0 {
		return nil, nil
	}

	gitRoots := newGitRootCache()
	filterCwd, filterGitRoot := normalizeFilter(scanCtx, gitRoots, cwdFilter)

	var (
		totalBytes int64
		seen       = make(map[string]struct{}, len(candidates))
		out        = make([]provider.NativeSessionInfo, 0, len(candidates))
	)
	for _, cand := range candidates {
		if scanCtx.Err() != nil {
			break
		}
		remaining := b.MaxTotalScanBytes - totalBytes
		if remaining <= 0 {
			break
		}
		fileLimit := min(b.MaxScanBytesFile, remaining)
		parsed, ok := parseForDriver(scanCtx, driver, cand.path, cand.modTime, fileLimit, b.MaxLineBytes, false)
		totalBytes += parsed.BytesRead
		if !ok || strings.TrimSpace(parsed.SessionID) == "" {
			continue
		}
		if _, dup := seen[parsed.SessionID]; dup {
			continue
		}
		seen[parsed.SessionID] = struct{}{}

		sessionCwd := normalizeSessionCwd(parsed.Cwd)
		sessionGitRoot := gitRoots.resolve(scanCtx, sessionCwd)
		if !matchesCwdFilter(sessionCwd, sessionGitRoot, filterCwd, filterGitRoot) {
			continue
		}

		updatedAt := ""
		if !parsed.UpdatedAt.IsZero() {
			updatedAt = parsed.UpdatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, provider.NativeSessionInfo{
			Driver:         driver,
			SessionID:      parsed.SessionID,
			Cwd:            sessionCwd,
			GitRoot:        sessionGitRoot,
			Title:          parsed.Title,
			UpdatedAt:      updatedAt,
			TranscriptPath: cand.path,
		})
	}

	slices.SortStableFunc(out, func(a, b provider.NativeSessionInfo) int {
		if c := cmp.Compare(b.UpdatedAt, a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	return out, nil
}

func ReadTranscript(
	ctx context.Context,
	driver domain.ProviderDriverKind,
	rootDir string,
	sessionID string,
	budget Budget,
) (provider.NativeSessionTranscript, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := strings.TrimSpace(sessionID)
	if target == "" {
		return provider.NativeSessionTranscript{}, fmt.Errorf("%w: empty session id", provider.ErrNativeSessionNotFound)
	}
	b := budget.normalized()
	readCtx, cancel := withBudgetTimeout(ctx, b.Timeout)
	defer cancel()

	if driver == domain.DriverPi {
		if cand, ok := directPiSessionFile(target); ok {
			return buildTranscriptResult(readCtx, driver, cand, b)
		}
	}

	root := strings.TrimSpace(rootDir)
	if root == "" {
		return provider.NativeSessionTranscript{}, fmt.Errorf("%w: %s", provider.ErrNativeSessionNotFound, target)
	}
	if _, err := os.Stat(root); err != nil {
		return provider.NativeSessionTranscript{}, fmt.Errorf("%w: %s", provider.ErrNativeSessionNotFound, target)
	}

	candidates := discoverJSONLFiles(readCtx, root, driver, b.MaxWalkEntries, b.MaxWalkEntries)
	for _, cand := range candidates {
		if readCtx.Err() != nil {
			return provider.NativeSessionTranscript{}, readCtx.Err()
		}
		if matchesCandidateQuick(driver, cand.path, target) {
			parsed, ok := parseForDriver(readCtx, driver, cand.path, cand.modTime, b.MaxImportBytes, b.MaxLineBytes, true)
			if ok && matchesParsedID(parsed, target) {
				return finishTranscriptResult(readCtx, cand.path, parsed), nil
			}
		}
	}

	var totalBytes int64
	for _, cand := range candidates {
		if readCtx.Err() != nil {
			return provider.NativeSessionTranscript{}, readCtx.Err()
		}
		remaining := b.MaxTotalScanBytes - totalBytes
		if remaining <= 0 {
			break
		}
		meta, ok := parseForDriver(readCtx, driver, cand.path, cand.modTime, min(b.MaxScanBytesFile, remaining), b.MaxLineBytes, false)
		totalBytes += meta.BytesRead
		if !ok || !matchesParsedID(meta, target) {
			continue
		}
		return buildTranscriptResult(readCtx, driver, cand, b)
	}

	return provider.NativeSessionTranscript{}, fmt.Errorf("%w: %s", provider.ErrNativeSessionNotFound, target)
}

func buildTranscriptResult(
	ctx context.Context,
	driver domain.ProviderDriverKind,
	cand candidateFile,
	b Budget,
) (provider.NativeSessionTranscript, error) {
	parsed, ok := parseForDriver(ctx, driver, cand.path, cand.modTime, b.MaxImportBytes, b.MaxLineBytes, true)
	if !ok || strings.TrimSpace(parsed.SessionID) == "" {
		return provider.NativeSessionTranscript{}, fmt.Errorf("%w: %s", provider.ErrNativeSessionNotFound, cand.path)
	}
	return finishTranscriptResult(ctx, cand.path, parsed), nil
}

func finishTranscriptResult(ctx context.Context, path string, parsed parsedTranscript) provider.NativeSessionTranscript {
	gitRoots := newGitRootCache()
	sessionCwd := normalizeSessionCwd(parsed.Cwd)
	sessionGitRoot := gitRoots.resolve(ctx, sessionCwd)
	updatedAt := ""
	if !parsed.UpdatedAt.IsZero() {
		updatedAt = parsed.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return provider.NativeSessionTranscript{
		SessionID:      parsed.SessionID,
		Cwd:            sessionCwd,
		GitRoot:        sessionGitRoot,
		Title:          parsed.Title,
		Model:          parsed.Model,
		UpdatedAt:      updatedAt,
		TranscriptPath: path,
		Fingerprint:    computeFingerprint(parsed.SessionID, parsed.Messages),
		Messages:       parsed.Messages,
	}
}

func directPiSessionFile(target string) (candidateFile, bool) {
	if !strings.HasSuffix(strings.ToLower(target), ".jsonl") {
		return candidateFile{}, false
	}
	expanded := provider.ExpandPath(target)
	info, err := os.Stat(expanded)
	if err != nil || info.IsDir() {
		return candidateFile{}, false
	}
	canon := expanded
	if resolved, err := checkpoint.CanonicalizePath(expanded); err == nil && resolved != "" {
		canon = resolved
	}
	return candidateFile{path: canon, modTime: info.ModTime().UTC()}, true
}

func matchesCandidateQuick(driver domain.ProviderDriverKind, path, target string) bool {
	if path == target {
		return true
	}
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, ".jsonl")
	if stem == target {
		return true
	}
	if driver == domain.DriverCodex && strings.HasSuffix(stem, target) {
		return true
	}
	if driver == domain.DriverPi {
		if canon, err := checkpoint.CanonicalizePath(target); err == nil && canon == path {
			return true
		}
		if strings.Contains(stem, target) {
			return true
		}
	}
	return false
}

func matchesParsedID(parsed parsedTranscript, target string) bool {
	if parsed.SessionID == target {
		return true
	}
	if parsed.AlternateID != "" && parsed.AlternateID == target {
		return true
	}
	if canon, err := checkpoint.CanonicalizePath(target); err == nil && canon != "" && parsed.SessionID == canon {
		return true
	}
	return false
}

func parseForDriver(
	ctx context.Context,
	driver domain.ProviderDriverKind,
	path string,
	modTime time.Time,
	maxBytes int64,
	maxLineBytes int,
	includeMessages bool,
) (parsedTranscript, bool) {
	switch driver {
	case domain.DriverClaude:
		return parseClaudeTranscript(ctx, path, modTime, maxBytes, maxLineBytes, includeMessages)
	case domain.DriverCodex:
		return parseCodexTranscript(ctx, path, modTime, maxBytes, maxLineBytes, includeMessages)
	case domain.DriverPi:
		return parsePiTranscript(ctx, path, modTime, maxBytes, maxLineBytes, includeMessages)
	default:
		return parsedTranscript{}, false
	}
}

func discoverJSONLFiles(
	ctx context.Context,
	root string,
	driver domain.ProviderDriverKind,
	maxWalkEntries int,
	maxFiles int,
) []candidateFile {
	var (
		walked int
		files  []candidateFile
	)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		walked++
		if walked > maxWalkEntries {
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".jsonl") {
			return nil
		}
		if driver == domain.DriverClaude && strings.HasPrefix(name, "agent-") {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		canonPath := path
		if resolved, cerr := checkpoint.CanonicalizePath(path); cerr == nil && resolved != "" {
			canonPath = resolved
		}
		files = append(files, candidateFile{
			path:    canonPath,
			modTime: info.ModTime().UTC(),
		})
		return nil
	})

	slices.SortStableFunc(files, func(a, b candidateFile) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}
	return files
}

func readJSONLLines(
	ctx context.Context,
	path string,
	maxBytes int64,
	maxLineBytes int,
	fn func(line []byte) bool,
) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return scanJSONLLines(ctx, f, maxBytes, maxLineBytes, fn)
}

func scanJSONLLines(
	ctx context.Context,
	r io.Reader,
	maxBytes int64,
	maxLineBytes int,
	fn func(line []byte) bool,
) (int64, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, maxBytes), 32*1024)
	var (
		totalRead int64
		buf       []byte
		oversized bool
	)
	for {
		if ctx.Err() != nil {
			return totalRead, ctx.Err()
		}
		chunk, isPrefix, readErr := reader.ReadLine()
		totalRead += int64(len(chunk))
		if len(chunk) > 0 || isPrefix {
			if !oversized {
				if len(buf)+len(chunk) > maxLineBytes {
					oversized = true
					buf = buf[:0]
				} else {
					buf = append(buf, chunk...)
				}
			}
			if !isPrefix {
				if !oversized && len(buf) > 0 {
					if !fn(buf) {
						return totalRead, nil
					}
				}
				buf = buf[:0]
				oversized = false
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if !oversized && len(buf) > 0 {
					_ = fn(buf)
				}
				return totalRead, nil
			}
			return totalRead, readErr
		}
	}
}

type gitRootCache struct {
	entries map[string]string
}

func newGitRootCache() *gitRootCache {
	return &gitRootCache{entries: make(map[string]string)}
}

func (c *gitRootCache) resolve(ctx context.Context, dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	if cached, ok := c.entries[trimmed]; ok {
		return cached
	}
	root := ""
	if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
		if mainRoot, err := checkpoint.MainRepoRoot(ctx, trimmed); err == nil && strings.TrimSpace(mainRoot) != "" {
			root = mainRoot
		}
	}
	c.entries[trimmed] = root
	return root
}

func normalizeSessionCwd(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if canon, err := checkpoint.CanonicalizePath(trimmed); err == nil && canon != "" {
		return canon
	}
	return filepath.Clean(trimmed)
}

func normalizeFilter(ctx context.Context, cache *gitRootCache, raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	canon := normalizeSessionCwd(trimmed)
	gitRoot := cache.resolve(ctx, canon)
	return canon, gitRoot
}

func matchesCwdFilter(sessionCwd, sessionGitRoot, filterCwd, filterGitRoot string) bool {
	if filterCwd == "" && filterGitRoot == "" {
		return true
	}
	if filterGitRoot != "" && sessionGitRoot != "" && sessionGitRoot == filterGitRoot {
		return true
	}
	if filterCwd != "" && sessionCwd != "" {
		if sessionCwd == filterCwd {
			return true
		}
		rel, err := filepath.Rel(filterCwd, sessionCwd)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	if filterCwd != "" && sessionGitRoot != "" && sessionGitRoot == filterCwd {
		return true
	}
	return false
}

func withBudgetTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func normalizeTitle(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	if utf8.RuneCountInString(collapsed) <= maxTitleRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return strings.TrimSpace(string(runes[:maxTitleRunes-1])) + "…"
}

func parseTimestamp(raw string, fallback time.Time) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
			return t.UTC()
		}
	}
	return fallback.UTC()
}

func parseEpochMillis(ms int64, fallback time.Time) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	return fallback.UTC()
}

func computeFingerprint(sessionID string, messages []provider.ImportedMessage) string {
	h := sha256.New()
	_, _ = io.WriteString(h, sessionID)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strconv.Itoa(len(messages)))
	for _, m := range messages {
		_, _ = io.WriteString(h, "\x1e")
		_, _ = io.WriteString(h, string(m.Role))
		_, _ = io.WriteString(h, "\x1f")
		_, _ = io.WriteString(h, m.Text)
	}
	return hex.EncodeToString(h.Sum(nil))
}
