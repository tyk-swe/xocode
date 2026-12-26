package acp

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type permissionDisposition string

const (
	dispositionAllow permissionDisposition = "allow"
	dispositionAsk   permissionDisposition = "ask"
	dispositionDeny  permissionDisposition = "deny"
)

const maxACPChangedPaths = 256

var (
	acpRawInputPathKeys = []string{"path", "filePath", "file_path"}
	acpSchemeOrDriveRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
)

type changedPaths struct {
	paths   []string
	unknown bool
}

func cloneChangedPaths(src changedPaths) changedPaths {
	return changedPaths{
		paths:   slices.Clone(src.paths),
		unknown: src.unknown,
	}
}

func mergeChangedPaths(left, right changedPaths) changedPaths {
	if left.unknown || right.unknown {
		return changedPaths{unknown: true}
	}
	if len(left.paths) == 0 {
		return cloneChangedPaths(right)
	}
	if len(right.paths) == 0 {
		return cloneChangedPaths(left)
	}
	seen := make(map[string]struct{}, len(left.paths)+len(right.paths))
	merged := make([]string, 0, len(left.paths)+len(right.paths))
	for _, list := range [][]string{left.paths, right.paths} {
		for _, p := range list {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			merged = append(merged, p)
			if len(merged) > maxACPChangedPaths {
				return changedPaths{unknown: true}
			}
		}
	}
	return changedPaths{paths: merged}
}

func checkablePath(value string) (string, bool) {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, '\x00') {
		return "", false
	}
	if filepath.IsAbs(value) {
		return value, true
	}
	if strings.HasPrefix(value, "~") || acpSchemeOrDriveRe.MatchString(value) {
		return "", false
	}
	if filepath.Separator == '/' && strings.ContainsRune(value, '\\') {
		return "", false
	}
	return value, true
}

func collectChangedPaths(locations []ToolCallLocation, items []ToolCallContent, rawInput any) changedPaths {
	seen := make(map[string]struct{})
	var paths []string
	addPath := func(raw string) bool {
		p, ok := checkablePath(raw)
		if !ok {
			return false
		}
		if _, exists := seen[p]; exists {
			return true
		}
		if len(paths) >= maxACPChangedPaths {
			return false
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
		return true
	}

	for _, loc := range locations {
		if !addPath(loc.Path) {
			return changedPaths{unknown: true}
		}
	}

	for _, item := range items {
		switch item.Type {
		case "content", "terminal":
			continue
		case "diff":
			if item.Changes == nil {
				if !addPath(item.Path) {
					return changedPaths{unknown: true}
				}
				continue
			}
			if item.Path != "" && !addPath(item.Path) {
				return changedPaths{unknown: true}
			}
			for _, ch := range item.Changes {
				switch ch.Operation {
				case "move":
					if !addPath(ch.OldPath) || !addPath(ch.Path) {
						return changedPaths{unknown: true}
					}
				case "add", "delete", "modify", "copy":
					if !addPath(ch.Path) {
						return changedPaths{unknown: true}
					}
				default:
					return changedPaths{unknown: true}
				}
			}
		default:
			return changedPaths{unknown: true}
		}
	}

	if inputMap, ok := rawInput.(map[string]any); ok {
		for _, key := range acpRawInputPathKeys {
			val, exists := inputMap[key]
			if !exists || val == nil {
				continue
			}
			str, isStr := val.(string)
			if !isStr || !addPath(str) {
				return changedPaths{unknown: true}
			}
		}
	}

	return changedPaths{paths: paths}
}

func changedPathsOfToolCall(tc ToolCallUpdate) changedPaths {
	return collectChangedPaths(tc.Locations, tc.Content, tc.RawInput)
}

func changedPathsOfUpdate(upd *SessionUpdateEnvelope) changedPaths {
	if upd == nil {
		return changedPaths{}
	}
	return collectChangedPaths(upd.Locations, upd.ToolItems, upd.RawInput)
}

func resolvePermissionPath(rawPath, cwd string) (string, bool) {
	if strings.TrimSpace(rawPath) == "" {
		return "", false
	}
	if filepath.IsAbs(rawPath) {
		return rawPath, true
	}
	if strings.TrimSpace(cwd) == "" {
		return "", false
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(cwd, sep) {
		return cwd + rawPath, true
	}
	return cwd + sep + rawPath, true
}

func splitLastPathSegment(p string) (parent, base string, ok bool) {
	sep := string(filepath.Separator)
	trimmed := p
	for len(trimmed) > 1 && strings.HasSuffix(trimmed, sep) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	idx := strings.LastIndexByte(trimmed, filepath.Separator)
	if idx < 0 {
		return "", "", false
	}
	base = trimmed[idx+1:]
	parent = trimmed[:idx]
	for len(parent) > 1 && strings.HasSuffix(parent, sep) {
		parent = parent[:len(parent)-1]
	}
	if parent == "" {
		parent = sep
	}
	if parent == p {
		return "", "", false
	}
	return parent, base, true
}

// Resolves symlinks on existing ancestors before lexical .. folding so
// symlink-plus-traversal paths and dangling symlinks fail closed.
func canonicalPathForContainment(rawPath string) (string, bool) {
	cur := rawPath
	var missingSuffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := append([]string{resolved}, missingSuffix...)
			abs, absErr := filepath.Abs(filepath.Join(parts...))
			if absErr != nil {
				return "", false
			}
			return abs, true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		if _, lstatErr := os.Lstat(cur); lstatErr == nil || !errors.Is(lstatErr, os.ErrNotExist) {
			return "", false
		}
		parent, base, ok := splitLastPathSegment(cur)
		if !ok || base == ".." {
			return "", false
		}
		missingSuffix = append([]string{base}, missingSuffix...)
		cur = parent
	}
}

func pathIsWithinRoot(canonPath, canonRoot string) bool {
	rel, err := filepath.Rel(canonRoot, canonPath)
	if err != nil {
		return false
	}
	return rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

func mutationStaysInWorkspace(cwd string, changed changedPaths) bool {
	if changed.unknown || len(changed.paths) == 0 {
		return false
	}
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	resolvedCwd := cwd
	if !filepath.IsAbs(resolvedCwd) {
		wd, err := os.Getwd()
		if err != nil {
			return false
		}
		var ok bool
		resolvedCwd, ok = resolvePermissionPath(resolvedCwd, wd)
		if !ok {
			return false
		}
	}
	canonRoot, ok := canonicalPathForContainment(resolvedCwd)
	if !ok {
		return false
	}
	for _, p := range changed.paths {
		resolved, ok := resolvePermissionPath(p, resolvedCwd)
		if !ok {
			return false
		}
		canonPath, ok := canonicalPathForContainment(resolved)
		if !ok || !pathIsWithinRoot(canonPath, canonRoot) {
			return false
		}
	}
	return true
}

func isReadToolKind(kind string) bool {
	return kind == "read" || kind == "search" || kind == "think"
}

func isMutationToolKind(kind string) bool {
	return kind == "edit" || kind == "delete" || kind == "move"
}

func effectivePermissionKind(req RequestPermissionRequest, tracked *ToolCallState) string {
	if req.Subject != nil && strings.EqualFold(strings.TrimSpace(req.Subject.Type), "command") {
		return "execute"
	}
	if kind := strings.ToLower(derefString(req.ToolCall.Kind)); kind != "" {
		return kind
	}
	if tracked != nil {
		if kind := strings.ToLower(strings.TrimSpace(tracked.Kind)); kind != "" {
			return kind
		}
	}
	return "other"
}

func policyRequiresApproval(policy provider.RuntimePolicy) bool {
	if policy.ApprovalPolicy == "" {
		return cmp.Or(policy.RuntimeMode, domain.RuntimeModeApprovalRequired) == domain.RuntimeModeApprovalRequired
	}
	return policy.ApprovalPolicy != domain.ApprovalPolicyNever
}

func evaluatePermissionDisposition(policy provider.RuntimePolicy, req RequestPermissionRequest, tracked *ToolCallState) permissionDisposition {
	kind := effectivePermissionKind(req, tracked)
	if isReadToolKind(kind) {
		switch policy.SandboxPolicy {
		case "", domain.SandboxModeReadOnly, domain.SandboxModeWorkspaceWrite, domain.SandboxModeDangerFullAccess:
			return dispositionAllow
		default:
			return dispositionDeny
		}
	}
	if policyRequiresApproval(policy) {
		return dispositionAsk
	}
	if policy.InteractionMode == domain.InteractionModePlan {
		return dispositionDeny
	}

	var trackedPaths changedPaths
	if tracked != nil {
		trackedPaths = tracked.ChangedPaths
	}
	paths := mergeChangedPaths(trackedPaths, changedPathsOfToolCall(req.ToolCall))

	switch policy.SandboxPolicy {
	case domain.SandboxModeReadOnly:
		return dispositionDeny
	case domain.SandboxModeWorkspaceWrite:
		if isMutationToolKind(kind) && mutationStaysInWorkspace(policy.Cwd, paths) {
			return dispositionAllow
		}
		return dispositionDeny
	case domain.SandboxModeDangerFullAccess:
		return dispositionAllow
	case "":
		mode := cmp.Or(policy.RuntimeMode, domain.RuntimeModeApprovalRequired)
		if mode == domain.RuntimeModeApprovalRequired {
			return dispositionDeny
		}
		if mode == domain.RuntimeModeAutoAcceptEdits && policy.ApprovalPolicy == "" {
			if isMutationToolKind(kind) && mutationStaysInWorkspace(policy.Cwd, paths) {
				return dispositionAllow
			}
			return dispositionAsk
		}
		return dispositionAllow
	default:
		return dispositionDeny
	}
}

func permissionOptionIDByKind(options []PermissionOption, kind PermissionOptionKind) (string, bool) {
	for _, opt := range options {
		if opt.Kind == kind {
			return opt.OptionID, true
		}
	}
	return "", false
}

func selectAutoApprovedPermissionOption(req RequestPermissionRequest) RequestPermissionResponse {
	if id, ok := permissionOptionIDByKind(req.Options, PermissionAllowOnce); ok {
		return SelectedPermissionResponse(id)
	}
	if id, ok := permissionOptionIDByKind(req.Options, PermissionAllowAlways); ok {
		return SelectedPermissionResponse(id)
	}
	return CancelledPermissionResponse()
}

func selectAutoDeniedPermissionOption(req RequestPermissionRequest) RequestPermissionResponse {
	if id, ok := permissionOptionIDByKind(req.Options, PermissionRejectOnce); ok {
		return SelectedPermissionResponse(id)
	}
	return CancelledPermissionResponse()
}

func mergeRuntimePolicy(base, turn provider.RuntimePolicy) provider.RuntimePolicy {
	additionalDirs := base.AdditionalDirs
	if len(turn.AdditionalDirs) > 0 {
		additionalDirs = turn.AdditionalDirs
	}
	return provider.RuntimePolicy{
		RuntimeMode:     cmp.Or(turn.RuntimeMode, base.RuntimeMode, domain.RuntimeModeApprovalRequired),
		InteractionMode: cmp.Or(turn.InteractionMode, base.InteractionMode, domain.InteractionModeDefault),
		Cwd:             cmp.Or(turn.Cwd, base.Cwd),
		AdditionalDirs:  slices.Clone(additionalDirs),
		ApprovalPolicy:  cmp.Or(turn.ApprovalPolicy, base.ApprovalPolicy),
		SandboxPolicy:   cmp.Or(turn.SandboxPolicy, base.SandboxPolicy),
	}
}
