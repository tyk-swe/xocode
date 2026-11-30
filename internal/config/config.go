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
	WorktreesDirName  = "worktrees"

	FollowUpBehaviorSteer = "steer"
	FollowUpBehaviorQueue = "queue"
)

func ValidFollowUpBehavior(v string) bool {
	return v == FollowUpBehaviorSteer || v == FollowUpBehaviorQueue
}

func builtinDriverForID(id domain.ProviderInstanceID) (domain.ProviderDriverKind, bool) {
	switch domain.ProviderDriverKind(id) {
	case domain.DriverClaude,
		domain.DriverCodex,
		domain.DriverAntigravity,
		domain.DriverGrok,
		domain.DriverFx,
		domain.DriverKiro,
		domain.DriverACPRegistry,
		domain.DriverOpenCode,
		domain.DriverPi,
		domain.DriverMuse:
		return domain.ProviderDriverKind(id), true
	default:
		return "", false
	}
}

// ProviderInstanceConfig configures one registered provider instance (built-in or custom ACP).
type ProviderInstanceConfig struct {
	Driver       domain.ProviderDriverKind `toml:"driver" json:"driver"`
	DisplayName  string                    `toml:"display_name,omitempty" json:"displayName,omitempty"`
	Enabled      *bool                     `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Command      string                    `toml:"command,omitempty" json:"command,omitempty"`
	BinaryPath   string                    `toml:"binary_path,omitempty" json:"binaryPath,omitempty"`
	Args         []string                  `toml:"args,omitempty" json:"args,omitempty"`
	ExtraArgs    []string                  `toml:"extra_args,omitempty" json:"extraArgs,omitempty"`
	Env          map[string]string         `toml:"env,omitempty" json:"env,omitempty"`
	DefaultModel string                    `toml:"default_model,omitempty" json:"defaultModel,omitempty"`
	Models       []string                  `toml:"models,omitempty" json:"models,omitempty"`
	Workdir      string                    `toml:"workdir,omitempty" json:"workdir,omitempty"`
	AuthMethod   string                    `toml:"auth_method,omitempty" json:"authMethod,omitempty"`
	APIKey       string                    `toml:"api_key,omitempty" json:"apiKey,omitempty"`
	GCPProject   string                    `toml:"gcp_project,omitempty" json:"gcpProject,omitempty"`
	GCPLocation  string                    `toml:"gcp_location,omitempty" json:"gcpLocation,omitempty"`
	SetupMode    string                    `toml:"setup_mode,omitempty" json:"setupMode,omitempty"`
	AgentID      string                    `toml:"agent_id,omitempty" json:"agentId,omitempty"`
	StateDir     string                    `toml:"state_dir,omitempty" json:"stateDir,omitempty"`
	Options      map[string]any            `toml:"options,omitempty" json:"options,omitempty"`
}

// IsEnabled reports whether this provider instance is enabled (defaults to true when unset).
func (p ProviderInstanceConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// DefaultsConfig holds default selections for new threads.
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

// AutoCheckpointEnabled returns whether turn-end checkpoints are enabled (default true).
func (d DefaultsConfig) AutoCheckpointEnabled() bool {
	if d.AutoCheckpoint == nil {
		return true
	}
	return *d.AutoCheckpoint
}

// Config is the top-level `~/.xocode/config.toml` configuration.
type Config struct {
	HomeDir   string                                               `toml:"-" json:"homeDir"`
	DBPath    string                                               `toml:"db_path,omitempty" json:"dbPath,omitempty"`
	Defaults  DefaultsConfig                                       `toml:"defaults" json:"defaults"`
	Providers map[domain.ProviderInstanceID]ProviderInstanceConfig `toml:"providers" json:"providers"`
}

// ResolveHomeDir returns the xocode home directory, honoring XOCODE_HOME first,
// then falling back to `~/.xocode`.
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

// ConfigPath returns the config.toml path for the given xocode home directory.
func ConfigPath(homeDir string) string {
	return filepath.Join(homeDir, ConfigFileName)
}

// DefaultConfig returns a valid Config populated with built-in provider instances.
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

// Load reads `~/.xocode/config.toml` (or `$XOCODE_HOME/config.toml`), merging with defaults.
// Missing config files are not an error and return DefaultConfig.
func Load() (Config, error) {
	homeDir, err := ResolveHomeDir()
	if err != nil {
		return Config{}, err
	}
	return LoadFromDir(homeDir)
}

// LoadFromDir loads config.toml from a specific xocode home directory.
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
	if parsed.Defaults.Model != "" {
		cfg.Defaults.Model = parsed.Defaults.Model
	}
	if effort := strings.TrimSpace(parsed.Defaults.Effort); effort != "" {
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
			// Default built-in driver when editing a built-in provider section.
			if base, ok := cfg.Providers[id]; ok {
				inst.Driver = base.Driver
			} else if inferred, ok := builtinDriverForID(id); ok {
				inst.Driver = inferred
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
			if inst.BinaryPath != "" {
				merged.BinaryPath = inst.BinaryPath
			}
			if len(inst.Args) > 0 {
				merged.Args = inst.Args
			}
			if len(inst.ExtraArgs) > 0 {
				merged.ExtraArgs = inst.ExtraArgs
			}
			if len(inst.Env) > 0 {
				envCopy := make(map[string]string, len(merged.Env)+len(inst.Env))
				for k, v := range merged.Env {
					envCopy[k] = v
				}
				for k, v := range inst.Env {
					envCopy[k] = v
				}
				merged.Env = envCopy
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
			if inst.AuthMethod != "" {
				merged.AuthMethod = inst.AuthMethod
			}
			if inst.APIKey != "" {
				merged.APIKey = inst.APIKey
			}
			if inst.GCPProject != "" {
				merged.GCPProject = inst.GCPProject
			}
			if inst.GCPLocation != "" {
				merged.GCPLocation = inst.GCPLocation
			}
			if inst.SetupMode != "" {
				merged.SetupMode = inst.SetupMode
			}
			if inst.AgentID != "" {
				merged.AgentID = inst.AgentID
			}
			if inst.StateDir != "" {
				merged.StateDir = inst.StateDir
			}
			if len(inst.Options) > 0 {
				optsCopy := make(map[string]any, len(merged.Options)+len(inst.Options))
				for k, v := range merged.Options {
					optsCopy[k] = v
				}
				for k, v := range inst.Options {
					optsCopy[k] = v
				}
				merged.Options = optsCopy
			}
			cfg.Providers[id] = merged
		} else {
			if inst.Driver == domain.DriverACP && inst.Command == "" && inst.BinaryPath == "" {
				return Config{}, fmt.Errorf("acp provider %q requires a non-empty command", id)
			}
			if inst.DisplayName == "" {
				inst.DisplayName = string(id)
			}
			cfg.Providers[id] = inst
		}
	}

	return cfg, nil
}

// Save writes cfg to `<cfg.HomeDir>/config.toml`, creating parent directories as needed.
func Save(cfg Config) error {
	if cfg.HomeDir == "" {
		homeDir, err := ResolveHomeDir()
		if err != nil {
			return err
		}
		cfg.HomeDir = homeDir
	}
	if err := os.MkdirAll(cfg.HomeDir, 0o755); err != nil {
		return fmt.Errorf("create config dir %s: %w", cfg.HomeDir, err)
	}
	path := ConfigPath(cfg.HomeDir)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp config %s: %w", tmp, err)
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

// EffectiveDBPath returns the SQLite database file path for cfg.
func (c Config) EffectiveDBPath() string {
	if c.DBPath != "" {
		return c.DBPath
	}
	return filepath.Join(c.HomeDir, DefaultDBFileName)
}

// WorktreesDir returns the default directory for xocode-managed Git worktrees.
func (c Config) WorktreesDir() string {
	return filepath.Join(c.HomeDir, WorktreesDirName)
}

// DefaultModelSelection returns the default ModelSelection configured by the user.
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
