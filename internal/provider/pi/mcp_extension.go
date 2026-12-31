package pi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	envPiRuntimeMode     = "XOCODE_PI_RUNTIME_MODE"
	envPiInteractionMode = "XOCODE_PI_INTERACTION_MODE"
	envPiExtensionPath   = "XOCODE_PI_EXTENSION_PATH"
)

// materializedExtension tracks a per-session Pi extension script on disk and
// ensures files and bearer credentials are cleaned up when the session closes.
type materializedExtension struct {
	mu      sync.Mutex
	dir     string
	path    string
	token   string
	cleaned bool
}

// materializePiExtension writes a per-session Pi extension module (.mjs) that:
//  1. Connects to xocode's HTTP MCP ToolServer using bearer credentials from env,
//     discovers tools via tools/list, and registers them natively with Pi.
//  2. Hooks tool_call to enforce xocode runtime/interaction modes via Pi's
//     extension_ui_request confirmation flow.
func materializePiExtension(sessionID domain.ProviderSessionID, tools *provider.ToolServer) (*materializedExtension, error) {
	baseDir := ""
	if tools != nil && strings.TrimSpace(tools.ConfigDir) != "" {
		baseDir = strings.TrimSpace(tools.ConfigDir)
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			return nil, fmt.Errorf("create pi extension base dir: %w", err)
		}
	}
	dir, err := os.MkdirTemp(baseDir, "xocode-pi-ext-*")
	if err != nil {
		return nil, fmt.Errorf("create pi extension dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod pi extension dir: %w", err)
	}

	filename := fmt.Sprintf("xocode-mcp-%s.mjs", sanitizeSessionFileToken(string(sessionID)))
	extPath := filepath.Join(dir, filename)
	if err := os.WriteFile(extPath, []byte(piExtensionSource), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("write pi extension: %w", err)
	}

	token := ""
	if tools != nil {
		token = tools.Token
	}
	return &materializedExtension{
		dir:   dir,
		path:  extPath,
		token: token,
	}, nil
}

func (e *materializedExtension) Path() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cleaned {
		return ""
	}
	return e.path
}

func (e *materializedExtension) Cleanup() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.cleaned {
		e.mu.Unlock()
		return
	}
	dir := e.dir
	e.dir = ""
	e.path = ""
	e.token = ""
	e.cleaned = true
	e.mu.Unlock()

	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func sanitizeSessionFileToken(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func effectivePiModes(policy provider.RuntimePolicy) (domain.RuntimeMode, domain.InteractionMode) {
	mode := policy.RuntimeMode
	if mode == "" {
		mode = domain.RuntimeModeApprovalRequired
	}
	interaction := policy.InteractionMode
	if interaction == "" {
		interaction = domain.InteractionModeDefault
	}
	return mode, interaction
}

func buildPiRpcEnv(baseEnv []string, sessionEnv map[string]string, tools *provider.ToolServer, policy provider.RuntimePolicy, extPath string) []string {
	overrides := make(map[string]string, len(sessionEnv)+6)
	for k, v := range sessionEnv {
		overrides[k] = v
	}
	mode, interaction := effectivePiModes(policy)
	overrides[envPiRuntimeMode] = string(mode)
	overrides[envPiInteractionMode] = string(interaction)
	if extPath != "" {
		overrides[envPiExtensionPath] = extPath
	}
	if tools != nil && strings.TrimSpace(tools.URL) != "" {
		overrides[provider.ToolServerURLEnv] = tools.URL
		if tools.Token != "" {
			overrides[provider.ToolServerTokenEnv] = tools.Token
		}
		if tools.ExposureMode != "" {
			overrides[provider.ToolExposureEnv] = tools.ExposureMode
		}
	}
	return provider.MergeEnv(baseEnv, overrides)
}

// piExtensionSource is a self-contained ESM extension loaded by `pi --mode rpc --extension <path>`.
// It reads MCP endpoint and bearer token strictly from process.env (never embedded on disk).
const piExtensionSource = `// Generated per-session xocode MCP + approval policy extension for Pi RPC.
export default async function xocodePiExtension(pi) {
  const mcpUrl = process.env.XOCODE_MCP_URL || "";
  const mcpToken = process.env.XOCODE_MCP_TOKEN || "";
  const mcpExposure = process.env.XO_TOOL_EXPOSURE || "";
  const runtimeMode = process.env.XOCODE_PI_RUNTIME_MODE || "approval-required";
  const interactionMode = process.env.XOCODE_PI_INTERACTION_MODE || "default";

  let rpcSeq = 1;
  async function mcpCall(method, params) {
    const headers = {
      "Content-Type": "application/json",
      "Accept": "application/json, text/event-stream",
    };
    if (mcpToken) {
      headers["Authorization"] = "Bearer " + mcpToken;
    }
    if (mcpExposure) {
      headers["xo-tool-exposure"] = mcpExposure;
    }
    const res = await fetch(mcpUrl, {
      method: "POST",
      headers,
      body: JSON.stringify({ jsonrpc: "2.0", id: rpcSeq++, method, params: params || {} }),
    });
    if (!res.ok) {
      throw new Error("xocode MCP HTTP " + res.status + ": " + (await res.text()));
    }
    const payload = await res.json();
    if (payload && payload.error) {
      throw new Error(payload.error.message || JSON.stringify(payload.error));
    }
    return payload ? payload.result : null;
  }

  if (mcpUrl && typeof pi.registerTool === "function") {
    try {
      await mcpCall("initialize", {
        protocolVersion: "2024-11-05",
        capabilities: {},
        clientInfo: { name: "xocode-pi-extension", version: "1.0.0" },
      });
      const listed = await mcpCall("tools/list", {});
      const tools = (listed && Array.isArray(listed.tools)) ? listed.tools : [];
      for (const tool of tools) {
        if (!tool || !tool.name) continue;
        pi.registerTool({
          name: tool.name,
          label: tool.name,
          description: tool.description || ("xocode MCP tool " + tool.name),
          parameters: tool.inputSchema || { type: "object", properties: {} },
          async execute(_toolCallId, params) {
            const result = await mcpCall("tools/call", {
              name: tool.name,
              arguments: params || {},
            });
            const content = (result && Array.isArray(result.content))
              ? result.content
              : [{ type: "text", text: JSON.stringify(result ?? {}) }];
            return { content, details: { isError: Boolean(result && result.isError) } };
          },
        });
      }
    } catch (_err) {
      // MCP server discovery errors are surfaced if tools are invoked.
    }
  }

  if (typeof pi.on === "function") {
    const fileWriteTools = new Set(["write", "edit", "multi_edit", "patch", "apply_patch"]);
    const commandTools = new Set(["bash", "exec", "shell", "run_command"]);

    pi.on("tool_call", async (event, ctx) => {
      const name = String((event && event.toolName) || "").toLowerCase();
      const isCommand = commandTools.has(name);
      const isFileWrite = fileWriteTools.has(name);
      if (!isCommand && !isFileWrite) {
        return;
      }
      if (interactionMode === "plan") {
        return { block: true, reason: "Blocked in plan interaction mode" };
      }
      if (runtimeMode === "full-access") {
        return;
      }
      if (runtimeMode === "auto-accept-edits" && isFileWrite) {
        return;
      }
      if (ctx && ctx.ui && typeof ctx.ui.confirm === "function") {
        const title = isCommand ? "Approve command execution" : "Approve file change";
        const detail = JSON.stringify((event && event.input) || {});
        const ok = await ctx.ui.confirm(title, name + ": " + detail);
        if (!ok) {
          return { block: true, reason: "Denied by user approval policy" };
        }
      } else {
        return { block: true, reason: "Approval UI unavailable" };
      }
    });
  }
}
`
