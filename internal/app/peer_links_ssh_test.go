package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/ssh"
)

type fakePooledTunnel struct {
	port   int
	remote ssh.RemoteEndpoint
	alive  atomic.Bool
	closed atomic.Int32
}

func (f *fakePooledTunnel) LocalPort() int             { return f.port }
func (f *fakePooledTunnel) Remote() ssh.RemoteEndpoint { return f.remote }
func (f *fakePooledTunnel) Alive() bool                { return f.alive.Load() }
func (f *fakePooledTunnel) Close() error {
	f.alive.Store(false)
	f.closed.Add(1)
	return nil
}

func TestSSHTunnelPoolCachingHealthReapAndClose(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		opened  []*fakePooledTunnel
		nowTime = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	)
	pool := newSSHTunnelPool(func(_ context.Context, opts ssh.TunnelOptions) (SSHTunnel, error) {
		mu.Lock()
		defer mu.Unlock()
		ft := &fakePooledTunnel{
			port: 40000 + len(opened),
			remote: ssh.RemoteEndpoint{
				Host:    "127.0.0.1",
				Port:    7420,
				Token:   "tok-" + opts.Target,
				Version: domain.RPCProtocolVersion,
			},
		}
		ft.alive.Store(true)
		opened = append(opened, ft)
		return ft, nil
	}, 5*time.Minute, time.Hour)
	pool.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowTime
	}

	link := domain.PeerLink{
		Name:      "devbox",
		Transport: domain.PeerLinkTransportSSH,
		SSHTarget: "devbox",
	}

	// First acquire opens tunnel #0; second acquire reuses it.
	u1, tok1, release1, err := pool.Acquire(t.Context(), link)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	u2, tok2, release2, err := pool.Acquire(t.Context(), link)
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	if u1 != u2 || tok1 != tok2 || len(opened) != 1 {
		t.Fatalf("expected cached tunnel reuse: u1=%q u2=%q opened=%d", u1, u2, len(opened))
	}

	release1()
	mu.Lock()
	nowTime = nowTime.Add(6 * time.Minute)
	mu.Unlock()
	pool.reapIdle()
	if !opened[0].Alive() {
		t.Fatal("active stream lost its tunnel during idle cleanup")
	}
	release2()
	pool.reapIdle()
	if !opened[0].Alive() {
		t.Fatal("idle time was counted while the stream was active")
	}

	opened[0].alive.Store(false)
	u3, _, release3, err := pool.Acquire(t.Context(), link)
	if err != nil {
		t.Fatalf("Acquire after drop: %v", err)
	}
	if u3 == u1 || len(opened) != 2 || opened[0].closed.Load() != 1 {
		t.Fatalf("expected reopen after tunnel death: u3=%q opened=%d closed0=%d", u3, len(opened), opened[0].closed.Load())
	}

	release3()
	mu.Lock()
	nowTime = nowTime.Add(6 * time.Minute)
	mu.Unlock()
	pool.reapIdle()
	if opened[1].closed.Load() != 1 {
		t.Fatalf("expected idle tunnel to be reaped, closed1=%d", opened[1].closed.Load())
	}

	// Re-acquire opens tunnel #2, then Close() closes it.
	_, _, release4, err := pool.Acquire(t.Context(), link)
	if err != nil {
		t.Fatalf("Acquire after reap: %v", err)
	}
	if len(opened) != 3 {
		t.Fatalf("expected 3 total opens, got %d", len(opened))
	}
	pool.Close()
	release4()
	if opened[2].closed.Load() != 1 {
		t.Fatalf("expected Close to close active tunnel, closed2=%d", opened[2].closed.Load())
	}
	if _, _, _, err := pool.Acquire(t.Context(), link); err == nil {
		t.Fatalf("expected Acquire after Close to fail")
	}
}

func TestLegacyConfigSSHPeersMigrateWithoutDuplication(t *testing.T) {
	home := t.TempDir()
	envID := domain.NewEnvironmentID()
	cfg := config.DefaultConfig(home)
	cfg.Peers = map[string]config.PeerEnvironment{
		"devbox": {
			Name:          "devbox",
			EnvironmentID: envID,
			SSHTarget:     "devbox-ssh",
			RemoteHome:    "~/.xocode-dev",
			Scope:         config.PairingScopeReadOnly,
			LinkedAt:      time.Now().UTC().Truncate(time.Second),
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	a, err := Open(t.Context(), WithHomeDir(home))
	if err != nil {
		t.Fatalf("Open #1: %v", err)
	}
	links, err := a.ListPeerLinks(t.Context(), false)
	if err != nil {
		t.Fatalf("ListPeerLinks #1: %v", err)
	}
	if len(links) != 1 {
		t.Fatalf("expected 1 migrated SSH peer, got %d: %+v", len(links), links)
	}
	if links[0].Name != "devbox" || !links[0].IsSSH() || links[0].SSHTarget != "devbox-ssh" || links[0].EnvironmentID != envID || links[0].GrantedScope != config.PairingScopeReadOnly {
		t.Fatalf("unexpected migrated link: %+v", links[0])
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatalf("Close #1: %v", err)
	}

	// Reopening must not duplicate migrated peers.
	a2, err := Open(t.Context(), WithHomeDir(home))
	if err != nil {
		t.Fatalf("Open #2: %v", err)
	}
	links2, err := a2.ListPeerLinks(t.Context(), false)
	if err != nil {
		t.Fatalf("ListPeerLinks #2: %v", err)
	}
	if len(links2) != 1 {
		t.Fatalf("expected 1 peer after reopen, got %d", len(links2))
	}

	// Removing by environment ID removes both SQLite row and legacy config.toml entry.
	res, err := a2.RemovePeerLink(t.Context(), string(envID))
	if err != nil || !res.Removed || res.Name != "devbox" {
		t.Fatalf("RemovePeerLink(envID): res=%+v err=%v", res, err)
	}
	if err := a2.Close(t.Context()); err != nil {
		t.Fatalf("Close #2: %v", err)
	}

	// Reopening after unlink must not resurrect the legacy peer.
	a3, err := Open(t.Context(), WithHomeDir(home))
	if err != nil {
		t.Fatalf("Open #3: %v", err)
	}
	defer a3.Close(t.Context())
	links3, err := a3.ListPeerLinks(t.Context(), false)
	if err != nil {
		t.Fatalf("ListPeerLinks #3: %v", err)
	}
	if len(links3) != 0 {
		t.Fatalf("expected 0 peers after unlink and reopen, got %+v", links3)
	}
}
