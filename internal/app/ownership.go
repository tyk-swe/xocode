package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

var ErrHomeInUse = errors.New("another xocode process is using this home")

func claimDatabase(dbPath string) (*flock.Flock, error) {
	lock := flock.New(dbPath + ".lock")
	held, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", lock.Path(), err)
	}
	if !held {
		return nil, fmt.Errorf("%w: %s is locked, close that process or pass a different --home", ErrHomeInUse, lock.Path())
	}
	return lock, nil
}

func startEngine(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	sharedRead bool,
) (*flock.Flock, orchestrator.RecoverySummary, error) {
	lock, err := claimDatabase(st.Path())
	if sharedRead && errors.Is(err, ErrHomeInUse) {
		return nil, orchestrator.RecoverySummary{}, nil
	}
	if err != nil {
		return nil, orchestrator.RecoverySummary{}, err
	}
	if err := st.Relay().Reset(ctx, ErrRelayOwnerGone.Error()); err != nil {
		return nil, orchestrator.RecoverySummary{}, errors.Join(err, lock.Unlock())
	}
	if sharedRead {
		summary, err := eng.RecoverOnStartup(ctx)
		return nil, summary, errors.Join(err, lock.Unlock())
	}
	summary, err := eng.Start(ctx)
	if err != nil {
		return nil, summary, errors.Join(err, lock.Unlock())
	}
	return lock, summary, nil
}
