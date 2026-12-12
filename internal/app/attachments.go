package app

import (
	"context"
	"errors"
	"time"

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
	if len(paths) > 0 {
		defer a.attachments.BeginImport()()
	}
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
	_, mayApply, err := a.store.Receipts().GetByCommandID(checkCtx, commandID)
	if err != nil || mayApply {
		return result, errors.Join(failure, err)
	}
	return result, errors.Join(failure, a.attachments.Remove(domain.AttachmentIDsOf(attachments)...))
}
