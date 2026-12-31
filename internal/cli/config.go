package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/rpc"
)

type configShowOutput struct {
	ConfigPath                  string                                                      `json:"configPath"`
	HomeDir                     string                                                      `json:"homeDir"`
	DBPath                      string                                                      `json:"dbPath"`
	CustomInstructions          string                                                      `json:"customInstructions,omitempty"`
	Instructions                config.ResolvedInstructions                                 `json:"instructions,omitempty"`
	Hooks                       []config.HookConfig                                         `json:"hooks,omitempty"`
	NewWorktreesStartFromOrigin bool                                                        `json:"newWorktreesStartFromOrigin"`
	Defaults                    config.DefaultsConfig                                       `json:"defaults"`
	TUI                         config.TUIConfig                                            `json:"tui,omitempty"`
	Settlement                  config.SettlementConfig                                     `json:"settlement"`
	WorktreeCleanup             config.WorktreeCleanupConfig                                `json:"worktreeCleanup"`
	Compaction                  config.CompactionConfig                                     `json:"compaction"`
	Server                      config.ServerConfig                                         `json:"server"`
	Diagnostics                 config.DiagnosticsConfig                                    `json:"diagnostics"`
	VCS                         config.VCSConfig                                            `json:"vcs"`
	TextGeneration              config.TextGenerationConfig                                 `json:"textGeneration,omitempty"`
	MCP                         config.ExternalMCPConfig                                    `json:"mcp"`
	Notifications               config.NotificationsConfig                                  `json:"notifications"`
	EffectiveSelection          domain.ModelSelection                                       `json:"effectiveSelection"`
	ManagedPolicy               config.ManagedPolicyState                                   `json:"managedPolicy,omitempty"`
	Providers                   map[domain.ProviderInstanceID]config.ProviderInstanceConfig `json:"providers"`
}

func newConfigCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect and update xocode configuration",
	}
	cmd.AddCommand(
		newConfigShowCmd(st),
		newConfigInitCmd(st),
		newConfigGetCmd(st),
		newConfigSetCmd(st),
	)
	return cmd
}

func effectiveConfig(ctx context.Context, homeDir string) (config.Config, error) {
	c, err := client.Dial(ctx, homeDir)
	if errors.Is(err, client.ErrStopped) {
		cfg, err := config.LoadFromDir(homeDir)
		if err != nil {
			return config.Config{}, err
		}
		return cfg.WithLocalProviders(cfg.DiscoverLocalProviders()), nil
	}
	if err != nil {
		return config.Config{}, err
	}
	defer c.Close()
	return c.Config(ctx)
}

func newConfigShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show effective defaults and configured providers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := effectiveConfig(cmd.Context(), homeDir)
			if err != nil {
				return err
			}

			cwd, _ := os.Getwd()
			resolvedInstructions, instrErr := config.ResolveInstructions(config.ResolveInstructionsInput{
				Cwd:                cwd,
				GlobalInstructions: cfg.CustomInstructions,
			})

			outPayload := configShowOutput{
				ConfigPath:                  config.ConfigPath(cfg.HomeDir),
				HomeDir:                     cfg.HomeDir,
				DBPath:                      cfg.EffectiveDBPath(),
				CustomInstructions:          cfg.CustomInstructions,
				Instructions:                resolvedInstructions,
				Hooks:                       cfg.Hooks,
				NewWorktreesStartFromOrigin: cfg.NewWorktreesStartFromOrigin,
				Defaults:                    cfg.Defaults,
				TUI:                         cfg.TUI,
				Settlement:                  cfg.Settlement,
				WorktreeCleanup:             cfg.WorktreeCleanup,
				Compaction:                  cfg.Compaction,
				Server:                      cfg.Server,
				Diagnostics:                 cfg.Diagnostics,
				VCS:                         cfg.VCS,
				TextGeneration:              cfg.TextGeneration,
				MCP:                         cfg.MCP,
				Notifications:               cfg.Notifications,
				EffectiveSelection:          cfg.DefaultModelSelection(),
				ManagedPolicy:               cfg.ManagedPolicy,
				Providers:                   cfg.Providers,
			}
			if st.asJSON {
				return st.writeJSON(cmd, outPayload)
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Config File:        %s\n", outPayload.ConfigPath)
			fmt.Fprintf(out, "Home Dir:           %s\n", outPayload.HomeDir)
			fmt.Fprintf(out, "Database:           %s\n", outPayload.DBPath)
			if cfg.ManagedPolicy.Active {
				fmt.Fprintf(out, "Managed Policy:     active (%s, %d locked fields)\n", cfg.ManagedPolicy.Source, len(cfg.ManagedPolicy.LockedFields))
			}
			fmt.Fprintf(out, "Custom Instructions:%s\n", " "+valueOrDash(cfg.CustomInstructions))
			if instrErr != nil {
				fmt.Fprintf(out, "Instructions Error: %v\n", instrErr)
			} else if len(resolvedInstructions.Sources) > 0 {
				fmt.Fprintln(out)
				fmt.Fprintf(out, "Instruction Sources (%d, %d/%d bytes):\n", len(resolvedInstructions.Sources), resolvedInstructions.IncludedBytes, resolvedInstructions.MaxBytes)
				itw := newTabWriter(out)
				fmt.Fprintln(itw, "TIER\tKIND\tBYTES\tSOURCE")
				for _, src := range resolvedInstructions.Sources {
					fmt.Fprintf(itw, "%s\t%s\t%d\t%s\n", src.Tier, src.Kind, src.Bytes, src.Label)
				}
				if err := itw.Flush(); err != nil {
					return err
				}
				if resolvedInstructions.Truncated {
					fmt.Fprintf(out, "  Warning: instructions exceed %d-byte limit (%d bytes total) and will be truncated.\n", resolvedInstructions.MaxBytes, resolvedInstructions.TotalBytes)
				}
			}
			if len(resolvedInstructions.Warnings) > 0 {
				fmt.Fprintln(out)
				fmt.Fprintf(out, "Instruction Warnings (%d):\n", len(resolvedInstructions.Warnings))
				for _, warn := range resolvedInstructions.Warnings {
					fmt.Fprintf(out, "  - %s\n", warn.Message)
				}
			}
			if len(cfg.Hooks) > 0 {
				fmt.Fprintln(out)
				fmt.Fprintf(out, "Lifecycle Hooks (%d):\n", len(cfg.Hooks))
				htw := newTabWriter(out)
				fmt.Fprintln(htw, "NAME\tEVENT\tMATCHER\tTIMEOUT\tBLOCKING\tCOMMAND")
				for _, h := range cfg.Hooks {
					fmt.Fprintf(htw, "%s\t%s\t%s\t%s\t%t\t%s\n",
						h.Name, h.Event, valueOrDash(h.Matcher), h.EffectiveTimeout(), h.Blocking, h.Command)
				}
				if err := htw.Flush(); err != nil {
					return err
				}
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Defaults:")
			fmt.Fprintf(out, "  Provider:           %s\n", valueOrDash(string(cfg.Defaults.Provider)))
			fmt.Fprintf(out, "  Model:              %s\n", valueOrDash(outPayload.EffectiveSelection.Model))
			if cfg.Defaults.FallbackProvider != "" || cfg.Defaults.FallbackModel != "" {
				fmt.Fprintf(out, "  Fallback Provider:  %s\n", valueOrDash(string(cfg.Defaults.FallbackProvider)))
				fmt.Fprintf(out, "  Fallback Model:     %s\n", valueOrDash(cfg.Defaults.FallbackModel))
			}
			fmt.Fprintf(out, "  Effort:             %s\n", valueOrDash(cfg.Defaults.Effort))
			fmt.Fprintf(out, "  Fast Mode:          %t\n", cfg.Defaults.FastMode)
			fmt.Fprintf(out, "  Follow-Up Behavior: %s\n", valueOrDash(cfg.Defaults.FollowUpBehavior))
			fmt.Fprintf(out, "  Runtime Mode:       %s%s\n", valueOrDash(string(cfg.Defaults.RuntimeMode)), lockedPolicySuffix(cfg, "defaults.runtime_mode"))
			fmt.Fprintf(out, "  Interaction Mode:   %s\n", valueOrDash(string(cfg.Defaults.InteractionMode)))
			fmt.Fprintf(out, "  Use Worktree:       %t\n", cfg.Defaults.UseWorktree)
			fmt.Fprintf(out, "  Start From Origin:  %t\n", cfg.NewWorktreesStartFromOrigin)
			fmt.Fprintf(out, "  Auto Checkpoint:    %t\n", cfg.Defaults.AutoCheckpointEnabled())
			fmt.Fprintf(out, "  Usage Limit Retry:  %t\n", cfg.Defaults.UsageLimitRetryEnabled())
			fmt.Fprintf(out, "  Theme:              %s\n", cfg.Defaults.EffectiveTheme())
			fmt.Fprintln(out)
			fmt.Fprintln(out, "TUI:")
			fmt.Fprintf(out, "  Leader Key:         %s\n", cfg.TUI.EffectiveLeaderKey())
			fmt.Fprintf(out, "  Send Shortcut:      %s\n", cfg.TUI.EffectiveSendShortcut())
			fmt.Fprintf(out, "  Tool Visibility:    %s\n", cfg.TUI.EffectiveToolCallVisibility())
			if len(cfg.TUI.Keybindings) > 0 {
				fmt.Fprintf(out, "  Keybindings:        %d custom rules\n", len(cfg.TUI.Keybindings))
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Settlement:")
			fmt.Fprintf(out, "  After Days:                    %s\n", strconv.FormatFloat(cfg.Settlement.EffectiveAfterDays(), 'g', -1, 64))
			fmt.Fprintf(out, "  Settle On PR Merge Or Close:   %t\n", cfg.Settlement.EffectiveSettleOnPullRequestTerminal())
			fmt.Fprintf(out, "  Keep Threads With Pull Requests: %t\n", cfg.Settlement.KeepThreadsWithPullRequests)
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Worktree Cleanup:")
			fmt.Fprintf(out, "  Enabled:             %t\n", cfg.WorktreeCleanup.EffectiveEnabled())
			fmt.Fprintf(out, "  Inactive After Days: %s\n", strconv.FormatFloat(cfg.WorktreeCleanup.EffectiveInactiveAfterDays(), 'g', -1, 64))
			fmt.Fprintf(out, "  Clean Settled:       %t\n", cfg.WorktreeCleanup.EffectiveCleanSettled())
			fmt.Fprintf(out, "  Clean Merged PR:     %t\n", cfg.WorktreeCleanup.EffectiveCleanMergedPR())
			fmt.Fprintf(out, "  Protect Dirty:       %t\n", cfg.WorktreeCleanup.EffectiveProtectDirty())
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Server:")
			fmt.Fprintf(out, "  Host:          %s%s\n", cfg.Server.EffectiveHost(), lockedPolicySuffix(cfg, "server.host"))
			fmt.Fprintf(out, "  Port:          %d\n", cfg.Server.Port)
			fmt.Fprintf(out, "  TLS Cert File: %s\n", valueOrDash(cfg.Server.TLSCertFile))
			fmt.Fprintf(out, "  TLS Key File:  %s\n", valueOrDash(cfg.Server.TLSKeyFile))
			fmt.Fprintf(out, "  Tailscale Serve: %t%s\n", cfg.Server.TailscaleServe, lockedPolicySuffix(cfg, "server.tailscale_serve"))
			if cfg.Server.TailscaleServePort > 0 {
				fmt.Fprintf(out, "  Tailscale Serve Port: %d\n", cfg.Server.TailscaleServePort)
			}
			if len(cfg.Server.AllowedOrigins) > 0 {
				fmt.Fprintf(out, "  Allowed Origins: %s\n", strings.Join(cfg.Server.AllowedOrigins, ", "))
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Diagnostics:")
			fmt.Fprintf(out, "  OTLP Endpoint:               %s\n", valueOrDash(cfg.Diagnostics.OTLPEndpoint))
			fmt.Fprintf(out, "  Keep Awake:                  %t\n", cfg.Diagnostics.KeepAwakeEnabled())
			fmt.Fprintf(out, "  Prune Interval Hours:        %d\n", int(cfg.Diagnostics.EffectivePruneInterval().Hours()))
			fmt.Fprintf(out, "  Outbox Retention Hours:      %d\n", int(cfg.Diagnostics.EffectiveOutboxRetention().Hours()))
			fmt.Fprintf(out, "  Tool Payload Retention Days: %d\n", int(cfg.Diagnostics.EffectiveToolPayloadRetention().Hours()/24))
			fmt.Fprintln(out)
			fmt.Fprintln(out, "VCS:")
			if fetchSecs := int(cfg.VCS.EffectiveFetchInterval().Seconds()); fetchSecs <= 0 {
				fmt.Fprintln(out, "  Fetch Interval Seconds: 0 (disabled)")
			} else {
				fmt.Fprintf(out, "  Fetch Interval Seconds: %d\n", fetchSecs)
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Compaction:")
			fmt.Fprintf(out, "  Auto-Compact Tokens:      %d\n", cfg.Compaction.EffectiveAutoCompactTokens())
			fmt.Fprintf(out, "  Background Compact Ratio: %.2f\n", cfg.Compaction.EffectiveBackgroundCompactRatio())
			fmt.Fprintf(out, "  Idle Mode:                %s\n", cfg.Compaction.EffectiveIdleMode())
			fmt.Fprintf(out, "  Idle Lead Seconds:        %d\n", int(cfg.Compaction.EffectiveIdleLead().Seconds()))
			handoffTokenCap := cfg.Compaction.EffectiveHandoffTokenCap()
			if resolved := handoff.ResolveTokenCap(cfg.Compaction.HandoffTokenCap, os.Getenv); resolved > 0 {
				handoffTokenCap = resolved
			}
			fmt.Fprintf(out, "  Handoff Token Cap:        %d\n", handoffTokenCap)
			if cfg.TextGeneration.IsConfigured() || cfg.TextGeneration.Model != "" || cfg.TextGeneration.Models != (config.TextGenerationModelsConfig{}) {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Text Generation:")
				fmt.Fprintf(out, "  Provider:     %s\n", valueOrDash(cfg.TextGeneration.Provider))
				fmt.Fprintf(out, "  Base URL:     %s\n", valueOrDash(cfg.TextGeneration.BaseURL))
				fmt.Fprintf(out, "  API Key Env:  %s\n", valueOrDash(cfg.TextGeneration.APIKeyEnv))
				fmt.Fprintf(out, "  Model:        %s\n", valueOrDash(cmp.Or(cfg.TextGeneration.Models.Default, cfg.TextGeneration.Model)))
				fmt.Fprintf(out, "  Thread Title: %s\n", valueOrDash(cfg.TextGeneration.Models.ThreadTitle))
				fmt.Fprintf(out, "  PR Guide:     %s\n", valueOrDash(cfg.TextGeneration.Models.PRGuide))
				fmt.Fprintf(out, "  Commit:       %s\n", valueOrDash(cfg.TextGeneration.Models.Commit))
				fmt.Fprintf(out, "  Branch:       %s\n", valueOrDash(cfg.TextGeneration.Models.Branch))
				fmt.Fprintf(out, "  PR Copy:      %s\n", valueOrDash(cfg.TextGeneration.Models.PRCopy))
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "External MCP:")
			fmt.Fprintf(out, "  Bind Address:         %s%s\n", valueOrDash(cfg.MCP.BindAddress), lockedPolicySuffix(cfg, "mcp.bind_address"))
			fmt.Fprintf(out, "  Port:                 %d%s\n", cfg.MCP.Port, lockedPolicySuffix(cfg, "mcp.port"))
			fmt.Fprintf(out, "  Allow Local Webhooks: %t%s\n", cfg.MCP.AllowLocalWebhooks, lockedPolicySuffix(cfg, "mcp.allow_local_webhooks"))
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Notifications:")
			fmt.Fprintf(out, "  Enabled:             %t\n", cfg.Notifications.IsEnabled())
			fmt.Fprintf(out, "  Method:              %s\n", cfg.Notifications.EffectiveMethod())
			fmt.Fprintf(out, "  Only When Unfocused: %t\n", cfg.Notifications.EffectiveOnlyWhenUnfocused())
			fmt.Fprintf(out, "  Tmux Passthrough:    %t\n", cfg.Notifications.EffectiveTmuxPassthrough())
			fmt.Fprintf(out, "  On Complete:         %t\n", cfg.Notifications.EffectiveOnComplete())
			fmt.Fprintf(out, "  On Failure:          %t\n", cfg.Notifications.EffectiveOnFailure())
			fmt.Fprintf(out, "  On Prompt:           %t\n", cfg.Notifications.EffectiveOnPrompt())

			ids := slices.Sorted(maps.Keys(cfg.Providers))
			fmt.Fprintf(out, "\nProviders (%d):\n", len(ids))
			if len(ids) == 0 {
				fmt.Fprintln(out, "  None configured.")
				return nil
			}

			tw := newTabWriter(out)
			fmt.Fprintln(tw, "ID\tDRIVER\tENABLED\tDEFAULT MODEL\tMODELS\tCOMMAND")
			for _, id := range ids {
				p := cfg.Providers[id]
				enabledStr := fmt.Sprintf("%t%s", p.IsEnabled(), lockedPolicySuffix(cfg, fmt.Sprintf("providers.%s.enabled", id)))
				cmdStr := valueOrDash(p.Command) + lockedPolicySuffix(cfg, fmt.Sprintf("providers.%s.command", id))
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					id, p.Driver, enabledStr, valueOrDash(p.DefaultModel),
					cmp.Or(strings.Join(p.Models, ","), "-"), cmdStr)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, id := range ids {
				p := cfg.Providers[id]
				if len(p.HiddenModels) == 0 && len(p.ModelOrder) == 0 {
					continue
				}
				fmt.Fprintf(out, "  %s visibility:", id)
				if len(p.HiddenModels) > 0 {
					fmt.Fprintf(out, " hidden_models=%s", strings.Join(p.HiddenModels, ","))
				}
				if len(p.ModelOrder) > 0 {
					fmt.Fprintf(out, " model_order=%s", strings.Join(p.ModelOrder, ","))
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
}

func lockedPolicySuffix(cfg config.Config, path string) string {
	if cfg.ManagedPolicy.IsFieldLocked(path) {
		return " [locked by policy]"
	}
	return ""
}

func newConfigInitCmd(st *rootState) *cobra.Command {
	var forceFlag bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write a default config.toml in the xocode home directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := initConfig(cmd, homeDir, forceFlag)
			if err != nil {
				return err
			}
			path := config.ConfigPath(cfg.HomeDir)
			return st.writeResult(cmd, map[string]any{
				"configPath": path,
				"defaults":   cfg.Defaults,
				"providers":  cfg.Providers,
			}, "Initialized config at %s\n", path)
		},
	}

	cmd.Flags().BoolVar(&forceFlag, "force", false, "Overwrite an existing config.toml")
	return cmd
}

func newConfigGetCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "get <key>",
		Short:             "Get a configuration value from config.toml",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeConfigGetArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := effectiveConfig(cmd.Context(), homeDir)
			if err != nil {
				return err
			}
			key := strings.TrimSpace(args[0])
			val, err := lookupConfigGet(cfg, key)
			if err != nil {
				return err
			}
			return st.writeResult(cmd, map[string]any{
				"key":   key,
				"value": val,
			}, "%s\n", formatConfigGetValue(val))
		},
	}
}

func formatConfigGetValue(val any) string {
	switch v := val.(type) {
	case []string:
		return strings.Join(v, ",")
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func parseCommaSeparatedList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range strings.Split(value, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lookupConfigGet(cfg config.Config, key string) (any, error) {
	normalized := strings.ToLower(strings.TrimSpace(key))
	for _, spec := range configSetSpecs() {
		if normalized == spec.key || slices.Contains(spec.aliases, normalized) {
			return spec.read(cfg), nil
		}
	}
	if rest, ok := strings.CutPrefix(key, "providers."); ok {
		parts := strings.SplitN(rest, ".", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
			id := domain.ProviderInstanceID(strings.TrimSpace(parts[0]))
			field := strings.ToLower(strings.TrimSpace(parts[1]))
			p, exists := cfg.Providers[id]
			if !exists {
				return nil, fmt.Errorf("provider %q is not configured", id)
			}
			for _, pf := range providerConfigFieldSpecs() {
				if pf.field == field {
					return pf.read(p), nil
				}
			}
			return nil, fmt.Errorf("unsupported provider config field %q", field)
		}
	}
	return nil, fmt.Errorf("unknown config key %q (supported: %s)", key, strings.Join(supportedConfigGetKeys(), ", "))
}

func newConfigSetCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "set <key> <value>",
		Short:             "Set a configuration value in config.toml",
		Long:              formatConfigSetLong(),
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeConfigSetArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			key, value := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			cfg, err := mutateConfig(cmd, homeDir, func(cfg *config.Config) error {
				return applyConfigSet(cfg, key, value)
			})
			if err != nil {
				return err
			}
			path := config.ConfigPath(cfg.HomeDir)
			return st.writeResult(cmd, map[string]any{
				"key":        key,
				"value":      value,
				"configPath": path,
				"defaults":   cfg.Defaults,
			}, "Set %s = %s in %s\n", key, value, path)
		},
	}
}

type configSetSpec struct {
	key      string
	aliases  []string
	readOnly bool
	read     func(cfg config.Config) any
	apply    func(cfg *config.Config, key, value string) error
}

type providerConfigFieldSpec struct {
	field    string
	readOnly bool
	read     func(p config.ProviderInstanceConfig) any
	apply    func(cfg *config.Config, id domain.ProviderInstanceID, p *config.ProviderInstanceConfig, key, value string) error
}

func parseBoolConfigValue(key, value string) (bool, error) {
	v, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid boolean for %s: %q", key, value)
	}
	return v, nil
}

func configSetSpecs() []configSetSpec {
	return []configSetSpec{
		{
			key:     "defaults.provider",
			aliases: []string{"provider"},
			read:    func(cfg config.Config) any { return string(cfg.Defaults.Provider) },
			apply: func(cfg *config.Config, _, value string) error {
				id := domain.ProviderInstanceID(value)
				target, ok := cfg.ProviderForEdit(id)
				if !ok {
					return fmt.Errorf("provider %q is not configured", value)
				}
				if cfg.Defaults.Provider != id {
					cfg.Providers[id] = target
					cfg.Defaults.Provider = id
					cfg.Defaults.Model = target.DefaultModel
				}
				cfg.Explicit.Provider = true
				return nil
			},
		},
		{
			key:     "defaults.model",
			aliases: []string{"model"},
			read:    func(cfg config.Config) any { return cfg.Defaults.Model },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.Defaults.Model = value
				cfg.Explicit.Model = strings.TrimSpace(value) != ""
				return nil
			},
		},
		{
			key:     "defaults.fallback_provider",
			aliases: []string{"fallback_provider"},
			read:    func(cfg config.Config) any { return string(cfg.Defaults.FallbackProvider) },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "none") {
					cfg.Defaults.FallbackProvider = ""
					return nil
				}
				id := domain.ProviderInstanceID(value)
				target, ok := cfg.ProviderForEdit(id)
				if !ok {
					return fmt.Errorf("provider %q is not configured", value)
				}
				cfg.Providers[id] = target
				cfg.Defaults.FallbackProvider = id
				return nil
			},
		},
		{
			key:     "defaults.fallback_model",
			aliases: []string{"fallback_model"},
			read:    func(cfg config.Config) any { return cfg.Defaults.FallbackModel },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "none") {
					cfg.Defaults.FallbackModel = ""
					return nil
				}
				cfg.Defaults.FallbackModel = strings.TrimSpace(value)
				return nil
			},
		},
		{
			key:     "defaults.effort",
			aliases: []string{"effort"},
			read:    func(cfg config.Config) any { return cfg.Defaults.Effort },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "default") {
					cfg.Defaults.Effort = ""
					return nil
				}
				effort, err := domain.NormalizeEffort(value)
				if err != nil {
					return err
				}
				cfg.Defaults.Effort = effort
				return nil
			},
		},
		{
			key:     "defaults.fast_mode",
			aliases: []string{"fast_mode"},
			read:    func(cfg config.Config) any { return cfg.Defaults.FastMode },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Defaults.FastMode = v
				return nil
			},
		},
		{
			key:     "defaults.follow_up_behavior",
			aliases: []string{"follow_up_behavior"},
			read:    func(cfg config.Config) any { return cfg.Defaults.FollowUpBehavior },
			apply: func(cfg *config.Config, _, value string) error {
				if !config.ValidFollowUpBehavior(value) {
					return fmt.Errorf("invalid follow_up_behavior %q (expected steer or queue)", value)
				}
				cfg.Defaults.FollowUpBehavior = value
				return nil
			},
		},
		{
			key:     "defaults.runtime_mode",
			aliases: []string{"runtime_mode"},
			read:    func(cfg config.Config) any { return string(cfg.Defaults.RuntimeMode) },
			apply: func(cfg *config.Config, _, value string) error {
				mode, err := domain.ParseRuntimeMode(value)
				if err != nil {
					return err
				}
				cfg.Defaults.RuntimeMode = mode
				return nil
			},
		},
		{
			key:     "defaults.interaction_mode",
			aliases: []string{"interaction_mode"},
			read:    func(cfg config.Config) any { return string(cfg.Defaults.InteractionMode) },
			apply: func(cfg *config.Config, _, value string) error {
				mode, err := domain.ParseInteractionMode(value)
				if err != nil {
					return err
				}
				cfg.Defaults.InteractionMode = mode
				return nil
			},
		},
		{
			key:     "defaults.use_worktree",
			aliases: []string{"use_worktree"},
			read:    func(cfg config.Config) any { return cfg.Defaults.UseWorktree },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Defaults.UseWorktree = v
				cfg.Explicit.UseWorktree = true
				return nil
			},
		},
		{
			key:     "defaults.auto_checkpoint",
			aliases: []string{"auto_checkpoint"},
			read:    func(cfg config.Config) any { return cfg.Defaults.AutoCheckpointEnabled() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Defaults.AutoCheckpoint = &v
				return nil
			},
		},
		{
			key:     "defaults.usage_limit_retry",
			aliases: []string{"usage_limit_retry"},
			read:    func(cfg config.Config) any { return cfg.Defaults.UsageLimitRetryEnabled() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Defaults.UsageLimitRetry = &v
				return nil
			},
		},
		{
			key:     "defaults.theme",
			aliases: []string{"theme"},
			read:    func(cfg config.Config) any { return cfg.Defaults.EffectiveTheme() },
			apply: func(cfg *config.Config, _, value string) error {
				theme := strings.ToLower(strings.TrimSpace(value))
				if !config.ValidTheme(theme) {
					return fmt.Errorf("invalid theme %q (expected auto, dark, or light)", value)
				}
				cfg.Defaults.Theme = theme
				return nil
			},
		},
		{
			key:      "new_worktrees_start_from_origin",
			readOnly: true,
			read:     func(cfg config.Config) any { return cfg.NewWorktreesStartFromOrigin },
		},
		{
			key:  "tui.leader_key",
			read: func(cfg config.Config) any { return cfg.TUI.EffectiveLeaderKey() },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "default") {
					cfg.TUI.LeaderKey = ""
					return nil
				}
				leader := config.NormalizeKeyToken(value)
				if !config.ValidLeaderKey(leader) {
					return fmt.Errorf("invalid tui.leader_key %q", value)
				}
				cfg.TUI.LeaderKey = leader
				return nil
			},
		},
		{
			key:  "tui.send_shortcut",
			read: func(cfg config.Config) any { return cfg.TUI.EffectiveSendShortcut() },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "default") {
					cfg.TUI.SendShortcut = ""
					return nil
				}
				shortcut := strings.ToLower(strings.TrimSpace(value))
				if !config.ValidSendShortcut(shortcut) {
					return fmt.Errorf("invalid tui.send_shortcut %q (expected enter or ctrl+enter)", value)
				}
				cfg.TUI.SendShortcut = shortcut
				return nil
			},
		},
		{
			key:  "tui.tool_call_visibility",
			read: func(cfg config.Config) any { return cfg.TUI.EffectiveToolCallVisibility() },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" || strings.EqualFold(value, "default") {
					cfg.TUI.ToolCallVisibility = ""
					return nil
				}
				vis := strings.ToLower(strings.TrimSpace(value))
				if !config.ValidToolCallVisibility(vis) {
					return fmt.Errorf("invalid tui.tool_call_visibility %q (expected show_all, hide_successful, hide_all, or zen)", value)
				}
				cfg.TUI.ToolCallVisibility = vis
				return nil
			},
		},
		{
			key:  "settlement.after_days",
			read: func(cfg config.Config) any { return cfg.Settlement.EffectiveAfterDays() },
			apply: func(cfg *config.Config, key, value string) error {
				days, err := strconv.ParseFloat(value, 64)
				if err != nil || days <= 0 {
					return fmt.Errorf("invalid positive number of days for %s: %q", key, value)
				}
				cfg.Settlement.AfterDays = &days
				return nil
			},
		},
		{
			key:  "settlement.settle_on_pull_request_terminal",
			read: func(cfg config.Config) any { return cfg.Settlement.EffectiveSettleOnPullRequestTerminal() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Settlement.SettleOnPullRequestTerminal = &v
				return nil
			},
		},
		{
			key:  "settlement.keep_threads_with_pull_requests",
			read: func(cfg config.Config) any { return cfg.Settlement.KeepThreadsWithPullRequests },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Settlement.KeepThreadsWithPullRequests = v
				return nil
			},
		},
		{
			key:  "compaction.auto_compact_tokens",
			read: func(cfg config.Config) any { return cfg.Compaction.EffectiveAutoCompactTokens() },
			apply: func(cfg *config.Config, key, value string) error {
				tokens, err := strconv.Atoi(value)
				if err != nil || tokens < config.MinAutoCompactTokens || tokens > config.MaxAutoCompactTokens {
					return fmt.Errorf("invalid value for %s: %q (expected %d..%d)", key, value, config.MinAutoCompactTokens, config.MaxAutoCompactTokens)
				}
				cfg.Compaction.AutoCompactTokens = tokens
				return nil
			},
		},
		{
			key:  "compaction.background_compact_ratio",
			read: func(cfg config.Config) any { return cfg.Compaction.EffectiveBackgroundCompactRatio() },
			apply: func(cfg *config.Config, key, value string) error {
				ratio, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || ratio <= 0 || ratio > 1 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
					return fmt.Errorf("invalid value for %s: %q (expected (0, 1])", key, value)
				}
				cfg.Compaction.BackgroundCompactRatio = &ratio
				return nil
			},
		},
		{
			key:  "compaction.idle_mode",
			read: func(cfg config.Config) any { return string(cfg.Compaction.EffectiveIdleMode()) },
			apply: func(cfg *config.Config, key, value string) error {
				mode := config.IdleCompactionMode(strings.ToLower(strings.TrimSpace(value)))
				if !config.ValidIdleCompactionMode(mode) {
					return fmt.Errorf("invalid value for %s: %q (expected before_cache_expiry, on_return, or never)", key, value)
				}
				cfg.Compaction.IdleMode = mode
				return nil
			},
		},
		{
			key:  "compaction.idle_lead_seconds",
			read: func(cfg config.Config) any { return int(cfg.Compaction.EffectiveIdleLead().Seconds()) },
			apply: func(cfg *config.Config, key, value string) error {
				secs, err := strconv.Atoi(value)
				if err != nil || secs <= 0 {
					return fmt.Errorf("invalid positive integer for %s: %q", key, value)
				}
				cfg.Compaction.IdleLeadSeconds = &secs
				return nil
			},
		},
		{
			key:  "compaction.handoff_token_cap",
			read: func(cfg config.Config) any { return cfg.Compaction.EffectiveHandoffTokenCap() },
			apply: func(cfg *config.Config, key, value string) error {
				tokens, err := strconv.Atoi(value)
				if err != nil || tokens < config.MinHandoffTokenCap || tokens > config.MaxHandoffTokenCap {
					return fmt.Errorf("invalid value for %s: %q (expected %d..%d)", key, value, config.MinHandoffTokenCap, config.MaxHandoffTokenCap)
				}
				cfg.Compaction.HandoffTokenCap = tokens
				return nil
			},
		},
		{
			key:  "notifications.enabled",
			read: func(cfg config.Config) any { return cfg.Notifications.IsEnabled() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.Enabled = &v
				return nil
			},
		},
		{
			key:  "notifications.method",
			read: func(cfg config.Config) any { return string(cfg.Notifications.EffectiveMethod()) },
			apply: func(cfg *config.Config, _, value string) error {
				method := config.NotificationMethod(strings.ToLower(strings.TrimSpace(value)))
				if !config.ValidNotificationMethod(method) {
					return fmt.Errorf("invalid notifications.method %q (expected auto, osc9, osc777, bel, or off)", value)
				}
				cfg.Notifications.Method = method
				return nil
			},
		},
		{
			key:  "notifications.only_when_unfocused",
			read: func(cfg config.Config) any { return cfg.Notifications.EffectiveOnlyWhenUnfocused() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.OnlyWhenUnfocused = &v
				return nil
			},
		},
		{
			key:  "notifications.tmux_passthrough",
			read: func(cfg config.Config) any { return cfg.Notifications.EffectiveTmuxPassthrough() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.TmuxPassthrough = &v
				return nil
			},
		},
		{
			key:  "notifications.on_complete",
			read: func(cfg config.Config) any { return cfg.Notifications.EffectiveOnComplete() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.OnComplete = &v
				return nil
			},
		},
		{
			key:  "notifications.on_failure",
			read: func(cfg config.Config) any { return cfg.Notifications.EffectiveOnFailure() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.OnFailure = &v
				return nil
			},
		},
		{
			key:  "notifications.on_prompt",
			read: func(cfg config.Config) any { return cfg.Notifications.EffectiveOnPrompt() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Notifications.OnPrompt = &v
				return nil
			},
		},
		{
			key:  "server.host",
			read: func(cfg config.Config) any { return cfg.Server.EffectiveHost() },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.Server.Host = value
				return nil
			},
		},
		{
			key:  "server.port",
			read: func(cfg config.Config) any { return cfg.Server.Port },
			apply: func(cfg *config.Config, key, value string) error {
				port, err := strconv.Atoi(value)
				if err != nil || port < 0 || port > 65535 {
					return fmt.Errorf("invalid port for %s: %q", key, value)
				}
				cfg.Server.Port = port
				return nil
			},
		},
		{
			key:  "server.tls_cert_file",
			read: func(cfg config.Config) any { return cfg.Server.TLSCertFile },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.Server.TLSCertFile = value
				return nil
			},
		},
		{
			key:  "server.tls_key_file",
			read: func(cfg config.Config) any { return cfg.Server.TLSKeyFile },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.Server.TLSKeyFile = value
				return nil
			},
		},
		{
			key:  "server.tailscale_serve",
			read: func(cfg config.Config) any { return cfg.Server.TailscaleServe },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Server.TailscaleServe = v
				return nil
			},
		},
		{
			key:  "server.tailscale_serve_port",
			read: func(cfg config.Config) any { return cfg.Server.TailscaleServePort },
			apply: func(cfg *config.Config, key, value string) error {
				port, err := strconv.Atoi(value)
				if err != nil || port < 0 || port > 65535 {
					return fmt.Errorf("invalid port for %s: %q", key, value)
				}
				cfg.Server.TailscaleServePort = port
				return nil
			},
		},
		{
			key:  "diagnostics.otlp_endpoint",
			read: func(cfg config.Config) any { return cfg.Diagnostics.OTLPEndpoint },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.Diagnostics.OTLPEndpoint = value
				return nil
			},
		},
		{
			key:  "diagnostics.keep_awake",
			read: func(cfg config.Config) any { return cfg.Diagnostics.KeepAwakeEnabled() },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.Diagnostics.KeepAwake = &v
				return nil
			},
		},
		{
			key:  "diagnostics.prune_interval_hours",
			read: func(cfg config.Config) any { return int(cfg.Diagnostics.EffectivePruneInterval().Hours()) },
			apply: func(cfg *config.Config, key, value string) error {
				hours, err := strconv.Atoi(value)
				if err != nil || hours <= 0 {
					return fmt.Errorf("invalid positive hours for %s: %q", key, value)
				}
				cfg.Diagnostics.PruneIntervalHours = hours
				return nil
			},
		},
		{
			key:  "diagnostics.outbox_retention_hours",
			read: func(cfg config.Config) any { return int(cfg.Diagnostics.EffectiveOutboxRetention().Hours()) },
			apply: func(cfg *config.Config, key, value string) error {
				hours, err := strconv.Atoi(value)
				if err != nil || hours <= 0 {
					return fmt.Errorf("invalid positive hours for %s: %q", key, value)
				}
				cfg.Diagnostics.OutboxRetentionHours = hours
				return nil
			},
		},
		{
			key:  "diagnostics.tool_payload_retention_days",
			read: func(cfg config.Config) any { return int(cfg.Diagnostics.EffectiveToolPayloadRetention().Hours() / 24) },
			apply: func(cfg *config.Config, key, value string) error {
				days, err := strconv.Atoi(value)
				if err != nil || days <= 0 {
					return fmt.Errorf("invalid positive days for %s: %q", key, value)
				}
				cfg.Diagnostics.ToolPayloadRetentionDays = days
				return nil
			},
		},
		{
			key:  "text_generation.provider",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Provider },
			apply: func(cfg *config.Config, _, value string) error {
				if !config.ValidTextGenerationProvider(value) {
					return fmt.Errorf("invalid text_generation.provider %q", value)
				}
				cfg.TextGeneration.Provider = strings.ToLower(strings.TrimSpace(value))
				return nil
			},
		},
		{
			key:  "text_generation.base_url",
			read: func(cfg config.Config) any { return cfg.TextGeneration.BaseURL },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.BaseURL = value
				return nil
			},
		},
		{
			key:  "text_generation.api_key_env",
			read: func(cfg config.Config) any { return cfg.TextGeneration.APIKeyEnv },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.APIKeyEnv = value
				return nil
			},
		},
		{
			key:  "text_generation.api_key_ref",
			read: func(cfg config.Config) any { return string(cfg.TextGeneration.APIKeyRef) },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.APIKeyRef = domain.SecretRef(value)
				return nil
			},
		},
		{
			key:  "text_generation.model",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Model },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Model = value
				return nil
			},
		},
		{
			key:  "text_generation.models.default",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.Default },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.Default = value
				return nil
			},
		},
		{
			key:  "text_generation.models.thread_title",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.ThreadTitle },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.ThreadTitle = value
				return nil
			},
		},
		{
			key:  "text_generation.models.pr_guide",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.PRGuide },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.PRGuide = value
				return nil
			},
		},
		{
			key:  "text_generation.models.commit",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.Commit },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.Commit = value
				return nil
			},
		},
		{
			key:  "text_generation.models.branch",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.Branch },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.Branch = value
				return nil
			},
		},
		{
			key:  "text_generation.models.pr_copy",
			read: func(cfg config.Config) any { return cfg.TextGeneration.Models.PRCopy },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.TextGeneration.Models.PRCopy = value
				return nil
			},
		},
		{
			key:  "mcp.bind_address",
			read: func(cfg config.Config) any { return cfg.MCP.BindAddress },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.MCP.BindAddress = strings.TrimSpace(value)
				return nil
			},
		},
		{
			key:  "mcp.port",
			read: func(cfg config.Config) any { return cfg.MCP.Port },
			apply: func(cfg *config.Config, key, value string) error {
				port, err := strconv.Atoi(value)
				if err != nil || port < 0 || port > 65535 {
					return fmt.Errorf("invalid port for %s: %q (expected 0..65535)", key, value)
				}
				cfg.MCP.Port = port
				return nil
			},
		},
		{
			key:  "mcp.allow_local_webhooks",
			read: func(cfg config.Config) any { return cfg.MCP.AllowLocalWebhooks },
			apply: func(cfg *config.Config, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				cfg.MCP.AllowLocalWebhooks = v
				return nil
			},
		},
		{
			key:  "vcs.fetch_interval_seconds",
			read: func(cfg config.Config) any { return int(cfg.VCS.EffectiveFetchInterval().Seconds()) },
			apply: func(cfg *config.Config, key, value string) error {
				secs, err := strconv.Atoi(strings.TrimSpace(value))
				if err != nil || secs < 0 {
					return fmt.Errorf("invalid %s: %q (expected integer >= 0)", key, value)
				}
				cfg.VCS.FetchIntervalSeconds = &secs
				return nil
			},
		},
		{
			key:  "db_path",
			read: func(cfg config.Config) any { return cfg.EffectiveDBPath() },
			apply: func(cfg *config.Config, _, value string) error {
				if value == "" {
					return fmt.Errorf("db_path must not be empty")
				}
				path, err := filepath.Abs(value)
				if err != nil {
					return err
				}
				cfg.DBPath = path
				return nil
			},
		},
		{
			key:  "custom_instructions",
			read: func(cfg config.Config) any { return cfg.CustomInstructions },
			apply: func(cfg *config.Config, _, value string) error {
				cfg.CustomInstructions = value
				return nil
			},
		},
	}
}

func providerConfigFieldSpecs() []providerConfigFieldSpec {
	return []providerConfigFieldSpec{
		{
			field: "default_model",
			read:  func(p config.ProviderInstanceConfig) any { return p.DefaultModel },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.DefaultModel = value
				return nil
			},
		},
		{
			field:    "models",
			readOnly: true,
			read:     func(p config.ProviderInstanceConfig) any { return p.Models },
		},
		{
			field: "hidden_models",
			read:  func(p config.ProviderInstanceConfig) any { return p.HiddenModels },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.HiddenModels = parseCommaSeparatedList(value)
				return nil
			},
		},
		{
			field: "model_order",
			read:  func(p config.ProviderInstanceConfig) any { return p.ModelOrder },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.ModelOrder = parseCommaSeparatedList(value)
				return nil
			},
		},
		{
			field: "command",
			read:  func(p config.ProviderInstanceConfig) any { return p.Command },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, key, value string) error {
				if value == "" {
					return fmt.Errorf("%s must not be empty", key)
				}
				command, err := commandPath(value)
				if err != nil {
					return err
				}
				p.Command = command
				return nil
			},
		},
		{
			field: "display_name",
			read:  func(p config.ProviderInstanceConfig) any { return p.DisplayName },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.DisplayName = value
				return nil
			},
		},
		{
			field: "enabled",
			read:  func(p config.ProviderInstanceConfig) any { return p.IsEnabled() },
			apply: func(cfg *config.Config, id domain.ProviderInstanceID, p *config.ProviderInstanceConfig, key, value string) error {
				v, err := parseBoolConfigValue(key, value)
				if err != nil {
					return err
				}
				p.Enabled = &v
				cfg.Providers[id] = *p
				reconcileDefaultProvider(cfg)
				return nil
			},
		},
		{
			field: "workdir",
			read:  func(p config.ProviderInstanceConfig) any { return p.Workdir },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.Workdir = value
				return nil
			},
		},
		{
			field: "auth_method",
			read:  func(p config.ProviderInstanceConfig) any { return p.AuthMethod },
			apply: func(_ *config.Config, _ domain.ProviderInstanceID, p *config.ProviderInstanceConfig, _, value string) error {
				p.AuthMethod = value
				return nil
			},
		},
	}
}

func supportedConfigKeys() []string {
	specs := configSetSpecs()
	provFields := providerConfigFieldSpecs()
	keys := make([]string, 0, len(specs)+len(provFields))
	for _, spec := range specs {
		if spec.readOnly {
			continue
		}
		keys = append(keys, spec.key)
	}
	for _, pf := range provFields {
		if pf.readOnly {
			continue
		}
		keys = append(keys, "providers.<id>."+pf.field)
	}
	return keys
}

func supportedConfigGetKeys() []string {
	specs := configSetSpecs()
	provFields := providerConfigFieldSpecs()
	keys := make([]string, 0, len(specs)+len(provFields))
	for _, spec := range specs {
		keys = append(keys, spec.key)
	}
	for _, pf := range provFields {
		keys = append(keys, "providers.<id>."+pf.field)
	}
	return keys
}

func formatConfigSetLong() string {
	keys := supportedConfigKeys()
	var b strings.Builder
	b.WriteString("Set a configuration key in config.toml. Supported keys:\n")
	lineLen := 0
	for i, k := range keys {
		sep := ", "
		if i == len(keys)-1 {
			sep = ""
		}
		token := k + sep
		if lineLen == 0 {
			b.WriteString("  ")
			b.WriteString(token)
			lineLen = 2 + len(token)
			continue
		}
		if lineLen+len(token) > 84 {
			b.WriteByte('\n')
			b.WriteString("  ")
			b.WriteString(token)
			lineLen = 2 + len(token)
			continue
		}
		b.WriteString(token)
		lineLen += len(token)
	}
	return b.String()
}

func applyConfigSet(cfg *config.Config, key, value string) error {
	normalized := strings.ToLower(strings.TrimSpace(key))
	for _, spec := range configSetSpecs() {
		if spec.readOnly {
			continue
		}
		if normalized == spec.key || slices.Contains(spec.aliases, normalized) {
			return spec.apply(cfg, key, value)
		}
	}

	if rest, ok := strings.CutPrefix(key, "providers."); ok {
		parts := strings.SplitN(rest, ".", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
			id := domain.ProviderInstanceID(strings.TrimSpace(parts[0]))
			field := strings.ToLower(strings.TrimSpace(parts[1]))
			p, exists := cfg.ProviderForEdit(id)
			if !exists {
				return fmt.Errorf("provider %q is not configured", id)
			}
			provFields := providerConfigFieldSpecs()
			names := make([]string, 0, len(provFields))
			for _, pf := range provFields {
				if pf.readOnly {
					continue
				}
				names = append(names, pf.field)
				if pf.field == field {
					if err := pf.apply(cfg, id, &p, key, value); err != nil {
						return err
					}
					cfg.Providers[id] = p
					return nil
				}
			}
			return fmt.Errorf("unsupported provider config field %q (expected %s)", field, strings.Join(names, ", "))
		}
	}

	return fmt.Errorf("unknown config key %q (supported: %s)", key, strings.Join(supportedConfigKeys(), ", "))
}

func initConfig(cmd *cobra.Command, homeDir string, force bool) (config.Config, error) {
	c, err := client.Dial(cmd.Context(), homeDir)
	if errors.Is(err, client.ErrStopped) {
		return config.Init(homeDir, force)
	}
	if err != nil {
		return config.Config{}, err
	}
	defer c.Close()
	cfg := config.DefaultConfig(homeDir)
	cfg.Explicit = config.GlobalExplicit{Tracked: true}
	data, err := config.Encode(cfg)
	if err != nil {
		return config.Config{}, err
	}
	res, err := rpc.SaveConfig.Invoke(cmd.Context(), c, rpc.SaveConfigInput{
		Data:       string(data),
		CreateOnly: !force,
	})
	if err != nil {
		return config.Config{}, err
	}
	if res.RestartRequired {
		fmt.Fprintln(cmd.ErrOrStderr(), "Saved. Run xocode server restart after current work finishes to apply all settings.")
	}
	return cfg, nil
}

const maxConfigUpdateRetries = 16

func (s *rootState) mutateConfig(cmd *cobra.Command, fn func(*config.Config) error) (config.Config, error) {
	home, err := s.home()
	if err != nil {
		return config.Config{}, err
	}
	if strings.TrimSpace(s.envName) != "" {
		var updated config.Config
		err := s.withClient(cmd, func(ctx context.Context, c *client.Client) error {
			remoteHome := ""
			if remoteCfg, cfgErr := c.Config(ctx); cfgErr == nil {
				remoteHome = remoteCfg.HomeDir
			}
			var mutateErr error
			updated, mutateErr = mutateConfigWithClient(cmd, c, remoteHome, fn)
			return mutateErr
		})
		return updated, err
	}
	return mutateConfig(cmd, home, fn)
}

func mutateConfig(cmd *cobra.Command, homeDir string, fn func(*config.Config) error) (config.Config, error) {
	c, err := client.Dial(cmd.Context(), homeDir)
	if errors.Is(err, client.ErrStopped) {
		return config.Update(homeDir, fn)
	}
	if err != nil {
		return config.Config{}, err
	}
	defer c.Close()
	return mutateConfigWithClient(cmd, c, homeDir, fn)
}

func mutateConfigWithClient(cmd *cobra.Command, c *client.Client, homeDir string, fn func(*config.Config) error) (config.Config, error) {
	for range maxConfigUpdateRetries {
		snap, err := rpc.ConfigForEdit.Invoke(cmd.Context(), c, rpc.Empty{})
		if err != nil {
			return config.Config{}, err
		}
		var cfg config.Config
		md, err := toml.Decode(snap.Data, &cfg)
		if err != nil {
			return config.Config{}, err
		}
		cfg.Explicit = config.ExplicitFromMetaData(md)
		if cfg.Providers == nil {
			cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
		}
		cfg.HomeDir = homeDir
		prevProvider := cfg.Defaults.Provider
		prevModel := cfg.Defaults.Model
		prevUseWorktree := cfg.Defaults.UseWorktree
		prevStartFromOrigin := cfg.NewWorktreesStartFromOrigin
		if err := fn(&cfg); err != nil {
			return config.Config{}, err
		}
		if cfg.Defaults.Provider != prevProvider {
			cfg.Explicit.Provider = cfg.Defaults.Provider != ""
		}
		if cfg.Defaults.Model != prevModel {
			cfg.Explicit.Model = cfg.Defaults.Model != ""
		}
		if cfg.Defaults.UseWorktree != prevUseWorktree {
			cfg.Explicit.UseWorktree = true
		}
		if cfg.NewWorktreesStartFromOrigin != prevStartFromOrigin {
			cfg.Explicit.StartFromOrigin = true
		}
		data, err := config.Encode(cfg)
		if err != nil {
			return config.Config{}, err
		}
		res, err := rpc.SaveConfig.Invoke(cmd.Context(), c, rpc.SaveConfigInput{
			Data:         string(data),
			ExpectedHash: snap.Hash,
		})
		if errors.Is(err, config.ErrConfigConflict) {
			continue
		}
		if err != nil {
			return config.Config{}, err
		}
		if res.RestartRequired {
			fmt.Fprintln(cmd.ErrOrStderr(), "Saved. Run xocode server restart after current work finishes to apply all settings.")
		}
		return cfg, nil
	}
	return config.Config{}, config.ErrConfigConflict
}
