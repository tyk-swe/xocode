package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/tyk-swe/xocode/internal/store"
)

func CompactDatabaseOffline(ctx context.Context, dbPath string, opts store.CompactOptions) (store.CompactResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gate := databaseGate(dbPath)
	held, err := gate.TryLock()
	if err != nil {
		return store.CompactResult{}, fmt.Errorf("lock %s: %w", gate.Path(), err)
	}
	if !held {
		return store.CompactResult{}, fmt.Errorf("%w: %s is locked, stop the running xocode server before running offline compaction", ErrHomeInUse, gate.Path())
	}
	lock, err := lockDatabase(dbPath)
	if err != nil {
		return store.CompactResult{}, errors.Join(err, gate.Unlock())
	}
	if err := gate.Unlock(); err != nil {
		return store.CompactResult{}, errors.Join(err, lock.Unlock())
	}
	defer func() { _ = lock.Unlock() }()

	return store.CompactOffline(ctx, dbPath, opts)
}
