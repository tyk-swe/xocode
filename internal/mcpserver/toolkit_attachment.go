package mcpserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerAttachmentTools() {
	addThreadTool(b, "xo_attachment_prepare_upload", (*toolkitBuilder).handleAttachmentPrepareUpload, alwaysEnabled, writeAnnotations(false),
		"POST exact bytes to uploadUrl before expiresAt (Unix milliseconds). Pass attachmentId in attachmentIds on xo_thread_send_attachments or xo_thread_launch.")
	addThreadTool(b, "xo_attachment_discard", (*toolkitBuilder).handleAttachmentDiscard, alwaysEnabled, writeAnnotations(true),
		"Discard a pending upload (not a sent attachment).")
	addThreadTool(b, "xo_thread_send_attachments", (*toolkitBuilder).handleThreadSendAttachments, alwaysEnabled, openWorldAnnotations(false, true),
		"Send uploaded files using attachmentIds or typed attachments. The returned run may still be queued. Check xo_thread_wait before treating it as finished.")
}

type uploadInfo struct {
	Type      domain.AttachmentKind `json:"type,omitempty"`
	Name      string                `json:"name"`
	MimeType  string                `json:"mimeType,omitempty"`
	SizeBytes int64                 `json:"sizeBytes,omitempty" jsonschema:"Expected file length in bytes."`
}

type prepareUploadInput struct {
	Upload struct {
		uploadInfo
		MediaType string `json:"mediaType,omitempty"`
	} `json:"upload"`
}

type uploadReference struct {
	ID string `json:"id" jsonschema:"The attachmentId returned by xo_attachment_prepare_upload."`
	uploadInfo
}

type messageUploads struct {
	AttachmentIDs []string          `json:"attachmentIds,omitempty" jsonschema:"IDs of completed uploads from this thread."`
	Attachments   []uploadReference `json:"attachments,omitempty" jsonschema:"Alternatively include each upload ID with the original file metadata."`
}

func (u messageUploads) ids() ([]string, error) {
	if len(u.Attachments) == 0 {
		return u.AttachmentIDs, nil
	}
	if len(u.AttachmentIDs) > 0 {
		return nil, fail(ErrCodeInvalidRequest, "use attachmentIds or attachments, not both")
	}
	seen := make(map[string]bool, len(u.Attachments))
	ids := make([]string, len(u.Attachments))
	for i, item := range u.Attachments {
		if seen[item.ID] {
			return nil, fail(ErrCodeInvalidRequest, "each upload may be sent only once")
		}
		ids[i] = item.ID
		seen[item.ID] = true
	}
	return ids, nil
}

func (info uploadInfo) matches(file domain.ChatAttachment) bool {
	if info.Type != "" && info.Type != file.Kind || info.SizeBytes > 0 && info.SizeBytes != file.Size {
		return false
	}
	return file.Kind != domain.AttachmentKindImage || info.MimeType == "" || strings.EqualFold(info.MimeType, file.MimeType)
}

func (b *toolkitBuilder) handleAttachmentPrepareUpload(_ context.Context, input prepareUploadInput) (any, error) {
	name := strings.TrimSpace(input.Upload.Name)
	if name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\") {
		return nil, fail(ErrCodeInvalidRequest, "upload.name must be a file name without directories")
	}
	if b.backend.Attachments == nil {
		return nil, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	metadata := input.Upload.uploadInfo
	metadata.Name = name
	metadata.MimeType = cmp.Or(metadata.MimeType, input.Upload.MediaType)
	if metadata.Type == domain.AttachmentKindImage && metadata.SizeBytes > domain.MaxImageAttachmentBytes {
		return nil, fail(ErrCodeInvalidRequest, "image exceeds the image size limit")
	}
	token := rand.Text()
	expiresAt := b.uploads.now().Add(10 * time.Minute)
	baseURL, ok := b.uploads.prepare(token, pendingUpload{
		ID:         token,
		Owner:      b.scope.ThreadID,
		SessionID:  b.scope.SessionID,
		uploadInfo: metadata,
		ExpiresAt:  expiresAt,
	})
	if !ok {
		return nil, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	rel := "/attachments/upload/" + token
	return map[string]any{
		"attachmentId": token,
		"uploadUrl":    baseURL + rel,
		"relativeUrl":  rel,
		"expiresAt":    expiresAt.UnixMilli(),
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
	ThreadID string `json:"threadId,omitempty"`
	Message  string `json:"message,omitempty"`
	messageUploads
}

func (b *toolkitBuilder) handleThreadSendAttachments(ctx context.Context, input sendAttachmentsInput) (any, error) {
	tid, err := b.targetThreadID(input.ThreadID)
	if err != nil {
		return nil, err
	}
	if len(input.AttachmentIDs)+len(input.Attachments) == 0 {
		return nil, fail(ErrCodeInvalidRequest, "attach at least one upload with attachmentIds or attachments")
	}
	ceiling, err := b.callerCeiling(ctx, tid)
	if err != nil {
		return nil, err
	}
	base := domain.NewBaseCommand(tid, domain.CmdMessageDispatch)
	return withUploads(ctx, b, base.CommandID, input.messageUploads, func(files []domain.ChatAttachment) (map[string]any, error) {
		res, err := b.backend.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand: base, MessageID: domain.NewMessageID(), Text: input.Message, Attachments: files,
			DispatchMode: domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
			CreatedBy:    domain.ActorAgent, CreationSource: domain.CreationSourceProvider, SenderThreadID: optionalString(b.scope.ThreadID), PermissionCeiling: ceiling,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"threadId": tid, "messageId": res.MessageID, "runId": res.RunID, "taskId": res.TaskID, "status": b.runStatus(ctx, tid, res.RunID), "link": formatThreadLink(tid)}, nil
	})
}

func withUploads[T any](ctx context.Context, b *toolkitBuilder, commandID domain.CommandID, pending messageUploads, dispatch func([]domain.ChatAttachment) (T, error)) (T, error) {
	var zero T
	ids, err := pending.ids()
	if err != nil {
		return zero, err
	}
	if len(ids) == 0 {
		return dispatch(nil)
	}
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
	result, err := attachment.ImportForCommand(ctx, *b.backend.Attachments, b.backend.Store.Receipts().GetByCommandID, commandID, paths, func(files []domain.ChatAttachment) (T, error) {
		for i, file := range files {
			up := uploads[i]
			if !up.matches(file) {
				return zero, failf(ErrCodeInvalidRequest, "file %q does not match the prepared upload", up.Name)
			}
			if len(pending.Attachments) > 0 {
				ref := pending.Attachments[i]
				if ref.Name != up.Name || !ref.matches(file) || up.MimeType != "" && ref.MimeType != "" && !strings.EqualFold(up.MimeType, ref.MimeType) {
					return zero, failf(ErrCodeInvalidRequest, "attachment %d does not match the uploaded file", i+1)
				}
			}
		}
		return dispatch(files)
	})
	for _, up := range uploads {
		if err != nil {
			b.uploads.restore(up)
		} else {
			up.remove()
		}
	}
	return result, err
}
