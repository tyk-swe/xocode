package forge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/tyk-swe/xocode/internal/proc"
)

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
