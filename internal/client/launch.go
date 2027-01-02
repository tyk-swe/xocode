package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/rpc"
)

func Ensure(ctx context.Context, homeDir string) (*Client, error) {
	home, err := filepath.Abs(homeDir)
	if err != nil {
		return nil, err
	}
	c, err := Dial(ctx, home)
	if !errors.Is(err, ErrStopped) {
		return c, err
	}
	workdir := rpc.RunPath(home, "cwd")
	if err := os.MkdirAll(workdir, 0700); err != nil {
		return nil, err
	}
	start, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	logPath := rpc.RunPath(home, "server.log")
	gate := flock.New(rpc.RunPath(home, "launch.lock"))
	if _, err := gate.TryLockContext(start, 25*time.Millisecond); err != nil {
		return nil, err
	}
	defer gate.Unlock()
	var exit <-chan error
	for {
		conn, dialErr := Dial(start, home)
		if !errors.Is(dialErr, ErrStopped) {
			return conn, dialErr
		}
		if exit == nil {
			exit, err = launchIfIdle(home, workdir, logPath)
			if err != nil {
				return nil, err
			}
		}
		select {
		case <-start.Done():
			return nil, fmt.Errorf("waiting for server (see %s): %w", logPath, start.Err())
		case err := <-exit:
			return nil, fmt.Errorf("server exited during startup (see %s): %v", logPath, err)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func ServerLockHeld(home string) (bool, error) {
	lock := flock.New(rpc.RunPath(home, "server.lock"), flock.SetFlag(os.O_RDONLY))
	held, err := lock.TryRLock()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !held {
		return !held, err
	}
	return false, lock.Unlock()
}

func launchIfIdle(home, workdir, logPath string) (<-chan error, error) {
	busy, err := ServerLockHeld(home)
	if err != nil || busy {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd := exec.Command(exe, "--home", home, "serve")
	cmd.Dir = workdir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = detached()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exit := make(chan error, 1)
	go func() { exit <- cmd.Wait() }()
	return exit, nil
}

func (c *Client) Stop(ctx context.Context) error {
	body, err := c.Request(ctx, "stop", nil)
	if err != nil {
		return err
	}
	body.Close()
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lock := flock.New(rpc.RunPath(c.home, "server.lock"))
	if _, err := lock.TryLockContext(wait, 25*time.Millisecond); err != nil {
		return fmt.Errorf("wait for server shutdown: %w", err)
	}
	return lock.Unlock()
}
