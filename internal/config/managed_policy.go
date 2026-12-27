package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/tyk-swe/xocode/internal/domain"
)

const ManagedPolicyFileName = "managed-policy.toml"

var ErrPolicyViolation = errors.New("managed policy violation")

var (
	managedPolicyPathMu       sync.RWMutex
	managedPolicyPathOverride string
)

func ManagedPolicyPath() string {
	managedPolicyPathMu.RLock()
	override := managedPolicyPathOverride
	managedPolicyPathMu.RUnlock()
	if override != "" {
		return override
	}
	return defaultManagedPolicyPath(runtime.GOOS, os.Getenv)
}

func defaultManagedPolicyPath(goos string, getenv func(string) string) string {
	if goos == "windows" {
		if programData := strings.TrimSpace(getenv("ProgramData")); programData != "" {
			return filepath.Join(programData, "xocode", ManagedPolicyFileName)
		}
		return filepath.Join(`C:\ProgramData`, "xocode", ManagedPolicyFileName)
	}
	return filepath.Join("/etc/xocode", ManagedPolicyFileName)
}

func SetManagedPolicyPathForTest(path string) func() {
	managedPolicyPathMu.Lock()
	prev := managedPolicyPathOverride
	managedPolicyPathOverride = path
	managedPolicyPathMu.Unlock()
	return func() {
		managedPolicyPathMu.Lock()
		managedPolicyPathOverride = prev
		managedPolicyPathMu.Unlock()
	}
}

type ManagedServerPolicy struct {
	AllowRemote  *bool `toml:"allow_remote" json:"allowRemote,omitempty"`
	AllowPairing *bool `toml:"allow_pairing" json:"allowPairing,omitempty"`
}

type ManagedMCPPolicy struct {
	AllowExternal *bool `toml:"allow_external" json:"allowExternal,omitempty"`
}

type ManagedProviderPolicy struct {
	Driver        domain.ProviderDriverKind `toml:"driver" json:"driver,omitempty"`
	Enabled       *bool                     `toml:"enabled" json:"enabled,omitempty"`
	Command       *string                   `toml:"command" json:"command,omitempty"`
	Args          *[]string                 `toml:"args" json:"args,omitempty"`
	Env           map[string]string         `toml:"env" json:"-"`
	LockedEnvKeys []string                  `toml:"-" json:"lockedEnvKeys,omitempty"`
}

type ManagedPolicyDocument struct {
	MaxRuntimeMode domain.RuntimeMode                                  `toml:"max_runtime_mode"`
	AllowedDrivers *[]domain.ProviderDriverKind                        `toml:"allowed_drivers"`
	Server         ManagedServerPolicy                                 `toml:"server"`
	MCP            ManagedMCPPolicy                                    `toml:"mcp"`
	Providers      map[domain.ProviderInstanceID]ManagedProviderPolicy `toml:"providers"`
}

type ManagedPolicyState struct {
	Active           bool                                                `json:"active"`
	Source           string                                              `json:"source,omitempty"`
	MaxRuntimeMode   domain.RuntimeMode                                  `json:"maxRuntimeMode,omitempty"`
	AllowedDrivers   []domain.ProviderDriverKind                         `json:"allowedDrivers,omitempty"`
	AllowRemote      *bool                                               `json:"allowRemote,omitempty"`
	AllowPairing     *bool                                               `json:"allowPairing,omitempty"`
	AllowExternalMCP *bool                                               `json:"allowExternalMcp,omitempty"`
	Providers        map[domain.ProviderInstanceID]ManagedProviderPolicy `json:"providers,omitempty"`
	LockedFields     []string                                            `json:"lockedFields,omitempty"`
}

func (p ManagedPolicyState) Clone() ManagedPolicyState {
	out := ManagedPolicyState{
		Active:           p.Active,
		Source:           p.Source,
		MaxRuntimeMode:   p.MaxRuntimeMode,
		AllowedDrivers:   slices.Clone(p.AllowedDrivers),
		AllowRemote:      clonePtr(p.AllowRemote),
		AllowPairing:     clonePtr(p.AllowPairing),
		AllowExternalMCP: clonePtr(p.AllowExternalMCP),
		LockedFields:     slices.Clone(p.LockedFields),
	}
	if len(p.Providers) > 0 {
		out.Providers = make(map[domain.ProviderInstanceID]ManagedProviderPolicy, len(p.Providers))
		for id, prov := range p.Providers {
			cp := ManagedProviderPolicy{
				Driver:        prov.Driver,
				Enabled:       clonePtr(prov.Enabled),
				Command:       clonePtr(prov.Command),
				Env:           maps.Clone(prov.Env),
				LockedEnvKeys: slices.Clone(prov.LockedEnvKeys),
			}
			if prov.Args != nil {
				args := slices.Clone(*prov.Args)
				cp.Args = &args
			}
			out.Providers[id] = cp
		}
	}
	return out
}

func (p ManagedPolicyState) IsFieldLocked(path string) bool {
	if !p.Active || len(p.LockedFields) == 0 {
		return false
	}
	target := strings.TrimSpace(path)
	if target == "" {
		return false
	}
	return slices.Contains(p.LockedFields, target)
}

func (p ManagedPolicyState) AllowsDriver(driver domain.ProviderDriverKind) bool {
	if !p.Active || len(p.AllowedDrivers) == 0 {
		return true
	}
	return slices.Contains(p.AllowedDrivers, driver)
}

func (p ManagedPolicyState) AllowsRuntimeMode(mode domain.RuntimeMode) bool {
	if !p.Active || p.MaxRuntimeMode == "" {
		return true
	}
	return !domain.IsRuntimeModeAbove(mode, p.MaxRuntimeMode)
}

func (p ManagedPolicyState) AllowsRemoteServer() bool {
	return !p.Active || p.AllowRemote == nil || *p.AllowRemote
}

func (p ManagedPolicyState) AllowsPairing() bool {
	return !p.Active || p.AllowPairing == nil || *p.AllowPairing
}

func (p ManagedPolicyState) AllowsExternalMCP() bool {
	return !p.Active || p.AllowExternalMCP == nil || *p.AllowExternalMCP
}

func LoadManagedPolicy() (ManagedPolicyState, error) {
	return loadManagedPolicyFromPath(ManagedPolicyPath())
}

func loadManagedPolicyFromPath(path string) (ManagedPolicyState, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ManagedPolicyState{Source: path}, nil
		}
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: %w", path, err)
	}
	if info.IsDir() {
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: path is a directory", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: %w", path, err)
	}
	return ParseManagedPolicy(path, data)
}

func ValidateManagedPolicyFile(path string) (ManagedPolicyState, error) {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return ManagedPolicyState{}, fmt.Errorf("managed policy path is required")
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: %w", cleaned, err)
	}
	if info.IsDir() {
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: path is a directory", cleaned)
	}
	data, err := os.ReadFile(cleaned)
	if err != nil {
		return ManagedPolicyState{}, fmt.Errorf("read managed policy %s: %w", cleaned, err)
	}
	return ParseManagedPolicy(cleaned, data)
}

func ParseManagedPolicy(source string, data []byte) (ManagedPolicyState, error) {
	var doc ManagedPolicyDocument
	md, err := toml.Decode(string(data), &doc)
	if err != nil {
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) {
			return ManagedPolicyState{}, fmt.Errorf("parse managed policy %s (line %d): %s", source, parseErr.Position.Line, parseErr.Message)
		}
		return ManagedPolicyState{}, fmt.Errorf("parse managed policy %s: %w", source, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		slices.Sort(keys)
		return ManagedPolicyState{}, fmt.Errorf("parse managed policy %s: unknown policy keys: %s", source, strings.Join(keys, ", "))
	}

	state := ManagedPolicyState{
		Active:           true,
		Source:           source,
		AllowRemote:      clonePtr(doc.Server.AllowRemote),
		AllowPairing:     clonePtr(doc.Server.AllowPairing),
		AllowExternalMCP: clonePtr(doc.MCP.AllowExternal),
	}

	if rawMode := strings.TrimSpace(string(doc.MaxRuntimeMode)); rawMode != "" {
		mode := domain.RuntimeMode(rawMode)
		if !domain.ValidRuntimeMode(mode) {
			return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: max_runtime_mode %q is not valid (expected %s)", source, rawMode, domain.ValidRuntimeModesDescription())
		}
		state.MaxRuntimeMode = mode
	}

	if doc.AllowedDrivers != nil {
		if len(*doc.AllowedDrivers) == 0 {
			return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: allowed_drivers must not be empty", source)
		}
		seen := make(map[domain.ProviderDriverKind]struct{}, len(*doc.AllowedDrivers))
		drivers := make([]domain.ProviderDriverKind, 0, len(*doc.AllowedDrivers))
		for _, raw := range *doc.AllowedDrivers {
			d := domain.ProviderDriverKind(strings.TrimSpace(string(raw)))
			if !ValidDriver(d) {
				return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: allowed_drivers contains unsupported driver %q", source, raw)
			}
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			drivers = append(drivers, d)
		}
		slices.Sort(drivers)
		state.AllowedDrivers = drivers
	}

	if len(doc.Providers) > 0 {
		state.Providers = make(map[domain.ProviderInstanceID]ManagedProviderPolicy, len(doc.Providers))
		for _, id := range slices.Sorted(maps.Keys(doc.Providers)) {
			if strings.TrimSpace(string(id)) == "" {
				return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: provider id must not be empty", source)
			}
			raw := doc.Providers[id]
			prov := ManagedProviderPolicy{
				Driver:  domain.ProviderDriverKind(strings.TrimSpace(string(raw.Driver))),
				Enabled: clonePtr(raw.Enabled),
			}
			if prov.Driver != "" {
				if !ValidDriver(prov.Driver) {
					return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: providers.%s.driver %q is unsupported", source, id, prov.Driver)
				}
				if !state.AllowsDriver(prov.Driver) {
					return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: providers.%s.driver %q is excluded by allowed_drivers", source, id, prov.Driver)
				}
			}
			if raw.Command != nil {
				cmd := strings.TrimSpace(*raw.Command)
				if cmd == "" {
					return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: providers.%s.command must not be empty", source, id)
				}
				prov.Command = &cmd
			}
			if raw.Args != nil {
				args := slices.Clone(*raw.Args)
				prov.Args = &args
			}
			if len(raw.Env) > 0 {
				prov.Env = make(map[string]string, len(raw.Env))
				envKeys := make([]string, 0, len(raw.Env))
				for k, v := range raw.Env {
					if strings.TrimSpace(k) == "" {
						return ManagedPolicyState{}, fmt.Errorf("invalid managed policy %s: providers.%s.env key must not be empty", source, id)
					}
					prov.Env[k] = v
					envKeys = append(envKeys, k)
				}
				slices.Sort(envKeys)
				prov.LockedEnvKeys = envKeys
			}
			state.Providers[id] = prov
		}
	}

	state.LockedFields = computePolicyLockedFields(state, nil)
	return state, nil
}

func computePolicyLockedFields(p ManagedPolicyState, providers map[domain.ProviderInstanceID]ProviderInstanceConfig) []string {
	if !p.Active {
		return nil
	}
	locked := make(map[string]struct{})
	if p.MaxRuntimeMode != "" {
		locked["defaults.runtime_mode"] = struct{}{}
	}
	if len(p.AllowedDrivers) > 0 {
		locked["providers.allowed_drivers"] = struct{}{}
		for id, inst := range providers {
			if !p.AllowsDriver(inst.Driver) {
				locked[fmt.Sprintf("providers.%s.enabled", id)] = struct{}{}
			}
		}
	}
	if !p.AllowsRemoteServer() {
		locked["server.host"] = struct{}{}
		locked["server.tailscale_serve"] = struct{}{}
	}
	if !p.AllowsPairing() {
		locked["pairing_tokens"] = struct{}{}
	}
	if !p.AllowsExternalMCP() {
		locked["mcp.bind_address"] = struct{}{}
		locked["mcp.port"] = struct{}{}
		locked["mcp.allow_local_webhooks"] = struct{}{}
	}
	for id, prov := range p.Providers {
		if prov.Driver != "" {
			locked[fmt.Sprintf("providers.%s.driver", id)] = struct{}{}
		}
		if prov.Enabled != nil {
			locked[fmt.Sprintf("providers.%s.enabled", id)] = struct{}{}
		}
		if prov.Command != nil {
			locked[fmt.Sprintf("providers.%s.command", id)] = struct{}{}
		}
		if prov.Args != nil {
			locked[fmt.Sprintf("providers.%s.args", id)] = struct{}{}
		}
		for _, k := range prov.LockedEnvKeys {
			locked[fmt.Sprintf("providers.%s.env.%s", id, k)] = struct{}{}
		}
	}
	out := make([]string, 0, len(locked))
	for k := range locked {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (p ManagedPolicyState) Apply(cfg Config) Config {
	out := cfg.Clone()
	if !p.Active {
		out.ManagedPolicy = p.Clone()
		return out
	}

	if p.MaxRuntimeMode != "" {
		if out.Defaults.RuntimeMode == "" || domain.IsRuntimeModeAbove(out.Defaults.RuntimeMode, p.MaxRuntimeMode) {
			out.Defaults.RuntimeMode = p.MaxRuntimeMode
		}
	}

	if out.Providers == nil {
		out.Providers = make(map[domain.ProviderInstanceID]ProviderInstanceConfig)
	}
	for id, inst := range out.Providers {
		if !p.AllowsDriver(inst.Driver) {
			disabled := false
			inst.Enabled = &disabled
			out.Providers[id] = inst
		}
	}

	for id, lock := range p.Providers {
		inst, exists := out.Providers[id]
		if !exists {
			if preset, ok := localProviderPresets()[id]; ok {
				inst = preset
			}
			inst.DisplayName = cmp.Or(inst.DisplayName, string(id))
		}
		if lock.Driver != "" {
			inst.Driver = lock.Driver
		}
		if lock.Enabled != nil {
			inst.Enabled = clonePtr(lock.Enabled)
		}
		if lock.Command != nil {
			inst.Command = *lock.Command
		}
		if lock.Args != nil {
			inst.Args = slices.Clone(*lock.Args)
		}
		if len(lock.Env) > 0 {
			if inst.Env == nil {
				inst.Env = make(map[string]string, len(lock.Env))
			}
			for k, v := range lock.Env {
				inst.Env[k] = v
				if inst.SecretEnv != nil {
					delete(inst.SecretEnv, k)
				}
			}
		}
		if inst.Driver != "" && !p.AllowsDriver(inst.Driver) {
			disabled := false
			inst.Enabled = &disabled
		}
		if exists || inst.Driver != "" {
			out.Providers[id] = inst
		}
	}

	if prov, ok := out.Providers[out.Defaults.Provider]; !ok || !prov.IsEnabled() {
		out.Defaults.Provider = FallbackEnabledProvider(out.Providers)
		if !out.HasExplicitDefaultModel() {
			if nextProv, exists := out.Providers[out.Defaults.Provider]; exists {
				out.Defaults.Model = strings.TrimSpace(nextProv.DefaultModel)
			} else {
				out.Defaults.Model = ""
			}
		}
	}

	if !p.AllowsRemoteServer() {
		if !IsLoopbackHost(out.Server.Host) {
			out.Server.Host = "127.0.0.1"
		}
		out.Server.TailscaleServe = false
	}
	if !p.AllowsPairing() {
		out.PairingTokens = nil
	}
	if !p.AllowsExternalMCP() {
		out.MCP = ExternalMCPConfig{}
	}

	applied := p.Clone()
	applied.LockedFields = computePolicyLockedFields(applied, out.Providers)
	out.ManagedPolicy = applied
	return out
}

func (p ManagedPolicyState) ValidateConfigWrite(cfg Config) error {
	if !p.Active {
		return nil
	}
	if p.MaxRuntimeMode != "" && cfg.Defaults.RuntimeMode != "" && domain.IsRuntimeModeAbove(cfg.Defaults.RuntimeMode, p.MaxRuntimeMode) {
		return fmt.Errorf("%w: defaults.runtime_mode %q exceeds managed policy ceiling %q (max_runtime_mode)", ErrPolicyViolation, cfg.Defaults.RuntimeMode, p.MaxRuntimeMode)
	}
	if !p.AllowsRemoteServer() && !IsLoopbackHost(cfg.Server.Host) {
		return fmt.Errorf("%w: server.host %q is disallowed by managed policy (server.allow_remote = false)", ErrPolicyViolation, cfg.Server.Host)
	}
	if !p.AllowsRemoteServer() && cfg.Server.TailscaleServe {
		return fmt.Errorf("%w: server.tailscale_serve is disallowed by managed policy (server.allow_remote = false)", ErrPolicyViolation)
	}
	if !p.AllowsPairing() && len(cfg.PairingTokens) > 0 {
		return fmt.Errorf("%w: pairing_tokens are disabled by managed policy (server.allow_pairing = false)", ErrPolicyViolation)
	}
	if !p.AllowsExternalMCP() && (cfg.MCP.Enabled() || cfg.MCP.AllowLocalWebhooks) {
		return fmt.Errorf("%w: external MCP gateway is disabled by managed policy (mcp.allow_external = false)", ErrPolicyViolation)
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		inst := cfg.Providers[id]
		if !p.AllowsDriver(inst.Driver) && inst.IsEnabled() {
			return fmt.Errorf("%w: providers.%s uses disallowed driver %q (allowed_drivers: %s)", ErrPolicyViolation, id, inst.Driver, joinDrivers(p.AllowedDrivers))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.Providers)) {
		lock := p.Providers[id]
		inst, exists := cfg.Providers[id]
		if !exists {
			return fmt.Errorf("%w: provider %q is locked by managed policy and cannot be removed", ErrPolicyViolation, id)
		}
		if lock.Driver != "" && inst.Driver != lock.Driver {
			return fmt.Errorf("%w: providers.%s.driver is locked by managed policy to %q", ErrPolicyViolation, id, lock.Driver)
		}
		if lock.Enabled != nil && inst.IsEnabled() != *lock.Enabled {
			return fmt.Errorf("%w: providers.%s.enabled is locked by managed policy to %t", ErrPolicyViolation, id, *lock.Enabled)
		}
		if lock.Command != nil && strings.TrimSpace(inst.Command) != *lock.Command {
			return fmt.Errorf("%w: providers.%s.command is locked by managed policy to %q", ErrPolicyViolation, id, *lock.Command)
		}
		if lock.Args != nil && !slices.Equal(inst.Args, *lock.Args) {
			return fmt.Errorf("%w: providers.%s.args is locked by managed policy", ErrPolicyViolation, id)
		}
		for _, key := range lock.LockedEnvKeys {
			expected := lock.Env[key]
			if actual, ok := inst.Env[key]; !ok || actual != expected {
				return fmt.Errorf("%w: providers.%s.env.%s is locked by managed policy", ErrPolicyViolation, id, key)
			}
			if _, hasSecret := inst.SecretEnv[key]; hasSecret {
				return fmt.Errorf("%w: providers.%s.secret_env.%s cannot override env var locked by managed policy", ErrPolicyViolation, id, key)
			}
		}
	}
	if cfg.Defaults.Provider != "" {
		if prov, ok := cfg.Providers[cfg.Defaults.Provider]; ok && !p.AllowsDriver(prov.Driver) {
			return fmt.Errorf("%w: defaults.provider %q uses disallowed driver %q", ErrPolicyViolation, cfg.Defaults.Provider, prov.Driver)
		}
	}
	return nil
}

func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" || h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func joinDrivers(drivers []domain.ProviderDriverKind) string {
	parts := make([]string, len(drivers))
	for i, d := range drivers {
		parts[i] = string(d)
	}
	return strings.Join(parts, ", ")
}
