package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

var (
	ErrThreadBusyForHandoff = errors.New("thread has active or unfinished work and cannot be handed off")
	ErrDirtyTargetWorkspace = errors.New("target workspace has uncommitted changes")
)

type HandoffFile struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"contentBase64"`
	Mode          uint32 `json:"mode"`
}

type ThreadHandoffBundle struct {
	Version                int                          `json:"version"`
	SourceEnvironmentID    domain.EnvironmentID         `json:"sourceEnvironmentId"`
	SourceEnvironmentLabel string                       `json:"sourceEnvironmentLabel"`
	SourceThreadID         domain.ThreadID              `json:"sourceThreadId"`
	Title                  string                       `json:"title"`
	ProjectTitle           string                       `json:"projectTitle"`
	ModelSelection         domain.ModelSelection        `json:"modelSelection"`
	RuntimeMode            domain.RuntimeMode           `json:"runtimeMode"`
	InteractionMode        domain.InteractionMode       `json:"interactionMode"`
	Branch                 string                       `json:"branch,omitempty"`
	HeadSHA                string                       `json:"headSha,omitempty"`
	BaseSHA                string                       `json:"baseSha,omitempty"`
	UnpushedCommitCount    int                          `json:"unpushedCommitCount,omitempty"`
	GitBundleBase64        string                       `json:"gitBundleBase64,omitempty"`
	UncommittedPatch       string                       `json:"uncommittedPatch,omitempty"`
	UntrackedFiles         []HandoffFile                `json:"untrackedFiles,omitempty"`
	ContextHandoff         *domain.ContextHandoff       `json:"contextHandoff,omitempty"`
	Messages               []domain.ConversationMessage `json:"messages,omitempty"`
}

type ImportThreadHandoffInput struct {
	Bundle      ThreadHandoffBundle `json:"bundle"`
	Project     string              `json:"project,omitempty"`
	UseWorktree bool                `json:"useWorktree,omitempty"`
	Branch      string              `json:"branch,omitempty"`
}

func (a *App) ExportThreadHandoff(ctx context.Context, threadID domain.ThreadID) (ThreadHandoffBundle, error) {
	proj, err := a.loadThreadProjection(ctx, threadID)
	if err != nil {
		return ThreadHandoffBundle{}, err
	}
	if proj.Thread.DeletedAt != nil {
		return ThreadHandoffBundle{}, orchestrator.ErrThreadDeleted
	}
	shell := domain.BuildThreadShell(proj)
	if shell.ActiveRunID != nil ||
		shell.QueuedRunCount > 0 ||
		shell.RunningTaskCount > 0 ||
		shell.RunningNativeCount > 0 ||
		shell.PendingRuntimeRequest != nil ||
		proj.Thread.RollbackRequestID != nil ||
		domain.IsRunActive(domain.RunStatus(shell.Status)) {
		return ThreadHandoffBundle{}, fmt.Errorf("%w: thread %s is %s", ErrThreadBusyForHandoff, threadID, shell.Status)
	}

	project, ok, err := a.engine.Projects.GetProject(ctx, proj.Thread.ProjectID)
	if err != nil {
		return ThreadHandoffBundle{}, err
	}
	if !ok {
		return ThreadHandoffBundle{}, fmt.Errorf("%w: %s", orchestrator.ErrProjectNotFound, proj.Thread.ProjectID)
	}

	workdir := cmp.Or(strings.TrimSpace(proj.Thread.WorktreePath), strings.TrimSpace(project.WorkspaceRoot))
	cfg := a.Config()
	bundle := ThreadHandoffBundle{
		Version:                1,
		SourceEnvironmentID:    cfg.EnvironmentID,
		SourceEnvironmentLabel: cfg.EnvironmentLabel,
		SourceThreadID:         proj.Thread.ID,
		Title:                  proj.Thread.Title,
		ProjectTitle:           project.Title,
		ModelSelection:         proj.Thread.ModelSelection,
		RuntimeMode:            proj.Thread.RuntimeMode,
		InteractionMode:        proj.Thread.InteractionMode,
		Branch:                 proj.Thread.Branch,
		ContextHandoff:         handoff.BuildHandoff(&proj, 0),
		Messages:               proj.Messages,
	}

	if workdir != "" {
		if root, err := checkpoint.RepoRoot(ctx, workdir); err == nil && root != "" {
			if err := populateGitHandoff(ctx, workdir, &bundle); err != nil {
				return ThreadHandoffBundle{}, err
			}
		}
	}
	return bundle, nil
}

func populateGitHandoff(ctx context.Context, workdir string, bundle *ThreadHandoffBundle) error {
	if branch, err := gitOutput(ctx, workdir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && branch != "" && branch != "HEAD" {
		bundle.Branch = branch
	}
	headSHA, err := gitOutput(ctx, workdir, "rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	bundle.HeadSHA = headSHA

	bundleSpec := "HEAD"
	if upstream, err := gitOutput(ctx, workdir, "rev-parse", "--abbrev-ref", "@{u}"); err == nil && upstream != "" {
		if base, err := gitOutput(ctx, workdir, "merge-base", "HEAD", upstream); err == nil && base != "" {
			bundle.BaseSHA = base
			if countOut, err := gitOutput(ctx, workdir, "rev-list", "--count", base+"..HEAD"); err == nil {
				var count int
				_, _ = fmt.Sscanf(countOut, "%d", &count)
				bundle.UnpushedCommitCount = count
				if count > 0 {
					bundleSpec = base + "..HEAD"
				} else {
					bundleSpec = ""
				}
			}
		}
	} else if countOut, err := gitOutput(ctx, workdir, "rev-list", "--count", "HEAD"); err == nil {
		_, _ = fmt.Sscanf(countOut, "%d", &bundle.UnpushedCommitCount)
	}

	if bundleSpec != "" {
		tmpFile, err := os.CreateTemp("", "xocode-handoff-*.bundle")
		if err != nil {
			return err
		}
		tmpPath := tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)

		if _, err := gitRun(ctx, workdir, "bundle", "create", tmpPath, bundleSpec); err != nil {
			return fmt.Errorf("create git bundle: %w", err)
		}
		raw, err := os.ReadFile(tmpPath)
		if err != nil {
			return err
		}
		bundle.GitBundleBase64 = base64.StdEncoding.EncodeToString(raw)
	}

	patch, err := gitRawOutput(ctx, workdir, "diff", "--binary", "HEAD")
	if err != nil {
		return fmt.Errorf("capture uncommitted diff: %w", err)
	}
	bundle.UncommittedPatch = string(patch)

	untrackedRaw, err := gitRawOutput(ctx, workdir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("list untracked files: %w", err)
	}
	for _, entry := range bytes.Split(untrackedRaw, []byte{0}) {
		rel := string(entry)
		if rel == "" {
			continue
		}
		full := filepath.Join(workdir, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot hand off non-regular file %q", rel)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		bundle.UntrackedFiles = append(bundle.UntrackedFiles, HandoffFile{
			Path:          filepath.ToSlash(rel),
			ContentBase64: base64.StdEncoding.EncodeToString(data),
			Mode:          uint32(info.Mode().Perm()),
		})
	}
	return nil
}

func (a *App) ImportThreadHandoff(ctx context.Context, in ImportThreadHandoffInput) (domain.ThreadProjection, error) {
	if in.Bundle.Version <= 0 {
		return domain.ThreadProjection{}, fmt.Errorf("invalid thread handoff bundle version %d", in.Bundle.Version)
	}
	if err := checkPairingScopeRuntimeMode(ctx, cmp.Or(in.Bundle.RuntimeMode, domain.RuntimeModeApprovalRequired)); err != nil {
		return domain.ThreadProjection{}, err
	}
	project, err := a.resolveHandoffTargetProject(ctx, in.Project, in.Bundle.ProjectTitle)
	if err != nil {
		return domain.ThreadProjection{}, err
	}

	targetWorkdir := project.WorkspaceRoot
	var worktreePath string
	worktreeOwned := false
	imported := false
	branch := cmp.Or(strings.TrimSpace(in.Branch), strings.TrimSpace(in.Bundle.Branch))

	isGit := false
	if root, err := checkpoint.RepoRoot(ctx, project.WorkspaceRoot); err == nil && root != "" {
		isGit = true
	}

	if !isGit && (in.Bundle.HeadSHA != "" || in.Bundle.GitBundleBase64 != "" || in.Bundle.UncommittedPatch != "" || len(in.Bundle.UntrackedFiles) > 0) {
		return domain.ThreadProjection{}, fmt.Errorf("Git handoff requires a Git repository on the peer")
	}
	if isGit {
		if in.UseWorktree {
			branch = strings.TrimSpace(in.Branch)
			wtDir := filepath.Join(a.Config().HomeDir, "worktrees", "handoff-"+string(domain.NewThreadID()))
			if err := os.MkdirAll(filepath.Dir(wtDir), 0o700); err != nil {
				return domain.ThreadProjection{}, err
			}
			if _, err := gitRun(ctx, project.WorkspaceRoot, "worktree", "add", "--detach", wtDir, "HEAD"); err != nil {
				return domain.ThreadProjection{}, fmt.Errorf("create handoff worktree: %w", err)
			}
			targetWorkdir = wtDir
			worktreePath = wtDir
			worktreeOwned = true
			defer func() {
				if !imported {
					_, _ = gitRun(context.WithoutCancel(ctx), project.WorkspaceRoot, "worktree", "remove", "--force", wtDir)
				}
			}()
		} else {
			statusOut, err := gitOutput(ctx, targetWorkdir, "status", "--porcelain")
			if err != nil {
				return domain.ThreadProjection{}, fmt.Errorf("check target git status: %w", err)
			}
			if strings.TrimSpace(statusOut) != "" {
				return domain.ThreadProjection{}, fmt.Errorf("%w: %s", ErrDirtyTargetWorkspace, targetWorkdir)
			}
		}

		if err := applyGitHandoff(ctx, targetWorkdir, in.Bundle, branch); err != nil {
			return domain.ThreadProjection{}, err
		}
	}

	selection, fallback, err := a.resolveSelectionWithFallback(ctx, &project, in.Bundle.ModelSelection)
	if err != nil {
		requested := in.Bundle.ModelSelection
		selection, fallback, err = a.resolveSelectionWithFallback(ctx, &project, domain.ModelSelection{})
		if err != nil {
			return domain.ThreadProjection{}, err
		}
		if fallback == nil && requested.InstanceID != "" && (requested.InstanceID != selection.InstanceID || requested.Model != selection.Model) {
			fallback = &choices.ProviderFallback{
				Requested:      requested.InstanceID,
				RequestedModel: requested.Model,
				Selected:       selection.InstanceID,
				SelectedModel:  selection.Model,
				Reason:         "unavailable on target server",
			}
		}
	}

	proj, err := a.engine.Transfers.ImportPortableThread(ctx, orchestrator.ImportPortableThreadInput{
		ProjectID:       project.ID,
		Title:           in.Bundle.Title,
		ModelSelection:  selection,
		RuntimeMode:     in.Bundle.RuntimeMode,
		InteractionMode: in.Bundle.InteractionMode,
		Branch:          branch,
		WorktreePath:    worktreePath,
		WorktreeOwned:   worktreeOwned,
		SourceThreadID:  in.Bundle.SourceThreadID,
		Handoff:         in.Bundle.ContextHandoff,
		CreatedBy:       domain.ActorUser,
		CreationSource:  domain.CreationSourceCLI,
	})
	if err != nil {
		return domain.ThreadProjection{}, err
	}
	imported = true
	if notice := fallback.Notice(); notice != "" {
		if recErr := a.engine.Threads.RecordSystemNotice(ctx, proj.Thread.ID, nil, "warning", notice); recErr == nil {
			if updated, ok, getErr := a.engine.Threads.GetThreadProjection(ctx, proj.Thread.ID); getErr == nil && ok {
				proj = updated
			}
		}
	}
	return proj, nil
}

func (a *App) resolveHandoffTargetProject(ctx context.Context, explicit, fallbackTitle string) (domain.Project, error) {
	if strings.TrimSpace(explicit) != "" {
		return a.ResolveProject(ctx, explicit)
	}
	if strings.TrimSpace(fallbackTitle) != "" {
		if p, err := a.ResolveProject(ctx, fallbackTitle); err == nil {
			return p, nil
		}
	}
	all, err := a.ListProjects(ctx)
	if err != nil {
		return domain.Project{}, err
	}
	if len(all) == 1 {
		return all[0], nil
	}
	return domain.Project{}, fmt.Errorf("specify --project to choose a target project on the peer server")
}

func applyGitHandoff(ctx context.Context, workdir string, bundle ThreadHandoffBundle, branch string) error {
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range bundle.UntrackedFiles {
		name := filepath.FromSlash(f.Path)
		if !filepath.IsLocal(name) || name == "." || name != filepath.Clean(name) {
			return fmt.Errorf("invalid handoff file path %q", f.Path)
		}
		for part := range strings.SplitSeq(name, string(filepath.Separator)) {
			if strings.EqualFold(part, ".git") {
				return fmt.Errorf("invalid handoff file path %q", f.Path)
			}
		}
		if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: file %q already exists or is inaccessible in target workspace", ErrDirtyTargetWorkspace, f.Path)
		}
	}

	if bundle.GitBundleBase64 != "" {
		raw, err := base64.StdEncoding.DecodeString(bundle.GitBundleBase64)
		if err != nil {
			return fmt.Errorf("decode git bundle: %w", err)
		}
		tmpFile, err := os.CreateTemp("", "xocode-import-*.bundle")
		if err != nil {
			return err
		}
		tmpPath := tmpFile.Name()
		_, writeErr := tmpFile.Write(raw)
		if err := errors.Join(writeErr, tmpFile.Close()); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		defer os.Remove(tmpPath)

		handoffRef := "refs/xocode/handoff/" + string(domain.NewThreadID())
		if _, err := gitRun(ctx, workdir, "fetch", tmpPath, "HEAD:"+handoffRef); err != nil {
			return fmt.Errorf("fetch git handoff bundle: %w", err)
		}
		defer func() { _, _ = gitRun(context.WithoutCancel(ctx), workdir, "update-ref", "-d", handoffRef) }()
		current, err := gitOutput(ctx, workdir, "branch", "--show-current")
		if err != nil {
			return err
		}
		switch {
		case branch == "":
			if _, err := gitRun(ctx, workdir, "checkout", "--no-overwrite-ignore", "--detach", handoffRef); err != nil {
				return fmt.Errorf("checkout handoff commit: %w", err)
			}
		case branch == current:
			if _, err := gitRun(ctx, workdir, "merge-base", "--is-ancestor", "HEAD", handoffRef); err != nil {
				return fmt.Errorf("handoff would replace local commits on %q, use a new branch or --worktree", branch)
			}
			if _, err := gitRun(ctx, workdir, "merge", "--ff-only", "--no-overwrite-ignore", handoffRef); err != nil {
				return fmt.Errorf("fast-forward handoff branch %q: %w", branch, err)
			}
		default:
			if _, err := gitRun(ctx, workdir, "checkout", "--no-overwrite-ignore", "-b", branch, handoffRef); err != nil {
				return fmt.Errorf("create handoff branch %q: %w", branch, err)
			}
		}
	} else if bundle.HeadSHA != "" {
		head, err := gitOutput(ctx, workdir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if head != bundle.HeadSHA {
			return fmt.Errorf("check out the source commit %s on the peer before importing", bundle.HeadSHA)
		}
	}

	if bundle.UncommittedPatch != "" {
		if err := gitApply(ctx, workdir, []byte(bundle.UncommittedPatch), "--check"); err != nil {
			return fmt.Errorf("%w: patch conflict (%v)", ErrDirtyTargetWorkspace, err)
		}
		if err := gitApply(ctx, workdir, []byte(bundle.UncommittedPatch)); err != nil {
			return fmt.Errorf("apply uncommitted patch: %w", err)
		}
	}

	for _, f := range bundle.UntrackedFiles {
		data, err := base64.StdEncoding.DecodeString(f.ContentBase64)
		if err != nil {
			return fmt.Errorf("decode untracked file %q: %w", f.Path, err)
		}
		dest := filepath.FromSlash(f.Path)
		if err := root.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		file, err := root.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
		if err != nil {
			return err
		}
		_, writeErr := file.Write(data)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func gitRun(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

func gitRawOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return stdout.Bytes(), nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	raw, err := gitRawOutput(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func gitApply(ctx context.Context, dir string, patch []byte, extra ...string) error {
	args := append([]string{"apply", "--binary"}, extra...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(patch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}
