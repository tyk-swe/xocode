//go:build windows

package terminal

import (
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/conpty"
	"golang.org/x/sys/windows"
)

type windowsPTY struct {
	cpty     *conpty.ConPty
	pid      int
	handle   windows.Handle
	done     chan struct{}
	exitMu   sync.Mutex
	exitCode int
	waitErr  error
	stopOnce sync.Once
	closeMu  sync.Mutex
	closed   bool
}

func (defaultSpawner) Spawn(opts SpawnOptions) (Process, error) {
	cols := opts.Cols
	if cols <= 0 {
		cols = DefaultCols
	}
	rows := opts.Rows
	if rows <= 0 {
		rows = DefaultRows
	}
	cpty, err := conpty.New(cols, rows, 0)
	if err != nil {
		return nil, err
	}
	shell := ResolveShell(opts.Shell, os.Getenv)
	args := append([]string{shell}, opts.Args...)
	attr := &syscall.ProcAttr{
		Dir: opts.Workdir,
		Env: mergeEnv(os.Environ(), opts.Env),
	}
	pid, handle, err := cpty.Spawn(shell, args, attr)
	if err != nil {
		_ = cpty.Close()
		return nil, err
	}
	p := &windowsPTY{
		cpty:   cpty,
		pid:    pid,
		handle: windows.Handle(handle),
		done:   make(chan struct{}),
	}
	go p.reap()
	return p, nil
}

func (p *windowsPTY) reap() {
	_, err := windows.WaitForSingleObject(p.handle, windows.INFINITE)
	var code uint32
	if err == nil {
		err = windows.GetExitCodeProcess(p.handle, &code)
	}
	_ = windows.CloseHandle(p.handle)
	p.exitMu.Lock()
	p.exitCode = int(code)
	p.waitErr = err
	p.exitMu.Unlock()
	close(p.done)
}

func (p *windowsPTY) Read(buf []byte) (int, error) {
	return p.cpty.Read(buf)
}

func (p *windowsPTY) Write(buf []byte) (int, error) {
	return p.cpty.Write(buf)
}

func (p *windowsPTY) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	p.closeMu.Lock()
	closed := p.closed
	p.closeMu.Unlock()
	if closed {
		return ErrSessionExited
	}
	return p.cpty.Resize(cols, rows)
}

func (p *windowsPTY) PID() int {
	return p.pid
}

func (p *windowsPTY) Wait() (int, error) {
	<-p.done
	p.exitMu.Lock()
	defer p.exitMu.Unlock()
	return p.exitCode, p.waitErr
}

func (p *windowsPTY) Stop(grace time.Duration) error {
	var stopErr error
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
			_ = p.Close()
			return
		default:
		}
		if proc, err := os.FindProcess(p.pid); err == nil {
			stopErr = proc.Kill()
		}
		if grace <= 0 {
			grace = 2 * time.Second
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
		}
		_ = p.Close()
	})
	return stopErr
}

func (p *windowsPTY) Close() error {
	p.closeMu.Lock()
	if p.closed {
		p.closeMu.Unlock()
		return nil
	}
	p.closed = true
	p.closeMu.Unlock()
	return p.cpty.Close()
}
