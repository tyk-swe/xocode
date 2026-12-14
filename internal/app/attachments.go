package app

import (
	"context"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/domain"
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
	return attachment.ImportForCommand(ctx, a.attachments, a.store.Receipts().GetByCommandID, commandID, paths, dispatch)
}
