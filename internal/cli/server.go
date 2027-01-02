package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/service"
)

func (s *rootState) home() (string, error) {
	dir, err := s.effectiveHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

func (s *rootState) localHomeDir() (string, error) {
	if strings.TrimSpace(s.envName) != "" {
		return "", fmt.Errorf("this command only runs locally, remove --env to continue")
	}
	return s.home()
}

func newServeCmd(s *rootState) *cobra.Command {
	var (
		hostFlag               string
		portFlag               int
		tlsCertFlag            string
		tlsKeyFlag             string
		originsFlag            []string
		tailscaleServeFlag     bool
		tailscaleServePortFlag int
	)
	cmd := &cobra.Command{Use: "serve", Short: "Run the server in the foreground", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		home, err := s.localHomeDir()
		if err != nil {
			return err
		}
		srv, err := server.StartWithConfig(cmd.Context(), home, server.ListenConfig{
			Host:               hostFlag,
			Port:               portFlag,
			TLSCertFile:        tlsCertFlag,
			TLSKeyFile:         tlsKeyFlag,
			AllowedOrigins:     originsFlag,
			TailscaleServe:     tailscaleServeFlag,
			TailscaleServePort: tailscaleServePortFlag,
		})
		if err != nil {
			return err
		}
		ep := srv.Endpoint()
		if ep.PublicURL != "" {
			log.Printf("xocode server ready (pid %d, local %s://%s:%d, tailscale %s)", os.Getpid(), ep.EffectiveScheme(), ep.DialHost(), ep.Port, ep.PublicURL)
		} else {
			log.Printf("xocode server ready (pid %d, %s://%s:%d)", os.Getpid(), ep.EffectiveScheme(), ep.DialHost(), ep.Port)
		}
		err = srv.Wait()
		log.Print("xocode server stopped")
		return err
	}}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Bind host (127.0.0.1, lan, tailscale, or explicit IP/hostname)")
	cmd.Flags().IntVar(&portFlag, "port", 0, "Fixed listen port (0 for ephemeral)")
	cmd.Flags().StringVar(&tlsCertFlag, "tls-cert", "", "Path to TLS certificate PEM file")
	cmd.Flags().StringVar(&tlsKeyFlag, "tls-key", "", "Path to TLS private key PEM file")
	cmd.Flags().StringSliceVar(&originsFlag, "allow-origin", nil, "Allowed HTTP Origin header values")
	cmd.Flags().BoolVar(&tailscaleServeFlag, "tailscale-serve", false, "Manage Tailscale Serve HTTPS proxying to the local loopback listener")
	cmd.Flags().IntVar(&tailscaleServePortFlag, "tailscale-serve-port", 0, "HTTPS port for managed Tailscale Serve (default 443)")
	return cmd
}

func newServiceCmd(s *rootState) *cobra.Command {
	var (
		platformFlag           string
		serviceDirFlag         string
		hostFlag               string
		portFlag               int
		tailscaleServeFlag     bool
		tailscaleServePortFlag int
		noActivateFlag         bool
	)
	group := &cobra.Command{
		Use:   "service",
		Short: "Install and manage xocode as an OS background service",
	}
	group.PersistentFlags().StringVar(&platformFlag, "platform", "", "Target OS service manager (linux, darwin, windows)")
	group.PersistentFlags().StringVar(&serviceDirFlag, "service-dir", "", "Override directory where the service definition is written")
	group.PersistentFlags().BoolVar(&noActivateFlag, "no-activate", false, "Write service definition without invoking systemctl/launchctl/schtasks")

	buildOpts := func() (service.Options, error) {
		home, err := s.localHomeDir()
		if err != nil {
			return service.Options{}, err
		}
		return service.Options{
			Platform:           platformFlag,
			HomeDir:            home,
			ServiceDir:         serviceDirFlag,
			Host:               hostFlag,
			Port:               portFlag,
			TailscaleServe:     tailscaleServeFlag,
			TailscaleServePort: tailscaleServePortFlag,
			SkipSystemCtl:      noActivateFlag,
		}, nil
	}

	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install xocode as a native OS background service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := buildOpts()
			if err != nil {
				return err
			}
			info, err := service.Install(cmd.Context(), opts)
			if err != nil {
				return err
			}
			return s.writeResult(cmd, info, "Installed %s service at %s (env: %s)\n", info.Platform, info.UnitPath, info.EnvFile)
		},
	}
	installCmd.Flags().StringVar(&hostFlag, "host", "", "Bind host for the background service (127.0.0.1, lan, tailscale)")
	installCmd.Flags().IntVar(&portFlag, "port", 0, "Fixed listen port for the background service")
	installCmd.Flags().BoolVar(&tailscaleServeFlag, "tailscale-serve", false, "Manage Tailscale Serve HTTPS proxying for the background service")
	installCmd.Flags().IntVar(&tailscaleServePortFlag, "tailscale-serve-port", 0, "HTTPS port for managed Tailscale Serve (default 443)")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show background service installation and status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := buildOpts()
			if err != nil {
				return err
			}
			info, err := service.Status(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if c, dialErr := client.Dial(cmd.Context(), opts.HomeDir); dialErr == nil {
				info.PublicURL = strings.TrimSpace(c.Endpoint().PublicURL)
				c.Close()
			}
			if info.PublicURL != "" {
				return s.writeResult(cmd, info, "Service (%s): installed=%t running=%t protected=%t public_url=%s unit=%s env=%s (%s)\n",
					info.Platform, info.Installed, info.Running, info.Protected, info.PublicURL, info.UnitPath, info.EnvFile, info.Detail)
			}
			return s.writeResult(cmd, info, "Service (%s): installed=%t running=%t protected=%t unit=%s env=%s (%s)\n",
				info.Platform, info.Installed, info.Running, info.Protected, info.UnitPath, info.EnvFile, info.Detail)
		},
	}

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the installed OS background service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := buildOpts()
			if err != nil {
				return err
			}
			info, err := service.Restart(cmd.Context(), opts)
			if err != nil {
				return err
			}
			return s.writeResult(cmd, info, "Restarted %s service (%s)\n", info.Platform, info.Detail)
		},
	}

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the installed OS background service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := buildOpts()
			if err != nil {
				return err
			}
			info, err := service.Uninstall(cmd.Context(), opts)
			if err != nil {
				return err
			}
			return s.writeResult(cmd, info, "Uninstalled %s service (%s)\n", info.Platform, info.UnitPath)
		},
	}

	protectCmd := &cobra.Command{
		Use:   "protect",
		Short: "Enable OS OOM protection for the background service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := buildOpts()
			if err != nil {
				return err
			}
			info, err := service.Protect(cmd.Context(), opts)
			if err != nil {
				return err
			}
			return s.writeResult(cmd, info, "Enabled OOM protection on %s service (%s)\n", info.Platform, info.UnitPath)
		},
	}
	protectCmd.Flags().StringVar(&hostFlag, "host", "", "Bind host for the background service")
	protectCmd.Flags().IntVar(&portFlag, "port", 0, "Fixed listen port for the background service")
	protectCmd.Flags().BoolVar(&tailscaleServeFlag, "tailscale-serve", false, "Manage Tailscale Serve HTTPS proxying for the background service")
	protectCmd.Flags().IntVar(&tailscaleServePortFlag, "tailscale-serve-port", 0, "HTTPS port for managed Tailscale Serve (default 443)")

	group.AddCommand(installCmd, statusCmd, restartCmd, uninstallCmd, protectCmd)
	return group
}

func newServerCmd(s *rootState) *cobra.Command {
	group := &cobra.Command{Use: "server", Short: "Manage the local xocode server"}
	for _, action := range []struct{ name, help string }{
		{"start", "Start the server or connect to the running one"},
		{"status", "Show whether the server is running"},
		{"stop", "Shut down the server and interrupt active work"},
		{"restart", "Stop the server and start it with the current environment"},
		{"logs", "Print the background server log"},
	} {
		group.AddCommand(&cobra.Command{Use: action.name, Short: action.help, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return s.manageServer(cmd, action.name)
		}})
	}
	return group
}

func (s *rootState) manageServer(cmd *cobra.Command, action string) error {
	home, err := s.localHomeDir()
	if err != nil {
		return err
	}
	if action == "logs" {
		f, err := os.Open(rpc.RunPath(home, "server.log"))
		if errors.Is(err, os.ErrNotExist) {
			return s.writeResult(cmd, []string{}, "No background server log yet.\n")
		}
		if err != nil {
			return err
		}
		defer f.Close()
		if s.asJSON {
			var lines []string
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				lines = append(lines, scanner.Text())
			}
			if err := scanner.Err(); err != nil {
				return err
			}
			return s.writeJSON(cmd, lines)
		}
		_, err = io.Copy(cmd.OutOrStdout(), f)
		return err
	}
	ctx := cmd.Context()
	if action == "stop" || action == "restart" {
		prior, err := client.Dial(ctx, home)
		switch {
		case err == nil:
			defer prior.Close()
			if err := prior.Stop(ctx); err != nil {
				return err
			}
		case !errors.Is(err, client.ErrStopped):
			return err
		default:
			busy, err := client.ServerLockHeld(home)
			if err != nil {
				return err
			}
			if busy {
				return errors.New("the server is starting or stopping, try again when it has finished")
			}
		}
		if action == "stop" {
			return s.writeResult(cmd, map[string]bool{"running": false}, "Server stopped\n")
		}
	}
	dial := client.Ensure
	if action == "status" {
		dial = client.Dial
	}
	c, err := dial(ctx, home)
	if errors.Is(err, client.ErrStopped) {
		busy, lockErr := client.ServerLockHeld(home)
		if lockErr != nil {
			return lockErr
		}
		if busy {
			return s.writeResult(cmd, map[string]bool{"running": false, "busy": true}, "Server starting or stopping\n")
		}
		return s.writeResult(cmd, map[string]bool{"running": false}, "Server stopped\n")
	}
	if err != nil {
		return err
	}
	defer c.Close()
	ep := c.Endpoint()
	payload := map[string]any{
		"running":  true,
		"pid":      c.PID(),
		"protocol": rpc.Version,
	}
	publicURL := strings.TrimSpace(ep.PublicURL)
	if publicURL == "" {
		return s.writeResult(cmd, payload, "Server running (pid %d)\n", c.PID())
	}
	payload["publicUrl"] = publicURL
	var tsLine strings.Builder
	fmt.Fprintf(&tsLine, "Server running (pid %d)\n", c.PID())
	fmt.Fprintf(&tsLine, "Public URL:        %s\n", publicURL)
	if report, docErr := c.Doctor(ctx, false); docErr == nil && report.TailscaleServe != nil && report.TailscaleServe.Enabled {
		ts := report.TailscaleServe
		payload["tailscaleServe"] = ts
		status := strings.TrimSpace(ts.Status)
		if status == "" {
			status = "unknown"
		}
		var details []string
		if ts.ServePort > 0 {
			details = append(details, fmt.Sprintf("port %d", ts.ServePort))
		}
		if ts.RouteHolder != "" {
			details = append(details, fmt.Sprintf("holder %s", ts.RouteHolder))
		}
		if len(details) > 0 {
			fmt.Fprintf(&tsLine, "Tailscale Serve:   %s (%s)\n", status, strings.Join(details, ", "))
		} else {
			fmt.Fprintf(&tsLine, "Tailscale Serve:   %s\n", status)
		}
		if ts.LastError != "" {
			fmt.Fprintf(&tsLine, "Last Error:        %s\n", ts.LastError)
		}
	}
	return s.writeResult(cmd, payload, "%s", tsLine.String())
}

func (s *rootState) withLocalClient(cmd *cobra.Command, run func(context.Context, *client.Client) error) error {
	home, err := s.localHomeDir()
	if err != nil {
		return err
	}
	c, disconnect, err := s.cfg.connect(cmd.Context(), home)
	if err != nil {
		return err
	}
	defer disconnect()
	return run(cmd.Context(), c)
}

func (s *rootState) withClient(cmd *cobra.Command, run func(context.Context, *client.Client) error) error {
	home, err := s.home()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if envName := strings.TrimSpace(s.envName); envName != "" {
		localClient, disconnect, localErr := s.cfg.connect(ctx, home)
		if localErr == nil {
			defer disconnect()
			proxied, proxyErr := localClient.DialPeerProxy(ctx, envName)
			if proxyErr == nil {
				defer proxied.Close()
				return run(ctx, proxied)
			}
			if peer, legacyErr := resolvePeerEnvironment(home, envName); legacyErr == nil {
				c, err := client.DialRemote(ctx, peer)
				if err != nil {
					return err
				}
				defer c.Close()
				return run(ctx, c)
			}
			return proxyErr
		}
		peer, err := resolvePeerEnvironment(home, envName)
		if err != nil {
			return err
		}
		c, err := client.DialRemote(ctx, peer)
		if err != nil {
			return err
		}
		defer c.Close()
		return run(ctx, c)
	}
	c, disconnect, err := s.cfg.connect(ctx, home)
	if err != nil {
		return err
	}
	defer disconnect()
	return run(ctx, c)
}

func resolvePeerEnvironment(home, name string) (config.PeerEnvironment, error) {
	cfg, err := config.LoadFromDir(home)
	if err != nil {
		return config.PeerEnvironment{}, err
	}
	peer, ok := cfg.Peers[name]
	if !ok {
		return config.PeerEnvironment{}, fmt.Errorf("linked peer environment %q not found (run `xocode environment list`)", name)
	}
	return peer, nil
}

func connectServer(ctx context.Context, home string) (*client.Client, func(), error) {
	c, err := client.Ensure(ctx, home)
	if err != nil {
		return nil, nil, err
	}
	return c, c.Close, nil
}
