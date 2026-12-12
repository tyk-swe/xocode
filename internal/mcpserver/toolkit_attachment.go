package mcpserver

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerAttachmentTools() {
	addTool(b, "xo_attachment_prepare_upload", b.handleAttachmentPrepareUpload, true, writeAnnotations(false),
		"Get an upload URL. POST the file's exact bytes to uploadUrl, then send via xo_thread_send_attachments with the returned attachmentId.")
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
	token := rand.Text()
	baseURL, ok := b.uploads.prepare(token, pendingUpload{
		ID:        token,
		Name:      input.Upload.Name,
		MediaType: input.Upload.MediaType,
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
	b.uploads.discard(input.AttachmentID)
	return map[string]any{}, nil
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
	if b.backend.Attachments != nil {
		defer b.backend.Attachments.BeginImport()()
	}
	var attachments []domain.ChatAttachment
	for _, id := range input.AttachmentIDs {
		up, ok := b.uploads.consume(id)
		if !ok || up.Path == "" {
			return nil, failf(ErrCodeInvalidRequest, "attachment %q has not been uploaded", id)
		}
		if b.backend.Attachments != nil {
			importPath := up.Path
			var cleanupDir string
			if cleanName := filepath.Base(strings.TrimSpace(up.Name)); cleanName != "" && cleanName != "." && cleanName != string(filepath.Separator) {
				if tmpDir, err := os.MkdirTemp("", "xocode-att-*"); err == nil {
					namedPath := filepath.Join(tmpDir, cleanName)
					if err := os.Rename(up.Path, namedPath); err == nil {
						importPath = namedPath
						cleanupDir = tmpDir
					} else {
						_ = os.RemoveAll(tmpDir)
					}
				}
			}
			att, err := b.backend.Attachments.Import([]string{importPath})
			if cleanupDir != "" {
				_ = os.RemoveAll(cleanupDir)
			} else {
				_ = os.Remove(up.Path)
			}
			if err != nil {
				return nil, fail(ErrCodeOrchestrationError, fmt.Sprintf("import attachment: %v", err))
			}
			attachments = append(attachments, att...)
		}
	}
	res, err := b.backend.Engine.Runs.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand:       domain.NewBaseCommand(tid, domain.CmdMessageDispatch),
		MessageID:         domain.NewMessageID(),
		Text:              input.Message,
		Attachments:       attachments,
		DispatchMode:      domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
		CreatedBy:         domain.ActorAgent,
		CreationSource:    domain.CreationSourceProvider,
		PermissionCeiling: ceiling,
	})
	return map[string]any{"threadId": tid, "messageId": res.MessageID, "runId": res.RunID}, err
}
