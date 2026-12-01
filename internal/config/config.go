package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	EnvHomeDir        = "XOCODE_HOME"
	DefaultDirName    = ".xocode"
	ConfigFileName    = "config.toml"
	DefaultDBFileName = "state.db"
	WorkflowsDirName  = "workflows"

	FollowUpBehaviorSteer = "steer"
	FollowUpBehaviorQueue = "queue"
)

func ValidFollowUpBehavior(v string) bool {
	return v == FollowUpBehaviorSteer || v == FollowUpBehaviorQueue
}

type ProviderInstanceConfig struct {
	Driver       domain.ProviderDriverKind `toml:"driver" json:"driver"`
	DisplayName  string                    `toml:"display_name,omitempty" json:"displayName,omitempty"`
	Enabled      *bool                     `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Command      string                    `toml:"command,omitempty" json:"command,omitempty"`
	Args         []string                  `toml:"args,omitempty" json:"args,omitempty"`
	Env          map[string]string         `toml:"env,omitempty" json:"env,omitempty"`
	DefaultModel string                    `toml:"default_model,omitempty" json:"defaultModel,omitempty"`
	Models       []string                  `toml:"models,omitempty" json:"models,omitempty"`
	Workdir      string                    `toml:"workdir,omitempty" json:"workdir,omitempty"`
}

func (p ProviderInstanceConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

type DefaultsConfig struct {
	Provider         domain.ProviderInstanceID `toml:"provider" json:"provider"`
	Model            string                    `toml:"model" json:"model"`
	Effort           string                    `toml:"effort,omitempty" json:"effort,omitempty"`
	FastMode         bool                      `toml:"fast_mode,omitempty" json:"fastMode,omitempty"`
	FollowUpBehavior string                    `toml:"follow_up_behavior,omitempty" json:"followUpBehavior,omitempty"`
	RuntimeMode      domain.RuntimeMode        `toml:"runtime_mode" json:"runtimeMode"`
	InteractionMode  domain.InteractionMode    `toml:"interaction_mode" json:"interactionMode"`
	UseWorktree      bool                      `toml:"use_worktree" json:"useWorktree"`
	AutoCheckpoint   *bool                     `toml:"auto_checkpoint,omitempty" json:"autoCheckpoint,omitempty"`
}

func (d DefaultsConfig) AutoCheckpointEnabled() bool {
	if d.AutoCheckpoint == nil {
		return true
	}
	return *d.AutoCheckpoint
}

type Config struct {
	HomeDir   string                                               `toml:"-" json:"homeDir"`
	DBPath    string                                               `toml:"db_path,omitempty" json:"dbPath,omitempty"`
	Defaults  DefaultsConfig                                       `toml:"defaults" json:"defaults"`
	Providers map[domain.ProviderInstanceID]ProviderInstanceConfig `toml:"providers" json:"providers"`
}

func ResolveHomeDir() (string, error) {
	if override := os.Getenv(EnvHomeDir); override != "" {
		return filepath.Clean(override), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, DefaultDirName), nil
}

func ConfigPath(homeDir string) string {
	return filepath.Join(homeDir, ConfigFileName)
}

// Default models verified 2026-11-29 against claude CLI v2.1.332 (Anthropic docs)
// and codex-cli 0.172.0 app-server model/list.
func DefaultConfig(homeDir string) Config {
	enabled := true
	autoChk := true
	return Config{
		HomeDir: homeDir,
		DBPath:  filepath.Join(homeDir, DefaultDBFileName),
		Defaults: DefaultsConfig{
			Provider:         domain.DefaultInstanceIDForDriver(domain.DriverClaude),
			Model:            "claude-opus-5-5",
			FollowUpBehavior: FollowUpBehaviorSteer,
			RuntimeMode:      domain.RuntimeModeApprovalRequired,
			InteractionMode:  domain.InteractionModeDefault,
			UseWorktree:      false,
			AutoCheckpoint:   &autoChk,
		},
		Providers: map[domain.ProviderInstanceID]ProviderInstanceConfig{
			domain.DefaultInstanceIDForDriver(domain.DriverClaude): {
				Driver:       domain.DriverClaude,
				DisplayName:  "Claude Code",
				Enabled:      &enabled,
				Command:      "claude",
				DefaultModel: "claude-opus-5-5",
			},
			domain.DefaultInstanceIDForDriver(domain.DriverCodex): {
				Driver:       domain.DriverCodex,
				DisplayName:  "Codex",
				Enabled:      &enabled,
				Command:      "codex",
				DefaultModel: "gpt-6.2-sol",
			},
		},
	}
}

func Load() (Config, error) {
	homeDir, err := ResolveHomeDir()
	if err != nil {
		return Config{}, err
	}
	return LoadFromDir(homeDir)
}

func LoadFromDir(homeDir string) (Config, error) {
	cfg := DefaultConfig(homeDir)
	path := ConfigPath(homeDir)

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}

	var parsed Config
	if _, err := toml.Decode(string(data), &parsed); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.HomeDir = homeDir
	if parsed.DBPath != "" {
		cfg.DBPath = parsed.DBPath
	}
	if parsed.Defaults.Provider != "" {
		cfg.Defaults.Provider = parsed.Defaults.Provider
	}
	explicitDefaultModel := strings.TrimSpace(parsed.Defaults.Model)
	if explicitDefaultModel != "" {
		cfg.Defaults.Model = explicitDefaultModel
	}
	effort, err := domain.NormalizeEffort(parsed.Defaults.Effort)
	if err != nil {
		return Config{}, fmt.Errorf("invalid defaults.effort: %w", err)
	}
	if effort != "" {
		cfg.Defaults.Effort = effort
	}
	cfg.Defaults.FastMode = parsed.Defaults.FastMode
	if behavior := strings.TrimSpace(parsed.Defaults.FollowUpBehavior); behavior != "" {
		if !ValidFollowUpBehavior(behavior) {
			return Config{}, fmt.Errorf("invalid defaults.follow_up_behavior %q", behavior)
		}
		cfg.Defaults.FollowUpBehavior = behavior
	}
	if parsed.Defaults.RuntimeMode != "" {
		if !domain.ValidRuntimeMode(parsed.Defaults.RuntimeMode) {
			return Config{}, fmt.Errorf("invalid defaults.runtime_mode %q", parsed.Defaults.RuntimeMode)
		}
		cfg.Defaults.RuntimeMode = parsed.Defaults.RuntimeMode
	}
	if parsed.Defaults.InteractionMode != "" {
		if !domain.ValidInteractionMode(parsed.Defaults.InteractionMode) {
			return Config{}, fmt.Errorf("invalid defaults.interaction_mode %q", parsed.Defaults.InteractionMode)
		}
		cfg.Defaults.InteractionMode = parsed.Defaults.InteractionMode
	}
	cfg.Defaults.UseWorktree = parsed.Defaults.UseWorktree
	if parsed.Defaults.AutoCheckpoint != nil {
		cfg.Defaults.AutoCheckpoint = parsed.Defaults.AutoCheckpoint
	}

	for id, inst := range parsed.Providers {
		if inst.Driver == "" {
			if base, ok := cfg.Providers[id]; ok {
				inst.Driver = base.Driver
			} else {
				return Config{}, fmt.Errorf("provider %q missing required driver field", id)
			}
		}
		if existing, ok := cfg.Providers[id]; ok {
			merged := existing
			if inst.Driver != "" {
				merged.Driver = inst.Driver
			}
			if inst.DisplayName != "" {
				merged.DisplayName = inst.DisplayName
			}
			if inst.Enabled != nil {
				merged.Enabled = inst.Enabled
			}
			if inst.Command != "" {
				merged.Command = inst.Command
			}
			if len(inst.Args) > 0 {
				merged.Args = inst.Args
			}
			if len(inst.Env) > 0 {
				if merged.Env == nil {
					merged.Env = make(map[string]string, len(inst.Env))
				}
				for k, v := range inst.Env {
					merged.Env[k] = v
				}
			}
			if inst.DefaultModel != "" {
				merged.DefaultModel = inst.DefaultModel
			}
			if len(inst.Models) > 0 {
				merged.Models = inst.Models
			}
			if inst.Workdir != "" {
				merged.Workdir = inst.Workdir
			}
			cfg.Providers[id] = merged
		} else {
			if inst.Driver == domain.DriverACP && inst.Command == "" {
				return Config{}, fmt.Errorf("acp provider %q requires a non-empty command", id)
			}
			if inst.DisplayName == "" {
				inst.DisplayName = string(id)
			}
			cfg.Providers[id] = inst
		}
	}

	if explicitDefaultModel == "" {
		if prov, ok := cfg.Providers[cfg.Defaults.Provider]; ok {
			cfg.Defaults.Model = strings.TrimSpace(prov.DefaultModel)
		} else if parsed.Defaults.Provider != "" {
			cfg.Defaults.Model = ""
		}
	}

	return cfg, nil
}

func Save(cfg Config) error {
	if cfg.HomeDir == "" {
		homeDir, err := ResolveHomeDir()
		if err != nil {
			return err
		}
		cfg.HomeDir = homeDir
	}
	if err := os.MkdirAll(cfg.HomeDir, 0o700); err != nil {
		return fmt.Errorf("create config dir %s: %w", cfg.HomeDir, err)
	}
	path := ConfigPath(cfg.HomeDir)
	f, err := os.CreateTemp(cfg.HomeDir, "config.toml.*.tmp")
	if err != nil {
		return fmt.Errorf("open temp config in %s: %w", cfg.HomeDir, err)
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod temp config %s: %w", tmp, err)
	}
	enc := toml.NewEncoder(f)
	if err := enc.Encode(cfg); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode config %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close temp config %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit config %s: %w", path, err)
	}
	return nil
}

func (c Config) EffectiveDBPath() string {
	if c.DBPath != "" {
		return c.DBPath
	}
	return filepath.Join(c.HomeDir, DefaultDBFileName)
}

func (c Config) DefaultModelSelection() domain.ModelSelection {
	instID := c.Defaults.Provider
	if instID == "" {
		instID = domain.DefaultInstanceIDForDriver(domain.DriverClaude)
	}
	model := c.Defaults.Model
	if model == "" {
		if p, ok := c.Providers[instID]; ok && p.DefaultModel != "" {
			model = p.DefaultModel
		}
	}
	var opts map[string]any
	if effort := strings.TrimSpace(c.Defaults.Effort); effort != "" {
		opts = map[string]any{"effort": effort}
	}
	if c.Defaults.FastMode {
		if opts == nil {
			opts = make(map[string]any, 1)
		}
		opts["fastMode"] = true
	}
	return domain.ModelSelection{
		InstanceID: instID,
		Model:      model,
		Options:    opts,
	}
}
