package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	DefaultMaxInstructionBytes = 32 * 1024
	AgentsFileName             = "AGENTS.md"
	AgentsOverrideFileName     = "AGENTS.override.md"
	ClaudeFileName             = "CLAUDE.md"
)

var ErrInstructionsExist = errors.New("AGENTS.md already exists")

type InstructionKind string

const (
	InstructionKindGlobal         InstructionKind = "global"
	InstructionKindRepoInline     InstructionKind = "repo_inline"
	InstructionKindRepoGlob       InstructionKind = "repo_glob"
	InstructionKindAgentsMD       InstructionKind = "agents_md"
	InstructionKindAgentsOverride InstructionKind = "agents_override_md"
	InstructionKindClaudeMD       InstructionKind = "claude_md"
)

type InstructionSource struct {
	Tier    SettingTier     `json:"tier"`
	Kind    InstructionKind `json:"kind"`
	Label   string          `json:"label"`
	Path    string          `json:"path,omitempty"`
	Content string          `json:"-"`
	Bytes   int             `json:"bytes"`
}

type ResolvedInstructions struct {
	WorkspaceRoot string              `json:"workspaceRoot,omitempty"`
	Cwd           string              `json:"cwd,omitempty"`
	Sources       []InstructionSource `json:"sources,omitempty"`
	TotalBytes    int                 `json:"totalBytes"`
	IncludedBytes int                 `json:"includedBytes"`
	MaxBytes      int                 `json:"maxBytes"`
	Truncated     bool                `json:"truncated"`
}

type ResolveInstructionsInput struct {
	WorkspaceRoot      string
	Cwd                string
	GlobalInstructions string
	MaxBytes           int
}

func ResolveInstructions(input ResolveInstructionsInput) (ResolvedInstructions, error) {
	maxBytes := input.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxInstructionBytes
	}

	root, cwd := resolveRootAndCwd(input.WorkspaceRoot, input.Cwd)
	result := ResolvedInstructions{
		WorkspaceRoot: root,
		Cwd:           cwd,
		MaxBytes:      maxBytes,
	}

	if global := strings.TrimSpace(input.GlobalInstructions); global != "" {
		result.Sources = append(result.Sources, InstructionSource{
			Tier:    TierGlobal,
			Kind:    InstructionKindGlobal,
			Label:   "config.toml (custom_instructions)",
			Content: global,
			Bytes:   len(global),
		})
	}

	seenPaths := make(map[string]struct{})
	canonicalRoot := canonicalDir(root)

	if root != "" {
		repoCfg, _, found, err := LoadRepoConfig(root)
		if err != nil {
			return result, err
		}
		if found {
			if inline := strings.TrimSpace(repoCfg.Instructions.Inline); inline != "" {
				result.Sources = append(result.Sources, InstructionSource{
					Tier:    TierRepo,
					Kind:    InstructionKindRepoInline,
					Label:   RepoConfigFileName + " (instructions)",
					Path:    RepoConfigPath(root),
					Content: inline,
					Bytes:   len(inline),
				})
			}
			if len(repoCfg.Instructions.Globs) > 0 {
				matched, err := expandRepoInstructionGlobs(root, canonicalRoot, repoCfg.Instructions.Globs)
				if err != nil {
					return result, err
				}
				for _, match := range matched {
					if _, dup := seenPaths[match.realPath]; dup {
						continue
					}
					content, err := readTrimmedFile(match.realPath)
					if err != nil || content == "" {
						continue
					}
					seenPaths[match.realPath] = struct{}{}
					result.Sources = append(result.Sources, InstructionSource{
						Tier:    TierRepo,
						Kind:    InstructionKindRepoGlob,
						Label:   match.relPath,
						Path:    match.absPath,
						Content: content,
						Bytes:   len(content),
					})
				}
			}
		}
	}

	for _, dir := range directoryChain(root, cwd) {
		addHierarchicalFile(&result, seenPaths, root, canonicalRoot, dir)
	}

	for _, src := range result.Sources {
		result.TotalBytes += src.Bytes
	}
	if result.TotalBytes > maxBytes {
		result.IncludedBytes = maxBytes
		result.Truncated = true
	} else {
		result.IncludedBytes = result.TotalBytes
	}
	return result, nil
}

func addHierarchicalFile(result *ResolvedInstructions, seenPaths map[string]struct{}, root, canonicalRoot, dir string) {
	agentsPath := filepath.Join(dir, AgentsFileName)
	agentsAdded := false
	if src, realPath, ok := loadWorkspaceInstructionFile(root, canonicalRoot, agentsPath, InstructionKindAgentsMD); ok {
		agentsAdded = true
		if _, dup := seenPaths[realPath]; !dup {
			seenPaths[realPath] = struct{}{}
			result.Sources = append(result.Sources, src)
		}
	}

	if !agentsAdded {
		claudePath := filepath.Join(dir, ClaudeFileName)
		if src, realPath, ok := loadWorkspaceInstructionFile(root, canonicalRoot, claudePath, InstructionKindClaudeMD); ok {
			if _, dup := seenPaths[realPath]; !dup {
				seenPaths[realPath] = struct{}{}
				result.Sources = append(result.Sources, src)
			}
		}
	}

	overridePath := filepath.Join(dir, AgentsOverrideFileName)
	if src, realPath, ok := loadWorkspaceInstructionFile(root, canonicalRoot, overridePath, InstructionKindAgentsOverride); ok {
		if _, dup := seenPaths[realPath]; !dup {
			seenPaths[realPath] = struct{}{}
			result.Sources = append(result.Sources, src)
		}
	}
}

func loadWorkspaceInstructionFile(root, canonicalRoot, absPath string, kind InstructionKind) (InstructionSource, string, bool) {
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return InstructionSource{}, "", false
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return InstructionSource{}, "", false
	}
	if canonicalRoot != "" && !pathWithinRoot(canonicalRoot, realPath) {
		return InstructionSource{}, "", false
	}
	content, err := readTrimmedFile(realPath)
	if err != nil || content == "" {
		return InstructionSource{}, "", false
	}
	label := filepath.Base(absPath)
	if root != "" {
		if rel, err := filepath.Rel(root, absPath); err == nil && !strings.HasPrefix(rel, "..") {
			label = filepath.ToSlash(rel)
		}
	}
	return InstructionSource{
		Tier:    TierRepo,
		Kind:    kind,
		Label:   label,
		Path:    absPath,
		Content: content,
		Bytes:   len(content),
	}, realPath, true
}

type globMatch struct {
	absPath  string
	realPath string
	relPath  string
}

func validateRepoInstructionPaths(workspaceRoot string, instructions RepoInstructions) error {
	if len(instructions.Globs) == 0 || strings.TrimSpace(workspaceRoot) == "" {
		return nil
	}
	_, err := expandRepoInstructionGlobs(workspaceRoot, canonicalDir(workspaceRoot), instructions.Globs)
	return err
}

func expandRepoInstructionGlobs(root, canonicalRoot string, patterns []string) ([]globMatch, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	var matches []globMatch
	seen := make(map[string]struct{})
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		matchedPattern := ""
		for _, pattern := range patterns {
			if matchGlob(strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/"), relSlash) {
				matchedPattern = pattern
				break
			}
		}
		if matchedPattern == "" {
			return nil
		}
		realPath, err := filepath.EvalSymlinks(p)
		if err != nil {
			return fmt.Errorf("xocode.toml instructions pattern %q matched unreadable path %q: %w", matchedPattern, relSlash, err)
		}
		if canonicalRoot != "" && !pathWithinRoot(canonicalRoot, realPath) {
			return fmt.Errorf("xocode.toml instructions pattern %q matched symlink %q escaping the repository root", matchedPattern, relSlash)
		}
		info, err := os.Stat(realPath)
		if err != nil || info.IsDir() {
			return nil
		}
		if _, dup := seen[realPath]; dup {
			return nil
		}
		seen[realPath] = struct{}{}
		matches = append(matches, globMatch{
			absPath:  p,
			realPath: realPath,
			relPath:  relSlash,
		})
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	slices.SortFunc(matches, func(a, b globMatch) int {
		return cmp.Compare(a.relPath, b.relPath)
	})
	return matches, nil
}

func matchGlob(pattern, name string) bool {
	patSegs := strings.Split(path.Clean(pattern), "/")
	nameSegs := strings.Split(path.Clean(name), "/")
	return matchGlobSegments(patSegs, nameSegs)
}

func matchGlobSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if matchGlobSegments(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		name = name[1:]
	}
	return len(name) == 0
}

func resolveRootAndCwd(workspaceRoot, cwd string) (string, string) {
	root := cleanAbsDir(workspaceRoot)
	cur := cleanAbsDir(cwd)
	if root == "" && cur != "" {
		root = cmp.Or(findGitRoot(cur), cur)
	}
	if cur == "" {
		cur = root
	}
	if root != "" && cur != "" {
		cRoot := canonicalDir(root)
		cCur := canonicalDir(cur)
		if cRoot != "" && cCur != "" && !pathWithinRoot(cRoot, cCur) {
			root = cmp.Or(findGitRoot(cur), cur)
		}
	}
	return root, cur
}

func directoryChain(root, cwd string) []string {
	if root == "" && cwd == "" {
		return nil
	}
	if root == "" {
		return []string{cwd}
	}
	if cwd == "" || root == cwd {
		return []string{root}
	}
	rel, err := filepath.Rel(root, cwd)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return []string{root}
	}
	chain := []string{root}
	current := root
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		current = filepath.Join(current, seg)
		chain = append(chain, current)
	}
	return chain
}

func findGitRoot(dir string) string {
	current := dir
	for {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func cleanAbsDir(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(abs)
}

func canonicalDir(dir string) string {
	if dir == "" {
		return ""
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return filepath.Clean(real)
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func readTrimmedFile(p string) (string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

type ScaffoldResult struct {
	Path        string   `json:"path"`
	Overwritten bool     `json:"overwritten"`
	Detected    []string `json:"detected,omitempty"`
}

func ScaffoldProjectInstructions(dir string, force bool) (ScaffoldResult, error) {
	targetDir := cleanAbsDir(dir)
	if targetDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return ScaffoldResult{}, fmt.Errorf("resolve working directory: %w", err)
		}
		targetDir = cleanAbsDir(cwd)
	}
	info, err := os.Stat(targetDir)
	if err != nil {
		return ScaffoldResult{}, fmt.Errorf("inspect target directory %s: %w", targetDir, err)
	}
	if !info.IsDir() {
		return ScaffoldResult{}, fmt.Errorf("%s is not a directory", targetDir)
	}

	targetPath := filepath.Join(targetDir, AgentsFileName)
	existed := false
	if _, err := os.Stat(targetPath); err == nil {
		existed = true
		if !force {
			return ScaffoldResult{Path: targetPath}, fmt.Errorf("%w at %s (pass --force to overwrite)", ErrInstructionsExist, targetPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ScaffoldResult{}, fmt.Errorf("stat %s: %w", targetPath, err)
	}

	content, detected := generateStarterAgentsMD(targetDir)
	if err := os.WriteFile(targetPath, []byte(content), 0o644); err != nil {
		return ScaffoldResult{}, fmt.Errorf("write %s: %w", targetPath, err)
	}
	return ScaffoldResult{
		Path:        targetPath,
		Overwritten: existed,
		Detected:    detected,
	}, nil
}

func generateStarterAgentsMD(dir string) (string, []string) {
	name := filepath.Base(dir)
	var detected []string
	var commands []string

	hasFile := func(rel string) bool {
		_, err := os.Stat(filepath.Join(dir, rel))
		return err == nil
	}

	if hasFile("go.mod") {
		detected = append(detected, "Go")
		commands = append(commands,
			"- Format: `gofmt -l .`",
			"- Vet: `go vet ./...`",
			"- Test: `go test -race ./...`",
		)
	}
	if hasFile("package.json") {
		detected = append(detected, "Node.js")
		switch {
		case hasFile("pnpm-lock.yaml"):
			commands = append(commands, "- Install: `pnpm install`", "- Test: `pnpm test`")
		case hasFile("bun.lockb") || hasFile("bun.lock"):
			commands = append(commands, "- Install: `bun install`", "- Test: `bun test`")
		case hasFile("yarn.lock"):
			commands = append(commands, "- Install: `yarn install`", "- Test: `yarn test`")
		default:
			commands = append(commands, "- Install: `npm install`", "- Test: `npm test`")
		}
	}
	if hasFile("Cargo.toml") {
		detected = append(detected, "Rust")
		commands = append(commands, "- Check: `cargo check`", "- Test: `cargo test`")
	}
	if hasFile("pyproject.toml") || hasFile("requirements.txt") {
		detected = append(detected, "Python")
		commands = append(commands, "- Test: `pytest`")
	}
	if hasFile("Makefile") {
		detected = append(detected, "Makefile")
		commands = append(commands, "- Inspect targets in `Makefile` before running custom build steps")
	}

	var topDirs []string
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			if entry.Name() == "node_modules" || entry.Name() == "vendor" || entry.Name() == "target" {
				continue
			}
			topDirs = append(topDirs, entry.Name())
		}
	}
	slices.Sort(topDirs)
	if len(topDirs) > 12 {
		topDirs = topDirs[:12]
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", name)
	b.WriteString("Repository instructions for coding agents working in this workspace.\n")

	if len(detected) > 0 {
		fmt.Fprintf(&b, "\n## Stack\n\nDetected: %s.\n", strings.Join(detected, ", "))
	}

	if len(topDirs) > 0 {
		b.WriteString("\n## Repository Layout\n\n")
		for _, d := range topDirs {
			fmt.Fprintf(&b, "- `%s/`\n", d)
		}
	}

	b.WriteString("\n## Build and Test\n\n")
	if len(commands) > 0 {
		for _, c := range commands {
			b.WriteString(c + "\n")
		}
	} else {
		b.WriteString("- Document build, lint, and test commands for this repository here.\n")
	}

	b.WriteString("\n## Conventions\n\n")
	b.WriteString("- Keep changes focused and add tests for behavioral changes.\n")
	b.WriteString("- Run the build and test commands above before finishing.\n")
	return b.String(), detected
}
