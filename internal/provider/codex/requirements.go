package codex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

var defaultSupportedRuntimeModes = []domain.RuntimeMode{
	domain.RuntimeModeApprovalRequired,
	domain.RuntimeModeAutoAcceptEdits,
	domain.RuntimeModeAuto,
	domain.RuntimeModeFullAccess,
}

type requirementsFile struct {
	AllowedApprovalPolicies *[]string `toml:"allowed_approval_policies"`
	AllowedSandboxModes     *[]string `toml:"allowed_sandbox_modes"`
}

func (a *Adapter) supportedRuntimeModes() []domain.RuntimeMode {
	paths := a.requirementsPaths()
	allowed := slices.Clone(defaultSupportedRuntimeModes)
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				continue
			}
			continue
		}
		var req requirementsFile
		if _, err := toml.Decode(string(data), &req); err != nil {
			return []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
		}
		allowed = filterRuntimeModesByRequirements(allowed, req)
	}
	if len(allowed) == 0 {
		return []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	}
	return allowed
}

func (a *Adapter) requirementsPaths() []string {
	if len(a.cfg.RequirementsPaths) > 0 {
		return slices.Clone(a.cfg.RequirementsPaths)
	}
	var paths []string
	if sysPath := systemRequirementsPath(); sysPath != "" {
		paths = append(paths, sysPath)
	}
	if userPath := userRequirementsPath(a.cfg.Env); userPath != "" {
		paths = append(paths, userPath)
	}
	return paths
}

func systemRequirementsPath() string {
	if runtime.GOOS == "windows" {
		if programData := strings.TrimSpace(os.Getenv("ProgramData")); programData != "" {
			return filepath.Join(programData, "OpenAI", "Codex", "requirements.toml")
		}
		return filepath.Join(`C:\ProgramData`, "OpenAI", "Codex", "requirements.toml")
	}
	return "/etc/codex/requirements.toml"
}

func userRequirementsPath(env []string) string {
	if codexHome := lookupEnv(env, "CODEX_HOME"); codexHome != "" {
		return filepath.Join(codexHome, "requirements.toml")
	}
	if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
		return filepath.Join(codexHome, "requirements.toml")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".codex", "requirements.toml")
	}
	return ""
}

func lookupEnv(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimSpace(strings.TrimPrefix(env[i], prefix))
		}
	}
	return ""
}

func filterRuntimeModesByRequirements(modes []domain.RuntimeMode, req requirementsFile) []domain.RuntimeMode {
	if req.AllowedApprovalPolicies == nil && req.AllowedSandboxModes == nil {
		return modes
	}
	var allowedApprovals map[string]struct{}
	if req.AllowedApprovalPolicies != nil {
		allowedApprovals = make(map[string]struct{}, len(*req.AllowedApprovalPolicies))
		for _, v := range *req.AllowedApprovalPolicies {
			if norm := normalizeRequirementApproval(v); norm != "" {
				allowedApprovals[norm] = struct{}{}
			}
		}
	}
	var allowedSandboxes map[string]struct{}
	if req.AllowedSandboxModes != nil {
		allowedSandboxes = make(map[string]struct{}, len(*req.AllowedSandboxModes))
		for _, v := range *req.AllowedSandboxModes {
			if norm := normalizeRequirementSandbox(v); norm != "" {
				allowedSandboxes[norm] = struct{}{}
			}
		}
	}

	out := make([]domain.RuntimeMode, 0, len(modes))
	for _, mode := range modes {
		approval, sandbox, _ := CodexPolicyParams(provider.RuntimePolicy{RuntimeMode: mode})
		if allowedApprovals != nil {
			if _, ok := allowedApprovals[normalizeRequirementApproval(approval)]; !ok {
				continue
			}
		}
		if allowedSandboxes != nil {
			if _, ok := allowedSandboxes[normalizeRequirementSandbox(sandbox)]; !ok {
				continue
			}
		}
		out = append(out, mode)
	}
	return out
}

func normalizeRequirementApproval(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeRequirementSandbox(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "readonly", "read-only":
		return "read-only"
	case "workspacewrite", "workspace-write":
		return "workspace-write"
	case "dangerfullaccess", "danger-full-access":
		return "danger-full-access"
	default:
		return v
	}
}
