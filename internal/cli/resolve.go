package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func collectIDs[T any, ID ~string](items []T, id func(T) ID) []ID {
	out := make([]ID, len(items))
	for i, item := range items {
		out[i] = id(item)
	}
	return out
}

func matchUniquePrefix[ID ~string](kind, raw string, ids []ID, notFound error) (ID, error) {
	q := strings.TrimSpace(raw)
	if q == "" {
		if notFound != nil {
			return "", fmt.Errorf("%w: %s", notFound, raw)
		}
		return "", fmt.Errorf("%s not found: %s", kind, raw)
	}
	for _, id := range ids {
		if string(id) == q {
			return id, nil
		}
	}
	var matches []string
	for _, id := range ids {
		if strings.HasPrefix(string(id), q) {
			matches = append(matches, string(id))
		}
	}
	switch len(matches) {
	case 1:
		return ID(matches[0]), nil
	case 0:
		if notFound != nil {
			return "", fmt.Errorf("%w: %s", notFound, q)
		}
		return "", fmt.Errorf("%s not found: %s", kind, q)
	default:
		slices.Sort(matches)
		return "", fmt.Errorf("ambiguous %s ID prefix %q matches %d %ss: %s",
			kind, q, len(matches), kind, strings.Join(matches, ", "))
	}
}

func resolveThreadID(ctx context.Context, a *client.Client, raw string) (domain.ThreadID, error) {
	q := strings.TrimSpace(raw)
	if q == "" {
		return "", fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, raw)
	}
	id := domain.ThreadID(q)
	exact, err := a.ListThreads(ctx, app.ThreadFilter{ThreadID: id, IncludeArchived: true, IncludeSubagents: true})
	if err != nil {
		return "", err
	}
	if len(exact) == 1 && exact[0].ID == id {
		return id, nil
	}
	shells, err := a.ListThreads(ctx, app.ThreadFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return "", err
	}
	return matchUniquePrefix("thread", q, collectIDs(shells, func(s domain.ThreadShell) domain.ThreadID { return s.ID }), orchestrator.ErrThreadNotFound)
}

func resolveThreadProjection(ctx context.Context, a *client.Client, raw string) (domain.ThreadProjection, error) {
	tid, err := resolveThreadID(ctx, a, raw)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	return loadProjection(ctx, a, tid)
}

func resolveRunID(proj domain.ThreadProjection, raw string) (domain.RunID, error) {
	return matchUniquePrefix("run", raw, collectIDs(proj.Runs, func(r domain.Run) domain.RunID { return r.ID }), nil)
}

func resolveRuntimeRequestID(proj domain.ThreadProjection, raw string) (domain.RuntimeRequestID, error) {
	return matchUniquePrefix("pending request", raw, collectIDs(proj.RuntimeRequests, func(r domain.RuntimeRequest) domain.RuntimeRequestID { return r.ID }), nil)
}

func resolveOptionalWorkflowRunID(ctx context.Context, a *client.Client, raw string) (domain.WorkflowRunID, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return resolveWorkflowRunID(ctx, a, raw)
}

func resolveWorkflowRunID(ctx context.Context, a *client.Client, raw string) (domain.WorkflowRunID, error) {
	q := strings.TrimSpace(raw)
	if q == "" {
		return "", fmt.Errorf("%w: %s", workflow.ErrRunNotFound, raw)
	}
	if _, found, err := a.WorkflowRun(ctx, domain.WorkflowRunID(q)); err != nil {
		return "", err
	} else if found {
		return domain.WorkflowRunID(q), nil
	}
	runs, err := a.ListWorkflowRuns(ctx, "", "")
	if err != nil {
		return "", err
	}
	return matchUniquePrefix("workflow run", q, collectIDs(runs, func(r domain.WorkflowRun) domain.WorkflowRunID { return r.ID }), workflow.ErrRunNotFound)
}

func resolveWorkflowAskID(asks []domain.WorkflowAsk, raw string) (domain.WorkflowAskID, error) {
	return matchUniquePrefix("workflow ask", raw, collectIDs(asks, func(ask domain.WorkflowAsk) domain.WorkflowAskID { return ask.ID }), workflow.ErrAskNotFound)
}

func withResolved[T any](
	cmd *cobra.Command, open func(*cobra.Command, func(context.Context, *client.Client) error) error, raw string,
	resolve func(context.Context, *client.Client, string) (T, error),
	run func(context.Context, *client.Client, T) error,
) error {
	return open(cmd, func(ctx context.Context, a *client.Client) error {
		value, err := resolve(ctx, a, raw)
		if err != nil {
			return err
		}
		return run(ctx, a, value)
	})
}
