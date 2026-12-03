package mcpserver

import (
	"context"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func (b *toolkitBuilder) registerMessageSecretTools() {
	sendTool := &mcp.Tool{
		Name:        "send_to_user",
		Description: "Show the user a Markdown message in this thread, exactly as written, before your turn ends. Use it for content the user must read in full mid-turn. Don't repeat it in your reply.",
		Annotations: readOnlyAnnotations(),
		Meta:        mcp.Meta{"anthropic/alwaysLoad": true},
	}
	addTypedTool(b, sendTool, b.scope.ThreadID != "", b.handleSendToUser)

	addTypedTool(b, &mcp.Tool{
		Name:        "request_secret",
		Description: "Ask the user for a secret (token, password, PIN) via a masked prompt card. delivery: secretRef (default) or file (owner-only 0600 file deleted after 24h).",
		Annotations: openWorldAnnotations(false, false),
	}, b.scope.ThreadID != "", b.handleRequestSecret)
}

type sendToUserInput struct {
	Message string `json:"message" jsonschema:"Markdown, shown verbatim."`
}

type sendToUserOutput struct {
	SentMessage string `json:"sentMessage"`
	Message     string `json:"message"`
}

func (b *toolkitBuilder) handleSendToUser(ctx context.Context, input sendToUserInput) (sendToUserOutput, error) {
	if err := requireThreadScope(b.scope, "send_to_user"); err != nil {
		return sendToUserOutput{}, err
	}
	if _, err := b.backend.Engine.SendToUser(ctx, b.scope.ThreadID, input.Message); err != nil {
		return sendToUserOutput{}, mapOrchestratorError(err)
	}
	return sendToUserOutput{SentMessage: input.Message, Message: input.Message}, nil
}

type requestSecretInput struct {
	Label           string                      `json:"label"`
	Reason          string                      `json:"reason"`
	URL             string                      `json:"url,omitempty"`
	Placeholder     string                      `json:"placeholder,omitempty"`
	Delivery        string                      `json:"delivery,omitempty"`
	Fields          []domain.SecretRequestField `json:"fields,omitempty"`
	Value           string                      `json:"value,omitempty"`
	TimeoutMs       int                         `json:"timeoutMs,omitempty"`
	ClientRequestID string                      `json:"clientRequestId,omitempty"`
}

func (b *toolkitBuilder) handleRequestSecret(ctx context.Context, input requestSecretInput) (any, error) {
	if err := requireThreadScope(b.scope, "request_secret"); err != nil {
		return nil, err
	}
	if b.backend.Secrets == nil {
		return nil, fail(ErrCodeCapabilityDenied, "secret store is unavailable")
	}
	delivery := strings.TrimSpace(input.Delivery)
	if delivery == "" {
		delivery = "secretRef"
	}
	if delivery != "secretRef" && delivery != "file" {
		return nil, fail(ErrCodeInvalidRequest, "delivery must be secretRef or file")
	}
	if input.Value != "" {
		if delivery == "file" {
			path, err := b.backend.Secrets.WriteTempFile(input.Value)
			if err != nil {
				return nil, fail(ErrCodeOrchestrationError, err.Error())
			}
			return map[string]any{"status": "saved", "file": path}, nil
		}
		ref, err := b.backend.Secrets.Put(input.Value)
		if err != nil {
			return nil, fail(ErrCodeOrchestrationError, err.Error())
		}
		return map[string]any{"status": "saved", "secretRef": ref}, nil
	}
	if strings.TrimSpace(input.Label) == "" || strings.TrimSpace(input.Reason) == "" {
		return nil, fail(ErrCodeInvalidRequest, "label and reason are required")
	}
	timeout := time.Duration(clampPositiveInt(input.TimeoutMs, 600000, 3600000)) * time.Millisecond
	_, resp, err := b.backend.Engine.RequestSecret(ctx, b.scope.ThreadID, domain.SecretRequestSpec{
		Label:       input.Label,
		Reason:      input.Reason,
		URL:         input.URL,
		Placeholder: input.Placeholder,
		Delivery:    delivery,
		Fields:      input.Fields,
	}, timeout)
	if err != nil {
		return nil, mapOrchestratorError(err)
	}
	if resp.Status != orchestrator.SecretStatusSaved {
		return map[string]any{"status": string(resp.Status), "note": resp.Note}, nil
	}
	if len(resp.Values) > 0 {
		files, err := b.backend.Secrets.WriteTempFiles(resp.Values)
		if err != nil {
			return nil, fail(ErrCodeOrchestrationError, err.Error())
		}
		return map[string]any{"status": "saved", "files": files}, nil
	}
	if delivery == "file" {
		path, err := b.backend.Secrets.WriteTempFile(resp.Value)
		if err != nil {
			return nil, fail(ErrCodeOrchestrationError, err.Error())
		}
		return map[string]any{"status": "saved", "file": path}, nil
	}
	ref, err := b.backend.Secrets.Put(resp.Value)
	if err != nil {
		return nil, fail(ErrCodeOrchestrationError, err.Error())
	}
	return map[string]any{"status": "saved", "secretRef": ref}, nil
}
