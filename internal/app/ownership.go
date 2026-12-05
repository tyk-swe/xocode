package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

var ErrHomeInUse = errors.New("another xocode process is using this home")

const gateRetryDelay = time.Millisecond

func databaseGate(dbPath string) *flock.Flock {
	return flock.New(dbPath + config.DBGateSuffix)
}

func lockDatabase(dbPath string) (*flock.Flock, error) {
	lock := flock.New(dbPath + config.DBLockSuffix)
	held, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", lock.Path(), err)
	}
	if !held {
		return nil, fmt.Errorf("%w: %s is locked, close that process or pass a different --home", ErrHomeInUse, lock.Path())
	}
	return lock, nil
}

func claimDatabase(ctx context.Context, dbPath string) (*flock.Flock, error) {
	gate := databaseGate(dbPath)
	if _, err := gate.TryLockContext(ctx, gateRetryDelay); err != nil {
		return nil, fmt.Errorf("lock %s: %w", gate.Path(), err)
	}
	lock, err := lockDatabase(dbPath)
	if err != nil {
		return nil, errors.Join(err, gate.Unlock())
	}
	if err := gate.Unlock(); err != nil {
		return nil, errors.Join(err, lock.Unlock())
	}
	return lock, nil
}

func borrowDatabase(dbPath string) (release func() error, unowned bool, err error) {
	gate := databaseGate(dbPath)
	entered, err := gate.TryLock()
	if err != nil {
		return nil, false, fmt.Errorf("lock %s: %w", gate.Path(), err)
	}
	if !entered {
		return nil, false, nil
	}
	lock, err := lockDatabase(dbPath)
	if errors.Is(err, ErrHomeInUse) {
		return nil, false, gate.Unlock()
	}
	if err != nil {
		return nil, false, errors.Join(err, gate.Unlock())
	}
	return func() error { return errors.Join(lock.Unlock(), gate.Unlock()) }, true, nil
}

func startEngine(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
	sharedRead bool,
	serveOwned func() error,
) (*flock.Flock, orchestrator.RecoverySummary, error) {
	if sharedRead {
		summary, err := recoverUnownedHome(ctx, eng, st, workflows)
		return nil, summary, err
	}
	lock, err := claimDatabase(ctx, st.Path())
	if err != nil {
		return nil, orchestrator.RecoverySummary{}, err
	}
	if err := settleLeftovers(ctx, st, workflows); err != nil {
		return nil, orchestrator.RecoverySummary{}, errors.Join(err, lock.Unlock())
	}
	if err := serveOwned(); err != nil {
		return nil, orchestrator.RecoverySummary{}, errors.Join(err, lock.Unlock())
	}
	summary, err := eng.Start(ctx)
	if err != nil {
		return nil, summary, errors.Join(err, lock.Unlock())
	}
	return lock, summary, nil
}

func recoverUnownedHome(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
) (orchestrator.RecoverySummary, error) {
	release, unowned, err := borrowDatabase(st.Path())
	if err != nil || !unowned {
		return orchestrator.RecoverySummary{}, err
	}
	if err := settleLeftovers(ctx, st, workflows); err != nil {
		return orchestrator.RecoverySummary{}, errors.Join(err, release())
	}
	summary, err := eng.RecoverOnStartup(ctx)
	return summary, errors.Join(err, release())
}

func settleLeftovers(ctx context.Context, st *store.Store, workflows *workflow.Runner) error {
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		if err := tx.Relay().Reset(ctx, ErrRelayOwnerGone.Error()); err != nil {
			return err
		}
		return scheduler.SettleInterruptedRuns(ctx, tx.ScheduledTasks(), time.Now().UTC())
	}); err != nil {
		return err
	}
	return workflows.RecoverOnStartup(ctx)
}
