package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/tui"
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
		if req.OpenThreadPicker {
			opts = append(opts, tui.WithOpenThreadPicker(true))
		}
		if req.Version != "" {
			opts = append(opts, tui.WithVersion(req.Version))
		}
		return tui.Run(ctx, req.Backend, opts...)
	}

	if err := cli.Execute(ctx,
		cli.WithTUIRunner(runTUI),
		cli.WithInteractiveCheck(cli.IsInteractiveTTY),
	); err != nil {
		if _, ok := errors.AsType[*cli.InputRequiredError](err); ok {
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
