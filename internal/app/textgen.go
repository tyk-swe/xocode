package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/textgen"
)

type CopyKind string

const (
	CopyKindCommit CopyKind = "commit"
	CopyKindBranch CopyKind = "branch"
	CopyKindPR     CopyKind = "pr"
)

type CopyRequest struct {
	Target     domain.WorkspaceTarget
	Kind       CopyKind
	StagedOnly bool
	Base       string
	Head       string
	Context    string
}

type CopyResult struct {
	Kind           CopyKind `json:"kind"`
	Text           string   `json:"text,omitempty"`
	Title          string   `json:"title,omitempty"`
	Body           string   `json:"body,omitempty"`
	FallbackNotice string   `json:"fallbackNotice,omitempty"`
}

func (a *App) GenerateCopy(ctx context.Context, req CopyRequest) (CopyResult, error) {
	w, err := a.workspace(ctx, req.Target)
	if err != nil {
		return CopyResult{}, err
	}
	selection, fallback, err := a.fallbackSelectionForWorkspace(ctx, w)
	if err != nil {
		return CopyResult{}, err
	}
	fallbackNotice := fallback.Notice()

	switch req.Kind {
	case CopyKindCommit:
		diff, err := collectCommitDiff(ctx, w.dir, req.StagedOnly)
		if err != nil {
			return CopyResult{}, err
		}
		msg, err := a.textGen.GenerateCommitMessage(ctx, diff, selection)
		if err != nil {
			return CopyResult{}, err
		}
		return CopyResult{Kind: CopyKindCommit, Text: msg, FallbackNotice: fallbackNotice}, nil
	case CopyKindBranch:
		source := strings.TrimSpace(req.Context)
		if source == "" {
			diff, err := collectBranchContext(ctx, w.dir)
			if err != nil {
				return CopyResult{}, err
			}
			source = diff
		}
		name, err := a.textGen.GenerateBranchName(ctx, source, selection)
		if err != nil {
			return CopyResult{}, err
		}
		return CopyResult{Kind: CopyKindBranch, Text: name, FallbackNotice: fallbackNotice}, nil
	case CopyKindPR:
		diffContext, err := collectPRDiffContext(ctx, w.dir, req.Base, req.Head)
		if err != nil {
			return CopyResult{}, err
		}
		prCopy, err := a.textGen.GeneratePRCopy(ctx, diffContext, selection)
		if err != nil {
			return CopyResult{}, err
		}
		return CopyResult{Kind: CopyKindPR, Title: prCopy.Title, Body: prCopy.Body, FallbackNotice: fallbackNotice}, nil
	default:
		return CopyResult{}, fmt.Errorf("unknown copy kind %q", req.Kind)
	}
}

func (a *App) fallbackSelectionForWorkspace(ctx context.Context, w workspace) (domain.ModelSelection, *choices.ProviderFallback, error) {
	if w.thread.ID != "" {
		return w.thread.ModelSelection, nil, nil
	}
	if a.Config().TextGeneration.IsConfigured() {
		return domain.ModelSelection{}, nil, nil
	}
	return a.resolveSelectionWithFallback(ctx, &w.project, domain.ModelSelection{})
}

func (a *App) generatePRCopyForWorkspace(ctx context.Context, w workspace, base, head string) (textgen.PRCopy, error) {
	selection, _, err := a.fallbackSelectionForWorkspace(ctx, w)
	if err != nil {
		return textgen.PRCopy{}, err
	}
	diffContext, err := collectPRDiffContext(ctx, w.dir, base, head)
	if err != nil {
		return textgen.PRCopy{}, err
	}
	return a.textGen.GeneratePRCopy(ctx, diffContext, selection)
}

func runGitText(ctx context.Context, dir string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = dir
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", errors.New(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func collectCommitDiff(ctx context.Context, dir string, stagedOnly bool) (string, error) {
	staged, err := runGitText(ctx, dir, "diff", "--cached")
	if err != nil {
		return "", fmt.Errorf("read staged diff: %w", err)
	}
	if staged != "" || stagedOnly {
		if staged == "" {
			return "", errors.New("no staged changes found")
		}
		return staged, nil
	}
	working, err := runGitText(ctx, dir, "diff", "HEAD")
	if err == nil && working != "" {
		return working, nil
	}
	unstaged, err := runGitText(ctx, dir, "diff")
	if err == nil && unstaged != "" {
		return unstaged, nil
	}
	status, err := runGitText(ctx, dir, "status", "--short")
	if err == nil && status != "" {
		return "Working tree status:\n" + status, nil
	}
	return "", errors.New("no local changes found to generate a commit message")
}

func collectBranchContext(ctx context.Context, dir string) (string, error) {
	if staged, err := runGitText(ctx, dir, "diff", "--cached"); err == nil && staged != "" {
		return staged, nil
	}
	if working, err := runGitText(ctx, dir, "diff", "HEAD"); err == nil && working != "" {
		return working, nil
	}
	if unstaged, err := runGitText(ctx, dir, "diff"); err == nil && unstaged != "" {
		return unstaged, nil
	}
	if status, err := runGitText(ctx, dir, "status", "--short"); err == nil && status != "" {
		return "Working tree status:\n" + status, nil
	}
	if logOut, err := runGitText(ctx, dir, "log", "-n", "5", "--oneline"); err == nil && logOut != "" {
		return "Recent commits:\n" + logOut, nil
	}
	return "", errors.New("no local changes or commits found to generate a branch name")
}

func resolveDiffBase(ctx context.Context, dir, explicitBase string) string {
	if base := strings.TrimSpace(explicitBase); base != "" {
		return base
	}
	if ref, err := runGitText(ctx, dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && ref != "" {
		return ref
	}
	for _, candidate := range []string{"origin/main", "origin/master", "main", "master"} {
		if _, err := runGitText(ctx, dir, "rev-parse", "--verify", "--quiet", candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func collectPRDiffContext(ctx context.Context, dir, explicitBase, explicitHead string) (string, error) {
	head := cmp.Or(strings.TrimSpace(explicitHead), "HEAD")
	base := resolveDiffBase(ctx, dir, explicitBase)

	var sections []string
	if base != "" {
		if logOut, err := runGitText(ctx, dir, "log", "--oneline", base+".."+head); err == nil && logOut != "" {
			sections = append(sections, "Commits:\n"+logOut)
		}
		if diffOut, err := runGitText(ctx, dir, "diff", base+"..."+head); err == nil && diffOut != "" {
			sections = append(sections, "Diff:\n"+diffOut)
		}
	}
	if len(sections) == 0 {
		if diffOut, err := runGitText(ctx, dir, "diff", "--cached"); err == nil && diffOut != "" {
			sections = append(sections, "Staged diff:\n"+diffOut)
		} else if diffOut, err := runGitText(ctx, dir, "diff", "HEAD"); err == nil && diffOut != "" {
			sections = append(sections, "Working tree diff:\n"+diffOut)
		} else if logOut, err := runGitText(ctx, dir, "log", "-n", "5", "--stat"); err == nil && logOut != "" {
			sections = append(sections, "Recent commits:\n"+logOut)
		}
	}
	if len(sections) == 0 {
		return "", errors.New("no repository diff or commits found to generate pull request copy")
	}
	return strings.Join(sections, "\n\n"), nil
}
