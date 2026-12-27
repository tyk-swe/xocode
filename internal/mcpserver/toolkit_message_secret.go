package mcpserver

import (
	"context"
	"strings"
	"sync"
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
	addTypedTool(b, sendTool, hasThreadScope, (*toolkitBuilder).handleSendToUser)
	b.tools[len(b.tools)-1].threadOnly = true
	addThreadTool(b, "request_secret", (*toolkitBuilder).handleRequestSecret, alwaysEnabled, openWorldAnnotations(false, false),
		"Ask the user for a secret (token, password, PIN) via a masked prompt card. delivery: secretRef (default) or file (owner-only 0600 file deleted after 24h).")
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
	if _, err := b.backend.Engine.Runs.SendToUser(ctx, b.scope.ThreadID, input.Message); err != nil {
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
	TimeoutMs       int                         `json:"timeoutMs,omitempty"`
	ClientRequestID string                      `json:"clientRequestId,omitempty"`
}

type secretResult struct {
	Status    orchestrator.SecretResponseStatus `json:"status"`
	Note      string                            `json:"note,omitempty"`
	Files     map[string]string                 `json:"files,omitempty"`
	File      string                            `json:"file,omitempty"`
	SecretRef domain.SecretRef                  `json:"secretRef,omitempty"`
}

type secretRequest struct {
	done   chan struct{}
	result secretResult
	err    error
}

type secretRequests struct {
	mu       sync.Mutex
	requests map[string]*secretRequest
}

func (r *secretRequests) once(ctx context.Context, id string, ask func() (secretResult, error)) (secretResult, error) {
	r.mu.Lock()
	if previous, ok := r.requests[id]; ok {
		r.mu.Unlock()
		select {
		case <-previous.done:
			return previous.result, previous.err
		case <-ctx.Done():
			return secretResult{}, ctx.Err()
		}
	}
	request := &secretRequest{done: make(chan struct{})}
	r.requests[id] = request
	r.mu.Unlock()
	request.result, request.err = ask()
	close(request.done)
	return request.result, request.err
}

func (r *secretRequests) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.requests, id)
}

func (b *toolkitBuilder) handleRequestSecret(ctx context.Context, input requestSecretInput) (secretResult, error) {
	if err := requireThreadScope(b.scope, "request_secret"); err != nil {
		return secretResult{}, err
	}
	if b.backend.Secrets == nil {
		return secretResult{}, fail(ErrCodeCapabilityDenied, "secret store is unavailable")
	}
	delivery := strings.TrimSpace(input.Delivery)
	if delivery == "" {
		delivery = "secretRef"
	}
	if delivery != "secretRef" && delivery != "file" {
		return secretResult{}, fail(ErrCodeInvalidRequest, "delivery must be secretRef or file")
	}
	if strings.TrimSpace(input.Label) == "" || strings.TrimSpace(input.Reason) == "" {
		return secretResult{}, fail(ErrCodeInvalidRequest, "label and reason are required")
	}
	names := make(map[string]bool, len(input.Fields))
	for _, field := range input.Fields {
		name := strings.TrimSpace(field.Name)
		if name == "" || name != field.Name || names[name] || strings.TrimSpace(field.Label) == "" {
			return secretResult{}, fail(ErrCodeInvalidRequest, "provide a unique field name and a nonempty label for each field")
		}
		names[name] = true
	}
	if len(input.Fields) > 0 {
		delivery = "file"
	}
	ask := func() (secretResult, error) { return b.askSecret(ctx, input, delivery) }
	if id := strings.TrimSpace(input.ClientRequestID); id != "" {
		return b.scope.secrets.once(ctx, id, ask)
	}
	return ask()
}

func (b *toolkitBuilder) askSecret(ctx context.Context, input requestSecretInput, delivery string) (secretResult, error) {
	timeout := time.Duration(clampPositiveInt(input.TimeoutMs, 600000, 3600000)) * time.Millisecond
	requestID, resp, err := b.backend.Engine.Runtime.RequestSecret(ctx, b.scope.ThreadID, domain.SecretRequestSpec{
		Label:       input.Label,
		Reason:      input.Reason,
		URL:         input.URL,
		Placeholder: input.Placeholder,
		Delivery:    delivery,
		Fields:      input.Fields,
	}, timeout)
	if err != nil {
		if requestID == "" && input.ClientRequestID != "" {
			b.scope.secrets.forget(strings.TrimSpace(input.ClientRequestID))
		}
		return secretResult{}, mapOrchestratorError(err)
	}
	if resp.Status != orchestrator.SecretStatusSaved {
		return secretResult{Status: resp.Status, Note: resp.Note}, nil
	}
	if len(resp.Values) > 0 {
		files, err := b.backend.Secrets.WriteTempFiles(ctx, resp.Values)
		if err != nil {
			return secretResult{}, fail(ErrCodeOrchestrationError, err.Error())
		}
		return secretResult{Status: resp.Status, Files: files}, nil
	}
	if delivery == "file" {
		path, err := b.backend.Secrets.WriteTempFile(ctx, resp.Value)
		if err != nil {
			return secretResult{}, fail(ErrCodeOrchestrationError, err.Error())
		}
		return secretResult{Status: resp.Status, File: path}, nil
	}
	ref, err := b.backend.Secrets.Put(ctx, resp.Value)
	if err != nil {
		return secretResult{}, fail(ErrCodeOrchestrationError, err.Error())
	}
	return secretResult{Status: resp.Status, SecretRef: ref}, nil
}
