package mcpserver

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tyk-swe/xocode/internal/provider"
)

type authorized struct {
	header string
	base   http.RoundTripper
}

func (a authorized) RoundTrip(request *http.Request) (*http.Response, error) {
	signed := request.Clone(request.Context())
	signed.Header.Set("Authorization", a.header)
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

func connect(ctx context.Context, server provider.ToolServer) (*mcp.ClientSession, error) {
	client := mcp.NewClient(implementation, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             server.URL,
		HTTPClient:           &http.Client{Transport: authorized{header: server.Authorization(), base: loopbackTransport()}},
		DisableStandaloneSSE: true,
	}, nil)
}

func Bridge(ctx context.Context, server provider.ToolServer, in io.ReadCloser, out io.WriteCloser) error {
	upstream, err := connect(ctx, server)
	if err != nil {
		return fmt.Errorf("reach the xocode tool server: %w", err)
	}
	defer func() { _ = upstream.Close() }()

	local := mcp.NewServer(implementation, nil)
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
