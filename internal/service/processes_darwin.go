//go:build darwin

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

func samplePlatformProcesses(_ time.Time) ([]rawProcess, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,stat=,pcpu=,rss=,etime=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, true, fmt.Errorf("run ps: %w", err)
	}
	return parseDarwinPSOutput(string(out), time.Local), true, nil
}

func enrichPlatformCommand(_ int, fallback string) string {
	return fallback
}
