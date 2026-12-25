package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/tyk-swe/xocode/internal/provider"
)

type textTurn struct {
	reply string
	turn  TurnObject
}

func (a *Adapter) GenerateText(ctx context.Context, req provider.TextRequest) (string, error) {
	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return "", fmt.Errorf("codex text generation: resolve env: %w", err)
	}
	client, err := StartClient(ctx, LaunchOptions{
		Binary:    a.cfg.Binary,
		Args:      a.cfg.Args,
		ExtraArgs: a.cfg.ExtraArgs,
		CWD:       os.TempDir(),
		Env:       provider.WithLocalNoProxy(resolvedEnv),
	}, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	finished := make(chan textTurn, 1)
	var reply string
	client.HandleServerNotification("item/completed", func(params json.RawMessage) {
		var n ItemNotification
		if json.Unmarshal(params, &n) == nil && n.Item.Type == "agentMessage" {
			reply = n.Item.Text
		}
	})
	client.HandleServerNotification("turn/completed", func(params json.RawMessage) {
		var n TurnCompletedNotification
		_ = json.Unmarshal(params, &n)
		select {
		case finished <- textTurn{reply: reply, turn: n.Turn}:
		default:
		}
	})
	if _, err := client.Initialize(ctx); err != nil {
		return "", err
	}

	model := provider.NormalizeModelSlug(req.Model)
	var thread ThreadStartResult
	if err := client.Request(ctx, "thread/start", ThreadStartParams{
		Model:          model,
		CWD:            os.TempDir(),
		ApprovalPolicy: "never",
		Sandbox:        "read-only",
		Ephemeral:      new(true),
	}, &thread); err != nil {
		return "", wrapRPCError(err)
	}
	if err := client.Request(ctx, "turn/start", TurnStartParams{
		ThreadID: thread.Thread.ID,
		Input:    []UserInputItem{{Type: "text", Text: req.Prompt}},
		Model:    model,
	}, nil); err != nil {
		return "", wrapRPCError(err)
	}

	select {
	case finished := <-finished:
		if finished.turn.Error != nil {
			return "", fmt.Errorf("codex text generation: %s", finished.turn.Error.Message)
		}
		if finished.turn.Status != "completed" {
			return "", fmt.Errorf("codex text generation: the turn ended %s", finished.turn.Status)
		}
		return finished.reply, nil
	case <-client.Done():
		return "", errors.Join(errors.New("codex app-server exited before replying"), client.ExitError())
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
