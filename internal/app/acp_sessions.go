package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

type ListNativeSessionsInput struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId,omitempty"`
	Project            string                    `json:"project,omitempty"`
	Cwd                string                    `json:"cwd,omitempty"`
}

type ImportNativeSessionInput struct {
	CommandID          domain.CommandID          `json:"commandId,omitempty"`
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	NativeSessionID    string                    `json:"nativeSessionId"`
	Project            string                    `json:"project,omitempty"`
	FallbackProject    string                    `json:"fallbackProject,omitempty"`
	Cwd                string                    `json:"cwd,omitempty"`
	Title              string                    `json:"title,omitempty"`
	Model              string                    `json:"model,omitempty"`
	RuntimeMode        domain.RuntimeMode        `json:"runtimeMode,omitempty"`
	InteractionMode    domain.InteractionMode    `json:"interactionMode,omitempty"`
}

func (a *App) ListNativeSessions(ctx context.Context, in ListNativeSessionsInput) ([]provider.NativeSessionInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cwd := strings.TrimSpace(in.Cwd)
	if cwd == "" && strings.TrimSpace(in.Project) != "" {
		project, err := a.ResolveProject(ctx, in.Project)
		if err != nil {
			return nil, err
		}
		cwd = project.WorkspaceRoot
	}

	id := domain.ProviderInstanceID(strings.TrimSpace(string(in.ProviderInstanceID)))
	var out []provider.NativeSessionInfo
	if id != "" {
		adapter, err := a.registry.MustGet(id)
		if err != nil {
			return nil, err
		}
		lister, ok := adapter.(provider.NativeSessionLister)
		if !ok {
			return nil, fmt.Errorf("provider %q (%s) does not support listing native sessions", id, adapter.Driver())
		}
		sessions, err := lister.ListNativeSessions(ctx, cwd)
		if err != nil {
			return nil, err
		}
		for i := range sessions {
			if sessions[i].ProviderInstanceID == "" {
				sessions[i].ProviderInstanceID = adapter.InstanceID()
			}
			if sessions[i].Driver == "" {
				sessions[i].Driver = adapter.Driver()
			}
		}
		out = sessions
	} else {
		for _, adapter := range a.registry.List() {
			lister, ok := adapter.(provider.NativeSessionLister)
			if !ok {
				continue
			}
			sessions, err := lister.ListNativeSessions(ctx, cwd)
			if err != nil {
				continue
			}
			for i := range sessions {
				if sessions[i].ProviderInstanceID == "" {
					sessions[i].ProviderInstanceID = adapter.InstanceID()
				}
				if sessions[i].Driver == "" {
					sessions[i].Driver = adapter.Driver()
				}
			}
			out = append(out, sessions...)
		}
	}

	a.enrichNativeSessions(ctx, out)
	slices.SortStableFunc(out, func(a, b provider.NativeSessionInfo) int {
		if c := cmp.Compare(b.UpdatedAt, a.UpdatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(string(a.ProviderInstanceID), string(b.ProviderInstanceID)); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	return out, nil
}

type sessionProjectEntry struct {
	project domain.Project
	root    string
}

func (a *App) enrichNativeSessions(ctx context.Context, sessions []provider.NativeSessionInfo) {
	if len(sessions) == 0 {
		return
	}
	projects, err := a.ListProjects(ctx)
	if err != nil {
		projects = nil
	}

	projectByRoot := make(map[string]domain.Project, len(projects)*2)
	var orderedProjects []sessionProjectEntry
	for _, p := range projects {
		root := canonicalizeExistingDir(p.WorkspaceRoot)
		if root == "" {
			root = filepath.Clean(strings.TrimSpace(p.WorkspaceRoot))
		}
		if root != "" {
			if _, exists := projectByRoot[root]; !exists {
				projectByRoot[root] = p
			}
			orderedProjects = append(orderedProjects, sessionProjectEntry{project: p, root: root})
			if gitRoot, gerr := checkpoint.MainRepoRoot(ctx, root); gerr == nil && gitRoot != "" {
				if _, exists := projectByRoot[gitRoot]; !exists {
					projectByRoot[gitRoot] = p
				}
			}
		}
		for _, repo := range p.Repositories {
			repoPath := canonicalizeExistingDir(repo.Path)
			if repoPath == "" {
				continue
			}
			if _, exists := projectByRoot[repoPath]; !exists {
				projectByRoot[repoPath] = p
			}
		}
	}

	gitRootCache := make(map[string]string)
	for i := range sessions {
		s := &sessions[i]
		canonCwd := canonicalizeExistingDir(s.Cwd)
		if s.GitRoot == "" && canonCwd != "" {
			if cached, ok := gitRootCache[canonCwd]; ok {
				s.GitRoot = cached
			} else {
				resolved := ""
				if gr, gerr := checkpoint.MainRepoRoot(ctx, canonCwd); gerr == nil {
					resolved = gr
				}
				gitRootCache[canonCwd] = resolved
				s.GitRoot = resolved
			}
		}

		if matched, ok := matchProjectForSession(s.GitRoot, canonCwd, projectByRoot, orderedProjects); ok {
			s.ProjectID = matched.ID
			s.ProjectTitle = matched.Title
		}
	}
}

func matchProjectForSession(
	gitRoot string,
	canonCwd string,
	byRoot map[string]domain.Project,
	ordered []sessionProjectEntry,
) (domain.Project, bool) {
	if gitRoot != "" {
		if p, ok := byRoot[gitRoot]; ok {
			return p, true
		}
	}
	if canonCwd != "" {
		if p, ok := byRoot[canonCwd]; ok {
			return p, true
		}
		bestLen := -1
		var best domain.Project
		for _, entry := range ordered {
			if entry.root == "" {
				continue
			}
			rel, err := filepath.Rel(entry.root, canonCwd)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				if len(entry.root) > bestLen {
					bestLen = len(entry.root)
					best = entry.project
				}
			}
		}
		if bestLen >= 0 {
			return best, true
		}
	}
	return domain.Project{}, false
}

func canonicalizeExistingDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return ""
	}
	if canon, err := checkpoint.CanonicalizePath(trimmed); err == nil && canon != "" {
		return canon
	}
	return filepath.Clean(trimmed)
}

func (a *App) ImportNativeSession(ctx context.Context, in ImportNativeSessionInput) (domain.ThreadProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nativeID := strings.TrimSpace(in.NativeSessionID)
	if nativeID == "" {
		return domain.ThreadProjection{}, fmt.Errorf("native session id is required")
	}
	id := domain.ProviderInstanceID(strings.TrimSpace(string(in.ProviderInstanceID)))
	if id == "" {
		return domain.ThreadProjection{}, fmt.Errorf("provider instance id is required")
	}
	adapter, err := a.registry.MustGet(id)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	caps := adapter.Capabilities()
	if !caps.Turns.SupportsNativeResume {
		probe := a.cachedProbe(ctx, adapter)
		caps = adapter.Capabilities()
		if !caps.Turns.SupportsNativeResume && probe.Capabilities.Turns.SupportsNativeResume {
			caps = probe.Capabilities
		}
	}
	if !caps.Turns.SupportsNativeResume {
		return domain.ThreadProjection{}, fmt.Errorf("provider %q (%s) does not support native session resume", id, adapter.Driver())
	}

	var tr provider.NativeSessionTranscript
	if reader, ok := adapter.(provider.NativeSessionTranscriptReader); ok {
		loaded, readErr := reader.ReadNativeSessionTranscript(ctx, nativeID)
		if readErr != nil {
			return domain.ThreadProjection{}, fmt.Errorf("read native session %q for %s: %w", nativeID, id, readErr)
		}
		tr = loaded
		if resolvedID := strings.TrimSpace(tr.SessionID); resolvedID != "" {
			nativeID = resolvedID
		}
	}

	var validatedCwd string
	if rawCwd := strings.TrimSpace(in.Cwd); rawCwd != "" {
		info, statErr := os.Stat(rawCwd)
		if statErr != nil {
			return domain.ThreadProjection{}, fmt.Errorf("session cwd %q: %w", rawCwd, statErr)
		}
		if !info.IsDir() {
			return domain.ThreadProjection{}, fmt.Errorf("session cwd %q is not a directory", rawCwd)
		}
		canonCwd, canonErr := checkpoint.CanonicalizePath(rawCwd)
		if canonErr != nil {
			return domain.ThreadProjection{}, fmt.Errorf("session cwd %q: %w", rawCwd, canonErr)
		}
		validatedCwd = canonCwd
	} else if tr.Cwd != "" {
		validatedCwd = canonicalizeExistingDir(tr.Cwd)
	}

	project, err := a.resolveImportProject(ctx, in.Project, tr.GitRoot, validatedCwd, in.FallbackProject)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	worktreePath := ""
	if validatedCwd != "" && validatedCwd != project.WorkspaceRoot {
		worktreePath = validatedCwd
	}

	cfg := a.Config()
	model := cmp.Or(strings.TrimSpace(in.Model), strings.TrimSpace(tr.Model))
	if model == "" {
		if pcfg, ok := cfg.Providers[id]; ok {
			model = strings.TrimSpace(pcfg.DefaultModel)
		}
	}
	runtimeMode := cmp.Or(in.RuntimeMode, cfg.Defaults.RuntimeMode, domain.RuntimeModeApprovalRequired)
	interactionMode := cmp.Or(in.InteractionMode, cfg.Defaults.InteractionMode, domain.DefaultInteractionMode)
	if !caps.SupportsInteractionMode(interactionMode) {
		interactionMode = domain.DefaultInteractionMode
	}

	return a.engine.Transfers.ImportNativeThread(ctx, orchestrator.ImportNativeThreadInput{
		CommandID: in.CommandID,
		ProjectID: project.ID,
		Title: cmp.Or(
			strings.TrimSpace(in.Title),
			strings.TrimSpace(tr.Title),
			fmt.Sprintf("Imported %s (%s)", adapter.DisplayName(), nativeID),
		),
		Driver: adapter.Driver(),
		ModelSelection: domain.ModelSelection{
			InstanceID: id,
			Model:      model,
		},
		NativeSessionID:   nativeID,
		RuntimeMode:       runtimeMode,
		InteractionMode:   interactionMode,
		WorktreePath:      worktreePath,
		WorktreeOwned:     false,
		CreatedBy:         domain.ActorUser,
		CreationSource:    domain.CreationSourceCLI,
		Messages:          tr.Messages,
		ImportFingerprint: tr.Fingerprint,
		TranscriptPath:    tr.TranscriptPath,
	})
}

func (a *App) resolveImportProject(
	ctx context.Context,
	explicitProject string,
	transcriptGitRoot string,
	validatedCwd string,
	fallbackProject string,
) (domain.Project, error) {
	if q := strings.TrimSpace(explicitProject); q != "" {
		return a.ResolveProject(ctx, q)
	}

	var candidates []string
	addCandidate := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" && !slices.Contains(candidates, trimmed) {
			candidates = append(candidates, trimmed)
		}
	}
	addCandidate(transcriptGitRoot)
	if validatedCwd != "" {
		if root, err := checkpoint.MainRepoRoot(ctx, validatedCwd); err == nil {
			addCandidate(root)
		}
		addCandidate(validatedCwd)
	}
	addCandidate(fallbackProject)

	var lastErr error
	for _, cand := range candidates {
		proj, err := a.ResolveProject(ctx, cand)
		if err == nil {
			return proj, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return domain.Project{}, lastErr
	}
	return domain.Project{}, fmt.Errorf("project identifier or path is required")
}
