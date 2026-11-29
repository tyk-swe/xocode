package acp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ProbeResult reports the outcome of a passive ACP binary availability check.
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

	if strings.ContainsRune(cmd, filepath.Separator) || strings.ContainsRune(cmd, '/') {
		info, err := os.Stat(cmd)
		if err != nil {
			return ProbeResult{Available: false, Reason: fmt.Sprintf("command %q not found: %v", cmd, err)}
		}
		if info.IsDir() {
			return ProbeResult{Available: false, Reason: fmt.Sprintf("command %q is a directory", cmd)}
		}
		if info.Mode()&0o111 == 0 {
			return ProbeResult{Available: false, Reason: fmt.Sprintf("command %q is not executable", cmd)}
		}
		abs, err := filepath.Abs(cmd)
		if err != nil {
			abs = cmd
		}
		return ProbeResult{Available: true, ResolvedPath: abs}
	}

	resolved, err := exec.LookPath(cmd)
	if err != nil {
		return ProbeResult{Available: false, Reason: fmt.Sprintf("command %q not found on PATH", cmd)}
	}
	return ProbeResult{Available: true, ResolvedPath: resolved}
}
