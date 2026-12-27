package forge

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type StackedGitAction string

const (
	StackedActionCommit       StackedGitAction = "commit"
	StackedActionCommitPush   StackedGitAction = "commit_push"
	StackedActionCommitPushPR StackedGitAction = "commit_push_pr"
)

func (a StackedGitAction) Valid() bool {
	switch a {
	case StackedActionCommit, StackedActionCommitPush, StackedActionCommitPushPR:
		return true
	default:
		return false
	}
}

type StackedPhaseName string

const (
	StackedPhaseBranch StackedPhaseName = "branch"
	StackedPhaseCommit StackedPhaseName = "commit"
	StackedPhasePush   StackedPhaseName = "push"
	StackedPhasePR     StackedPhaseName = "pr"
)

type StackedPhaseStatus string

const (
	StackedPhaseCompleted StackedPhaseStatus = "completed"
	StackedPhaseSkipped   StackedPhaseStatus = "skipped"
	StackedPhaseBlocked   StackedPhaseStatus = "blocked"
	StackedPhaseFailed    StackedPhaseStatus = "failed"
)

type StackedPhaseResult struct {
	Phase  StackedPhaseName   `json:"phase"`
	Status StackedPhaseStatus `json:"status"`
	Detail string             `json:"detail,omitempty"`
}

type StackedGitRequest struct {
	Target              domain.WorkspaceTarget `json:"target"`
	Action              StackedGitAction       `json:"action"`
	AutoBranch          bool                   `json:"autoBranch,omitempty"`
	Branch              string                 `json:"branch,omitempty"`
	Base                string                 `json:"base,omitempty"`
	CommitMessage       string                 `json:"commitMessage,omitempty"`
	PRTitle             string                 `json:"prTitle,omitempty"`
	PRBody              string                 `json:"prBody,omitempty"`
	Draft               bool                   `json:"draft,omitempty"`
	Labels              []string               `json:"labels,omitempty"`
	AllowPushHooks      bool                   `json:"allowPushHooks,omitempty"`
	AllowPushBaseBranch bool                   `json:"allowPushBaseBranch,omitempty"`
}

type StackedGitResult struct {
	Action          StackedGitAction     `json:"action"`
	Outcome         string               `json:"outcome"`
	Branch          string               `json:"branch,omitempty"`
	BaseBranch      string               `json:"baseBranch,omitempty"`
	BranchCreated   bool                 `json:"branchCreated,omitempty"`
	CommitSHA       string               `json:"commitSha,omitempty"`
	CommitMessage   string               `json:"commitMessage,omitempty"`
	Pushed          bool                 `json:"pushed,omitempty"`
	PRURL           string               `json:"prUrl,omitempty"`
	PRNumber        int                  `json:"prNumber,omitempty"`
	PRCreated       bool                 `json:"prCreated,omitempty"`
	PRLinked        bool                 `json:"prLinked,omitempty"`
	Phases          []StackedPhaseResult `json:"phases,omitempty"`
	UnapprovedHooks []LocalGitHook       `json:"unapprovedHooks,omitempty"`
}

var ErrPushHooksApprovalRequired = errors.New("push hooks require approval")

type PushHooksApprovalError struct {
	Branch string
	Hooks  []LocalGitHook
}

func (e *PushHooksApprovalError) Error() string {
	descriptions := make([]string, len(e.Hooks))
	for i, hook := range e.Hooks {
		descriptions[i] = hook.Describe()
	}
	if e.Branch != "" {
		return fmt.Sprintf("%s before pushing branch %s: %s", ErrPushHooksApprovalRequired.Error(), e.Branch, strings.Join(descriptions, "; "))
	}
	return fmt.Sprintf("%s before pushing: %s", ErrPushHooksApprovalRequired.Error(), strings.Join(descriptions, "; "))
}

func (e *PushHooksApprovalError) Is(target error) bool {
	return target == ErrPushHooksApprovalRequired
}

type PRCheckoutRequest struct {
	Target domain.WorkspaceTarget `json:"target"`
	PR     string                 `json:"pr"`
	Title  string                 `json:"title,omitempty"`
	Branch string                 `json:"branch,omitempty"`
}

type PRCheckoutResult struct {
	ThreadID          domain.ThreadID `json:"threadId"`
	ThreadTitle       string          `json:"threadTitle,omitempty"`
	WorktreePath      string          `json:"worktreePath"`
	Branch            string          `json:"branch"`
	Upstream          string          `json:"upstream,omitempty"`
	PRURL             string          `json:"prUrl"`
	PRNumber          int             `json:"prNumber"`
	IsCrossRepository bool            `json:"isCrossRepository,omitempty"`
	Refreshed         bool            `json:"refreshed,omitempty"`
	Linked            bool            `json:"linked,omitempty"`
}
