package forge

import (
	"context"
	"os"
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
