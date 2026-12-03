package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type ThreadSearchStore struct {
	exec dbExecutor
}

type ThreadSearchDoc struct {
	ThreadID  domain.ThreadID
	ItemID    string
	ProjectID domain.ProjectID
	Source    string // "title" | "user" | "assistant"
	Text      string
	CreatedAt time.Time
}

func (s *ThreadSearchStore) UpsertDoc(ctx context.Context, doc ThreadSearchDoc) error {
	if doc.ThreadID == "" || doc.ItemID == "" {
		return nil
	}
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO thread_search_docs (thread_id, item_id, project_id, source, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, item_id) DO UPDATE SET
			project_id = excluded.project_id,
			source = excluded.source,
			text = excluded.text,
			created_at = excluded.created_at`,
		string(doc.ThreadID), doc.ItemID, string(doc.ProjectID), doc.Source, doc.Text, formatTime(nowOrUTC(doc.CreatedAt)),
	)
	if err != nil {
		return fmt.Errorf("thread search store upsert: %w", err)
	}
	return nil
}

func (s *ThreadSearchStore) DeleteThread(ctx context.Context, threadID domain.ThreadID) error {
	_, err := s.exec.ExecContext(ctx, "DELETE FROM thread_search_docs WHERE thread_id = ?", string(threadID))
	if err != nil {
		return fmt.Errorf("thread search store delete (%s): %w", threadID, err)
	}
	return nil
}

func (s *ThreadSearchStore) Search(
	ctx context.Context,
	query string,
	projectID domain.ProjectID,
	limit int,
) ([]ThreadSearchDoc, error) {
	needle := strings.TrimSpace(query)
	if needle == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	where := []string{"LOWER(text) LIKE ?"}
	args := []any{"%" + strings.ToLower(needle) + "%"}
	if projectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, string(projectID))
	}
	sqlQuery, args := buildSelect(
		"SELECT thread_id, item_id, project_id, source, text, created_at FROM thread_search_docs",
		where,
		"CASE source WHEN 'title' THEN 0 WHEN 'user' THEN 1 ELSE 2 END ASC, created_at DESC",
		limit,
		args,
	)
	return queryRows(ctx, s.exec, "thread search store search", func(r rowScanner) (ThreadSearchDoc, error) {
		var (
			tid, itemID, pid, src, text, createdRaw string
		)
		if err := r.Scan(&tid, &itemID, &pid, &src, &text, &createdRaw); err != nil {
			return ThreadSearchDoc{}, err
		}
		ts, _ := parseTime(createdRaw)
		return ThreadSearchDoc{
			ThreadID:  domain.ThreadID(tid),
			ItemID:    itemID,
			ProjectID: domain.ProjectID(pid),
			Source:    src,
			Text:      text,
			CreatedAt: ts,
		}, nil
	}, sqlQuery, args...)
}
