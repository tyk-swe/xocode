package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/store"
)

func (a *App) CheckoutPullRequest(ctx context.Context, req forge.PRCheckoutRequest) (forge.PRCheckoutResult, error) {
	rawPR := strings.TrimSpace(req.PR)
	if rawPR == "" {
		return forge.PRCheckoutResult{}, errors.New("specify a pull request number or URL")
	}
	if a.forgeClient == nil {
		return forge.PRCheckoutResult{}, errors.New("forge client is not configured")
	}
	w, err := a.workspace(ctx, req.Target)
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}
	repoDir := w.project.WorkspaceRoot
	if _, err := runGitText(ctx, repoDir, "rev-parse", "--is-inside-work-tree"); err != nil {
		return forge.PRCheckoutResult{}, fmt.Errorf("project %s is not a Git repository: %w", repoDir, err)
	}

	id, err := a.prIdentity(ctx, w, rawPR)
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}
	pr, err := a.forgeClient.ReadPR(ctx, w.dir, id, nil)
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}
	if pr.Number <= 0 {
		return forge.PRCheckoutResult{}, fmt.Errorf("could not resolve pull request %q", rawPR)
	}

	fetched, err := fetchPRHeadRef(ctx, repoDir, pr)
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}

	if pr.HeadSHA != "" && !strings.EqualFold(fetched.commitSHA, pr.HeadSHA) {
		return forge.PRCheckoutResult{}, fmt.Errorf("fetched commit %s does not match PR head %s", fetched.commitSHA, pr.HeadSHA)
	}

	desiredBranch := strings.TrimSpace(req.Branch)
	if desiredBranch == "" {
		if pr.IsCrossRepository || strings.TrimSpace(pr.HeadBranch) == "" {
			desiredBranch = fmt.Sprintf("pr/%d", pr.Number)
		} else {
			desiredBranch = strings.TrimSpace(pr.HeadBranch)
		}
	}
	if err := validateGitBranchName(ctx, repoDir, desiredBranch); err != nil {
		return forge.PRCheckoutResult{}, err
	}

	if existing, found, err := a.findExistingPRThread(ctx, w.project.ID, pr.PullRequestIdentity); err != nil {
		return forge.PRCheckoutResult{}, err
	} else if found {
		return a.refreshExistingPRWorktree(ctx, existing, pr, fetched, req.ForceSync)
	}

	localBranch, baseRef, err := resolveCheckoutBranch(ctx, repoDir, pr.Number, desiredBranch, fetched.commitSHA)
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		if prTitle := strings.TrimSpace(pr.Title); prTitle != "" {
			title = fmt.Sprintf("PR #%d: %s", pr.Number, prTitle)
		} else {
			title = fmt.Sprintf("PR #%d", pr.Number)
		}
	}

	useWorktree := true
	source := cmp.Or(req.Source, domain.CreationSourceCLI)
	proj, err := a.CreateThread(ctx, CreateThreadInput{
		ProjectID:           w.project.ID,
		Title:               title,
		Worktree:            &useWorktree,
		Branch:              localBranch,
		BaseRef:             baseRef,
		SkipStartFromOrigin: true,
		Source:              source,
	})
	if err != nil {
		return forge.PRCheckoutResult{}, err
	}

	rollback := func(cause error) (forge.PRCheckoutResult, error) {
		if _, delErr := a.DeleteThread(context.WithoutCancel(ctx), proj.Thread.ID, true); delErr != nil {
			return forge.PRCheckoutResult{}, errors.Join(cause, fmt.Errorf("rollback PR checkout thread %s: %w", proj.Thread.ID, delErr))
		}
		return forge.PRCheckoutResult{}, cause
	}

	wtPath := proj.Thread.WorktreePath
	branch := cmp.Or(proj.Thread.Branch, localBranch)
	if wtPath != "" && branch != "" && fetched.trackingBranch != "" {
		if _, err := runGitText(ctx, wtPath, "branch", "--set-upstream-to="+fetched.trackingBranch, branch); err != nil {
			return rollback(fmt.Errorf("set upstream tracking %s for %s: %w", fetched.trackingBranch, branch, err))
		}
	}

	if _, err := forge.LinkPR(ctx, a.store, proj.Thread.ID, pr.PullRequestIdentity, domain.PRLinkUser); err != nil {
		return rollback(fmt.Errorf("link PR #%d to thread %s: %w", pr.Number, proj.Thread.ID, err))
	}
	a.syncVCSWorkspaces(ctx)

	return forge.PRCheckoutResult{
		ThreadID:          proj.Thread.ID,
		ThreadTitle:       proj.Thread.Title,
		WorktreePath:      wtPath,
		Branch:            branch,
		Upstream:          fetched.trackingBranch,
		PRURL:             pr.URL,
		PRNumber:          pr.Number,
		IsCrossRepository: pr.IsCrossRepository,
		Refreshed:         false,
		Linked:            true,
	}, nil
}

type fetchedPRRef struct {
	trackingRef       string
	trackingBranch    string
	commitSHA         string
	previousCommitSHA string
}

func fetchPRHeadRef(ctx context.Context, repoDir string, pr forge.PullRequestReadResult) (fetchedPRRef, error) {
	prRef := remotePRRef(pr)
	prTrackingRef := fmt.Sprintf("refs/remotes/origin/pr/%d", pr.Number)
	prTrackingBranch := fmt.Sprintf("origin/pr/%d", pr.Number)

	if !pr.IsCrossRepository && strings.TrimSpace(pr.HeadBranch) != "" {
		head := strings.TrimSpace(pr.HeadBranch)
		trackingRef := "refs/remotes/origin/" + head
		trackingBranch := "origin/" + head
		prevSHA, _ := runGitText(ctx, repoDir, "rev-parse", "--verify", trackingRef)
		if _, err := runGitText(ctx, repoDir, "fetch", "--no-tags", "--", "origin", "+refs/heads/"+head+":"+trackingRef); err == nil {
			sha, revErr := runGitText(ctx, repoDir, "rev-parse", "--verify", trackingRef)
			if revErr != nil {
				return fetchedPRRef{}, fmt.Errorf("resolve fetched ref %s: %w", trackingRef, revErr)
			}
			return fetchedPRRef{
				trackingRef:       trackingRef,
				trackingBranch:    trackingBranch,
				commitSHA:         sha,
				previousCommitSHA: prevSHA,
			}, nil
		}
	}

	prevSHA, _ := runGitText(ctx, repoDir, "rev-parse", "--verify", prTrackingRef)
	if _, err := runGitText(ctx, repoDir, "fetch", "--no-tags", "--", "origin", "+"+prRef+":"+prTrackingRef); err != nil {
		return fetchedPRRef{}, fmt.Errorf("fetch PR #%d ref %s: %w", pr.Number, prRef, err)
	}
	sha, err := runGitText(ctx, repoDir, "rev-parse", "--verify", prTrackingRef)
	if err != nil {
		return fetchedPRRef{}, fmt.Errorf("resolve fetched PR ref %s: %w", prTrackingRef, err)
	}
	return fetchedPRRef{
		trackingRef:       prTrackingRef,
		trackingBranch:    prTrackingBranch,
		commitSHA:         sha,
		previousCommitSHA: prevSHA,
	}, nil
}

func remotePRRef(pr forge.PullRequestReadResult) string {
	if strings.Contains(strings.ToLower(pr.URL), "/-/merge_requests/") {
		return fmt.Sprintf("refs/merge-requests/%d/head", pr.Number)
	}
	return fmt.Sprintf("refs/pull/%d/head", pr.Number)
}

func (a *App) findExistingPRThread(ctx context.Context, projectID domain.ProjectID, id forge.PullRequestIdentity) (domain.ThreadShell, bool, error) {
	shells, err := a.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: projectID})
	if err != nil {
		return domain.ThreadShell{}, false, err
	}
	for i := range shells {
		shell := shells[i]
		if shell.DeletedAt != nil || !shell.WorktreeOwned || shell.WorktreeCleanedAt != nil || strings.TrimSpace(shell.WorktreePath) == "" {
			continue
		}
		if _, statErr := os.Stat(shell.WorktreePath); statErr != nil {
			continue
		}
		links, linkErr := a.store.ThreadLinks().ListPullRequests(ctx, shell.ID)
		if linkErr != nil {
			return domain.ThreadShell{}, false, linkErr
		}
		for _, link := range links {
			if link.Number == id.Number &&
				(id.Host == "" || strings.EqualFold(link.Host, id.Host)) &&
				(id.Repository == "" || strings.EqualFold(link.Repository, id.Repository)) {
				return shell, true, nil
			}
		}
	}
	return domain.ThreadShell{}, false, nil
}

func (a *App) refreshExistingPRWorktree(
	ctx context.Context,
	existing domain.ThreadShell,
	pr forge.PullRequestReadResult,
	fetched fetchedPRRef,
	forceSync bool,
) (forge.PRCheckoutResult, error) {
	if err := a.engine.Workspaces.AssertCheckoutIdle(ctx, existing.WorktreePath, ""); err != nil {
		return forge.PRCheckoutResult{}, err
	}
	branch, detached := currentGitBranch(ctx, existing.WorktreePath)
	tracking, err := runGitText(ctx, existing.WorktreePath, "rev-parse", "--symbolic-full-name", "@{upstream}")
	if detached || err != nil || tracking != fetched.trackingRef {
		return forge.PRCheckoutResult{}, fmt.Errorf("cannot refresh PR #%d because the worktree no longer tracks %s", pr.Number, fetched.trackingBranch)
	}
	dirty, err := checkpoint.IsWorktreeDirty(ctx, existing.WorktreePath)
	if err != nil {
		return forge.PRCheckoutResult{}, fmt.Errorf("check worktree dirty status for %s: %w", existing.WorktreePath, err)
	}
	if dirty.HasUncommitted || dirty.PausedOperation != "" || len(dirty.DirtySubmodules) > 0 || len(dirty.NestedRepos) > 0 {
		return forge.PRCheckoutResult{}, fmt.Errorf("cannot refresh PR #%d worktree %s: %s", pr.Number, existing.WorktreePath, cmp.Or(dirty.Reason, "uncommitted changes"))
	}

	if _, err := runGitText(ctx, existing.WorktreePath, "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", fetched.commitSHA); err != nil {
		if !forceSync && hasLocalOnlyCommits(ctx, existing.WorktreePath, fetched) {
			return forge.PRCheckoutResult{}, &forge.PRForceSyncRequiredError{
				PRNumber:     pr.Number,
				WorktreePath: existing.WorktreePath,
				Branch:       branch,
			}
		}
		if _, resetErr := runGitText(ctx, existing.WorktreePath, "reset", "--hard", fetched.commitSHA); resetErr != nil {
			return forge.PRCheckoutResult{}, fmt.Errorf("reset PR #%d worktree %s to %s: %w", pr.Number, existing.WorktreePath, fetched.commitSHA, resetErr)
		}
	}

	if _, err := forge.LinkPR(ctx, a.store, existing.ID, pr.PullRequestIdentity, domain.PRLinkUser); err != nil {
		return forge.PRCheckoutResult{}, fmt.Errorf("link PR #%d to thread %s: %w", pr.Number, existing.ID, err)
	}
	a.syncVCSWorkspaces(ctx)

	return forge.PRCheckoutResult{
		ThreadID:          existing.ID,
		ThreadTitle:       existing.Title,
		WorktreePath:      existing.WorktreePath,
		Branch:            branch,
		Upstream:          fetched.trackingBranch,
		PRURL:             pr.URL,
		PRNumber:          pr.Number,
		IsCrossRepository: pr.IsCrossRepository,
		Refreshed:         true,
		Linked:            true,
	}, nil
}

func hasLocalOnlyCommits(ctx context.Context, wtPath string, fetched fetchedPRRef) bool {
	if fetched.previousCommitSHA != "" {
		if _, err := runGitText(ctx, wtPath, "merge-base", "--is-ancestor", "HEAD", fetched.previousCommitSHA); err == nil {
			return false
		}
	}
	if count, err := runGitText(ctx, wtPath, "rev-list", "--count", "HEAD", "--not", "--remotes=origin"); err == nil && count == "0" {
		return false
	}
	if fetched.trackingRef != "" {
		if _, err := runGitText(ctx, wtPath, "merge-base", "--is-ancestor", "HEAD", fetched.trackingRef+"@{1}"); err == nil {
			return false
		}
	}
	return true
}

func resolveCheckoutBranch(ctx context.Context, repoDir string, prNumber int, desired, fetchedSHA string) (string, string, error) {
	worktrees, _ := checkpoint.ListWorktrees(ctx, repoDir)
	checkedOut := make([]string, 0, len(worktrees))
	for _, wt := range worktrees {
		if wt.Branch != "" {
			checkedOut = append(checkedOut, wt.Branch)
		}
	}

	candidates := []string{
		desired,
		fmt.Sprintf("pr/%d", prNumber),
		fmt.Sprintf("pr/%d-%s", prNumber, sanitizePRBranchSlug(desired)),
	}
	for i := 2; i <= 10; i++ {
		candidates = append(candidates, fmt.Sprintf("pr/%d-%d", prNumber, i))
	}

	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if validateGitBranchName(ctx, repoDir, candidate) != nil {
			continue
		}
		if slices.Contains(checkedOut, candidate) {
			continue
		}
		if !localBranchExistsInDir(ctx, repoDir, candidate) {
			return candidate, fetchedSHA, nil
		}
		if sha, err := runGitText(ctx, repoDir, "rev-parse", "--verify", "refs/heads/"+candidate); err == nil && sha == fetchedSHA {
			return candidate, "", nil
		}
	}
	return "", "", fmt.Errorf("could not find an available local branch name for PR #%d", prNumber)
}

func sanitizePRBranchSlug(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
