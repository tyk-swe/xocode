package forge

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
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

	if _, err := LinkPR(ctx, h.Store, thread.Thread.ID, hosted[0].PullRequestIdentity, domain.PRLinkAgent); err != nil {
		t.Fatal(err)
	}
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

	watch, _, err := WatchPR(ctx, h.Store, thread.Thread.ID, hosted[0], domain.PullRequestWatchUntilMerged, nil)
	if err != nil || watch.Source != domain.PRLinkBranch {
		t.Fatalf("watch lost branch association: %v %v", watch, err)
	}
	if _, err := UnwatchPR(ctx, h.Store, thread.Thread.ID, hosted[0].PullRequestIdentity); err != nil {
		t.Fatal(err)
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
	pending, failed := 1, []string{}
	watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
		ours := pullRequest(1, "feature", head, open)
		ours.ChecksPending, ours.ChecksFailed = pending, failed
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

	pending, failed = 0, []string{"ci"}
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

type fakePullRequestsWithErr struct {
	Client
	read func(PullRequestBatch) ([]PullRequestReadResult, error)
}

func (f fakePullRequestsWithErr) ReadPRs(_ context.Context, _ string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	return f.read(batch)
}

func watchNotices(t *testing.T, h *testkit.ScenarioHarness, threadID domain.ThreadID) int {
	t.Helper()
	count := 0
	for _, m := range projection(t, h, threadID).Messages {
		if strings.Contains(m.Text, "Watched PR") {
			count++
		}
	}
	return count
}

func TestWatcherRetriesFailedDispatchAndTracksRemarksPendingChecksAndRateLimit(t *testing.T) {
	ctx := context.Background()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	thread := h.CreateThread("watched pr").Thread
	open := domain.PullRequestStateOpen
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("checks-only watch stays active until pending checks reach zero", func(t *testing.T) {
		th := h.CreateThread("checks watch").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: 10, State: &open, HeadSHA: "sha1",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 2, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(10, "feat", "sha1", open)
		cur.ChecksPending = 1
		cur.ChecksFailed = []string{"lint"}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		watcher.pollOnce(ctx)
		link1 := linkedPullRequest(t, h, th.ID, 10)
		if !link1.Watching {
			t.Fatal("checks-only watch stopped early while 1 check was still pending")
		}
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("expected 1 wake after first failure, got %d", got)
		}

		cur.ChecksPending = 0
		cur.ChecksFailed = []string{"lint", "test"}
		watcher.pollOnce(ctx)
		link2 := linkedPullRequest(t, h, th.ID, 10)
		if link2.Watching {
			t.Fatal("checks-only watch did not stop once all checks finished")
		}
		if got := watchNotices(t, h, th.ID); got != 2 {
			t.Fatalf("expected 2 wakes after second failure finished remaining checks, got %d", got)
		}
	})

	t.Run("remark digest detects edits and replacements while ignoring viewer self-comments and initial baseline", func(t *testing.T) {
		th := h.CreateThread("remarks watch").Thread
		seedPR := pullRequest(11, "feat", "sha1", open)
		seedPR.ChecksPassed = 1
		seedPR.CommentCount = 1
		initialLink := seedPR.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilMerged, now)
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, initialLink); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(11, "feat", "sha1", open)
		cur.ChecksPassed = 1
		cur.Viewer = "agent-bot"
		cur.CommentCount = 1
		cur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "c1", Author: "reviewer", UpdatedAt: "2026-05-01T10:00:00Z"},
		}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 0 {
			t.Fatalf("first remark-capable poll with existing unchanged comments woke thread (%d wakes)", got)
		}

		cur.CommentCount = 2
		cur.ReviewDecision = "APPROVED"
		cur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "c1", Author: "reviewer", UpdatedAt: "2026-05-01T10:00:00Z"},
			{ID: "c2", Author: "agent-bot", UpdatedAt: "2026-05-01T12:01:00Z"},
		}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 0 {
			t.Fatalf("viewer's own comment or review decision woke the watched thread (%d wakes)", got)
		}

		cur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "c1", Author: "reviewer", UpdatedAt: "2026-05-01T12:10:00Z"},
			{ID: "c2", Author: "agent-bot", UpdatedAt: "2026-05-01T12:01:00Z"},
		}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("in-place edited reviewer comment with unchanged ID and count failed to wake thread (%d wakes)", got)
		}

		cur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "c2", Author: "agent-bot", UpdatedAt: "2026-05-01T12:01:00Z"},
			{ID: "c2b", Author: "agent-bot", UpdatedAt: "2026-05-01T12:12:00Z"},
		}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("evicting an older external remark when viewer commented woke the watched thread (%d wakes)", got)
		}

		cur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "c3", Author: "reviewer", UpdatedAt: "2026-05-01T12:15:00Z"},
			{ID: "c2", Author: "agent-bot", UpdatedAt: "2026-05-01T12:01:00Z"},
		}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 2 {
			t.Fatalf("delete+add remark pair with unchanged count failed to wake thread (%d wakes)", got)
		}

		thFirstPoll := h.CreateThread("first poll edit and viewer approval").Thread
		firstSeed := pullRequest(15, "feat", "sha1", open)
		firstSeed.ChecksPassed = 1
		firstSeed.CommentCount = 1
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thFirstPoll.ID, firstSeed.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilMerged, now)); err != nil {
			t.Fatal(err)
		}
		firstCur := pullRequest(15, "feat", "sha1", open)
		firstCur.ChecksPassed = 1
		firstCur.Viewer = "agent-bot"
		firstCur.CommentCount = 1
		firstCur.ReviewCount = 1
		firstCur.ReviewDecision = "APPROVED"
		firstCur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "e1", Author: "reviewer", UpdatedAt: "2026-05-01T10:00:00Z"},
			{ID: "v1", Author: "agent-bot", UpdatedAt: "2026-05-01T12:01:00Z"},
		}
		firstWatcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{firstCur}
		}})
		firstWatcher.now = func() time.Time { return now.Add(2 * time.Minute) }
		firstWatcher.pollOnce(ctx)
		if got := watchNotices(t, h, thFirstPoll.ID); got != 0 {
			t.Fatalf("viewer approval before first batch poll woke thread (%d wakes)", got)
		}

		thFirstEdit := h.CreateThread("first poll external edit").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thFirstEdit.ID, firstSeed.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilMerged, now)); err != nil {
			t.Fatal(err)
		}
		editCur := pullRequest(15, "feat", "sha1", open)
		editCur.ChecksPassed = 1
		editCur.Viewer = "agent-bot"
		editCur.CommentCount = 1
		editCur.Remarks = []domain.PullRequestRemarkDigest{
			{ID: "e1", Author: "reviewer", UpdatedAt: "2026-05-01T12:01:00Z"},
		}
		editWatcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{editCur}
		}})
		editWatcher.now = func() time.Time { return now.Add(2 * time.Minute) }
		editWatcher.pollOnce(ctx)
		if got := watchNotices(t, h, thFirstEdit.ID); got != 1 {
			t.Fatalf("external edit before first batch poll failed to wake thread (%d wakes)", got)
		}
	})

	t.Run("repeated CI transitions, restarted watches, and failed-to-passed reruns on same SHA each notify", func(t *testing.T) {
		th := h.CreateThread("repeated ci").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: 14, State: &open, HeadSHA: "sha1",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 1, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilMerged,
		}); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(14, "feat", "sha1", open)
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		cur.ChecksPending, cur.ChecksPassed, cur.ChecksFailed = 0, 0, []string{"ci"}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("first failure expected 1 wake, got %d", got)
		}

		cur.ChecksPending, cur.ChecksPassed, cur.ChecksFailed = 1, 0, nil
		watcher.pollOnce(ctx)

		cur.ChecksPending, cur.ChecksPassed, cur.ChecksFailed = 0, 0, []string{"ci"}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 2 {
			t.Fatalf("second failure after pending on same SHA was suppressed: got %d wakes", got)
		}

		cur.ChecksPending, cur.ChecksPassed, cur.ChecksFailed = 0, 1, nil
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 3 {
			t.Fatalf("failed-to-passed rerun between polls on same SHA did not wake: got %d wakes", got)
		}

		thRestart := h.CreateThread("restarted watch").Thread
		pendingPR := pullRequest(16, "feat", "sha1", open)
		pendingPR.ChecksPending = 1
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thRestart.ID, pendingPR.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilChecks, now)); err != nil {
			t.Fatal(err)
		}
		failedPR := pullRequest(16, "feat", "sha1", open)
		failedPR.ChecksFailed = []string{"ci"}
		restartWatcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{failedPR}
		}})
		restartWatcher.now = func() time.Time { return now.Add(time.Minute) }
		restartWatcher.pollOnce(ctx)
		stoppedLink := linkedPullRequest(t, h, thRestart.ID, 16)
		if stoppedLink.Watching || watchNotices(t, h, thRestart.ID) != 1 {
			t.Fatalf("first checks-only watch should finish with 1 wake, got watching=%v wakes=%d", stoppedLink.Watching, watchNotices(t, h, thRestart.ID))
		}
		restartedLink := pendingPR.Watch(stoppedLink, domain.PullRequestWatchUntilChecks, now.Add(2*time.Minute))
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thRestart.ID, restartedLink); err != nil {
			t.Fatal(err)
		}
		restartWatcher.pollOnce(ctx)
		if got := watchNotices(t, h, thRestart.ID); got != 2 {
			t.Fatalf("restarted checks-only watch on same SHA suppressed second failure: got %d wakes", got)
		}

		if _, err := h.Store.ThreadLinks().DeletePullRequest(ctx, thRestart.ID, "github.com", "owner/repo", 16); err != nil {
			t.Fatal(err)
		}
		rewatchedAfterDelete := pendingPR.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilChecks, now.Add(3*time.Minute))
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thRestart.ID, rewatchedAfterDelete); err != nil {
			t.Fatal(err)
		}
		restartWatcher.pollOnce(ctx)
		if got := watchNotices(t, h, thRestart.ID); got != 3 {
			t.Fatalf("rewatch after unlink on same SHA suppressed notification via stale receipt: got %d wakes", got)
		}

		thStale := h.CreateThread("stale in-flight poll").Thread
		oldLink := pendingPR.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilChecks, now)
		oldLink.Number = 17
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thStale.ID, oldLink); err != nil {
			t.Fatal(err)
		}
		staleFailed := pullRequest(17, "feat", "sha1", open)
		staleFailed.ChecksFailed = []string{"ci"}
		staleWatcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(batch PullRequestBatch) []PullRequestReadResult {
			if !slices.Contains(batch.Numbers, 17) {
				return nil
			}
			restarted := pendingPR
			restarted.Number = 17
			fresh := restarted.Watch(oldLink, domain.PullRequestWatchUntilChecks, now.Add(time.Minute))
			if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thStale.ID, fresh); err != nil {
				t.Errorf("restart watch during poll: %v", err)
			}
			return []PullRequestReadResult{staleFailed}
		}})
		staleWatcher.now = func() time.Time { return now.Add(time.Minute) }
		staleWatcher.pollOnce(ctx)
		afterStale := linkedPullRequest(t, h, thStale.ID, 17)
		if !afterStale.Watching || watchNotices(t, h, thStale.ID) != 0 {
			t.Fatalf("stale in-flight poll stopped or woke restarted watch: watching=%v wakes=%d", afterStale.Watching, watchNotices(t, h, thStale.ID))
		}
	})

	t.Run("failed SendMessage leaves snapshot intact for retry on next poll", func(t *testing.T) {
		th := h.CreateThread("retry watch").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: 12, State: &open, HeadSHA: "sha1",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 1, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Engine.Dispatch(ctx, domain.ThreadArchiveCommand{
			BaseCommand: domain.NewBaseCommand(th.ID, domain.CmdThreadArchive),
		}); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(12, "feat", "sha1", open)
		cur.ChecksFailed = []string{"ci"}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		watcher.pollOnce(ctx)
		afterFail := linkedPullRequest(t, h, th.ID, 12)
		if !afterFail.Watching || afterFail.LastChecks != domain.PullRequestChecksPending {
			t.Fatalf("failed SendMessage must not advance snapshot or stop watch: %+v", afterFail)
		}

		if _, err := h.Engine.Dispatch(ctx, domain.ThreadUnarchiveCommand{
			BaseCommand: domain.NewBaseCommand(th.ID, domain.CmdThreadUnarchive),
		}); err != nil {
			t.Fatal(err)
		}
		watcher.pollOnce(ctx)
		afterRetry := linkedPullRequest(t, h, th.ID, 12)
		if afterRetry.Watching || afterRetry.LastChecks != domain.PullRequestChecksFailed {
			t.Fatalf("retry after restoring provider did not settle snapshot: %+v", afterRetry)
		}
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("expected exactly 1 delivered notification on retry, got %d", got)
		}
	})

	t.Run("rate-limited host respects cooldown and records LastRateLimitedAt", func(t *testing.T) {
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, thread.ID, domain.ThreadLinkedPullRequest{
			Host: "bitbucket.org", Repository: "team/web", Number: 13, State: &open, HeadSHA: "sha1",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 1, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
		polls := 0
		clockNow := now
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequestsWithErr{read: func(batch PullRequestBatch) ([]PullRequestReadResult, error) {
			if batch.Host != "bitbucket.org" {
				return nil, nil
			}
			polls++
			return nil, &RateLimitError{Kind: KindBitbucket, Host: "bitbucket.org", RetryAfter: 10 * time.Minute, ResetAt: clockNow.Add(10 * time.Minute), Message: "429"}
		}})
		watcher.now = func() time.Time { return clockNow }

		watcher.pollOnce(ctx)
		watcher.pollOnce(ctx)
		if polls != 1 {
			t.Fatalf("expected 1 poll before cooldown paused polling, got %d", polls)
		}
		pr, found, err := h.Store.ThreadLinks().GetPullRequest(ctx, thread.ID, "bitbucket.org", "team/web", 13)
		if err != nil || !found || pr.LastRateLimitedAt == nil {
			t.Fatalf("expected LastRateLimitedAt recorded on rate-limited link, got %+v found=%v err=%v", pr, found, err)
		}
		clockNow = clockNow.Add(11 * time.Minute)
		watcher.pollOnce(ctx)
		if polls != 2 {
			t.Fatalf("expected polling to resume after cooldown expired, got %d polls", polls)
		}

		branchThread := h.CreateThread("partial branch link", func(in *orchestrator.CreateThreadInput) {
			in.CreateWorktree, in.Branch = true, "partial-branch"
		}).Thread
		partialPR := pullRequest(18, "partial-branch", "sha18", open)
		partialPR.Host = "gitlab.example"
		partialWatcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequestsWithErr{read: func(batch PullRequestBatch) ([]PullRequestReadResult, error) {
			if slices.Contains(batch.HeadBranches, "partial-branch") {
				return []PullRequestReadResult{partialPR}, &RateLimitError{
					Kind: KindGitLab, Host: "gitlab.example", RetryAfter: 5 * time.Minute, ResetAt: clockNow.Add(5 * time.Minute), Message: "429",
				}
			}
			return nil, nil
		}})
		partialWatcher.now = func() time.Time { return clockNow }
		partialWatcher.pollOnce(ctx)
		linkedPartial, foundPartial, err := h.Store.ThreadLinks().GetPullRequest(ctx, branchThread.ID, "gitlab.example", "owner/repo", 18)
		if err != nil || !foundPartial || linkedPartial.Number != 18 {
			t.Fatalf("branch discovery discarded partial PR returned alongside rate-limit error: found=%v err=%v", foundPartial, err)
		}
	})

	t.Run("cross-thread watch enforces stored permission ceiling when target thread is elevated", func(t *testing.T) {
		th := h.CreateThread("elevated target", func(in *orchestrator.CreateThreadInput) {
			in.RuntimeMode = domain.RuntimeModeApprovalRequired
			in.InteractionMode = domain.InteractionModeDefault
		}).Thread
		seed := pullRequest(21, "feat-ceiling", "sha21", open)
		seed.ChecksPending = 1
		ceiling := &domain.PermissionCeiling{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
		}
		watch, _, err := WatchPR(ctx, h.Store, th.ID, seed, domain.PullRequestWatchUntilChecks, ceiling)
		if err != nil {
			t.Fatal(err)
		}
		if watch.WatchPermissionCeiling == nil || *watch.WatchPermissionCeiling != *ceiling {
			t.Fatalf("stored watch ceiling = %+v, want %+v", watch.WatchPermissionCeiling, ceiling)
		}

		if _, err := h.Engine.Dispatch(ctx, domain.ThreadRuntimeModeSetCommand{
			BaseCommand: domain.NewBaseCommand(th.ID, domain.CmdThreadRuntimeModeSet),
			RuntimeMode: domain.RuntimeModeFullAccess,
		}); err != nil {
			t.Fatal(err)
		}

		cur := seed
		cur.ChecksPending = 0
		cur.ChecksFailed = []string{"ci"}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(batch PullRequestBatch) []PullRequestReadResult {
			if slices.Contains(batch.Numbers, 21) {
				return []PullRequestReadResult{cur}
			}
			return nil
		}})
		watcher.now = func() time.Time { return now.Add(time.Minute) }

		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 0 {
			t.Fatalf("elevated thread received %d watch notifications above stored ceiling, want 0", got)
		}
		afterBlocked := linkedPullRequest(t, h, th.ID, 21)
		if !afterBlocked.Watching || afterBlocked.WatchPermissionCeiling == nil || *afterBlocked.WatchPermissionCeiling != *ceiling {
			t.Fatalf("blocked watch lost state or ceiling: %+v", afterBlocked)
		}

		rewatched, wasWatching, err := WatchPR(ctx, h.Store, th.ID, seed, domain.PullRequestWatchUntilChecks, nil)
		if err != nil || !wasWatching || rewatched.WatchPermissionCeiling != nil {
			t.Fatalf("same-thread rewatch should clear stored ceiling: watch=%+v wasWatching=%v err=%v", rewatched, wasWatching, err)
		}

		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("expected 1 watch notification after same-thread rewatch cleared ceiling, got %d", got)
		}
	})
}

func TestWatcherPollsRepositoriesConcurrently(t *testing.T) {
	ctx := context.Background()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	open := domain.PullRequestStateOpen
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	refreshRepos := []string{"team/repo-a", "team/repo-b", "team/repo-c"}
	refreshThreads := make([]domain.ThreadID, 0, len(refreshRepos))
	for i, repo := range refreshRepos {
		th := h.CreateThread("refresh-" + repo).Thread
		refreshThreads = append(refreshThreads, th.ID)
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "gitlab.example", Repository: repo, Number: i + 1, State: &open, HeadSHA: "sha1",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 1, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilMerged,
		}); err != nil {
			t.Fatal(err)
		}
	}

	linkBranches := []string{"branch-a", "branch-b", "branch-c"}
	linkThreads := make([]domain.ThreadID, 0, len(linkBranches))
	for i, branch := range linkBranches {
		proj, err := h.Engine.Projects.AddProject(ctx, orchestrator.AddProjectInput{
			WorkspaceRoot: repoWithOrigin(t, fmt.Sprintf("https://gitlab.example/team/link-%d.git", i+1)),
		})
		if err != nil {
			t.Fatal(err)
		}
		th := h.CreateThread("link-"+branch, func(in *orchestrator.CreateThreadInput) {
			in.ProjectID = proj.ID
			in.Branch = branch
		})
		linkThreads = append(linkThreads, th.Thread.ID)
	}

	var (
		refreshInFlight, refreshMax atomic.Int32
		linkInFlight, linkMax       atomic.Int32
		refreshArrived, linkArrived atomic.Int32
		refreshReady                = make(chan struct{})
		linkReady                   = make(chan struct{})
	)
	waitForPeers := func(arrived *atomic.Int32, target int32, ready chan struct{}) {
		if arrived.Add(1) == target {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Errorf("timed out waiting for %d concurrent repository polls", target)
		}
	}
	watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(batch PullRequestBatch) []PullRequestReadResult {
		if len(batch.Numbers) > 0 {
			defer trackMaxInFlight(&refreshInFlight, &refreshMax)()
			waitForPeers(&refreshArrived, int32(len(refreshRepos)), refreshReady)
			n := batch.Numbers[0]
			return []PullRequestReadResult{{
				PullRequestIdentity: PullRequestIdentity{
					Host:       batch.Host,
					Repository: batch.Repository,
					Number:     n,
					URL:        fmt.Sprintf("https://%s/%s/-/merge_requests/%d", batch.Host, batch.Repository, n),
				},
				State:        open,
				HeadBranch:   "feat",
				HeadSHA:      "sha1",
				ChecksPassed: 1,
				ChecksFailed: []string{},
			}}
		}
		defer trackMaxInFlight(&linkInFlight, &linkMax)()
		waitForPeers(&linkArrived, int32(len(linkBranches)), linkReady)
		b := batch.HeadBranches[0]
		idx := slices.Index(linkBranches, b) + 1
		return []PullRequestReadResult{{
			PullRequestIdentity: PullRequestIdentity{
				Host:       "gitlab.example",
				Repository: fmt.Sprintf("team/link-%d", idx),
				Number:     100 + idx,
				URL:        fmt.Sprintf("https://gitlab.example/team/link-%d/-/merge_requests/%d", idx, 100+idx),
			},
			State:        open,
			HeadBranch:   b,
			HeadSHA:      "sha-link",
			ChecksFailed: []string{},
		}}
	}})
	watcher.now = func() time.Time { return now.Add(time.Minute) }

	watcher.pollOnce(ctx)

	if refreshMax.Load() < 3 || linkMax.Load() < 3 {
		t.Fatalf("expected 3 concurrent repo polls per phase, got max in-flight refresh=%d link=%d", refreshMax.Load(), linkMax.Load())
	}
	for i, repo := range refreshRepos {
		got, found, err := h.Store.ThreadLinks().GetPullRequest(ctx, refreshThreads[i], "gitlab.example", repo, i+1)
		if err != nil || !found || got.LastChecks != domain.PullRequestChecksPassed {
			t.Fatalf("refreshed PR %s#%d = %+v found=%v err=%v", repo, i+1, got, found, err)
		}
	}
	for i := range linkBranches {
		repo := fmt.Sprintf("team/link-%d", i+1)
		got, found, err := h.Store.ThreadLinks().GetPullRequest(ctx, linkThreads[i], "gitlab.example", repo, 101+i)
		if err != nil || !found || got.Source != branchLinkSource {
			t.Fatalf("linked branch PR %s#%d = %+v found=%v err=%v", repo, 101+i, got, found, err)
		}
	}
}

func TestWatcherTracksAwaitingApprovalSeparatelyFromFailuresAndKeepsChecksWatchActive(t *testing.T) {
	ctx := context.Background()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	open := domain.PullRequestStateOpen
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	t.Run("deduplicates awaiting-approval notices and finishes checks watch only after approval completes", func(t *testing.T) {
		th := h.CreateThread("approval gate watch").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: 30, State: &open, HeadSHA: "sha30",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 1, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(30, "feat-gate", "sha30", open)
		cur.ChecksAwaitingApproval = []string{"deploy-staging"}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		watcher.pollOnce(ctx)
		link1 := linkedPullRequest(t, h, th.ID, 30)
		if !link1.Watching || link1.LastChecks != domain.PullRequestChecksAwaitingApproval || !slices.Equal(link1.LastAwaitingApprovalChecks, []string{"deploy-staging"}) {
			t.Fatalf("after first approval gate: %+v", link1)
		}
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("expected 1 notice for awaiting approval, got %d", got)
		}
		msgs := projection(t, h, th.ID).Messages
		lastNotice := msgs[len(msgs)-1].Text
		if !strings.Contains(lastNotice, "failed=0 awaitingApproval=1") {
			t.Fatalf("awaiting-approval notice = %q, want failed=0 awaitingApproval=1", lastNotice)
		}

		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 1 {
			t.Fatalf("repeated poll with same awaiting-approval check emitted duplicate notice (%d total)", got)
		}

		cur.ChecksAwaitingApproval = []string{"deploy-staging", "deploy-prod"}
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 2 {
			t.Fatalf("second newly gated check should emit a new notice, got %d", got)
		}
		link2 := linkedPullRequest(t, h, th.ID, 30)
		if !link2.Watching || link2.LastChecks != domain.PullRequestChecksAwaitingApproval {
			t.Fatalf("watch should remain active while multiple approval gates are pending: %+v", link2)
		}

		cur.ChecksAwaitingApproval = nil
		cur.ChecksPending = 1
		watcher.pollOnce(ctx)
		if got := watchNotices(t, h, th.ID); got != 2 {
			t.Fatalf("moving from awaiting approval to pending should not wake, got %d", got)
		}
		if !linkedPullRequest(t, h, th.ID, 30).Watching {
			t.Fatal("watch stopped while approved job was still running")
		}

		cur.ChecksPending = 0
		cur.ChecksPassed = 2
		watcher.pollOnce(ctx)
		link3 := linkedPullRequest(t, h, th.ID, 30)
		if link3.Watching || link3.LastChecks != domain.PullRequestChecksPassed {
			t.Fatalf("watch should stop once approved checks pass: %+v", link3)
		}
		if got := watchNotices(t, h, th.ID); got != 3 {
			t.Fatalf("expected final pass notice, got %d", got)
		}
	})

	t.Run("mixed failure and awaiting approval prioritizes failed state while keeping checks watch active", func(t *testing.T) {
		th := h.CreateThread("mixed failure and approval").Thread
		if err := h.Store.ThreadLinks().UpsertPullRequest(ctx, th.ID, domain.ThreadLinkedPullRequest{
			Host: "github.com", Repository: "owner/repo", Number: 31, State: &open, HeadSHA: "sha31",
			LastChecks: domain.PullRequestChecksPending, LastChecksPending: 2, LastPolledAt: &now,
			Watching: true, WatchUntil: domain.PullRequestWatchUntilChecks,
		}); err != nil {
			t.Fatal(err)
		}
		cur := pullRequest(31, "feat-mixed", "sha31", open)
		cur.ChecksFailed = []string{"unit"}
		cur.ChecksAwaitingApproval = []string{"deploy-prod"}
		watcher := NewWatcher(h.Store, &h.Engine.Threads, &h.Engine.Runs, fakePullRequests{read: func(PullRequestBatch) []PullRequestReadResult {
			return []PullRequestReadResult{cur}
		}})
		watcher.now = func() time.Time { return now }

		watcher.pollOnce(ctx)
		link1 := linkedPullRequest(t, h, th.ID, 31)
		if !link1.Watching || link1.LastChecks != domain.PullRequestChecksFailed {
			t.Fatalf("mixed failure+approval should prioritize failed state and stay watching: %+v", link1)
		}
		msgs := projection(t, h, th.ID).Messages
		if !strings.Contains(msgs[len(msgs)-1].Text, "failed=1 awaitingApproval=1") {
			t.Fatalf("mixed notice = %q, want failed=1 awaitingApproval=1", msgs[len(msgs)-1].Text)
		}

		cur.ChecksAwaitingApproval = nil
		cur.ChecksPassed = 1
		watcher.pollOnce(ctx)
		link2 := linkedPullRequest(t, h, th.ID, 31)
		if link2.Watching || link2.LastChecks != domain.PullRequestChecksFailed {
			t.Fatalf("watch should stop once remaining gated check finishes: %+v", link2)
		}
	})

	t.Run("Watch keeps checks-only watch active when PR is already awaiting approval", func(t *testing.T) {
		pr := pullRequest(32, "feat-initial-gate", "sha32", open)
		pr.ChecksAwaitingApproval = []string{"deploy-prod"}
		watch := pr.Watch(domain.ThreadLinkedPullRequest{}, domain.PullRequestWatchUntilChecks, now)
		if !watch.Watching || watch.LastChecks != domain.PullRequestChecksAwaitingApproval {
			t.Fatalf("initial watch on awaiting-approval PR = %+v, want watching=true lastChecks=awaiting_approval", watch)
		}
	})
}
