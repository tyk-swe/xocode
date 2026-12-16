package prompt

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/tyk-swe/xocode/internal/domain"
)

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
