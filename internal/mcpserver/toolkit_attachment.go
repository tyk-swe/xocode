package mcpserver

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
)

func (b *toolkitBuilder) registerAttachmentTools() {
	addTypedTool(b, &mcp.Tool{
		Name:        "xo_attachment_prepare_upload",
		Description: "Get an upload URL. POST the file's exact bytes to uploadUrl, then send via xo_thread_send_attachments with the returned attachmentId.",
		Annotations: writeAnnotations(false),
	}, true, b.handleAttachmentPrepareUpload)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_attachment_discard",
		Description: "Discard a pending upload (not a sent attachment).",
		Annotations: writeAnnotations(true),
	}, true, b.handleAttachmentDiscard)

	addTypedTool(b, &mcp.Tool{
		Name:        "xo_thread_send_attachments",
		Description: "Send uploaded attachments as a new message to a thread. Target modes cannot exceed yours.",
		Annotations: openWorldAnnotations(false, true),
	}, true, b.handleThreadSendAttachments)
}

type prepareUploadInput struct {
	Upload struct {
		Name      string `json:"name"`
		MediaType string `json:"mediaType,omitempty"`
	} `json:"upload"`
}

func (b *toolkitBuilder) handleAttachmentPrepareUpload(_ context.Context, input prepareUploadInput) (any, error) {
	if b.backend.RegisterUpload == nil || b.backend.UploadBaseURL == nil {
		return nil, fail(ErrCodeCapabilityDenied, "attachment uploads are unavailable")
	}
	token := rand.Text()
	b.backend.RegisterUpload(token, pendingUpload{
		ID:        token,
		Name:      input.Upload.Name,
		MediaType: input.Upload.MediaType,
	})
	rel := "/attachments/upload/" + token
	return map[string]any{
		"attachmentId": token,
		"uploadUrl":    b.backend.UploadBaseURL() + rel,
		"relativeUrl":  rel,
	}, nil
}

type discardUploadInput struct {
	AttachmentID string `json:"attachmentId"`
}

func (b *toolkitBuilder) handleAttachmentDiscard(_ context.Context, input discardUploadInput) (map[string]any, error) {
	if b.backend.DiscardUpload != nil {
		b.backend.DiscardUpload(input.AttachmentID)
	}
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
	if b.scope.ThreadID != "" {
		caller, err := b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return nil, err
		}
		target, err := b.projection(ctx, tid)
		if err != nil {
			return nil, err
		}
		if err := assertModeCeiling(caller.Thread, target.Thread.RuntimeMode, target.Thread.InteractionMode); err != nil {
			return nil, err
		}
	}
	var attachments []domain.ChatAttachment
	for _, id := range input.AttachmentIDs {
		if b.backend.ConsumeUpload == nil {
			return nil, fail(ErrCodeCapabilityDenied, "attachment store unavailable")
		}
		up, ok := b.backend.ConsumeUpload(id)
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
	res, err := b.backend.Engine.SendMessage(ctx, domain.MessageDispatchCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.NewCommandID(),
			ThreadID:  tid,
			Type:      domain.CmdMessageDispatch,
		},
		MessageID:      domain.NewMessageID(),
		Text:           input.Message,
		Attachments:    attachments,
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchQueueAfterActive},
		CreatedBy:      domain.ActorAgent,
		CreationSource: domain.CreationSourceProvider,
	})
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	return map[string]any{"threadId": tid, "messageId": res.MessageID, "runId": res.RunID}, nil
}
