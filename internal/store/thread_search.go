package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/searchtext"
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
	UpdatedAt    time.Time
}

func (s *ThreadSearchStore) List(ctx context.Context, filter ThreadListFilter) ([]SearchableThread, error) {
	where, args := filter.whereClauses("p.")
	base := `SELECT
		p.thread_id,
		p.project_id,
		coalesce(json_extract(p.shell_json, '$.title'), ''),
		coalesce(json_extract(p.shell_json, '$.branch'), ''),
		coalesce(prj.title, ''),
		coalesce(prs.pull_requests_json, '[]'),
		p.updated_at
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
		var updatedAt string
		if err := row.Scan(&thread.ID, &thread.ProjectID, &thread.Title, &thread.Branch, &thread.ProjectTitle, &links, &updatedAt); err != nil {
			return SearchableThread{}, err
		}
		if err := json.Unmarshal(links, &thread.PullRequests); err != nil {
			return SearchableThread{}, err
		}
		parsed, err := parseTime(updatedAt)
		if err != nil {
			return SearchableThread{}, err
		}
		thread.UpdatedAt = parsed
		return thread, nil
	}, query, args...)
}

type MessageSearchFilter struct {
	ThreadListFilter
	Needle           string
	Tokens           []string
	IncludeThreadIDs []domain.ThreadID
	ExcludeThreadIDs []domain.ThreadID
	Limit            int
	Offset           int
}

type SearchedMessage struct {
	ThreadID        domain.ThreadID
	ProjectID       domain.ProjectID
	ThreadTitle     string
	MessageID       domain.MessageID
	Source          string
	Text            string
	TextLower       string
	MsgOrdinal      int
	CreatedAt       time.Time
	ThreadUpdatedAt time.Time
}

func (s *ThreadSearchStore) SearchMessages(ctx context.Context, filter MessageSearchFilter) ([]SearchedMessage, error) {
	if filter.Limit <= 0 {
		return nil, nil
	}
	query, args, ok := buildMessageSearchSQL(filter)
	if !ok {
		return nil, nil
	}

	return queryRows(ctx, s.exec, "search thread messages", func(row rowScanner) (SearchedMessage, error) {
		var msg SearchedMessage
		var createdAt, updatedAt string
		if err := row.Scan(
			&msg.ThreadID,
			&msg.ProjectID,
			&msg.ThreadTitle,
			&msg.MessageID,
			&msg.Source,
			&msg.Text,
			&msg.TextLower,
			&msg.MsgOrdinal,
			&createdAt,
			&updatedAt,
		); err != nil {
			return SearchedMessage{}, err
		}
		parsedCreated, err := parseTime(createdAt)
		if err != nil {
			return SearchedMessage{}, err
		}
		parsedUpdated, err := parseTime(updatedAt)
		if err != nil {
			return SearchedMessage{}, err
		}
		msg.CreatedAt = parsedCreated
		msg.ThreadUpdatedAt = parsedUpdated
		return msg, nil
	}, query, args...)
}

func resolveMessageSearchTokens(filter MessageSearchFilter) []string {
	if len(filter.Tokens) > 0 {
		tokens := make([]string, 0, len(filter.Tokens))
		for _, tok := range filter.Tokens {
			if tok != "" {
				tokens = append(tokens, tok)
			}
		}
		return tokens
	}
	if filter.Needle == "" {
		return nil
	}
	return searchtext.ParseQuery(filter.Needle).Tokens
}

func quoteFTS5Literal(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func buildMessageSearchSQL(filter MessageSearchFilter) (string, []any, bool) {
	tokens := resolveMessageSearchTokens(filter)
	if len(tokens) == 0 {
		return "", nil, false
	}

	var trigramTerms []string
	var cjkBigrams []string
	seenCJK := make(map[string]struct{})
	for _, tok := range tokens {
		if strings.ContainsRune(tok, 0) {
			continue
		}
		if utf8.RuneCountInString(tok) >= 3 {
			trigramTerms = append(trigramTerms, quoteFTS5Literal(tok))
			continue
		}
		for _, bg := range searchtext.CJKBigramsSlice(tok) {
			if _, dup := seenCJK[bg]; dup {
				continue
			}
			seenCJK[bg] = struct{}{}
			cjkBigrams = append(cjkBigrams, quoteFTS5Literal(bg))
		}
	}

	var where []string
	var args []any
	var fromClause string

	switch {
	case len(trigramTerms) > 0 && len(cjkBigrams) > 0:
		fromClause = "FROM thread_search_fts CROSS JOIN thread_search_docs d ON d.rowid = thread_search_fts.rowid"
		where = append(
			where,
			"thread_search_fts MATCH ?",
			"d.rowid IN (SELECT rowid FROM thread_search_cjk_fts WHERE thread_search_cjk_fts MATCH ?)",
		)
		args = append(args, strings.Join(trigramTerms, " AND "), strings.Join(cjkBigrams, " AND "))
	case len(trigramTerms) > 0:
		fromClause = "FROM thread_search_fts CROSS JOIN thread_search_docs d ON d.rowid = thread_search_fts.rowid"
		where = append(where, "thread_search_fts MATCH ?")
		args = append(args, strings.Join(trigramTerms, " AND "))
	case len(cjkBigrams) > 0:
		fromClause = "FROM thread_search_cjk_fts CROSS JOIN thread_search_docs d ON d.rowid = thread_search_cjk_fts.rowid"
		where = append(where, "thread_search_cjk_fts MATCH ?")
		args = append(args, strings.Join(cjkBigrams, " AND "))
	default:
		fromClause = "FROM thread_search_docs d"
	}

	for _, tok := range tokens {
		where = append(where, "instr(d.text_lower, ?) > 0")
		args = append(args, tok)
	}

	projWhere, projArgs := filter.ThreadListFilter.whereClauses("p.")
	where = append(where, projWhere...)
	args = append(args, projArgs...)

	if len(filter.IncludeThreadIDs) > 0 {
		where = append(where, "p.thread_id IN ("+placeholders(len(filter.IncludeThreadIDs))+")")
		for _, id := range filter.IncludeThreadIDs {
			args = append(args, string(id))
		}
	}
	if len(filter.ExcludeThreadIDs) > 0 {
		where = append(where, "p.thread_id NOT IN ("+placeholders(len(filter.ExcludeThreadIDs))+")")
		for _, id := range filter.ExcludeThreadIDs {
			args = append(args, string(id))
		}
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
			d.msg_ordinal,
			d.created_at,
			p.updated_at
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
				d.msg_ordinal,
				d.created_at,
				p.updated_at,
				ROW_NUMBER() OVER (PARTITION BY d.thread_id ORDER BY d.msg_ordinal DESC) AS rn
			` + fromClause + whereClause + `
		)
		SELECT thread_id, project_id, thread_title, item_id, source, text, text_lower, msg_ordinal, created_at, updated_at
		FROM matched
		WHERE rn = 1
		ORDER BY updated_at DESC, thread_id ASC
		LIMIT ? OFFSET ?`
	}

	args = append(args, filter.Limit, filter.Offset)
	return query, args, true
}
