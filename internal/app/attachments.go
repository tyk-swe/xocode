package app

import (
	"context"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/domain"
)

func Attaching[T any](
	ctx context.Context,
	a *App,
	commandID domain.CommandID,
	paths []string,
	dispatch func([]domain.ChatAttachment) (T, error),
) (T, error) {
	return attachment.ImportForCommand(ctx, a.attachments, a.store.Receipts().GetByCommandID, commandID, paths, dispatch)
}
