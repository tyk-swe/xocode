package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/prompt"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/tui/keymap"
)

type workspace struct {
	project        domain.Project
	thread         domain.AppThread
	dir            string
	additionalDirs []string
}

func (a *App) workspace(ctx context.Context, target domain.WorkspaceTarget) (workspace, error) {
	var thread domain.AppThread
	if target.ThreadID != "" {
		proj, err := a.loadThreadProjection(ctx, target.ThreadID)
		if err != nil {
			return workspace{}, err
		}
		thread = proj.Thread
		if thread.DeletedAt != nil || target.ProjectID != "" && thread.ProjectID != target.ProjectID {
			return workspace{}, fmt.Errorf("thread is unavailable in this project")
		}
	}
	id := cmp.Or(thread.ProjectID, target.ProjectID)
	project, ok, err := a.engine.Projects.GetProject(ctx, id)
	if err != nil {
		return workspace{}, err
	}
	if !ok {
		return workspace{}, fmt.Errorf("project %q not found", id)
	}
	return workspace{
		project:        project,
		thread:         thread,
		dir:            cmp.Or(thread.WorktreePath, project.WorkspaceRoot),
		additionalDirs: slices.Clone(thread.AdditionalDirs),
	}, nil
}

func (a *App) skills(w workspace) []prompt.Skill {
	home, _ := os.UserHomeDir()
	return prompt.Skills(w.dir, home, secrets.DisabledSkills(a.Config(), &w.project, w.thread.ToolOverrides))
}

func (a *App) SlashCommands(ctx context.Context, target domain.WorkspaceTarget) (prompt.SlashCommandCatalog, error) {
	var dir string
	if target != (domain.WorkspaceTarget{}) {
		w, err := a.workspace(ctx, target)
		if err != nil {
			return prompt.SlashCommandCatalog{}, err
		}
		dir = w.dir
	}
	home, _ := os.UserHomeDir()
	return prompt.DiscoverSlashCommands(dir, home, keymap.IsBuiltinSlash), nil
}

type resolvedSlashCommand struct {
	matched          bool
	text             string
	modelSelection   *domain.ModelSelection
	runtimeMode      *domain.RuntimeMode
	interactionMode  *domain.InteractionMode
	providerOverride bool
}

func (a *App) resolveSlashCommand(
	ctx context.Context,
	dir string,
	baseSelection domain.ModelSelection,
	hasExplicitProvider, hasExplicitModel, hasExplicitRuntime, hasExplicitInteraction bool,
	rawText string,
) (resolvedSlashCommand, error) {
	name, rawArgs, ok := prompt.ParseSlashInvocation(rawText)
	if !ok || keymap.IsBuiltinSlash(name) {
		return resolvedSlashCommand{text: rawText}, nil
	}
	home, _ := os.UserHomeDir()
	catalog := prompt.DiscoverSlashCommands(dir, home, keymap.IsBuiltinSlash)
	idx := slices.IndexFunc(catalog.Commands, func(cmd prompt.SlashCommand) bool {
		return cmd.Name == name
	})
	if idx < 0 {
		return resolvedSlashCommand{text: rawText}, nil
	}
	cmd := catalog.Commands[idx]
	res := resolvedSlashCommand{
		matched: true,
		text:    prompt.ExpandSlashCommand(cmd, rawArgs),
	}

	targetProvider := domain.ProviderInstanceID(strings.TrimSpace(cmd.Provider))
	targetModel := strings.TrimSpace(cmd.Model)
	if targetProvider == "" && strings.Contains(targetModel, "/") {
		prefix, rest, _ := strings.Cut(targetModel, "/")
		if _, found := a.registry.Get(domain.ProviderInstanceID(prefix)); found {
			targetProvider = domain.ProviderInstanceID(prefix)
			targetModel = strings.TrimSpace(rest)
		}
	}

	if targetProvider != "" || targetModel != "" {
		providerID := cmp.Or(targetProvider, baseSelection.InstanceID)
		adapter, err := a.registry.MustGet(providerID)
		if err != nil {
			return resolvedSlashCommand{}, fmt.Errorf("slash command /%s: provider %q is not available", cmd.Name, providerID)
		}
		probe := a.cachedProbe(ctx, adapter)
		if !probe.Available {
			return resolvedSlashCommand{}, fmt.Errorf("slash command /%s: provider %q is not available", cmd.Name, providerID)
		}
		if targetModel != "" && (len(probe.Models) > 0 || probe.DefaultModel != "") {
			validModel := targetModel == probe.DefaultModel || slices.ContainsFunc(probe.Models, func(m provider.ModelInfo) bool {
				return m.ID == targetModel
			})
			if !validModel {
				return resolvedSlashCommand{}, fmt.Errorf("slash command /%s: model %q is not available for provider %q", cmd.Name, targetModel, providerID)
			}
		}
		override := baseSelection
		changed := false
		if targetProvider != "" && !hasExplicitProvider {
			if targetProvider != baseSelection.InstanceID {
				override.InstanceID = targetProvider
				override.Model = ""
				override.Options = nil
				if targetModel == "" && !adapter.Driver().SpeaksACP() {
					override.Model = provider.ResolveDefaultModel(probe.Models, probe.DefaultModel)
				}
				res.providerOverride = true
			} else {
				override.InstanceID = targetProvider
			}
			changed = true
		}
		if targetModel != "" && !hasExplicitModel {
			override.Model = targetModel
			changed = true
		}
		if changed {
			res.modelSelection = &override
		}
	}

	if mode := strings.TrimSpace(cmd.Mode); mode != "" {
		if interaction, err := domain.ParseInteractionMode(mode); err == nil {
			if !hasExplicitInteraction {
				res.interactionMode = &interaction
			}
		} else if runtimeMode, err := domain.ParseRuntimeMode(mode); err == nil {
			if !hasExplicitRuntime {
				res.runtimeMode = &runtimeMode
			}
		} else {
			return resolvedSlashCommand{}, fmt.Errorf("slash command /%s: invalid mode %q (expected %s, or %s)", cmd.Name, mode, domain.ValidInteractionModesDescription(), domain.ValidRuntimeModesDescription())
		}
	}

	return res, nil
}

func (a *App) models(ctx context.Context) []string {
	var names []string
	for _, p := range a.CachedProviderModels(ctx) {
		for _, model := range p.Models {
			names = append(names, string(p.InstanceID)+"/"+model.ID)
		}
		if p.DefaultModel != "" {
			names = append(names, string(p.InstanceID)+"/"+p.DefaultModel)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func (a *App) Suggest(ctx context.Context, in prompt.Suggestions) ([]prompt.Choice, error) {
	if in.Token == "" {
		return nil, nil
	}
	var choices []prompt.Choice
	if in.Token[0] == '@' {
		threads, err := a.ListThreads(ctx, ThreadFilter{})
		if err != nil {
			return nil, err
		}
		for _, t := range threads {
			choices = append(choices, prompt.Choice{Label: "@thread " + t.Title + " " + string(t.ID), Text: prompt.Thread(t.ID, t.Title)})
		}
		projects, err := a.ListProjects(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			choices = append(choices, prompt.Choice{Label: "@project " + p.Title + " " + p.WorkspaceRoot, Text: prompt.Project(p)})
		}
		for _, model := range a.models(ctx) {
			choices = append(choices, prompt.Choice{Label: "@model " + model, Text: "Model " + model})
		}
		return choices, nil
	}
	var w workspace
	if in.Target != (domain.WorkspaceTarget{}) {
		resolved, err := a.workspace(ctx, in.Target)
		if err != nil {
			return nil, err
		}
		w = resolved
	}
	if in.Token[0] == '#' {
		linked, err := a.store.ThreadLinks().ListPullRequests(ctx, w.thread.ID)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		add := func(number int, title, url string) {
			if url == "" || seen[url] {
				return
			}
			seen[url] = true
			choices = append(choices, prompt.Choice{Label: fmt.Sprintf("#%d %s", number, title), Text: url})
		}
		for _, pr := range linked {
			add(pr.Number, pr.Title, pr.URL)
		}
		if w.dir != "" {
			prs, err := a.forgeClient.ListPRs(ctx, w.dir, "open", in.Token[1:], 30)
			if err != nil && len(choices) == 0 {
				return nil, err
			}
			for _, pr := range prs {
				add(pr.Number, pr.Title, pr.URL)
			}
		}
		return choices, nil
	}
	for _, s := range a.skills(w) {
		if in.Token[0] == ':' {
			choices = append(choices, prompt.Choice{Label: ":" + s.Name, Text: s.Body, Editable: true})
		} else {
			choices = append(choices, prompt.Choice{Label: "$" + s.Name, Text: s.Reference()})
		}
	}
	return choices, nil
}

func uniqueReference(kind, q string, matches []string) (string, error) {
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%s %q not found or disabled", kind, q)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous %s %q, specify a full identifier", kind, q)
	}
}

func (a *App) expand(ctx context.Context, target domain.WorkspaceTarget, text string, refs prompt.References) (string, error) {
	if refs.Empty() {
		return text, nil
	}
	w, err := a.workspace(ctx, target)
	if err != nil {
		return "", err
	}
	parts := []string{}
	if text != "" {
		parts = append(parts, text)
	}
	for _, name := range refs.Files {
		ref, err := resolveWorkspaceFile(w, name)
		if err != nil {
			return "", err
		}
		switch {
		case ref.isDir:
			formatted, err := prompt.FormatDirectoryRef(ref.path)
			if err != nil {
				return "", err
			}
			parts = append(parts, formatted)
		case ref.lineRange != nil:
			formatted, err := prompt.FormatFileLineRange(ref.path, *ref.lineRange)
			if err != nil {
				return "", err
			}
			parts = append(parts, formatted)
		default:
			parts = append(parts, "File "+ref.path)
		}
	}
	if len(refs.Threads) > 0 {
		threads, err := a.ListThreads(ctx, ThreadFilter{IncludeArchived: true})
		if err != nil {
			return "", err
		}
		for _, id := range refs.Threads {
			var matches []string
			for _, t := range threads {
				ref := prompt.Thread(t.ID, t.Title)
				if string(t.ID) == id || t.ID.Link() == id {
					matches = []string{ref}
					break
				}
				if strings.HasPrefix(string(t.ID), id) || strings.EqualFold(t.Title, id) {
					matches = append(matches, ref)
				}
			}
			ref, err := uniqueReference("thread", id, matches)
			if err != nil {
				return "", err
			}
			parts = append(parts, ref)
		}
	}
	for _, id := range refs.Projects {
		p, err := a.ResolveProject(ctx, id)
		if err != nil {
			return "", err
		}
		parts = append(parts, prompt.Project(p))
	}
	if len(refs.Models) > 0 {
		models := a.models(ctx)
		for _, id := range refs.Models {
			var matches []string
			for _, model := range models {
				_, name, _ := strings.Cut(model, "/")
				if id == model {
					matches = []string{model}
					break
				}
				if name == id {
					matches = append(matches, model)
				}
			}
			ref, err := uniqueReference("model", id, matches)
			if err != nil {
				return "", err
			}
			parts = append(parts, "Model "+ref)
		}
	}
	for _, id := range refs.PRs {
		pr, err := a.prIdentity(ctx, w, id)
		if err != nil {
			return "", err
		}
		parts = append(parts, pr.URL)
	}
	if len(refs.Skills)+len(refs.Expand) > 0 {
		skills := a.skills(w)
		for i, name := range slices.Concat(refs.Skills, refs.Expand) {
			idx := slices.IndexFunc(skills, func(s prompt.Skill) bool { return s.Name == name || s.Path == name })
			if idx < 0 {
				return "", fmt.Errorf("skill %q not found or disabled", name)
			}
			if i < len(refs.Skills) {
				parts = append(parts, skills[idx].Reference())
			} else {
				parts = append(parts, skills[idx].Body)
			}
		}
	}
	for _, q := range refs.Quotes {
		parts = append(parts, prompt.Quote(q))
	}
	for _, raw := range refs.Comments {
		comment, err := a.diffComment(ctx, w, raw)
		if err != nil {
			return "", err
		}
		parts = append(parts, comment)
	}
	return strings.Join(parts, "\n\n"), nil
}

type resolvedWorkspaceRef struct {
	path      string
	isDir     bool
	lineRange *prompt.LineRange
}

func resolveWorkspaceFile(w workspace, name string) (resolvedWorkspaceRef, error) {
	rawPath, lineRange, err := prompt.ParseFileLineRange(name)
	if err != nil {
		return resolvedWorkspaceRef{}, err
	}
	cleanName := strings.TrimRight(rawPath, "/")
	if cleanName == "" && strings.HasPrefix(rawPath, "/") {
		cleanName = "/"
	}
	checkCandidate := func(candidate string) (resolvedWorkspaceRef, bool, error) {
		info, err := os.Stat(candidate)
		if err != nil {
			return resolvedWorkspaceRef{}, false, nil
		}
		if info.IsDir() {
			if lineRange != nil {
				return resolvedWorkspaceRef{}, true, fmt.Errorf("cannot specify a line range for directory %q", name)
			}
			return resolvedWorkspaceRef{path: candidate, isDir: true}, true, nil
		}
		if info.Mode().IsRegular() {
			return resolvedWorkspaceRef{path: candidate, lineRange: lineRange}, true, nil
		}
		return resolvedWorkspaceRef{}, false, nil
	}
	if filepath.IsAbs(cleanName) {
		ref, matched, err := checkCandidate(cleanName)
		if err != nil {
			return resolvedWorkspaceRef{}, err
		}
		if matched {
			return ref, nil
		}
		return resolvedWorkspaceRef{}, fmt.Errorf("file %q not found", name)
	}
	primary := filepath.Join(w.dir, filepath.FromSlash(cleanName))
	if ref, matched, err := checkCandidate(primary); err != nil {
		return resolvedWorkspaceRef{}, err
	} else if matched {
		return ref, nil
	}
	slashName := filepath.ToSlash(cleanName)
	for _, dir := range w.additionalDirs {
		candidate := filepath.Join(dir, filepath.FromSlash(cleanName))
		if ref, matched, err := checkCandidate(candidate); err != nil {
			return resolvedWorkspaceRef{}, err
		} else if matched {
			return ref, nil
		}
		base := filepath.Base(dir)
		if slashName == base {
			if ref, matched, err := checkCandidate(dir); err != nil {
				return resolvedWorkspaceRef{}, err
			} else if matched {
				return ref, nil
			}
		}
		if rel, ok := strings.CutPrefix(slashName, base+"/"); ok && rel != "" {
			candidate = filepath.Join(dir, filepath.FromSlash(rel))
			if ref, matched, err := checkCandidate(candidate); err != nil {
				return resolvedWorkspaceRef{}, err
			} else if matched {
				return ref, nil
			}
		}
	}
	return resolvedWorkspaceRef{}, fmt.Errorf("file %q not found", primary)
}

func (a *App) prIdentity(ctx context.Context, w workspace, raw string) (forge.PullRequestIdentity, error) {
	number, err := strconv.Atoi(strings.TrimPrefix(raw, "#"))
	if err != nil || number <= 0 {
		return forge.ParsePullRequestURL(raw)
	}
	if w.thread.ID != "" {
		links, err := a.store.ThreadLinks().ListPullRequests(ctx, w.thread.ID)
		if err != nil {
			return forge.PullRequestIdentity{}, err
		}
		var found []string
		for _, pr := range links {
			if pr.Number == number {
				found = append(found, pr.URL)
			}
		}
		if len(found) > 1 {
			return forge.PullRequestIdentity{}, fmt.Errorf("ambiguous PR number, specify a URL")
		}
		if len(found) == 1 {
			return forge.ParsePullRequestURL(found[0])
		}
	}
	pr, err := a.forgeClient.ReadPR(ctx, w.dir, forge.PullRequestIdentity{Number: number}, nil)
	return pr.PullRequestIdentity, err
}
