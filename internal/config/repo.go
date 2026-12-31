package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	RepoConfigFileName = "xocode.toml"
	MaxRepoScripts     = 50
)

type RepoScriptConfig struct {
	Name         string `toml:"name" json:"name"`
	Command      string `toml:"command" json:"command"`
	Setup        bool   `toml:"setup,omitempty" json:"setup,omitempty"`
	Settle       bool   `toml:"settle,omitempty" json:"settle,omitempty"`
	Async        bool   `toml:"async,omitempty" json:"async,omitempty"`
	StopOnSettle bool   `toml:"stop_on_settle,omitempty" json:"stopOnSettle,omitempty"`
}

type RepoInstructions struct {
	Inline string   `json:"inline,omitempty"`
	Globs  []string `json:"globs,omitempty"`
}

func (r RepoInstructions) IsEmpty() bool {
	return strings.TrimSpace(r.Inline) == "" && len(r.Globs) == 0
}

func (r *RepoInstructions) UnmarshalTOML(v any) error {
	switch raw := v.(type) {
	case string:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			*r = RepoInstructions{}
			return nil
		}
		if looksLikeInstructionPath(trimmed) {
			*r = RepoInstructions{Globs: []string{trimmed}}
			return nil
		}
		*r = RepoInstructions{Inline: trimmed}
		return nil
	case []any:
		globs := make([]string, 0, len(raw))
		for i, item := range raw {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("xocode.toml instructions[%d] must be a string", i)
			}
			globs = append(globs, strings.TrimSpace(s))
		}
		*r = RepoInstructions{Globs: globs}
		return nil
	default:
		return fmt.Errorf("xocode.toml instructions must be a string or array of strings")
	}
}

func (r RepoInstructions) MarshalTOML() ([]byte, error) {
	inline := strings.TrimSpace(r.Inline)
	if inline != "" && len(r.Globs) > 0 {
		return nil, fmt.Errorf("xocode.toml instructions cannot specify both inline text and file patterns")
	}
	if len(r.Globs) > 0 {
		return encodeTOMLValue(r.Globs)
	}
	return encodeTOMLValue(inline)
}

func encodeTOMLValue(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(struct{ V any }{V: v}); err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(buf.String())
	val, ok := strings.CutPrefix(raw, "V = ")
	if !ok {
		return nil, fmt.Errorf("encode TOML value: unexpected encoder output %q", raw)
	}
	return []byte(val), nil
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 2 || s[1] != ':' {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func looksLikeInstructionPath(s string) bool {
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	if strings.Contains(s, "://") {
		return false
	}
	if s == ".." || s == "~" ||
		strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, ".\\") ||
		strings.HasPrefix(s, "../") || strings.HasPrefix(s, "..\\") ||
		strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "~\\") ||
		filepath.VolumeName(s) != "" || hasWindowsDrivePrefix(s) {
		return true
	}
	if strings.ContainsAny(s, "/\\") || strings.Contains(s, "**") || strings.HasPrefix(s, "*.") {
		return true
	}
	lower := strings.ToLower(s)
	return strings.HasSuffix(lower, ".md") ||
		strings.HasSuffix(lower, ".markdown") ||
		strings.HasSuffix(lower, ".txt") ||
		strings.HasSuffix(lower, ".mdc")
}

func validateInstructionGlob(pattern string) error {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return fmt.Errorf("xocode.toml instructions pattern must not be empty")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") || strings.HasPrefix(trimmed, "~") || filepath.VolumeName(trimmed) != "" || hasWindowsDrivePrefix(trimmed) {
		return fmt.Errorf("xocode.toml instructions pattern %q must be a repository-relative path", pattern)
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return fmt.Errorf("xocode.toml instructions pattern %q must stay within the repository", pattern)
		}
		if seg == "" || seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("xocode.toml instructions pattern %q is invalid: %w", pattern, err)
		}
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("xocode.toml instructions pattern %q must stay within the repository", pattern)
	}
	return nil
}

type RepoConfig struct {
	DefaultProvider        domain.ProviderInstanceID `toml:"default_provider,omitempty" json:"defaultProvider,omitempty"`
	DefaultModel           string                    `toml:"default_model,omitempty" json:"defaultModel,omitempty"`
	DefaultUseWorktree     *bool                     `toml:"default_use_worktree,omitempty" json:"defaultUseWorktree,omitempty"`
	DefaultStartFromOrigin *bool                     `toml:"default_start_from_origin,omitempty" json:"defaultStartFromOrigin,omitempty"`
	WorktreeSubmodules     *bool                     `toml:"worktree_submodules,omitempty" json:"worktreeSubmodules,omitempty"`
	WorktreeSparsePatterns string                    `toml:"worktree_sparse_patterns_path,omitempty" json:"worktreeSparsePatternsPath,omitempty"`
	GitHubAccount          string                    `toml:"github_account,omitempty" json:"githubAccount,omitempty"`
	Instructions           RepoInstructions          `toml:"instructions,omitempty" json:"instructions,omitempty"`
	Scripts                []RepoScriptConfig        `toml:"scripts,omitempty" json:"scripts,omitempty"`
	Hooks                  []HookConfig              `toml:"hooks,omitempty" json:"hooks,omitempty"`
	PermissionRules        []domain.PermissionRule   `toml:"permission_rules,omitempty" json:"permissionRules,omitempty"`
}

func RepoConfigPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, RepoConfigFileName)
}

func (r RepoConfig) ToProjectScripts() []domain.ProjectScript {
	if len(r.Scripts) == 0 {
		return nil
	}
	out := make([]domain.ProjectScript, len(r.Scripts))
	for i, s := range r.Scripts {
		out[i] = domain.ProjectScript{
			Name:         strings.TrimSpace(s.Name),
			Command:      strings.TrimSpace(s.Command),
			Setup:        s.Setup,
			Settle:       s.Settle,
			Async:        s.Async,
			StopOnSettle: s.StopOnSettle,
		}
	}
	return out
}

func (r RepoConfig) NormalizedPermissionRules() []domain.PermissionRule {
	if len(r.PermissionRules) == 0 {
		return nil
	}
	out := make([]domain.PermissionRule, len(r.PermissionRules))
	for i, rule := range r.PermissionRules {
		out[i] = rule.Normalized()
	}
	return out
}

func (r RepoConfig) AllowPermissionRules() []domain.PermissionRule {
	var out []domain.PermissionRule
	for _, rule := range r.PermissionRules {
		norm := rule.Normalized()
		if norm.Action == domain.PermissionRuleAllow {
			out = append(out, norm)
		}
	}
	return out
}

func (r RepoConfig) HasAllowPermissionRules() bool {
	return len(r.AllowPermissionRules()) > 0
}

func RepoScriptsHash(scripts []domain.ProjectScript) (string, error) {
	if len(scripts) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(scripts)
	if err != nil {
		return "", err
	}
	return HashBytes(raw), nil
}

func RepoTrustHash(scripts []domain.ProjectScript, hooks []HookConfig, githubAccount string, rules []domain.PermissionRule) (string, error) {
	trimmedAccount := strings.TrimSpace(githubAccount)
	var allowRules []domain.PermissionRule
	for _, rule := range rules {
		norm := rule.Normalized()
		if norm.Action == domain.PermissionRuleAllow {
			allowRules = append(allowRules, norm)
		}
	}
	if len(scripts) == 0 && len(hooks) == 0 && trimmedAccount == "" && len(allowRules) == 0 {
		return "", nil
	}
	if len(hooks) == 0 && trimmedAccount == "" && len(allowRules) == 0 {
		return RepoScriptsHash(scripts)
	}
	payload := struct {
		Scripts       []domain.ProjectScript  `json:"scripts,omitempty"`
		Hooks         []HookConfig            `json:"hooks,omitempty"`
		GitHubAccount string                  `json:"githubAccount,omitempty"`
		AllowRules    []domain.PermissionRule `json:"allowRules,omitempty"`
	}{
		Scripts:       scripts,
		Hooks:         NormalizeHooks(hooks),
		GitHubAccount: trimmedAccount,
		AllowRules:    allowRules,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return HashBytes(raw), nil
}
func ValidateRepoConfig(cfg RepoConfig) error {
	if len(cfg.Scripts) > MaxRepoScripts {
		return fmt.Errorf("xocode.toml defines %d scripts, exceeding the maximum of %d", len(cfg.Scripts), MaxRepoScripts)
	}
	seen := make(map[string]struct{}, len(cfg.Scripts))
	for i, s := range cfg.Scripts {
		name := strings.TrimSpace(s.Name)
		command := strings.TrimSpace(s.Command)
		if name == "" || command == "" {
			return fmt.Errorf("xocode.toml script[%d] requires non-empty name and command", i)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("xocode.toml defines duplicate script name %q", name)
		}
		seen[name] = struct{}{}
	}
	if err := ValidateHooks(RepoConfigFileName, cfg.Hooks); err != nil {
		return err
	}
	if sparse := strings.TrimSpace(cfg.WorktreeSparsePatterns); sparse != "" {
		if filepath.IsAbs(sparse) {
			return fmt.Errorf("xocode.toml worktree_sparse_patterns_path %q must be a relative path", sparse)
		}
		cleaned := filepath.Clean(sparse)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return fmt.Errorf("xocode.toml worktree_sparse_patterns_path %q must stay within the repository", sparse)
		}
	}
	if cfg.GitHubAccount != "" {
		if err := ValidateGitHubAccountName(cfg.GitHubAccount); err != nil {
			return fmt.Errorf("xocode.toml github_account: %w", err)
		}
	}
	if strings.TrimSpace(cfg.Instructions.Inline) != "" && len(cfg.Instructions.Globs) > 0 {
		return fmt.Errorf("xocode.toml instructions cannot specify both inline text and file patterns")
	}
	for _, pattern := range cfg.Instructions.Globs {
		if err := validateInstructionGlob(pattern); err != nil {
			return err
		}
	}
	for i, rule := range cfg.PermissionRules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("xocode.toml permission_rules[%d]: %w", i, err)
		}
	}
	return nil
}

func LoadRepoConfig(workspaceRoot string) (RepoConfig, string, bool, error) {
	root := strings.TrimSpace(workspaceRoot)
	if root == "" {
		return RepoConfig{}, "", false, nil
	}
	path := RepoConfigPath(root)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RepoConfig{}, "", false, nil
		}
		return RepoConfig{}, "", false, fmt.Errorf("read %s: %w", path, err)
	}
	var parsed RepoConfig
	md, err := toml.Decode(string(data), &parsed)
	if err != nil {
		return RepoConfig{}, "", true, fmt.Errorf("parse %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return RepoConfig{}, "", true, fmt.Errorf("parse %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	parsed.DefaultProvider = domain.ProviderInstanceID(strings.TrimSpace(string(parsed.DefaultProvider)))
	parsed.DefaultModel = strings.TrimSpace(parsed.DefaultModel)
	parsed.WorktreeSparsePatterns = strings.TrimSpace(parsed.WorktreeSparsePatterns)
	parsed.GitHubAccount = strings.TrimSpace(parsed.GitHubAccount)
	parsed.Hooks = NormalizeHooks(parsed.Hooks)
	parsed.PermissionRules = parsed.NormalizedPermissionRules()
	if err := ValidateRepoConfig(parsed); err != nil {
		return RepoConfig{}, "", true, err
	}
	hash, err := RepoTrustHash(parsed.ToProjectScripts(), parsed.Hooks, parsed.GitHubAccount, parsed.PermissionRules)
	if err != nil {
		return RepoConfig{}, "", true, fmt.Errorf("hash scripts in %s: %w", path, err)
	}
	return parsed, hash, true, nil
}

type SettingTier string

const (
	TierProject SettingTier = "project"
	TierGlobal  SettingTier = "global"
	TierRepo    SettingTier = "repo"
	TierDefault SettingTier = "default"
)

type ResolvedSetting[T any] struct {
	Value  T           `json:"value"`
	Source SettingTier `json:"source"`
}

type ResolvedProjectScript struct {
	domain.ProjectScript
	Source SettingTier `json:"source"`
}

type ResolvedWorktreeCleanupSettings struct {
	Enabled           ResolvedSetting[bool]    `json:"enabled"`
	InactiveAfterDays ResolvedSetting[float64] `json:"inactiveAfterDays"`
	CleanSettled      ResolvedSetting[bool]    `json:"cleanSettled"`
	CleanMergedPR     ResolvedSetting[bool]    `json:"cleanMergedPr"`
	ProtectDirty      ResolvedSetting[bool]    `json:"protectDirty"`
}

type ResolvedProjectSettings struct {
	RepoConfigPath         string                                        `json:"repoConfigPath,omitempty"`
	RepoConfigFound        bool                                          `json:"repoConfigFound"`
	RepoScriptsHash        string                                        `json:"repoScriptsHash,omitempty"`
	RepoScriptsTrusted     bool                                          `json:"repoScriptsTrusted"`
	DefaultModelSelection  ResolvedSetting[domain.ModelSelection]        `json:"defaultModelSelection"`
	DefaultUseWorktree     ResolvedSetting[bool]                         `json:"defaultUseWorktree"`
	DefaultStartFromOrigin ResolvedSetting[bool]                         `json:"defaultStartFromOrigin"`
	DefaultAutoPull        ResolvedSetting[bool]                         `json:"defaultAutoPull"`
	WorktreeBaseDir        ResolvedSetting[string]                       `json:"worktreeBaseDir"`
	WorktreeBranchTemplate ResolvedSetting[string]                       `json:"worktreeBranchTemplate"`
	WorktreeSubmodules     ResolvedSetting[domain.WorktreeSubmoduleMode] `json:"worktreeSubmodules"`
	WorktreeSparsePatterns ResolvedSetting[string]                       `json:"worktreeSparsePatternsPath"`
	WorktreeLayoutHook     ResolvedSetting[string]                       `json:"worktreeLayoutHook"`
	WorktreeCleanup        ResolvedWorktreeCleanupSettings               `json:"worktreeCleanup"`
	Instructions           ResolvedSetting[RepoInstructions]             `json:"instructions"`
	Scripts                []ResolvedProjectScript                       `json:"scripts"`
	Hooks                  []ResolvedHook                                `json:"hooks,omitempty"`
	PermissionRules        []domain.ResolvedPermissionRule               `json:"permissionRules,omitempty"`
}

func globalHasExplicitUseWorktree(cfg Config) bool {
	if cfg.Explicit.Tracked {
		return cfg.Explicit.UseWorktree
	}
	return cfg.Defaults.UseWorktree
}

func globalHasExplicitStartFromOrigin(cfg Config) bool {
	if cfg.Explicit.Tracked {
		return cfg.Explicit.StartFromOrigin
	}
	return cfg.NewWorktreesStartFromOrigin
}

func globalHasExplicitModel(cfg Config) bool {
	return cfg.HasExplicitDefaultProvider() || cfg.HasExplicitDefaultModel()
}

func (s ResolvedProjectSettings) RunnableScripts() []ResolvedProjectScript {
	if s.RepoScriptsTrusted {
		return s.Scripts
	}
	out := make([]ResolvedProjectScript, 0, len(s.Scripts))
	for _, script := range s.Scripts {
		if script.Source != TierRepo {
			out = append(out, script)
		}
	}
	return out
}

func MergeProjectScripts(repoScripts, localScripts []domain.ProjectScript) []ResolvedProjectScript {
	localByName := make(map[string]domain.ProjectScript, len(localScripts))
	for _, s := range localScripts {
		localByName[strings.TrimSpace(s.Name)] = s
	}
	out := make([]ResolvedProjectScript, 0, len(repoScripts)+len(localScripts))
	emittedLocal := make(map[string]bool, len(localScripts))
	for _, rs := range repoScripts {
		name := strings.TrimSpace(rs.Name)
		if ls, overridden := localByName[name]; overridden {
			out = append(out, ResolvedProjectScript{ProjectScript: ls, Source: TierProject})
			emittedLocal[name] = true
			continue
		}
		out = append(out, ResolvedProjectScript{ProjectScript: rs, Source: TierRepo})
	}
	for _, ls := range localScripts {
		name := strings.TrimSpace(ls.Name)
		if emittedLocal[name] {
			continue
		}
		out = append(out, ResolvedProjectScript{ProjectScript: ls, Source: TierProject})
	}
	return out
}

func MergePermissionRules(globalRules, projectRules, repoRules []domain.PermissionRule, repoTrusted bool) []domain.ResolvedPermissionRule {
	out := make([]domain.ResolvedPermissionRule, 0, len(projectRules)+len(globalRules)+len(repoRules))
	for _, rule := range projectRules {
		out = append(out, domain.ResolvedPermissionRule{
			Rule:   rule.Normalized(),
			Tier:   domain.PermissionRuleTierProject,
			Active: true,
		})
	}
	for _, rule := range globalRules {
		out = append(out, domain.ResolvedPermissionRule{
			Rule:   rule.Normalized(),
			Tier:   domain.PermissionRuleTierGlobal,
			Active: true,
		})
	}
	for _, rule := range repoRules {
		norm := rule.Normalized()
		untrusted := norm.Action == domain.PermissionRuleAllow && !repoTrusted
		out = append(out, domain.ResolvedPermissionRule{
			Rule:      norm,
			Tier:      domain.PermissionRuleTierRepo,
			Active:    !untrusted,
			Untrusted: untrusted,
		})
	}
	return out
}

func ResolveProjectSettings(globalCfg Config, project domain.Project, repoCfg RepoConfig, repoHash string, repoFound bool) ResolvedProjectSettings {
	res := ResolvedProjectSettings{
		RepoConfigFound: repoFound,
		RepoScriptsHash: repoHash,
	}
	if repoFound && project.WorkspaceRoot != "" {
		res.RepoConfigPath = RepoConfigPath(project.WorkspaceRoot)
	}
	repoScripts := repoCfg.ToProjectScripts()
	hasUntrustedSurface := len(repoScripts) > 0 || len(repoCfg.Hooks) > 0 || strings.TrimSpace(repoCfg.GitHubAccount) != "" || repoCfg.HasAllowPermissionRules()
	if !repoFound || !hasUntrustedSurface {
		res.RepoScriptsTrusted = true
	} else {
		res.RepoScriptsTrusted = project.TrustedRepoScripts != nil && project.TrustedRepoScripts.ScriptsHash == repoHash
	}

	switch {
	case project.DefaultUseWorktreeOverride != nil:
		res.DefaultUseWorktree = ResolvedSetting[bool]{Value: *project.DefaultUseWorktreeOverride, Source: TierProject}
	case project.DefaultUseWorktree:
		res.DefaultUseWorktree = ResolvedSetting[bool]{Value: true, Source: TierProject}
	case globalHasExplicitUseWorktree(globalCfg):
		res.DefaultUseWorktree = ResolvedSetting[bool]{Value: globalCfg.Defaults.UseWorktree, Source: TierGlobal}
	case repoFound && repoCfg.DefaultUseWorktree != nil:
		res.DefaultUseWorktree = ResolvedSetting[bool]{Value: *repoCfg.DefaultUseWorktree, Source: TierRepo}
	default:
		res.DefaultUseWorktree = ResolvedSetting[bool]{Value: false, Source: TierDefault}
	}

	switch {
	case project.DefaultStartFromOrigin != nil:
		res.DefaultStartFromOrigin = ResolvedSetting[bool]{Value: *project.DefaultStartFromOrigin, Source: TierProject}
	case globalHasExplicitStartFromOrigin(globalCfg):
		res.DefaultStartFromOrigin = ResolvedSetting[bool]{Value: globalCfg.NewWorktreesStartFromOrigin, Source: TierGlobal}
	case repoFound && repoCfg.DefaultStartFromOrigin != nil:
		res.DefaultStartFromOrigin = ResolvedSetting[bool]{Value: *repoCfg.DefaultStartFromOrigin, Source: TierRepo}
	default:
		res.DefaultStartFromOrigin = ResolvedSetting[bool]{Value: false, Source: TierDefault}
	}

	if project.DefaultAutoPull != nil {
		res.DefaultAutoPull = ResolvedSetting[bool]{Value: *project.DefaultAutoPull, Source: TierProject}
	} else {
		res.DefaultAutoPull = ResolvedSetting[bool]{Value: false, Source: TierDefault}
	}

	baseSelection := globalCfg.DefaultModelSelection()
	switch {
	case project.DefaultModelSelection != nil && (project.DefaultModelSelection.InstanceID != "" || strings.TrimSpace(project.DefaultModelSelection.Model) != ""):
		sel := *project.DefaultModelSelection
		sel.InstanceID = cmp.Or(sel.InstanceID, baseSelection.InstanceID)
		if strings.TrimSpace(sel.Model) == "" {
			if prov, ok := globalCfg.Providers[sel.InstanceID]; ok {
				sel.Model = strings.TrimSpace(prov.DefaultModel)
			}
			sel.Model = cmp.Or(sel.Model, baseSelection.Model)
		}
		res.DefaultModelSelection = ResolvedSetting[domain.ModelSelection]{Value: sel, Source: TierProject}
	case globalHasExplicitModel(globalCfg):
		res.DefaultModelSelection = ResolvedSetting[domain.ModelSelection]{Value: baseSelection, Source: TierGlobal}
	case repoFound && (repoCfg.DefaultProvider != "" || repoCfg.DefaultModel != ""):
		inst := cmp.Or(repoCfg.DefaultProvider, baseSelection.InstanceID)
		model := repoCfg.DefaultModel
		if model == "" {
			if prov, ok := globalCfg.Providers[inst]; ok {
				model = strings.TrimSpace(prov.DefaultModel)
			}
			model = cmp.Or(model, baseSelection.Model)
		}
		res.DefaultModelSelection = ResolvedSetting[domain.ModelSelection]{
			Value:  domain.ModelSelection{InstanceID: inst, Model: model, Options: baseSelection.Options},
			Source: TierRepo,
		}
	default:
		res.DefaultModelSelection = ResolvedSetting[domain.ModelSelection]{Value: baseSelection, Source: TierDefault}
	}

	defaultBaseDir := ""
	if strings.TrimSpace(project.WorkspaceRoot) != "" {
		defaultBaseDir = filepath.Join(filepath.Dir(project.WorkspaceRoot), ".xocode-worktrees")
	}
	if project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.BaseDir) != "" {
		res.WorktreeBaseDir = ResolvedSetting[string]{Value: strings.TrimSpace(project.WorktreePolicy.BaseDir), Source: TierProject}
	} else {
		res.WorktreeBaseDir = ResolvedSetting[string]{Value: defaultBaseDir, Source: TierDefault}
	}

	if project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.BranchTemplate) != "" {
		res.WorktreeBranchTemplate = ResolvedSetting[string]{Value: strings.TrimSpace(project.WorktreePolicy.BranchTemplate), Source: TierProject}
	} else {
		res.WorktreeBranchTemplate = ResolvedSetting[string]{Value: "xocode/{thread}", Source: TierDefault}
	}

	switch {
	case project.WorktreePolicy != nil && project.WorktreePolicy.Submodules != "":
		res.WorktreeSubmodules = ResolvedSetting[domain.WorktreeSubmoduleMode]{Value: project.WorktreePolicy.Submodules, Source: TierProject}
	case repoFound && repoCfg.WorktreeSubmodules != nil:
		mode := domain.WorktreeSubmodulesNone
		if *repoCfg.WorktreeSubmodules {
			mode = domain.WorktreeSubmodulesRecursive
		}
		res.WorktreeSubmodules = ResolvedSetting[domain.WorktreeSubmoduleMode]{Value: mode, Source: TierRepo}
	default:
		res.WorktreeSubmodules = ResolvedSetting[domain.WorktreeSubmoduleMode]{Value: domain.WorktreeSubmodulesNone, Source: TierDefault}
	}

	switch {
	case project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.SparsePatternsPath) != "":
		res.WorktreeSparsePatterns = ResolvedSetting[string]{Value: strings.TrimSpace(project.WorktreePolicy.SparsePatternsPath), Source: TierProject}
	case repoFound && strings.TrimSpace(repoCfg.WorktreeSparsePatterns) != "":
		res.WorktreeSparsePatterns = ResolvedSetting[string]{Value: strings.TrimSpace(repoCfg.WorktreeSparsePatterns), Source: TierRepo}
	default:
		res.WorktreeSparsePatterns = ResolvedSetting[string]{Value: "", Source: TierDefault}
	}

	if project.WorktreePolicy != nil && strings.TrimSpace(project.WorktreePolicy.LayoutHook) != "" {
		res.WorktreeLayoutHook = ResolvedSetting[string]{Value: strings.TrimSpace(project.WorktreePolicy.LayoutHook), Source: TierProject}
	} else {
		res.WorktreeLayoutHook = ResolvedSetting[string]{Value: "", Source: TierDefault}
	}

	res.WorktreeCleanup = resolveWorktreeCleanupSettings(globalCfg, project.WorktreeCleanup)

	if repoFound && !repoCfg.Instructions.IsEmpty() {
		res.Instructions = ResolvedSetting[RepoInstructions]{Value: repoCfg.Instructions, Source: TierRepo}
	} else {
		res.Instructions = ResolvedSetting[RepoInstructions]{Value: RepoInstructions{}, Source: TierDefault}
	}

	res.Scripts = MergeProjectScripts(repoScripts, project.Scripts)
	res.Hooks = MergeHooks(globalCfg.Hooks, repoCfg.Hooks)
	res.PermissionRules = MergePermissionRules(globalCfg.PermissionRules, project.PermissionRules, repoCfg.NormalizedPermissionRules(), res.RepoScriptsTrusted)
	return res
}

func resolveCleanupBool(projVal *bool, globalExplicit bool, globalVal bool) ResolvedSetting[bool] {
	if projVal != nil {
		return ResolvedSetting[bool]{Value: *projVal, Source: TierProject}
	}
	if globalExplicit {
		return ResolvedSetting[bool]{Value: globalVal, Source: TierGlobal}
	}
	return ResolvedSetting[bool]{Value: globalVal, Source: TierDefault}
}

func resolveWorktreeCleanupSettings(globalCfg Config, proj *domain.WorktreeCleanupPolicy) ResolvedWorktreeCleanupSettings {
	g := globalCfg.WorktreeCleanup
	expEnabled := g.Enabled != nil
	expInactive := g.InactiveAfterDays != nil
	expSettled := g.CleanSettled != nil
	expMerged := g.CleanMergedPR != nil
	expDirty := g.ProtectDirty != nil
	if globalCfg.Explicit.Tracked {
		expEnabled = globalCfg.Explicit.WorktreeCleanupEnabled
		expInactive = globalCfg.Explicit.WorktreeCleanupInactiveAfterDays
		expSettled = globalCfg.Explicit.WorktreeCleanupCleanSettled
		expMerged = globalCfg.Explicit.WorktreeCleanupCleanMergedPR
		expDirty = globalCfg.Explicit.WorktreeCleanupProtectDirty
	}

	var pEnabled, pSettled, pMerged, pDirty *bool
	var pInactive *float64
	if proj != nil {
		pEnabled = proj.Enabled
		pInactive = proj.InactiveAfterDays
		pSettled = proj.CleanSettled
		pMerged = proj.CleanMergedPR
		pDirty = proj.ProtectDirty
	}

	inactive := ResolvedSetting[float64]{Value: g.EffectiveInactiveAfterDays(), Source: TierDefault}
	if pInactive != nil && *pInactive > 0 {
		inactive = ResolvedSetting[float64]{Value: *pInactive, Source: TierProject}
	} else if expInactive {
		inactive = ResolvedSetting[float64]{Value: g.EffectiveInactiveAfterDays(), Source: TierGlobal}
	}

	return ResolvedWorktreeCleanupSettings{
		Enabled:           resolveCleanupBool(pEnabled, expEnabled, g.EffectiveEnabled()),
		InactiveAfterDays: inactive,
		CleanSettled:      resolveCleanupBool(pSettled, expSettled, g.EffectiveCleanSettled()),
		CleanMergedPR:     resolveCleanupBool(pMerged, expMerged, g.EffectiveCleanMergedPR()),
		ProtectDirty:      resolveCleanupBool(pDirty, expDirty, g.EffectiveProtectDirty()),
	}
}
