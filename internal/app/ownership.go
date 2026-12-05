package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

var ErrHomeInUse = errors.New("another xocode process is using this home")

const gateRetryDelay = time.Millisecond

func databaseGate(dbPath string) *flock.Flock {
	return flock.New(dbPath + ".gate")
}

func lockDatabase(dbPath string) (*flock.Flock, error) {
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

type homeAccess struct {
	owner    *flock.Flock
	borrowed func() error
}

func (h homeAccess) exclusive() bool {
	return h.owner != nil || h.borrowed != nil
}

func (h homeAccess) release() error {
	if h.owner != nil {
		return h.owner.Unlock()
	}
	if h.borrowed != nil {
		return h.borrowed()
	}
	return nil
}

func openHome(ctx context.Context, dbPath string, sharedRead bool) (*store.Store, homeAccess, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, homeAccess{}, fmt.Errorf("create %s: %w", filepath.Dir(dbPath), err)
	}
	access, err := enterHome(ctx, dbPath, sharedRead)
	if err != nil {
		return nil, homeAccess{}, err
	}
	open := store.OpenCurrent
	if access.exclusive() {
		open = store.Open
	}
	st, err := open(ctx, dbPath)
	if err != nil {
		return nil, homeAccess{}, errors.Join(fmt.Errorf("open store: %w", err), access.release())
	}
	return st, access, nil
}

func enterHome(ctx context.Context, dbPath string, sharedRead bool) (homeAccess, error) {
	if !sharedRead {
		lock, err := claimDatabase(ctx, dbPath)
		return homeAccess{owner: lock}, err
	}
	release, unowned, err := borrowDatabase(dbPath)
	if err != nil || !unowned {
		return homeAccess{}, err
	}
	return homeAccess{borrowed: release}, nil
}

func startEngine(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
	access homeAccess,
	serveOwned func() error,
) (orchestrator.RecoverySummary, error) {
	if access.owner == nil {
		return recoverUnownedHome(ctx, eng, st, workflows, access)
	}
	if err := settleLeftovers(ctx, st, workflows); err != nil {
		return orchestrator.RecoverySummary{}, err
	}
	if err := serveOwned(); err != nil {
		return orchestrator.RecoverySummary{}, err
	}
	return eng.Start(ctx)
}

func recoverUnownedHome(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
	access homeAccess,
) (orchestrator.RecoverySummary, error) {
	if access.borrowed == nil {
		return orchestrator.RecoverySummary{}, nil
	}
	if err := settleLeftovers(ctx, st, workflows); err != nil {
		return orchestrator.RecoverySummary{}, errors.Join(err, access.release())
	}
	summary, err := eng.RecoverOnStartup(ctx)
	return summary, errors.Join(err, access.release())
}

func settleLeftovers(ctx context.Context, st *store.Store, workflows *workflow.Runner) error {
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		return tx.Relay().Reset(ctx, ErrRelayOwnerGone.Error())
	}); err != nil {
		return err
	}
	return workflows.RecoverOnStartup(ctx)
}
