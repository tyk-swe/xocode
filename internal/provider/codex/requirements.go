package codex

import (
	"errors"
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
	path    string
	exists  bool
	statErr bool
	modNS   int64
	size    int64
	mode    os.FileMode
}

type requirementsState struct {
	modes            []domain.RuntimeMode
	allowedSandboxes map[string]struct{}
	failClosed       bool
}

func (r requirementsState) allowsSandbox(mode string) bool {
	norm := normalizeRequirementSandbox(mode)
	if r.failClosed {
		return norm == "read-only"
	}
	if r.allowedSandboxes == nil {
		return true
	}
	_, ok := r.allowedSandboxes[norm]
	return ok
}

type requirementsCache struct {
	mu     sync.Mutex
	stamps []requirementsFileStamp
	state  requirementsState
	valid  bool
}

func (a *Adapter) supportedRuntimeModes() []domain.RuntimeMode {
	return filterRuntimeModesByCeiling(a.effectiveRequirements().modes, a.cfg.MaxRuntimeMode)
}

func filterRuntimeModesByCeiling(modes []domain.RuntimeMode, ceiling domain.RuntimeMode) []domain.RuntimeMode {
	if ceiling == "" {
		return slices.Clone(modes)
	}
	out := make([]domain.RuntimeMode, 0, len(modes))
	for _, mode := range modes {
		if !domain.IsRuntimeModeAbove(mode, ceiling) {
			out = append(out, mode)
		}
	}
	if len(out) == 0 {
		return []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	}
	return out
}

func (a *Adapter) allowsSandboxMode(mode string) bool {
	return a.effectiveRequirements().allowsSandbox(mode)
}

func (a *Adapter) effectiveRequirements() requirementsState {
	paths := a.requirementsPaths()
	stamps := make([]requirementsFileStamp, 0, len(paths))
	for _, rawPath := range paths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			continue
		}
		stamp := requirementsFileStamp{path: path}
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			stamp.exists = true
			stamp.modNS = info.ModTime().UnixNano()
			stamp.size = info.Size()
			stamp.mode = info.Mode()
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			stamp.statErr = true
		}
		stamps = append(stamps, stamp)
	}

	a.reqCache.mu.Lock()
	if a.reqCache.valid && slices.Equal(a.reqCache.stamps, stamps) {
		cached := a.reqCache.state
		a.reqCache.mu.Unlock()
		return cached
	}
	a.reqCache.mu.Unlock()

	var (
		allowedApprovals map[string]struct{}
		allowedSandboxes map[string]struct{}
		failClosed       bool
	)
	for i := range stamps {
		stamp := stamps[i]
		if stamp.statErr {
			failClosed = true
			break
		}
		if !stamp.exists {
			continue
		}
		data, err := os.ReadFile(stamp.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				stamps[i] = requirementsFileStamp{path: stamp.path}
				continue
			}
			failClosed = true
			break
		}
		var req requirementsFile
		if _, err := toml.Decode(string(data), &req); err != nil {
			failClosed = true
			break
		}
		if req.AllowedApprovalPolicies != nil {
			fileApprovals := make(map[string]struct{}, len(*req.AllowedApprovalPolicies))
			for _, v := range *req.AllowedApprovalPolicies {
				if norm := normalizeRequirementApproval(v); norm != "" {
					fileApprovals[norm] = struct{}{}
				}
			}
			allowedApprovals = intersectRequirementSets(allowedApprovals, fileApprovals)
		}
		if req.AllowedSandboxModes != nil {
			fileSandboxes := make(map[string]struct{}, len(*req.AllowedSandboxModes))
			for _, v := range *req.AllowedSandboxModes {
				if norm := normalizeRequirementSandbox(v); norm != "" {
					fileSandboxes[norm] = struct{}{}
				}
			}
			allowedSandboxes = intersectRequirementSets(allowedSandboxes, fileSandboxes)
		}
	}

	state := requirementsState{
		allowedSandboxes: allowedSandboxes,
		failClosed:       failClosed,
	}
	if failClosed {
		state.modes = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	} else {
		allowed := filterRuntimeModes(defaultSupportedRuntimeModes, allowedApprovals, state)
		if len(allowed) == 0 {
			allowed = []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
		}
		state.modes = allowed
	}

	a.reqCache.mu.Lock()
	a.reqCache.stamps = stamps
	a.reqCache.state = state
	a.reqCache.valid = true
	a.reqCache.mu.Unlock()
	return state
}

func intersectRequirementSets(existing, incoming map[string]struct{}) map[string]struct{} {
	if existing == nil {
		return incoming
	}
	out := make(map[string]struct{}, min(len(existing), len(incoming)))
	for k := range existing {
		if _, ok := incoming[k]; ok {
			out[k] = struct{}{}
		}
	}
	return out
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

func filterRuntimeModes(modes []domain.RuntimeMode, allowedApprovals map[string]struct{}, state requirementsState) []domain.RuntimeMode {
	if allowedApprovals == nil && state.allowedSandboxes == nil {
		return slices.Clone(modes)
	}
	allowWorkspaceWrite := state.allowsSandbox("workspace-write")
	out := make([]domain.RuntimeMode, 0, len(modes))
	for _, mode := range modes {
		policy := provider.RuntimePolicy{RuntimeMode: mode}
		approval, threadSandbox, _ := CodexPolicyParams(policy)
		if allowedApprovals != nil {
			if _, ok := allowedApprovals[normalizeRequirementApproval(approval)]; !ok {
				continue
			}
		}
		if state.allowedSandboxes != nil {
			if !state.allowsSandbox(threadSandbox) {
				continue
			}
			effectiveTurnSandbox := turnSandbox(policy, approval, threadSandbox, allowWorkspaceWrite)
			if !state.allowsSandbox(effectiveTurnSandbox) {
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
