package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	bridgeParseErrorLine      = `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` + "\n"
	bridgeInvalidRequestLine  = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}` + "\n"
	maxBridgeLineBytes        = 16 * 1024 * 1024
	bridgeBatchCutoffProtoVer = "2025-06-18"
)

type lockedWriteCloser struct {
	mu             sync.Mutex
	w              io.WriteCloser
	batchForbidden *atomic.Bool
}

func (l *lockedWriteCloser) Write(p []byte) (int, error) {
	if l.batchForbidden != nil {
		var resp struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if json.Unmarshal(bytes.TrimSpace(p), &resp) == nil && resp.Result.ProtocolVersion >= bridgeBatchCutoffProtoVer {
			l.batchForbidden.Store(true)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (l *lockedWriteCloser) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Close()
}

func validBridgeRPCFrame(line []byte, batchForbidden bool) bool {
	if len(line) == 0 {
		return false
	}
	if line[0] == '[' {
		if batchForbidden {
			return false
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(line, &batch); err != nil || len(batch) == 0 {
			return false
		}
		seenIDs := make(map[any]struct{}, len(batch))
		for _, elem := range batch {
			msg, err := jsonrpc.DecodeMessage(elem)
			if err != nil {
				return false
			}
			if req, ok := msg.(*jsonrpc.Request); ok && req.ID.IsValid() {
				key := req.ID.Raw()
				if _, dup := seenIDs[key]; dup {
					return false
				}
				seenIDs[key] = struct{}{}
			}
		}
		return true
	}
	_, err := jsonrpc.DecodeMessage(line)
	return err == nil
}

func readBoundedBridgeLine(r *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var out []byte
	oversized := false
	for {
		frag, err := r.ReadSlice('\n')
		if !oversized {
			if len(out)+len(frag) > maxBytes {
				oversized = true
				out = nil
			} else if len(frag) > 0 {
				out = append(out, frag...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return out, oversized, err
	}
}

type bridgeInputReader struct {
	pr  *io.PipeReader
	src io.Closer
}

func (r *bridgeInputReader) Read(p []byte) (int, error) { return r.pr.Read(p) }

func (r *bridgeInputReader) Close() error {
	prErr := r.pr.Close()
	srcErr := r.src.Close()
	if prErr != nil {
		return prErr
	}
	return srcErr
}

func filterBridgeInput(in io.ReadCloser, out io.Writer, batchForbidden *atomic.Bool) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		reader := bufio.NewReaderSize(in, 64*1024)
		for {
			line, oversized, err := readBoundedBridgeLine(reader, maxBridgeLineBytes)
			if oversized {
				if _, writeErr := out.Write([]byte(bridgeParseErrorLine)); writeErr != nil {
					return
				}
			} else if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				switch {
				case !json.Valid(trimmed):
					if _, writeErr := out.Write([]byte(bridgeParseErrorLine)); writeErr != nil {
						return
					}
				case !validBridgeRPCFrame(trimmed, batchForbidden != nil && batchForbidden.Load()):
					if _, writeErr := out.Write([]byte(bridgeInvalidRequestLine)); writeErr != nil {
						return
					}
				default:
					frame := make([]byte, len(trimmed)+1)
					copy(frame, trimmed)
					frame[len(trimmed)] = '\n'
					if _, writeErr := pw.Write(frame); writeErr != nil {
						return
					}
				}
			}
			if err != nil {
				if err != io.EOF {
					_ = pw.CloseWithError(err)
				}
				return
			}
		}
	}()
	return &bridgeInputReader{pr: pr, src: in}
}

type authorized struct {
	header   string
	exposure string
	base     http.RoundTripper
}

func (a authorized) RoundTrip(request *http.Request) (*http.Response, error) {
	signed := request.Clone(request.Context())
	signed.Header.Set("Authorization", a.header)
	if a.exposure != "" {
		signed.Header.Set(provider.ToolExposureHeader, a.exposure)
	}
	return a.base.RoundTrip(signed)
}

func loopbackTransport() http.RoundTripper {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.Proxy = nil
		return cloned
	}
	return &http.Transport{Proxy: nil}
}

func Bridge(ctx context.Context, server provider.ToolServer, in io.ReadCloser, out io.WriteCloser) error {
	client := mcp.NewClient(implementation, nil)
	upstream, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL,
		HTTPClient: &http.Client{Transport: authorized{
			header:   server.Authorization(),
			exposure: server.ExposureMode,
			base:     loopbackTransport(),
		}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return fmt.Errorf("reach the xocode tool server: %w", err)
	}
	defer func() { _ = upstream.Close() }()

	bridge := &toolBridge{
		local:    mcp.NewServer(implementation, &mcp.ServerOptions{Instructions: instructions}),
		upstream: upstream,
		deferred: server.ExposureMode == "deferred",
		loaded:   make(map[string]bool),
	}
	if err := bridge.refresh(ctx); err != nil {
		return err
	}
	var batchForbidden atomic.Bool
	safeOut := &lockedWriteCloser{w: out, batchForbidden: &batchForbidden}
	filteredIn := filterBridgeInput(in, safeOut, &batchForbidden)
	return bridge.local.Run(ctx, &mcp.IOTransport{Reader: filteredIn, Writer: safeOut})
}

type toolBridge struct {
	local    *mcp.Server
	upstream *mcp.ClientSession
	deferred bool
	mu       sync.Mutex
	loaded   map[string]bool
}

func (b *toolBridge) refresh(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for tool, err := range b.upstream.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("list xocode tools: %w", err)
		}
		if !b.loaded[tool.Name] {
			b.local.AddTool(tool, b.call)
			b.loaded[tool.Name] = true
		}
	}
	return nil
}

func (b *toolBridge) call(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	result, err := b.upstream.CallTool(ctx, &mcp.CallToolParams{
		Name:      request.Params.Name,
		Arguments: request.Params.Arguments,
	})
	if err != nil || result.IsError || !b.deferred || request.Params.Name != ToolSearchName {
		return result, err
	}
	if err := b.refresh(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func CallOnce(ctx context.Context, server provider.ToolServer, toolName, argsJSON string) (string, error) {
	client := mcp.NewClient(implementation, nil)
	upstream, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL,
		HTTPClient: &http.Client{Transport: authorized{
			header:   server.Authorization(),
			exposure: server.ExposureMode,
			base:     loopbackTransport(),
		}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("reach the xocode tool server: %w", err)
	}
	defer func() { _ = upstream.Close() }()

	var args map[string]json.RawMessage
	if argsJSON != "" && argsJSON != "{}" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", fmt.Errorf("invalid JSON arguments: %w", err)
		}
	}
	res, err := upstream.CallTool(ctx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
