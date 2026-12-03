package provider

import "github.com/tyk-swe/xocode/internal/domain"

const (
	ToolServerName       = "xo-code"
	ToolDirectServerName = "xo-code-direct"
	ToolExposureHeader   = "xo-tool-exposure"
	ToolExposureEnv      = "XO_TOOL_EXPOSURE"
	ToolServerURLEnv     = "XOCODE_MCP_URL"
	ToolServerTokenEnv   = "XOCODE_MCP_TOKEN"
	ACPMCPBinEnv         = "XOCODE_ACP_MCP_BIN"
	ToolConfigPattern    = "mcp-*.json"
)

type ToolServer struct {
	URL                string
	Token              string
	Bridge             []string
	ConfigDir          string
	UserServers        []domain.ResolvedMCPServer
	DisabledSkills     []string
	ToolsFingerprint   string
	ExposureMode       string
	ForgeAvailable     bool
	IsSubagent         bool
	CustomInstructions string
}

func (s ToolServer) Authorization() string {
	return "Bearer " + s.Token
}
