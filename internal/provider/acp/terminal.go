package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	DefaultMaxConcurrentTerminals = 16
	DefaultMaxTerminalOutputBytes = 1 << 20
	DefaultTerminalKillGrace      = 250 * time.Millisecond
)

type ClientTerminals struct {
	RootDir        string
	AdditionalDirs []string
	BaseEnv        map[string]string
	ExactEnv       bool
	CheckAllowed   func(TerminalCreateRequest) *RPCError
	MaxConcurrent  int
	MaxOutputBytes int
	KillGrace      time.Duration

	mu        sync.Mutex
	closed    bool
	terminals map[string]*managedTerminal
	seq       atomic.Uint64
}

func NewClientTerminals(rootDir string) *ClientTerminals {
	return &ClientTerminals{
		RootDir:        rootDir,
		MaxConcurrent:  DefaultMaxConcurrentTerminals,
		MaxOutputBytes: DefaultMaxTerminalOutputBytes,
		KillGrace:      DefaultTerminalKillGrace,
		terminals:      make(map[string]*managedTerminal),
	}
}

func (t *ClientTerminals) maxConcurrent() int {
	if t.MaxConcurrent > 0 {
		return t.MaxConcurrent
	}
	return DefaultMaxConcurrentTerminals
}

func (t *ClientTerminals) maxOutputBytes() int {
	if t.MaxOutputBytes > 0 {
		return t.MaxOutputBytes
	}
	return DefaultMaxTerminalOutputBytes
}

func (t *ClientTerminals) killGrace() time.Duration {
	if t.KillGrace > 0 {
		return t.KillGrace
	}
	return DefaultTerminalKillGrace
}

type managedTerminal struct {
	id     string
	proc   *proc.ManagedProcess
	output *boundedTerminalBuffer
	done   chan struct{}

	mu         sync.Mutex
	exitStatus *TerminalExitStatus
}

type boundedTerminalBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	writeIdx  int
	truncated bool
}

func newBoundedTerminalBuffer(limit int) *boundedTerminalBuffer {
	return &boundedTerminalBuffer{limit: max(1, limit)}
}

func (b *boundedTerminalBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}
	if len(p) >= b.limit {
		if cap(b.buf) < b.limit {
			b.buf = make([]byte, b.limit)
		} else {
			b.buf = b.buf[:b.limit]
		}
		copy(b.buf, p[len(p)-b.limit:])
		b.writeIdx = 0
		b.truncated = true
		return len(p), nil
	}
	if !b.truncated && len(b.buf)+len(p) <= b.limit {
		b.buf = append(b.buf, p...)
		if len(b.buf) == b.limit {
			b.writeIdx = 0
		} else {
			b.writeIdx = len(b.buf)
		}
		return len(p), nil
	}
	if !b.truncated {
		if len(b.buf) < b.limit {
			if cap(b.buf) >= b.limit {
				b.buf = b.buf[:b.limit]
			} else {
				full := make([]byte, b.limit)
				copy(full, b.buf)
				b.buf = full
			}
		}
		b.truncated = true
	}
	n := copy(b.buf[b.writeIdx:], p)
	if n < len(p) {
		copy(b.buf, p[n:])
		b.writeIdx = len(p) - n
	} else {
		b.writeIdx += n
		if b.writeIdx == b.limit {
			b.writeIdx = 0
		}
	}
	return len(p), nil
}

func (b *boundedTerminalBuffer) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.truncated {
		return string(b.buf), false
	}
	if b.writeIdx == 0 {
		return string(trimLeadingUTF8(b.buf)), true
	}
	out := make([]byte, len(b.buf))
	tail := copy(out, b.buf[b.writeIdx:])
	copy(out[tail:], b.buf[:b.writeIdx])
	return string(trimLeadingUTF8(out)), true
}

func trimLeadingUTF8(data []byte) []byte {
	for len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	return data
}

func (t *ClientTerminals) resolveCwd(rawCwd string) (string, *RPCError) {
	target := strings.TrimSpace(rawCwd)
	if target == "" {
		target = "."
	}
	resolved, rpcErr := resolveContainedPathInRoots(t.RootDir, t.AdditionalDirs, target)
	if rpcErr != nil {
		return "", rpcErr
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("terminal cwd %q: %v", rawCwd, err))
	}
	if !info.IsDir() {
		return "", NewRPCError(ErrCodeInvalidParams, fmt.Sprintf("terminal cwd %q is not a directory", rawCwd))
	}
	return resolved, nil
}

func isBlockedTerminalEnvKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" || strings.ContainsAny(upper, "=\x00") {
		return true
	}
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	switch upper {
	case "PATH", "BASH_ENV", "ENV", "ZDOTDIR", "IFS":
		return true
	default:
		return false
	}
}

func (t *ClientTerminals) buildCommandEnv(reqEnv []EnvVariable) []string {
	var safeOverrides map[string]string
	for _, kv := range reqEnv {
		key := strings.TrimSpace(kv.Name)
		if isBlockedTerminalEnvKey(key) {
			continue
		}
		if safeOverrides == nil {
			safeOverrides = make(map[string]string, len(reqEnv))
		}
		safeOverrides[key] = kv.Value
	}
	if len(t.BaseEnv) == 0 && len(safeOverrides) == 0 {
		return nil
	}
	var base []string
	if t.ExactEnv && len(t.BaseEnv) > 0 {
		base = make([]string, 0, len(t.BaseEnv))
		for k, v := range t.BaseEnv {
			base = append(base, k+"="+v)
		}
	} else {
		base = provider.MergeEnv(nil, t.BaseEnv)
	}
	return provider.MergeEnv(base, safeOverrides)
}

func (t *ClientTerminals) Create(req TerminalCreateRequest) (*TerminalCreateResponse, *RPCError) {
	if t.CheckAllowed != nil {
		if rpcErr := t.CheckAllowed(req); rpcErr != nil {
			return nil, rpcErr
		}
	}
	command := strings.TrimSpace(req.Command)
	if command == "" {
		return nil, NewRPCError(ErrCodeInvalidParams, "terminal command must not be empty")
	}
	cwd, rpcErr := t.resolveCwd(req.Cwd)
	if rpcErr != nil {
		return nil, rpcErr
	}

	limit := t.maxOutputBytes()
	if req.OutputByteLimit != nil && *req.OutputByteLimit > 0 && *req.OutputByteLimit < limit {
		limit = *req.OutputByteLimit
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, NewRPCError(ErrCodeInternalError, "client terminal service is closed")
	}
	if t.terminals == nil {
		t.terminals = make(map[string]*managedTerminal)
	}
	if len(t.terminals) >= t.maxConcurrent() {
		t.mu.Unlock()
		return nil, NewRPCError(ErrCodeInvalidRequest, fmt.Sprintf("maximum concurrent terminals (%d) reached", t.maxConcurrent()))
	}
	id := fmt.Sprintf("term_%d", t.seq.Add(1))
	t.terminals[id] = nil
	t.mu.Unlock()

	buf := newBoundedTerminalBuffer(limit)
	cmd := exec.Command(command, req.Args...)
	cmd.Dir = cwd
	cmd.Stdout = buf
	cmd.Stderr = buf
	if env := t.buildCommandEnv(req.Env); len(env) > 0 {
		cmd.Env = env
	}

	mp, err := proc.StartGroup(cmd)
	if err != nil {
		t.mu.Lock()
		delete(t.terminals, id)
		t.mu.Unlock()
		return nil, NewRPCError(ErrCodeInternalError, fmt.Sprintf("start terminal command %q: %v", command, err))
	}
	proc.RegisterCategory(mp.PID(), proc.CategoryTerminalRoot)

	mt := &managedTerminal{
		id:     id,
		proc:   mp,
		output: buf,
		done:   make(chan struct{}),
	}
	go func() {
		<-mp.Done()
		proc.UnregisterCategory(mp.PID())
		status := terminalExitStatusFromError(mp.Err())
		mt.mu.Lock()
		mt.exitStatus = status
		mt.mu.Unlock()
		close(mt.done)
	}()

	t.mu.Lock()
	if t.closed {
		delete(t.terminals, id)
		t.mu.Unlock()
		_ = mp.Stop(t.killGrace())
		<-mt.done
		return nil, NewRPCError(ErrCodeInternalError, "client terminal service is closed")
	}
	t.terminals[id] = mt
	t.mu.Unlock()

	return &TerminalCreateResponse{TerminalID: id}, nil
}

func (t *ClientTerminals) lookup(id string) (*managedTerminal, *RPCError) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return nil, NewRPCError(ErrCodeInvalidParams, "terminalId is required")
	}
	t.mu.Lock()
	mt := t.terminals[trimmed]
	t.mu.Unlock()
	if mt == nil {
		return nil, NewRPCError(ErrCodeResourceNotFound, fmt.Sprintf("terminal %q not found", id))
	}
	return mt, nil
}

func (t *ClientTerminals) Output(req TerminalOutputRequest) (*TerminalOutputResponse, *RPCError) {
	mt, rpcErr := t.lookup(req.TerminalID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	out, truncated := mt.output.snapshot()
	mt.mu.Lock()
	status := cloneTerminalExitStatus(mt.exitStatus)
	mt.mu.Unlock()
	return &TerminalOutputResponse{
		Output:     out,
		Truncated:  truncated,
		ExitStatus: status,
	}, nil
}

func (t *ClientTerminals) WaitForExit(ctx context.Context, req TerminalWaitForExitRequest) (*TerminalWaitForExitResponse, *RPCError) {
	mt, rpcErr := t.lookup(req.TerminalID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	select {
	case <-mt.done:
		mt.mu.Lock()
		status := cloneTerminalExitStatus(mt.exitStatus)
		mt.mu.Unlock()
		if status == nil {
			return &TerminalWaitForExitResponse{}, nil
		}
		return &TerminalWaitForExitResponse{
			ExitCode: status.ExitCode,
			Signal:   status.Signal,
		}, nil
	case <-ctx.Done():
		return nil, NewRPCError(ErrCodeInternalError, fmt.Sprintf("wait for terminal %q: %v", req.TerminalID, ctx.Err()))
	}
}

func (t *ClientTerminals) Kill(req TerminalKillRequest) (*TerminalKillResponse, *RPCError) {
	mt, rpcErr := t.lookup(req.TerminalID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	_ = mt.proc.Stop(t.killGrace())
	<-mt.done
	return &TerminalKillResponse{}, nil
}

func (t *ClientTerminals) Release(req TerminalReleaseRequest) (*TerminalReleaseResponse, *RPCError) {
	trimmed := strings.TrimSpace(req.TerminalID)
	if trimmed == "" {
		return nil, NewRPCError(ErrCodeInvalidParams, "terminalId is required")
	}
	t.mu.Lock()
	mt := t.terminals[trimmed]
	if mt != nil {
		delete(t.terminals, trimmed)
	}
	t.mu.Unlock()
	if mt == nil {
		return nil, NewRPCError(ErrCodeResourceNotFound, fmt.Sprintf("terminal %q not found", req.TerminalID))
	}
	_ = mt.proc.Stop(t.killGrace())
	<-mt.done
	return &TerminalReleaseResponse{}, nil
}

func (t *ClientTerminals) CloseAll() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.closed = true
	active := make([]*managedTerminal, 0, len(t.terminals))
	for id, mt := range t.terminals {
		if mt != nil {
			active = append(active, mt)
		}
		delete(t.terminals, id)
	}
	t.mu.Unlock()

	grace := t.killGrace()
	var wg sync.WaitGroup
	for _, mt := range active {
		wg.Add(1)
		go func(m *managedTerminal) {
			defer wg.Done()
			_ = m.proc.Stop(grace)
			<-m.done
		}(mt)
	}
	wg.Wait()
}

func (t *ClientTerminals) ActiveCount() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	count := 0
	for _, mt := range t.terminals {
		if mt != nil {
			count++
		}
	}
	return count
}

func terminalExitStatusFromError(err error) *TerminalExitStatus {
	if err == nil {
		code := 0
		return &TerminalExitStatus{ExitCode: &code}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if sig := provider.ExitSignal(exitErr); sig != "" {
			return &TerminalExitStatus{Signal: &sig}
		}
		code := exitErr.ExitCode()
		return &TerminalExitStatus{ExitCode: &code}
	}
	code := -1
	return &TerminalExitStatus{ExitCode: &code}
}

func cloneTerminalExitStatus(st *TerminalExitStatus) *TerminalExitStatus {
	if st == nil {
		return nil
	}
	cp := &TerminalExitStatus{}
	if st.ExitCode != nil {
		v := *st.ExitCode
		cp.ExitCode = &v
	}
	if st.Signal != nil {
		v := *st.Signal
		cp.Signal = &v
	}
	return cp
}
