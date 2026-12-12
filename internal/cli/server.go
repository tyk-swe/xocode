package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
)

func (s *rootState) home() (string, error) {
	dir, err := s.effectiveHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

func newServeCmd(s *rootState) *cobra.Command {
	return &cobra.Command{Use: "serve", Short: "Run the local server in the foreground", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		home, err := s.home()
		if err != nil {
			return err
		}
		srv, err := server.Start(cmd.Context(), home)
		if err != nil {
			return err
		}
		log.Printf("xocode server ready (pid %d)", os.Getpid())
		err = srv.Wait()
		log.Print("xocode server stopped")
		return err
	}}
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
	home, err := s.home()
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
		if err == nil {
			defer prior.Close()
			if err := prior.Stop(ctx); err != nil {
				return err
			}
		} else if !errors.Is(err, client.ErrStopped) {
			return err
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
		return s.writeResult(cmd, map[string]bool{"running": false}, "Server stopped\n")
	}
	if err != nil {
		return err
	}
	defer c.Close()
	return s.writeResult(cmd, map[string]any{"running": true, "pid": c.PID(), "protocol": rpc.Version}, "Server running (pid %d)\n", c.PID())
}

func (s *rootState) withClient(cmd *cobra.Command, run func(context.Context, *client.Client) error) error {
	home, err := s.home()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	c, disconnect, err := s.cfg.connect(ctx, home)
	if err != nil {
		return err
	}
	defer disconnect()
	return run(ctx, c)
}

func connectServer(ctx context.Context, home string) (*client.Client, func(), error) {
	c, err := client.Ensure(ctx, home)
	if err != nil {
		return nil, nil, err
	}
	return c, c.Close, nil
}
