package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

var ErrHomeInUse = errors.New("another xocode process is using this home")

const (
	gateRetryDelay          = time.Millisecond
	schemaUpgradeWait       = 3 * time.Second
	schemaUpgradeRetryDelay = 25 * time.Millisecond
)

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

type homeRole int

const (
	homeShared homeRole = iota
	homeBorrowed
	homeOwned
)

type homeAccess struct {
	role    homeRole
	release func() error
}

func newHomeAccess(role homeRole, release func() error) homeAccess {
	return homeAccess{role: role, release: sync.OnceValue(release)}
}

var sharedHome = newHomeAccess(homeShared, func() error { return nil })

func openHome(ctx context.Context, cfg config.Config, sharedRead bool) (*store.Store, homeAccess, error) {
	dbPath := cfg.EffectiveDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, homeAccess{}, fmt.Errorf("create %s: %w", filepath.Dir(dbPath), err)
	}
	if err := keepPrivate(cfg.HomeDir); err != nil {
		return nil, homeAccess{}, err
	}
	if sharedRead {
		return joinHome(ctx, dbPath)
	}
	lock, err := claimDatabase(ctx, dbPath)
	if err != nil {
		return nil, homeAccess{}, err
	}
	return openStore(ctx, dbPath, newHomeAccess(homeOwned, lock.Unlock))
}

func joinHome(ctx context.Context, dbPath string) (*store.Store, homeAccess, error) {
	deadline := time.Now().Add(schemaUpgradeWait)
	for {
		release, unowned, err := borrowDatabase(dbPath)
		if err != nil {
			return nil, homeAccess{}, err
		}
		if unowned {
			return openStore(ctx, dbPath, newHomeAccess(homeBorrowed, release))
		}
		st, err := store.OpenCurrent(ctx, dbPath)
		if err == nil {
			return st, sharedHome, nil
		}
		if !errors.Is(err, store.ErrSchemaOutdated) || time.Now().After(deadline) {
			return nil, homeAccess{}, fmt.Errorf("open store: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, homeAccess{}, fmt.Errorf("open store: %w", errors.Join(err, ctx.Err()))
		case <-time.After(schemaUpgradeRetryDelay):
		}
	}
}

func openStore(ctx context.Context, dbPath string, access homeAccess) (*store.Store, homeAccess, error) {
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, homeAccess{}, errors.Join(fmt.Errorf("open store: %w", err), access.release())
	}
	return st, access, nil
}

func keepPrivate(dir string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(dir, info.Mode().Perm()&0o700); err != nil && !errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("make %s private: %w", dir, err)
	}
	return nil
}

func startEngine(
	ctx context.Context,
	eng *orchestrator.Engine,
	st *store.Store,
	workflows *workflow.Runner,
	access homeAccess,
	serveOwned func() error,
) (orchestrator.RecoverySummary, error) {
	switch access.role {
	case homeOwned:
		if err := settleLeftovers(ctx, st, workflows); err != nil {
			return orchestrator.RecoverySummary{}, err
		}
		if err := serveOwned(); err != nil {
			return orchestrator.RecoverySummary{}, err
		}
		return eng.Start(ctx)
	case homeBorrowed:
		if err := settleLeftovers(ctx, st, workflows); err != nil {
			return orchestrator.RecoverySummary{}, errors.Join(err, access.release())
		}
		summary, err := eng.RecoverOnStartup(ctx)
		return summary, errors.Join(err, access.release())
	default:
		return orchestrator.RecoverySummary{}, nil
	}
}

func settleLeftovers(ctx context.Context, st *store.Store, workflows *workflow.Runner) error {
	if err := st.WithTx(ctx, func(tx *store.Tx) error {
		return tx.Relay().Reset(ctx, ErrRelayOwnerGone.Error())
	}); err != nil {
		return err
	}
	return workflows.RecoverOnStartup(ctx)
}
