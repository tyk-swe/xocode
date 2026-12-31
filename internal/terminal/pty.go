package terminal

import (
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	DefaultCols = 120
	DefaultRows = 36
)

var (
	ErrUnsupportedPlatform = errors.New("persistent terminals are not supported on this platform")
	ErrSessionNotFound     = errors.New("terminal session not found")
	ErrSessionExited       = errors.New("terminal session has exited")
	ErrManagerClosed       = errors.New("terminal manager is closed")
)

type SpawnOptions struct {
	Shell   string
	Args    []string
	Workdir string
	Env     map[string]string
	Cols    int
	Rows    int
}

type Process interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	PID() int
	Wait() (int, error)
	Stop(grace time.Duration) error
}

type Spawner interface {
	Spawn(opts SpawnOptions) (Process, error)
}

type defaultSpawner struct{}

func DefaultSpawner() Spawner {
	return defaultSpawner{}
}

func ResolveShell(explicit string, getenv func(string) string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if runtime.GOOS == "windows" {
		if shell := strings.TrimSpace(getenv("COMSPEC")); shell != "" {
			return shell
		}
		return "cmd.exe"
	}
	if shell := strings.TrimSpace(getenv("SHELL")); shell != "" {
		return shell
	}
	return "/bin/sh"
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return slices.Clone(base)
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}
