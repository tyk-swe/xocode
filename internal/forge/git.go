package forge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/tyk-swe/xocode/internal/proc"
)

type LocalGitHook struct {
	Name    string
	Source  string
	Command string
}

func (h LocalGitHook) Describe() string {
	if h.Command != "" {
		return fmt.Sprintf("%s (%s = %s)", h.Name, h.Source, h.Command)
	}
	return fmt.Sprintf("%s (%s)", h.Name, h.Source)
}

func ResolveHeadBranch(ctx context.Context, cwd, head string) (string, error) {
	return headBranch(ctx, cwd, head)
}

func InspectPushHooks(ctx context.Context, cwd string) ([]LocalGitHook, error) {
	if cwd == "" {
		return nil, errors.New("no repository folder")
	}
	var hooks []LocalGitHook

	hooksDir, err := resolveHooksDir(ctx, cwd)
	if err != nil {
		return nil, err
	}
	if hooksDir != "" {
		for _, name := range []string{"pre-push", "reference-transaction"} {
			hookPath := filepath.Join(hooksDir, name)
			if isExecutableHookFile(hookPath) {
				hooks = append(hooks, LocalGitHook{
					Name:   name,
					Source: hookPath,
				})
			}
		}
	}

	configHooks, err := inspectConfigCommandHooks(ctx, cwd)
	if err != nil {
		return nil, err
	}
	hooks = append(hooks, configHooks...)

	sort.Slice(hooks, func(i, j int) bool {
		if hooks[i].Name != hooks[j].Name {
			return hooks[i].Name < hooks[j].Name
		}
		if hooks[i].Source != hooks[j].Source {
			return hooks[i].Source < hooks[j].Source
		}
		return hooks[i].Command < hooks[j].Command
	})
	return hooks, nil
}

func resolveHooksDir(ctx context.Context, cwd string) (string, error) {
	configured, ok, err := gitConfigOptional(ctx, cwd, "--path", "--get", "core.hooksPath")
	if err != nil {
		return "", err
	}
	if ok && strings.TrimSpace(configured) != "" {
		p := strings.TrimSpace(configured)
		if filepath.IsAbs(p) {
			return p, nil
		}
		top, err := gitOutput(ctx, cwd, "rev-parse", "--show-toplevel")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(top) == "" {
			return filepath.Join(cwd, p), nil
		}
		return filepath.Join(strings.TrimSpace(top), p), nil
	}
	gitHooks, err := gitOutput(ctx, cwd, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(gitHooks)
	if p == "" {
		return "", nil
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return p, nil
}

func isExecutableHookFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

type gitConfigEntry struct {
	key string
	val string
}

func parseNullConfigEntries(raw string) []gitConfigEntry {
	if raw == "" {
		return nil
	}
	var out []gitConfigEntry
	for entry := range strings.SplitSeq(raw, "\x00") {
		if entry == "" {
			continue
		}
		key, val, found := strings.Cut(entry, "\n")
		if !found {
			continue
		}
		out = append(out, gitConfigEntry{key: key, val: val})
	}
	return out
}

func inspectConfigCommandHooks(ctx context.Context, cwd string) ([]LocalGitHook, error) {
	out, ok, err := gitConfigOptional(ctx, cwd, "--null", "--get-regexp", `^hook\..*\.command$`)
	if err != nil || !ok || out == "" {
		return nil, err
	}
	eventsOut, _, err := gitConfigOptional(ctx, cwd, "--null", "--get-regexp", `^hook\..*\.event$`)
	if err != nil {
		return nil, err
	}
	eventsByHook := parseHookEvents(eventsOut)

	var hooks []LocalGitHook
	for _, entry := range parseNullConfigEntries(out) {
		cmdVal := strings.TrimSpace(entry.val)
		if cmdVal == "" {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.key, "hook."), ".command")
		if events, hasEvents := eventsByHook[name]; hasEvents && !hasPushHookEvent(events) {
			continue
		}
		if name == "" {
			name = entry.key
		}
		hooks = append(hooks, LocalGitHook{
			Name:    name,
			Source:  entry.key,
			Command: cmdVal,
		})
	}
	return hooks, nil
}

func parseHookEvents(raw string) map[string][]string {
	entries := parseNullConfigEntries(raw)
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for _, entry := range entries {
		eventVal := strings.ToLower(strings.TrimSpace(entry.val))
		if eventVal == "" {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.key, "hook."), ".event")
		out[name] = append(out[name], eventVal)
	}
	return out
}

func hasPushHookEvent(events []string) bool {
	for _, event := range events {
		if event == "pre-push" || event == "reference-transaction" {
			return true
		}
	}
	return false
}

func gitConfigOptional(ctx context.Context, cwd string, args ...string) (string, bool, error) {
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmdArgs := append([]string{"config"}, args...)
	cmd := exec.CommandContext(runCtx, "git", cmdArgs...)
	cmd.Dir = cwd
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
		return "", false, nil
	}
	return "", false, errors.New(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
}

func gitOutput(ctx context.Context, cwd string, args ...string) (string, error) {
	if cwd == "" {
		return "", errors.New("no repository folder")
	}
	runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = cwd
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", errors.New(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func runGit(ctx context.Context, cwd string, args ...string) error {
	_, err := gitOutput(ctx, cwd, args...)
	return err
}

func originRemote(ctx context.Context, cwd string) (string, error) {
	urls, err := gitOutput(ctx, cwd, "config", "--get-all", "remote.origin.url")
	first, _, _ := strings.Cut(urls, "\n")
	return first, err
}

func headBranch(ctx context.Context, cwd, head string) (string, error) {
	if h := strings.TrimSpace(head); h != "" {
		return h, nil
	}
	branch, err := gitOutput(ctx, cwd, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", errors.New("pass head, the checkout is not on a branch")
	}
	return branch, nil
}

func pushBranch(ctx context.Context, cwd, branch string) error {
	ref := "refs/heads/" + branch
	if err := runGit(ctx, cwd, "show-ref", "--verify", "--quiet", ref); err != nil {
		return fmt.Errorf("head %q is not a local branch", branch)
	}
	if err := runGit(ctx, cwd, "push", "-u", "--", "origin", ref+":"+ref); err != nil {
		return fmt.Errorf("git push -u origin %s: %w", branch, err)
	}
	return nil
}

func tailLog(raw string, lines int) (string, bool) {
	all := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(all) <= lines {
		return strings.Join(all, "\n"), false
	}
	return strings.Join(all[len(all)-lines:], "\n"), true
}
