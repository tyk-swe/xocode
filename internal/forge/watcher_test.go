package forge

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/testkit"
)

type fakePullRequests struct {
	Client
	read func(PullRequestBatch) []PullRequestReadResult
}

func (f fakePullRequests) ReadPRs(_ context.Context, _ string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return f.read(batch), nil
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func linkedPullRequest(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID, number int) domain.ThreadLinkedPullRequest {
	t.Helper()
	pr, found, err := h.Store.ThreadLinks().GetPullRequest(context.Background(), threadID, "github.com", "owner/repo", number)
	if err != nil || !found {
		t.Fatalf("pull request #%d linked=%v err=%v", number, found, err)
	}
	return pr
}

func projection(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID) domain.ThreadProjection {
	t.Helper()
	proj, found, err := h.Store.Projections().Get(context.Background(), threadID)
	if err != nil || !found {
		t.Fatalf("thread %s found=%v err=%v", threadID, found, err)
	}
	return proj
}

func pullRequest(number int, branch, head string, state domain.PullRequestState) PullRequestReadResult {
	return PullRequestReadResult{
		PullRequestIdentity: PullRequestIdentity{Host: "github.com", Repository: "owner/repo", Number: number, URL: fmt.Sprintf("https://github.com/owner/repo/pull/%d", number)},
		State:               state,
		HeadBranch:          branch,
		HeadSHA:             head,
		ChecksFailed:        []string{},
	}
}

func TestWatcherLinksTheBranchPullRequestOfAWorktreeThreadAndKeepsItCurrent(t *testing.T) {
	ctx := context.Background()
	h := testkit.NewScenarioHarness(t)
	thread := h.CreateThread("feature", func(in *orchestrator.CreateThreadInput) {
		in.CreateWorktree, in.Branch = true, "xocode-start"
	})
	gitIn(t, thread.Thread.WorktreePath, "checkout", "-q", "-b", "feature-x")
	hosted := []PullRequestReadResult{pullRequest(7, "feature-x", "abc", domain.PullRequestStateOpen)}
	watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(batch PullRequestBatch) []PullRequestReadResult {
		return slices.DeleteFunc(slices.Clone(hosted), func(pr PullRequestReadResult) bool {
			openOnBranch := pr.State == domain.PullRequestStateOpen && slices.Contains(batch.HeadBranches, pr.HeadBranch)
			return !openOnBranch && !slices.Contains(batch.Numbers, pr.Number)
		})
	}})

	before := projection(t, h, thread.Thread.ID)
	watcher.pollOnce(ctx)
	after := projection(t, h, thread.Thread.ID)
	if after.Thread.Branch != "feature-x" {
		t.Fatalf("thread branch = %q after its worktree switched to feature-x", after.Thread.Branch)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) || !after.Thread.UpdatedAt.Equal(before.Thread.UpdatedAt) {
		t.Fatalf("picking up the worktree branch counted as thread activity: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	if linked := linkedPullRequest(t, h, thread.Thread.ID, 7); linked.Source != branchLinkSource || linked.State == nil || *linked.State != domain.PullRequestStateOpen {
		t.Fatalf("branch pull request linked as %+v", linked)
	}

	mergedAt := time.Now().UTC()
	hosted[0].State, hosted[0].MergedAt = domain.PullRequestStateMerged, &mergedAt
	hosted = append(hosted, pullRequest(8, "feature-x", "def", domain.PullRequestStateOpen))
	watcher.pollOnce(ctx)
	if linked := linkedPullRequest(t, h, thread.Thread.ID, 7); linked.Watching || linked.State == nil || *linked.State != domain.PullRequestStateMerged || linked.MergedAt == nil {
		t.Fatalf("unwatched link did not pick up the merge: %+v", linked)
	}
	if linked := linkedPullRequest(t, h, thread.Thread.ID, 8); linked.State == nil || *linked.State != domain.PullRequestStateOpen {
		t.Fatalf("the branch's next open pull request was not linked when the first merged: %+v", linked)
	}
}

func TestAPushFromTheThreadWatchesTheNewChecksOfAnAnsweredWatch(t *testing.T) {
	ctx := context.Background()
	h := testkit.NewScenarioHarness(t)
	thread := h.CreateThread("pushes")
	stopped := h.CreateThread("stopped")
	gitIn(t, h.RepoDir, "checkout", "-q", "-b", "feature")
	gitIn(t, h.RepoDir, "-c", "user.name=xocode-test", "-c", "user.email=test@xocode.local", "commit", "-q", "--allow-empty", "-m", "pushed")
	head := gitIn(t, h.RepoDir, "rev-parse", "HEAD")
	gitIn(t, h.RepoDir, "checkout", "-q", "main")
	polled := time.Now().UTC()
	open, passed := domain.PullRequestStateOpen, domain.PullRequestChecksPassed
	answeredWatch := func(threadID domain.ThreadID, number int) {
		t.Helper()
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, threadID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: number, State: &open, HeadSHA: "before-push",
			LastChecks: passed, LastPolledAt: &polled, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
	}
	answeredWatch(thread.Thread.ID, 1)
	answeredWatch(thread.Thread.ID, 2)
	answeredWatch(stopped.Thread.ID, 3)
	if err := h.Store.ThreadLinks().ClearWatchesForThread(ctx, stopped.Thread.ID); err != nil {
		t.Fatal(err)
	}
	failed := []string{}
	watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
		ours := pullRequest(1, "feature", head, open)
		ours.ChecksPending, ours.ChecksFailed = 1, failed
		theirs := pullRequest(2, "other", "pushed-elsewhere", open)
		theirs.ChecksPending = 1
		cleared := pullRequest(3, "feature", head, open)
		cleared.ChecksPending = 1
		return []PullRequestReadResult{ours, theirs, cleared}
	}})

	watcher.pollOnce(ctx)
	if !linkedPullRequest(t, h, thread.Thread.ID, 1).Watching {
		t.Fatal("a push from the thread did not watch the new checks")
	}
	if linkedPullRequest(t, h, stopped.Thread.ID, 3).Watching {
		t.Fatal("a push watched a pull request whose watches were cleared")
	}
	if slices.ContainsFunc(projection(t, h, thread.Thread.ID).Messages, func(m domain.ConversationMessage) bool { return strings.Contains(m.Text, "Watched PR") }) {
		t.Fatal("the thread was woken before the new checks finished")
	}
	if linkedPullRequest(t, h, thread.Thread.ID, 2).Watching {
		t.Fatal("a push the thread does not have watched the pull request again")
	}

	failed = []string{"ci"}
	watcher.pollOnce(ctx)
	if linkedPullRequest(t, h, thread.Thread.ID, 1).Watching {
		t.Fatal("the watch stayed on after the new checks finished")
	}
	h.WaitFor(thread.Thread.ID, "a wake for the failed checks", func(p domain.ThreadProjection) bool {
		return slices.ContainsFunc(p.Messages, func(m domain.ConversationMessage) bool { return strings.Contains(m.Text, "failed=1") })
	})
}

func TestWatchReturnsTheResultIfChecksAlreadyFinished(t *testing.T) {
	t.Parallel()
	pr := PullRequestReadResult{PullRequestIdentity: PullRequestIdentity{Host: "example.test", Repository: "team/app", Number: 1}, State: domain.PullRequestStateOpen, HeadSHA: "current", ChecksPassed: 2}
	for _, state := range []domain.PullRequestChecksState{domain.PullRequestChecksPassed, domain.PullRequestChecksFailed} {
		if state == domain.PullRequestChecksFailed {
			pr.ChecksFailed = []string{"build"}
		}
		watch := pr.Watch(domain.ThreadLinkedPullRequest{}, "", time.Now())
		if watch.Watching || watch.LastChecks != state {
			t.Errorf("checks already %s but watch reported %+v", state, watch)
		}
		untilMerge := pr.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilMerged, time.Now())
		if !untilMerge.Watching {
			t.Error("a completed check cannot finish a watch for merge")
		}
	}
}
