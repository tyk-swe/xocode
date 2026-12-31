package acp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

func (a *Adapter) GenerateText(ctx context.Context, req provider.TextRequest) (string, error) {
	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return "", fmt.Errorf("acp text generation: resolve env: %w", err)
	}
	cwd := cmp.Or(strings.TrimSpace(a.cfg.Workdir), os.TempDir())
	tr, err := SpawnTransport(ctx, ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     resolvedEnv,
	})
	if err != nil {
		return "", fmt.Errorf("acp text generation: launch %q: %w", a.cfg.Command, err)
	}

	var mu sync.Mutex
	var reply strings.Builder
	var finalMessage string
	var activeSessionID string
	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "0.1.0"},
		OnSessionUpdate: func(notif SessionNotification, upd *SessionUpdateEnvelope) {
			if upd == nil {
				return
			}
			mu.Lock()
			sid := activeSessionID
			if notif.SessionID != "" && sid != "" && notif.SessionID != sid {
				mu.Unlock()
				return
			}
			switch upd.SessionUpdate {
			case "agent_message_chunk":
				if chunk := upd.DisplayText(); chunk != "" {
					reply.WriteString(chunk)
				}
			case "agent_message":
				if text := upd.DisplayText(); text != "" {
					finalMessage = text
				}
			}
			mu.Unlock()
		},
		OnPermission: func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, *RPCError) {
			return CancelledPermissionResponse(), nil
		},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	if _, err := a.handshake(ctx, client); err != nil {
		return "", fmt.Errorf("acp text generation: %w", err)
	}
	caps := client.AgentCapabilities()

	sessResp, err := client.NewSession(ctx, cwd, nil)
	if err != nil {
		return "", fmt.Errorf("acp text generation: %w", err)
	}
	mu.Lock()
	activeSessionID = sessResp.SessionID
	mu.Unlock()
	defer func() {
		if caps.SessionCapabilities == nil || sessResp.SessionID == "" {
			return
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer closeCancel()
		if caps.SessionCapabilities.Delete != nil {
			_ = tr.Call(closeCtx, MethodSessionDelete, map[string]string{"sessionId": sessResp.SessionID}, nil)
		} else if caps.SessionCapabilities.Close != nil {
			_ = tr.Call(closeCtx, MethodSessionClose, map[string]string{"sessionId": sessResp.SessionID}, nil)
		}
	}()

	if err := a.profile().applyTextGenerationMode(ctx, client, sessResp.SessionID); err != nil {
		return "", fmt.Errorf("acp text generation: %w", err)
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		_, _ = client.SetModel(ctx, sessResp.SessionID, model)
	}

	promptResp, err := client.Prompt(ctx, sessResp.SessionID, []ContentBlock{{Type: "text", Text: req.Prompt}})
	if err != nil {
		return "", fmt.Errorf("acp text generation: %w", err)
	}
	if promptResp != nil {
		switch promptResp.StopReason {
		case StopReasonCancelled:
			return "", errors.New("acp text generation: cancelled")
		case StopReasonRefusal:
			return "", errors.New("acp text generation: agent refused request")
		}
	}

	mu.Lock()
	text := cmp.Or(finalMessage, reply.String())
	mu.Unlock()
	return text, nil
}
