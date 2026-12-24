package clipboard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const DefaultTimeout = 2 * time.Second

var ErrUnavailable = errors.New("host clipboard helper not available")

type commandSpec struct {
	name string
	args []string
}

type Writer struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	run      func(ctx context.Context, name string, args []string, input string) error
	timeout  time.Duration
}

var DefaultWriter = Writer{
	goos:     runtime.GOOS,
	getenv:   os.Getenv,
	lookPath: exec.LookPath,
	run:      runCommand,
	timeout:  DefaultTimeout,
}

func Write(ctx context.Context, text string) error {
	return DefaultWriter.Write(ctx, text)
}

func (w Writer) Write(ctx context.Context, text string) error {
	candidates := w.candidates()
	if len(candidates) == 0 {
		return ErrUnavailable
	}
	timeout := w.timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	var lastErr error
	foundAny := false
	for _, spec := range candidates {
		path, err := w.lookPath(spec.name)
		if err != nil {
			continue
		}
		foundAny = true
		cmdCtx, cancel := context.WithTimeout(ctx, timeout)
		err = w.run(cmdCtx, path, spec.args, text)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	if !foundAny {
		return ErrUnavailable
	}
	return lastErr
}

func (w Writer) candidates() []commandSpec {
	switch w.goos {
	case "darwin":
		return []commandSpec{{name: "pbcopy"}}
	case "windows":
		return []commandSpec{{name: "clip.exe"}}
	case "linux":
		var specs []commandSpec
		if w.getenv("WAYLAND_DISPLAY") != "" {
			specs = append(specs, commandSpec{name: "wl-copy"})
		}
		specs = append(specs,
			commandSpec{name: "xclip", args: []string{"-selection", "clipboard"}},
			commandSpec{name: "xsel", args: []string{"--clipboard", "--input"}},
			commandSpec{name: "clip.exe"},
		)
		return specs
	default:
		return nil
	}
}

func runCommand(ctx context.Context, name string, args []string, input string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}
