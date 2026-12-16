package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/diffview"
)

type diffInput struct {
	ThreadID                                      domain.ThreadID
	Source, File, Side, Comment, Base, Commit, PR string
	Checkpoint                                    domain.CheckpointID
	Start, End                                    int
}

func (a *App) diffComment(ctx context.Context, w workspace, raw string) (string, error) {
	var in diffInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return "", fmt.Errorf("invalid --diff-comment: %w", err)
	}
	if strings.TrimSpace(in.Comment) == "" {
		return "", fmt.Errorf("diff comment text is required")
	}
	target := w
	if in.ThreadID != "" {
		other, err := a.workspace(ctx, domain.WorkspaceTarget{ThreadID: in.ThreadID})
		if err != nil {
			return "", err
		}
		target = other
	}
	result, err := a.commentSource(ctx, target, in)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", fmt.Errorf("no diff available")
	}
	files, err := diffview.Files(*result)
	if err != nil {
		return "", err
	}
	sel, err := diffview.Capture(files, in.File, in.Side, in.Start, in.End)
	if err != nil {
		return "", err
	}
	source := []string{in.Source}
	for _, field := range []string{string(in.ThreadID), string(in.Checkpoint), in.Base, in.Commit, in.PR, result.ToCommit} {
		if field != "" && field != source[len(source)-1] {
			source = append(source, field)
		}
	}
	return sel.Feedback(strings.Join(source, " "), in.Comment), nil
}

func (a *App) commentSource(ctx context.Context, w workspace, in diffInput) (*checkpoint.DiffResult, error) {
	if (in.Source == "thread" || in.Source == "turn") && w.thread.ID == "" {
		return nil, fmt.Errorf("provide threadId for a %s diff when starting a new thread", in.Source)
	}
	switch in.Source {
	case "turn":
		return a.DiffCheckpoint(ctx, w.thread.ID, in.Checkpoint, false)
	case "thread":
		return a.DiffThread(ctx, w.thread.ID)
	case "uncommitted":
		diff, err := checkpoint.UncommittedDiff(ctx, w.dir)
		return &diff, err
	case "branch":
		diff, err := checkpoint.BranchDiff(ctx, w.dir, in.Base)
		return &diff, err
	case "commit":
		diff, err := checkpoint.CommitDiff(ctx, w.dir, in.Commit)
		return &diff, err
	case "pr":
		id, err := a.prIdentity(ctx, w, in.PR)
		if err != nil {
			return nil, err
		}
		pr, err := a.forgeClient.ReadPR(ctx, w.dir, id, []string{"diff"})
		return &checkpoint.DiffResult{Patch: pr.DiffPatch, ToCommit: pr.HeadSHA}, err
	default:
		return nil, fmt.Errorf("diff source must be turn, thread, uncommitted, branch, commit or pr")
	}
}
