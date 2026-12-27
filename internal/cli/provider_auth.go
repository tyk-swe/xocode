package cli

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	"github.com/tyk-swe/xocode/internal/provider/claude"
	"github.com/tyk-swe/xocode/internal/provider/codex"
	"github.com/tyk-swe/xocode/internal/provider/pi"
	"github.com/tyk-swe/xocode/internal/secrets"
)

func newProviderAddCmd(st *rootState) *cobra.Command {
	var (
		driverFlag       string
		commandFlag      string
		argsFlag         []string
		displayNameFlag  string
		defaultModelFlag string
		modelsFlag       []string
		envFlag          []string
		secretEnvFlag    []string
		configDirFlag    string
		shadowHomeFlag   string
		workdirFlag      string
		authMethodFlag   string
	)

	cmd := &cobra.Command{
		Use:   "add <id>",
		Short: "Register a Claude, Codex, or ACP provider instance in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			driver := domain.ProviderDriverKind(strings.ToLower(strings.TrimSpace(driverFlag)))
			if !config.ValidDriver(driver) {
				return fmt.Errorf("unsupported --driver %q (expected claude, codex, or acp)", driverFlag)
			}
			var command string
			if strings.TrimSpace(commandFlag) != "" {
				resolved, err := commandPath(commandFlag)
				if err != nil {
					return err
				}
				command = resolved
			} else if driver.SpeaksACP() {
				return fmt.Errorf("--command is required for %s providers", driver)
			}

			envMap, err := parseKeyValuePairs(envFlag, "--env")
			if err != nil {
				return err
			}
			secretPairs, err := parseKeyValuePairs(secretEnvFlag, "--secret-env")
			if err != nil {
				return err
			}

			configDir := strings.TrimSpace(configDirFlag)
			shadowHome := strings.TrimSpace(shadowHomeFlag)
			if shadowHome != "" && driver != domain.DriverCodex {
				return fmt.Errorf("--shadow-home is only supported for --driver codex")
			}

			var models []string
			for _, raw := range modelsFlag {
				if slug := strings.TrimSpace(raw); slug != "" && !slices.Contains(models, slug) {
					models = append(models, slug)
				}
			}

			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}

			var secretEnv map[string]domain.SecretRef
			if len(secretPairs) > 0 {
				var secretStore *secrets.Store
				secretEnv = make(map[string]domain.SecretRef, len(secretPairs))
				for k, v := range secretPairs {
					ref, isRef, err := secrets.ParseSecretRef(v)
					if err != nil {
						return fmt.Errorf("invalid secret reference for %s: %w", k, err)
					}
					if isRef {
						secretEnv[k] = ref
						continue
					}
					if secretStore == nil {
						secretStore, err = secrets.New(homeDir, secrets.NewOnePassword(os.Getenv))
						if err != nil {
							return err
						}
					}
					stored, err := secretStore.Put(cmd.Context(), v)
					if err != nil {
						return fmt.Errorf("store secret for %s: %w", k, err)
					}
					secretEnv[k] = stored
				}
			}

			if driver == domain.DriverCodex && shadowHome != "" {
				baseHome := provider.ResolveCodexBaseHome(configDir, envMap)
				if _, err := provider.PrepareCodexShadowHome(shadowHome, baseHome); err != nil {
					return err
				}
			}

			enabled := true
			entry := config.ProviderInstanceConfig{
				Driver:       driver,
				DisplayName:  cmp.Or(strings.TrimSpace(displayNameFlag), string(id)),
				Enabled:      &enabled,
				Command:      command,
				Args:         slices.Clone(argsFlag),
				Env:          envMap,
				SecretEnv:    secretEnv,
				ConfigDir:    configDir,
				ShadowHome:   shadowHome,
				DefaultModel: strings.TrimSpace(defaultModelFlag),
				Models:       models,
				Workdir:      strings.TrimSpace(workdirFlag),
				AuthMethod:   strings.TrimSpace(authMethodFlag),
			}
			cfg, err := mutateConfig(cmd, homeDir, func(cfg *config.Config) error {
				if cfg.Providers == nil {
					cfg.Providers = make(map[domain.ProviderInstanceID]config.ProviderInstanceConfig)
				}
				cfg.Providers[id] = entry
				return nil
			})
			if err != nil {
				return err
			}

			return st.writeResult(cmd, map[string]any{
				"id":         id,
				"driver":     driver,
				"configPath": config.ConfigPath(cfg.HomeDir),
				"provider":   entry,
			}, "Saved %s provider %q to %s\n", driver, id, config.ConfigPath(cfg.HomeDir))
		},
	}

	cmd.Flags().StringVar(&driverFlag, "driver", "", "Provider driver: claude, codex, or acp (required)")
	cmd.Flags().StringVar(&commandFlag, "command", "", "Executable command (required for acp; optional override for claude/codex)")
	cmd.Flags().StringArrayVar(&argsFlag, "arg", nil, "Command-line argument (repeatable)")
	cmd.Flags().StringVar(&displayNameFlag, "display-name", "", "Human-friendly display name")
	cmd.Flags().StringVar(&defaultModelFlag, "default-model", "", "Default model ID")
	cmd.Flags().StringArrayVar(&modelsFlag, "model", nil, "Configured model ID (repeatable)")
	cmd.Flags().StringArrayVar(&envFlag, "env", nil, "Environment variable in KEY=VALUE format (repeatable)")
	cmd.Flags().StringArrayVar(&secretEnvFlag, "secret-env", nil, "Secret-backed environment variable in KEY=VALUE, KEY=sec_..., or KEY=op://... format")
	cmd.Flags().StringVar(&configDirFlag, "config-dir", "", "Isolated config directory (CLAUDE_CONFIG_DIR for claude, base CODEX_HOME for codex)")
	cmd.Flags().StringVar(&shadowHomeFlag, "shadow-home", "", "Codex shadow home directory (isolates credentials while sharing session history)")
	cmd.Flags().StringVar(&workdirFlag, "workdir", "", "Optional default working directory")
	cmd.Flags().StringVar(&authMethodFlag, "auth-method", "", "Optional ACP authentication method ID")
	_ = cmd.MarkFlagRequired("driver")
	return cmd
}

func newProviderLoginCmd(st *rootState) *cobra.Command {
	var (
		methodFlag     string
		saveMethodFlag bool
	)

	cmd := &cobra.Command{
		Use:               "login <id>",
		Short:             "Sign in interactively to a Claude, Codex, or ACP provider instance",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeProviderArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, secretStore, pcfg, err := loadProviderForAuth(homeDir, id)
			if err != nil {
				return err
			}
			plan, err := app.BuildProviderLoginPlan(cmd.Context(), id, pcfg, secretStore)
			if err != nil {
				return err
			}

			var authRes provider.AuthResult
			switch plan.Mode {
			case "cli":
				if err := runInteractiveCommand(cmd, plan.Command, plan.Args, plan.Env, plan.Dir); err != nil {
					return fmt.Errorf("%s login failed: %w", id, err)
				}
			case "acp":
				chosen, err := pickACPAuthMethod(cmd, id, plan.AuthMethods, strings.TrimSpace(methodFlag))
				if err != nil {
					return err
				}
				switch {
				case chosen.Command != "":
					if err := confirmTerminalAuthCommand(cmd, id, chosen.Command, chosen.Args); err != nil {
						return err
					}
					isoOverrides, _, err := app.ProviderIsolationEnvOverrides(pcfg)
					if err != nil {
						return err
					}
					if err := runInteractiveCommand(cmd, chosen.Command, chosen.Args, app.FormatEnvOverrides(isoOverrides), plan.Dir); err != nil {
						return fmt.Errorf("%s auth command failed: %w", id, err)
					}
					authRes.MethodID = chosen.ID
				case chosen.EnvVar != "" && !providerHasEnvVar(pcfg, chosen.EnvVar):
					token, err := promptSecretValue(cmd, chosen.EnvVar)
					if err != nil {
						return err
					}
					ref, isRef, err := secrets.ParseSecretRef(token)
					if err != nil {
						return fmt.Errorf("invalid secret reference for %s: %w", chosen.EnvVar, err)
					}
					if !isRef {
						ref, err = secretStore.Put(cmd.Context(), token)
						if err != nil {
							return fmt.Errorf("store secret for %s: %w", chosen.EnvVar, err)
						}
					}
					if _, err := mutateConfig(cmd, cfg.HomeDir, func(c *config.Config) error {
						p, ok := c.ProviderForEdit(id)
						if !ok {
							return fmt.Errorf("provider %q is not configured", id)
						}
						if p.SecretEnv == nil {
							p.SecretEnv = make(map[string]domain.SecretRef)
						}
						p.SecretEnv[chosen.EnvVar] = ref
						c.Providers[id] = p
						return nil
					}); err != nil {
						return err
					}
					authRes.MethodID = chosen.ID
					_, _, pcfg, _ = loadProviderForAuth(homeDir, id)
				default:
					envMap, _, err := app.ResolveProviderEnv(cmd.Context(), pcfg, secretStore)
					if err != nil {
						return err
					}
					resolved := pcfg
					resolved.Env = envMap
					adapter := acp.NewAdapterFromConfig(id, resolved)
					authRes, err = adapter.Authenticate(cmd.Context(), chosen.ID)
					if err != nil {
						return err
					}
					if saveMethodFlag && strings.TrimSpace(chosen.ID) != "" {
						_, _ = mutateConfig(cmd, cfg.HomeDir, func(c *config.Config) error {
							p, ok := c.ProviderForEdit(id)
							if !ok {
								return nil
							}
							p.AuthMethod = chosen.ID
							c.Providers[id] = p
							return nil
						})
						pcfg.AuthMethod = chosen.ID
					}
				}
			default:
				return fmt.Errorf("unsupported login mode %q for provider %q", plan.Mode, id)
			}

			probe := probeProviderAfterAuth(cmd.Context(), st, cmd, id, pcfg, secretStore)
			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"id":     id,
					"auth":   authRes,
					"probe":  probe,
					"status": providerProbeStatus(pcfg.IsEnabled(), probe.Installed, probe.Available),
				})
			}
			out := cmd.OutOrStdout()
			if authRes.URL != "" {
				fmt.Fprintf(out, "Sign-in URL: %s\n", authRes.URL)
			}
			if authRes.VerificationURI != "" && authRes.UserCode != "" {
				fmt.Fprintf(out, "Verify at %s with code %s\n", authRes.VerificationURI, authRes.UserCode)
			}
			if authRes.Message != "" {
				fmt.Fprintln(out, authRes.Message)
			}
			status := providerProbeStatus(pcfg.IsEnabled(), probe.Installed, probe.Available)
			fmt.Fprintf(out, "Provider %q status: %s", id, status)
			if detail := cmp.Or(probe.Error, probe.Detail); detail != "" {
				fmt.Fprintf(out, " (%s)", detail)
			}
			fmt.Fprintln(out)
			return nil
		},
	}

	cmd.Flags().StringVar(&methodFlag, "method", "", "ACP authentication method ID")
	cmd.Flags().BoolVar(&saveMethodFlag, "save-method", true, "Save the selected ACP auth_method in config.toml")
	return cmd
}

func newProviderLogoutCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "logout <id>",
		Short:             "Sign out of a configured Claude, Codex, or ACP provider instance",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeProviderArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ProviderInstanceID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("provider id must not be empty")
			}
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}
			_, secretStore, pcfg, err := loadProviderForAuth(homeDir, id)
			if err != nil {
				return err
			}
			switch pcfg.Driver {
			case domain.DriverClaude:
				overrides, _, err := app.ProviderIsolationEnvOverrides(pcfg)
				if err != nil {
					return err
				}
				bin := cmp.Or(strings.TrimSpace(pcfg.Command), "claude")
				if err := runInteractiveCommand(cmd, bin, []string{"logout"}, app.FormatEnvOverrides(overrides), strings.TrimSpace(pcfg.Workdir)); err != nil {
					return fmt.Errorf("%s logout failed: %w", id, err)
				}
			case domain.DriverCodex:
				overrides, _, err := app.ProviderIsolationEnvOverrides(pcfg)
				if err != nil {
					return err
				}
				bin := cmp.Or(strings.TrimSpace(pcfg.Command), "codex")
				if err := runInteractiveCommand(cmd, bin, []string{"logout"}, app.FormatEnvOverrides(overrides), strings.TrimSpace(pcfg.Workdir)); err != nil {
					return fmt.Errorf("%s logout failed: %w", id, err)
				}
			default:
				if !pcfg.Driver.SpeaksACP() {
					return fmt.Errorf("provider %q (driver %q) does not support logout", id, pcfg.Driver)
				}
				envMap, _, err := app.ResolveProviderEnv(cmd.Context(), pcfg, secretStore)
				if err != nil {
					return err
				}
				resolved := pcfg
				resolved.Env = envMap
				adapter := acp.NewAdapterFromConfig(id, resolved)
				if err := adapter.Logout(cmd.Context()); err != nil {
					return err
				}
			}

			probe := probeProviderAfterAuth(cmd.Context(), st, cmd, id, pcfg, secretStore)
			return st.writeResult(cmd, map[string]any{
				"id":        id,
				"loggedOut": true,
				"probe":     probe,
			}, "Signed out of provider %q\n", id)
		},
	}
}

func loadProviderForAuth(homeDir string, id domain.ProviderInstanceID) (config.Config, *secrets.Store, config.ProviderInstanceConfig, error) {
	saved, err := config.LoadFromDir(homeDir)
	if err != nil {
		return config.Config{}, nil, config.ProviderInstanceConfig{}, err
	}
	effective := saved.WithLocalProviders(saved.DiscoverLocalProviders())
	pcfg, ok := effective.Providers[id]
	if !ok {
		return config.Config{}, nil, config.ProviderInstanceConfig{}, fmt.Errorf("provider %q is not configured", id)
	}
	secretStore, err := secrets.New(homeDir, secrets.NewOnePassword(os.Getenv))
	if err != nil {
		return config.Config{}, nil, config.ProviderInstanceConfig{}, err
	}
	return saved, secretStore, pcfg, nil
}

func runInteractiveCommand(cmd *cobra.Command, binary string, args, envOverrides []string, dir string) error {
	c := exec.CommandContext(cmd.Context(), binary, args...)
	c.Stdin = cmd.InOrStdin()
	c.Stdout = cmd.OutOrStdout()
	c.Stderr = cmd.ErrOrStderr()
	if len(envOverrides) > 0 {
		overrides := make(map[string]string, len(envOverrides))
		for _, entry := range envOverrides {
			if k, v, ok := strings.Cut(entry, "="); ok && k != "" {
				overrides[k] = v
			}
		}
		c.Env = provider.MergeEnv(os.Environ(), overrides)
	}
	if dir != "" {
		c.Dir = dir
	}
	return c.Run()
}

func formatCommandDisplay(binary string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, quoteCommandPart(binary))
	for _, arg := range args {
		parts = append(parts, quoteCommandPart(arg))
	}
	return strings.Join(parts, " ")
}

func quoteCommandPart(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\n\"'") {
		return strconv.Quote(s)
	}
	return s
}

func confirmTerminalAuthCommand(cmd *cobra.Command, id domain.ProviderInstanceID, binary string, args []string) error {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Agent %q requested running a local command to sign in:\n  %s\nRun this command? [y/N]: ", id, formatCommandDisplay(binary, args))
	reader := bufio.NewReader(cmd.InOrStdin())
	raw, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return fmt.Errorf("read confirmation for %s auth command: %w", id, err)
	}
	answer := strings.ToLower(strings.TrimSpace(raw))
	if answer != "y" && answer != "yes" {
		return fmt.Errorf("cancelled terminal auth command for %s", id)
	}
	return nil
}

func pickACPAuthMethod(cmd *cobra.Command, id domain.ProviderInstanceID, methods []provider.AuthMethodInfo, explicit string) (provider.AuthMethodInfo, error) {
	if explicit != "" {
		for _, m := range methods {
			if m.ID == explicit {
				return m, nil
			}
		}
		if len(methods) == 0 {
			return provider.AuthMethodInfo{ID: explicit, Name: explicit}, nil
		}
		ids := make([]string, len(methods))
		for i, m := range methods {
			ids[i] = m.ID
		}
		return provider.AuthMethodInfo{}, fmt.Errorf("provider %q does not advertise auth method %q (available: %s)", id, explicit, strings.Join(ids, ", "))
	}
	if len(methods) == 0 {
		return provider.AuthMethodInfo{}, nil
	}
	if len(methods) == 1 {
		return methods[0], nil
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Select an authentication method for %s:\n", id)
	for i, m := range methods {
		line := fmt.Sprintf("  %d) %s (%s)", i+1, m.Name, m.ID)
		if m.Type != "" {
			line += " [" + m.Type + "]"
		}
		if m.Description != "" {
			line += " - " + m.Description
		}
		if m.Command != "" {
			line += " (runs: " + formatCommandDisplay(m.Command, m.Args) + ")"
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintf(out, "Enter choice [1-%d]: ", len(methods))
	reader := bufio.NewReader(cmd.InOrStdin())
	raw, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return provider.AuthMethodInfo{}, fmt.Errorf("read auth method choice: %w", err)
	}
	choice := strings.TrimSpace(raw)
	if choice == "" {
		return provider.AuthMethodInfo{}, fmt.Errorf("no authentication method selected")
	}
	if idx, err := strconv.Atoi(choice); err == nil && idx >= 1 && idx <= len(methods) {
		return methods[idx-1], nil
	}
	for _, m := range methods {
		if m.ID == choice {
			return m, nil
		}
	}
	return provider.AuthMethodInfo{}, fmt.Errorf("invalid authentication method selection %q", choice)
}

func promptSecretValue(cmd *cobra.Command, envVar string) (string, error) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Enter value for %s (stored securely in secret store): ", envVar)
	var raw string
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(f.Fd()) {
		b, err := term.ReadPassword(f.Fd())
		fmt.Fprintln(out)
		if err != nil {
			return "", fmt.Errorf("read secret %s: %w", envVar, err)
		}
		raw = string(b)
	} else {
		reader := bufio.NewReader(cmd.InOrStdin())
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return "", fmt.Errorf("read secret %s: %w", envVar, err)
		}
		raw = line
	}
	val := strings.TrimSpace(raw)
	if val == "" {
		return "", fmt.Errorf("%s must not be empty", envVar)
	}
	return val, nil
}

func providerHasEnvVar(pcfg config.ProviderInstanceConfig, key string) bool {
	if strings.TrimSpace(pcfg.Env[key]) != "" {
		return true
	}
	if strings.TrimSpace(string(pcfg.SecretEnv[key])) != "" {
		return true
	}
	return strings.TrimSpace(os.Getenv(key)) != ""
}

func probeProviderAfterAuth(ctx context.Context, st *rootState, cmd *cobra.Command, id domain.ProviderInstanceID, pcfg config.ProviderInstanceConfig, secretStore *secrets.Store) provider.ProbeResult {
	var serverProbe provider.ProbeResult
	if err := st.withClient(cmd, func(cctx context.Context, a *client.Client) error {
		res, err := a.ProbeProvider(cctx, id)
		if err != nil {
			return err
		}
		serverProbe = res
		return nil
	}); err == nil && serverProbe.InstanceID != "" {
		return serverProbe
	}
	envMap, sessionStoreKey, _ := app.ResolveProviderEnv(ctx, pcfg, secretStore)
	var env []string
	if len(envMap) > 0 {
		env = provider.MergeEnv(nil, envMap)
	}
	switch pcfg.Driver {
	case domain.DriverClaude:
		return claude.NewAdapter(claude.Config{
			InstanceID:      id,
			DisplayName:     pcfg.DisplayName,
			Binary:          pcfg.Command,
			ExtraArgs:       slices.Clone(pcfg.Args),
			Env:             env,
			SessionStoreKey: sessionStoreKey,
			DefaultModel:    pcfg.DefaultModel,
			Models:          slices.Clone(pcfg.Models),
		}).Probe(ctx)
	case domain.DriverCodex:
		return codex.NewAdapter(codex.Config{
			InstanceID:      id,
			DisplayName:     pcfg.DisplayName,
			Binary:          pcfg.Command,
			ExtraArgs:       slices.Clone(pcfg.Args),
			Env:             env,
			SessionStoreKey: sessionStoreKey,
			DefaultModel:    pcfg.DefaultModel,
			Models:          slices.Clone(pcfg.Models),
		}).Probe(ctx)
	case domain.DriverPi:
		return pi.NewAdapter(pi.Config{
			InstanceID:      id,
			DisplayName:     pcfg.DisplayName,
			Binary:          pcfg.Command,
			ExtraArgs:       slices.Clone(pcfg.Args),
			Env:             env,
			SessionStoreKey: sessionStoreKey,
			DefaultModel:    pcfg.DefaultModel,
			Models:          slices.Clone(pcfg.Models),
		}).Probe(ctx)
	default:
		if pcfg.Driver.SpeaksACP() {
			resolved := pcfg
			resolved.Env = envMap
			return acp.NewAdapterFromConfig(id, resolved).Probe(ctx)
		}
		return provider.ProbeResult{InstanceID: id, Driver: pcfg.Driver, DisplayName: pcfg.DisplayName}
	}
}
