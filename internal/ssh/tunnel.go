package ssh

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	defaultTunnelReadyTimeout = 10 * time.Second
	defaultTunnelStopGrace    = 2 * time.Second
)

type TunnelOptions struct {
	SSHBin           string
	Target           string
	RemoteHome       string
	BinaryURL        string
	ExpectedVersion  string
	ExpectedProtocol int
	BootstrapTimeout time.Duration
	ReadyTimeout     time.Duration
}

type Tunnel struct {
	target   string
	resolved ResolvedConfig
	remote   RemoteEndpoint
	local    int
	proc     *proc.ManagedProcess
	stderr   *lockedBuffer
	closeMu  sync.Mutex
	closed   bool
}

func OpenTunnel(ctx context.Context, opts TunnelOptions) (*Tunnel, error) {
	resolved, remote, err := Bootstrap(ctx, BootstrapOptions{
		SSHBin:           opts.SSHBin,
		Target:           opts.Target,
		RemoteHome:       opts.RemoteHome,
		BinaryURL:        opts.BinaryURL,
		ExpectedVersion:  opts.ExpectedVersion,
		ExpectedProtocol: opts.ExpectedProtocol,
		Timeout:          opts.BootstrapTimeout,
	})
	if err != nil {
		return nil, err
	}
	return StartForward(ctx, resolved, remote, opts)
}

func StartForward(ctx context.Context, resolved ResolvedConfig, remote RemoteEndpoint, opts TunnelOptions) (*Tunnel, error) {
	localPort, err := pickFreeLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("pick local loopback port: %w", err)
	}
	bin := cmp.Or(strings.TrimSpace(opts.SSHBin), DefaultSSHBin)
	forwardSpec := fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", localPort, remote.Port)
	args := append(
		BaseArgs(resolved, "-o", "ExitOnForwardFailure=yes"),
		"-N",
		"-L", forwardSpec,
		"--", opts.Target,
	)

	cmd := exec.Command(bin, args...)
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr

	mp, err := proc.StartGroup(cmd)
	if err != nil {
		return nil, fmt.Errorf("start ssh tunnel for %q: %w", opts.Target, err)
	}

	tun := &Tunnel{
		target:   opts.Target,
		resolved: resolved,
		remote:   remote,
		local:    localPort,
		proc:     mp,
		stderr:   stderr,
	}

	readyTimeout := opts.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = defaultTunnelReadyTimeout
	}
	if err := tun.waitReady(ctx, readyTimeout); err != nil {
		_ = tun.Close()
		return nil, err
	}
	return tun, nil
}

func (t *Tunnel) LocalPort() int           { return t.local }
func (t *Tunnel) Remote() RemoteEndpoint   { return t.remote }
func (t *Tunnel) Resolved() ResolvedConfig { return t.resolved }
func (t *Tunnel) Done() <-chan struct{}    { return t.proc.Done() }
func (t *Tunnel) Err() error               { return t.proc.Err() }
func (t *Tunnel) PID() int                 { return t.proc.PID() }

func (t *Tunnel) Alive() bool {
	select {
	case <-t.proc.Done():
		return false
	default:
		return true
	}
}

func (t *Tunnel) Close() error {
	t.closeMu.Lock()
	if t.closed {
		t.closeMu.Unlock()
		return nil
	}
	t.closed = true
	t.closeMu.Unlock()
	return t.proc.Stop(defaultTunnelStopGrace)
}

func (t *Tunnel) waitReady(ctx context.Context, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(t.local))
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		dialer := net.Dialer{Timeout: 250 * time.Millisecond}
		conn, err := dialer.DialContext(waitCtx, "tcp4", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-t.proc.Done():
			return ClassifyError(t.target, t.resolved, t.stderr.String(), t.proc.Err())
		case <-waitCtx.Done():
			return fmt.Errorf("ssh tunnel to %q did not become ready on %s: %w", t.target, addr, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
