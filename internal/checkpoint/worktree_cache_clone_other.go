//go:build !darwin && !linux

package checkpoint

import (
	"context"
	"errors"
)

func cloneDirCoW(ctx context.Context, _, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmtCloneUnsupported(errors.New("copy-on-write cloning is not supported on this platform"))
}

func lstatIndexEntry(_ string) (indexFileStat, error) {
	return indexFileStat{}, fmtCloneUnsupported(errors.New("index stat rewriting is not supported on this platform"))
}
