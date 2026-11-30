package provider

const (
	ToolServerName     = "xocode"
	ToolServerURLEnv   = "XOCODE_MCP_URL"
	ToolServerTokenEnv = "XOCODE_MCP_TOKEN"
	ToolConfigPattern  = "mcp-*.json"
)

type ToolServer struct {
	URL       string
	Token     string
	Bridge    []string
	ConfigDir string
}

func (s ToolServer) Authorization() string {
	return "Bearer " + s.Token
}
