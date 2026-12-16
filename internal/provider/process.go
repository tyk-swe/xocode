package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const defaultPipeDrainGrace = 250 * time.Millisecond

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
	DrainGrace     time.Duration
	OnLine         func(trimmed []byte)
	OnFinishBefore func(exitErr error)
	OnFinishAfter  func(exitErr error)
}

var ErrWriterClosed = errors.New("writer closed")

type FrameWriter struct {
	w         io.WriteCloser
	onAbort   func()
	slot      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func NewFrameWriter(w io.WriteCloser, onAbort func()) *FrameWriter {
	return &FrameWriter{w: w, onAbort: onAbort, slot: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (f *FrameWriter) Write(ctx context.Context, frame []byte) error {
	select {
	case f.slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-f.closed:
		return ErrWriterClosed
	}
	defer func() { <-f.slot }()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-f.closed:
		return ErrWriterClosed
	default:
	}
	stop := context.AfterFunc(ctx, f.abort)
	_, err := f.w.Write(frame)
	if !stop() {
		return ctx.Err()
	}
	return err
}

func (f *FrameWriter) abort() {
	f.Close()
	if f.onAbort != nil {
		f.onAbort()
	}
}

func (f *FrameWriter) Close() {
	f.closeOnce.Do(func() {
		close(f.closed)
		_ = f.w.Close()
	})
}

type LineProcess struct {
	cfg        LineProcessConfig
	cmd        *exec.Cmd
	stdin      *FrameWriter
	stdout     io.ReadCloser
	stderr     io.ReadCloser
	waitFn     func() error
	stderrTail *StderrRing
	readErrMu  sync.Mutex
	readErr    error
	doneOnce   sync.Once
	doneCh     chan struct{}
	exitErr    error
	closed     atomic.Bool
	exited     atomic.Bool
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
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("%s stdout pipe: %w", cfg.Name, err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("%s stderr pipe: %w", cfg.Name, err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	wait, err := StartTerminatedWithParent(cmd)
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return nil, fmt.Errorf("spawn %s (%s): %w", cfg.Name, binary, err)
	}

	p := &LineProcess{
		cfg:        cfg,
		cmd:        cmd,
		stdout:     stdoutR,
		stderr:     stderrR,
		waitFn:     wait,
		stderrTail: NewStderrRing(cfg.StderrLimit),
		doneCh:     make(chan struct{}),
	}
	p.stdin = NewFrameWriter(stdin, p.shutdown)
	return p, nil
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
	readersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(readersDone)
	}()

	drainGrace := p.cfg.DrainGrace
	if drainGrace <= 0 {
		drainGrace = defaultPipeDrainGrace
	}
	go func() {
		waitErr := p.waitFn()
		if !WaitClosed(readersDone, drainGrace) {
			p.exited.Store(true)
		}
		_ = p.stdout.Close()
		_ = p.stderr.Close()
		<-readersDone
		p.finish(waitErr)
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
			if !errors.Is(err, io.EOF) && !p.closed.Load() && !p.exited.Load() {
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
	p.stdin.Close()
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

func (p *LineProcess) WriteJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", p.cfg.WriteLabel, err)
	}
	if p.closed.Load() {
		return fmt.Errorf("%s client is closed", p.cfg.Name)
	}
	if err := p.stdin.Write(ctx, append(data, '\n')); err != nil {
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
	p.shutdown()
	return nil
}

func (p *LineProcess) shutdown() {
	p.stdin.Close()
	if WaitClosed(p.doneCh, p.cfg.CloseGrace) {
		return
	}
	TerminateProcessGroup(p.cmd, p.doneCh)
	if !WaitClosed(p.doneCh, 0) {
		_ = p.stdout.Close()
		_ = p.stderr.Close()
		WaitClosed(p.doneCh, 2*time.Second)
	}
}
