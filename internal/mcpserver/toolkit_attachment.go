package mcpserver

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerAttachmentTools() {
	addTool(b, "xo_attachment_prepare_upload", b.handleAttachmentPrepareUpload, true, writeAnnotations(false),
		"Get an upload URL. POST the file's exact bytes to uploadUrl, then pass the returned attachmentId in attachmentIds on xo_thread_send_attachments or xo_thread_launch.")
	addTool(b, "xo_attachment_discard", b.handleAttachmentDiscard, true, writeAnnotations(true),
		"Discard a pending upload (not a sent attachment).")
	addTool(b, "xo_thread_send_attachments", b.handleThreadSendAttachments, true, openWorldAnnotations(false, true),
		"Send uploaded attachments as a new message to a thread. Target modes cannot exceed yours.")
}

type prepareUploadInput struct {
	Upload struct {
		Name      string `json:"name"`
		MediaType string `json:"mediaType,omitempty"`
	} `json:"upload"`
}

func (b *toolkitBuilder) handleAttachmentPrepareUpload(_ context.Context, input prepareUploadInput) (any, error) {
	name := strings.TrimSpace(input.Upload.Name)
	if name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\") {
		return nil, fail(ErrCodeInvalidRequest, "upload.name must be a file name without directories")
	}
	if b.backend.Attachments == nil {
		return nil, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	token := rand.Text()
	baseURL, ok := b.uploads.prepare(token, pendingUpload{
		ID:    token,
		Name:  name,
		Owner: b.scope.ThreadID,
	})
	if !ok {
		return nil, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	rel := "/attachments/upload/" + token
	return map[string]any{
		"attachmentId": token,
		"uploadUrl":    baseURL + rel,
		"relativeUrl":  rel,
	}, nil
}

type discardUploadInput struct {
	AttachmentID string `json:"attachmentId"`
}

func (b *toolkitBuilder) handleAttachmentDiscard(_ context.Context, input discardUploadInput) (map[string]any, error) {
	discarded := b.uploads.discard(b.scope.ThreadID, input.AttachmentID)
	return map[string]any{"discarded": discarded}, nil
}

type sendAttachmentsInput struct {
	ThreadID      string   `json:"threadId,omitempty"`
	Message       string   `json:"message,omitempty"`
	AttachmentIDs []string `json:"attachmentIds"`
}

func (b *toolkitBuilder) handleThreadSendAttachments(ctx context.Context, input sendAttachmentsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	if len(input.AttachmentIDs) == 0 {
		return nil, fail(ErrCodeInvalidRequest, "attachmentIds must not be empty")
	}
	ceiling, err := b.callerCeiling(ctx, tid)
	if err != nil {
		return nil, err
	}
	base := domain.NewBaseCommand(tid, domain.CmdMessageDispatch)
	return withUploads(ctx, b, base.CommandID, input.AttachmentIDs, func(files []domain.ChatAttachment) (map[string]any, error) {
		res, err := b.backend.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: base, MessageID: domain.NewMessageID(), Text: input.Message, Attachments: files,
			DispatchMode: domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
			CreatedBy:    domain.ActorAgent, CreationSource: domain.CreationSourceProvider, SenderThreadID: optionalString(b.scope.ThreadID), PermissionCeiling: ceiling,
		})
		return map[string]any{"threadId": tid, "messageId": res.MessageID, "runId": res.RunID, "link": formatThreadLink(tid)}, err
	})
}

func withUploads[T any](ctx context.Context, b *toolkitBuilder, commandID domain.CommandID, ids []string, dispatch func([]domain.ChatAttachment) (T, error)) (T, error) {
	if len(ids) == 0 {
		return dispatch(nil)
	}
	var zero T
	if b.backend.Attachments == nil {
		return zero, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	uploads, err := b.uploads.claim(b.scope.ThreadID, ids)
	if err != nil {
		return zero, err
	}
	paths := make([]string, len(uploads))
	for i, up := range uploads {
		paths[i] = up.Path
	}
	result, err := attachment.ImportForCommand(ctx, *b.backend.Attachments, b.backend.Store.Receipts().GetByCommandID, commandID, paths, dispatch)
	for _, up := range uploads {
		if err != nil {
			b.uploads.prepare(up.ID, up)
		} else {
			up.remove()
		}
	}
	return result, err
}
