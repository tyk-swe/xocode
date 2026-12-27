package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const defaultForgeTriggerLimit = 20

type workflowFileMeta struct {
	name    string
	size    int64
	modTime time.Time
	mode    os.FileMode
}

type cachedWorkflowDef struct {
	def  workflow.Definition
	hash string
}

type workflowDirEntry struct {
	exists bool
	files  []workflowFileMeta
	defs   []cachedWorkflowDef
	err    error
}

type workflowDirCache struct {
	mu      sync.Mutex
	entries map[string]workflowDirEntry
	loadDir func(string) ([]workflow.Definition, error)
}

func newWorkflowDirCache() *workflowDirCache {
	return &workflowDirCache{
		entries: make(map[string]workflowDirEntry),
		loadDir: workflow.DiscoverDir,
	}
}

func (c *workflowDirCache) discoverDir(dir string) ([]cachedWorkflowDef, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	exists, files, err := snapshotWorkflowDir(dir)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	entry, ok := c.entries[dir]
	load := c.loadDir
	c.mu.Unlock()
	if ok && entry.exists == exists && workflowFileMetaEqual(entry.files, files) {
		return entry.defs, entry.err
	}
	if !exists {
		c.mu.Lock()
		c.entries[dir] = workflowDirEntry{exists: false}
		c.mu.Unlock()
		return nil, nil
	}
	if load == nil {
		load = workflow.DiscoverDir
	}
	defs, loadErr := load(dir)
	var cached []cachedWorkflowDef
	if loadErr == nil {
		cached = make([]cachedWorkflowDef, len(defs))
		for i, def := range defs {
			cached[i] = cachedWorkflowDef{
				def:  def,
				hash: config.HashBytes([]byte(def.RawYAML)),
			}
		}
	}
	c.mu.Lock()
	c.entries[dir] = workflowDirEntry{
		exists: true,
		files:  files,
		defs:   cached,
		err:    loadErr,
	}
	c.mu.Unlock()
	return cached, loadErr
}

func snapshotWorkflowDir(dir string) (bool, []workflowFileMeta, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		return false, nil, err
	}
	var files []workflowFileMeta
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !workflow.IsYAMLFile(name) {
			continue
		}
		info, infoErr := workflowEntryInfo(dir, entry)
		if infoErr != nil {
			if errors.Is(infoErr, os.ErrNotExist) {
				continue
			}
			return false, nil, infoErr
		}
		files = append(files, workflowFileMeta{
			name:    name,
			size:    info.Size(),
			modTime: info.ModTime(),
			mode:    info.Mode(),
		})
	}
	slices.SortFunc(files, func(a, b workflowFileMeta) int {
		return cmp.Compare(a.name, b.name)
	})
	return true, files, nil
}

func workflowEntryInfo(dir string, entry os.DirEntry) (os.FileInfo, error) {
	if entry.Type()&os.ModeSymlink == 0 {
		return entry.Info()
	}
	info, err := os.Stat(filepath.Join(dir, entry.Name()))
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return entry.Info()
	}
	return info, err
}

func workflowFileMetaEqual(a, b []workflowFileMeta) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].name != b[i].name || a[i].size != b[i].size || a[i].mode != b[i].mode || !a[i].modTime.Equal(b[i].modTime) {
			return false
		}
	}
	return true
}

func resolveGlobalWorkflowsDir(homeDir string) string {
	if homeDir == "" {
		if resolved, err := config.ResolveHomeDir(); err == nil {
			homeDir = resolved
		}
	}
	if homeDir == "" {
		return ""
	}
	return filepath.Join(homeDir, config.WorkflowsDirName)
}

func (a *App) workflowDirCache() *workflowDirCache {
	a.workflowCacheOnce.Do(func() {
		if a.workflowCache == nil {
			a.workflowCache = newWorkflowDirCache()
		}
	})
	return a.workflowCache
}

type scheduleSlotKey struct {
	projectID    domain.ProjectID
	workflowName string
	triggerIndex int
}

type scheduleSlotCache struct {
	mu      sync.Mutex
	entries map[scheduleSlotKey]string
}

func (c *scheduleSlotCache) has(key scheduleSlotKey, dedupeKey string) bool {
	c.mu.Lock()
	got, ok := c.entries[key]
	c.mu.Unlock()
	return ok && got == dedupeKey
}

func (c *scheduleSlotCache) record(key scheduleSlotKey, dedupeKey string) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[scheduleSlotKey]string)
	}
	c.entries[key] = dedupeKey
	c.mu.Unlock()
}

func (c *scheduleSlotCache) prune(active map[scheduleSlotKey]struct{}) {
	c.mu.Lock()
	for key := range c.entries {
		if _, ok := active[key]; !ok {
			delete(c.entries, key)
		}
	}
	c.mu.Unlock()
}

func mergeTrustedTriggerWorkflows(globalDefs, projectDefs []cachedWorkflowDef, trusted []string) []workflow.Definition {
	byName := make(map[string]cachedWorkflowDef, len(globalDefs)+len(projectDefs))
	for _, item := range globalDefs {
		byName[item.def.Name] = item
	}
	for _, item := range projectDefs {
		byName[item.def.Name] = item
	}
	var out []workflow.Definition
	for _, item := range byName {
		if len(item.def.Triggers) == 0 || !slices.Contains(trusted, item.hash) {
			continue
		}
		out = append(out, item.def)
	}
	slices.SortFunc(out, func(a, b workflow.Definition) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	return out
}

func (a *App) trustedTriggerWorkflowsForTick(
	cache *workflowDirCache,
	globalDir string,
	globalDefs *[]cachedWorkflowDef,
	globalErr *error,
	globalLoaded *bool,
	project domain.Project,
) []workflow.Definition {
	if len(project.TrustedWorkflowTriggers) == 0 {
		return nil
	}
	if !*globalLoaded {
		*globalDefs, *globalErr = cache.discoverDir(globalDir)
		*globalLoaded = true
	}
	if *globalErr != nil {
		return nil
	}
	var projectDefs []cachedWorkflowDef
	if project.WorkspaceRoot != "" {
		var err error
		projectDir := filepath.Join(project.WorkspaceRoot, config.DefaultDirName, config.WorkflowsDirName)
		projectDefs, err = cache.discoverDir(projectDir)
		if err != nil {
			return nil
		}
	}
	return mergeTrustedTriggerWorkflows(*globalDefs, projectDefs, project.TrustedWorkflowTriggers)
}

func (a *App) PollWorkflowScheduleTriggers(ctx context.Context, now time.Time) {
	projects, err := a.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	cache := a.workflowDirCache()
	slotCache := &a.scheduleSlots
	globalDir := resolveGlobalWorkflowsDir(a.Config().HomeDir)
	var globalDefs []cachedWorkflowDef
	var globalErr error
	globalLoaded := false
	activeSlots := make(map[scheduleSlotKey]struct{})
	for _, project := range projects {
		if ctx.Err() != nil {
			return
		}
		for _, def := range a.trustedTriggerWorkflowsForTick(cache, globalDir, &globalDefs, &globalErr, &globalLoaded, project) {
			for idx, trigger := range def.Triggers {
				if trigger.Type != workflow.TriggerTypeSchedule {
					continue
				}
				slotKey := scheduleSlotKey{
					projectID:    project.ID,
					workflowName: def.Name,
					triggerIndex: idx,
				}
				activeSlots[slotKey] = struct{}{}
				slot, due := scheduleTriggerSlot(trigger, now)
				if !due {
					continue
				}
				scheduledAt := slot.UTC().Format(time.RFC3339)
				dedupeKey := fmt.Sprintf("trigger:schedule:%s:%d:%s", def.Name, idx, scheduledAt)
				if slotCache.has(slotKey, dedupeKey) {
					continue
				}
				inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
					"type":        string(workflow.TriggerTypeSchedule),
					"scheduledAt": scheduledAt,
				})
				if _, err := a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey); err == nil {
					slotCache.record(slotKey, dedupeKey)
				}
			}
		}
	}
	if globalErr == nil {
		slotCache.prune(activeSlots)
	}
}

func scheduleTriggerSlot(t workflow.TriggerSpec, now time.Time) (time.Time, bool) {
	utcNow := now.UTC()
	if every := strings.TrimSpace(t.Every); every != "" {
		dur, err := time.ParseDuration(every)
		if err != nil || dur < time.Second {
			return time.Time{}, false
		}
		return utcNow.Truncate(dur), true
	}
	if tod := strings.TrimSpace(t.TimeOfDay); tod != "" {
		at, err := time.Parse("15:04", tod)
		if err != nil {
			return time.Time{}, false
		}
		loc, err := time.LoadLocation(cmp.Or(strings.TrimSpace(t.TimeZone), "UTC"))
		if err != nil {
			return time.Time{}, false
		}
		localNow := utcNow.In(loc)
		candidate := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), at.Hour(), at.Minute(), 0, 0, loc)
		if candidate.After(localNow) {
			return time.Time{}, false
		}
		if len(t.Weekdays) > 0 && !slices.Contains(t.Weekdays, int(candidate.Weekday())) {
			return time.Time{}, false
		}
		return candidate.UTC(), true
	}
	return time.Time{}, false
}

func (a *App) PollWorkflowForgeTriggers(ctx context.Context) {
	projects, err := a.store.Projects().List(ctx, false)
	if err != nil {
		return
	}
	a.pollWorkflowForgeTriggers(ctx, projects)
}

func (a *App) pollWorkflowForgeTriggers(ctx context.Context, projects []domain.Project) {
	if a.forgeClient == nil {
		return
	}
	cache := a.workflowDirCache()
	globalDir := resolveGlobalWorkflowsDir(a.Config().HomeDir)
	var globalDefs []cachedWorkflowDef
	var globalErr error
	globalLoaded := false
	for _, project := range projects {
		if ctx.Err() != nil {
			return
		}
		for _, def := range a.trustedTriggerWorkflowsForTick(cache, globalDir, &globalDefs, &globalErr, &globalLoaded, project) {
			for idx, trigger := range def.Triggers {
				switch trigger.Type {
				case workflow.TriggerTypeIssue:
					a.fireIssueTrigger(ctx, project, def, idx, trigger)
				case workflow.TriggerTypePullRequest:
					a.firePullRequestTrigger(ctx, project, def, idx, trigger)
				}
			}
		}
	}
}

func (a *App) fireIssueTrigger(ctx context.Context, project domain.Project, def workflow.Definition, idx int, trigger workflow.TriggerSpec) {
	var gitHost forge.IssueTracker
	if a.forgeClient != nil {
		gitHost = a.forgeClient
	}
	resolver := forge.NewProjectIssueResolver(project, gitHost, func(ctx context.Context, cfg domain.IssueTracker) (forge.IssueTracker, error) {
		return a.openTracker(ctx, cfg)
	})
	state := cmp.Or(strings.TrimSpace(trigger.State), "open")
	limit := cmp.Or(trigger.Limit, defaultForgeTriggerLimit)
	issues, err := resolver.ListIssues(ctx, project.WorkspaceRoot, state, trigger.Query, limit, "", "")
	if err != nil {
		if project.HasIssueTrackers() {
			slog.Warn("workflow issue trigger skipped: failed to list issues",
				"project_id", project.ID,
				"workflow", def.Name,
				"error", err,
			)
		}
		return
	}
	for _, issue := range issues {
		if !issueHasLabels(issue.Labels, trigger.Labels) {
			continue
		}
		dedupeKey := fmt.Sprintf("trigger:issue:%s:%d:%s", def.Name, idx, issue.Key)
		inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
			"type":   string(workflow.TriggerTypeIssue),
			"key":    issue.Key,
			"title":  issue.Title,
			"url":    issue.URL,
			"state":  issue.State,
			"body":   issue.Body,
			"labels": slices.Clone(issue.Labels),
		})
		_, _ = a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
	}
}

func (a *App) firePullRequestTrigger(ctx context.Context, project domain.Project, def workflow.Definition, idx int, trigger workflow.TriggerSpec) {
	state := cmp.Or(strings.TrimSpace(trigger.State), "open")
	limit := cmp.Or(trigger.Limit, defaultForgeTriggerLimit)
	prs, err := a.forgeClient.ListPRs(ctx, project.WorkspaceRoot, state, trigger.Query, limit)
	if err != nil {
		return
	}
	for _, pr := range prs {
		if trigger.Draft != nil && pr.IsDraft != *trigger.Draft {
			continue
		}
		dedupeKey := fmt.Sprintf("trigger:pull_request:%s:%d:%d", def.Name, idx, pr.Number)
		inputs := mergeTriggerInputs(trigger.Inputs, map[string]any{
			"type":       string(workflow.TriggerTypePullRequest),
			"number":     pr.Number,
			"title":      pr.Title,
			"url":        pr.URL,
			"state":      string(pr.State),
			"author":     pr.Author,
			"headBranch": pr.HeadBranch,
			"baseBranch": pr.BaseBranch,
			"isDraft":    pr.IsDraft,
		})
		_, _ = a.workflows.StartInBackground(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
	}
}

func issueHasLabels(actual, required []string) bool {
	for _, req := range required {
		if !slices.ContainsFunc(actual, func(label string) bool {
			return strings.EqualFold(strings.TrimSpace(label), strings.TrimSpace(req))
		}) {
			return false
		}
	}
	return true
}

func mergeTriggerInputs(static map[string]any, payload map[string]any) map[string]any {
	out := make(map[string]any, len(static)+1)
	maps.Copy(out, static)
	out["trigger"] = payload
	return out
}
