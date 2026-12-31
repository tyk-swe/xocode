package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

type fakeStackClient struct {
	mu             sync.Mutex
	prs            map[int]PullRequestReadResult
	mergeOrder     []int
	mergeInputs    []MergePRInput
	updateInputs   []UpdatePRInput
	failMerge      map[int]error
	onRead         func(number int, count int, pr *PullRequestReadResult)
	onUpdate       func(UpdatePRInput)
	onMerge        func(MergePRInput, map[int]PullRequestReadResult)
	readCounts     map[int]int
	readPRsCalls   int
	readPRsBatches []PullRequestBatch
	omitFromBatch  map[int]bool
	autoRetarget   bool
}

func newFakeStackClient(prs ...PullRequestReadResult) *fakeStackClient {
	m := make(map[int]PullRequestReadResult, len(prs))
	for _, pr := range prs {
		m[pr.Number] = pr
	}
	return &fakeStackClient{
		prs:           m,
		failMerge:     map[int]error{},
		readCounts:    map[int]int{},
		omitFromBatch: map[int]bool{},
	}
}

func (f *fakeStackClient) totalReadPRCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, c := range f.readCounts {
		total += c
	}
	return total
}

func (f *fakeStackClient) Available(context.Context, string) bool { return true }

func (f *fakeStackClient) ReadPR(_ context.Context, _ string, target PullRequestIdentity, _ []string) (PullRequestReadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[target.Number]
	if !ok {
		return PullRequestReadResult{}, fmt.Errorf("PR #%d not found", target.Number)
	}
	f.readCounts[target.Number]++
	if f.onRead != nil {
		f.onRead(target.Number, f.readCounts[target.Number], &pr)
		f.prs[target.Number] = pr
	}
	return pr, nil
}

func (f *fakeStackClient) ReadPRs(_ context.Context, _ string, batch PullRequestBatch) ([]PullRequestReadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readPRsCalls++
	f.readPRsBatches = append(f.readPRsBatches, batch)
	out := make([]PullRequestReadResult, 0, len(batch.Numbers))
	for _, num := range batch.Numbers {
		if f.omitFromBatch[num] {
			continue
		}
		if pr, ok := f.prs[num]; ok {
			out = append(out, pr)
		}
	}
	return out, nil
}

func (f *fakeStackClient) ListPRs(_ context.Context, _, state, _ string, _ int) ([]PullRequestSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []PullRequestSummary
	for _, pr := range f.prs {
		if state != "" && state != "all" && string(pr.State) != state {
			continue
		}
		out = append(out, PullRequestSummary{
			Number:            pr.Number,
			Title:             pr.Title,
			URL:               pr.URL,
			HeadBranch:        pr.HeadBranch,
			BaseBranch:        pr.BaseBranch,
			State:             pr.State,
			IsCrossRepository: pr.IsCrossRepository,
		})
	}
	return out, nil
}

func (f *fakeStackClient) CreatePR(context.Context, CreatePRInput) (CreatePRResult, bool, error) {
	return CreatePRResult{}, false, nil
}

func (f *fakeStackClient) UpdatePR(_ context.Context, in UpdatePRInput) (PullRequestIdentity, error) {
	f.mu.Lock()
	f.updateInputs = append(f.updateInputs, in)
	pr, ok := f.prs[in.Target.Number]
	if !ok {
		f.mu.Unlock()
		return PullRequestIdentity{}, fmt.Errorf("PR #%d not found", in.Target.Number)
	}
	if in.Base != nil {
		pr.BaseBranch = *in.Base
		f.prs[in.Target.Number] = pr
	}
	hook := f.onUpdate
	id := pr.PullRequestIdentity
	f.mu.Unlock()
	if hook != nil {
		hook(in)
	}
	return id, nil
}

func (f *fakeStackClient) RespondPR(context.Context, string, PullRequestIdentity, string, string, *bool) (bool, *bool, error) {
	return false, nil, nil
}

func (f *fakeStackClient) ReviewPR(context.Context, ReviewPRInput) (PullRequestIdentity, error) {
	return PullRequestIdentity{}, nil
}

func (f *fakeStackClient) MergePR(_ context.Context, in MergePRInput) (PullRequestIdentity, *domain.PullRequestState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeInputs = append(f.mergeInputs, in)
	pr, ok := f.prs[in.Target.Number]
	if !ok {
		return PullRequestIdentity{}, nil, fmt.Errorf("PR #%d not found", in.Target.Number)
	}
	if in.ExpectedHeadSHA != "" && pr.HeadSHA != in.ExpectedHeadSHA {
		return PullRequestIdentity{}, nil, fmt.Errorf("PR head moved from %s to %s", in.ExpectedHeadSHA, pr.HeadSHA)
	}
	if err := f.failMerge[in.Target.Number]; err != nil {
		return PullRequestIdentity{}, nil, err
	}
	f.mergeOrder = append(f.mergeOrder, in.Target.Number)
	if in.Auto {
		state := domain.PullRequestStateOpen
		return pr.PullRequestIdentity, &state, nil
	}
	pr.State = domain.PullRequestStateMerged
	f.prs[in.Target.Number] = pr
	if f.autoRetarget {
		for n, child := range f.prs {
			if child.State == domain.PullRequestStateOpen && child.BaseBranch == pr.HeadBranch {
				child.BaseBranch = pr.BaseBranch
				f.prs[n] = child
			}
		}
	}
	if f.onMerge != nil {
		f.onMerge(in, f.prs)
	}
	state := domain.PullRequestStateMerged
	return pr.PullRequestIdentity, &state, nil
}

func (f *fakeStackClient) CILogs(context.Context, string, PullRequestIdentity, string, int) ([]CheckLogEntry, error) {
	return nil, nil
}

func (f *fakeStackClient) CIRerun(context.Context, string, PullRequestIdentity, string) ([]RerunCheckEntry, error) {
	return nil, nil
}

func (f *fakeStackClient) ListIssues(context.Context, string, string, string, int) ([]IssueItem, error) {
	return nil, nil
}

func (f *fakeStackClient) ReadIssue(context.Context, string, string) (IssueItem, error) {
	return IssueItem{}, nil
}

func (f *fakeStackClient) CreateIssue(context.Context, string, string, string, []string, []string) (IssueItem, error) {
	return IssueItem{}, nil
}

func (f *fakeStackClient) CommentIssue(context.Context, string, string, string, bool) (IssueItem, error) {
	return IssueItem{}, nil
}

func (f *fakeStackClient) UpdateIssue(context.Context, string, string, UpdateIssueInput) (IssueItem, error) {
	return IssueItem{}, nil
}

func (f *fakeStackClient) SetIssueState(context.Context, string, string, string) (IssueItem, error) {
	return IssueItem{}, nil
}

func testPR(num int, head, base, sha string, state domain.PullRequestState) PullRequestReadResult {
	return PullRequestReadResult{
		PullRequestIdentity: PullRequestIdentity{
			Host:       "github.com",
			Repository: "acme/repo",
			Number:     num,
			URL:        fmt.Sprintf("https://github.com/acme/repo/pull/%d", num),
		},
		Title:      fmt.Sprintf("PR %d", num),
		State:      state,
		HeadBranch: head,
		BaseBranch: base,
		HeadSHA:    sha,
	}
}

func TestMergeStackLinearWithRetargeting(t *testing.T) {
	client := newFakeStackClient(
		testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
		testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
		testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
	)

	res, err := MergeStack(t.Context(), client, MergeStackInput{
		Cwd:             t.TempDir(),
		Target:          PullRequestIdentity{Number: 3},
		ExpectedHeadSHA: "sha3",
		Method:          "squash",
	})
	if err != nil {
		t.Fatalf("MergeStack failed: %v", err)
	}
	if res.Outcome != "merged" {
		t.Fatalf("outcome = %q, want merged", res.Outcome)
	}
	if !slices.Equal(client.mergeOrder, []int{1, 2, 3}) {
		t.Fatalf("mergeOrder = %v, want [1 2 3]", client.mergeOrder)
	}
	if len(client.updateInputs) != 2 {
		t.Fatalf("expected 2 retarget UpdatePR calls for #2 and #3, got %d", len(client.updateInputs))
	}
	if client.updateInputs[0].Target.Number != 2 || *client.updateInputs[0].Base != "main" {
		t.Fatalf("first retarget = %+v, want #2 -> main", client.updateInputs[0])
	}
	if client.updateInputs[1].Target.Number != 3 || *client.updateInputs[1].Base != "main" {
		t.Fatalf("second retarget = %+v, want #3 -> main", client.updateInputs[1])
	}
	if len(res.Steps) != 3 {
		t.Fatalf("len(steps) = %d, want 3", len(res.Steps))
	}
	for i, step := range res.Steps {
		if step.Status != StackStepCompleted {
			t.Fatalf("step %d status = %q, want completed", i, step.Status)
		}
	}
}

func TestMergeStackAlreadyMergedBaseLayer(t *testing.T) {
	mergedState := domain.PullRequestStateMerged
	for _, tc := range []struct {
		name   string
		linked []domain.ThreadLinkedPullRequest
	}{
		{
			name: "from thread links",
			linked: []domain.ThreadLinkedPullRequest{
				{Host: "github.com", Repository: "acme/repo", Number: 1, URL: "https://github.com/acme/repo/pull/1", HeadBranch: "feat-1", BaseBranch: "main", State: &mergedState},
			},
		},
		{
			name:   "discovered from forge without thread links",
			linked: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newFakeStackClient(
				testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateMerged),
				testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
				testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
			)

			res, err := MergeStack(t.Context(), client, MergeStackInput{
				Cwd:             t.TempDir(),
				Target:          PullRequestIdentity{Number: 3},
				Linked:          tc.linked,
				ExpectedHeadSHA: "sha3",
			})
			if err != nil {
				t.Fatalf("MergeStack failed: %v", err)
			}
			if !slices.Equal(client.mergeOrder, []int{2, 3}) {
				t.Fatalf("mergeOrder = %v, want [2 3]", client.mergeOrder)
			}
			if len(res.Steps) != 3 {
				t.Fatalf("len(steps) = %d, want 3", len(res.Steps))
			}
			if res.Steps[0].Number != 1 || res.Steps[0].Status != StackStepSkipped || res.Steps[0].Detail != "already merged" {
				t.Fatalf("step 0 = %+v, want #1 skipped already merged", res.Steps[0])
			}
			if res.Steps[1].Number != 2 || res.Steps[1].Retargeted != "main" {
				t.Fatalf("step 1 = %+v, want #2 retargeted to main", res.Steps[1])
			}
		})
	}
}

func TestMergeStackStaleHeadSHAAndMidStackFailure(t *testing.T) {
	t.Run("stale target head fails closed before mutating", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2-new", domain.PullRequestStateOpen),
		)
		_, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:             t.TempDir(),
			Target:          PullRequestIdentity{Number: 2},
			ExpectedHeadSHA: "sha2-old",
		})
		if err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("expected stale head error, got %v", err)
		}
		if len(client.mergeOrder) != 0 {
			t.Fatalf("expected no merges on stale head, got %v", client.mergeOrder)
		}
	})

	t.Run("mid-stack merge failure preserves earlier step and skips remaining", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
			testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
		)
		client.failMerge[2] = errors.New("required status check ci/test failed")

		res, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:    t.TempDir(),
			Target: PullRequestIdentity{Number: 3},
		})
		if err == nil || !strings.Contains(err.Error(), "ci/test") {
			t.Fatalf("expected ci/test failure, got %v", err)
		}
		if res.Outcome != "partial" {
			t.Fatalf("outcome = %q, want partial", res.Outcome)
		}
		if len(res.Steps) != 3 {
			t.Fatalf("len(steps) = %d, want 3", len(res.Steps))
		}
		if res.Steps[0].Status != StackStepCompleted || res.Steps[1].Status != StackStepFailed || res.Steps[2].Status != StackStepSkipped {
			t.Fatalf("unexpected step statuses: %+v", res.Steps)
		}
	})

	t.Run("mid-stack head movement fails closed", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
		)
		client.onMerge = func(in MergePRInput, prs map[int]PullRequestReadResult) {
			if in.Target.Number == 1 {
				pr2 := prs[2]
				pr2.HeadSHA = "sha2-moved"
				prs[2] = pr2
			}
		}

		res, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:    t.TempDir(),
			Target: PullRequestIdentity{Number: 2},
		})
		if err == nil || !strings.Contains(err.Error(), "head moved") {
			t.Fatalf("expected head moved error, got %v", err)
		}
		if res.Outcome != "partial" || len(res.Steps) != 2 || res.Steps[1].Status != StackStepFailed {
			t.Fatalf("unexpected partial result: %+v", res)
		}
		if got := client.totalReadPRCalls(); got != 1 {
			t.Fatalf("total ReadPR calls = %d, want 1", got)
		}
		if client.readPRsCalls != 1 {
			t.Fatalf("ReadPRs calls = %d, want 1", client.readPRsCalls)
		}
	})

	t.Run("auto-merge stops dependent layers when parent remains open", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
		)
		res, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:    t.TempDir(),
			Target: PullRequestIdentity{Number: 2},
			Auto:   true,
		})
		if err != nil {
			t.Fatalf("MergeStack --auto failed: %v", err)
		}
		if res.Outcome != "auto_merge_enabled" {
			t.Fatalf("outcome = %q, want auto_merge_enabled", res.Outcome)
		}
		if !slices.Equal(client.mergeOrder, []int{1}) {
			t.Fatalf("mergeOrder = %v, want [1] only while #1 awaits merge", client.mergeOrder)
		}
		if res.Steps[0].Status != StackStepCompleted || res.Steps[1].Status != StackStepSkipped {
			t.Fatalf("unexpected steps: %+v", res.Steps)
		}
		if got := client.totalReadPRCalls(); got != 1 {
			t.Fatalf("total ReadPR calls = %d, want 1", got)
		}
		if client.readPRsCalls != 1 {
			t.Fatalf("ReadPRs calls = %d, want 1", client.readPRsCalls)
		}
	})
}

func TestStackBatchReadsAndZeroRedundantReads(t *testing.T) {
	t.Run("5-layer open stack resolves with 1 ReadPR and 1 ReadPRs and merges with zero extra ReadPR calls", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
			testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
			testPR(4, "feat-4", "feat-3", "sha4", domain.PullRequestStateOpen),
			testPR(5, "feat-5", "feat-4", "sha5", domain.PullRequestStateOpen),
		)

		res, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:             t.TempDir(),
			Target:          PullRequestIdentity{Number: 5},
			ExpectedHeadSHA: "sha5",
			Method:          "squash",
		})
		if err != nil {
			t.Fatalf("MergeStack failed: %v", err)
		}
		if res.Outcome != "merged" {
			t.Fatalf("outcome = %q, want merged", res.Outcome)
		}
		if !slices.Equal(client.mergeOrder, []int{1, 2, 3, 4, 5}) {
			t.Fatalf("mergeOrder = %v, want [1 2 3 4 5]", client.mergeOrder)
		}
		if got := client.totalReadPRCalls(); got != 1 {
			t.Fatalf("total ReadPR calls = %d (by PR: %v), want 1 (target only)", got, client.readCounts)
		}
		if client.readCounts[5] != 1 {
			t.Fatalf("target PR #5 ReadPR count = %d, want 1", client.readCounts[5])
		}
		if client.readPRsCalls != 1 {
			t.Fatalf("ReadPRs calls = %d, want 1", client.readPRsCalls)
		}
		batch := client.readPRsBatches[0]
		if batch.Host != "github.com" || batch.Repository != "acme/repo" {
			t.Fatalf("ReadPRs batch identity = %+v, want github.com acme/repo", batch.PullRequestIdentity)
		}
		if !slices.Equal(batch.Numbers, []int{1, 2, 3, 4}) {
			t.Fatalf("ReadPRs batch numbers = %v, want [1 2 3 4]", batch.Numbers)
		}
		for i, mi := range client.mergeInputs {
			wantSHA := fmt.Sprintf("sha%d", i+1)
			if mi.ExpectedHeadSHA != wantSHA {
				t.Fatalf("merge input %d ExpectedHeadSHA = %q, want %q", i, mi.ExpectedHeadSHA, wantSHA)
			}
		}
	})

	t.Run("ResolveStack falls back to ReadPR only for PRs absent from ReadPRs response", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
			testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
			testPR(4, "feat-4", "feat-3", "sha4", domain.PullRequestStateOpen),
		)
		client.omitFromBatch[2] = true

		resolved, err := ResolveStack(t.Context(), client, t.TempDir(), PullRequestIdentity{Number: 4}, nil)
		if err != nil {
			t.Fatalf("ResolveStack failed: %v", err)
		}
		if len(resolved.OpenLayers) != 4 {
			t.Fatalf("len(OpenLayers) = %d, want 4", len(resolved.OpenLayers))
		}
		if client.readPRsCalls != 1 {
			t.Fatalf("ReadPRs calls = %d, want 1", client.readPRsCalls)
		}
		if got := client.totalReadPRCalls(); got != 2 {
			t.Fatalf("total ReadPR calls = %d (by PR: %v), want 2 (target #4 and omitted #2)", got, client.readCounts)
		}
		if client.readCounts[4] != 1 || client.readCounts[2] != 1 {
			t.Fatalf("unexpected ReadPR counts: %v", client.readCounts)
		}
	})

	t.Run("already-merged layer skips merge without extra ReadPR calls", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateMerged),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
			testPR(3, "feat-3", "feat-2", "sha3", domain.PullRequestStateOpen),
		)

		res, err := MergeStack(t.Context(), client, MergeStackInput{
			Cwd:             t.TempDir(),
			Target:          PullRequestIdentity{Number: 3},
			ExpectedHeadSHA: "sha3",
		})
		if err != nil {
			t.Fatalf("MergeStack failed: %v", err)
		}
		if res.Outcome != "merged" || !slices.Equal(client.mergeOrder, []int{2, 3}) {
			t.Fatalf("unexpected result: outcome=%q mergeOrder=%v", res.Outcome, client.mergeOrder)
		}
		if res.Steps[0].Number != 1 || res.Steps[0].Status != StackStepSkipped {
			t.Fatalf("step 0 = %+v, want #1 skipped", res.Steps[0])
		}
		if client.readPRsCalls != 1 {
			t.Fatalf("ReadPRs calls = %d, want 1", client.readPRsCalls)
		}
		if client.readCounts[2] != 0 || client.readCounts[3] != 1 {
			t.Fatalf("unexpected open-layer ReadPR counts: %v", client.readCounts)
		}
	})
}

func TestResolveStackRejectsCyclesAndAmbiguousBranches(t *testing.T) {
	t.Run("cyclic stack", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-a", "feat-b", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-b", "feat-a", "sha2", domain.PullRequestStateOpen),
		)
		_, err := ResolveStack(t.Context(), client, t.TempDir(), PullRequestIdentity{Number: 2}, nil)
		if err == nil || !strings.Contains(err.Error(), "cyclic") || !strings.Contains(err.Error(), "feat-a") || !strings.Contains(err.Error(), "feat-b") {
			t.Fatalf("expected cyclic error naming branches, got %v", err)
		}
	})

	t.Run("ambiguous branching stack", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2a", "feat-1", "sha2", domain.PullRequestStateOpen),
			testPR(3, "feat-2b", "feat-1", "sha3", domain.PullRequestStateOpen),
		)
		_, err := ResolveStack(t.Context(), client, t.TempDir(), PullRequestIdentity{Number: 2}, nil)
		if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "feat-1") || !strings.Contains(err.Error(), "feat-2a") || !strings.Contains(err.Error(), "feat-2b") {
			t.Fatalf("expected ambiguous branching error naming conflicting branches, got %v", err)
		}
	})

	t.Run("duplicate open head branch", func(t *testing.T) {
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-1", "main", "sha2", domain.PullRequestStateOpen),
		)
		_, err := ResolveStack(t.Context(), client, t.TempDir(), PullRequestIdentity{Number: 1}, nil)
		if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "feat-1") {
			t.Fatalf("expected duplicate head error, got %v", err)
		}
	})

	t.Run("external fork PR with same head branch does not cause ambiguity", func(t *testing.T) {
		forkPR := testPR(99, "feat-1", "main", "sha-fork", domain.PullRequestStateOpen)
		forkPR.IsCrossRepository = true
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "sha1", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", "sha2", domain.PullRequestStateOpen),
			forkPR,
		)
		resolved, err := ResolveStack(t.Context(), client, t.TempDir(), PullRequestIdentity{Number: 2}, nil)
		if err != nil {
			t.Fatalf("ResolveStack failed with external fork PR present: %v", err)
		}
		if len(resolved.OpenLayers) != 2 || resolved.OpenLayers[0].Number != 1 || resolved.OpenLayers[1].Number != 2 {
			t.Fatalf("unexpected open layers: %+v", resolved.OpenLayers)
		}
	})
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupStackedGitFixture(t *testing.T, conflictOnLayer2 bool) (localRepo, bareRemote string, shas map[string]string) {
	t.Helper()
	root := t.TempDir()
	bareRemote = filepath.Join(root, "origin.git")
	runTestGit(t, root, "init", "--bare", bareRemote)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", bareRemote, seed)
	runTestGit(t, seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "base.txt")
	runTestGit(t, seed, "commit", "-m", "initial")
	runTestGit(t, seed, "push", "-u", "origin", "main")

	shas = map[string]string{}

	runTestGit(t, seed, "checkout", "-b", "feat-1", "main")
	if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("layer1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f1.txt")
	runTestGit(t, seed, "commit", "-m", "feat-1")
	runTestGit(t, seed, "push", "-u", "origin", "feat-1")
	shas["feat-1"] = runTestGit(t, seed, "rev-parse", "HEAD")

	runTestGit(t, seed, "checkout", "-b", "feat-2", "feat-1")
	if conflictOnLayer2 {
		if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("feat-2-change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seed, "add", "base.txt")
	} else {
		if err := os.WriteFile(filepath.Join(seed, "f2.txt"), []byte("layer2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seed, "add", "f2.txt")
	}
	runTestGit(t, seed, "commit", "-m", "feat-2")
	runTestGit(t, seed, "push", "-u", "origin", "feat-2")
	shas["feat-2"] = runTestGit(t, seed, "rev-parse", "HEAD")

	runTestGit(t, seed, "checkout", "-b", "feat-3", "feat-2")
	if err := os.WriteFile(filepath.Join(seed, "f3.txt"), []byte("layer3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f3.txt")
	runTestGit(t, seed, "commit", "-m", "feat-3")
	runTestGit(t, seed, "push", "-u", "origin", "feat-3")
	shas["feat-3"] = runTestGit(t, seed, "rev-parse", "HEAD")

	// Advance main on origin so all stack branches need rebasing.
	runTestGit(t, seed, "checkout", "main")
	if conflictOnLayer2 {
		if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("main-v2-conflict\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seed, "add", "base.txt")
	} else {
		if err := os.WriteFile(filepath.Join(seed, "upstream.txt"), []byte("upstream\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seed, "add", "upstream.txt")
	}
	runTestGit(t, seed, "commit", "-m", "advance main")
	runTestGit(t, seed, "push", "origin", "main")
	shas["main"] = runTestGit(t, seed, "rev-parse", "HEAD")

	localRepo = filepath.Join(root, "local")
	runTestGit(t, root, "clone", bareRemote, localRepo)
	runTestGit(t, localRepo, "checkout", "-b", "wip-local", "origin/feat-1")
	if err := os.WriteFile(filepath.Join(localRepo, "base.txt"), []byte("dirty-unstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localRepo, "staged.txt"), []byte("dirty-staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, localRepo, "add", "staged.txt")
	if err := os.WriteFile(filepath.Join(localRepo, "untracked.txt"), []byte("dirty-untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return localRepo, bareRemote, shas
}

func TestRebaseStackDetachedWorktreeAndCleanup(t *testing.T) {
	localRepo, bareRemote, shas := setupStackedGitFixture(t, false)
	beforeBranch := runTestGit(t, localRepo, "symbolic-ref", "--short", "HEAD")
	beforeHead := runTestGit(t, localRepo, "rev-parse", "HEAD")
	beforeStatus := runTestGit(t, localRepo, "status", "--porcelain")

	seed := filepath.Join(filepath.Dir(localRepo), "seed")
	runTestGit(t, seed, "checkout", "main")
	if err := os.WriteFile(filepath.Join(seed, "upstream2.txt"), []byte("upstream2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "upstream2.txt")
	runTestGit(t, seed, "commit", "-m", "advance main after local clone")
	runTestGit(t, seed, "push", "origin", "main")
	beforeOriginMain := runTestGit(t, localRepo, "rev-parse", "refs/remotes/origin/main")

	client := newFakeStackClient(
		testPR(1, "feat-1", "main", shas["feat-1"], domain.PullRequestStateOpen),
		testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen),
		testPR(3, "feat-3", "feat-2", shas["feat-3"], domain.PullRequestStateOpen),
	)

	res, err := RebaseStack(t.Context(), client, RebaseStackInput{
		Cwd:             localRepo,
		Target:          PullRequestIdentity{Number: 3},
		ExpectedHeadSHA: shas["feat-3"],
	})
	if err != nil {
		t.Fatalf("RebaseStack failed: %v", err)
	}
	if res.Outcome != "rebased" {
		t.Fatalf("outcome = %q, want rebased", res.Outcome)
	}
	if len(res.Steps) != 3 {
		t.Fatalf("len(steps) = %d, want 3", len(res.Steps))
	}
	for i, step := range res.Steps {
		if step.Status != StackStepCompleted || step.NewHeadSHA == "" || step.NewHeadSHA == step.OldHeadSHA {
			t.Fatalf("step %d unexpected: %+v", i, step)
		}
	}

	if got := runTestGit(t, localRepo, "symbolic-ref", "--short", "HEAD"); got != beforeBranch {
		t.Fatalf("active branch changed from %q to %q", beforeBranch, got)
	}
	if got := runTestGit(t, localRepo, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("active HEAD changed from %q to %q", beforeHead, got)
	}
	if got := runTestGit(t, localRepo, "status", "--porcelain"); got != beforeStatus {
		t.Fatalf("active git status changed:\nbefore:\n%s\nafter:\n%s", beforeStatus, got)
	}
	if got := runTestGit(t, localRepo, "rev-parse", "refs/remotes/origin/main"); got != beforeOriginMain {
		t.Fatalf("origin/main tracking ref was overwritten: before=%s after=%s", beforeOriginMain, got)
	}
	if tmpRefs := runTestGit(t, localRepo, "for-each-ref", "refs/xocode/stack-tmp"); tmpRefs != "" {
		t.Fatalf("temporary stack refs leaked:\n%s", tmpRefs)
	}

	wtList := runTestGit(t, localRepo, "worktree", "list", "--porcelain")
	if strings.Count(wtList, "worktree ") != 1 {
		t.Fatalf("expected only primary worktree to remain, got:\n%s", wtList)
	}

	remoteMain := runTestGit(t, bareRemote, "rev-parse", "refs/heads/main")
	remoteF1 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-1")
	remoteF2 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-2")
	remoteF3 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-3")
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteMain, remoteF1)
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteF1, remoteF2)
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteF2, remoteF3)
}

func TestRebaseStackSquashMergedDeletedBaseBranch(t *testing.T) {
	root := t.TempDir()
	bareRemote := filepath.Join(root, "origin.git")
	runTestGit(t, root, "init", "--bare", bareRemote)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", bareRemote, seed)
	runTestGit(t, seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "base.txt")
	runTestGit(t, seed, "commit", "-m", "initial")
	runTestGit(t, seed, "push", "-u", "origin", "main")

	runTestGit(t, seed, "checkout", "-b", "feat-1", "main")
	if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("step-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f1.txt")
	runTestGit(t, seed, "commit", "-m", "feat-1 part 1")
	if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("step-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f1.txt")
	runTestGit(t, seed, "commit", "-m", "feat-1 part 2")
	runTestGit(t, seed, "push", "-u", "origin", "feat-1")
	feat1SHA := runTestGit(t, seed, "rev-parse", "HEAD")

	runTestGit(t, seed, "checkout", "-b", "feat-2", "feat-1")
	if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("step-3-on-feat-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "f2.txt"), []byte("layer2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f1.txt", "f2.txt")
	runTestGit(t, seed, "commit", "-m", "feat-2")
	runTestGit(t, seed, "push", "-u", "origin", "feat-2")
	feat2SHA := runTestGit(t, seed, "rev-parse", "HEAD")

	runTestGit(t, seed, "checkout", "-b", "feat-3", "feat-2")
	if err := os.WriteFile(filepath.Join(seed, "f3.txt"), []byte("layer3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f3.txt")
	runTestGit(t, seed, "commit", "-m", "feat-3")
	runTestGit(t, seed, "push", "-u", "origin", "feat-3")
	feat3SHA := runTestGit(t, seed, "rev-parse", "HEAD")

	runTestGit(t, seed, "checkout", "main")
	if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("step-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "f1.txt")
	runTestGit(t, seed, "commit", "-m", "feat-1 (#1) squash")
	if err := os.WriteFile(filepath.Join(seed, "upstream.txt"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "upstream.txt")
	runTestGit(t, seed, "commit", "-m", "later main commit")
	runTestGit(t, seed, "push", "origin", "main")
	runTestGit(t, seed, "push", "origin", ":feat-1")

	localRepo := filepath.Join(root, "local")
	runTestGit(t, root, "clone", bareRemote, localRepo)
	beforeOriginMain := runTestGit(t, localRepo, "rev-parse", "refs/remotes/origin/main")

	runTestGit(t, seed, "checkout", "main")
	if err := os.WriteFile(filepath.Join(seed, "upstream2.txt"), []byte("upstream2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", "upstream2.txt")
	runTestGit(t, seed, "commit", "-m", "main after local clone")
	runTestGit(t, seed, "push", "origin", "main")

	client := newFakeStackClient(
		testPR(1, "feat-1", "main", feat1SHA, domain.PullRequestStateMerged),
		testPR(2, "feat-2", "feat-1", feat2SHA, domain.PullRequestStateOpen),
		testPR(3, "feat-3", "feat-2", feat3SHA, domain.PullRequestStateOpen),
	)

	res, err := RebaseStack(t.Context(), client, RebaseStackInput{
		Cwd:             localRepo,
		Target:          PullRequestIdentity{Number: 3},
		ExpectedHeadSHA: feat3SHA,
	})
	if err != nil {
		t.Fatalf("RebaseStack failed on squash-merged deleted base branch: %v", err)
	}
	if res.Outcome != "rebased" {
		t.Fatalf("outcome = %q, want rebased", res.Outcome)
	}
	if len(res.Steps) != 3 {
		t.Fatalf("len(steps) = %d, want 3 (%+v)", len(res.Steps), res.Steps)
	}
	if res.Steps[0].Number != 1 || res.Steps[0].Status != StackStepSkipped {
		t.Fatalf("step 0 = %+v, want #1 skipped", res.Steps[0])
	}
	if res.Steps[1].Number != 2 || res.Steps[1].Status != StackStepCompleted || res.Steps[1].Retargeted != "main" {
		t.Fatalf("step 1 = %+v, want #2 completed and retargeted to main", res.Steps[1])
	}
	if res.Steps[2].Number != 3 || res.Steps[2].Status != StackStepCompleted {
		t.Fatalf("step 2 = %+v, want #3 completed", res.Steps[2])
	}

	remoteMain := runTestGit(t, bareRemote, "rev-parse", "refs/heads/main")
	remoteF2 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-2")
	remoteF3 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-3")
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteMain, remoteF2)
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteF2, remoteF3)
	if count := runTestGit(t, bareRemote, "rev-list", "--count", remoteMain+".."+remoteF2); count != "1" {
		t.Fatalf("expected only PR #2's single commit on top of main, got %s", count)
	}
	if got := runTestGit(t, bareRemote, "show", remoteF2+":f1.txt"); got != "step-3-on-feat-2" {
		t.Fatalf("rebased feat-2 f1.txt = %q, want step-3-on-feat-2", got)
	}
	if got := runTestGit(t, localRepo, "rev-parse", "refs/remotes/origin/main"); got != beforeOriginMain {
		t.Fatalf("origin/main tracking ref was overwritten: before=%s after=%s", beforeOriginMain, got)
	}
	if tmpRefs := runTestGit(t, localRepo, "for-each-ref", "refs/xocode/stack-tmp"); tmpRefs != "" {
		t.Fatalf("temporary stack refs leaked:\n%s", tmpRefs)
	}
}

func TestRebaseStackIgnoresGPGSignHooksAndMissingIdentity(t *testing.T) {
	localRepo, bareRemote, shas := setupStackedGitFixture(t, false)
	runTestGit(t, localRepo, "config", "commit.gpgsign", "true")
	runTestGit(t, localRepo, "config", "gpg.program", "/nonexistent/gpg")
	hooksDir := filepath.Join(localRepo, ".git", "hooks")
	for _, hook := range []string{"pre-rebase", "post-checkout", "pre-push"} {
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte("#!/bin/sh\necho blocked >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, key := range []string{"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	client := newFakeStackClient(
		testPR(1, "feat-1", "main", shas["feat-1"], domain.PullRequestStateOpen),
		testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen),
	)

	res, err := RebaseStack(t.Context(), client, RebaseStackInput{
		Cwd:             localRepo,
		Target:          PullRequestIdentity{Number: 2},
		ExpectedHeadSHA: shas["feat-2"],
	})
	if err != nil {
		t.Fatalf("RebaseStack failed with gpgsign/hooks/no-identity: %v", err)
	}
	if res.Outcome != "rebased" {
		t.Fatalf("outcome = %q, want rebased", res.Outcome)
	}
	remoteMain := runTestGit(t, bareRemote, "rev-parse", "refs/heads/main")
	remoteF2 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-2")
	runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteMain, remoteF2)
}

func TestRebaseStackRejectsCrossRepositoryPR(t *testing.T) {
	localRepo, _, shas := setupStackedGitFixture(t, false)
	forkPR := testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen)
	forkPR.IsCrossRepository = true
	client := newFakeStackClient(
		testPR(1, "feat-1", "main", shas["feat-1"], domain.PullRequestStateOpen),
		forkPR,
	)

	_, err := RebaseStack(t.Context(), client, RebaseStackInput{
		Cwd:             localRepo,
		Target:          PullRequestIdentity{Number: 2},
		ExpectedHeadSHA: shas["feat-2"],
	})
	if err == nil || !strings.Contains(err.Error(), "cross-repository") {
		t.Fatalf("expected cross-repository rejection, got %v", err)
	}
}

func TestValidateGitBranchName(t *testing.T) {
	valid := []string{"main", "feat-1", "user/feat_1.2", "release/v1.0.0", "foo@bar"}
	for _, name := range valid {
		if err := validateGitBranchName(name); err != nil {
			t.Fatalf("validateGitBranchName(%q) unexpected error: %v", name, err)
		}
	}
	invalid := []string{
		"", "   ", "-leading", "@", "/leading", "trailing/", "double//slash",
		"trailing.", ".dotstart", "a/.dotpart", "branch.lock", "dir.lock/branch",
		"two..dots", "ref@{0}", "with space", "with\tcontrol", "with\x00nul",
		"with\x1fctrl", "with\x7fdel", "tilde~1", "caret^1", "colon:1",
		"q?mark", "star*", "bracket[", `back\slash`,
	}
	for _, name := range invalid {
		if err := validateGitBranchName(name); err == nil {
			t.Fatalf("validateGitBranchName(%q) expected error, got nil", name)
		}
	}
}

func TestRebaseStackConflictPreservesEarlierAndCleansWorktree(t *testing.T) {
	localRepo, bareRemote, shas := setupStackedGitFixture(t, true)
	beforeStatus := runTestGit(t, localRepo, "status", "--porcelain")

	client := newFakeStackClient(
		testPR(1, "feat-1", "main", shas["feat-1"], domain.PullRequestStateOpen),
		testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen),
		testPR(3, "feat-3", "feat-2", shas["feat-3"], domain.PullRequestStateOpen),
	)

	res, err := RebaseStack(t.Context(), client, RebaseStackInput{
		Cwd:             localRepo,
		Target:          PullRequestIdentity{Number: 3},
		ExpectedHeadSHA: shas["feat-3"],
	})
	if err == nil {
		t.Fatalf("expected conflict error on PR #2")
	}
	if res.Outcome != "partial" {
		t.Fatalf("outcome = %q, want partial", res.Outcome)
	}
	if len(res.Steps) != 3 {
		t.Fatalf("len(steps) = %d, want 3", len(res.Steps))
	}
	if res.Steps[0].Status != StackStepCompleted || res.Steps[1].Status != StackStepFailed || res.Steps[2].Status != StackStepSkipped {
		t.Fatalf("unexpected step statuses: %+v", res.Steps)
	}
	if got := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-1"); got != res.Steps[0].NewHeadSHA {
		t.Fatalf("expected PR #1 rebased commit to remain pushed on remote")
	}
	if got := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-2"); got != shas["feat-2"] {
		t.Fatalf("expected PR #2 to remain untouched on remote after conflict")
	}
	if got := runTestGit(t, localRepo, "status", "--porcelain"); got != beforeStatus {
		t.Fatalf("active checkout status changed after conflict")
	}
	wtList := runTestGit(t, localRepo, "worktree", "list", "--porcelain")
	if strings.Count(wtList, "worktree ") != 1 {
		t.Fatalf("temporary worktree leaked after conflict:\n%s", wtList)
	}
}

func TestRebaseStackRejectsConcurrentRemotePushAndCleansOnCancel(t *testing.T) {
	t.Run("rejects stale remote SHA", func(t *testing.T) {
		localRepo, _, shas := setupStackedGitFixture(t, false)
		client := newFakeStackClient(
			testPR(1, "feat-1", "main", "0000000000000000000000000000000000000000", domain.PullRequestStateOpen),
			testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen),
		)
		_, err := RebaseStack(t.Context(), client, RebaseStackInput{
			Cwd:             localRepo,
			Target:          PullRequestIdentity{Number: 2},
			ExpectedHeadSHA: shas["feat-2"],
		})
		if err == nil || !strings.Contains(err.Error(), "remote branch is at") {
			t.Fatalf("expected remote SHA mismatch error, got %v", err)
		}
	})

	t.Run("mid-operation cancellation cleans up temporary worktree and refs", func(t *testing.T) {
		localRepo, _, shas := setupStackedGitFixture(t, false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		client := newFakeStackClient(
			testPR(1, "feat-1", "main", shas["feat-1"], domain.PullRequestStateMerged),
			testPR(2, "feat-2", "feat-1", shas["feat-2"], domain.PullRequestStateOpen),
			testPR(3, "feat-3", "feat-2", shas["feat-3"], domain.PullRequestStateOpen),
		)
		sawActiveWorktree := false
		sawTempRefs := false
		client.onUpdate = func(in UpdatePRInput) {
			if in.Target.Number == 2 {
				wtList := runTestGit(t, localRepo, "worktree", "list", "--porcelain")
				sawActiveWorktree = strings.Count(wtList, "worktree ") == 2
				sawTempRefs = runTestGit(t, localRepo, "for-each-ref", "refs/xocode/stack-tmp") != ""
				cancel()
			}
		}

		res, err := RebaseStack(ctx, client, RebaseStackInput{
			Cwd:             localRepo,
			Target:          PullRequestIdentity{Number: 3},
			ExpectedHeadSHA: shas["feat-3"],
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !sawActiveWorktree || !sawTempRefs {
			t.Fatalf("expected cancellation to happen mid-operation while worktree (%v) and temp refs (%v) were active", sawActiveWorktree, sawTempRefs)
		}
		if res.Outcome != "partial" || len(res.Steps) != 3 ||
			res.Steps[0].Status != StackStepSkipped ||
			res.Steps[1].Status != StackStepCompleted ||
			res.Steps[2].Status != StackStepSkipped || res.Steps[2].Detail != "cancelled" {
			t.Fatalf("unexpected mid-cancel result: %+v", res)
		}
		wtList := runTestGit(t, localRepo, "worktree", "list", "--porcelain")
		if strings.Count(wtList, "worktree ") != 1 {
			t.Fatalf("temporary worktree leaked after cancellation:\n%s", wtList)
		}
		if tmpRefs := runTestGit(t, localRepo, "for-each-ref", "refs/xocode/stack-tmp"); tmpRefs != "" {
			t.Fatalf("temporary stack refs leaked after cancellation:\n%s", tmpRefs)
		}
	})
}

func TestGitHubClientUpdatePRBaseRetarget(t *testing.T) {
	bin := t.TempDir()
	logFile := filepath.Join(bin, "gh.log")
	ghPath := filepath.Join(bin, "gh")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\n", logFile)
	if err := os.WriteFile(ghPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	client := &GitHubClient{}
	base := "main"
	target := PullRequestIdentity{Host: "github.com", Repository: "acme/repo", Number: 42, URL: "https://github.com/acme/repo/pull/42"}
	if _, err := client.UpdatePR(t.Context(), UpdatePRInput{Cwd: t.TempDir(), Target: target, Base: &base}); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(raw))
	if !strings.Contains(got, "pr edit https://github.com/acme/repo/pull/42 --base main") {
		t.Fatalf("gh invocation = %q, want --base main", got)
	}
}

func TestRebaseStackSquashMergedParentWithFollowupCommits(t *testing.T) {
	for _, deleteMergedBranch := range []bool{false, true} {
		name := "branch_present"
		if deleteMergedBranch {
			name = "branch_deleted_local_sha"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			bareRemote := filepath.Join(root, "origin.git")
			runTestGit(t, root, "init", "--bare", bareRemote)

			seed := filepath.Join(root, "seed")
			runTestGit(t, root, "clone", bareRemote, seed)
			runTestGit(t, seed, "checkout", "-b", "main")
			if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "add", "base.txt")
			runTestGit(t, seed, "commit", "-m", "initial")
			runTestGit(t, seed, "push", "-u", "origin", "main")

			runTestGit(t, seed, "checkout", "-b", "feat-1", "main")
			if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("a1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "add", "f1.txt")
			runTestGit(t, seed, "commit", "-m", "feat-1 A1")

			runTestGit(t, seed, "checkout", "-b", "feat-2", "feat-1")
			if err := os.WriteFile(filepath.Join(seed, "f2.txt"), []byte("b1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "add", "f2.txt")
			runTestGit(t, seed, "commit", "-m", "feat-2 B1")
			runTestGit(t, seed, "push", "-u", "origin", "feat-2")
			feat2SHA := runTestGit(t, seed, "rev-parse", "HEAD")

			runTestGit(t, seed, "checkout", "feat-1")
			if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("a2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "add", "f1.txt")
			runTestGit(t, seed, "commit", "-m", "feat-1 A2")
			runTestGit(t, seed, "push", "-u", "origin", "feat-1")
			feat1HeadSHA := runTestGit(t, seed, "rev-parse", "HEAD")

			localRepo := filepath.Join(root, "local")
			runTestGit(t, root, "clone", bareRemote, localRepo)
			runTestGit(t, localRepo, "fetch", "origin", "feat-1")

			runTestGit(t, seed, "checkout", "main")
			if err := os.WriteFile(filepath.Join(seed, "f1.txt"), []byte("a2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "add", "f1.txt")
			runTestGit(t, seed, "commit", "-m", "feat-1 (#1) squash M2")
			runTestGit(t, seed, "push", "origin", "main")
			if deleteMergedBranch {
				runTestGit(t, seed, "push", "origin", ":feat-1")
			}

			client := newFakeStackClient(
				testPR(1, "feat-1", "main", feat1HeadSHA, domain.PullRequestStateMerged),
				testPR(2, "feat-2", "feat-1", feat2SHA, domain.PullRequestStateOpen),
			)

			res, err := RebaseStack(t.Context(), client, RebaseStackInput{
				Cwd:             localRepo,
				Target:          PullRequestIdentity{Number: 2},
				ExpectedHeadSHA: feat2SHA,
			})
			if err != nil {
				t.Fatalf("RebaseStack failed when merged parent had follow-up commit: %v", err)
			}
			if res.Outcome != "rebased" {
				t.Fatalf("outcome = %q, want rebased", res.Outcome)
			}
			if len(res.Steps) != 2 || res.Steps[1].Status != StackStepCompleted || res.Steps[1].Retargeted != "main" {
				t.Fatalf("unexpected steps: %+v", res.Steps)
			}

			remoteMain := runTestGit(t, bareRemote, "rev-parse", "refs/heads/main")
			remoteF2 := runTestGit(t, bareRemote, "rev-parse", "refs/heads/feat-2")
			runTestGit(t, bareRemote, "merge-base", "--is-ancestor", remoteMain, remoteF2)
			if count := runTestGit(t, bareRemote, "rev-list", "--count", remoteMain+".."+remoteF2); count != "1" {
				t.Fatalf("expected only B1 on top of main, got %s commits", count)
			}
			if got := runTestGit(t, bareRemote, "show", remoteF2+":f1.txt"); got != "a2" {
				t.Fatalf("rebased feat-2 f1.txt = %q, want a2", got)
			}
			if got := runTestGit(t, bareRemote, "show", remoteF2+":f2.txt"); got != "b1" {
				t.Fatalf("rebased feat-2 f2.txt = %q, want b1", got)
			}
		})
	}
}
