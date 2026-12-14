package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/provider"
)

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
	return bridge.local.Run(ctx, &mcp.IOTransport{Reader: in, Writer: out})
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
