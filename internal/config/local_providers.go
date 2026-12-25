package config

import (
	"cmp"
	"maps"
	"os"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type LocalProviders map[domain.ProviderInstanceID]ProviderInstanceConfig

func localProviderPresets() LocalProviders {
	return LocalProviders{
		"antigravity-acp":    {Driver: domain.DriverAntigravity, DisplayName: "Antigravity", Command: "agy", Args: []string{"acp", "--process-per-session"}},
		"cursor":             {Driver: domain.DriverACP, DisplayName: "Cursor", Command: "cursor-agent", Args: []string{"acp"}},
		"fx":                 {Driver: domain.DriverFx, DisplayName: "fx", Command: "fx", Args: []string{"acp"}},
		"gemini":             {Driver: domain.DriverACP, DisplayName: "Gemini CLI", Command: "gemini", Args: []string{"--acp"}},
		"github-copilot-cli": {Driver: domain.DriverCopilot, DisplayName: "GitHub Copilot", Command: "copilot", Args: []string{"--acp"}},
		"grok-build":         {Driver: domain.DriverACP, DisplayName: "Grok Build", Command: "grok", Args: []string{"agent", "stdio"}},
		"kiro":               {Driver: domain.DriverKiro, DisplayName: "Kiro CLI", Command: "kiro-cli", Args: []string{"acp"}},
		"muse-code":          {Driver: domain.DriverACP, DisplayName: "Muse Code", Command: "muse", Args: []string{"acp"}, Env: map[string]string{"MUSE_EXPERIMENTAL_ACP": "on"}},
		"opencode":           {Driver: domain.DriverOpenCode, DisplayName: "OpenCode", Command: "opencode", Args: []string{"acp"}},
		"pi-acp":             {Driver: domain.DriverPi, DisplayName: "Pi", Command: "pi-acp"},
	}
}

func ACPDriver(id domain.ProviderInstanceID) domain.ProviderDriverKind {
	return cmp.Or(localProviderPresets()[id].Driver, domain.DriverACP)
}

func (c Config) ProviderForEdit(id domain.ProviderInstanceID) (ProviderInstanceConfig, bool) {
	if p, ok := c.Providers[id]; ok {
		return p, true
	}
	preset, ok := localProviderPresets()[id]
	return preset, ok
}

func executable(command string) os.FileInfo {
	path, err := provider.ResolveExecutable(command)
	if err != nil {
		return nil
	}
	info, _ := os.Stat(path)
	return info
}

func (c Config) DiscoverLocalProviders() LocalProviders {
	var configured []os.FileInfo
	for _, p := range c.Providers {
		if p.Driver.SpeaksACP() {
			configured = append(configured, executable(p.Command))
		}
	}
	providers := localProviderPresets()
	maps.DeleteFunc(providers, func(id domain.ProviderInstanceID, p ProviderInstanceConfig) bool {
		if _, exists := c.Providers[id]; exists {
			return true
		}
		file := executable(p.Command)
		if file == nil || slices.ContainsFunc(configured, func(other os.FileInfo) bool { return os.SameFile(file, other) }) {
			return true
		}
		return p.Driver == domain.DriverPi && executable("pi") == nil
	})
	return providers
}

func (c Config) WithLocalProviders(providers LocalProviders) Config {
	if len(providers) == 0 {
		return c
	}
	out := c
	out.Providers = maps.Clone(providers)
	maps.Copy(out.Providers, c.Providers)
	return out
}
