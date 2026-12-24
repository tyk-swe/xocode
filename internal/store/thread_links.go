package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ThreadLinkStore struct {
	exec dbExecutor
}

type ThreadPullRequestLink struct {
	ThreadID domain.ThreadID                `json:"threadId"`
	PR       domain.ThreadLinkedPullRequest `json:"pr"`
}

func (s *ThreadLinkStore) UpsertPullRequest(ctx context.Context, threadID domain.ThreadID, pr domain.ThreadLinkedPullRequest) error {
	pr.UpdatedAt = nowOrUTC(pr.UpdatedAt)
	raw, err := json.Marshal(pr)
	if err != nil {
		return fmt.Errorf("thread link store marshal pr: %w", err)
	}
	watching := 0
	if pr.Watching {
		watching = 1
	}
	state := ""
	if pr.State != nil {
		state = string(*pr.State)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO thread_pull_requests (
			thread_id, host, repository, number, url, source, watching, watch_until, watch_started_at, state, payload_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, host, repository, number) DO UPDATE SET
			url = excluded.url,
			source = excluded.source,
			watching = excluded.watching,
			watch_until = excluded.watch_until,
			watch_started_at = excluded.watch_started_at,
			state = excluded.state,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at`,
		string(threadID), pr.Host, pr.Repository, pr.Number, pr.URL, pr.Source,
		watching, string(pr.WatchUntil), formatNullTime(pr.WatchStartedAt), state, string(raw), formatTime(pr.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("thread link store upsert pr: %w", err)
	}
	return nil
}

func (s *ThreadLinkStore) DeletePullRequest(ctx context.Context, threadID domain.ThreadID, host, repository string, number int) (bool, error) {
	return execAffectedOne(
		ctx, s.exec, "thread link store delete pr",
		"DELETE FROM thread_pull_requests WHERE thread_id = ? AND host = ? AND repository = ? AND number = ?",
		string(threadID), host, repository, number,
	)
}

func (s *ThreadLinkStore) GetPullRequest(ctx context.Context, threadID domain.ThreadID, host, repository string, number int) (domain.ThreadLinkedPullRequest, bool, error) {
	return queryOne(
		ctx, s.exec, "thread link store get pr",
		scanJSON[domain.ThreadLinkedPullRequest](nil),
		"SELECT payload_json FROM thread_pull_requests WHERE thread_id = ? AND host = ? AND repository = ? AND number = ?",
		string(threadID), host, repository, number,
	)
}

func (s *ThreadLinkStore) ListPullRequests(ctx context.Context, threadID domain.ThreadID) ([]domain.ThreadLinkedPullRequest, error) {
	return queryRows(
		ctx, s.exec, "thread link store list prs",
		scanJSON[domain.ThreadLinkedPullRequest](nil),
		"SELECT payload_json FROM thread_pull_requests WHERE thread_id = ? ORDER BY watching DESC, updated_at DESC, number ASC",
		string(threadID),
	)
}

func (s *ThreadLinkStore) ListPullRequestLinks(ctx context.Context) ([]ThreadPullRequestLink, error) {
	return queryRows(
		ctx, s.exec, "thread link store list pr links",
		scanThreadPullRequestLink,
		"SELECT thread_id, payload_json FROM thread_pull_requests ORDER BY updated_at ASC",
	)
}

func scanThreadPullRequestLink(r rowScanner) (ThreadPullRequestLink, error) {
	var tid, raw string
	if err := r.Scan(&tid, &raw); err != nil {
		return ThreadPullRequestLink{}, err
	}
	var pr domain.ThreadLinkedPullRequest
	if err := json.Unmarshal([]byte(raw), &pr); err != nil {
		return ThreadPullRequestLink{}, err
	}
	return ThreadPullRequestLink{ThreadID: domain.ThreadID(tid), PR: pr}, nil
}

func (s *ThreadLinkStore) ClearWatchesForThread(ctx context.Context, threadID domain.ThreadID) error {
	prs, err := s.ListPullRequests(ctx, threadID)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if !pr.Watching && pr.WatchUntil == "" && pr.WatchPermissionCeiling == nil {
			continue
		}
		pr.Watching, pr.WatchUntil, pr.WatchPermissionCeiling = false, "", nil
		if err := s.UpsertPullRequest(ctx, threadID, pr); err != nil {
			return err
		}
	}
	return nil
}

func (s *ThreadLinkStore) UpsertIssue(ctx context.Context, threadID domain.ThreadID, issue domain.ThreadLinkedIssue) error {
	issue.UpdatedAt = nowOrUTC(issue.UpdatedAt)
	raw, err := json.Marshal(issue)
	if err != nil {
		return fmt.Errorf("thread link store marshal issue: %w", err)
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO thread_issues (thread_id, host, scope, issue_key, url, source, payload_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, host, scope, issue_key) DO UPDATE SET
			url = excluded.url,
			source = excluded.source,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at`,
		string(threadID), issue.Host, issue.Scope, issue.Key, issue.URL, issue.Source, string(raw), formatTime(issue.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("thread link store upsert issue: %w", err)
	}
	return nil
}

func (s *ThreadLinkStore) DeleteIssue(ctx context.Context, threadID domain.ThreadID, host, scope, key string) (bool, error) {
	return execAffectedOne(
		ctx, s.exec, "thread link store delete issue",
		"DELETE FROM thread_issues WHERE thread_id = ? AND host = ? AND scope = ? AND issue_key = ?",
		string(threadID), host, scope, key,
	)
}

func (s *ThreadLinkStore) ListIssues(ctx context.Context, threadID domain.ThreadID) ([]domain.ThreadLinkedIssue, error) {
	return queryRows(
		ctx, s.exec, "thread link store list issues",
		scanJSON[domain.ThreadLinkedIssue](nil),
		"SELECT payload_json FROM thread_issues WHERE thread_id = ? ORDER BY updated_at DESC, issue_key ASC",
		string(threadID),
	)
}
