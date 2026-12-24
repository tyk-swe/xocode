//go:build unix

package proc

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
		if err := syscall.Kill(-p.pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			stopErr = err
		}
		if grace <= 0 {
			grace = 2 * time.Second
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-p.done:
			return
		case <-timer.C:
			if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				stopErr = err
			}
			<-p.done
		}
	})
	return stopErr
}

func KillGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}

func RunTiedToOwner(cmd *exec.Cmd) error {
	lifeline, held, err := os.Pipe()
	if err != nil {
		return err
	}
	watchdog := exec.Command("sh", "-c", "read -r line || kill -s KILL 0")
	watchdog.Stdin = lifeline
	watchdog.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := watchdog.Start()
	_ = lifeline.Close()
	if startErr != nil {
		_ = held.Close()
		return startErr
	}
	defer func() {
		_, _ = held.Write([]byte("\n"))
		_ = held.Close()
		_ = watchdog.Wait()
	}()
	group := watchdog.Process.Pid
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	cmd.Cancel = func() error { return syscall.Kill(-group, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}
