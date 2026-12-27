package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func (a *App) RunStackedGitAction(ctx context.Context, req forge.StackedGitRequest) (forge.StackedGitResult, error) {
	return a.runStackedGitActionWithProgress(ctx, req, nil)
}

func (a *App) runStackedGitActionWithProgress(
	ctx context.Context,
	req forge.StackedGitRequest,
	onPhase func(forge.StackedPhaseResult),
) (forge.StackedGitResult, error) {
	action := cmp.Or(req.Action, forge.StackedActionCommitPushPR)
	if !action.Valid() {
		return forge.StackedGitResult{}, fmt.Errorf("unsupported stacked Git action %q (expected commit, commit_push, or commit_push_pr)", req.Action)
	}
	w, err := a.workspace(ctx, req.Target)
	if err != nil {
		return forge.StackedGitResult{}, err
	}
	if err := a.engine.Workspaces.AssertCheckoutIdle(ctx, w.dir, ""); err != nil {
		return forge.StackedGitResult{}, err
	}
	if _, err := runGitText(ctx, w.dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		return forge.StackedGitResult{}, fmt.Errorf("workspace %s is not a Git repository: %w", w.dir, err)
	}

	result := forge.StackedGitResult{Action: action}
	recordPhase := func(phase forge.StackedPhaseName, status forge.StackedPhaseStatus, detail string) {
		entry := forge.StackedPhaseResult{Phase: phase, Status: status, Detail: detail}
		result.Phases = append(result.Phases, entry)
		if onPhase != nil {
			onPhase(entry)
		}
	}
	failOutcome := func() string {
		for _, p := range result.Phases {
			if p.Status == forge.StackedPhaseCompleted {
				return "partial"
			}
		}
		return "failed"
	}

	baseBranch := detectBaseBranchName(ctx, w.dir, req.Base)
	result.BaseBranch = baseBranch

	currentBranch, detached := currentGitBranch(ctx, w.dir)
	explicitBranch := strings.TrimSpace(req.Branch)
	onBaseBranch := !detached && isProtectedBaseBranch(currentBranch, baseBranch)
	needBranch := explicitBranch != "" && explicitBranch != currentBranch
	if !needBranch && (detached || onBaseBranch) && (req.AutoBranch || action == forge.StackedActionCommitPushPR) {
		needBranch = true
	}

	if detached && !needBranch {
		recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseFailed, "detached HEAD")
		result.Outcome = failOutcome()
		return result, errors.New("checkout is in detached HEAD state; pass a branch name or enable auto-branch")
	}

	if needBranch {
		targetBranch := explicitBranch
		if targetBranch == "" {
			gen, genErr := a.GenerateCopy(ctx, CopyRequest{
				Target: req.Target,
				Kind:   CopyKindBranch,
			})
			if genErr != nil {
				recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseFailed, genErr.Error())
				result.Outcome = failOutcome()
				return result, fmt.Errorf("generate branch name: %w", genErr)
			}
			targetBranch = strings.TrimSpace(gen.Text)
		}
		if err := validateGitBranchName(ctx, w.dir, targetBranch); err != nil {
			recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseFailed, err.Error())
			result.Outcome = failOutcome()
			return result, err
		}
		if localBranchExistsInDir(ctx, w.dir, targetBranch) {
			if _, err := runGitText(ctx, w.dir, "switch", "--no-overwrite-ignore", "--", targetBranch); err != nil {
				recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseFailed, err.Error())
				result.Outcome = failOutcome()
				return result, fmt.Errorf("checkout branch %s: %w", targetBranch, err)
			}
			recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseCompleted, "switched to branch "+targetBranch)
		} else {
			if _, err := runGitText(ctx, w.dir, "checkout", "-b", targetBranch); err != nil {
				recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseFailed, err.Error())
				result.Outcome = failOutcome()
				return result, fmt.Errorf("create branch %s: %w", targetBranch, err)
			}
			result.BranchCreated = true
			recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseCompleted, "created branch "+targetBranch)
		}
		currentBranch = targetBranch
		detached = false
		onBaseBranch = isProtectedBaseBranch(currentBranch, baseBranch)
	} else {
		recordPhase(forge.StackedPhaseBranch, forge.StackedPhaseSkipped, "using branch "+currentBranch)
	}
	result.Branch = currentBranch

	statusOut, err := runGitText(ctx, w.dir, "status", "--porcelain")
	if err != nil {
		recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, err.Error())
		result.Outcome = failOutcome()
		return result, fmt.Errorf("inspect working tree: %w", err)
	}
	if statusOut == "" {
		if action == forge.StackedActionCommit {
			recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, "no local changes to commit")
			result.Outcome = failOutcome()
			return result, errors.New("no local changes to commit")
		}
		recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseSkipped, "working tree clean")
	} else {
		commitMsg := strings.TrimSpace(req.CommitMessage)
		if commitMsg == "" {
			gen, genErr := a.GenerateCopy(ctx, CopyRequest{
				Target: req.Target,
				Kind:   CopyKindCommit,
			})
			if genErr != nil {
				recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, genErr.Error())
				result.Outcome = failOutcome()
				return result, fmt.Errorf("generate commit message: %w", genErr)
			}
			commitMsg = strings.TrimSpace(gen.Text)
		}
		if commitMsg == "" {
			recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, "commit message is empty")
			result.Outcome = failOutcome()
			return result, errors.New("commit message is empty")
		}
		if _, err := runGitText(ctx, w.dir, "add", "-A"); err != nil {
			recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, err.Error())
			result.Outcome = failOutcome()
			return result, fmt.Errorf("stage changes: %w", err)
		}
		if _, err := runGitText(ctx, w.dir, "commit", "-m", commitMsg); err != nil {
			recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, err.Error())
			result.Outcome = failOutcome()
			return result, fmt.Errorf("commit changes: %w", err)
		}
		sha, err := runGitText(ctx, w.dir, "rev-parse", "HEAD")
		if err != nil {
			recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseFailed, err.Error())
			result.Outcome = failOutcome()
			return result, fmt.Errorf("read commit sha: %w", err)
		}
		result.CommitSHA = sha
		result.CommitMessage = commitMsg
		shortSHA := sha
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		subject, _, _ := strings.Cut(commitMsg, "\n")
		recordPhase(forge.StackedPhaseCommit, forge.StackedPhaseCompleted, shortSHA+" "+strings.TrimSpace(subject))
	}

	if action == forge.StackedActionCommit {
		result.Outcome = "completed"
		a.syncVCSWorkspaces(ctx)
		return result, nil
	}

	if detached || currentBranch == "" {
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseFailed, "detached HEAD")
		result.Outcome = failOutcome()
		return result, errors.New("cannot push from a detached HEAD")
	}
	if action == forge.StackedActionCommitPushPR && baseBranch != "" && currentBranch == baseBranch {
		detail := fmt.Sprintf("head branch %q matches base branch %q", currentBranch, baseBranch)
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseFailed, detail)
		result.Outcome = failOutcome()
		return result, errors.New(detail)
	}
	if onBaseBranch && !req.AllowPushBaseBranch {
		detail := fmt.Sprintf("refusing to push directly to protected base branch %q without --allow-base-push or --auto-branch", currentBranch)
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseFailed, detail)
		result.Outcome = failOutcome()
		return result, errors.New(detail)
	}

	hooks, err := forge.InspectPushHooks(ctx, w.dir)
	if err != nil {
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseFailed, err.Error())
		result.Outcome = failOutcome()
		return result, fmt.Errorf("inspect local push hooks: %w", err)
	}
	if len(hooks) > 0 && !req.AllowPushHooks {
		descriptions := make([]string, len(hooks))
		for i, hook := range hooks {
			descriptions[i] = hook.Describe()
		}
		result.UnapprovedHooks = hooks
		result.Outcome = "approval_required"
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseBlocked, "approval required for hooks: "+strings.Join(descriptions, "; "))
		a.syncVCSWorkspaces(ctx)
		return result, &forge.PushHooksApprovalError{Branch: currentBranch, Hooks: hooks}
	}

	ref := "refs/heads/" + currentBranch
	if _, err := runGitText(ctx, w.dir, "push", "-u", "--", "origin", ref+":"+ref); err != nil {
		recordPhase(forge.StackedPhasePush, forge.StackedPhaseFailed, err.Error())
		result.Outcome = failOutcome()
		a.syncVCSWorkspaces(ctx)
		return result, fmt.Errorf("git push -u origin %s: %w", currentBranch, err)
	}
	result.Pushed = true
	recordPhase(forge.StackedPhasePush, forge.StackedPhaseCompleted, "pushed origin/"+currentBranch)

	if action == forge.StackedActionCommitPush {
		result.Outcome = "completed"
		a.syncVCSWorkspaces(ctx)
		return result, nil
	}

	if a.forgeClient == nil {
		recordPhase(forge.StackedPhasePR, forge.StackedPhaseFailed, "forge client is not configured")
		result.Outcome = failOutcome()
		a.syncVCSWorkspaces(ctx)
		return result, errors.New("forge client is not configured")
	}

	title := strings.TrimSpace(req.PRTitle)
	body := strings.TrimSpace(req.PRBody)
	if title == "" || body == "" {
		gen, genErr := a.GenerateCopy(ctx, CopyRequest{
			Target: req.Target,
			Kind:   CopyKindPR,
			Base:   baseBranch,
			Head:   currentBranch,
		})
		if genErr != nil {
			recordPhase(forge.StackedPhasePR, forge.StackedPhaseFailed, genErr.Error())
			result.Outcome = failOutcome()
			a.syncVCSWorkspaces(ctx)
			return result, fmt.Errorf("generate PR copy: %w", genErr)
		}
		if title == "" {
			title = strings.TrimSpace(gen.Title)
		}
		if body == "" {
			body = strings.TrimSpace(gen.Body)
		}
	}
	if title == "" {
		recordPhase(forge.StackedPhasePR, forge.StackedPhaseFailed, "PR title is empty")
		result.Outcome = failOutcome()
		a.syncVCSWorkspaces(ctx)
		return result, errors.New("provide a PR title")
	}

	pr, created, err := a.forgeClient.CreatePR(ctx, forge.CreatePRInput{
		Cwd:    w.dir,
		Head:   currentBranch,
		Base:   baseBranch,
		Title:  title,
		Body:   body,
		Draft:  req.Draft,
		Labels: req.Labels,
	})
	if err != nil {
		recordPhase(forge.StackedPhasePR, forge.StackedPhaseFailed, err.Error())
		result.Outcome = failOutcome()
		a.syncVCSWorkspaces(ctx)
		return result, err
	}
	result.PRURL = pr.URL
	result.PRNumber = pr.Number
	result.PRCreated = created

	if w.thread.ID != "" {
		if _, linkErr := forge.LinkPR(ctx, a.store, w.thread.ID, pr.PullRequestIdentity, domain.PRLinkCreated); linkErr != nil {
			recordPhase(forge.StackedPhasePR, forge.StackedPhaseFailed, fmt.Sprintf("created %s but link failed: %v", pr.URL, linkErr))
			result.Outcome = "partial"
			a.syncVCSWorkspaces(ctx)
			return result, fmt.Errorf("created %s but link failed: %w", pr.URL, linkErr)
		}
		result.PRLinked = true
	}

	prDetail := pr.URL
	if !created {
		prDetail = "existing " + pr.URL
	}
	recordPhase(forge.StackedPhasePR, forge.StackedPhaseCompleted, prDetail)
	result.Outcome = "completed"
	a.syncVCSWorkspaces(ctx)
	return result, nil
}

func currentGitBranch(ctx context.Context, dir string) (string, bool) {
	branch, err := runGitText(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || branch == "" {
		return "", true
	}
	return branch, false
}

func detectBaseBranchName(ctx context.Context, dir, explicitBase string) string {
	if base := strings.TrimSpace(explicitBase); base != "" {
		return strings.TrimPrefix(base, "origin/")
	}
	if ref, err := runGitText(ctx, dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && ref != "" {
		return strings.TrimPrefix(ref, "origin/")
	}
	for _, candidate := range []string{"main", "master"} {
		if _, err := runGitText(ctx, dir, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+candidate); err == nil {
			return candidate
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if localBranchExistsInDir(ctx, dir, candidate) {
			return candidate
		}
	}
	return ""
}

func isProtectedBaseBranch(branch, baseBranch string) bool {
	if branch == "" {
		return false
	}
	if baseBranch != "" && branch == baseBranch {
		return true
	}
	return branch == "main" || branch == "master"
}

func localBranchExistsInDir(ctx context.Context, dir, branch string) bool {
	_, err := runGitText(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func validateGitBranchName(ctx context.Context, dir, branch string) error {
	if branch == "" {
		return errors.New("branch name is empty")
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if _, err := runGitText(ctx, dir, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("invalid branch name %q: %w", branch, err)
	}
	return nil
}
