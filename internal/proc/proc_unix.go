//go:build unix

package proc

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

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
