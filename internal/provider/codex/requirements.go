package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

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

type requirementsFileStamp struct {
	path   string
	exists bool
	modNS  int64
	size   int64
}

type requirementsCache struct {
	mu     sync.Mutex
	stamps []requirementsFileStamp
	modes  []domain.RuntimeMode
	valid  bool
}

func (a *Adapter) supportedRuntimeModes() []domain.RuntimeMode {
	paths := a.requirementsPaths()
	stamps := make([]requirementsFileStamp, 0, len(paths))
	for _, rawPath := range paths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			continue
		}
		stamp := requirementsFileStamp{path: path}
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			stamp.exists = true
			stamp.modNS = info.ModTime().UnixNano()
			stamp.size = info.Size()
		}
		stamps = append(stamps, stamp)
	}

	a.reqCache.mu.Lock()
	if a.reqCache.valid && slices.Equal(a.reqCache.stamps, stamps) {
		cached := slices.Clone(a.reqCache.modes)
		a.reqCache.mu.Unlock()
		return cached
	}
	a.reqCache.mu.Unlock()

	allowed := slices.Clone(defaultSupportedRuntimeModes)
	for _, stamp := range stamps {
		if !stamp.exists {
			continue
		}
		data, err := os.ReadFile(stamp.path)
		if err != nil {
			continue
		}
		var req requirementsFile
		if _, err := toml.Decode(string(data), &req); err != nil {
			allowed = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
			break
		}
		allowed = filterRuntimeModesByRequirements(allowed, req)
	}
	if len(allowed) == 0 {
		allowed = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	}

	a.reqCache.mu.Lock()
	a.reqCache.stamps = stamps
	a.reqCache.modes = slices.Clone(allowed)
	a.reqCache.valid = true
	a.reqCache.mu.Unlock()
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
	if home := lookupHomeDir(env); home != "" {
		return filepath.Join(home, ".codex", "requirements.toml")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".codex", "requirements.toml")
	}
	return ""
}

func lookupHomeDir(env []string) string {
	if runtime.GOOS == "windows" {
		if home := lookupEnv(env, "USERPROFILE"); home != "" {
			return home
		}
		return lookupEnv(env, "HOME")
	}
	if home := lookupEnv(env, "HOME"); home != "" {
		return home
	}
	return lookupEnv(env, "USERPROFILE")
}

func lookupEnv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if !ok {
			continue
		}
		if k == key || (runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			return strings.TrimSpace(v)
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
