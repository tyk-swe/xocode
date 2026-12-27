package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usererr"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	runTUI := func(ctx context.Context, req cli.TUIRequest) error {
		var opts []tui.Option
		if req.InitialProject != "" {
			opts = append(opts, tui.WithInitialProject(req.InitialProject))
		}
		if req.InitialThread != "" {
			opts = append(opts, tui.WithInitialThread(req.InitialThread))
		}
		if req.InitialDraft != nil {
			opts = append(opts, tui.WithInitialDraft(tui.DraftOverrides{
				Scratch:         req.InitialDraft.Scratch,
				ProviderID:      req.InitialDraft.ProviderID,
				Model:           req.InitialDraft.Model,
				Options:         req.InitialDraft.Options,
				RuntimeMode:     req.InitialDraft.RuntimeMode,
				InteractionMode: req.InitialDraft.InteractionMode,
				Worktree:        req.InitialDraft.Worktree,
				Branch:          req.InitialDraft.Branch,
				BaseRef:         req.InitialDraft.BaseRef,
				AdditionalDirs:  req.InitialDraft.AdditionalDirs,
			}))
		}
		if req.OpenThreadPicker {
			opts = append(opts, tui.WithOpenThreadPicker(true))
		}
		if req.Version != "" {
			opts = append(opts, tui.WithVersion(req.Version))
		}
		opts = append(opts, tui.WithOfflineTriageBuilder(func(ctx context.Context, homeDir string, startupErr error) (tui.TriageBundle, error) {
			bundle, err := app.BuildOfflineTriageBundle(ctx, cmp.Or(homeDir, req.HomeDir), app.TriageBundleInput{
				BuildInfo: app.TriageBuildInfo{
					Version: req.Version,
				},
			}, startupErr)
			if err != nil {
				return tui.TriageBundle{}, err
			}
			return app.TriageBundleForTUI(bundle), nil
		}))
		return tui.Run(ctx, req.Backend, opts...)
	}

	if err := cli.Execute(ctx,
		cli.WithTUIRunner(runTUI),
		cli.WithInteractiveCheck(cli.IsInteractiveTTY),
	); err != nil {
		os.Exit(writeCLIError(os.Stderr, err, debugEnabled(os.Args[1:], os.Getenv)))
	}
}

func writeCLIError(stderr io.Writer, err error, debug bool) int {
	if err == nil {
		return 0
	}
	if _, ok := errors.AsType[*cli.InputRequiredError](err); ok {
		return 2
	}
	formatted := usererr.Format(usererr.CLI, err)
	fmt.Fprintf(stderr, "error: %s\n", formatted)
	if debug {
		raw := strings.TrimSpace(err.Error())
		if raw != "" && raw != formatted {
			fmt.Fprintf(stderr, "debug: %s\n", raw)
		}
	}
	return 1
}

func debugEnabled(args []string, getenv func(string) string) bool {
	if getenv != nil {
		v := strings.ToLower(strings.TrimSpace(getenv("XOCODE_DEBUG")))
		if v != "" && v != "0" && v != "false" {
			return true
		}
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--debug" || arg == "--debug=true" || arg == "--debug=1" {
			return true
		}
	}
	return false
}
