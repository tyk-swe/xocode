package acp

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type PermissionDisposition string

const (
	DispositionAllow PermissionDisposition = "allow"
	DispositionAsk   PermissionDisposition = "ask"
	DispositionDeny  PermissionDisposition = "deny"

	MaxChangedPaths = 256
)

var (
	urlSchemeOrDrivePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	rawInputPathKeys        = []string{"path", "filePath", "file_path"}
)

type PolicyContext struct {
	RuntimeMode    domain.RuntimeMode
	Cwd            string
	ApprovalPolicy domain.ApprovalPolicy
	SandboxPolicy  domain.SandboxMode
	WritableRoots  []string
	ExtraRoots     []string
}

func PolicyContextFromRuntime(policy provider.RuntimePolicy, writableRoots, extraRoots []string) PolicyContext {
	return PolicyContext{
		RuntimeMode:    policy.RuntimeMode,
		Cwd:            policy.Cwd,
		ApprovalPolicy: policy.ApprovalPolicy,
		SandboxPolicy:  policy.SandboxPolicy,
		WritableRoots:  writableRoots,
		ExtraRoots:     extraRoots,
	}
}

type ChangedPaths struct {
	Paths   []string
	Unknown bool
}

func MergeChangedPaths(left, right ChangedPaths) ChangedPaths {
	if left.Unknown || right.Unknown {
		return ChangedPaths{Unknown: true}
	}
	if len(left.Paths) == 0 {
		return right
	}
	if len(right.Paths) == 0 {
		return left
	}
	seen := make(map[string]struct{}, len(left.Paths)+len(right.Paths))
	merged := make([]string, 0, len(left.Paths)+len(right.Paths))
	for _, p := range left.Paths {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			merged = append(merged, p)
		}
	}
	for _, p := range right.Paths {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			merged = append(merged, p)
		}
	}
	if len(merged) > MaxChangedPaths {
		return ChangedPaths{Unknown: true}
	}
	return ChangedPaths{Paths: merged}
}

func checkablePath(value any) (string, bool) {
	s, ok := value.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsRune(s, '\x00') {
		return "", false
	}
	if filepath.IsAbs(s) {
		return s, true
	}
	if strings.HasPrefix(s, "~") || urlSchemeOrDrivePattern.MatchString(s) {
		return "", false
	}
	if filepath.Separator == '/' && strings.ContainsRune(s, '\\') {
		return "", false
	}
	return s, true
}

func ExtractChangedPaths(toolCall ToolCallUpdate) ChangedPaths {
	seen := make(map[string]struct{})
	paths := make([]string, 0)
	complete := true

	requirePath := func(v any) {
		p, ok := checkablePath(v)
		if !ok {
			complete = false
			return
		}
		if _, exists := seen[p]; !exists {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}

	for _, loc := range toolCall.Locations {
		requirePath(loc.Path)
	}

	for _, entry := range toolCall.Content {
		switch entry.Type {
		case "content", "terminal":
			continue
		case "diff":
			if len(entry.Changes) == 0 {
				requirePath(entry.Path)
				continue
			}
			if entry.Path != "" {
				requirePath(entry.Path)
			}
			for _, ch := range entry.Changes {
				switch ch.Operation {
				case "move":
					requirePath(ch.OldPath)
					requirePath(ch.Path)
				case "add", "delete", "modify", "copy":
					requirePath(ch.Path)
				default:
					complete = false
				}
			}
		default:
			complete = false
		}
	}

	if rawMap, ok := toolCall.RawInput.(map[string]any); ok {
		for _, key := range rawInputPathKeys {
			if val, exists := rawMap[key]; exists && val != nil {
				requirePath(val)
			}
		}
	}

	if !complete || len(paths) > MaxChangedPaths {
		return ChangedPaths{Unknown: true}
	}
	return ChangedPaths{Paths: paths}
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

func pathIsWithinRoot(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." {
		return true
	}
	return rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

// canonicalPathForContainment resolves symlinks on the deepest existing ancestor
// before normalizing any missing suffix so broken symlinks and symlink escapes fail closed.
func canonicalPathForContainment(rawPath string) (string, bool) {
	candidate := rawPath
	var missingSuffix []string

	for {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			parts := make([]string, 0, 1+len(missingSuffix))
			parts = append(parts, resolved)
			parts = append(parts, missingSuffix...)
			return filepath.Clean(filepath.Join(parts...)), true
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		if _, lstatErr := os.Lstat(candidate); lstatErr == nil || !os.IsNotExist(lstatErr) {
			return "", false
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", false
		}
		missingSuffix = append([]string{filepath.Base(candidate)}, missingSuffix...)
		candidate = parent
	}
}

func policyRequiresApproval(policy PolicyContext) bool {
	if policy.ApprovalPolicy == "" {
		return policy.RuntimeMode == domain.RuntimeModeApprovalRequired
	}
	return policy.ApprovalPolicy != domain.ApprovalPolicyNever
}

func isReadKind(toolKind string) bool {
	return toolKind == "read" || toolKind == "search" || toolKind == "think"
}

func isMutationKind(toolKind string) bool {
	return toolKind == "edit" || toolKind == "delete" || toolKind == "move"
}

func normalizeSandboxKind(raw domain.SandboxMode) string {
	switch strings.TrimSpace(string(raw)) {
	case "":
		return ""
	case "read-only", "readOnly":
		return "readOnly"
	case "workspace-write", "workspaceWrite":
		return "workspaceWrite"
	case "danger-full-access", "dangerFullAccess":
		return "dangerFullAccess"
	case "external-sandbox", "externalSandbox":
		return "externalSandbox"
	default:
		return "unknown"
	}
}

func readDisposition(policy PolicyContext) PermissionDisposition {
	switch normalizeSandboxKind(policy.SandboxPolicy) {
	case "", "readOnly", "workspaceWrite", "dangerFullAccess", "externalSandbox":
		return DispositionAllow
	default:
		return DispositionDeny
	}
}

func mutationStaysInWorkspace(policy PolicyContext, changed ChangedPaths) bool {
	if changed.Unknown || len(changed.Paths) == 0 {
		return false
	}
	cwd := ""
	if strings.TrimSpace(policy.Cwd) != "" {
		procCwd, _ := os.Getwd()
		if resolved, ok := resolvePermissionPath(policy.Cwd, procCwd); ok {
			cwd = resolved
		}
	}

	roots := make([]string, 0, 1+len(policy.WritableRoots)+len(policy.ExtraRoots))
	if cwd != "" {
		if canon, ok := canonicalPathForContainment(cwd); ok {
			roots = append(roots, canon)
		}
	}
	for _, r := range policy.WritableRoots {
		resolved, ok := resolvePermissionPath(r, cwd)
		if !ok {
			continue
		}
		if canon, ok := canonicalPathForContainment(resolved); ok {
			roots = append(roots, canon)
		}
	}
	for _, r := range policy.ExtraRoots {
		resolved, ok := resolvePermissionPath(r, cwd)
		if !ok {
			continue
		}
		if canon, ok := canonicalPathForContainment(resolved); ok {
			roots = append(roots, canon)
		}
	}
	if len(roots) == 0 {
		return false
	}

	for _, changedPath := range changed.Paths {
		resolved, ok := resolvePermissionPath(changedPath, cwd)
		if !ok {
			return false
		}
		canon, ok := canonicalPathForContainment(resolved)
		if !ok {
			return false
		}
		contained := false
		for _, root := range roots {
			if pathIsWithinRoot(canon, root) {
				contained = true
				break
			}
		}
		if !contained {
			return false
		}
	}
	return true
}

func evaluateOperationDisposition(policy PolicyContext, kind string, changed ChangedPaths) PermissionDisposition {
	toolKind := strings.TrimSpace(kind)
	if toolKind == "" {
		toolKind = "other"
	}
	if isReadKind(toolKind) {
		return readDisposition(policy)
	}
	if policyRequiresApproval(policy) {
		return DispositionAsk
	}

	switch normalizeSandboxKind(policy.SandboxPolicy) {
	case "readOnly":
		return DispositionDeny
	case "workspaceWrite":
		if isMutationKind(toolKind) && mutationStaysInWorkspace(policy, changed) {
			return DispositionAllow
		}
		return DispositionDeny
	case "dangerFullAccess", "externalSandbox":
		return DispositionAllow
	case "":
		if policy.RuntimeMode == domain.RuntimeModeApprovalRequired {
			return DispositionDeny
		}
		if policy.RuntimeMode == domain.RuntimeModeAutoAcceptEdits && policy.ApprovalPolicy == "" {
			if isMutationKind(toolKind) && mutationStaysInWorkspace(policy, changed) {
				return DispositionAllow
			}
			return DispositionAsk
		}
		return DispositionAllow
	default:
		return DispositionDeny
	}
}

func EvaluateClientPermissionDisposition(policy PolicyContext, req RequestPermissionRequest) PermissionDisposition {
	kind := ""
	if req.ToolCall.Kind != nil {
		kind = *req.ToolCall.Kind
	}
	return evaluateOperationDisposition(policy, kind, ExtractChangedPaths(req.ToolCall))
}

func EvaluateClientPermissionDispositionWithPaths(policy PolicyContext, req RequestPermissionRequest, tracked ChangedPaths) PermissionDisposition {
	kind := ""
	if req.ToolCall.Kind != nil {
		kind = *req.ToolCall.Kind
	}
	merged := MergeChangedPaths(tracked, ExtractChangedPaths(req.ToolCall))
	return evaluateOperationDisposition(policy, kind, merged)
}

func EvaluateClientExecuteDisposition(policy PolicyContext) PermissionDisposition {
	return evaluateOperationDisposition(policy, "execute", ChangedPaths{})
}

func EvaluateMCPToolApprovalElicitationDisposition(policy PolicyContext, req CreateElicitationRequest, nativeRequestID string) (PermissionDisposition, bool) {
	if req.Mode != "form" {
		return "", false
	}
	isCodexMCP := false
	if req.Meta != nil {
		if v, ok := req.Meta["codex_approval_kind"].(string); ok && v == "mcp_tool_call" {
			isCodexMCP = true
		}
	}
	if !isCodexMCP && !strings.HasPrefix(nativeRequestID, "mcp_tool_call_approval_") {
		return "", false
	}
	if policyRequiresApproval(policy) {
		return DispositionAsk, true
	}
	return DispositionAllow, true
}

type ClientPolicyGrants struct {
	sessionExecute bool
	turnExecuteKey string
}

func NewClientPolicyGrants() *ClientPolicyGrants {
	return &ClientPolicyGrants{}
}

func (g *ClientPolicyGrants) RecordApproval(toolKind, scope, turnKey string) {
	if toolKind != "execute" {
		return
	}
	if scope == "session" {
		g.sessionExecute = true
		return
	}
	g.turnExecuteKey = turnKey
}

func (g *ClientPolicyGrants) AllowsExecute(turnKey string) bool {
	return g.sessionExecute || (turnKey != "" && g.turnExecuteKey == turnKey)
}
