package forge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ResolvedStack struct {
	Target       PullRequestReadResult
	StackBase    string
	MergedLayers []PullRequestReadResult
	OpenLayers   []PullRequestReadResult
}

type MergeStackInput struct {
	Cwd             string
	Target          PullRequestIdentity
	Linked          []domain.ThreadLinkedPullRequest
	ExpectedHeadSHA string
	Method          string
	Auto            bool
}

type RebaseStackInput struct {
	Cwd             string
	Target          PullRequestIdentity
	Linked          []domain.ThreadLinkedPullRequest
	ExpectedHeadSHA string
}

type StackResult struct {
	URL     string      `json:"url,omitempty"`
	Outcome string      `json:"outcome,omitempty"`
	Steps   []StackStep `json:"steps,omitempty"`
}

type stackNode struct {
	id         PullRequestIdentity
	title      string
	headBranch string
	baseBranch string
	state      domain.PullRequestState
	live       *PullRequestReadResult
}

func ResolveStack(ctx context.Context, client Client, cwd string, target PullRequestIdentity, linked []domain.ThreadLinkedPullRequest) (ResolvedStack, error) {
	if client == nil {
		return ResolvedStack{}, errors.New("forge client is not configured")
	}
	targetPR, err := client.ReadPR(ctx, cwd, target, nil)
	if err != nil {
		return ResolvedStack{}, err
	}
	if targetPR.State != domain.PullRequestStateOpen {
		return ResolvedStack{}, fmt.Errorf("pull request #%d is %s, only open pull requests can be stacked", targetPR.Number, targetPR.State)
	}
	if strings.TrimSpace(targetPR.HeadBranch) == "" || strings.TrimSpace(targetPR.BaseBranch) == "" {
		return ResolvedStack{}, fmt.Errorf("pull request #%d is missing head or base branch metadata", targetPR.Number)
	}

	summaries, err := client.ListPRs(ctx, cwd, "open", "", 100)
	if err != nil {
		return ResolvedStack{}, err
	}

	nodesByNumber := map[int]stackNode{
		targetPR.Number: {
			id:         targetPR.PullRequestIdentity,
			title:      targetPR.Title,
			headBranch: targetPR.HeadBranch,
			baseBranch: targetPR.BaseBranch,
			state:      targetPR.State,
			live:       &targetPR,
		},
	}

	for _, s := range summaries {
		if s.IsCrossRepository {
			continue
		}
		if _, exists := nodesByNumber[s.Number]; exists {
			continue
		}
		state := cmp.Or(s.State, domain.PullRequestStateOpen)
		nodesByNumber[s.Number] = stackNode{
			id: PullRequestIdentity{
				Host:       targetPR.Host,
				Repository: targetPR.Repository,
				Number:     s.Number,
				URL:        s.URL,
			},
			title:      s.Title,
			headBranch: s.HeadBranch,
			baseBranch: s.BaseBranch,
			state:      state,
		}
	}

	for _, l := range linked {
		if !sameRepoLink(targetPR.PullRequestIdentity, l) {
			continue
		}
		if _, exists := nodesByNumber[l.Number]; exists {
			continue
		}
		state := domain.PullRequestStateOpen
		if l.State != nil {
			state = *l.State
		}
		nodesByNumber[l.Number] = stackNode{
			id: PullRequestIdentity{
				Host:       cmp.Or(l.Host, targetPR.Host),
				Repository: cmp.Or(l.Repository, targetPR.Repository),
				Number:     l.Number,
				URL:        l.URL,
			},
			title:      l.Title,
			headBranch: l.HeadBranch,
			baseBranch: l.BaseBranch,
			state:      state,
		}
	}

	openByHead := map[string][]stackNode{}
	openByBase := map[string][]stackNode{}
	mergedByHead := map[string][]stackNode{}
	for _, node := range nodesByNumber {
		if node.headBranch == "" {
			continue
		}
		switch node.state {
		case domain.PullRequestStateOpen:
			openByHead[node.headBranch] = append(openByHead[node.headBranch], node)
			if node.baseBranch != "" {
				openByBase[node.baseBranch] = append(openByBase[node.baseBranch], node)
			}
		case domain.PullRequestStateMerged:
			mergedByHead[node.headBranch] = append(mergedByHead[node.headBranch], node)
		}
	}
	for k := range openByHead {
		slices.SortFunc(openByHead[k], func(a, b stackNode) int { return cmp.Compare(a.id.Number, b.id.Number) })
	}
	for k := range openByBase {
		slices.SortFunc(openByBase[k], func(a, b stackNode) int { return cmp.Compare(a.id.Number, b.id.Number) })
	}
	for k := range mergedByHead {
		slices.SortFunc(mergedByHead[k], func(a, b stackNode) int { return cmp.Compare(a.id.Number, b.id.Number) })
	}

	var openRev []stackNode
	var mergedRev []PullRequestReadResult
	visitedNums := map[int]bool{}
	visitedBranches := map[string]bool{}
	branchTrail := []string{}

	cur := nodesByNumber[targetPR.Number]
	stackBase := cur.baseBranch
	for {
		if cur.headBranch == cur.baseBranch {
			return ResolvedStack{}, fmt.Errorf("cyclic stack detected on branch %q (#%d)", cur.headBranch, cur.id.Number)
		}
		if dup := openByHead[cur.headBranch]; len(dup) > 1 {
			return ResolvedStack{}, fmt.Errorf("ambiguous stack: multiple open pull requests share head branch %q (%s)", cur.headBranch, formatNodeList(dup))
		}
		if children := openByBase[cur.headBranch]; len(children) > 1 {
			return ResolvedStack{}, fmt.Errorf("ambiguous branching stack at branch %q: multiple open child branches (%s)", cur.headBranch, formatNodeList(children))
		}

		visitedNums[cur.id.Number] = true
		visitedBranches[cur.headBranch] = true
		branchTrail = append(branchTrail, cur.headBranch)
		openRev = append(openRev, cur)
		stackBase = cur.baseBranch

		parents := openByHead[cur.baseBranch]
		if len(parents) > 1 {
			return ResolvedStack{}, fmt.Errorf("ambiguous stack: multiple open pull requests share head branch %q (%s)", cur.baseBranch, formatNodeList(parents))
		}
		if len(parents) == 1 {
			parent := parents[0]
			if visitedNums[parent.id.Number] || visitedBranches[parent.headBranch] {
				cycle := append(slices.Clone(branchTrail), parent.headBranch)
				return ResolvedStack{}, fmt.Errorf("cyclic stack detected involving branches %s", strings.Join(cycle, " -> "))
			}
			cur = parent
			continue
		}

		defaultBranch := remoteDefaultBranch(ctx, cwd)
		mergedLoaded := false
		nextBase := cur.baseBranch
		for nextBase != "" && (defaultBranch == "" || nextBase != defaultBranch) {
			candidates := mergedByHead[nextBase]
			if len(candidates) == 0 && !mergedLoaded {
				mergedLoaded = true
				mergedSummaries, err := client.ListPRs(ctx, cwd, "merged", "", 100)
				if err != nil {
					return ResolvedStack{}, err
				}
				for _, s := range mergedSummaries {
					if s.IsCrossRepository || s.HeadBranch == "" {
						continue
					}
					if s.State != "" && s.State != domain.PullRequestStateMerged {
						continue
					}
					if _, exists := nodesByNumber[s.Number]; exists {
						continue
					}
					node := stackNode{
						id: PullRequestIdentity{
							Host:       targetPR.Host,
							Repository: targetPR.Repository,
							Number:     s.Number,
							URL:        s.URL,
						},
						title:      s.Title,
						headBranch: s.HeadBranch,
						baseBranch: s.BaseBranch,
						state:      domain.PullRequestStateMerged,
					}
					nodesByNumber[s.Number] = node
					mergedByHead[node.headBranch] = append(mergedByHead[node.headBranch], node)
				}
				for k := range mergedByHead {
					slices.SortFunc(mergedByHead[k], func(a, b stackNode) int { return cmp.Compare(a.id.Number, b.id.Number) })
				}
				candidates = mergedByHead[nextBase]
			}
			if len(candidates) == 0 {
				break
			}
			candidate := candidates[len(candidates)-1]
			if visitedNums[candidate.id.Number] || visitedBranches[candidate.headBranch] {
				cycle := append(slices.Clone(branchTrail), candidate.headBranch)
				return ResolvedStack{}, fmt.Errorf("cyclic stack detected involving branches %s", strings.Join(cycle, " -> "))
			}
			live, err := client.ReadPR(ctx, cwd, candidate.id, nil)
			if err != nil {
				return ResolvedStack{}, err
			}
			if live.State != domain.PullRequestStateMerged || live.IsCrossRepository {
				break
			}
			visitedNums[live.Number] = true
			visitedBranches[live.HeadBranch] = true
			branchTrail = append(branchTrail, live.HeadBranch)
			mergedRev = append(mergedRev, live)
			stackBase = live.BaseBranch
			nextBase = live.BaseBranch
		}
		break
	}

	slices.Reverse(openRev)
	slices.Reverse(mergedRev)

	openLayers := make([]PullRequestReadResult, 0, len(openRev))
	for _, node := range openRev {
		var live PullRequestReadResult
		if node.live != nil {
			live = *node.live
		} else {
			read, err := client.ReadPR(ctx, cwd, node.id, nil)
			if err != nil {
				return ResolvedStack{}, err
			}
			live = read
		}
		if live.State == domain.PullRequestStateMerged && live.Number != targetPR.Number {
			wasEmpty := len(mergedRev) == 0
			mergedRev = append(mergedRev, live)
			if wasEmpty && len(openLayers) == 0 && live.BaseBranch != "" {
				stackBase = live.BaseBranch
			}
			continue
		}
		if live.State != domain.PullRequestStateOpen {
			return ResolvedStack{}, fmt.Errorf("pull request #%d (%s) is %s, cannot proceed with stack operation", live.Number, live.HeadBranch, live.State)
		}
		openLayers = append(openLayers, live)
	}

	if len(openLayers) == 0 {
		return ResolvedStack{}, fmt.Errorf("no open pull requests found in stack for #%d", targetPR.Number)
	}
	if len(mergedRev) == 0 {
		stackBase = openLayers[0].BaseBranch
	}

	return ResolvedStack{
		Target:       targetPR,
		StackBase:    stackBase,
		MergedLayers: mergedRev,
		OpenLayers:   openLayers,
	}, nil
}

func MergeStack(ctx context.Context, client Client, in MergeStackInput) (StackResult, error) {
	resolved, err := ResolveStack(ctx, client, in.Cwd, in.Target, in.Linked)
	if err != nil {
		return StackResult{}, err
	}
	res := StackResult{URL: resolved.Target.URL}
	if in.ExpectedHeadSHA != "" && resolved.Target.HeadSHA != in.ExpectedHeadSHA {
		return res, fmt.Errorf("reviewed head %s is stale, current head is %s", in.ExpectedHeadSHA, resolved.Target.HeadSHA)
	}

	for _, merged := range resolved.MergedLayers {
		res.Steps = append(res.Steps, StackStep{
			Number:     merged.Number,
			URL:        merged.URL,
			Title:      merged.Title,
			HeadBranch: merged.HeadBranch,
			BaseBranch: merged.BaseBranch,
			Status:     StackStepSkipped,
			OldHeadSHA: merged.HeadSHA,
			Detail:     "already merged",
		})
	}

	completedOpen := 0
	for i, layer := range resolved.OpenLayers {
		if err := ctx.Err(); err != nil {
			appendSkipped(&res.Steps, resolved.OpenLayers[i:], "cancelled")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, err
		}

		step := StackStep{
			Number:     layer.Number,
			URL:        layer.URL,
			Title:      layer.Title,
			HeadBranch: layer.HeadBranch,
			BaseBranch: layer.BaseBranch,
			OldHeadSHA: layer.HeadSHA,
		}

		current, err := client.ReadPR(ctx, in.Cwd, layer.PullRequestIdentity, nil)
		if err != nil {
			step.Status = StackStepFailed
			step.Detail = err.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("read PR #%d (%s): %w", layer.Number, layer.HeadBranch, err)
		}
		if current.State == domain.PullRequestStateMerged {
			step.Status = StackStepSkipped
			step.Detail = "already merged"
			res.Steps = append(res.Steps, step)
			continue
		}
		if current.State != domain.PullRequestStateOpen {
			step.Status = StackStepFailed
			step.Detail = fmt.Sprintf("pull request is %s", current.State)
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("PR #%d (%s) is %s", layer.Number, layer.HeadBranch, current.State)
		}
		if current.HeadSHA == "" {
			step.Status = StackStepFailed
			step.Detail = "missing head commit SHA"
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("PR #%d (%s) has no head commit SHA", layer.Number, layer.HeadBranch)
		}
		if layer.HeadSHA != "" && current.HeadSHA != layer.HeadSHA {
			step.Status = StackStepFailed
			step.Detail = fmt.Sprintf("head moved from %s to %s", layer.HeadSHA, current.HeadSHA)
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("PR #%d (%s) head moved from %s to %s", layer.Number, layer.HeadBranch, layer.HeadSHA, current.HeadSHA)
		}

		if resolved.StackBase != "" && current.BaseBranch != resolved.StackBase {
			base := resolved.StackBase
			if _, err := client.UpdatePR(ctx, UpdatePRInput{
				Cwd:    in.Cwd,
				Target: layer.PullRequestIdentity,
				Base:   &base,
			}); err != nil {
				step.Status = StackStepFailed
				step.Detail = fmt.Sprintf("retarget base to %s: %v", base, err)
				res.Steps = append(res.Steps, step)
				appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
				res.Outcome = stackOutcome(completedOpen, true)
				return res, fmt.Errorf("retarget PR #%d (%s) base to %s: %w", layer.Number, layer.HeadBranch, base, err)
			}
			step.BaseBranch = base
			step.Retargeted = base
		}

		_, state, err := client.MergePR(ctx, MergePRInput{
			Cwd:             in.Cwd,
			Target:          layer.PullRequestIdentity,
			ExpectedHeadSHA: current.HeadSHA,
			Method:          in.Method,
			Auto:            in.Auto,
		})
		if err != nil {
			step.Status = StackStepFailed
			step.Detail = err.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("merge PR #%d (%s): %w", layer.Number, layer.HeadBranch, err)
		}

		completedOpen++
		step.Status = StackStepCompleted
		if state != nil && *state == domain.PullRequestStateOpen {
			step.Detail = "auto-merge enabled"
			res.Steps = append(res.Steps, step)
			if i+1 < len(resolved.OpenLayers) {
				appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], fmt.Sprintf("waiting for #%d to merge", layer.Number))
				res.Outcome = "auto_merge_enabled"
				return res, nil
			}
			res.Outcome = "auto_merge_enabled"
			return res, nil
		}
		step.Detail = "merged"
		res.Steps = append(res.Steps, step)
	}

	res.Outcome = "merged"
	return res, nil
}

func RebaseStack(ctx context.Context, client Client, in RebaseStackInput) (StackResult, error) {
	resolved, err := ResolveStack(ctx, client, in.Cwd, in.Target, in.Linked)
	if err != nil {
		return StackResult{}, err
	}
	res := StackResult{URL: resolved.Target.URL}
	if in.ExpectedHeadSHA != "" && resolved.Target.HeadSHA != in.ExpectedHeadSHA {
		return res, fmt.Errorf("reviewed head %s is stale, current head is %s", in.ExpectedHeadSHA, resolved.Target.HeadSHA)
	}
	if strings.TrimSpace(in.Cwd) == "" {
		return res, errors.New("no repository folder")
	}
	if err := validateGitBranchName(resolved.StackBase); err != nil {
		return res, fmt.Errorf("invalid stack base branch %q: %w", resolved.StackBase, err)
	}
	for _, layer := range resolved.OpenLayers {
		if layer.IsCrossRepository {
			return res, fmt.Errorf("PR #%d (%s) is from a fork or cross-repository branch and cannot be rebased onto origin", layer.Number, layer.HeadBranch)
		}
		if err := validateGitBranchName(layer.HeadBranch); err != nil {
			return res, fmt.Errorf("invalid head branch %q on PR #%d: %w", layer.HeadBranch, layer.Number, err)
		}
		if strings.TrimSpace(layer.HeadSHA) == "" {
			return res, fmt.Errorf("PR #%d (%s) has no head commit SHA", layer.Number, layer.HeadBranch)
		}
	}
	if originURL, err := originRemote(ctx, in.Cwd); err == nil {
		if remote, err := ParseRemote(originURL); err == nil {
			if resolved.Target.Repository != "" && !strings.EqualFold(remote.Repository, resolved.Target.Repository) {
				return res, fmt.Errorf("origin remote %q does not match pull request repository %q", remote.Repository, resolved.Target.Repository)
			}
			if resolved.Target.Host != "" && remote.Host != "" && !strings.EqualFold(remote.Host, resolved.Target.Host) {
				return res, fmt.Errorf("origin remote host %q does not match pull request host %q", remote.Host, resolved.Target.Host)
			}
		}
	}

	for _, merged := range resolved.MergedLayers {
		res.Steps = append(res.Steps, StackStep{
			Number:     merged.Number,
			URL:        merged.URL,
			Title:      merged.Title,
			HeadBranch: merged.HeadBranch,
			BaseBranch: merged.BaseBranch,
			Status:     StackStepSkipped,
			OldHeadSHA: merged.HeadSHA,
			Detail:     "already merged",
		})
	}

	tmpRefPrefix := "refs/xocode/stack-tmp/" + uuid.NewString()
	baseRef := tmpRefPrefix + "/base"
	layerRefs := make([]string, len(resolved.OpenLayers))
	tmpRefs := make([]string, 0, len(resolved.OpenLayers)+2)
	tmpRefs = append(tmpRefs, baseRef)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ghTimeout)
		defer cancel()
		for _, ref := range tmpRefs {
			_ = runGit(cleanupCtx, in.Cwd, "update-ref", "-d", ref)
		}
	}()

	fetchArgs := []string{"fetch", "--no-tags", "--no-write-fetch-head", "--refmap=", "origin", fmt.Sprintf("+refs/heads/%s:%s", resolved.StackBase, baseRef)}
	for i, layer := range resolved.OpenLayers {
		ref := fmt.Sprintf("%s/layer-%d", tmpRefPrefix, i)
		layerRefs[i] = ref
		tmpRefs = append(tmpRefs, ref)
		fetchArgs = append(fetchArgs, fmt.Sprintf("+refs/heads/%s:%s", layer.HeadBranch, ref))
	}
	if err := runGit(ctx, in.Cwd, fetchArgs...); err != nil {
		return res, fmt.Errorf("fetch remote stack branches: %w", err)
	}

	stackBaseSHA, err := gitOutput(ctx, in.Cwd, "rev-parse", "--verify", baseRef+"^{commit}")
	if err != nil {
		return res, fmt.Errorf("resolve remote base branch %q: %w", resolved.StackBase, err)
	}

	oldSHAs := make([]string, len(resolved.OpenLayers))
	for i, layer := range resolved.OpenLayers {
		remoteSHA, err := gitOutput(ctx, in.Cwd, "rev-parse", "--verify", layerRefs[i]+"^{commit}")
		if err != nil {
			return res, fmt.Errorf("resolve remote branch %q for PR #%d: %w", layer.HeadBranch, layer.Number, err)
		}
		if remoteSHA != layer.HeadSHA {
			return res, fmt.Errorf("PR #%d (%s) remote branch is at %s, expected %s", layer.Number, layer.HeadBranch, remoteSHA, layer.HeadSHA)
		}
		oldSHAs[i] = remoteSHA
	}

	var mergedParentOldSHA string
	if len(resolved.MergedLayers) > 0 {
		lastMerged := resolved.MergedLayers[len(resolved.MergedLayers)-1]
		if validateGitBranchName(lastMerged.HeadBranch) == nil {
			mergedRef := tmpRefPrefix + "/merged-parent"
			tmpRefs = append(tmpRefs, mergedRef)
			if err := runGit(ctx, in.Cwd, "fetch", "--no-tags", "--no-write-fetch-head", "--refmap=", "origin", fmt.Sprintf("+refs/heads/%s:%s", lastMerged.HeadBranch, mergedRef)); err == nil {
				if sha, err := gitOutput(ctx, in.Cwd, "rev-parse", "--verify", mergedRef+"^{commit}"); err == nil {
					if verified, ok := resolveMergedParentBase(ctx, in.Cwd, sha, oldSHAs[0], stackBaseSHA); ok {
						mergedParentOldSHA = verified
					}
				}
			}
		}
		if mergedParentOldSHA == "" && lastMerged.HeadSHA != "" {
			if verified, ok := resolveMergedParentBase(ctx, in.Cwd, lastMerged.HeadSHA, oldSHAs[0], stackBaseSHA); ok {
				mergedParentOldSHA = verified
			}
		}
	}

	tempParent, err := os.MkdirTemp("", "xocode-stack-rebase-*")
	if err != nil {
		return res, fmt.Errorf("create temporary worktree directory: %w", err)
	}
	wtPath := filepath.Join(tempParent, "worktree")
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ghTimeout)
		defer cancel()
		_ = runGit(cleanupCtx, in.Cwd, "worktree", "remove", "--force", "--", wtPath)
		_ = runGit(cleanupCtx, in.Cwd, "worktree", "prune")
		_ = os.RemoveAll(tempParent)
	}()

	if err := runGit(ctx, in.Cwd, "-c", "core.hooksPath=/dev/null", "worktree", "add", "--detach", "--", wtPath, stackBaseSHA); err != nil {
		return res, fmt.Errorf("create temporary detached worktree: %w", err)
	}

	rebaseConfig := rebaseGitConfigArgs(ctx, wtPath)
	completedOpen := 0
	prevOldSHA := mergedParentOldSHA
	prevNewSHA := stackBaseSHA

	for i, layer := range resolved.OpenLayers {
		if err := ctx.Err(); err != nil {
			appendSkipped(&res.Steps, resolved.OpenLayers[i:], "cancelled")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, err
		}

		oldSHA := oldSHAs[i]
		step := StackStep{
			Number:     layer.Number,
			URL:        layer.URL,
			Title:      layer.Title,
			HeadBranch: layer.HeadBranch,
			BaseBranch: layer.BaseBranch,
			OldHeadSHA: oldSHA,
		}

		if err := runGit(ctx, wtPath, "-c", "core.hooksPath=/dev/null", "checkout", "--detach", oldSHA); err != nil {
			step.Status = StackStepFailed
			step.Detail = err.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("checkout PR #%d (%s): %w", layer.Number, layer.HeadBranch, err)
		}

		var rebaseArgs []string
		if prevOldSHA != "" && prevOldSHA != prevNewSHA {
			rebaseArgs = append(slices.Clone(rebaseConfig), "rebase", "--onto", prevNewSHA, prevOldSHA, oldSHA)
		} else {
			rebaseArgs = append(slices.Clone(rebaseConfig), "rebase", prevNewSHA)
		}
		if rebaseErr := runGit(ctx, wtPath, rebaseArgs...); rebaseErr != nil {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ghTimeout)
			_ = runGit(abortCtx, wtPath, "-c", "core.hooksPath=/dev/null", "rebase", "--abort")
			cancel()
			step.Status = StackStepFailed
			step.Detail = rebaseErr.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("rebase PR #%d (%s): %w", layer.Number, layer.HeadBranch, rebaseErr)
		}

		newSHA, err := gitOutput(ctx, wtPath, "rev-parse", "HEAD")
		if err != nil {
			step.Status = StackStepFailed
			step.Detail = err.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("resolve rebased head for PR #%d (%s): %w", layer.Number, layer.HeadBranch, err)
		}
		step.NewHeadSHA = newSHA

		if newSHA == oldSHA {
			step.Status = StackStepSkipped
			step.Detail = "already up to date"
			if i == 0 && len(resolved.MergedLayers) > 0 && layer.BaseBranch != resolved.StackBase {
				base := resolved.StackBase
				if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: in.Cwd, Target: layer.PullRequestIdentity, Base: &base}); err != nil {
					step.Status = StackStepFailed
					step.Detail = fmt.Sprintf("retarget base to %s: %v", base, err)
					res.Steps = append(res.Steps, step)
					appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
					res.Outcome = stackOutcome(completedOpen, true)
					return res, fmt.Errorf("retarget PR #%d (%s) base to %s: %w", layer.Number, layer.HeadBranch, base, err)
				}
				step.BaseBranch = base
				step.Retargeted = base
				step.Status = StackStepCompleted
				step.Detail = "retargeted base to " + base
				completedOpen++
			}
			res.Steps = append(res.Steps, step)
			prevOldSHA = oldSHA
			prevNewSHA = newSHA
			continue
		}

		lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", layer.HeadBranch, oldSHA)
		refspec := fmt.Sprintf("%s:refs/heads/%s", newSHA, layer.HeadBranch)
		if err := runGit(ctx, wtPath, "-c", "core.hooksPath=/dev/null", "push", lease, "--", "origin", refspec); err != nil {
			step.Status = StackStepFailed
			step.Detail = err.Error()
			res.Steps = append(res.Steps, step)
			appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
			res.Outcome = stackOutcome(completedOpen, true)
			return res, fmt.Errorf("push rebased PR #%d (%s): %w", layer.Number, layer.HeadBranch, err)
		}

		if i == 0 && len(resolved.MergedLayers) > 0 && layer.BaseBranch != resolved.StackBase {
			base := resolved.StackBase
			if _, err := client.UpdatePR(ctx, UpdatePRInput{Cwd: in.Cwd, Target: layer.PullRequestIdentity, Base: &base}); err != nil {
				step.Status = StackStepFailed
				step.Detail = fmt.Sprintf("rebased and pushed, but retarget base to %s failed: %v", base, err)
				res.Steps = append(res.Steps, step)
				appendSkipped(&res.Steps, resolved.OpenLayers[i+1:], "stopped after earlier failure")
				res.Outcome = stackOutcome(completedOpen+1, true)
				return res, fmt.Errorf("retarget PR #%d (%s) base to %s: %w", layer.Number, layer.HeadBranch, base, err)
			}
			step.BaseBranch = base
			step.Retargeted = base
		}

		completedOpen++
		step.Status = StackStepCompleted
		step.Detail = "rebased and pushed"
		res.Steps = append(res.Steps, step)
		prevOldSHA = oldSHA
		prevNewSHA = newSHA
	}

	if completedOpen == 0 {
		res.Outcome = "up_to_date"
	} else {
		res.Outcome = "rebased"
	}
	return res, nil
}

func sameRepoLink(target PullRequestIdentity, link domain.ThreadLinkedPullRequest) bool {
	if target.Repository != "" && link.Repository != "" && target.Repository != link.Repository {
		return false
	}
	if target.Host != "" && link.Host != "" && target.Host != link.Host {
		return false
	}
	return true
}

func formatNodeList(nodes []stackNode) string {
	parts := make([]string, len(nodes))
	for i, n := range nodes {
		parts[i] = fmt.Sprintf("%s (#%d)", n.headBranch, n.id.Number)
	}
	return strings.Join(parts, ", ")
}

func appendSkipped(dst *[]StackStep, layers []PullRequestReadResult, reason string) {
	for _, layer := range layers {
		*dst = append(*dst, StackStep{
			Number:     layer.Number,
			URL:        layer.URL,
			Title:      layer.Title,
			HeadBranch: layer.HeadBranch,
			BaseBranch: layer.BaseBranch,
			Status:     StackStepSkipped,
			OldHeadSHA: layer.HeadSHA,
			Detail:     reason,
		})
	}
}

func stackOutcome(completed int, failed bool) string {
	if failed {
		if completed > 0 {
			return "partial"
		}
		return "failed"
	}
	return "completed"
}

func remoteDefaultBranch(ctx context.Context, cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	ref, err := gitOutput(ctx, cwd, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(ref, "refs/remotes/origin/")
}

func resolveMergedParentBase(ctx context.Context, cwd, candidate, descendant, targetBase string) (string, bool) {
	c := strings.TrimSpace(candidate)
	if c == "" || strings.HasPrefix(c, "-") {
		return "", false
	}
	sha, err := gitOutput(ctx, cwd, "rev-parse", "--verify", c+"^{commit}")
	if err != nil {
		return "", false
	}
	base := sha
	if err := runGit(ctx, cwd, "merge-base", "--is-ancestor", sha, descendant); err != nil {
		mb, err := gitOutput(ctx, cwd, "merge-base", sha, descendant)
		if err != nil || mb == "" {
			return "", false
		}
		base = mb
	}
	if err := runGit(ctx, cwd, "merge-base", "--is-ancestor", base, targetBase); err == nil {
		return "", false
	}
	return base, true
}

func rebaseGitConfigArgs(ctx context.Context, wtPath string) []string {
	args := []string{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}
	if name, err := gitOutput(ctx, wtPath, "config", "--get", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		if strings.TrimSpace(os.Getenv("GIT_COMMITTER_NAME")) == "" {
			args = append(args, "-c", "user.name=xocode")
		}
	}
	if email, err := gitOutput(ctx, wtPath, "config", "--get", "user.email"); err != nil || strings.TrimSpace(email) == "" {
		if strings.TrimSpace(os.Getenv("GIT_COMMITTER_EMAIL")) == "" {
			args = append(args, "-c", "user.email=xocode@local")
		}
	}
	return args
}

func validateGitBranchName(name string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return errors.New("branch name is empty")
	}
	if strings.HasPrefix(name, "-") {
		return errors.New("branch name cannot start with '-'")
	}
	if name == "@" {
		return errors.New("branch name cannot be '@'")
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return errors.New("branch name has invalid slash placement")
	}
	if strings.HasSuffix(name, ".") {
		return errors.New("branch name cannot end with '.'")
	}
	if strings.ContainsAny(name, " \t\r\n~^:?*[\\") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return errors.New("branch name contains invalid git ref characters")
	}
	for i := range len(name) {
		if name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("branch name contains ASCII control characters")
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return errors.New("branch name component cannot start with '.' or end with '.lock'")
		}
	}
	return nil
}
