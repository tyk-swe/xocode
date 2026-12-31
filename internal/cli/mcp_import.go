package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	mcpImportClaude = "claude"
	mcpImportCodex  = "codex"
	mcpImportAll    = "all"
)

var mcpImportSecretPattern = regexp.MustCompile(`(?i)(?:api[-_]?key|token|secret|passw(?:or)?d|authorization|credential|cookie)[a-z0-9_-]*\s*[=:]\s*\S|^-[a-z0-9_-]*(?:api[-_]?key|token|secret|passw(?:or)?d|authorization|credential|cookie)[a-z0-9_-]*$|[?&]key=|://[^/\s:@]*:[^/\s@]+@`)

type mcpImportEntry struct {
	Type              string            `json:"type"`
	Command           string            `json:"command" toml:"command"`
	Args              []string          `json:"args" toml:"args"`
	Env               map[string]string `json:"env" toml:"env"`
	URL               string            `json:"url" toml:"url"`
	Headers           map[string]string `json:"headers"`
	HTTPHeaders       map[string]string `toml:"http_headers"`
	Enabled           *bool             `toml:"enabled"`
	Cwd               string            `json:"cwd" toml:"cwd"`
	EnvVars           []any             `toml:"env_vars"`
	BearerTokenEnvVar string            `toml:"bearer_token_env_var"`
	EnvHTTPHeaders    map[string]string `toml:"env_http_headers"`
}

type mcpImportFile struct {
	Claude map[string]mcpImportEntry `json:"mcpServers" toml:"-"`
	Codex  map[string]mcpImportEntry `json:"-" toml:"mcp_servers"`
}

type mcpImportCandidate struct {
	name   string
	source string
	entry  mcpImportEntry
}

type mcpImportServer struct {
	Name      string                    `json:"name"`
	Source    string                    `json:"source"`
	Enabled   *bool                     `json:"enabled,omitempty"`
	Transport domain.MCPServerTransport `json:"transport"`
}

type mcpImportSkip struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Reason string `json:"reason"`
	Manual bool   `json:"manual"`
}

type mcpImportResult struct {
	DryRun   bool              `json:"dryRun"`
	Imported []mcpImportServer `json:"imported"`
	Skipped  []mcpImportSkip   `json:"skipped"`
}

func mcpImportSources(from, projectRoot string, providers map[domain.ProviderInstanceID]config.ProviderInstanceConfig) [][]string {
	var sources [][]string
	if from != mcpImportCodex {
		if projectRoot != "" {
			sources = append(sources, []string{filepath.Join(projectRoot, ".mcp.json")})
		} else {
			var user []string
			if dir := provider.ExpandPath(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
				user = append(user, filepath.Join(dir, ".claude.json"))
			}
			sources = append(sources, append(user, provider.ExpandPath("~/.claude.json")))
			for _, id := range slices.Sorted(maps.Keys(providers)) {
				inst := providers[id]
				if inst.Driver != domain.DriverClaude {
					continue
				}
				if dir := provider.ExpandPath(inst.ConfigDir); dir != "" {
					sources = append(sources, []string{filepath.Join(dir, ".claude.json")})
				}
			}
		}
	}
	if from != mcpImportClaude {
		var user []string
		if dir := provider.ExpandPath(os.Getenv("CODEX_HOME")); dir != "" {
			user = append(user, filepath.Join(dir, "config.toml"))
		}
		sources = append(sources, append(user, provider.ExpandPath("~/.codex/config.toml")))
	}
	return sources
}

func readMCPImportSources(sources [][]string) ([]mcpImportCandidate, error) {
	var out []mcpImportCandidate
	read := make(map[string]bool, len(sources))
	for _, fallbacks := range sources {
		for _, path := range fallbacks {
			if read[path] {
				break
			}
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read MCP config: %w", err)
			}
			read[path] = true
			var file mcpImportFile
			servers := &file.Claude
			if filepath.Ext(path) == ".toml" {
				servers = &file.Codex
				err = toml.Unmarshal(data, &file)
			} else {
				err = json.Unmarshal(data, &file)
			}
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			for _, name := range slices.Sorted(maps.Keys(*servers)) {
				out = append(out, mcpImportCandidate{name: name, source: path, entry: (*servers)[name]})
			}
			break
		}
	}
	return out, nil
}

func planMCPImport(candidates []mcpImportCandidate, existing []domain.MCPServerView) mcpImportResult {
	taken := make(map[string]bool, len(existing)+len(candidates))
	for _, srv := range existing {
		taken[srv.Name] = true
	}
	plan := mcpImportResult{Imported: []mcpImportServer{}, Skipped: []mcpImportSkip{}}
	for _, c := range candidates {
		skip := func(reason string, manual bool) {
			plan.Skipped = append(plan.Skipped, mcpImportSkip{Name: c.name, Source: c.source, Reason: reason, Manual: manual})
		}
		name, err := domain.ValidateMCPServerName(c.name)
		if err != nil {
			skip(err.Error(), true)
			continue
		}
		if taken[name] {
			skip("a server with this name already exists", false)
			continue
		}
		transport, err := mcpImportTransport(c.entry)
		if err != nil {
			skip(err.Error(), true)
			continue
		}
		taken[name] = true
		plan.Imported = append(plan.Imported, mcpImportServer{Name: name, Source: c.source, Enabled: c.entry.Enabled, Transport: transport})
	}
	return plan
}

func mcpImportTransport(e mcpImportEntry) (domain.MCPServerTransport, error) {
	var none domain.MCPServerTransport
	switch {
	case e.Cwd != "":
		return none, errors.New("sets a working directory, which xocode does not support")
	case len(e.EnvVars) > 0 || e.BearerTokenEnvVar != "" || len(e.EnvHTTPHeaders) > 0:
		return none, errors.New("reads credentials from host environment variables")
	}

	kind := strings.ToLower(e.Type)
	if kind == "" {
		kind = "stdio"
		if e.URL != "" {
			kind = "http"
		}
	}
	headers := e.Headers
	if headers == nil {
		headers = e.HTTPHeaders
	}

	var tr domain.MCPServerTransport
	var literals []string
	switch kind {
	case "stdio":
		tr = domain.MCPServerTransport{Type: "stdio", Command: e.Command, Args: e.Args, Env: mcpImportVars(e.Env)}
		literals = append([]string{e.Command}, e.Args...)
	case "http", "sse", "streamable-http":
		tr = domain.MCPServerTransport{Type: "http", URL: e.URL, Headers: mcpImportVars(headers)}
		literals = []string{e.URL}
	default:
		return none, fmt.Errorf("unsupported transport type %q", e.Type)
	}

	expands := func(s string) bool { return strings.Contains(s, "${") }
	expandsVar := func(v domain.MCPServerVariable) bool { return expands(v.Value) }
	if slices.ContainsFunc(literals, expands) || slices.ContainsFunc(tr.Env, expandsVar) || slices.ContainsFunc(tr.Headers, expandsVar) {
		return none, errors.New("uses ${VAR} expansion, which xocode does not perform")
	}
	if slices.ContainsFunc(literals, func(s string) bool {
		return mcpImportSecretPattern.MatchString(s) || len(secrets.Detect(s)) > 0
	}) {
		return none, errors.New("appears to carry a credential in its command, arguments, or URL, which would be saved as plain text")
	}
	return domain.ValidateMCPServerTransport(tr)
}

func mcpImportVars(values map[string]string) []domain.MCPServerVariable {
	if len(values) == 0 {
		return nil
	}
	out := make([]domain.MCPServerVariable, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		out = append(out, domain.MCPServerVariable{Name: name, Value: values[name], Sensitive: values[name] != ""})
	}
	return out
}
