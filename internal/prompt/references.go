package prompt

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	maxFileLineRangeLines = 500
	maxDirectoryEntries   = 100
	binarySampleBytes     = 8192
)

func SkipDirectory(name string) bool {
	switch name {
	case ".git", "node_modules", "vendor", ".xocode", "dist", "build":
		return true
	}
	return false
}

var lineRangeSuffixPattern = regexp.MustCompile(`^[Ll]?(-?\d+)(?:-(?:[Ll]?(-?\d+))?)?$`)

type LineRange struct {
	Start int
	End   int
}

func ParseFileLineRange(raw string) (string, *LineRange, error) {
	idx := strings.LastIndexByte(raw, '#')
	if idx <= 0 {
		return raw, nil, nil
	}
	base, suffix := raw[:idx], raw[idx+1:]
	matches := lineRangeSuffixPattern.FindStringSubmatch(suffix)
	if matches == nil {
		return raw, nil, nil
	}
	start, err := strconv.Atoi(matches[1])
	if err != nil || start < 1 {
		return "", nil, fmt.Errorf("invalid line range %q: start line must be >= 1", suffix)
	}
	var end int
	switch {
	case matches[2] != "":
		parsedEnd, err := strconv.Atoi(matches[2])
		if err != nil || parsedEnd < 1 {
			return "", nil, fmt.Errorf("invalid line range %q: end line must be >= 1", suffix)
		}
		if parsedEnd < start {
			return "", nil, fmt.Errorf("invalid line range %q: end line %d is before start line %d", suffix, parsedEnd, start)
		}
		end = parsedEnd
	case strings.HasSuffix(suffix, "-"):
		end = 0
	default:
		end = start
	}
	return base, &LineRange{Start: start, End: end}, nil
}

func FormatFileLineRange(absPath string, r LineRange) (string, error) {
	if r.Start < 1 {
		return "", fmt.Errorf("invalid line range: start line must be >= 1")
	}
	if r.End != 0 && r.End < r.Start {
		return "", fmt.Errorf("invalid line range: end line %d is before start line %d", r.End, r.Start)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot read line range from %s", absPath)
	}
	file, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, binarySampleBytes)
	sample, err := reader.Peek(binarySampleBytes)
	if err != nil && err != io.EOF {
		return "", err
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return "", fmt.Errorf("cannot read line range from binary file %s", absPath)
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, domain.MaxFileAttachmentBytes)
	var body strings.Builder
	var line int
	for scanner.Scan() {
		line++
		if line < r.Start {
			continue
		}
		if bytes.IndexByte(scanner.Bytes(), 0) >= 0 {
			return "", fmt.Errorf("cannot read line range from binary file %s", absPath)
		}
		fmt.Fprintf(&body, "\n%d: %s", line, scanner.Bytes())
		if line == r.End || line-r.Start+1 == maxFileLineRangeLines {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if line < r.Start {
		return "", fmt.Errorf("line %d exceeds file length (%d lines) in %s", r.Start, line, absPath)
	}
	return fmt.Sprintf("File %s (lines %d-%d)%s", absPath, r.Start, line, body.String()), nil
}

func FormatDirectoryRef(absPath string) (string, error) {
	entries, err := os.ReadDir(absPath)
	if err != nil {
		return "", err
	}
	visible := make([]string, 0, min(len(entries), maxDirectoryEntries))
	total := 0
	for _, entry := range entries {
		if entry.IsDir() && SkipDirectory(entry.Name()) {
			continue
		}
		total++
		if len(visible) >= maxDirectoryEntries {
			continue
		}
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		visible = append(visible, name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Directory %s", absPath)
	for _, name := range visible {
		b.WriteByte('\n')
		b.WriteString(name)
	}
	if total > maxDirectoryEntries {
		fmt.Fprintf(&b, "\n... (%d more entries)", total-maxDirectoryEntries)
	}
	return b.String(), nil
}

type References struct {
	Files, Threads, Projects, Models, PRs, Skills, Expand, Quotes, Comments []string
}

func (r References) Empty() bool {
	return len(r.Files)+len(r.Threads)+len(r.Projects)+len(r.Models)+len(r.PRs)+len(r.Skills)+len(r.Expand)+len(r.Quotes)+len(r.Comments) == 0
}

type Suggestions struct {
	Target domain.WorkspaceTarget
	Token  string
}

type Choice struct {
	Label, Text string
	Editable    bool
}

func Quote(text string) string { return "> " + strings.ReplaceAll(text, "\n", "\n> ") }

func Thread(id domain.ThreadID, title string) string {
	return fmt.Sprintf("Thread %q (%s, use xo_thread_read for history)", title, id.Link())
}

func Project(p domain.Project) string {
	return fmt.Sprintf("Project %q (%s)", p.Title, p.WorkspaceRoot)
}

type Skill struct {
	Name, Path, Body string
}

func (s Skill) Reference() string { return fmt.Sprintf("Skill $%s (%s)", s.Name, s.Path) }

func Skills(root, home string, disabled []string) []Skill {
	var skills []Skill
	paths, names := map[string]bool{}, map[string]bool{}
	for _, base := range []string{root, home} {
		if base == "" {
			continue
		}
		for _, dir := range []string{".agents/skills", ".claude/skills", ".codex/skills", ".devin/skills", ".config/opencode/skills", ".opencode/skills", ".muse/skills"} {
			folder := filepath.Join(base, dir)
			entries, _ := os.ReadDir(folder)
			for _, entry := range entries {
				file := filepath.Join(folder, entry.Name(), "SKILL.md")
				path, err := filepath.EvalSymlinks(file)
				if err != nil || paths[path] {
					continue
				}
				paths[path] = true
				data, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				body := strings.ReplaceAll(string(data), "\r\n", "\n")
				var header struct {
					Name string `yaml:"name"`
				}
				if content, ok := strings.CutPrefix(body, "---\n"); ok {
					metadata, rest, closed := strings.Cut(content+"\n", "\n---\n")
					if !closed || yaml.Unmarshal([]byte(metadata), &header) != nil {
						continue
					}
					body = rest
				}
				name := cmp.Or(strings.TrimSpace(header.Name), entry.Name())
				if names[name] {
					continue
				}
				names[name] = true
				if slices.Contains(disabled, name) || slices.Contains(disabled, path) || slices.Contains(disabled, file) || slices.Contains(disabled, entry.Name()) {
					continue
				}
				skills = append(skills, Skill{Name: name, Path: path, Body: strings.TrimSpace(body)})
			}
		}
	}
	return skills
}
