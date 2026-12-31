package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type ProjectConfigPatch struct {
	WorkflowTriggers    *bool                         `json:"workflowTriggers,omitempty"`
	Title               *string                       `json:"title,omitempty"`
	TrackFolders        []string                      `json:"trackFolders,omitempty"`
	UntrackFolders      []string                      `json:"untrackFolders,omitempty"`
	IgnoreRepos         []string                      `json:"ignoreRepos,omitempty"`
	UnignoreRepos       []string                      `json:"unignoreRepos,omitempty"`
	WorktreeBaseDir     *string                       `json:"worktreeBaseDir,omitempty"`
	BranchTemplate      *string                       `json:"branchTemplate,omitempty"`
	WorktreeSubmodules  *domain.WorktreeSubmoduleMode `json:"worktreeSubmodules,omitempty"`
	SparsePatternsPath  *string                       `json:"sparsePatternsPath,omitempty"`
	WorktreeLayoutHook  *string                       `json:"worktreeLayoutHook,omitempty"`
	CleanupEnabled      *bool                         `json:"cleanupEnabled,omitempty"`
	CleanupInactiveDays *float64                      `json:"cleanupInactiveDays,omitempty"`
	CleanupSettled      *bool                         `json:"cleanupSettled,omitempty"`
	CleanupMergedPR     *bool                         `json:"cleanupMergedPr,omitempty"`
	CleanupProtectDirty *bool                         `json:"cleanupProtectDirty,omitempty"`
}

func (a *App) RegisterProject(ctx context.Context, path, title string) (domain.Project, bool, error) {
	var patch ProjectConfigPatch
	if trimmed := strings.TrimSpace(title); trimmed != "" {
		patch.Title = &trimmed
	}
	return a.RegisterProjectWithOptions(ctx, path, patch)
}

func (a *App) RegisterProjectWithOptions(ctx context.Context, path string, patch ProjectConfigPatch) (domain.Project, bool, error) {
	if err := validateProjectConfigPatch(patch); err != nil {
		return domain.Project{}, false, err
	}
	project, created, err := a.EnsureProject(ctx, path)
	if err != nil {
		return domain.Project{}, false, err
	}
	updated, err := a.engine.Projects.MutateProject(ctx, project.ID, func(p *domain.Project) error {
		return applyProjectConfigPatch(ctx, p, patch, a.Config().HomeDir)
	})
	if err != nil {
		return domain.Project{}, false, err
	}
	a.syncVCSWorkspaces(ctx)
	return updated, created, nil
}

func (a *App) ConfigureProject(ctx context.Context, projectID domain.ProjectID, patch ProjectConfigPatch) (domain.Project, error) {
	if err := validateProjectConfigPatch(patch); err != nil {
		return domain.Project{}, err
	}
	return a.engine.Projects.MutateProject(ctx, projectID, func(p *domain.Project) error {
		return applyProjectConfigPatch(ctx, p, patch, a.Config().HomeDir)
	})
}

func validateProjectConfigPatch(patch ProjectConfigPatch) error {
	if patch.WorktreeSubmodules != nil && !domain.ValidWorktreeSubmoduleMode(*patch.WorktreeSubmodules) {
		return fmt.Errorf("invalid worktree submodules mode %q: expected none, init, or recursive", *patch.WorktreeSubmodules)
	}
	if patch.CleanupInactiveDays != nil {
		d := *patch.CleanupInactiveDays
		maxDays := float64(math.MaxInt64) / float64(24*time.Hour)
		if d <= 0 || d > maxDays || math.IsNaN(d) || math.IsInf(d, 0) {
			return fmt.Errorf("invalid worktree cleanup inactive days %v: expected a positive number", d)
		}
	}
	return nil
}

func applyProjectConfigPatch(ctx context.Context, p *domain.Project, patch ProjectConfigPatch, homeDir string) error {
	if patch.WorkflowTriggers != nil {
		p.TrustedWorkflowTriggers = nil
		if *patch.WorkflowTriggers {
			defs, err := workflow.Discover(homeDir, p.WorkspaceRoot)
			if err != nil {
				return err
			}
			for _, def := range defs {
				if len(def.Triggers) > 0 {
					p.TrustedWorkflowTriggers = append(p.TrustedWorkflowTriggers, config.HashBytes([]byte(def.RawYAML)))
				}
			}
			if len(p.TrustedWorkflowTriggers) == 0 {
				return fmt.Errorf("no workflows with triggers found for project %q", p.Title)
			}
		}
	}
	if patch.Title != nil {
		if trimmed := strings.TrimSpace(*patch.Title); trimmed != "" {
			p.Title = trimmed
		}
	}
	for _, raw := range patch.TrackFolders {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canon, err := canonicalizeWorkspacePath(ctx, raw)
		if err != nil {
			return fmt.Errorf("track folder %q: %w", raw, err)
		}
		info, err := os.Stat(canon)
		if err != nil {
			return fmt.Errorf("track folder %q: %w", raw, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("track folder %q is not a directory", raw)
		}
		if !slices.Contains(p.TrackedFolders, canon) {
			p.TrackedFolders = append(p.TrackedFolders, canon)
		}
	}
	for _, raw := range patch.UntrackFolders {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canon, err := canonicalizeWorkspacePath(ctx, raw)
		if err != nil {
			canon = filepath.Clean(raw)
		}
		p.TrackedFolders = slices.DeleteFunc(p.TrackedFolders, func(existing string) bool {
			return existing == canon || existing == raw
		})
	}
	for _, pat := range patch.IgnoreRepos {
		pat = strings.TrimSpace(pat)
		if pat != "" && !slices.Contains(p.IgnoredRepos, pat) {
			p.IgnoredRepos = append(p.IgnoredRepos, pat)
		}
	}
	for _, pat := range patch.UnignoreRepos {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		p.IgnoredRepos = slices.DeleteFunc(p.IgnoredRepos, func(existing string) bool {
			return existing == pat
		})
	}
	if patch.WorktreeBaseDir != nil || patch.BranchTemplate != nil || patch.WorktreeSubmodules != nil || patch.SparsePatternsPath != nil || patch.WorktreeLayoutHook != nil {
		if p.WorktreePolicy == nil {
			p.WorktreePolicy = &domain.WorktreePolicy{}
		}
		if patch.WorktreeBaseDir != nil {
			p.WorktreePolicy.BaseDir = strings.TrimSpace(*patch.WorktreeBaseDir)
		}
		if patch.BranchTemplate != nil {
			p.WorktreePolicy.BranchTemplate = strings.TrimSpace(*patch.BranchTemplate)
		}
		if patch.WorktreeSubmodules != nil {
			p.WorktreePolicy.Submodules = *patch.WorktreeSubmodules
		}
		if patch.SparsePatternsPath != nil {
			p.WorktreePolicy.SparsePatternsPath = strings.TrimSpace(*patch.SparsePatternsPath)
		}
		if patch.WorktreeLayoutHook != nil {
			p.WorktreePolicy.LayoutHook = strings.TrimSpace(*patch.WorktreeLayoutHook)
		}
	}
	if patch.CleanupEnabled != nil || patch.CleanupInactiveDays != nil || patch.CleanupSettled != nil || patch.CleanupMergedPR != nil || patch.CleanupProtectDirty != nil {
		if p.WorktreeCleanup == nil {
			p.WorktreeCleanup = &domain.WorktreeCleanupPolicy{}
		}
		if patch.CleanupEnabled != nil {
			v := *patch.CleanupEnabled
			p.WorktreeCleanup.Enabled = &v
		}
		if patch.CleanupInactiveDays != nil {
			v := *patch.CleanupInactiveDays
			p.WorktreeCleanup.InactiveAfterDays = &v
		}
		if patch.CleanupSettled != nil {
			v := *patch.CleanupSettled
			p.WorktreeCleanup.CleanSettled = &v
		}
		if patch.CleanupMergedPR != nil {
			v := *patch.CleanupMergedPR
			p.WorktreeCleanup.CleanMergedPR = &v
		}
		if patch.CleanupProtectDirty != nil {
			v := *patch.CleanupProtectDirty
			p.WorktreeCleanup.ProtectDirty = &v
		}
	}
	if strings.TrimSpace(p.WorkspaceRoot) != "" {
		discovered, err := checkpoint.DiscoverRepositories(ctx, p.WorkspaceRoot, p.TrackedFolders, p.IgnoredRepos)
		if err != nil {
			return err
		}
		repos := make([]domain.ProjectRepository, 0, len(discovered))
		for _, r := range discovered {
			repos = append(repos, domain.ProjectRepository{
				Name:    r.Name,
				Path:    r.Path,
				Tracked: r.Tracked,
			})
		}
		p.Repositories = repos
	}
	return nil
}

func (a *App) ListProjects(ctx context.Context) ([]domain.Project, error) {
	projects, err := a.engine.Projects.ListProjects(ctx)
	return slices.DeleteFunc(projects, func(p domain.Project) bool { return p.Scratch }), err
}

type ThreadFilter struct {
	ProjectID        domain.ProjectID
	ThreadID         domain.ThreadID
	IncludeArchived  bool
	IncludeSubagents bool
}

func (a *App) ListThreads(ctx context.Context, filter ThreadFilter) ([]domain.ThreadShell, error) {
	return a.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{
		ProjectID: filter.ProjectID, ThreadID: filter.ThreadID,
		IncludeArchived: filter.IncludeArchived, IncludeSubagents: filter.IncludeSubagents,
	})
}

func (a *App) GetThread(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, bool, error) {
	return a.engine.Threads.GetThreadProjection(ctx, id)
}

func (a *App) GetThreads(ctx context.Context, ids []domain.ThreadID) (map[domain.ThreadID]domain.ThreadProjection, error) {
	return a.engine.Threads.GetThreadProjections(ctx, ids)
}

func (a *App) SubscribeAll() *orchestrator.Subscription { return a.engine.SubscribeAll() }

func (a *App) ProbeProvider(ctx context.Context, id domain.ProviderInstanceID) (provider.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := a.probeCacheGeneration()
	res, err := a.registry.Probe(ctx, id)
	if err != nil {
		return provider.ProbeResult{}, err
	}
	a.probeCacheMu.Lock()
	entry, ok := a.probeCache[id]
	if ok && entry.modelsDiscovered {
		if len(entry.probe.Models) > 0 {
			res.Models = cloneModelInfos(entry.probe.Models)
		}
		if entry.probe.DefaultModel != "" {
			res.DefaultModel = entry.probe.DefaultModel
		}
	}
	if ctx.Err() == nil && a.probeCacheGen == gen {
		a.probeCache[id] = cachedProbeEntry{
			probe:            cloneProbeResult(res),
			modelsDiscovered: ok && entry.modelsDiscovered,
		}
	}
	a.probeCacheMu.Unlock()
	return res, nil
}

type CreateThreadInput struct {
	References          prompt.References
	Scratch             bool
	ProjectID           domain.ProjectID
	Title               string
	GenerateTitle       bool
	ModelSelection      domain.ModelSelection
	ModelRef            string
	RuntimeMode         domain.RuntimeMode
	InteractionMode     domain.InteractionMode
	Worktree            *bool
	Branch, BaseRef     string
	SkipStartFromOrigin bool `json:"-"`
	AdditionalDirs      []string
	InitialMessage      string
	AttachmentPaths     []string
	Source              domain.CreationSource
	WorktreeFromThread  domain.ThreadID
}

var ErrSourceWorktree = errors.New("cannot share the source thread's worktree")

func (a *App) sharedWorktree(ctx context.Context, in CreateThreadInput, projectID domain.ProjectID) (domain.AppThread, error) {
	if in.WorktreeFromThread == "" {
		return domain.AppThread{}, nil
	}
	if in.Branch != "" || in.BaseRef != "" || in.Worktree != nil && *in.Worktree {
		return domain.AppThread{}, fmt.Errorf("%w: it cannot be combined with a new worktree, branch, or base ref", ErrSourceWorktree)
	}
	if err := a.checkPairingScopeThreadAccess(ctx, in.WorktreeFromThread); err != nil {
		return domain.AppThread{}, err
	}
	source, err := a.loadThreadProjection(ctx, in.WorktreeFromThread)
	if err != nil {
		return domain.AppThread{}, err
	}
	thread := source.Thread
	if thread.DeletedAt != nil || thread.ProjectID != projectID {
		return domain.AppThread{}, fmt.Errorf("%w: thread %s is not in this project", ErrSourceWorktree, thread.ID)
	}
	if info, err := os.Stat(thread.WorktreePath); err != nil || !info.IsDir() {
		return domain.AppThread{}, fmt.Errorf("%w: thread %s has no worktree on disk", ErrSourceWorktree, thread.ID)
	}
	thread.RepoWorktrees = slices.Clone(thread.RepoWorktrees)
	for i := range thread.RepoWorktrees {
		thread.RepoWorktrees[i].Owned = false
	}
	return thread, nil
}

func (a *App) creationProject(ctx context.Context, in CreateThreadInput) (domain.Project, bool, error) {
	if !in.Scratch {
		return a.engine.Projects.GetProject(ctx, in.ProjectID)
	}
	if in.ProjectID != "" || in.WorktreeFromThread != "" || in.Branch != "" || in.BaseRef != "" || in.Worktree != nil && *in.Worktree {
		return domain.Project{}, false, fmt.Errorf("scratch threads cannot specify a project or worktree")
	}
	p, err := a.engine.Projects.Scratch(ctx, a.Config().HomeDir, in.Title)
	return p, err == nil, err
}

func (a *App) CreateThread(ctx context.Context, in CreateThreadInput) (domain.ThreadProjection, error) {
	if err := checkPairingScopeAdditionalDirs(ctx, in.AdditionalDirs); err != nil {
		return domain.ThreadProjection{}, err
	}
	if err := checkPairingScopeRuntimeMode(ctx, in.RuntimeMode); err != nil {
		return domain.ThreadProjection{}, err
	}
	project, ok, err := a.creationProject(ctx, in)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if !ok {
		return domain.ThreadProjection{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, in.ProjectID)
	}
	source, err := a.sharedWorktree(ctx, in, project.ID)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	resolved, err := a.ResolveProjectSettings(project)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if in.ModelRef != "" {
		if in.ModelSelection, err = a.selectModelRef(ctx, in.ModelRef, in.ModelSelection); err != nil {
			return domain.ThreadProjection{}, err
		}
	}
	selection, fallback, err := a.resolveSelectionWithFallback(ctx, &project, in.ModelSelection)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	slashResolved, err := a.resolveSlashCommand(
		ctx,
		cmp.Or(source.WorktreePath, project.WorkspaceRoot),
		selection,
		in.ModelSelection.InstanceID != "",
		in.ModelSelection.Model != "",
		in.RuntimeMode != "",
		in.InteractionMode != "",
		in.InitialMessage,
	)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if slashResolved.modelSelection != nil {
		selection = *slashResolved.modelSelection
	}
	runtimeMode := in.RuntimeMode
	if slashResolved.runtimeMode != nil {
		runtimeMode = *slashResolved.runtimeMode
	}
	interactionMode := in.InteractionMode
	if slashResolved.interactionMode != nil {
		interactionMode = *slashResolved.interactionMode
	}
	message, err := a.expand(ctx, domain.WorkspaceTarget{ProjectID: project.ID, ThreadID: in.WorktreeFromThread}, slashResolved.text, in.References)
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	defaults := a.Config().Defaults
	effectiveRuntimeMode := cmp.Or(runtimeMode, defaults.RuntimeMode, domain.DefaultRuntimeMode)
	if err := checkPairingScopeRuntimeMode(ctx, effectiveRuntimeMode); err != nil {
		return domain.ThreadProjection{}, err
	}
	var worktree bool
	if !project.Scratch && in.WorktreeFromThread == "" {
		switch {
		case in.Worktree != nil:
			worktree = *in.Worktree
		case in.Branch != "" || in.BaseRef != "":
			worktree = true
		default:
			worktree = resolved.DefaultUseWorktree.Value
		}
	}
	startFromOrigin := worktree && resolved.DefaultStartFromOrigin.Value && !in.SkipStartFromOrigin
	title := strings.TrimSpace(in.Title)
	id := domain.NewCommandID()
	proj, err := Attaching(ctx, a, id, in.AttachmentPaths, func(files []domain.ChatAttachment) (domain.ThreadProjection, error) {
		var initial *domain.InitialMessageInput
		if strings.TrimSpace(message) != "" || len(files) > 0 {
			initial = &domain.InitialMessageInput{Text: message, Attachments: files}
		}
		return a.engine.Threads.CreateThread(ctx, orchestrator.CreateThreadInput{
			CommandID: id, ProjectID: project.ID, Title: cmp.Or(title, choices.Title(in.InitialMessage, in.AttachmentPaths)), GenerateTitle: title == "" || in.GenerateTitle,
			ModelSelection: selection, RuntimeMode: cmp.Or(runtimeMode, defaults.RuntimeMode), InteractionMode: cmp.Or(interactionMode, defaults.InteractionMode),
			Branch: cmp.Or(source.Branch, in.Branch), WorktreePath: source.WorktreePath, RepoWorktrees: source.RepoWorktrees, BaseBranch: in.BaseRef, AdditionalDirs: in.AdditionalDirs, CreateWorktree: worktree, StartFromOrigin: startFromOrigin, RunSetupScripts: true, InitialMessage: initial, CreatedBy: domain.ActorUser, CreationSource: in.Source,
		})
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	if strings.TrimSpace(proj.Thread.WorktreePath) != "" {
		a.syncVCSWorkspaces(ctx)
	}
	if notice := fallback.Notice(); notice != "" {
		if err := a.engine.Threads.RecordSystemNotice(ctx, proj.Thread.ID, nil, "warning", notice); err == nil {
			if updated, ok, getErr := a.engine.Threads.GetThreadProjection(ctx, proj.Thread.ID); getErr == nil && ok {
				proj = updated
			}
		}
	}
	return proj, nil
}

type MessageInput struct {
	FreshContext    bool
	References      prompt.References
	ThreadID        domain.ThreadID
	Text            string
	AttachmentPaths []string
	DispatchMode    domain.DispatchModeType
	ModelSelection  *domain.ModelSelection
	Source          domain.CreationSource
}

func (a *App) RespondRuntimeRequest(
	ctx context.Context,
	cmd domain.RuntimeRequestRespondCommand,
	answerAttachmentPaths map[string][]string,
) (domain.CommandReceipt, error) {
	if err := a.checkPairingScopeThreadAccess(ctx, cmd.ThreadID); err != nil {
		return domain.CommandReceipt{}, err
	}
	if cmd.CommandID == "" {
		cmd.BaseCommand = domain.NewBaseCommand(cmd.ThreadID, domain.CmdRuntimeRequestRespond)
	}
	type questionSpan struct {
		questionID string
		count      int
	}
	var flatPaths []string
	var spans []questionSpan
	for _, qID := range slices.Sorted(maps.Keys(answerAttachmentPaths)) {
		paths := answerAttachmentPaths[qID]
		if len(paths) == 0 {
			continue
		}
		spans = append(spans, questionSpan{questionID: qID, count: len(paths)})
		flatPaths = append(flatPaths, paths...)
	}
	return Attaching(ctx, a, cmd.CommandID, flatPaths, func(files []domain.ChatAttachment) (domain.CommandReceipt, error) {
		if len(files) > 0 {
			cmd.Attachments = files
			byQuestion := make(map[string][]string, len(spans))
			offset := 0
			for _, span := range spans {
				byQuestion[span.questionID] = domain.AttachmentIDsOf(files[offset : offset+span.count])
				offset += span.count
			}
			cmd.AnswerAttachments = byQuestion
		}
		return a.Submit(ctx, cmd)
	})
}

func (a *App) SendPrompt(ctx context.Context, in MessageInput) (orchestrator.SendMessageResult, error) {
	if err := a.checkPairingScopeThreadAccess(ctx, in.ThreadID); err != nil {
		return orchestrator.SendMessageResult{}, err
	}
	rawText := in.Text
	var slashResolved resolvedSlashCommand
	if _, _, isSlash := prompt.ParseSlashInvocation(rawText); isSlash {
		w, err := a.workspace(ctx, domain.WorkspaceTarget{ThreadID: in.ThreadID})
		if err != nil {
			return orchestrator.SendMessageResult{}, err
		}
		baseSelection := w.thread.ModelSelection
		if in.ModelSelection != nil {
			if in.ModelSelection.InstanceID != "" {
				baseSelection.InstanceID = in.ModelSelection.InstanceID
			}
			if in.ModelSelection.Model != "" {
				baseSelection.Model = in.ModelSelection.Model
			}
		}
		slashResolved, err = a.resolveSlashCommand(
			ctx,
			w.dir,
			baseSelection,
			in.ModelSelection != nil && in.ModelSelection.InstanceID != "",
			in.ModelSelection != nil && in.ModelSelection.Model != "",
			false,
			false,
			rawText,
		)
		if err != nil {
			return orchestrator.SendMessageResult{}, err
		}
		if slashResolved.runtimeMode != nil {
			if err := checkPairingScopeRuntimeMode(ctx, *slashResolved.runtimeMode); err != nil {
				return orchestrator.SendMessageResult{}, err
			}
		}
		rawText = slashResolved.text
	}
	text, err := a.expand(ctx, domain.WorkspaceTarget{ThreadID: in.ThreadID}, rawText, in.References)
	if err != nil {
		return orchestrator.SendMessageResult{}, err
	}
	mode := in.DispatchMode
	if mode == "" && a.Config().Defaults.FollowUpBehavior == config.FollowUpBehaviorQueue {
		mode = domain.DispatchQueueAfterActive
	}
	delivery := domain.DeliveryFor(mode)
	base := domain.NewBaseCommand(in.ThreadID, domain.CmdMessageDispatch)
	turnModelSelection := in.ModelSelection
	if slashResolved.modelSelection != nil {
		turnModelSelection = slashResolved.modelSelection
	}
	return Attaching(ctx, a, base.CommandID, in.AttachmentPaths, func(files []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
		if in.ModelSelection != nil {
			if _, err := a.Submit(ctx, choices.SelectModel(in.ThreadID, *in.ModelSelection)); err != nil {
				return orchestrator.SendMessageResult{}, err
			}
		}
		return a.SendMessage(ctx, domain.MessageDispatchCommand{
			BaseCommand:           base,
			FreshContext:          in.FreshContext,
			MessageID:             domain.NewMessageID(),
			Text:                  text,
			Attachments:           files,
			ModelSelection:        turnModelSelection,
			AllowProviderOverride: slashResolved.providerOverride,
			RuntimeMode:           slashResolved.runtimeMode,
			InteractionMode:       slashResolved.interactionMode,
			DispatchMode:          delivery.DispatchMode,
			DeliveryIntent:        delivery.DeliveryIntent,
			ExplicitQueue:         delivery.ExplicitQueue,
			CreatedBy:             domain.ActorUser,
			CreationSource:        in.Source,
		})
	})
}

func (a *App) threadSelection(ctx context.Context, id domain.ThreadID, explicit domain.ModelSelection) (domain.ModelSelection, *choices.ProviderFallback, error) {
	proj, err := a.loadThreadProjection(ctx, id)
	if err != nil {
		return domain.ModelSelection{}, nil, err
	}
	project, _, err := a.engine.Projects.GetProject(ctx, proj.Thread.ProjectID)
	if err != nil {
		return domain.ModelSelection{}, nil, err
	}
	explicit.InstanceID = cmp.Or(explicit.InstanceID, proj.Thread.ProviderInstanceID)
	return a.resolveSelectionWithFallback(ctx, &project, explicit)
}

func (a *App) SwitchProvider(ctx context.Context, id domain.ThreadID, explicit domain.ModelSelection) (orchestrator.SwitchProviderResult, domain.ModelSelection, error) {
	if err := a.checkPairingScopeThreadAccess(ctx, id); err != nil {
		return orchestrator.SwitchProviderResult{}, domain.ModelSelection{}, err
	}
	selection, fallback, err := a.threadSelection(ctx, id, explicit)
	if err != nil {
		return orchestrator.SwitchProviderResult{}, domain.ModelSelection{}, err
	}
	res, err := a.engine.Transfers.SwitchProvider(ctx, domain.ProviderSwitchCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdProviderSwitch), ModelSelection: selection})
	if err != nil {
		return res, selection, err
	}
	if notice := fallback.Notice(); notice != "" {
		_ = a.engine.Threads.RecordSystemNotice(ctx, id, nil, "warning", notice)
	}
	return res, selection, nil
}

type ForkInput struct {
	SourceThreadID domain.ThreadID
	SourcePoint    domain.ThreadForkSourcePoint
	Title          string
	SideChat       bool
	Group          *domain.ThreadGroup
	ModelSelection *domain.ModelSelection
	Source         domain.CreationSource
}

func (a *App) ForkThread(ctx context.Context, input ForkInput) (orchestrator.ForkThreadResult, error) {
	if err := a.checkPairingScopeThreadAccess(ctx, input.SourceThreadID); err != nil {
		return orchestrator.ForkThreadResult{}, err
	}
	point := input.SourcePoint
	point.Type = cmp.Or(point.Type, "latest_stable")
	cmd := domain.ThreadForkCommand{
		BaseCommand:    domain.NewBaseCommand(input.SourceThreadID, domain.CmdThreadFork),
		SourceThreadID: input.SourceThreadID,
		SourcePoint:    point,
		Title:          strings.TrimSpace(input.Title),
		SideChat:       input.SideChat,
		Group:          input.Group,
		CreatedBy:      domain.ActorUser,
		CreationSource: input.Source,
	}
	var fallback *choices.ProviderFallback
	if input.ModelSelection != nil {
		selected, fb, err := a.threadSelection(ctx, input.SourceThreadID, *input.ModelSelection)
		if err != nil {
			return orchestrator.ForkThreadResult{}, err
		}
		cmd.ModelSelection = &selected
		fallback = fb
	}
	res, err := a.engine.Transfers.ForkThread(ctx, cmd)
	if err != nil {
		return res, err
	}
	if notice := fallback.Notice(); notice != "" {
		targetID := cmp.Or(res.TargetThreadID, res.Projection.Thread.ID)
		if targetID != "" {
			if recErr := a.engine.Threads.RecordSystemNotice(ctx, targetID, nil, "warning", notice); recErr == nil {
				if updated, ok, getErr := a.engine.Threads.GetThreadProjection(ctx, targetID); getErr == nil && ok {
					res.Projection = updated
				}
			}
		}
	}
	return res, nil
}

func (a *App) MergeBackThread(ctx context.Context, id domain.ThreadID, runID *domain.RunID) (orchestrator.MergeBackResult, error) {
	return a.engine.Transfers.MergeBackThread(ctx, domain.ThreadMergeBackCommand{
		BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadMergeBack),
		SourceRunID: runID,
	})
}

func (a *App) DiffCheckpoint(ctx context.Context, id domain.ThreadID, cp domain.CheckpointID, full bool, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	return a.engine.Checkpoints.DiffCheckpoint(ctx, id, cp, full, opts...)
}

func (a *App) DiffThread(ctx context.Context, id domain.ThreadID, opts ...checkpoint.DiffOption) (*checkpoint.DiffResult, error) {
	return a.engine.Checkpoints.DiffThread(ctx, id, opts...)
}

func (a *App) RollbackCheckpoint(ctx context.Context, id domain.ThreadID, scope domain.CheckpointScopeID, cp domain.CheckpointID, restoreFiles, restoreConversation, force bool) (domain.CommandReceipt, error) {
	return a.engine.Checkpoints.RollbackToCheckpoint(
		ctx,
		domain.CheckpointRollbackCommand{
			BaseCommand:         domain.NewBaseCommand(id, domain.CmdCheckpointRollback),
			ScopeID:             scope,
			CheckpointID:        cp,
			RestoreFiles:        restoreFiles,
			RestoreConversation: &restoreConversation,
		},
		orchestrator.WithRequireWorktree(true),
		orchestrator.WithForceRollback(force),
	)
}

func (a *App) RedoCheckpoint(ctx context.Context, id domain.ThreadID, force bool) (domain.CommandReceipt, error) {
	return a.engine.Checkpoints.RedoRollback(
		ctx,
		domain.CheckpointRedoCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdCheckpointRedo)},
		orchestrator.WithRequireWorktree(true),
		orchestrator.WithForceRollback(force),
	)
}

type QueueEdit struct {
	AttachmentEdit  *domain.QueueAttachmentEdit
	ThreadID        domain.ThreadID
	RunID           domain.RunID
	Text            string
	ModelSelection  *domain.ModelSelection
	AttachmentPaths []string
}

func (a *App) EditQueuedRun(ctx context.Context, input QueueEdit) (domain.ThreadProjection, error) {
	if err := a.checkPairingScopeThreadAccess(ctx, input.ThreadID); err != nil {
		return domain.ThreadProjection{}, err
	}
	base := domain.NewBaseCommand(input.ThreadID, domain.CmdQueuedRunEdit)
	return Attaching(ctx, a, base.CommandID, input.AttachmentPaths, func(added []domain.ChatAttachment) (domain.ThreadProjection, error) {
		return a.Apply(ctx, domain.QueuedRunEditCommand{
			BaseCommand:    base,
			RunID:          input.RunID,
			Text:           input.Text,
			ModelSelection: input.ModelSelection,
			AttachmentEdit: input.AttachmentEdit,
			Attachments:    added,
		})
	})
}

func (a *App) Apply(ctx context.Context, cmd domain.Command) (domain.ThreadProjection, error) {
	if _, err := a.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if _, deleted := cmd.(domain.ThreadDeleteCommand); deleted {
		return domain.ThreadProjection{}, nil
	}
	return a.loadThreadProjection(ctx, cmd.GetThreadID())
}

type DeleteThreadOption func(*deleteThreadOptions)

type deleteThreadOptions struct {
	onlyIfUnused bool
}

func WithOnlyIfUnused(onlyIfUnused bool) DeleteThreadOption {
	return func(opts *deleteThreadOptions) {
		opts.onlyIfUnused = onlyIfUnused
	}
}

func (a *App) DeleteThread(ctx context.Context, id domain.ThreadID, force bool, opts ...DeleteThreadOption) (domain.CommandReceipt, error) {
	var cfg deleteThreadOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if force && !cfg.onlyIfUnused {
		if _, err := a.Submit(ctx, domain.ThreadStopCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadStop), StopDelegatedTasks: true, Reason: "deleted with --force"}); err != nil {
			return domain.CommandReceipt{}, err
		}
	}
	cmd := choices.DeleteThread(id)
	cmd.OnlyIfUnused = cfg.onlyIfUnused
	receipt, err := a.Submit(ctx, cmd)
	if err == nil && a.terminals != nil {
		_ = a.terminals.CloseThread(id)
	}
	return receipt, err
}

func (a *App) LoadSnapshot(ctx context.Context) (domain.ShellSnapshot, error) {
	seq, err := a.store.Events().LatestSequence(ctx, "")
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	projects, err := a.engine.Projects.ListProjects(ctx)
	if err != nil {
		return domain.ShellSnapshot{}, err
	}
	allShells, err := a.ListThreads(ctx, ThreadFilter{
		IncludeArchived:  true,
		IncludeSubagents: true,
	})
	if err != nil {
		return domain.ShellSnapshot{}, err
	}

	var active, archived []domain.ThreadShell
	for _, s := range allShells {
		if s.ArchivedAt != nil {
			archived = append(archived, s)
		} else {
			active = append(active, s)
		}
	}

	return domain.ShellSnapshot{
		SnapshotSequence: seq,
		Projects:         projects,
		Threads:          active,
		ArchivedThreads:  archived,
	}, nil
}

func (a *App) RegenerateThreadTitle(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	cmd := domain.ThreadTitleRegenerateCommand{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdThreadTitleRegenerate)}
	if _, err := a.Submit(ctx, cmd); err != nil {
		return domain.ThreadProjection{}, err
	}
	if err := a.engine.WaitForCommandEffects(ctx, cmd.CommandID); err != nil {
		return domain.ThreadProjection{}, err
	}
	return a.loadThreadProjection(ctx, threadID)
}

func (a *App) ListFavoriteModels(ctx context.Context) ([]domain.ModelRef, error) {
	return a.store.Favorites().List(ctx)
}

func (a *App) SetFavoriteModel(ctx context.Context, ref domain.ModelRef, favorite bool) ([]domain.ModelRef, error) {
	if err := a.store.Favorites().Set(ctx, ref, favorite); err != nil {
		return nil, err
	}
	return a.store.Favorites().List(ctx)
}

func (a *App) ChangeInbox(ctx context.Context, in domain.ThreadInboxInput) (domain.CommandReceipt, error) {
	switch in.Action {
	case domain.CmdThreadReadMark:
		return a.Submit(ctx, domain.ThreadReadMarkCommand{BaseCommand: domain.NewBaseCommand(in.ThreadID, in.Action)})
	case domain.CmdThreadMarkUnread:
		return a.engine.Threads.MarkThreadUnread(ctx, in.ThreadID)
	case domain.CmdThreadSnoozeSet:
		if in.Until == "" {
			return a.engine.Threads.SnoozeThread(ctx, in.ThreadID, nil)
		}
		now := time.Now()
		until, err := time.Parse(time.RFC3339, in.Until)
		if d, e := time.ParseDuration(in.Until); e == nil {
			until, err = now.Add(d).UTC(), nil
		}
		if err != nil || !until.After(now) {
			return domain.CommandReceipt{}, fmt.Errorf("use a future RFC3339 timestamp or positive duration such as 30m")
		}
		return a.engine.Threads.SnoozeThread(ctx, in.ThreadID, &until)
	default:
		return domain.CommandReceipt{}, fmt.Errorf("unknown inbox action %q", in.Action)
	}
}

func (a *App) Search(ctx context.Context, in orchestrator.SearchInput) (orchestrator.SearchPage, error) {
	return a.engine.Threads.Search(ctx, in)
}
