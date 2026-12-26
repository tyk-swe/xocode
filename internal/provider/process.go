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

	"github.com/tyk-swe/xocode/internal/proc"
)

const defaultPipeDrainGrace = 250 * time.Millisecond

type LineProcessExit struct {
	Closed  bool
	WaitErr error
	ReadErr error
	Stderr  string
	Stream  bool
}

type LineProcessConfig struct {
	Name           string
	ExitLabel      string
	WriteLabel     string
	Binary         string
	Args           []string
	CWD            string
	Env            []string
	ExactEnv       bool
	MaxLineBytes   int
	StderrLimit    int
	CloseGrace     time.Duration
	DrainGrace     time.Duration
	EOFGrace       time.Duration
	OnLine         func(trimmed []byte)
	FormatExit     func(LineProcessExit) error
	OnFinishBefore func(exitErr error)
	OnFinishAfter  func(exitErr error)
}

type PendingCalls[T any] struct {
	nextID  atomic.Int64
	mu      sync.Mutex
	closed  bool
	entries map[string]chan T
}

func (p *PendingCalls[T]) NextID() int64 {
	return p.nextID.Add(1)
}

func (p *PendingCalls[T]) Register(key string) (<-chan T, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false
	}
	if p.entries == nil {
		p.entries = make(map[string]chan T)
	}
	ch := make(chan T, 1)
	p.entries[key] = ch
	return ch, true
}

func (p *PendingCalls[T]) Remove(key string) {
	p.mu.Lock()
	delete(p.entries, key)
	p.mu.Unlock()
}

func (p *PendingCalls[T]) Resolve(key string, val T) bool {
	p.mu.Lock()
	ch, ok := p.entries[key]
	if ok {
		delete(p.entries, key)
	}
	p.mu.Unlock()
	if !ok {
		return false
	}
	ch <- val
	close(ch)
	return true
}

func (p *PendingCalls[T]) FailAll(makeVal func(key string) T) {
	p.mu.Lock()
	p.closed = true
	entries := p.entries
	p.entries = nil
	p.mu.Unlock()

	for key, ch := range entries {
		ch <- makeVal(key)
		close(ch)
	}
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
	cfg           LineProcessConfig
	cmd           *exec.Cmd
	stdin         *FrameWriter
	stdout        io.ReadCloser
	stderr        io.ReadCloser
	waitFn        func() error
	stderrTail    *StderrRing
	mu            sync.Mutex
	started       bool
	readErr       error
	exitErr       error
	processExited chan struct{}
	doneOnce      sync.Once
	doneCh        chan struct{}
	closed        atomic.Bool
	exited        atomic.Bool
}

func NewStreamLineProcess(in io.ReadCloser, out io.WriteCloser, cfg LineProcessConfig) *LineProcess {
	p := &LineProcess{
		cfg:        cfg,
		stdout:     in,
		stderrTail: NewStderrRing(cfg.StderrLimit),
		doneCh:     make(chan struct{}),
	}
	p.stdin = NewFrameWriter(out, nil)
	return p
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
		if cfg.ExactEnv {
			cmd.Env = cfg.Env
		} else {
			cmd.Env = EnsureBaseEnv(cfg.Env)
		}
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
	if cmd.Process != nil {
		pid := cmd.Process.Pid
		proc.RegisterCategory(pid, proc.CategoryProviderRoot)
		origWait := wait
		wait = func() error {
			defer proc.UnregisterCategory(pid)
			return origWait()
		}
	}

	p := &LineProcess{
		cfg:           cfg,
		cmd:           cmd,
		stdout:        stdoutR,
		stderr:        stderrR,
		waitFn:        wait,
		stderrTail:    NewStderrRing(cfg.StderrLimit),
		processExited: make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	p.stdin = NewFrameWriter(stdin, p.abortWriter)
	return p, nil
}

func (p *LineProcess) claimStart() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return false
	}
	p.started = true
	return true
}

func (p *LineProcess) Start(ctx context.Context) {
	if !p.claimStart() {
		return
	}

	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = p.Close()
			case <-p.doneCh:
			}
		}()
	}

	if p.waitFn == nil {
		go func() {
			p.readLoop()
			p.finish(nil)
		}()
		return
	}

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
		close(p.processExited)
		if !WaitClosed(readersDone, drainGrace) {
			p.exited.Store(true)
		}
		p.closePipes()
		<-readersDone
		p.finish(waitErr)
	}()
}

func (p *LineProcess) closePipes() {
	_ = p.stdout.Close()
	if p.stderr != nil {
		_ = p.stderr.Close()
	}
}

func (p *LineProcess) terminateNow(waitCh <-chan struct{}) {
	TerminateProcessGroup(p.cmd, waitCh)
	if !WaitClosed(p.doneCh, 0) {
		p.closePipes()
	}
}

func (p *LineProcess) Abort(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.readErr == nil {
		p.readErr = err
	}
	p.mu.Unlock()
	p.stdin.Close()
	if p.cmd != nil {
		go p.terminateNow(p.doneCh)
		return
	}
	p.closePipes()
}

func (p *LineProcess) readLoop() {
	reader := bufio.NewReaderSize(p.stdout, 64*1024)
	for {
		line, err := ReadBoundedLine(reader, p.cfg.MaxLineBytes)
		if len(line) > 0 {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && p.cfg.OnLine != nil {
				p.cfg.OnLine(trimmed)
				p.mu.Lock()
				aborted := p.readErr != nil
				p.mu.Unlock()
				if aborted {
					return
				}
			}
		}
		if err != nil {
			if p.closed.Load() || p.exited.Load() {
				return
			}
			if errors.Is(err, io.EOF) {
				if p.cmd != nil && p.cfg.EOFGrace > 0 {
					go p.abortAfterEOF()
				}
				return
			}
			p.Abort(err)
			return
		}
	}
}

func (p *LineProcess) abortAfterEOF() {
	if WaitClosed(p.processExited, p.cfg.EOFGrace) {
		return
	}
	p.stdin.Close()
	if WaitClosed(p.processExited, p.cfg.EOFGrace) {
		return
	}
	p.terminateNow(p.processExited)
}

func (p *LineProcess) abortWriter() {
	p.startWaitOnly()
	p.shutdown()
}

func (p *LineProcess) startWaitOnly() {
	if !p.claimStart() {
		return
	}
	if p.waitFn == nil {
		p.closePipes()
		p.finish(nil)
		return
	}
	go func() {
		waitErr := p.waitFn()
		close(p.processExited)
		p.closePipes()
		p.finish(waitErr)
	}()
}

func (p *LineProcess) defaultExitError(info LineProcessExit) error {
	if info.Closed {
		return nil
	}
	if info.ReadErr != nil {
		return fmt.Errorf("%s stream read failed: %w", p.cfg.Name, info.ReadErr)
	}
	if info.WaitErr != nil {
		if info.Stderr != "" {
			return fmt.Errorf("%s exited: %w (stderr: %s)", p.cfg.ExitLabel, info.WaitErr, info.Stderr)
		}
		return fmt.Errorf("%s exited: %w", p.cfg.ExitLabel, info.WaitErr)
	}
	return nil
}

func (p *LineProcess) finish(waitErr error) {
	p.doneOnce.Do(func() {
		p.mu.Lock()
		readErr := p.readErr
		p.mu.Unlock()

		info := LineProcessExit{
			Closed:  p.closed.Load(),
			WaitErr: waitErr,
			ReadErr: readErr,
			Stderr:  p.StderrTail(),
			Stream:  p.waitFn == nil,
		}
		var exitErr error
		if p.cfg.FormatExit != nil {
			exitErr = p.cfg.FormatExit(info)
		} else {
			exitErr = p.defaultExitError(info)
		}

		p.mu.Lock()
		p.exitErr = exitErr
		p.mu.Unlock()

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
		return fmt.Errorf("%s client is closed: %w", p.cfg.Name, ErrWriterClosed)
	}
	if err := p.stdin.Write(ctx, append(data, '\n')); err != nil {
		return fmt.Errorf("write %s stdin: %w", p.cfg.Name, err)
	}
	return nil
}

func (p *LineProcess) StderrTail() string    { return p.stderrTail.String() }
func (p *LineProcess) Done() <-chan struct{} { return p.doneCh }

func (p *LineProcess) CurrentExitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitErr
}

func (p *LineProcess) ExitError() error {
	<-p.doneCh
	return p.CurrentExitError()
}

func (p *LineProcess) Close() error {
	p.closed.Store(true)
	p.stdin.Close()
	p.startWaitOnly()
	p.shutdown()
	p.finish(nil)
	return nil
}

func (p *LineProcess) shutdown() {
	p.stdin.Close()
	if p.cmd == nil {
		p.closePipes()
		WaitClosed(p.doneCh, 2*time.Second)
		return
	}
	if WaitClosed(p.doneCh, p.cfg.CloseGrace) {
		return
	}
	p.terminateNow(p.doneCh)
	WaitClosed(p.doneCh, 2*time.Second)
}
