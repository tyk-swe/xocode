package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

type modelThread struct {
	Model      string                   `json:"model"`
	Thread     *domain.AppThread        `json:"thread,omitempty"`
	Projection *domain.ThreadProjection `json:"projection,omitempty"`
	Run        *domain.Run              `json:"run,omitempty"`
	Request    *domain.RuntimeRequest   `json:"request,omitempty"`
	Error      string                   `json:"error,omitempty"`
}

func validateModelThreads(launch resolvedSessionLaunch) error {
	switch {
	case launch.Scratch:
		return fmt.Errorf("--scratch cannot be used with multiple --model values, each model needs a Git worktree")
	case launch.Worktree != nil && !*launch.Worktree:
		return fmt.Errorf("--worktree=false cannot be used with multiple --model values, each model needs a Git worktree")
	case launch.Branch != "":
		return fmt.Errorf("--branch cannot be used with multiple --model values, each model gets its own branch")
	}
	return nil
}

func printCreationWarnings(out io.Writer, proj domain.ThreadProjection) {
	for _, item := range proj.TurnItems {
		if item.Type == domain.TurnItemSystemNotice && (item.NoticeLevel == "warning" || item.NoticeLevel == "error") && strings.TrimSpace(item.Text) != "" {
			fmt.Fprintf(out, "Warning: %s\n", item.Text)
		}
	}
}

func (s *rootState) startModelThreads(
	ctx context.Context,
	cmd *cobra.Command,
	a *client.Client,
	models []string,
	input app.CreateThreadInput,
	wait bool,
	opts waitOutputOptions,
) error {
	worktree := true
	input.Worktree = &worktree
	input.ModelSelection.Model = ""
	title := cmp.Or(strings.TrimSpace(input.Title), choices.Title(input.InitialMessage, input.AttachmentPaths))
	tag := "models-" + uuid.NewString()[:8]
	banners := !s.asJSON && !opts.quiet && !opts.outputOnly

	results := make([]modelThread, len(models))
	var failures []error
	fail := func(result *modelThread, err error) {
		result.Error = err.Error()
		failures = append(failures, fmt.Errorf("model %s: %w", result.Model, err))
	}
	tagged := false
	for i, model := range models {
		result := &results[i]
		result.Model = model
		input.ModelRef = model
		input.Title = fmt.Sprintf("%s (%s)", title, model)
		proj, err := a.CreateThread(ctx, input)
		if err != nil {
			fail(result, err)
			continue
		}
		result.Thread, result.Projection = &proj.Thread, &proj
		_, tagErr := a.Submit(ctx, choices.UpdateTags(proj.Thread.ID, []string{tag}))
		if tagErr == nil {
			proj.Thread.Tags = []string{tag}
			tagged = true
		}
		if banners {
			printCreationWarnings(cmd.ErrOrStderr(), proj)
			printThreadCreated(cmd.OutOrStdout(), proj)
		}
		if tagErr != nil {
			fail(result, fmt.Errorf("tag thread %s: %w", proj.Thread.ID, tagErr))
		}
		if opts.quiet && !wait && !s.asJSON {
			fmt.Fprintln(cmd.OutOrStdout(), proj.Thread.ID)
		}
	}
	if banners && tagged {
		fmt.Fprintf(cmd.OutOrStdout(), "Tagged %s, list these threads with `%s thread list --tag %s`\n", tag, s.invocation(), tag)
	}
	if wait {
		s.awaitModelThreads(ctx, cmd, a, results, opts, fail)
	}
	if s.asJSON {
		failures = append(failures, s.writeJSON(cmd, results))
	}
	return errors.Join(failures...)
}

func (s *rootState) awaitModelThreads(
	ctx context.Context,
	cmd *cobra.Command,
	a *client.Client,
	results []modelThread,
	opts waitOutputOptions,
	fail func(*modelThread, error),
) {
	var watched []func(domain.ThreadShell) bool
	for _, result := range results {
		if result.Thread != nil {
			watched = append(watched, threadAndSubagents(result.Thread.ID))
		}
	}
	if len(watched) == 0 {
		return
	}
	if !s.asJSON {
		stop := s.watchActivity(ctx, a, cmd.ErrOrStderr(), watchOptions{
			relevant: func(shell domain.ThreadShell) bool {
				return slices.ContainsFunc(watched, func(relevant func(domain.ThreadShell) bool) bool { return relevant(shell) })
			},
		})
		defer stop()
	}
	printed := false
	for i := range results {
		result := &results[i]
		if result.Thread == nil {
			continue
		}
		created := result.Projection
		id := created.Thread.ID
		if len(created.Runs) == 0 {
			if err := a.WaitThread(ctx, id); err != nil {
				fail(result, err)
				continue
			}
			prepared, err := loadProjection(ctx, a, id)
			if err != nil {
				fail(result, err)
				continue
			}
			result.Thread, result.Projection = &prepared.Thread, &prepared
			if err := failedSetupScript(*created, prepared); err != nil {
				fail(result, err)
			}
			continue
		}
		var (
			run  domain.Run
			proj domain.ThreadProjection
			err  error
		)
		if messageID := created.Runs[0].UserMessageID; s.asJSON {
			run, proj, err = s.awaitMessage(ctx, a, cmd.ErrOrStderr(), id, messageID, opts)
		} else {
			run, proj, err = a.WaitForSentMessage(ctx, id, messageID)
			if ctx.Err() != nil {
				err = fmt.Errorf("stopped waiting for %s, work continues on the server (use xocode thread stop %s to interrupt): %w", id, id, ctx.Err())
			}
		}
		if pending, ok := errors.AsType[*InputRequiredError](err); ok {
			result.Request = &pending.Request
		}
		if run.ID == "" {
			fail(result, cmp.Or(err, fmt.Errorf("thread %s finished without a run", id)))
			continue
		}
		result.Thread, result.Projection, result.Run = &proj.Thread, &proj, &run
		runs := waitedRuns(proj, []domain.Run{run})
		if outcome := cmp.Or(err, s.firstFailure(proj, runs)); outcome != nil {
			fail(result, outcome)
		}
		switch {
		case s.asJSON:
		case opts.outputOnly || opts.quiet:
			if printed {
				fmt.Fprintln(cmd.OutOrStdout())
			}
			printAssistantRepliesOnly(cmd.OutOrStdout(), proj, runs)
			printed = true
		default:
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s (%s)\n", proj.Thread.Title, id)
			printRunResults(cmd.OutOrStdout(), proj, runs)
		}
	}
}
