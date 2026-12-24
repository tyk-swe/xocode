//go:build !unix

package proc

import (
	"os/exec"
	"sync"
	"time"
)

type ManagedProcess struct {
	cmd      *exec.Cmd
	pid      int
	done     chan struct{}
	errMu    sync.Mutex
	err      error
	stopOnce sync.Once
}

func StartGroup(cmd *exec.Cmd) (*ManagedProcess, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	mp := &ManagedProcess{
		cmd:  cmd,
		pid:  cmd.Process.Pid,
		done: make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		mp.errMu.Lock()
		mp.err = err
		mp.errMu.Unlock()
		close(mp.done)
	}()
	return mp, nil
}

func (p *ManagedProcess) PID() int {
	if p == nil {
		return 0
	}
	return p.pid
}

func (p *ManagedProcess) Done() <-chan struct{} {
	return p.done
}

func (p *ManagedProcess) Err() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.err
}

func (p *ManagedProcess) Stop(grace time.Duration) error {
	if p == nil {
		return nil
	}
	var stopErr error
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
			return
		default:
		}
		if p.cmd.Process != nil {
			stopErr = p.cmd.Process.Kill()
		}
		<-p.done
	})
	return stopErr
}

func KillGroupOnCancel(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}

func RunTiedToOwner(cmd *exec.Cmd) error {
	KillGroupOnCancel(cmd)
	return cmd.Run()
}
