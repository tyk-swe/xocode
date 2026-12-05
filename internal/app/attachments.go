package app

import (
	"context"
	"errors"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func (a *App) queuedAttachments(ctx context.Context, threadID domain.ThreadID, runID domain.RunID) ([]domain.ChatAttachment, error) {
	proj, err := a.loadThreadProjection(ctx, threadID)
	if err != nil {
		return nil, err
	}
	for _, run := range proj.Runs {
		if run.ID != runID {
			continue
		}
		for _, message := range proj.Messages {
			if message.ID == run.UserMessageID {
				return message.Attachments, nil
			}
		}
	}
	return nil, nil
}

func Attaching[T any](
	ctx context.Context,
	a *App,
	commandID domain.CommandID,
	paths []string,
	dispatch func([]domain.ChatAttachment) (T, error),
) (T, error) {
	var none T
	attachments, err := a.attachments.Import(paths)
	if err != nil {
		return none, err
	}
	result, failure := dispatch(attachments)
	if failure == nil {
		return result, nil
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	mayApply, err := a.commandMayApply(checkCtx, commandID)
	if err != nil || mayApply {
		return result, errors.Join(failure, err)
	}
	return result, errors.Join(failure, a.attachments.Remove(domain.AttachmentIDsOf(attachments)...))
}

func (a *App) commandMayApply(ctx context.Context, commandID domain.CommandID) (bool, error) {
	request, relayed, err := a.store.Relay().Get(ctx, commandID)
	if err != nil {
		return true, err
	}
	if relayed && request.Status != store.RelayRejected && request.Status != store.RelayExpired {
		return true, nil
	}
	_, applied, err := a.store.Receipts().GetByCommandID(ctx, commandID)
	return applied || err != nil, err
}
