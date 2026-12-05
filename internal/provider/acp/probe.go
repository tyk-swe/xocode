package acp

import (
	"context"
	"strings"

	"github.com/tyk-swe/xocode/internal/provider"
)

type ProbeResult struct {
	Available    bool
	ResolvedPath string
	Reason       string
}

// ProbeBinary passively checks that the configured ACP command exists and is
// executable on PATH (or at its explicit path) WITHOUT spawning the agent process,
// starting MCP servers, running hooks, or launching any login flow.
func ProbeBinary(ctx context.Context, command string) ProbeResult {
	if err := ctx.Err(); err != nil {
		return ProbeResult{Available: false, Reason: err.Error()}
	}
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return ProbeResult{Available: false, Reason: "no ACP command configured"}
	}

	resolved, err := provider.ResolveExecutable(cmd)
	if err != nil {
		return ProbeResult{Available: false, Reason: err.Error()}
	}
	return ProbeResult{Available: true, ResolvedPath: resolved}
}
