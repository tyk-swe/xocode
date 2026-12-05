package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

type LineProcessConfig struct {
	Name           string
	ExitLabel      string
	WriteLabel     string
	Binary         string
	Args           []string
	CWD            string
	Env            []string
	MaxLineBytes   int
	StderrLimit    int
	CloseGrace     time.Duration
	OnLine         func(trimmed []byte)
	OnFinishBefore func(exitErr error)
	OnFinishAfter  func(exitErr error)
}

type LineProcess struct {
	cfg        LineProcessConfig
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderr     io.ReadCloser
	waitFn     func() error
	writeMu    sync.Mutex
	stderrTail *StderrRing
	readErrMu  sync.Mutex
	readErr    error
	doneOnce   sync.Once
	doneCh     chan struct{}
	exitErr    error
	closed     atomic.Bool
}

func SpawnLineProcess(cfg LineProcessConfig) (*LineProcess, error) {
	binary, err := ResolveExecutable(cfg.Binary)
	if err != nil {
		return nil, fmt.Errorf("spawn %s: %w", cfg.Name, err)
	}
	cmd := exec.Command(binary, cfg.Args...)
	if cwd := CanonicalizeCWD(cfg.CWD); cwd != "" {
		cmd.Dir = cwd
	}
	if len(cfg.Env) > 0 {
		cmd.Env = EnsureBaseEnv(cfg.Env)
	}
	IsolateProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("%s stdin pipe: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("%s stdout pipe: %w", cfg.Name, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("%s stderr pipe: %w", cfg.Name, err)
	}

	wait, err := StartTerminatedWithParent(cmd)
	if err != nil {
		return nil, fmt.Errorf("spawn %s (%s): %w", cfg.Name, binary, err)
	}

	return &LineProcess{
		cfg:        cfg,
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		waitFn:     wait,
		stderrTail: NewStderrRing(cfg.StderrLimit),
		doneCh:     make(chan struct{}),
	}, nil
}

func (p *LineProcess) Start(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Close()
		case <-p.doneCh:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		p.stderrTail.Drain(p.stderr)
	}()
	go func() {
		defer wg.Done()
		p.readLoop()
	}()
	go func() {
		wg.Wait()
		p.finish(p.waitFn())
	}()
}

func (p *LineProcess) readLoop() {
	reader := bufio.NewReaderSize(p.stdout, 64*1024)
	for {
		line, err := ReadBoundedLine(reader, p.cfg.MaxLineBytes)
		if len(line) > 0 {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && p.cfg.OnLine != nil {
				p.cfg.OnLine(trimmed)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !p.closed.Load() {
				p.readErrMu.Lock()
				p.readErr = err
				p.readErrMu.Unlock()
				go p.abortAfterReadError()
			}
			return
		}
	}
}

func (p *LineProcess) abortAfterReadError() {
	p.writeMu.Lock()
	_ = p.stdin.Close()
	p.writeMu.Unlock()
	TerminateProcessGroup(p.cmd, p.doneCh)
	if !WaitClosed(p.doneCh, 0) {
		_ = p.stdout.Close()
		_ = p.stderr.Close()
	}
}

func (p *LineProcess) finish(waitErr error) {
	p.doneOnce.Do(func() {
		p.readErrMu.Lock()
		readErr := p.readErr
		p.readErrMu.Unlock()

		var exitErr error
		if readErr != nil && !p.closed.Load() {
			exitErr = fmt.Errorf("%s stream read failed: %w", p.cfg.Name, readErr)
		} else if waitErr != nil && !p.closed.Load() {
			if tail := p.StderrTail(); tail != "" {
				exitErr = fmt.Errorf("%s exited: %w (stderr: %s)", p.cfg.ExitLabel, waitErr, tail)
			} else {
				exitErr = fmt.Errorf("%s exited: %w", p.cfg.ExitLabel, waitErr)
			}
		}
		p.exitErr = exitErr

		if p.cfg.OnFinishBefore != nil {
			p.cfg.OnFinishBefore(exitErr)
		}
		close(p.doneCh)
		if p.cfg.OnFinishAfter != nil {
			p.cfg.OnFinishAfter(exitErr)
		}
	})
}

func (p *LineProcess) WriteJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", p.cfg.WriteLabel, err)
	}
	data = append(data, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed.Load() {
		return fmt.Errorf("%s client is closed", p.cfg.Name)
	}
	if _, err := p.stdin.Write(data); err != nil {
		return fmt.Errorf("write %s stdin: %w", p.cfg.Name, err)
	}
	return nil
}

func (p *LineProcess) StderrTail() string      { return p.stderrTail.String() }
func (p *LineProcess) Done() <-chan struct{}   { return p.doneCh }
func (p *LineProcess) CurrentExitError() error { return p.exitErr }

func (p *LineProcess) ExitError() error {
	<-p.doneCh
	return p.exitErr
}

func (p *LineProcess) Close() error {
	p.closed.Store(true)
	p.writeMu.Lock()
	_ = p.stdin.Close()
	p.writeMu.Unlock()

	if WaitClosed(p.doneCh, p.cfg.CloseGrace) {
		return nil
	}
	TerminateProcessGroup(p.cmd, p.doneCh)
	if !WaitClosed(p.doneCh, 0) {
		_ = p.stdout.Close()
		_ = p.stderr.Close()
		WaitClosed(p.doneCh, 2*time.Second)
	}
	return nil
}
