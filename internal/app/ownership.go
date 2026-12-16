package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

type homeAccess struct{ release func() error }

func openHome(ctx context.Context, cfg config.Config) (*store.Store, homeAccess, error) {
	dbPath := cfg.EffectiveDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, homeAccess{}, fmt.Errorf("create %s: %w", filepath.Dir(dbPath), err)
	}
	if err := store.KeepPrivate(cfg.HomeDir); err != nil {
		return nil, homeAccess{}, err
	}
	lock, err := claimDatabase(ctx, dbPath)
	if err != nil {
		return nil, homeAccess{}, err
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, homeAccess{}, errors.Join(fmt.Errorf("open store: %w", err), lock.Unlock())
	}
	return st, homeAccess{release: lock.Unlock}, nil
}

func startEngine(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
	serveOwned func() error,
) (orchestrator.RecoverySummary, error) {
	if err := settleLeftovers(ctx, st, workflows); err != nil {
		return orchestrator.RecoverySummary{}, err
	}
	if err := serveOwned(); err != nil {
		return orchestrator.RecoverySummary{}, err
	}
	return eng.Start(ctx)
}

func settleLeftovers(ctx context.Context, st *store.Store, workflows *workflow.Runner) error {
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		return scheduler.SettleInterruptedRuns(ctx, tx.ScheduledTasks(), tx.Receipts(), tx.Projections(), time.Now().UTC())
	}); err != nil {
		return err
	}
	return workflows.RecoverOnStartup(ctx)
}
