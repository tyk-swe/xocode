package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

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

	local := mcp.NewServer(implementation, &mcp.ServerOptions{Instructions: instructions})
	for tool, err := range upstream.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("list xocode tools: %w", err)
		}
		local.AddTool(tool, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return upstream.CallTool(ctx, &mcp.CallToolParams{
				Name:      request.Params.Name,
				Arguments: request.Params.Arguments,
			})
		})
	}
	return local.Run(ctx, &mcp.IOTransport{Reader: in, Writer: out})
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
