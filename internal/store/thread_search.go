package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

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

func (s *ThreadSearchStore) List(ctx context.Context, filter ThreadListFilter) ([]SearchableThread, error) {
	where, args := filter.whereClauses("p.")
	base := `SELECT
		p.thread_id,
		p.project_id,
		coalesce(json_extract(p.shell_json, '$.title'), ''),
		coalesce(json_extract(p.shell_json, '$.branch'), ''),
		coalesce(prj.title, ''),
		coalesce(prs.pull_requests_json, '[]')
	FROM thread_projections p
	LEFT JOIN projects prj ON prj.project_id = p.project_id AND prj.deleted_at IS NULL
	LEFT JOIN (
		SELECT thread_id, json_group_array(json(payload_json) ORDER BY updated_at DESC, number) AS pull_requests_json
		FROM thread_pull_requests
		GROUP BY thread_id
	) prs ON prs.thread_id = p.thread_id`
	query, args := buildSelect(base, where, "p.updated_at DESC, p.thread_id ASC", filter.Limit, args)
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

type MessageSearchFilter struct {
	ThreadListFilter
	Needle           string
	ExcludeThreadIDs []domain.ThreadID
	Limit            int
	Offset           int
}

type SearchedMessage struct {
	ThreadID    domain.ThreadID
	ProjectID   domain.ProjectID
	ThreadTitle string
	MessageID   domain.MessageID
	Source      string
	Text        string
	TextLower   string
	CreatedAt   time.Time
}

func (s *ThreadSearchStore) SearchMessages(ctx context.Context, filter MessageSearchFilter) ([]SearchedMessage, error) {
	if filter.Needle == "" || filter.Limit <= 0 {
		return nil, nil
	}

	useFTS := utf8.RuneCountInString(filter.Needle) >= 3 && !strings.ContainsRune(filter.Needle, 0)

	var where []string
	var args []any

	if useFTS {
		ftsLiteral := `"` + strings.ReplaceAll(filter.Needle, `"`, `""`) + `"`
		where = append(where, "thread_search_fts MATCH ?", "instr(d.text_lower, ?) > 0")
		args = append(args, ftsLiteral, filter.Needle)
	} else {
		where = append(where, "instr(d.text_lower, ?) > 0")
		args = append(args, filter.Needle)
	}

	projWhere, projArgs := filter.ThreadListFilter.whereClauses("p.")
	where = append(where, projWhere...)
	args = append(args, projArgs...)

	if len(filter.ExcludeThreadIDs) > 0 {
		where = append(where, "p.thread_id NOT IN ("+placeholders(len(filter.ExcludeThreadIDs))+")")
		for _, id := range filter.ExcludeThreadIDs {
			args = append(args, string(id))
		}
	}

	fromClause := "FROM thread_search_docs d"
	if useFTS {
		fromClause = "FROM thread_search_fts CROSS JOIN thread_search_docs d ON d.rowid = thread_search_fts.rowid"
	}
	fromClause += " JOIN thread_projections p ON p.thread_id = d.thread_id"

	whereClause := " WHERE " + strings.Join(where, " AND ")

	var query string
	if filter.ThreadID != "" {
		query = `SELECT
			d.thread_id,
			p.project_id,
			coalesce(json_extract(p.shell_json, '$.title'), ''),
			d.item_id,
			d.source,
			d.text,
			d.text_lower,
			d.created_at
		` + fromClause + whereClause + `
		ORDER BY d.msg_ordinal DESC
		LIMIT ? OFFSET ?`
	} else {
		query = `WITH matched AS (
			SELECT
				d.thread_id,
				p.project_id,
				coalesce(json_extract(p.shell_json, '$.title'), '') AS thread_title,
				d.item_id,
				d.source,
				d.text,
				d.text_lower,
				d.created_at,
				p.updated_at,
				ROW_NUMBER() OVER (PARTITION BY d.thread_id ORDER BY d.msg_ordinal DESC) AS rn
			` + fromClause + whereClause + `
		)
		SELECT thread_id, project_id, thread_title, item_id, source, text, text_lower, created_at
		FROM matched
		WHERE rn = 1
		ORDER BY updated_at DESC, thread_id ASC
		LIMIT ? OFFSET ?`
	}

	args = append(args, filter.Limit, filter.Offset)

	return queryRows(ctx, s.exec, "search thread messages", func(row rowScanner) (SearchedMessage, error) {
		var msg SearchedMessage
		var createdAt string
		if err := row.Scan(
			&msg.ThreadID,
			&msg.ProjectID,
			&msg.ThreadTitle,
			&msg.MessageID,
			&msg.Source,
			&msg.Text,
			&msg.TextLower,
			&createdAt,
		); err != nil {
			return SearchedMessage{}, err
		}
		parsed, err := parseTime(createdAt)
		if err != nil {
			return SearchedMessage{}, err
		}
		msg.CreatedAt = parsed
		return msg, nil
	}, query, args...)
}
