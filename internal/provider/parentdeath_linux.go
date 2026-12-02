//go:build linux

package provider

import (
	"os/exec"
	"runtime"
	"syscall"
)

func StartTerminatedWithParent(cmd *exec.Cmd) (wait func() error, err error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGTERM
	started := make(chan error, 1)
	reap := make(chan struct{})
	exited := make(chan error, 1)
	go startAndReapOnOneThread(cmd, started, reap, exited)
	if err := <-started; err != nil {
		return nil, err
	}
	return func() error {
		close(reap)
		return <-exited
	}, nil
}

func startAndReapOnOneThread(cmd *exec.Cmd, started chan<- error, reap <-chan struct{}, exited chan<- error) {
	// Pdeathsig fires when the spawning OS thread exits, so keep the thread locked until Wait returns.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := cmd.Start()
	started <- err
	if err != nil {
		return
	}
	<-reap
	exited <- cmd.Wait()
}
