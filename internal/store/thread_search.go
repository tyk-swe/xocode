package store

import (
	"context"
	"encoding/json"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ThreadSearchStore struct {
	exec dbExecutor
}

type SearchableThread struct {
	ID           domain.ThreadID
	ProjectID    domain.ProjectID
	Title        string
	Branch       string
	ProjectTitle string
	PullRequests []domain.ThreadLinkedPullRequest
}

func (s *ThreadSearchStore) List(ctx context.Context, projectID domain.ProjectID) ([]SearchableThread, error) {
	query, args := ThreadListFilter{ProjectID: projectID}.selectThreads(`
		thread_id, project_id, json_extract(shell_json, '$.title'), coalesce(json_extract(shell_json, '$.branch'), ''),
		coalesce((SELECT title FROM projects WHERE project_id = thread_projections.project_id AND deleted_at IS NULL), ''),
		(SELECT json_group_array(json(payload_json) ORDER BY updated_at DESC, number)
		 FROM thread_pull_requests WHERE thread_id = thread_projections.thread_id)`)
	return queryRows(ctx, s.exec, "list searchable threads", func(row rowScanner) (SearchableThread, error) {
		var thread SearchableThread
		var links []byte
		if err := row.Scan(&thread.ID, &thread.ProjectID, &thread.Title, &thread.Branch, &thread.ProjectTitle, &links); err != nil {
			return SearchableThread{}, err
		}
		if err := json.Unmarshal(links, &thread.PullRequests); err != nil {
			return SearchableThread{}, err
		}
		return thread, nil
	}, query, args...)
}

type ThreadConversation struct {
	Runs     []domain.Run                 `json:"runs"`
	Messages []domain.ConversationMessage `json:"messages"`
}

func (s *ThreadSearchStore) Conversation(ctx context.Context, id domain.ThreadID) (ThreadConversation, bool, error) {
	return queryOne(ctx, s.exec, "read searchable messages", scanJSON[ThreadConversation](nil),
		"SELECT projection_json FROM thread_projections WHERE thread_id = ?", string(id))
}
