package acp

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type customAgentDefinition struct {
	ID          string
	Name        string
	Description string
}

func discoverCustomAgents(source customAgentsSource, homeDir, workdir string) []customAgentDefinition {
	var dirs []string
	switch source {
	case customAgentsKiro:
		if ws := strings.TrimSpace(workdir); ws != "" {
			dirs = append(dirs, filepath.Join(ws, ".kiro", "agents"))
		}
		home := strings.TrimSpace(homeDir)
		if home == "" {
			if resolved, err := os.UserHomeDir(); err == nil {
				home = strings.TrimSpace(resolved)
			}
		}
		if home != "" {
			dirs = append(dirs, filepath.Join(home, ".kiro", "agents"))
		}
	case customAgentsCopilot:
		ws := strings.TrimSpace(workdir)
		if ws == "" {
			return nil
		}
		dirs = append(dirs, filepath.Join(ws, ".github", "agents"))
	default:
		return nil
	}

	var agents []customAgentDefinition
	seen := make(map[string]struct{})
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			def, ok := parseCustomAgentFile(source, filepath.Join(dir, name), name)
			if !ok || def.ID == "" {
				continue
			}
			if _, exists := seen[def.ID]; exists {
				continue
			}
			seen[def.ID] = struct{}{}
			agents = append(agents, def)
		}
	}
	if len(agents) == 0 {
		return nil
	}
	slices.SortFunc(agents, func(a, b customAgentDefinition) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return agents
}

func parseCustomAgentFile(source customAgentsSource, fullPath, fileName string) (customAgentDefinition, bool) {
	lower := strings.ToLower(fileName)
	switch {
	case strings.HasSuffix(lower, ".json") && source == customAgentsKiro:
		stem := strings.TrimSuffix(fileName, filepath.Ext(fileName))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return customAgentDefinition{}, false
		}
		var doc struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		_ = json.Unmarshal(data, &doc)
		id := cmp.Or(strings.TrimSpace(doc.ID), strings.TrimSpace(doc.Name), stem)
		return customAgentDefinition{
			ID:          id,
			Name:        cmp.Or(strings.TrimSpace(doc.Name), id),
			Description: strings.TrimSpace(doc.Description),
		}, true

	case strings.HasSuffix(lower, ".agent.md"):
		stem := fileName[:len(fileName)-len(".agent.md")]
		return parseMarkdownCustomAgent(fullPath, stem)

	case strings.HasSuffix(lower, ".md"):
		stem := strings.TrimSuffix(fileName, filepath.Ext(fileName))
		return parseMarkdownCustomAgent(fullPath, stem)

	default:
		return customAgentDefinition{}, false
	}
}

func parseMarkdownCustomAgent(fullPath, stem string) (customAgentDefinition, bool) {
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return customAgentDefinition{}, false
	}
	name, desc := parseFrontmatterFields(string(data))
	id := cmp.Or(strings.TrimSpace(stem), strings.TrimSpace(name))
	if id == "" {
		return customAgentDefinition{}, false
	}
	return customAgentDefinition{
		ID:          id,
		Name:        cmp.Or(strings.TrimSpace(name), id),
		Description: strings.TrimSpace(desc),
	}, true
}

func parseFrontmatterFields(content string) (name, description string) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return "", ""
	}
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			name = val
		case "description":
			description = val
		}
	}
	return name, description
}

func mergeCustomAgentConfigOption(opts []SessionConfigOption, agents []customAgentDefinition) []SessionConfigOption {
	if len(agents) == 0 {
		return opts
	}
	out := slices.Clone(opts)
	for i := range out {
		id := strings.ToLower(strings.TrimSpace(out[i].EffectiveID()))
		cat := strings.ToLower(strings.TrimSpace(out[i].Category))
		if id == "agent" || cat == "agent" {
			existingChoices := out[i].SelectChoices()
			seen := make(map[string]struct{}, len(existingChoices))
			for _, ch := range existingChoices {
				seen[ch.Value] = struct{}{}
			}
			for _, ag := range agents {
				if _, ok := seen[ag.ID]; ok {
					continue
				}
				var desc *string
				if ag.Description != "" {
					d := ag.Description
					desc = &d
				}
				existingChoices = append(existingChoices, SessionConfigSelectOption{
					Value:       ag.ID,
					Name:        ag.Name,
					Description: desc,
				})
			}
			if raw, err := json.Marshal(existingChoices); err == nil {
				out[i].Options = raw
			}
			return out
		}
	}

	choices := make([]SessionConfigSelectOption, 0, len(agents)+1)
	choices = append(choices, SessionConfigSelectOption{Value: DefaultModelSentinel, Name: "Default"})
	for _, ag := range agents {
		var desc *string
		if ag.Description != "" {
			d := ag.Description
			desc = &d
		}
		choices = append(choices, SessionConfigSelectOption{
			Value:       ag.ID,
			Name:        ag.Name,
			Description: desc,
		})
	}
	rawChoices, _ := json.Marshal(choices)
	rawCurrent, _ := json.Marshal(DefaultModelSentinel)
	return append(out, SessionConfigOption{
		ID:           "agent",
		Type:         "select",
		Name:         "Agent",
		Category:     "agent",
		CurrentValue: rawCurrent,
		Options:      rawChoices,
	})
}
