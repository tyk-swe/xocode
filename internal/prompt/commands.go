package prompt

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	maxSlashCommandBytes = 256 * 1024
	maxSlashCommandCount = 256
	maxSlashCommandDepth = 8
)

type SlashCommandScope string

const (
	SlashCommandScopeProject SlashCommandScope = "project"
	SlashCommandScopeUser    SlashCommandScope = "user"
)

type SlashCommand struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	ArgumentHint string            `json:"argumentHint,omitempty"`
	Model        string            `json:"model,omitempty"`
	Provider     string            `json:"provider,omitempty"`
	Mode         string            `json:"mode,omitempty"`
	Body         string            `json:"body"`
	Path         string            `json:"path"`
	Scope        SlashCommandScope `json:"scope"`
	ExpectsArgs  bool              `json:"expectsArgs,omitempty"`
}

type SlashCommandDiagnostic struct {
	Path    string `json:"path"`
	Command string `json:"command,omitempty"`
	Message string `json:"message"`
}

type SlashCommandCatalog struct {
	Commands    []SlashCommand           `json:"commands,omitempty"`
	Diagnostics []SlashCommandDiagnostic `json:"diagnostics,omitempty"`
}

type slashCommandFrontmatter struct {
	Description  string `yaml:"description"`
	ArgumentHint string `yaml:"argument-hint"`
	Model        string `yaml:"model"`
	Provider     string `yaml:"provider"`
	Mode         string `yaml:"mode"`
}

type slashCommandSource struct {
	dir   string
	scope SlashCommandScope
}

func slashCommandSources(root, home string) []slashCommandSource {
	var sources []slashCommandSource
	if root != "" {
		sources = append(sources,
			slashCommandSource{dir: filepath.Join(root, ".xocode", "commands"), scope: SlashCommandScopeProject},
			slashCommandSource{dir: filepath.Join(root, ".claude", "commands"), scope: SlashCommandScopeProject},
			slashCommandSource{dir: filepath.Join(root, ".opencode", "commands"), scope: SlashCommandScopeProject},
		)
	}
	if home != "" {
		sources = append(sources,
			slashCommandSource{dir: filepath.Join(home, ".xocode", "commands"), scope: SlashCommandScopeUser},
			slashCommandSource{dir: filepath.Join(home, ".claude", "commands"), scope: SlashCommandScopeUser},
			slashCommandSource{dir: filepath.Join(home, ".config", "opencode", "commands"), scope: SlashCommandScopeUser},
		)
	}
	return sources
}

func DiscoverSlashCommands(root, home string, isBuiltin func(string) bool) SlashCommandCatalog {
	var catalog SlashCommandCatalog
	seenNames := map[string]bool{}
	seenFiles := map[string]bool{}
	limitReached := false

	for _, src := range slashCommandSources(root, home) {
		if limitReached {
			break
		}
		realRoot, err := filepath.EvalSymlinks(src.dir)
		if err != nil {
			continue
		}
		info, err := os.Stat(realRoot)
		if err != nil || !info.IsDir() {
			continue
		}
		visitedDirs := map[string]bool{realRoot: true}
		walkSlashCommandDir(src.dir, nil, 0, src.scope, visitedDirs, seenFiles, seenNames, isBuiltin, &catalog, &limitReached)
	}

	return catalog
}

func walkSlashCommandDir(
	dir string,
	relParts []string,
	depth int,
	scope SlashCommandScope,
	visitedDirs map[string]bool,
	seenFiles map[string]bool,
	seenNames map[string]bool,
	isBuiltin func(string) bool,
	catalog *SlashCommandCatalog,
	limitReached *bool,
) {
	if *limitReached || depth > maxSlashCommandDepth {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for _, entry := range entries {
		if *limitReached {
			return
		}
		entryName := entry.Name()
		if strings.HasPrefix(entryName, ".") {
			continue
		}
		fullPath := filepath.Join(dir, entryName)
		realPath, err := filepath.EvalSymlinks(fullPath)
		if err != nil {
			continue
		}
		info, err := os.Stat(realPath)
		if err != nil {
			continue
		}
		if info.IsDir() {
			if visitedDirs[realPath] {
				continue
			}
			visitedDirs[realPath] = true
			walkSlashCommandDir(fullPath, append(slices.Clone(relParts), entryName), depth+1, scope, visitedDirs, seenFiles, seenNames, isBuiltin, catalog, limitReached)
			delete(visitedDirs, realPath)
			continue
		}
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(entryName), ".md") {
			continue
		}
		if seenFiles[realPath] {
			continue
		}
		seenFiles[realPath] = true

		stem := entryName[:len(entryName)-len(filepath.Ext(entryName))]
		nameParts := append(slices.Clone(relParts), stem)
		cmdName := strings.ToLower(strings.Join(nameParts, ":"))
		if stem == "" || !domain.IsSlashCommand("/"+cmdName) {
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("skipped %s: invalid slash command name %q", fullPath, cmdName),
			})
			continue
		}
		if isBuiltin != nil && isBuiltin(cmdName) {
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("skipped /%s (%s): shadows built-in command", cmdName, fullPath),
			})
			continue
		}
		if seenNames[cmdName] {
			continue
		}

		if info.Size() > maxSlashCommandBytes {
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("skipped /%s (%s): file exceeds %d byte limit", cmdName, fullPath, maxSlashCommandBytes),
			})
			continue
		}
		data, err := readBoundedFile(realPath, maxSlashCommandBytes)
		if err != nil {
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("skipped /%s (%s): %v", cmdName, fullPath, err),
			})
			continue
		}
		cmd, err := parseSlashCommandFile(cmdName, realPath, scope, string(data))
		if err != nil {
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("skipped /%s (%s): %v", cmdName, fullPath, err),
			})
			continue
		}
		if len(catalog.Commands) >= maxSlashCommandCount {
			*limitReached = true
			catalog.Diagnostics = append(catalog.Diagnostics, SlashCommandDiagnostic{
				Path:    fullPath,
				Command: cmdName,
				Message: fmt.Sprintf("custom slash command limit (%d) reached; remaining files skipped", maxSlashCommandCount),
			})
			return
		}
		seenNames[cmdName] = true
		catalog.Commands = append(catalog.Commands, cmd)
	}
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d byte limit", limit)
	}
	return data, nil
}

func parseSlashCommandFile(name, path string, scope SlashCommandScope, raw string) (SlashCommand, error) {
	content := strings.TrimPrefix(raw, "\xef\xbb\xbf")
	content = strings.ReplaceAll(content, "\r\n", "\n")

	var fm slashCommandFrontmatter
	body := content
	if afterOpen, ok := strings.CutPrefix(content, "---\n"); ok {
		metadata, rest, closed := splitFrontmatter(afterOpen)
		if !closed {
			return SlashCommand{}, fmt.Errorf("unclosed YAML frontmatter")
		}
		if err := yaml.Unmarshal([]byte(metadata), &fm); err != nil {
			return SlashCommand{}, fmt.Errorf("invalid YAML frontmatter: %w", err)
		}
		body = rest
	}

	body = strings.TrimSpace(body)
	if body == "" {
		return SlashCommand{}, fmt.Errorf("command template body is empty")
	}

	argHint := strings.TrimSpace(fm.ArgumentHint)
	return SlashCommand{
		Name:         name,
		Description:  strings.TrimSpace(fm.Description),
		ArgumentHint: argHint,
		Model:        strings.TrimSpace(fm.Model),
		Provider:     strings.TrimSpace(fm.Provider),
		Mode:         strings.TrimSpace(fm.Mode),
		Body:         body,
		Path:         path,
		Scope:        scope,
		ExpectsArgs:  argHint != "" || templateHasPlaceholders(body),
	}, nil
}

func splitFrontmatter(afterOpen string) (metadata, rest string, closed bool) {
	if rest, ok := strings.CutPrefix(afterOpen, "---\n"); ok {
		return "", rest, true
	}
	if afterOpen == "---" {
		return "", "", true
	}
	if metadata, rest, ok := strings.Cut(afterOpen, "\n---\n"); ok {
		return metadata, rest, true
	}
	if metadata, ok := strings.CutSuffix(afterOpen, "\n---"); ok {
		return metadata, "", true
	}
	return "", "", false
}

func ParseSlashInvocation(input string) (name, rawArgs string, ok bool) {
	trimmed := strings.TrimSpace(input)
	if !domain.IsSlashCommand(trimmed) {
		return "", "", false
	}
	body := trimmed[1:]
	idx := strings.IndexFunc(body, unicode.IsSpace)
	if idx < 0 {
		return strings.ToLower(body), "", true
	}
	return strings.ToLower(body[:idx]), strings.TrimSpace(body[idx:]), true
}

func ExpandSlashCommand(cmd SlashCommand, rawArgs string) string {
	trimmedArgs := strings.TrimSpace(rawArgs)
	positional := splitCommandArgs(trimmedArgs)
	expanded, usedPlaceholder := expandTemplatePlaceholders(cmd.Body, trimmedArgs, positional)
	if !usedPlaceholder && trimmedArgs != "" {
		return expanded + "\n\n" + trimmedArgs
	}
	return expanded
}

func templateHasPlaceholders(template string) bool {
	_, used := expandTemplatePlaceholders(template, "", nil)
	return used
}

func expandTemplatePlaceholders(template, rawArgs string, positional []string) (string, bool) {
	var b strings.Builder
	b.Grow(len(template))
	used := false

	for i := 0; i < len(template); {
		if template[i] != '$' {
			b.WriteByte(template[i])
			i++
			continue
		}
		if strings.HasPrefix(template[i+1:], "ARGUMENTS") {
			end := i + 1 + len("ARGUMENTS")
			if end == len(template) || !isIdentChar(template[end]) {
				b.WriteString(rawArgs)
				used = true
				i = end
				continue
			}
		}
		if i+1 < len(template) && template[i+1] >= '1' && template[i+1] <= '9' {
			end := i + 1
			for end < len(template) && template[end] >= '0' && template[end] <= '9' {
				end++
			}
			if end == len(template) || !isIdentChar(template[end]) {
				idx, err := strconv.Atoi(template[i+1 : end])
				if err == nil && idx >= 1 {
					if idx <= len(positional) {
						b.WriteString(positional[idx-1])
					}
					used = true
					i = end
					continue
				}
			}
		}
		b.WriteByte('$')
		i++
	}

	return b.String(), used
}

func isIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
}

func splitCommandArgs(raw string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(raw) && (raw[i+1] == '"' || raw[i+1] == '\\') {
				i++
				cur.WriteByte(raw[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch {
		case ch == '\'' || ch == '"':
			quote = ch
			inToken = true
		case unicode.IsSpace(rune(ch)):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}
