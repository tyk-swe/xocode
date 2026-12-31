package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/searchtext"
)

type ProjectionStore struct {
	exec dbExecutor
}

type ThreadListFilter struct {
	ProjectID                 domain.ProjectID
	ThreadID                  domain.ThreadID
	Busy                      bool
	UsageLimitRetryCandidates bool
	PromptCacheCandidates     bool
	PromptCacheAfter          *time.Time
	PromptCacheBefore         *time.Time
	ParentThreadID            domain.ThreadID
	RootThreadID              domain.ThreadID
	WorktreePath              string
	IncludeArchived           bool
	IncludeDeleted            bool
	IncludeSubagents          bool
	Limit                     int
}

type SearchSyncMode uint8

const (
	SearchSyncFull SearchSyncMode = iota
	SearchSyncSkip
	SearchSyncMessages
)

type SearchSyncPlan struct {
	Mode            SearchSyncMode
	MessageIDs      []domain.MessageID
	TurnItemIDs     []domain.TurnItemID
	SkipWorktrees   bool
	SkipAttachments bool
}

func (s *ProjectionStore) Upsert(
	ctx context.Context,
	proj domain.ThreadProjection,
	lastSequence int64,
) error {
	return s.UpsertWithSearchSync(ctx, proj, lastSequence, SearchSyncPlan{Mode: SearchSyncFull})
}

func (s *ProjectionStore) UpsertWithSearchSync(
	ctx context.Context,
	proj domain.ThreadProjection,
	lastSequence int64,
	searchSync SearchSyncPlan,
) error {
	if proj.Thread.ID == "" {
		return fmt.Errorf("projection store upsert: empty thread id")
	}
	proj.UpdatedAt = nowOrUTC(proj.UpdatedAt)
	if proj.Thread.Lineage.RootThreadID == "" {
		proj.Thread.Lineage.RootThreadID = proj.Thread.ID
	}

	shell := domain.BuildThreadShell(proj)
	shellBytes, err := json.Marshal(shell)
	if err != nil {
		return fmt.Errorf("projection store marshal shell: %w", err)
	}
	projBytes, err := json.Marshal(proj)
	if err != nil {
		return fmt.Errorf("projection store marshal projection: %w", err)
	}

	wfStep := 0
	if proj.Thread.Lineage.WorkflowStep {
		wfStep = 1
	}
	needsRecovery := 0
	if domain.ProjectionNeedsRecovery(proj) {
		needsRecovery = 1
	}
	sideChat, usageLimitCandidate, promptCacheExpiresAt, isBusy := shellMaintenanceColumns(shell)
	return withExecTx(ctx, s.exec, func(exec dbExecutor) error {
		_, err = exec.ExecContext(
			ctx,
			`INSERT INTO thread_projections (
				thread_id, project_id, root_thread_id, parent_thread_id,
				relationship_to_parent, workflow_step, status, worktree_path,
				last_sequence, shell_json, projection_json,
				created_at, updated_at, archived_at, deleted_at,
				tool_payloads_pruned_at, needs_recovery,
				side_chat, usage_limit_retry_candidate, prompt_cache_expires_at,
				is_busy
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?)
			ON CONFLICT(thread_id) DO UPDATE SET
				project_id = excluded.project_id,
				root_thread_id = excluded.root_thread_id,
				parent_thread_id = excluded.parent_thread_id,
				relationship_to_parent = excluded.relationship_to_parent,
				workflow_step = excluded.workflow_step,
				status = excluded.status,
				worktree_path = excluded.worktree_path,
				last_sequence = MAX(thread_projections.last_sequence, excluded.last_sequence),
				shell_json = excluded.shell_json,
				projection_json = excluded.projection_json,
				updated_at = excluded.updated_at,
				archived_at = excluded.archived_at,
				deleted_at = excluded.deleted_at,
				tool_payloads_pruned_at = NULL,
				needs_recovery = excluded.needs_recovery,
				side_chat = excluded.side_chat,
				usage_limit_retry_candidate = excluded.usage_limit_retry_candidate,
				prompt_cache_expires_at = excluded.prompt_cache_expires_at,
				is_busy = excluded.is_busy`,
			string(proj.Thread.ID),
			string(proj.Thread.ProjectID),
			string(proj.Thread.Lineage.RootThreadID),
			nullStringPtr(proj.Thread.Lineage.ParentThreadID),
			nullStringPtr(proj.Thread.Lineage.RelationshipToParent),
			wfStep,
			string(shell.Status),
			nullString(proj.Thread.WorktreePath),
			lastSequence,
			string(shellBytes),
			string(projBytes),
			formatTime(proj.Thread.CreatedAt),
			formatTime(proj.UpdatedAt),
			formatNullTime(proj.Thread.ArchivedAt),
			formatNullTime(proj.Thread.DeletedAt),
			needsRecovery,
			sideChat,
			usageLimitCandidate,
			promptCacheExpiresAt,
			isBusy,
		)
		if err != nil {
			return fmt.Errorf("projection store upsert (%s): %w", proj.Thread.ID, err)
		}
		switch searchSync.Mode {
		case SearchSyncSkip:
		case SearchSyncMessages:
			if err := syncThreadSearchDocItems(ctx, exec, proj, searchSync.MessageIDs, searchSync.TurnItemIDs); err != nil {
				return fmt.Errorf("projection store sync search docs (%s): %w", proj.Thread.ID, err)
			}
		default:
			if err := syncThreadSearchDocs(ctx, exec, proj); err != nil {
				return fmt.Errorf("projection store sync search docs (%s): %w", proj.Thread.ID, err)
			}
		}
		if !searchSync.SkipWorktrees {
			if err := syncThreadWorktrees(ctx, exec, proj.Thread); err != nil {
				return err
			}
		}
		if !searchSync.SkipAttachments {
			if err := syncThreadAttachments(ctx, exec, proj); err != nil {
				return err
			}
		}
		return nil
	})
}

type searchDocRow struct {
	itemID     string
	projectID  string
	source     string
	msgOrdinal int
	text       string
	textLower  string
	cjkBigrams string
	createdAt  string
}

func searchDocForMessage(projectID string, ordinal int, msg domain.ConversationMessage) searchDocRow {
	normalized := searchtext.NormalizeMarkdown(msg.Text)
	return searchDocRow{
		itemID:     string(msg.ID),
		projectID:  projectID,
		source:     string(msg.Role),
		msgOrdinal: ordinal,
		text:       msg.Text,
		textLower:  normalized,
		cjkBigrams: searchtext.CJKBigrams(normalized),
		createdAt:  formatTime(msg.CreatedAt),
	}
}

func findMessageIndexFromEnd(messages []domain.ConversationMessage, messageID domain.MessageID) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].ID == messageID {
			return i
		}
	}
	return -1
}

const maxSearchDocBlockBytes = 16 * 1024

func truncateSearchDocText(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func joinNonEmptyLines(parts ...string) string {
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}

func turnItemSearchFinalized(item domain.TurnItem) bool {
	if item.Streaming {
		return false
	}
	switch item.Status {
	case domain.TurnItemStatusPending, domain.TurnItemStatusRunning, domain.TurnItemStatusWaiting:
		return false
	default:
		return true
	}
}

func turnItemSearchTimestamp(item domain.TurnItem, fallback time.Time) time.Time {
	switch {
	case !item.UpdatedAt.IsZero():
		return item.UpdatedAt
	case item.CompletedAt != nil && !item.CompletedAt.IsZero():
		return *item.CompletedAt
	case item.StartedAt != nil && !item.StartedAt.IsZero():
		return *item.StartedAt
	default:
		return fallback
	}
}

func searchDocForTurnItem(projectID string, ordinal int, item domain.TurnItem, fallbackTime time.Time) (searchDocRow, bool) {
	if item.ID == "" || !turnItemSearchFinalized(item) {
		return searchDocRow{}, false
	}
	var source string
	var text string
	switch item.Type {
	case domain.TurnItemFileRead:
		source = "explored"
		text = joinNonEmptyLines(item.FileName, item.Command, item.Title, truncateSearchDocText(item.Output, maxSearchDocBlockBytes))
	case domain.TurnItemFileSearch:
		source = "explored"
		var resultLines []string
		for _, r := range item.FileResults {
			resultLines = append(resultLines, strings.TrimSpace(fmt.Sprintf("%s:%d %s", r.FileName, r.Line, r.Preview)))
		}
		text = joinNonEmptyLines(item.ToolName, item.Pattern, item.Command, item.Title, truncateSearchDocText(strings.Join(resultLines, "\n"), maxSearchDocBlockBytes), truncateSearchDocText(item.Output, maxSearchDocBlockBytes))
	case domain.TurnItemWebSearch:
		source = "tool"
		var resultLines []string
		for _, r := range item.WebResults {
			resultLines = append(resultLines, strings.TrimSpace(r.Title+" "+r.URL))
		}
		text = joinNonEmptyLines(item.ToolName, item.Pattern, item.Command, item.Title, truncateSearchDocText(strings.Join(resultLines, "\n"), maxSearchDocBlockBytes), truncateSearchDocText(item.Output, maxSearchDocBlockBytes))
	case domain.TurnItemDynamicTool:
		source = "tool"
		text = joinNonEmptyLines(item.ToolName, item.Title, truncateSearchDocText(item.Output, maxSearchDocBlockBytes))
	case domain.TurnItemCommandExecution:
		source = "shell"
		text = joinNonEmptyLines(item.Command, item.Title, truncateSearchDocText(item.Output, maxSearchDocBlockBytes))
	case domain.TurnItemProposedPlan:
		if item.Status == domain.TurnItemStatusCancelled {
			return searchDocRow{}, false
		}
		source = "plan"
		var stepLines []string
		for _, st := range item.Steps {
			if s := strings.TrimSpace(st.Text); s != "" {
				stepLines = append(stepLines, s)
			}
		}
		text = joinNonEmptyLines(item.Title, item.Markdown, item.Explanation, strings.Join(stepLines, "\n"))
	case domain.TurnItemTodoList:
		source = "todos"
		var stepLines []string
		for _, st := range item.Steps {
			if s := strings.TrimSpace(st.Text); s != "" {
				stepLines = append(stepLines, s)
			}
		}
		text = strings.Join(stepLines, "\n")
	case domain.TurnItemSubagent:
		source = "subagent"
		text = joinNonEmptyLines(item.Title, item.Progress, item.Prompt, truncateSearchDocText(item.Result, maxSearchDocBlockBytes))
	default:
		return searchDocRow{}, false
	}
	text = truncateSearchDocText(text, maxSearchDocBlockBytes)
	if text == "" {
		return searchDocRow{}, false
	}
	normalized := searchtext.NormalizeMarkdown(text)
	return searchDocRow{
		itemID:     string(item.ID),
		projectID:  projectID,
		source:     source,
		msgOrdinal: ordinal,
		text:       text,
		textLower:  normalized,
		cjkBigrams: searchtext.CJKBigrams(normalized),
		createdAt:  formatTime(turnItemSearchTimestamp(item, fallbackTime)),
	}, true
}

func findTurnItemIndexFromEnd(items []domain.TurnItem, itemID domain.TurnItemID) int {
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].ID == itemID {
			return i
		}
	}
	return -1
}

func visibleSearchDocs(proj domain.ThreadProjection) map[string]searchDocRow {
	if proj.Thread.DeletedAt != nil {
		return nil
	}
	hidden := domain.HiddenRuns(proj.Runs)
	desired := make(map[string]searchDocRow, len(proj.Messages)+len(proj.TurnItems))
	projectID := string(proj.Thread.ProjectID)
	for i, msg := range proj.Messages {
		if msg.Streaming || hidden(msg.RunID) || msg.Text == "" {
			continue
		}
		doc := searchDocForMessage(projectID, i, msg)
		desired[doc.itemID] = doc
	}
	baseOrdinal := len(proj.Messages)
	for i, item := range proj.TurnItems {
		if hidden(item.RunID) {
			continue
		}
		ordinal := baseOrdinal + i
		if item.Ordinal > 0 {
			ordinal = baseOrdinal + item.Ordinal
		}
		if doc, ok := searchDocForTurnItem(projectID, ordinal, item, proj.UpdatedAt); ok {
			desired[doc.itemID] = doc
		}
	}
	if len(desired) == 0 {
		return nil
	}
	return desired
}

func upsertSearchDocRow(ctx context.Context, exec dbExecutor, threadID string, doc searchDocRow) error {
	_, err := exec.ExecContext(
		ctx,
		`INSERT INTO thread_search_docs (
			thread_id, item_id, project_id, source, msg_ordinal, text, text_lower, cjk_bigrams, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, item_id) DO UPDATE SET
			project_id = excluded.project_id,
			source = excluded.source,
			msg_ordinal = excluded.msg_ordinal,
			text = excluded.text,
			text_lower = excluded.text_lower,
			cjk_bigrams = excluded.cjk_bigrams,
			created_at = excluded.created_at
		WHERE
			thread_search_docs.project_id != excluded.project_id OR
			thread_search_docs.source != excluded.source OR
			thread_search_docs.msg_ordinal != excluded.msg_ordinal OR
			thread_search_docs.text != excluded.text OR
			thread_search_docs.text_lower != excluded.text_lower OR
			thread_search_docs.cjk_bigrams != excluded.cjk_bigrams OR
			thread_search_docs.created_at != excluded.created_at`,
		threadID, doc.itemID, doc.projectID, doc.source, doc.msgOrdinal, doc.text, doc.textLower, doc.cjkBigrams, doc.createdAt,
	)
	return err
}

func syncThreadSearchDocMessages(
	ctx context.Context,
	exec dbExecutor,
	proj domain.ThreadProjection,
	messageIDs []domain.MessageID,
) error {
	return syncThreadSearchDocItems(ctx, exec, proj, messageIDs, nil)
}

func syncThreadSearchDocItems(
	ctx context.Context,
	exec dbExecutor,
	proj domain.ThreadProjection,
	messageIDs []domain.MessageID,
	turnItemIDs []domain.TurnItemID,
) error {
	if proj.Thread.DeletedAt != nil {
		return syncThreadSearchDocs(ctx, exec, proj)
	}
	if len(messageIDs) == 0 && len(turnItemIDs) == 0 {
		return nil
	}
	threadID := string(proj.Thread.ID)
	projectID := string(proj.Thread.ProjectID)
	hidden := domain.HiddenRuns(proj.Runs)

	for _, messageID := range messageIDs {
		idx := findMessageIndexFromEnd(proj.Messages, messageID)
		if idx < 0 {
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_search_docs WHERE thread_id = ? AND item_id = ?",
				threadID, string(messageID),
			); err != nil {
				return err
			}
			continue
		}
		msg := proj.Messages[idx]
		if msg.Streaming {
			continue
		}
		if hidden(msg.RunID) || msg.Text == "" {
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_search_docs WHERE thread_id = ? AND item_id = ?",
				threadID, string(msg.ID),
			); err != nil {
				return err
			}
			continue
		}
		doc := searchDocForMessage(projectID, idx, msg)
		if err := upsertSearchDocRow(ctx, exec, threadID, doc); err != nil {
			return err
		}
	}

	baseOrdinal := len(proj.Messages)
	for _, itemID := range turnItemIDs {
		idx := findTurnItemIndexFromEnd(proj.TurnItems, itemID)
		if idx < 0 {
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_search_docs WHERE thread_id = ? AND item_id = ?",
				threadID, string(itemID),
			); err != nil {
				return err
			}
			continue
		}
		item := proj.TurnItems[idx]
		if !turnItemSearchFinalized(item) {
			continue
		}
		ordinal := baseOrdinal + idx
		if item.Ordinal > 0 {
			ordinal = baseOrdinal + item.Ordinal
		}
		doc, ok := searchDocForTurnItem(projectID, ordinal, item, proj.UpdatedAt)
		if hidden(item.RunID) || !ok {
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_search_docs WHERE thread_id = ? AND item_id = ?",
				threadID, string(item.ID),
			); err != nil {
				return err
			}
			continue
		}
		if err := upsertSearchDocRow(ctx, exec, threadID, doc); err != nil {
			return err
		}
	}
	return nil
}

func syncThreadSearchDocs(ctx context.Context, exec dbExecutor, proj domain.ThreadProjection) error {
	threadID := string(proj.Thread.ID)
	desired := visibleSearchDocs(proj)

	existingRows, err := queryRows(
		ctx, exec, "list thread search docs",
		func(r rowScanner) (searchDocRow, error) {
			var row searchDocRow
			err := r.Scan(&row.itemID, &row.projectID, &row.source, &row.msgOrdinal, &row.text, &row.textLower, &row.cjkBigrams, &row.createdAt)
			return row, err
		},
		`SELECT item_id, project_id, source, msg_ordinal, text, text_lower, cjk_bigrams, created_at
		FROM thread_search_docs
		WHERE thread_id = ?`,
		threadID,
	)
	if err != nil {
		return err
	}

	if len(desired) == 0 {
		if len(existingRows) == 0 {
			return nil
		}
		_, err := exec.ExecContext(ctx, "DELETE FROM thread_search_docs WHERE thread_id = ?", threadID)
		return err
	}

	existing := make(map[string]searchDocRow, len(existingRows))
	for _, row := range existingRows {
		existing[row.itemID] = row
		if _, keep := desired[row.itemID]; !keep {
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_search_docs WHERE thread_id = ? AND item_id = ?",
				threadID, row.itemID,
			); err != nil {
				return err
			}
		}
	}

	for _, doc := range desired {
		prev, ok := existing[doc.itemID]
		if !ok {
			if _, err := exec.ExecContext(
				ctx,
				`INSERT INTO thread_search_docs (
					thread_id, item_id, project_id, source, msg_ordinal, text, text_lower, cjk_bigrams, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				threadID, doc.itemID, doc.projectID, doc.source, doc.msgOrdinal, doc.text, doc.textLower, doc.cjkBigrams, doc.createdAt,
			); err != nil {
				return err
			}
			continue
		}
		if prev == doc {
			continue
		}
		if _, err := exec.ExecContext(
			ctx,
			`UPDATE thread_search_docs
			SET project_id = ?, source = ?, msg_ordinal = ?, text = ?, text_lower = ?, cjk_bigrams = ?, created_at = ?
			WHERE thread_id = ? AND item_id = ?`,
			doc.projectID, doc.source, doc.msgOrdinal, doc.text, doc.textLower, doc.cjkBigrams, doc.createdAt, threadID, doc.itemID,
		); err != nil {
			return err
		}
	}
	return nil
}

func withExecTx(ctx context.Context, exec dbExecutor, fn func(dbExecutor) error) error {
	db, ok := exec.(*sql.DB)
	if !ok {
		return fn(exec)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	committed = true
	return nil
}

func syncThreadWorktrees(ctx context.Context, exec dbExecutor, thread domain.AppThread) error {
	if _, err := exec.ExecContext(ctx, "DELETE FROM thread_worktrees WHERE thread_id = ?", string(thread.ID)); err != nil {
		return fmt.Errorf("projection store clear thread worktrees (%s): %w", thread.ID, err)
	}
	for _, wt := range thread.RepoWorktrees {
		if wt.RepoPath == "" || wt.WorktreePath == "" {
			continue
		}
		owned := 0
		if wt.Owned {
			owned = 1
		}
		if _, err := exec.ExecContext(
			ctx,
			`INSERT INTO thread_worktrees (thread_id, repo_name, repo_path, worktree_path, branch, owned)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(thread_id, repo_path) DO UPDATE SET
				repo_name = excluded.repo_name,
				worktree_path = excluded.worktree_path,
				branch = excluded.branch,
				owned = excluded.owned`,
			string(thread.ID), wt.Name, wt.RepoPath, wt.WorktreePath, wt.Branch, owned,
		); err != nil {
			return fmt.Errorf("projection store upsert thread worktree (%s, %s): %w", thread.ID, wt.RepoPath, err)
		}
	}
	return nil
}

const (
	referencedByLiveThreadQuery = "SELECT EXISTS (SELECT 1 FROM thread_attachments WHERE attachment_id = ?)"
	attachmentLookupChunkSize   = 500
	projectionLookupChunkSize   = 500
)

func syncThreadAttachments(ctx context.Context, exec dbExecutor, proj domain.ThreadProjection) error {
	threadID := string(proj.Thread.ID)
	var desired []string
	if proj.Thread.DeletedAt == nil {
		desired = domain.ProjectionAttachmentIDs(proj)
	}

	existing, err := queryRows(
		ctx, exec, "list thread attachments",
		func(r rowScanner) (string, error) {
			var id string
			return id, r.Scan(&id)
		},
		"SELECT attachment_id FROM thread_attachments WHERE thread_id = ? ORDER BY attachment_id",
		threadID,
	)
	if err != nil {
		return err
	}

	if slices.Equal(existing, desired) {
		return nil
	}
	if len(desired) == 0 {
		if _, err := exec.ExecContext(ctx, "DELETE FROM thread_attachments WHERE thread_id = ?", threadID); err != nil {
			return fmt.Errorf("projection store clear thread attachments (%s): %w", threadID, err)
		}
		return nil
	}

	i, j := 0, 0
	for i < len(existing) && j < len(desired) {
		switch {
		case existing[i] == desired[j]:
			i++
			j++
		case existing[i] < desired[j]:
			if _, err := exec.ExecContext(
				ctx,
				"DELETE FROM thread_attachments WHERE thread_id = ? AND attachment_id = ?",
				threadID, existing[i],
			); err != nil {
				return fmt.Errorf("projection store delete thread attachment (%s, %s): %w", threadID, existing[i], err)
			}
			i++
		default:
			if _, err := exec.ExecContext(
				ctx,
				"INSERT OR IGNORE INTO thread_attachments (attachment_id, thread_id) VALUES (?, ?)",
				desired[j], threadID,
			); err != nil {
				return fmt.Errorf("projection store insert thread attachment (%s, %s): %w", threadID, desired[j], err)
			}
			j++
		}
	}
	for ; i < len(existing); i++ {
		if _, err := exec.ExecContext(
			ctx,
			"DELETE FROM thread_attachments WHERE thread_id = ? AND attachment_id = ?",
			threadID, existing[i],
		); err != nil {
			return fmt.Errorf("projection store delete thread attachment (%s, %s): %w", threadID, existing[i], err)
		}
	}
	for ; j < len(desired); j++ {
		if _, err := exec.ExecContext(
			ctx,
			"INSERT OR IGNORE INTO thread_attachments (attachment_id, thread_id) VALUES (?, ?)",
			desired[j], threadID,
		); err != nil {
			return fmt.Errorf("projection store insert thread attachment (%s, %s): %w", threadID, desired[j], err)
		}
	}
	return nil
}

func referencedAttachmentIDsQuery(n int) string {
	return "SELECT DISTINCT attachment_id FROM thread_attachments WHERE attachment_id IN (" + placeholders(n) + ")"
}

func (s *ProjectionStore) ReferencedByLiveThread(ctx context.Context, token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	var referenced bool
	err := s.exec.QueryRowContext(ctx, referencedByLiveThreadQuery, token).Scan(&referenced)
	if err != nil {
		return false, fmt.Errorf("store: look up references to %s: %w", token, err)
	}
	return referenced, nil
}

func (s *ProjectionStore) ReferencedAttachmentIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return nil, nil
	}
	slices.Sort(unique)
	unique = slices.Compact(unique)

	referenced := make(map[string]struct{}, len(unique))
	for start := 0; start < len(unique); start += attachmentLookupChunkSize {
		end := min(start+attachmentLookupChunkSize, len(unique))
		chunk := unique[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		found, err := queryRows(
			ctx, s.exec, "projection store referenced attachment ids",
			func(r rowScanner) (string, error) {
				var id string
				return id, r.Scan(&id)
			},
			referencedAttachmentIDsQuery(len(chunk)),
			args...,
		)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			referenced[id] = struct{}{}
		}
	}
	return referenced, nil
}

func (s *ProjectionStore) Get(
	ctx context.Context,
	threadID domain.ThreadID,
) (domain.ThreadProjection, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("projection store get (%s)", threadID),
		scanJSON[domain.ThreadProjection](nil),
		"SELECT projection_json FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	)
}

func projectionsByThreadIDsQuery(n int) string {
	return "SELECT thread_id, projection_json FROM thread_projections WHERE thread_id IN (" + placeholders(n) + ")"
}

func (s *ProjectionStore) GetMany(
	ctx context.Context,
	threadIDs []domain.ThreadID,
) (map[domain.ThreadID]domain.ThreadProjection, error) {
	if len(threadIDs) == 0 {
		return map[domain.ThreadID]domain.ThreadProjection{}, nil
	}
	unique := make([]domain.ThreadID, 0, len(threadIDs))
	for _, id := range threadIDs {
		if id != "" {
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return map[domain.ThreadID]domain.ThreadProjection{}, nil
	}
	slices.Sort(unique)
	unique = slices.Compact(unique)

	out := make(map[domain.ThreadID]domain.ThreadProjection, len(unique))
	for start := 0; start < len(unique); start += projectionLookupChunkSize {
		end := min(start+projectionLookupChunkSize, len(unique))
		if err := s.getManyChunk(ctx, unique[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *ProjectionStore) getManyChunk(
	ctx context.Context,
	chunk []domain.ThreadID,
	out map[domain.ThreadID]domain.ThreadProjection,
) error {
	args := make([]any, len(chunk))
	for i, id := range chunk {
		args[i] = string(id)
	}
	rows, err := s.exec.QueryContext(ctx, projectionsByThreadIDsQuery(len(chunk)), args...)
	if err != nil {
		return fmt.Errorf("projection store get many: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return fmt.Errorf("projection store get many: %w", err)
		}
		var proj domain.ThreadProjection
		if err := json.Unmarshal([]byte(raw), &proj); err != nil {
			return fmt.Errorf("projection store get many (%s): %w", id, err)
		}
		out[domain.ThreadID(id)] = proj
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("projection store get many: %w", err)
	}
	return nil
}

func (s *ProjectionStore) ProjectID(
	ctx context.Context,
	threadID domain.ThreadID,
) (domain.ProjectID, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("projection store project id (%s)", threadID),
		scanStringID[domain.ProjectID],
		"SELECT project_id FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	)
}

const listRecoveryCandidateThreadIDsQuery = `SELECT thread_id
FROM thread_projections INDEXED BY idx_projections_needs_recovery
WHERE deleted_at IS NULL AND needs_recovery = 1
ORDER BY updated_at DESC, thread_id ASC`

func (s *ProjectionStore) ListLiveThreadIDs(ctx context.Context) ([]domain.ThreadID, error) {
	return queryRows(
		ctx, s.exec, "projection store list live thread ids",
		scanStringID[domain.ThreadID],
		"SELECT thread_id FROM thread_projections WHERE deleted_at IS NULL ORDER BY updated_at DESC, thread_id ASC",
	)
}

func (s *ProjectionStore) ListRecoveryCandidateThreadIDs(ctx context.Context) ([]domain.ThreadID, error) {
	return queryRows(
		ctx, s.exec, "projection store list recovery candidate thread ids",
		scanStringID[domain.ThreadID],
		listRecoveryCandidateThreadIDsQuery,
	)
}

func (s *ProjectionStore) ListDeletedThreadIDsWithEventsBesides(ctx context.Context, keep ...domain.EventType) ([]domain.ThreadID, error) {
	args := make([]any, len(keep))
	for i, eventType := range keep {
		args[i] = string(eventType)
	}
	return queryRows(
		ctx, s.exec, "projection store list deleted thread ids with history",
		scanStringID[domain.ThreadID],
		`SELECT p.thread_id FROM thread_projections p
		WHERE p.deleted_at IS NOT NULL AND EXISTS (
			SELECT 1 FROM events e WHERE e.thread_id = p.thread_id AND e.event_type NOT IN (`+placeholders(len(keep))+`)
		)
		ORDER BY p.thread_id`,
		args...,
	)
}

func (s *ProjectionStore) ListShells(
	ctx context.Context,
	filter ThreadListFilter,
) ([]domain.ThreadShell, error) {
	query, args := filter.selectThreads("shell_json")
	return queryRows(ctx, s.exec, "projection store list shells", scanJSON[domain.ThreadShell](nil), query, args...)
}

func shellIsBusy(shell domain.ThreadShell) int {
	if shell.ActiveRunID != nil ||
		shell.QueuedRunCount > shell.HeldQueuedRunCount ||
		shell.RunningTaskCount > 0 ||
		shell.RunningNativeCount > 0 {
		return 1
	}
	return 0
}

func shellMaintenanceColumns(shell domain.ThreadShell) (int, int, sql.NullString, int) {
	sideChat := 0
	if shell.Lineage.SideChat {
		sideChat = 1
	}
	usageLimitCandidate := 0
	if shell.LastErrorClass == domain.FailureClassUsageLimit &&
		(shell.Status == domain.ShellStatusFailed ||
			(shell.Status == domain.ShellStatusQueued && shell.HeldQueuedRunCount > 0)) {
		usageLimitCandidate = 1
	}
	return sideChat, usageLimitCandidate, formatNullTime(shell.PromptCacheExpiresAt), shellIsBusy(shell)
}

func (filter ThreadListFilter) whereClauses(prefix string) ([]string, []any) {
	var where []string
	var args []any

	if !filter.IncludeDeleted {
		where = append(where, prefix+"deleted_at IS NULL")
	}
	if !filter.IncludeArchived {
		where = append(where, prefix+"archived_at IS NULL")
	}
	if !filter.IncludeSubagents {
		where = append(where,
			prefix+"relationship_to_parent IS NOT 'subagent'",
			prefix+"workflow_step = 0",
			prefix+"side_chat = 0",
		)
	}
	if filter.ProjectID != "" {
		where, args = append(where, prefix+"project_id = ?"), append(args, string(filter.ProjectID))
	}
	if filter.ParentThreadID != "" {
		where, args = append(where, prefix+"parent_thread_id = ?"), append(args, string(filter.ParentThreadID))
	}
	if filter.RootThreadID != "" {
		where, args = append(where, prefix+"root_thread_id = ?"), append(args, string(filter.RootThreadID))
	}
	if filter.ThreadID != "" {
		where, args = append(where, prefix+"thread_id = ?"), append(args, string(filter.ThreadID))
	}
	if filter.Busy {
		where = append(where, prefix+"is_busy = 1")
	}
	if filter.UsageLimitRetryCandidates || filter.PromptCacheCandidates {
		var candidateClauses []string
		if filter.UsageLimitRetryCandidates {
			candidateClauses = append(candidateClauses, prefix+"usage_limit_retry_candidate = 1")
		}
		if filter.PromptCacheCandidates {
			var cacheClauses []string
			cacheClauses = append(cacheClauses, prefix+"prompt_cache_expires_at IS NOT NULL")
			if filter.PromptCacheAfter != nil {
				cacheClauses = append(cacheClauses, prefix+"prompt_cache_expires_at >= ?")
				args = append(args, formatTime(*filter.PromptCacheAfter))
			}
			if filter.PromptCacheBefore != nil {
				cacheClauses = append(cacheClauses, prefix+"prompt_cache_expires_at <= ?")
				args = append(args, formatTime(*filter.PromptCacheBefore))
			}
			candidateClauses = append(candidateClauses, "("+strings.Join(cacheClauses, " AND ")+")")
		}
		where = append(where, "("+strings.Join(candidateClauses, " OR ")+")")
	}
	if filter.WorktreePath != "" {
		where, args = append(where, prefix+"worktree_path = ?"), append(args, filter.WorktreePath)
	}

	return where, args
}

func (filter ThreadListFilter) selectThreads(columns string) (string, []any) {
	if filter.UsageLimitRetryCandidates && filter.PromptCacheCandidates {
		ulFilter := filter
		ulFilter.PromptCacheCandidates = false
		ulFilter.PromptCacheAfter = nil
		ulFilter.PromptCacheBefore = nil
		ulFilter.Limit = 0
		ulWhere, ulArgs := ulFilter.whereClauses("")

		pcFilter := filter
		pcFilter.UsageLimitRetryCandidates = false
		pcFilter.Limit = 0
		pcWhere, pcArgs := pcFilter.whereClauses("")

		subQuery := "SELECT rowid FROM thread_projections WHERE " + strings.Join(ulWhere, " AND ") +
			" UNION SELECT rowid FROM thread_projections WHERE " + strings.Join(pcWhere, " AND ")
		args := append(ulArgs, pcArgs...)
		return buildSelect(
			"SELECT "+columns+" FROM thread_projections",
			[]string{"rowid IN (" + subQuery + ")"},
			"updated_at DESC, thread_id ASC",
			filter.Limit,
			args,
		)
	}
	where, args := filter.whereClauses("")
	return buildSelect("SELECT "+columns+" FROM thread_projections", where, "updated_at DESC, thread_id ASC", filter.Limit, args)
}

func (s *ProjectionStore) ListAllProjections(ctx context.Context) ([]domain.ThreadProjection, error) {
	return queryRows(
		ctx, s.exec, "projection store list all",
		scanJSON[domain.ThreadProjection](nil),
		"SELECT projection_json FROM thread_projections WHERE deleted_at IS NULL ORDER BY updated_at DESC",
	)
}

func (s *ProjectionStore) FindByNativeSession(
	ctx context.Context,
	instanceID domain.ProviderInstanceID,
	driver domain.ProviderDriverKind,
	nativeSessionID string,
) (domain.ThreadProjection, bool, error) {
	needle := strings.TrimSpace(nativeSessionID)
	if needle == "" {
		return domain.ThreadProjection{}, false, nil
	}
	candidates, err := queryRows(
		ctx, s.exec, "projection store find by native session",
		scanJSON[domain.ThreadProjection](nil),
		"SELECT projection_json FROM thread_projections WHERE deleted_at IS NULL AND instr(projection_json, ?) > 0 ORDER BY updated_at DESC, thread_id ASC",
		needle,
	)
	if err != nil {
		return domain.ThreadProjection{}, false, err
	}
	for _, proj := range candidates {
		for _, pt := range proj.ProviderThreads {
			if pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID != needle {
				continue
			}
			if driver != "" && pt.Driver != driver {
				continue
			}
			if instanceID != "" && pt.ProviderInstanceID != instanceID {
				continue
			}
			return proj, true, nil
		}
	}
	return domain.ThreadProjection{}, false, nil
}

type TraceProjectionFilter struct {
	ProjectID domain.ProjectID
	Since     *time.Time
}

type TraceThread struct {
	ID        domain.ThreadID  `json:"id"`
	ProjectID domain.ProjectID `json:"projectId"`
}

type TraceModelSelection struct {
	Model string `json:"model"`
}

type TraceRun struct {
	ID                 domain.RunID              `json:"id"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	ModelSelection     TraceModelSelection       `json:"modelSelection"`
	Status             domain.RunStatus          `json:"status"`
	ExecutedModel      string                    `json:"executedModel,omitempty"`
	RequestedAt        time.Time                 `json:"requestedAt"`
	StartedAt          *time.Time                `json:"startedAt,omitempty"`
	CompletedAt        *time.Time                `json:"completedAt,omitempty"`
}

type TraceRunAttempt struct {
	ID    domain.RunAttemptID `json:"id"`
	RunID domain.RunID        `json:"runId"`
}

type TraceTokenUsage struct {
	InputTokens  int `json:"inputTokens,omitempty"`
	OutputTokens int `json:"outputTokens,omitempty"`
}

type TraceProviderTurn struct {
	RunAttemptID *domain.RunAttemptID `json:"runAttemptId,omitempty"`
	TokenUsage   *TraceTokenUsage     `json:"tokenUsage,omitempty"`
}

type TraceTurnItem struct {
	ID          domain.TurnItemID     `json:"id"`
	Type        domain.TurnItemType   `json:"type"`
	RunID       *domain.RunID         `json:"runId,omitempty"`
	Status      domain.TurnItemStatus `json:"status"`
	ToolName    string                `json:"toolName,omitempty"`
	StartedAt   *time.Time            `json:"startedAt,omitempty"`
	CompletedAt *time.Time            `json:"completedAt,omitempty"`
}

type TraceProjection struct {
	Thread        TraceThread         `json:"thread"`
	Runs          []TraceRun          `json:"runs,omitempty"`
	Attempts      []TraceRunAttempt   `json:"attempts,omitempty"`
	ProviderTurns []TraceProviderTurn `json:"providerTurns,omitempty"`
	TurnItems     []TraceTurnItem     `json:"turnItems,omitempty"`
}

func scanTraceProjection(r rowScanner) (TraceProjection, error) {
	var raw []byte
	if err := r.Scan(&raw); err != nil {
		return TraceProjection{}, err
	}
	var out TraceProjection
	if err := json.Unmarshal(raw, &out); err != nil {
		return TraceProjection{}, err
	}
	return out, nil
}

func (filter TraceProjectionFilter) selectQuery() (string, []any) {
	where := []string{"deleted_at IS NULL"}
	var args []any
	if filter.ProjectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, string(filter.ProjectID))
	}
	if filter.Since != nil && !filter.Since.IsZero() {
		where = append(where, "updated_at >= ?")
		args = append(args, formatTime(*filter.Since))
	}
	return buildSelect(
		"SELECT projection_json FROM thread_projections",
		where,
		"updated_at DESC, thread_id ASC",
		0,
		args,
	)
}

func (s *ProjectionStore) GetTraceProjection(
	ctx context.Context,
	threadID domain.ThreadID,
) (TraceProjection, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("projection store get trace (%s)", threadID),
		scanTraceProjection,
		"SELECT projection_json FROM thread_projections WHERE thread_id = ?",
		string(threadID),
	)
}

func (s *ProjectionStore) ListTraceProjections(
	ctx context.Context,
	filter TraceProjectionFilter,
) ([]TraceProjection, error) {
	query, args := filter.selectQuery()
	return queryRows(
		ctx, s.exec, "projection store list trace",
		scanTraceProjection,
		query, args...,
	)
}

func (s *ProjectionStore) Delete(ctx context.Context, threadID domain.ThreadID) error {
	return withExecTx(ctx, s.exec, func(exec dbExecutor) error {
		if _, err := exec.ExecContext(ctx, "DELETE FROM thread_search_docs WHERE thread_id = ?", string(threadID)); err != nil {
			return fmt.Errorf("projection store delete search docs (%s): %w", threadID, err)
		}
		if _, err := exec.ExecContext(ctx, "DELETE FROM thread_attachments WHERE thread_id = ?", string(threadID)); err != nil {
			return fmt.Errorf("projection store delete attachments (%s): %w", threadID, err)
		}
		if _, err := exec.ExecContext(ctx, "DELETE FROM thread_projections WHERE thread_id = ?", string(threadID)); err != nil {
			return fmt.Errorf("projection store delete (%s): %w", threadID, err)
		}
		return nil
	})
}
