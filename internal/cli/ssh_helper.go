package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/buildinfo"
	"github.com/tyk-swe/xocode/internal/rpc"
)

const sshHelperCommand = "__ssh-helper"

type sshHelperEndpoint struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
	Version int    `json:"version"`
}

func newSSHHelperCmd(st *rootState) *cobra.Command {
	group := &cobra.Command{
		Use:    sshHelperCommand,
		Short:  "Internal helper commands used during SSH remote bootstrap",
		Hidden: true,
	}

	pickPortCmd := &cobra.Command{
		Use:   "pick-port",
		Short: "Pick an available loopback TCP port",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				return err
			}
			port := ln.Addr().(*net.TCPAddr).Port
			_ = ln.Close()
			return st.writeResult(cmd, map[string]int{"port": port}, "%d\n", port)
		},
	}

	runtimePortCmd := &cobra.Command{
		Use:   "runtime-port",
		Short: "Print the active loopback server port if healthy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := st.localHomeDir()
			if err != nil {
				return err
			}
			ep, err := probeRunningLoopbackServer(cmd.Context(), home)
			if err != nil {
				return err
			}
			return st.writeResult(cmd, ep, "%d\n", ep.Port)
		},
	}

	var (
		waitTimeout time.Duration
		waitPort    int
		waitToken   string
	)
	waitReadyCmd := &cobra.Command{
		Use:   "wait-ready",
		Short: "Wait until the loopback server reports healthy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := st.localHomeDir()
			if err != nil {
				return err
			}
			timeout := waitTimeout
			if timeout <= 0 {
				timeout = 15 * time.Second
			}
			waitCtx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()

			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()

			var lastErr error
			for {
				var ep sshHelperEndpoint
				var probeErr error
				if waitPort > 0 && strings.TrimSpace(waitToken) != "" {
					ep, probeErr = probeLoopbackEndpoint(waitCtx, rpc.Endpoint{
						Host:    "127.0.0.1",
						Scheme:  "http",
						Port:    waitPort,
						Token:   strings.TrimSpace(waitToken),
						Version: rpc.Version,
					})
				} else {
					ep, probeErr = probeRunningLoopbackServer(waitCtx, home)
				}
				if probeErr == nil {
					return st.writeResult(cmd, ep, "%d\n", ep.Port)
				}
				lastErr = probeErr
				select {
				case <-waitCtx.Done():
					return fmt.Errorf("loopback server did not become ready within %s: %w", timeout, lastErr)
				case <-ticker.C:
				}
			}
		},
	}
	waitReadyCmd.Flags().DurationVar(&waitTimeout, "timeout", 15*time.Second, "Maximum time to wait for server readiness")
	waitReadyCmd.Flags().IntVar(&waitPort, "port", 0, "Optional explicit loopback port to probe")
	waitReadyCmd.Flags().StringVar(&waitToken, "token", "", "Optional explicit bearer token to probe")

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print xocode version and RPC protocol information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := buildinfo.Current()
			payload := map[string]any{
				"version":  info.Version,
				"protocol": rpc.Version,
				"os":       info.OS,
				"arch":     info.Arch,
			}
			return st.writeResult(cmd, payload, "%s\n", info.Version)
		},
	}

	homeOwnedCmd := &cobra.Command{
		Use:   "home-owned",
		Short: "Verify that the xocode home directory is owned by the current user",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := st.localHomeDir()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(home, 0700); err != nil {
				return fmt.Errorf("create home directory %q: %w", home, err)
			}
			if err := checkDirOwnedByCurrentUser(home); err != nil {
				return err
			}
			return st.writeResult(cmd, map[string]any{"home": home, "owned": true}, "ok\n")
		},
	}

	group.AddCommand(pickPortCmd, runtimePortCmd, waitReadyCmd, versionCmd, homeOwnedCmd)
	return group
}

func probeRunningLoopbackServer(ctx context.Context, home string) (sshHelperEndpoint, error) {
	data, err := os.ReadFile(rpc.RunPath(home, "server.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sshHelperEndpoint{}, errors.New("server is not running")
		}
		return sshHelperEndpoint{}, err
	}
	var ep rpc.Endpoint
	if err := json.Unmarshal(data, &ep); err != nil {
		return sshHelperEndpoint{}, fmt.Errorf("parse server.json: %w", err)
	}
	return probeLoopbackEndpoint(ctx, ep)
}

func probeLoopbackEndpoint(ctx context.Context, ep rpc.Endpoint) (sshHelperEndpoint, error) {
	if ep.Port <= 0 || ep.Port > 65535 {
		return sshHelperEndpoint{}, errors.New("server endpoint has invalid port")
	}
	if ep.Version != rpc.Version {
		return sshHelperEndpoint{}, fmt.Errorf("incompatible server protocol %d (expected %d)", ep.Version, rpc.Version)
	}
	if ep.EffectiveScheme() != "http" {
		return sshHelperEndpoint{}, fmt.Errorf("server scheme %q is not plain loopback http", ep.EffectiveScheme())
	}
	host := ep.DialHost()
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return sshHelperEndpoint{}, fmt.Errorf("server host %q is not loopback", host)
	}
	if strings.TrimSpace(ep.Token) == "" {
		return sshHelperEndpoint{}, errors.New("server endpoint missing token")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := fmt.Sprintf("http://%s/v%d/status", net.JoinHostPort(host, strconv.Itoa(ep.Port)), rpc.Version)
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, url, nil)
	if err != nil {
		return sshHelperEndpoint{}, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	hc := &http.Client{Timeout: 2 * time.Second}
	res, err := hc.Do(req)
	if err != nil {
		return sshHelperEndpoint{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return sshHelperEndpoint{}, fmt.Errorf("server status returned %s", res.Status)
	}
	return sshHelperEndpoint{
		Host:    "127.0.0.1",
		Port:    ep.Port,
		Token:   ep.Token,
		PID:     ep.PID,
		Version: ep.Version,
	}, nil
}
