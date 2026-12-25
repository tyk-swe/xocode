package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
)

const textOutputLimit = 1 << 20

func (a *Adapter) GenerateText(ctx context.Context, req provider.TextRequest) (string, error) {
	bin, err := provider.ResolveExecutable(a.cfg.Binary)
	if err != nil {
		return "", err
	}
	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return "", fmt.Errorf("claude text generation: resolve env: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, textArgs(a.cfg.ExtraArgs, req.Model)...)
	cmd.Dir = os.TempDir()
	cmd.Env = isolatedDiscoveryEnv(resolvedEnv)
	cmd.Stdin = strings.NewReader(req.Prompt)
	stdout := &proc.CappedBuffer{Limit: textOutputLimit}
	stderr := &proc.CappedBuffer{Limit: 4096}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	runErr := proc.RunTiedToOwner(cmd)

	var result ResultMessage
	if err := json.Unmarshal([]byte(stdout.String()), &result); err != nil {
		return "", errors.Join(fmt.Errorf("claude text generation: %s", strings.TrimSpace(stderr.String())), runErr, err)
	}
	if failure := ClassifyResultFailure(&result, time.Now(), nil, false); failure != nil {
		return "", fmt.Errorf("claude text generation: %s", failure.Message)
	}
	if runErr != nil {
		return "", fmt.Errorf("claude text generation: %w", runErr)
	}
	return result.Result, nil
}

func textArgs(extraArgs []string, model string) []string {
	args := append(slices.Clone(extraArgs),
		"--print",
		"--output-format", "json",
		"--tools", "",
		"--no-session-persistence",
		"--disable-slash-commands",
		"--settings", `{"disableAllHooks":true}`,
		"--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`,
	)
	if slug := provider.NormalizeModelSlug(model); slug != "" {
		return append(args, "--model", slug)
	}
	return args
}
