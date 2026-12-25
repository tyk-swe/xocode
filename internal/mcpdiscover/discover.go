package mcpdiscover

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
)

type Options struct {
	UserHomeDir   string
	WorkspaceRoot string
	ExistingNames map[string]bool
}

func Discover(opts Options) []domain.DiscoveredMCPServer {
	userHome := strings.TrimSpace(opts.UserHomeDir)
	if userHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			userHome = h
		}
	}
	workspace := strings.TrimSpace(opts.WorkspaceRoot)

	var out []domain.DiscoveredMCPServer
	seen := map[string]bool{}
	appendUnique := func(items []domain.DiscoveredMCPServer) {
		for _, item := range items {
			key := item.Source + "\x00" + item.SourcePath + "\x00" + item.RawName
			if seen[key] {
				continue
			}
			seen[key] = true
			item.AlreadyExists = opts.ExistingNames[item.Name]
			out = append(out, item)
		}
	}

	if userHome != "" {
		appendUnique(scanClaudeJSON(filepath.Join(userHome, ".claude.json"), workspace))
		appendUnique(scanCodexTOML(filepath.Join(userHome, ".codex", "config.toml")))
	}
	if workspace != "" {
		appendUnique(scanClaudeJSON(filepath.Join(workspace, ".claude.json"), workspace))
		appendUnique(scanClaudeJSON(filepath.Join(workspace, ".mcp.json"), ""))
		appendUnique(scanCodexTOML(filepath.Join(workspace, ".codex", "config.toml")))
	}

	slices.SortFunc(out, func(a, b domain.DiscoveredMCPServer) int {
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.SourcePath, b.SourcePath)
	})
	return out
}

type claudeServerEntry struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

type claudeProjectEntry struct {
	MCPServers map[string]claudeServerEntry `json:"mcpServers"`
}

type claudeConfigFile struct {
	MCPServers map[string]claudeServerEntry  `json:"mcpServers"`
	Projects   map[string]claudeProjectEntry `json:"projects"`
}

func scanClaudeJSON(path, workspaceRoot string) []domain.DiscoveredMCPServer {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var parsed claudeConfigFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	var results []domain.DiscoveredMCPServer
	collect := func(servers map[string]claudeServerEntry) {
		for _, rawName := range slices.Sorted(maps.Keys(servers)) {
			entry := servers[rawName]
			if item, ok := buildDiscovered("claude", path, rawName, entry.Type, entry.Command, entry.Args, entry.Env, entry.URL, entry.Headers); ok {
				results = append(results, item)
			}
		}
	}
	collect(parsed.MCPServers)
	if workspaceRoot != "" {
		cleanRoot := filepath.Clean(workspaceRoot)
		for projPath, proj := range parsed.Projects {
			if filepath.Clean(projPath) == cleanRoot {
				collect(proj.MCPServers)
			}
		}
	}
	return results
}

type codexServerEntry struct {
	Command     string            `toml:"command"`
	Args        []string          `toml:"args"`
	Env         map[string]string `toml:"env"`
	URL         string            `toml:"url"`
	HTTPHeaders map[string]string `toml:"http_headers"`
	Headers     map[string]string `toml:"headers"`
}

type codexConfigFile struct {
	MCPServers map[string]codexServerEntry `toml:"mcp_servers"`
}

func scanCodexTOML(path string) []domain.DiscoveredMCPServer {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var parsed codexConfigFile
	if _, err := toml.Decode(string(data), &parsed); err != nil {
		return nil
	}
	var results []domain.DiscoveredMCPServer
	for _, rawName := range slices.Sorted(maps.Keys(parsed.MCPServers)) {
		entry := parsed.MCPServers[rawName]
		headers := make(map[string]string, len(entry.HTTPHeaders)+len(entry.Headers))
		maps.Copy(headers, entry.Headers)
		maps.Copy(headers, entry.HTTPHeaders)
		if item, ok := buildDiscovered("codex", path, rawName, "", entry.Command, entry.Args, entry.Env, entry.URL, headers); ok {
			results = append(results, item)
		}
	}
	return results
}

func buildDiscovered(
	source, sourcePath, rawName, rawType, command string,
	args []string,
	env map[string]string,
	rawURL string,
	headers map[string]string,
) (domain.DiscoveredMCPServer, bool) {
	command = strings.TrimSpace(command)
	rawURL = strings.TrimSpace(rawURL)
	if command == "" && rawURL == "" {
		return domain.DiscoveredMCPServer{}, false
	}

	name, nameValid, nameErr := normalizeMCPServerName(rawName)
	tr := domain.MCPServerTransport{}
	secretValues := map[string]string{}
	var redacted []string

	if command != "" && (rawType == "" || rawType == "stdio") {
		tr.Type = "stdio"
		tr.Command = command
		tr.Args = slices.Clone(args)
		tr.Env, redacted = redactVars("env", env, secretValues)
	} else if rawURL != "" {
		tr.Type = "http"
		tr.URL = rawURL
		tr.Headers, redacted = redactVars("header", headers, secretValues)
	} else {
		return domain.DiscoveredMCPServer{}, false
	}

	if len(secretValues) == 0 {
		secretValues = nil
	}

	return domain.DiscoveredMCPServer{
		Source:         source,
		SourcePath:     sourcePath,
		RawName:        rawName,
		Name:           name,
		NameValid:      nameValid,
		NameError:      nameErr,
		Transport:      tr,
		RedactedFields: redacted,
		SecretValues:   secretValues,
	}, true
}

func redactVars(kind string, values map[string]string, secretValues map[string]string) ([]domain.MCPServerVariable, []string) {
	if len(values) == 0 {
		return nil, nil
	}
	vars := make([]domain.MCPServerVariable, 0, len(values))
	var redacted []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		v := values[k]
		isEnvRef := strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}")
		if !isEnvRef && v != "" && secrets.IsSensitiveKey(k) {
			vars = append(vars, domain.MCPServerVariable{
				Name:          k,
				Sensitive:     true,
				ValueRedacted: true,
			})
			secretValues[kind+":"+k] = v
			redacted = append(redacted, k)
			continue
		}
		vars = append(vars, domain.MCPServerVariable{
			Name:  k,
			Value: v,
		})
	}
	return vars, redacted
}

func normalizeMCPServerName(raw string) (string, bool, string) {
	if valid, err := domain.ValidateMCPServerName(raw); err == nil {
		return valid, true, ""
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	candidate := strings.Trim(b.String(), "-_")
	if candidate != "" && (candidate[0] < 'a' || candidate[0] > 'z') {
		candidate = "mcp-" + candidate
	}
	if len(candidate) > domain.MaxMCPServerNameChars {
		candidate = candidate[:domain.MaxMCPServerNameChars]
	}
	valid, err := domain.ValidateMCPServerName(candidate)
	if err != nil {
		return candidate, false, err.Error()
	}
	return valid, true, ""
}
