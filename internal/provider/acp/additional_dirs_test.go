package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestClientFSAndTerminalsAdditionalDirsContainment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	extra := t.TempDir()
	outside := t.TempDir()

	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	escapeLink := filepath.Join(extra, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}

	fs := &ClientFS{
		RootDir:        root,
		AdditionalDirs: []string{extra},
	}

	rootFile := filepath.Join(root, "primary.txt")
	if _, rpcErr := fs.WriteTextFile(WriteTextFileRequest{Path: rootFile, Content: "primary"}); rpcErr != nil {
		t.Fatalf("write inside primary root failed: %+v", rpcErr)
	}
	extraFile := filepath.Join(extra, "sub", "extra.txt")
	if _, rpcErr := fs.WriteTextFile(WriteTextFileRequest{Path: extraFile, Content: "extra"}); rpcErr != nil {
		t.Fatalf("write inside additional dir failed: %+v", rpcErr)
	}
	readResp, rpcErr := fs.ReadTextFile(ReadTextFileRequest{Path: extraFile})
	if rpcErr != nil || readResp.Content != "extra" {
		t.Fatalf("read inside additional dir failed: resp=%+v err=%+v", readResp, rpcErr)
	}

	if _, rpcErr := fs.ReadTextFile(ReadTextFileRequest{Path: outsideFile}); rpcErr == nil {
		t.Fatalf("expected outside file read to be rejected")
	}
	if _, rpcErr := fs.ReadTextFile(ReadTextFileRequest{Path: filepath.Join(escapeLink, "secret.txt")}); rpcErr == nil {
		t.Fatalf("expected symlink escape out of additional dir to be rejected")
	}
	if _, rpcErr := fs.WriteTextFile(WriteTextFileRequest{Path: filepath.Join(escapeLink, "new.txt"), Content: "bad"}); rpcErr == nil {
		t.Fatalf("expected symlink escape write out of additional dir to be rejected")
	}

	terms := NewClientTerminals(root)
	terms.AdditionalDirs = []string{extra}
	if _, rpcErr := terms.resolveCwd(root); rpcErr != nil {
		t.Fatalf("resolveCwd primary root: %+v", rpcErr)
	}
	if _, rpcErr := terms.resolveCwd(extra); rpcErr != nil {
		t.Fatalf("resolveCwd additional dir: %+v", rpcErr)
	}
	if _, rpcErr := terms.resolveCwd(outside); rpcErr == nil {
		t.Fatalf("expected resolveCwd outside dir to be rejected")
	}
	if _, rpcErr := terms.resolveCwd(escapeLink); rpcErr == nil {
		t.Fatalf("expected resolveCwd symlink escape to be rejected")
	}
}

func startInMemoryACPAgent(t *testing.T, advertiseAdditionalDirs bool) (*Transport, func() NewSessionRequest) {
	t.Helper()
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()

	var mu sync.Mutex
	var captured NewSessionRequest

	go func() {
		defer agentToClientW.Close()
		scanner := bufio.NewScanner(clientToAgentR)
		for scanner.Scan() {
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      any             `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				continue
			}
			var result any
			switch req.Method {
			case MethodInitialize:
				if advertiseAdditionalDirs {
					result = json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"additionalDirectories":{}}}}`)
				} else {
					result = json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{}}}`)
				}
			case MethodSessionNew:
				var ns NewSessionRequest
				_ = json.Unmarshal(req.Params, &ns)
				mu.Lock()
				captured = ns
				mu.Unlock()
				result = NewSessionResponse{SessionID: "sess_test_1"}
			case MethodSessionPrompt:
				result = PromptResponse{StopReason: StopReasonEndTurn}
			default:
				result = map[string]any{}
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  result,
			}
			line, _ := json.Marshal(resp)
			_, _ = agentToClientW.Write(append(line, '\n'))
		}
	}()

	tr := NewTransport(agentToClientR, clientToAgentW)
	t.Cleanup(func() {
		_ = clientToAgentW.Close()
		_ = agentToClientR.Close()
		_ = tr.Close()
	})
	return tr, func() NewSessionRequest {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
}

func TestClientNewSessionAdditionalDirectoriesCapability(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cwd := t.TempDir()
	extra := t.TempDir()

	trSupported, getReqSupported := startInMemoryACPAgent(t, true)
	cSupported := NewClient(trSupported, ClientOptions{ClientInfo: Implementation{Name: "xocode", Version: "test"}})
	cSupported.Start()
	if _, err := cSupported.Initialize(ctx); err != nil {
		t.Fatalf("Initialize supported: %v", err)
	}
	if _, err := cSupported.NewSession(ctx, cwd, nil, extra); err != nil {
		t.Fatalf("NewSession supported: %v", err)
	}
	if got := getReqSupported().AdditionalDirectories; !slices.Equal(got, []string{extra}) {
		t.Fatalf("expected additionalDirectories [%q], got %v", extra, got)
	}

	trUnsupported, getReqUnsupported := startInMemoryACPAgent(t, false)
	cUnsupported := NewClient(trUnsupported, ClientOptions{ClientInfo: Implementation{Name: "xocode", Version: "test"}})
	cUnsupported.Start()
	if _, err := cUnsupported.Initialize(ctx); err != nil {
		t.Fatalf("Initialize unsupported: %v", err)
	}
	if _, err := cUnsupported.NewSession(ctx, cwd, nil, extra); err != nil {
		t.Fatalf("NewSession unsupported: %v", err)
	}
	if got := getReqUnsupported().AdditionalDirectories; len(got) != 0 {
		t.Fatalf("expected additionalDirectories omitted when unsupported, got %v", got)
	}
}

func TestACPAdapterWarnsWhenAdditionalDirectoriesUnsupported(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cwd := t.TempDir()
	extra := t.TempDir()
	tr, _ := startInMemoryACPAgent(t, false)
	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "test"},
		ClientFS:   &ClientFS{RootDir: cwd, AdditionalDirs: []string{extra}},
	})
	client.Start()
	initResp, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	sessID := domain.NewProviderSessionID()
	s := &Session{
		id:            sessID,
		driver:        domain.DriverACP,
		instanceID:    "acp-test",
		cwd:           cwd,
		threadID:      domain.NewThreadID(),
		client:        client,
		initResp:      initResp,
		runtimePolicy: provider.RuntimePolicy{Cwd: cwd, AdditionalDirs: []string{extra}},
		emitter:       provider.NewEventEmitter(domain.DriverACP, sessID, 32),
		done:          make(chan struct{}),
		turnsByID:     make(map[domain.ProviderTurnID]*turnState),
		pendingPerms:  make(map[domain.RuntimeRequestID]*pendingPermission),
	}
	s.coalescer = provider.NewTextDeltaCoalescer(10*time.Millisecond, s.onCoalescedDelta)
	t.Cleanup(func() {
		s.coalescer.Close()
		s.emitter.Close()
	})

	pt, err := s.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      s.threadID,
		RuntimePolicy: s.runtimePolicy,
	})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}

	if err := s.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:       s.threadID,
		RunID:          domain.NewRunID(),
		AttemptID:      domain.NewRunAttemptID(),
		RootNodeID:     domain.NewNodeID(),
		ProviderThread: pt,
		Message:        provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hi"},
		RuntimePolicy:  s.runtimePolicy,
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var warned bool
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-s.Events():
			if ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemSystemNotice &&
				ev.TurnItem.NoticeLevel == "warning" &&
				strings.Contains(ev.TurnItem.Text, "additionalDirectories") {
				warned = true
			}
			if ev.Type == provider.EventTurnTerminal {
				if !warned {
					t.Fatalf("expected warning SystemNoticeEvent when agent does not advertise additionalDirectories")
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ACP turn completion")
		}
	}
}
