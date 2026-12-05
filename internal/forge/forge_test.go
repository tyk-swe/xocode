package forge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParsePullRequestAndIssueURLs(t *testing.T) {
	pr, err := ParsePullRequestURL("https://github.com/tyk-swe/xocode/pull/42")
	if err != nil {
		t.Fatalf("ParsePullRequestURL: %v", err)
	}
	if pr.Host != "github.com" || pr.Repository != "tyk-swe/xocode" || pr.Number != 42 {
		t.Fatalf("unexpected PR identity: %+v", pr)
	}
	if _, err := ParsePullRequestURL("https://github.com/tyk-swe/xocode/issues/42"); err == nil {
		t.Fatalf("expected issue URL to be rejected as PR")
	}

	host, scope, key, err := ParseIssueURL("https://github.com/tyk-swe/xocode/issues/99")
	if err != nil || host != "github.com" || scope != "tyk-swe/xocode" || key != "99" {
		t.Fatalf("unexpected issue parse: host=%q scope=%q key=%q err=%v", host, scope, key, err)
	}
}

func TestGitHubClientReviewPRInlineAndCIRerun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	ghBin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
echo "ARGS:$*" >> "` + logFile + `"
if [ "$1" = "api" ]; then
  cat >> "` + logFile + `"
  echo "" >> "` + logFile + `"
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "checks" ]; then
  echo '[{"name":"ci/test","state":"FAILURE","link":"https://github.com/tyk-swe/xocode/actions/runs/12345/job/67890"}]'
  exit 0
fi
exit 0
`
	if err := os.WriteFile(ghBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	client := &GitHubClient{Binary: ghBin}
	target := PullRequestIdentity{Host: "github.com", Repository: "tyk-swe/xocode", Number: 17, URL: "https://github.com/tyk-swe/xocode/pull/17"}

	if _, err := client.ReviewPR(context.Background(), ReviewPRInput{
		Target:  target,
		Verdict: "comment",
		Body:    "inline review",
		Comments: []ReviewLineComment{
			{Path: "internal/app/app.go", Line: 42, Body: "nit"},
		},
	}); err != nil {
		t.Fatalf("ReviewPR inline: %v", err)
	}

	entries, err := client.CIRerun(context.Background(), "", target, "ci/test")
	if err != nil {
		t.Fatalf("CIRerun: %v", err)
	}
	if len(entries) != 1 || !entries[0].Rerun {
		t.Fatalf("unexpected CIRerun entries: %+v", entries)
	}

	resolved := true
	replied, resPtr, err := client.RespondPR(context.Background(), "", target, "PRRT_123", "addressed", &resolved)
	if err != nil || !replied || resPtr == nil || !*resPtr {
		t.Fatalf("RespondPR: replied=%v resolved=%v err=%v", replied, resPtr, err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, "repos/tyk-swe/xocode/pulls/17/reviews") || !strings.Contains(logText, `"path":"internal/app/app.go"`) {
		t.Fatalf("expected inline review API payload in gh log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "ARGS:run rerun --job 67890 --repo tyk-swe/xocode") {
		t.Fatalf("expected job rerun with resolved job ID in gh log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "addPullRequestReviewThreadReply") || strings.Contains(logText, "ARGS:pr comment") {
		t.Fatalf("expected review thread GraphQL reply instead of pr comment, got:\n%s", logText)
	}
}

func TestCreatePRPublishesOnlyTheNamedLocalBranch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	dir := t.TempDir()
	remote, repo := filepath.Join(dir, "origin.git"), filepath.Join(dir, "repo")
	git := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=xocode-test", "GIT_AUTHOR_EMAIL=test@xocode.local",
			"GIT_COMMITTER_NAME=xocode-test", "GIT_COMMITTER_EMAIL=test@xocode.local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(dir, "init", "--bare", "-b", "main", remote)
	git(dir, "init", "-b", "main", repo)
	git(repo, "commit", "--allow-empty", "-m", "initial commit")
	git(repo, "branch", "feature")
	git(repo, "branch", "private")
	git(repo, "remote", "add", "origin", remote)
	ghBin := filepath.Join(dir, "gh")
	if err := os.WriteFile(ghBin, []byte("#!/bin/sh\necho https://github.com/example/app/pull/7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: ghBin}
	create := func(head string) error {
		_, _, err := client.CreatePR(context.Background(), CreatePRInput{Cwd: repo, Head: head, Title: "Add the feature", Body: "Adds the feature"})
		return err
	}
	published := func() string { return git(remote, "for-each-ref", "--format=%(refname)", "refs/heads") }

	for _, head := range []string{"--all", "private:refs/heads/feature", "+refs/heads/*:refs/heads/*", "missing"} {
		if err := create(head); err == nil {
			t.Errorf("CreatePR accepted head %q", head)
		}
	}
	if refs := published(); refs != "" {
		t.Fatalf("heads that are not local branches published %q", refs)
	}
	if err := create("feature"); err != nil {
		t.Fatalf("CreatePR(feature): %v", err)
	}
	if refs, upstream := published(), git(repo, "rev-parse", "--abbrev-ref", "feature@{upstream}"); refs != "refs/heads/feature" || upstream != "origin/feature" {
		t.Fatalf("pushing feature published %q with upstream %q", refs, upstream)
	}
}
