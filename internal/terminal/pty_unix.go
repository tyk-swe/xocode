//go:build unix

package terminal

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type unixPTY struct {
	cmd      *exec.Cmd
	ptmx     *os.File
	pid      int
	done     chan struct{}
	exitMu   sync.Mutex
	exitCode int
	waitErr  error
	stopOnce sync.Once
	closeMu  sync.Mutex
	closed   bool
}

func (defaultSpawner) Spawn(opts SpawnOptions) (Process, error) {
	shell := ResolveShell(opts.Shell, os.Getenv)
	cmd := exec.Command(shell, opts.Args...)
	if opts.Workdir != "" {
		cmd.Dir = opts.Workdir
	}
	envOverrides := map[string]string{
		"TERM": "xterm-256color",
	}
	for k, v := range opts.Env {
		envOverrides[k] = v
	}
	cmd.Env = mergeEnv(os.Environ(), envOverrides)

	cols := opts.Cols
	if cols <= 0 {
		cols = DefaultCols
	}
	rows := opts.Rows
	if rows <= 0 {
		rows = DefaultRows
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	})
	if err != nil {
		return nil, err
	}

	p := &unixPTY{
		cmd:  cmd,
		ptmx: ptmx,
		pid:  cmd.Process.Pid,
		done: make(chan struct{}),
	}
	go p.reap()
	return p, nil
}

func (p *unixPTY) reap() {
	err := p.cmd.Wait()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	p.exitMu.Lock()
	p.exitCode = code
	p.waitErr = err
	p.exitMu.Unlock()
	close(p.done)
}

func (p *unixPTY) Read(buf []byte) (int, error) {
	return p.ptmx.Read(buf)
}

func (p *unixPTY) Write(buf []byte) (int, error) {
	return p.ptmx.Write(buf)
}

func (p *unixPTY) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	if p.closed {
		return ErrSessionExited
	}
	return pty.Setsize(p.ptmx, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	})
}

func (p *unixPTY) PID() int {
	return p.pid
}

func (p *unixPTY) Wait() (int, error) {
	<-p.done
	p.exitMu.Lock()
	defer p.exitMu.Unlock()
	return p.exitCode, p.waitErr
}

func (p *unixPTY) signalGroups(sig syscall.Signal) error {
	var firstErr error
	if p.pid > 0 {
		if err := syscall.Kill(-p.pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			firstErr = err
		}
	}
	p.closeMu.Lock()
	var fg int
	var fgErr error
	if !p.closed {
		fg, fgErr = unix.IoctlGetInt(int(p.ptmx.Fd()), unix.TIOCGPGRP)
	}
	p.closeMu.Unlock()
	if fgErr == nil && fg > 0 && fg != p.pid {
		if err := syscall.Kill(-fg, sig); err != nil && !errors.Is(err, syscall.ESRCH) && firstErr == nil {
			firstErr = err
		}
	}
	signalSessionMembers(p.pid, sig)
	return firstErr
}

func (p *unixPTY) Stop(grace time.Duration) error {
	var stopErr error
	p.stopOnce.Do(func() {
		if err := p.signalGroups(syscall.SIGHUP); err != nil {
			stopErr = err
		}
		if err := p.signalGroups(syscall.SIGTERM); err != nil && stopErr == nil {
			stopErr = err
		}
		if grace <= 0 {
			grace = 2 * time.Second
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
			if err := p.signalGroups(syscall.SIGKILL); err != nil && stopErr == nil {
				stopErr = err
			}
			<-p.done
		}
		_ = p.signalGroups(syscall.SIGKILL)
		_ = p.Close()
	})
	return stopErr
}

func (p *unixPTY) Close() error {
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.ptmx.Close()
}
