package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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

	mr, err := ParsePullRequestURL("http://git.corp.example:8080/team/apps/web/-/merge_requests/12/diffs")
	if err != nil || mr.Host != "git.corp.example:8080" || mr.Repository != "team/apps/web" || mr.Number != 12 ||
		mr.URL != "http://git.corp.example:8080/team/apps/web/-/merge_requests/12" {
		t.Fatalf("unexpected GitLab merge request parse: %+v, %v", mr, err)
	}
	host, scope, key, err = ParseIssueURL("https://gitlab.com/team/apps/web/-/issues/5")
	if err != nil || host != "gitlab.com" || scope != "team/apps/web" || key != "5" {
		t.Fatalf("unexpected GitLab issue parse: host=%q scope=%q key=%q err=%v", host, scope, key, err)
	}
	if pr, err := ParsePullRequestURL("https://github.com/team/pull/pull/7/files"); err != nil || pr.Repository != "team/pull" || pr.Number != 7 {
		t.Fatalf("a repository named like a route marker parsed as %+v, %v", pr, err)
	}
}

func TestPullRequestRefUsesTheHostsOwnSigil(t *testing.T) {
	for rawURL, want := range map[string]string{
		"https://gitlab.com/team/apps/web/-/merge_requests/5":            "!5",
		"http://git.corp.example:8080/team/web/-/merge_requests/5/diffs": "!5",
		"https://github.com/tyk-swe/xocode/pull/5":                       "#5",
		"https://codeberg.org/team/web/pulls/5":                          "#5",
		"":                                                               "#5",
	} {
		if got := PullRequestRef(rawURL, 5); got != want {
			t.Errorf("PullRequestRef(%q, 5) = %q, want %q", rawURL, got, want)
		}
	}
}

func TestParseRemoteFindsTheHostAndRepository(t *testing.T) {
	for raw, want := range map[string]Remote{
		"git@gitlab.com:team/apps/web.git":                     {Kind: KindGitLab, Host: "gitlab.com", Repository: "team/apps/web", WebURL: "https://gitlab.com"},
		"ssh://git@gitlab.com:2222/team/web.git":               {Kind: KindGitLab, Host: "gitlab.com", Repository: "team/web", WebURL: "https://gitlab.com"},
		"http://127.0.0.1:8929/team/web.git":                   {Host: "127.0.0.1:8929", Repository: "team/web", WebURL: "http://127.0.0.1:8929"},
		"https://ana@github.com/tyk-swe/xocode":                {Kind: KindGitHub, Host: "github.com", Repository: "tyk-swe/xocode", WebURL: "https://github.com"},
		"git@ssh.dev.azure.com:v3/org/project/repo":            {Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/project/repo", WebURL: "https://dev.azure.com"},
		"https://org@dev.azure.com/org/project/_git/repo":      {Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/project/repo", WebURL: "https://dev.azure.com"},
		"https://dev.azure.com/org/_git/web":                   {Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/web/web", WebURL: "https://dev.azure.com"},
		"https://dev.azure.com/org/DefaultCollection/_git/web": {Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/web/web", WebURL: "https://dev.azure.com"},
		"https://org.visualstudio.com/_git/web":                {Kind: KindAzureDevOps, Host: "org.visualstudio.com", Repository: "web/web", WebURL: "https://org.visualstudio.com"},
		"git@ssh.bitbucket.org:team/web.git":                   {Kind: KindBitbucket, Host: "bitbucket.org", Repository: "team/web", WebURL: "https://bitbucket.org"},
	} {
		got, err := ParseRemote(raw)
		if err != nil || got != want {
			t.Errorf("ParseRemote(%q) = %+v, %v, want %+v", raw, got, err, want)
		}
	}
	for rawURL, wantRepo := range map[string]string{
		"https://dev.azure.com/org/_git/web/pullrequest/7":                      "org/web/web",
		"https://dev.azure.com/org/DefaultCollection/_git/web/pullrequest/7":    "org/web/web",
		"https://org.visualstudio.com/_git/web/pullrequest/7":                   "web/web",
		"https://org.visualstudio.com/DefaultCollection/_git/web/pullrequest/7": "web/web",
	} {
		if pr, err := ParsePullRequestURL(rawURL); err != nil || pr.Repository != wantRepo || pr.Number != 7 {
			t.Fatalf("ParsePullRequestURL(%q) = %+v, %v; want repository %q", rawURL, pr, err, wantRepo)
		}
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
	ghArgsFile := filepath.Join(dir, "gh-args.txt")
	ghScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ]; then\n  echo '{\"headRefName\":\"fork-resolved-branch\"}'\n  exit 0\nfi\necho \"$@\" > %q\necho https://github.com/example/app/pull/7\n", ghArgsFile)
	if err := os.WriteFile(ghBin, []byte(ghScript), 0o755); err != nil {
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
	git(repo, "checkout", "feature")
	inferred, created, err := client.CreatePR(context.Background(), CreatePRInput{Cwd: repo, Title: "Inferred head", Body: "Body"})
	if err != nil || !created || inferred.HeadBranch != "fork-resolved-branch" {
		t.Fatalf("CreatePR with omitted head = (%+v, %v, %v), want HeadBranch=fork-resolved-branch", inferred, created, err)
	}
	rawArgs, err := os.ReadFile(ghArgsFile)
	if err != nil {
		t.Fatalf("ReadFile(gh-args): %v", err)
	}
	if strings.Contains(string(rawArgs), "--head") {
		t.Fatalf("omitted Head must not pass --head to gh pr create, got args %q", string(rawArgs))
	}
}

func TestHostCredentialsComeFromTheHostsCLIEnvironmentOrGitsHelper(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "no-global-config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	store := filepath.Join(home, "credentials")
	stored := "http://oauth2:glpat-stored@127.0.0.1%3a8929\n" +
		"https://pat:azure-other@dev.azure.com/other/project/_git/web\n" +
		"https://pat:azure-stored@dev.azure.com/org/project/_git/web\n"
	if err := os.WriteFile(store, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := repoWithOrigin(t, "http://127.0.0.1:8929/team/web.git")
	for _, setting := range [][]string{{"credential.helper", "store --file=" + filepath.ToSlash(store)}, {"credential.https://dev.azure.com.useHttpPath", "true"}} {
		if out, err := exec.Command("git", "-C", repo, "config", setting[0], setting[1]).CombinedOutput(); err != nil {
			t.Fatalf("git config: %v\n%s", err, out)
		}
	}
	env := map[string]string{
		"GITLAB_HOST": "https://gitlab.corp.example", "GITLAB_TOKEN": "glpat-env",
		"GITEA_INSTANCE_URL": "https://git.corp.example/", "GITEA_TOKEN": "gitea-env",
		"BITBUCKET_TOKEN": "bitbucket-env", "AZURE_DEVOPS_EXT_PAT": "azure-env",
	}
	lookup := HostCredentials(func(key string) string { return env[key] })
	selfHosted := Remote{Kind: KindGitLab, Host: "127.0.0.1:8929", WebURL: "http://127.0.0.1:8929"}
	corp := Remote{Kind: KindGitLab, Host: "gitlab.corp.example", WebURL: "https://gitlab.corp.example"}
	public := Remote{Kind: KindGitLab, Host: "gitlab.com", WebURL: "https://gitlab.com"}

	if cred, err := lookup(context.Background(), repo, selfHosted); err != nil || cred.Secret != "glpat-stored" {
		t.Fatalf("credentials for the host git stored a login for = %+v, %v", cred, err)
	}
	if cred, err := lookup(context.Background(), repo, corp); err != nil || cred.Secret != "glpat-env" {
		t.Fatalf("credentials for GITLAB_HOST = %+v, %v", cred, err)
	}
	if cred, err := lookup(context.Background(), repo, public); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("GITLAB_TOKEN leaked to a host other than GITLAB_HOST: %+v, %v", cred, err)
	}
	plaintext := Remote{Kind: KindGitLab, Host: "gitlab.corp.example", WebURL: "http://gitlab.corp.example"}
	if cred, err := lookup(context.Background(), repo, plaintext); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("GITLAB_TOKEN for an https host was sent over plain http: %+v, %v", cred, err)
	}

	azure := Remote{Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/project/web", WebURL: "https://dev.azure.com"}
	if cred, err := HostCredentials(func(string) string { return "" })(context.Background(), repo, azure); err != nil || cred.Secret != "azure-stored" {
		t.Fatalf("credentials Git keeps per Azure DevOps organization = %+v, %v", cred, err)
	}

	injected := Remote{Kind: KindAzureDevOps, Host: "dev.azure.com", Repository: "org/p\nprotocol=http\nhost=127.0.0.1:8929", WebURL: "https://dev.azure.com"}
	if cred, err := HostCredentials(func(string) string { return "" })(context.Background(), repo, injected); err == nil {
		t.Fatalf("a repository path with a newline picked another host's login: %+v", cred)
	}

	envOnly := map[Remote]string{
		{Kind: KindForgejo, Host: "git.corp.example", WebURL: "https://git.corp.example"}:     "gitea-env",
		{Kind: KindForgejo, Host: "codeberg.org", WebURL: "https://codeberg.org"}:             "",
		{Kind: KindBitbucket, Host: "bitbucket.org", WebURL: "https://bitbucket.org"}:         "bitbucket-env",
		{Kind: KindGitLab, Host: "git.corp.example", WebURL: "https://git.corp.example"}:      "",
		{Kind: KindAzureDevOps, Host: "dev.azure.com", WebURL: "https://dev.azure.com"}:       "azure-env",
		{Kind: KindAzureDevOps, Host: "tfs.corp.example", WebURL: "https://tfs.corp.example"}: "",
	}
	for remote, want := range envOnly {
		cred, err := lookup(context.Background(), repo, remote)
		if want == "" && !errors.Is(err, ErrNoCredential) || want != "" && (err != nil || cred.Secret != want) {
			t.Fatalf("credentials for %s on %s = %+v, %v, want %q", remote.Kind, remote.Host, cred, err, want)
		}
	}
}

func TestGitHubClientReadsARepositorysPullRequestsInOneRequest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	graphql := `{"data":{"repository":{
"n0":{"number":7,"url":"https://github.com/owner/repo/pull/7","state":"OPEN","headRefName":"feature","headRefOid":"abc",
 "commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":true},"nodes":[{"context":"lint","state":"SUCCESS"}]}}}}]}},
"n1":null,
"h0":{"associatedPullRequests":{"nodes":[{"number":8,"url":"https://github.com/owner/repo/pull/8","state":"OPEN","headRefName":"feature"}]}}}},
"errors":[{"type":"NOT_FOUND","path":["repository","n1"]}]}`
	prView := `{"number":7,"url":"https://github.com/owner/repo/pull/7","state":"OPEN","headRefName":"feature","headRefOid":"abc",
"statusCheckRollup":[{"context":"lint","state":"SUCCESS"},{"name":"ci","status":"COMPLETED","conclusion":"FAILURE"}]}`
	script := fmt.Sprintf(`#!/bin/sh
echo "$1 $2" >> '%s'
case "$1 $2" in
'pr view') cat <<'JSON'
%s
JSON
;;
'api graphql')
  case " $* " in *' --hostname github.com '*) ;; *) echo 'not the repository host' >&2; exit 1 ;; esac
  case " $* " in *' h0=refs/heads/feature '*) ;; *) echo 'no such ref' >&2; exit 1 ;; esac
  cat <<'JSON'
%s
JSON
  exit 1 ;;
esac
`, calls, prView, graphql)
	ghBin := filepath.Join(dir, "gh")
	if err := os.WriteFile(ghBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prs, err := (&GitHubClient{Binary: ghBin}).ReadPRs(context.Background(), dir, PullRequestBatch{
		PullRequestIdentity: PullRequestIdentity{Host: "github.com", Repository: "owner/repo"}, Numbers: []int{7, 404}, HeadBranches: []string{"feature"},
	})
	if err != nil {
		t.Fatalf("ReadPRs: %v", err)
	}
	if len(prs) != 2 || prs[0].Number != 7 || prs[1].Number != 8 {
		t.Fatalf("expected #7 by number and same-repository #8 by branch, got %+v", prs)
	}
	if got := prs[0]; got.Host != "github.com" || got.Repository != "owner/repo" || got.ChecksPassed != 1 || !slices.Equal(got.ChecksFailed, []string{"ci"}) {
		t.Fatalf("#7 has more checks than one page, so all of them must be read: %+v", got)
	}
	if raw, err := os.ReadFile(calls); err != nil || strings.Count(string(raw), "api graphql") != 1 {
		t.Fatalf("expected one GraphQL request for the repository, got %q (err %v)", raw, err)
	}
}

func TestReviewGuideRequiresChangedFilesAndWorksWithoutTextGeneration(t *testing.T) {
	t.Parallel()
	input := PullRequestReadResult{Title: "Fix bounds", HeadSHA: "first", DiffPatch: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -9 +9 @@\n-old\n+new\n"}
	guide, err := buildGuide(t.Context(), input, nil)
	if err != nil || guide.Kind != "diff" || len(guide.Sections) != 1 || len(guide.Sections[0].Excerpts) != 1 || !strings.Contains(guide.Sections[0].Excerpts[0], "+new") {
		t.Fatalf("no usable outline: %+v, %v", guide, err)
	}
	_, err = buildGuide(t.Context(), input, func(context.Context, string) (string, error) {
		return `{"summary":"Example","sections":[{"title":"Unknown","summary":"Inspect","files":["wrong.txt"]}]}`, nil
	})
	if err == nil || !strings.Contains(err.Error(), "wrong.txt") {
		t.Fatalf("guide referenced an unchanged file: %v", err)
	}
}

func TestGitHubPRReadsReturnLaterThreadsAndReportUnavailableSections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
case "$1 $2" in
  "pr view") echo '{"number":7,"url":"https://github.com/example/repo/pull/7"}' ;;
  "pr diff") echo "diff too large" >&2; exit 1 ;;
  "api graphql")
    case "$*" in
      *"cursor=remaining"*) echo '{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"b"}],"pageInfo":{"hasNextPage":false}}}}}}' ;;
      *) echo '{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"a","isResolved":true}],"pageInfo":{"hasNextPage":true,"endCursor":"remaining"}}}}}}' ;;
    esac ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	result, err := client.ReadPR(t.Context(), dir, PullRequestIdentity{Number: 7}, []string{"threads"})
	if err != nil || len(result.ReviewThreads) != 2 || result.UnresolvedThreads != 1 || result.ReviewThreads[1].ID != "b" {
		t.Errorf("missing a review page: %v %v", result.ReviewThreads, err)
	}
	if _, err := client.ReadPR(t.Context(), dir, PullRequestIdentity{Number: 7}, []string{"diff"}); err == nil || !strings.Contains(err.Error(), "diff too large") {
		t.Fatalf("silently missing diff: %v", err)
	}
}

func TestGitHubChecksAndMergesTargetTheRepositoryThatWasRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	bin := filepath.Join(t.TempDir(), "gh")
	script := `#!/bin/sh
case " $* " in
  *" --repo team/other "*|*" --repo github.com/team/other "*|*" https://github.com/team/other/pull/4 "*) ;;
  *) echo "wrong repository" >&2; exit 1 ;;
esac
case "$1 $2" in
  "pr view") echo '{"number":4,"url":"https://github.com/team/other/pull/4","headRefOid":"chosen","state":"OPEN"}' ;;
  "pr merge") case " $* " in *" --match-head-commit chosen "*) exit 0 ;; *) exit 1 ;; esac ;;
  "pr checks") echo '[{"name":"build","state":"FAILURE","link":"https://github.com/team/other/actions/runs/345/job/123"}]' ;;
  "run view") echo 'failed in team/other' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := NewRouter(&GitHubClient{Binary: bin}, nil, nil)
	target := PullRequestIdentity{Host: "github.com", Repository: "team/other", Number: 4}
	cwd := t.TempDir()
	out, _, err := client.MergePR(t.Context(), MergePRInput{Cwd: cwd, Target: target, ExpectedHeadSHA: "chosen", Method: "squash"})
	if err != nil || out.Repository != target.Repository || out.URL == "" {
		t.Errorf("merge used a different target: %+v, %v", out, err)
	}
	checks, err := client.CILogs(t.Context(), cwd, target, "build", 10)
	if err != nil || len(checks) != 1 || checks[0].Log == nil || !strings.Contains(*checks[0].Log, "failed in team/other") {
		t.Errorf("wrong build log: %+v, %v", checks, err)
	}
}

func TestGitHubCommentlessApprovalBindsCommitIDAndThreadsPaginateComments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
echo "ARGS:$*" >> "` + logFile + `"
case "$1 $2" in
  "pr view")
    echo '{"number":7,"url":"https://github.com/team/app/pull/7","headRefOid":"abc123","state":"OPEN"}'
    ;;
  "api --method")
    cat >> "` + logFile + `"
    echo "" >> "` + logFile + `"
    echo '{"id":99}'
    ;;
  "api graphql")
    case "$*" in
      *"cursor=c20"*)
        echo '{"data":{"node":{"comments":{"nodes":[{"id":"c21","body":"reply 21","createdAt":"2026-05-01T10:21:00Z","updatedAt":"2026-05-01T10:21:00Z","author":{"login":"bob"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}'
        ;;
      *)
        echo '{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"t1","path":"a.go","line":10,"isResolved":false,"isOutdated":false,"comments":{"nodes":[{"id":"c1","body":"first","createdAt":"2026-05-01T10:01:00Z","updatedAt":"2026-05-01T10:01:00Z","author":{"login":"alice"}}],"pageInfo":{"hasNextPage":true,"endCursor":"c20"}}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}'
        ;;
    esac
    ;;
  *)
    echo "unexpected gh args: $*" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	if _, err := client.ReviewPR(t.Context(), ReviewPRInput{
		Cwd:             dir,
		Target:          PullRequestIdentity{Host: "github.com", Repository: "team/app", Number: 7},
		Verdict:         "approve",
		ExpectedHeadSHA: "abc123",
		Body:            "LGTM",
	}); err != nil {
		t.Fatalf("commentless ReviewPR with expectedHeadSha: %v", err)
	}
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logged)
	if !strings.Contains(logStr, "repos/team/app/pulls/7/reviews") || !strings.Contains(logStr, `"commit_id":"abc123"`) || !strings.Contains(logStr, `"event":"APPROVE"`) {
		t.Fatalf("commentless approval lost commit_id binding, got:\n%s", logStr)
	}
	if strings.Contains(logStr, "pr review") {
		t.Fatalf("expected REST reviews API instead of gh pr review, got:\n%s", logStr)
	}

	res, err := client.ReadPR(t.Context(), dir, PullRequestIdentity{Host: "github.com", Repository: "team/app", Number: 7}, []string{"threads"})
	if err != nil {
		t.Fatalf("ReadPR threads: %v", err)
	}
	if len(res.ReviewThreads) != 1 || len(res.ReviewThreads[0].Comments) != 2 || res.ReviewThreads[0].MoreComments || res.ReviewThreads[0].Comments[1].ID != "c21" {
		t.Fatalf("review thread comments did not paginate past page 1: %+v", res.ReviewThreads)
	}
}

func TestGitHubClientRejectsFlagInjectionAndPathTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	t.Parallel()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
echo "ARGS:$*" >> "` + logFile + `"
case "$1 $2" in
  "issue view")
    echo '{"number":42,"title":"Bug","body":"details","url":"https://github.com/owner/my.repo/issues/42","state":"OPEN"}'
    ;;
  "issue comment"|"issue close"|"issue reopen")
    exit 0
    ;;
  "pr checks")
    echo '[{"name":"bad-run","state":"FAILURE","link":"https://evil.example/actions/runs/--help"},{"name":"bad-job","state":"FAILURE","link":"https://github.com/owner/my.repo/actions/runs/12345/job/--help"},{"name":"good","state":"FAILURE","link":"https://ghe.corp.example:8443/owner/my.repo/actions/runs/555/job/777?check_suite_focus=true#step:1:1"}]'
    ;;
  "run view")
    echo "job log output"
    ;;
  "run rerun")
    exit 0
    ;;
  "api --method")
    cat >/dev/null
    echo '{"id":1}'
    ;;
  "api graphql")
    echo '{"data":{"repository":{"n0":null}}}'
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	ctx := t.Context()

	for _, badIssue := range []string{"", "--help", "-R", "0", "#0", "abc", "42 --web", "ftp://github.com/owner/repo/issues/42", "https://github.com/owner/../../evil/issues/42"} {
		if _, err := client.ReadIssue(ctx, dir, badIssue); err == nil {
			t.Errorf("ReadIssue accepted %q", badIssue)
		}
		if _, err := client.CommentIssue(ctx, dir, badIssue, "note", false); err == nil {
			t.Errorf("CommentIssue accepted %q", badIssue)
		}
		if _, err := client.SetIssueState(ctx, dir, badIssue, "closed"); err == nil {
			t.Errorf("SetIssueState accepted %q", badIssue)
		}
	}

	for _, badRepo := range []string{"owner/repo/../../user?ignored=", "owner/..", "owner/.", "../repo", "-owner/repo", "owner/-repo", "owner/repo#frag", "owner/repo name", "onlyone"} {
		target := PullRequestIdentity{Host: "github.com", Repository: badRepo, Number: 1}
		if _, err := client.ReviewPR(ctx, ReviewPRInput{
			Cwd:      dir,
			Target:   target,
			Verdict:  "comment",
			Comments: []ReviewLineComment{{Path: "a.go", Line: 1, Body: "note"}},
		}); err == nil {
			t.Errorf("ReviewPR accepted repository %q", badRepo)
		}
		if _, err := client.ReadPR(ctx, dir, target, nil); err == nil {
			t.Errorf("ReadPR accepted repository %q", badRepo)
		}
		if _, err := client.ReadPRs(ctx, dir, PullRequestBatch{PullRequestIdentity: target, Numbers: []int{1}}); err == nil {
			t.Errorf("ReadPRs accepted repository %q", badRepo)
		}
	}

	for _, badHost := range []string{"--hostname", "-evil.example", "github.com/evil", "github.com evil", "ghe.example:notaport", "ghe.example:99999"} {
		target := PullRequestIdentity{Host: badHost, Repository: "owner/repo", Number: 1}
		if _, err := client.ReviewPR(ctx, ReviewPRInput{
			Cwd:      dir,
			Target:   target,
			Verdict:  "comment",
			Comments: []ReviewLineComment{{Path: "a.go", Line: 1, Body: "note"}},
		}); err == nil {
			t.Errorf("ReviewPR accepted host %q", badHost)
		}
		if _, err := client.ReadPRs(ctx, dir, PullRequestBatch{PullRequestIdentity: target, Numbers: []int{1}}); err == nil {
			t.Errorf("ReadPRs accepted host %q", badHost)
		}
		if _, _, err := client.RespondPR(ctx, dir, target, "PRRT_1", "reply", nil); err == nil {
			t.Errorf("RespondPR accepted host %q", badHost)
		}
	}

	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("invalid inputs must be rejected before invoking gh, got log:\n%s", raw)
	}

	for _, validIssue := range []string{"42", "#42", "https://github.com/owner/my.repo/issues/42", "https://ghe.corp.example:8443/owner/my.repo/issues/42"} {
		if _, err := client.ReadIssue(ctx, dir, validIssue); err != nil {
			t.Errorf("ReadIssue(%q) failed: %v", validIssue, err)
		}
	}
	if _, err := client.CommentIssue(ctx, dir, "#42", "hello", false); err != nil {
		t.Fatalf("CommentIssue valid ref: %v", err)
	}
	if _, err := client.SetIssueState(ctx, dir, "42", "closed"); err != nil {
		t.Fatalf("SetIssueState valid ref: %v", err)
	}

	gheTarget := PullRequestIdentity{Host: "ghe.corp.example:8443", Repository: "owner/my.repo", Number: 7}
	if _, err := client.ReviewPR(ctx, ReviewPRInput{
		Cwd:      dir,
		Target:   gheTarget,
		Verdict:  "comment",
		Comments: []ReviewLineComment{{Path: "a.go", Line: 1, Body: "nit"}},
	}); err != nil {
		t.Fatalf("ReviewPR valid GHE target: %v", err)
	}
	if _, err := client.ReadPRs(ctx, dir, PullRequestBatch{
		PullRequestIdentity: PullRequestIdentity{Host: "ghe.corp.example:8443", Repository: "owner/.github"},
		Numbers:             []int{7},
	}); err != nil {
		t.Fatalf("ReadPRs valid dot-repo: %v", err)
	}

	logs, err := client.CILogs(ctx, dir, gheTarget, "", 20)
	if err != nil {
		t.Fatalf("CILogs: %v", err)
	}
	if len(logs) != 3 {
		t.Fatalf("expected 3 check entries, got %+v", logs)
	}
	if logs[0].Log != nil {
		t.Fatalf("non-numeric run ID should not fetch logs: %+v", logs[0])
	}
	if logs[2].Log == nil || !strings.Contains(*logs[2].Log, "job log output") {
		t.Fatalf("valid Actions URL with query/fragment should fetch logs: %+v", logs[2])
	}

	reruns, err := client.CIRerun(ctx, dir, gheTarget, "bad-run")
	if err != nil || len(reruns) != 1 || reruns[0].Rerun {
		t.Fatalf("CIRerun for non-numeric run ID should not rerun: %+v, %v", reruns, err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	if strings.Contains(logText, "--help") {
		t.Fatalf("gh must never receive injected --help flag, got:\n%s", logText)
	}
	for _, want := range []string{
		"ARGS:issue view --json number,title,body,url,state,labels,assignees,updatedAt -- 42",
		"ARGS:issue comment --body hello -- #42",
		"ARGS:issue close -- 42",
		"ARGS:api --method POST --hostname ghe.corp.example:8443 repos/owner/my.repo/pulls/7/reviews --input -",
		"ARGS:run view --job 777 --log --repo ghe.corp.example:8443/owner/my.repo",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("expected %q in gh log, got:\n%s", want, logText)
		}
	}
}

type fakeBatchClient struct {
	open func(context.Context, string) ([]int, error)
	read func(context.Context, int) (PullRequestReadResult, error)
}

func (f fakeBatchClient) openFromBranch(ctx context.Context, branch string) ([]int, error) {
	return f.open(ctx, branch)
}

func (f fakeBatchClient) ReadPR(ctx context.Context, _ string, target PullRequestIdentity, _ []string) (PullRequestReadResult, error) {
	return f.read(ctx, target.Number)
}

type forgeTestTransport http.HandlerFunc

func (f forgeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, req)
	return w.Result(), nil
}

func trackMaxInFlight(inFlight, maxInFlight *atomic.Int32) func() {
	cur := inFlight.Add(1)
	for {
		prev := maxInFlight.Load()
		if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { inFlight.Add(-1) }
}

func TestReadPRBatchConcurrentPartialRateLimitAndErrorIsolation(t *testing.T) {
	t.Parallel()

	t.Run("runs branches and PR reads concurrently, sorts results, and isolates single-PR errors", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const delay = 40 * time.Millisecond
			var branchInFlight, branchMax, prInFlight, prMax atomic.Int32
			client := fakeBatchClient{
				open: func(_ context.Context, branch string) ([]int, error) {
					defer trackMaxInFlight(&branchInFlight, &branchMax)()
					time.Sleep(delay)
					switch branch {
					case "b1":
						return []int{30}, nil
					case "b2":
						return []int{10}, nil
					case "b3":
						return []int{20}, nil
					default:
						return nil, nil
					}
				},
				read: func(_ context.Context, number int) (PullRequestReadResult, error) {
					defer trackMaxInFlight(&prInFlight, &prMax)()
					time.Sleep(delay)
					if number == 30 {
						return PullRequestReadResult{}, errors.New("temporary 500")
					}
					return PullRequestReadResult{PullRequestIdentity: PullRequestIdentity{Number: number}}, nil
				},
			}

			start := time.Now()
			got, err := readPRBatch(t.Context(), "", PullRequestBatch{
				Numbers:      []int{40, 20},
				HeadBranches: []string{"b1", "b2", "b3"},
			}, client)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("readPRBatch: %v", err)
			}
			numbers := make([]int, 0, len(got))
			for _, pr := range got {
				numbers = append(numbers, pr.Number)
			}
			if !slices.Equal(numbers, []int{10, 20, 40}) {
				t.Fatalf("readPRBatch numbers = %v, want [10 20 40]", numbers)
			}
			if branchMax.Load() < 2 || prMax.Load() < 2 {
				t.Fatalf("expected concurrent branch/PR reads, got max in-flight branches=%d prs=%d", branchMax.Load(), prMax.Load())
			}
			if elapsed >= 5*delay {
				t.Fatalf("readPRBatch took %v, expected concurrent completion well below serial %v", elapsed, 7*delay)
			}
		})
	})

	t.Run("cancels siblings and preserves partial results on rate limit", func(t *testing.T) {
		t.Parallel()
		doneFirst := make(chan struct{})
		siblingStarted := make(chan struct{})
		var canceled atomic.Int32
		client := fakeBatchClient{
			open: func(context.Context, string) ([]int, error) { return nil, nil },
			read: func(ctx context.Context, number int) (PullRequestReadResult, error) {
				switch number {
				case 1:
					close(doneFirst)
					return PullRequestReadResult{PullRequestIdentity: PullRequestIdentity{Number: 1}}, nil
				case 2:
					<-doneFirst
					<-siblingStarted
					return PullRequestReadResult{}, &RateLimitError{Kind: KindGitLab, Host: "gitlab.example", RetryAfter: time.Minute, Message: "429"}
				case 3:
					close(siblingStarted)
					<-ctx.Done()
					canceled.Add(1)
					return PullRequestReadResult{}, ctx.Err()
				default:
					<-ctx.Done()
					canceled.Add(1)
					return PullRequestReadResult{}, ctx.Err()
				}
			},
		}

		got, err := readPRBatch(t.Context(), "", PullRequestBatch{Numbers: []int{1, 2, 3, 4}}, client)
		var rl *RateLimitError
		if !errors.As(err, &rl) {
			t.Fatalf("expected *RateLimitError, got %v", err)
		}
		if len(got) != 1 || got[0].Number != 1 {
			t.Fatalf("expected partial result with PR #1, got %+v", got)
		}
		if canceled.Load() < 1 {
			t.Fatalf("expected sibling fetches to be canceled on rate limit, got %d cancellations", canceled.Load())
		}
	})
}

func BenchmarkForgejoReadPRs(b *testing.B) {
	const (
		prCount  = 6
		reqDelay = 5 * time.Millisecond
		repoPath = "/api/v1/repos/team/web"
		headSHA  = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	)
	var httpReqs atomic.Int64
	page1 := make([]map[string]any, 0, prCount/2)
	page2 := make([]map[string]any, 0, prCount-prCount/2)
	prsByNum := make(map[int]map[string]any, prCount)
	branches := make([]string, 0, prCount)
	for i := 1; i <= prCount; i++ {
		branch := fmt.Sprintf("feat-%d", i)
		branches = append(branches, branch)
		item := map[string]any{
			"number": i, "html_url": fmt.Sprintf("http://bench.local/team/web/pulls/%d", i),
			"title": fmt.Sprintf("PR %d", i), "state": "open", "draft": false, "merged": false, "mergeable": true,
			"user": map[string]any{"login": "ana"},
			"head": map[string]any{"ref": branch, "label": branch, "sha": headSHA, "repo": map[string]any{"full_name": "team/web"}},
			"base": map[string]any{"ref": "main", "label": "main", "sha": headSHA, "repo": map[string]any{"full_name": "team/web"}},
		}
		prsByNum[i] = item
		if i <= prCount/2 {
			page1 = append(page1, item)
		} else {
			page2 = append(page2, item)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpReqs.Add(1)
		time.Sleep(reqDelay)
		path := r.URL.EscapedPath()
		switch {
		case path == repoPath+"/pulls":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			w.Header().Set("X-Total-Count", strconv.Itoa(prCount))
			if page == 1 {
				_ = json.NewEncoder(w).Encode(page1)
			} else if page == 2 {
				_ = json.NewEncoder(w).Encode(page2)
			} else {
				_ = json.NewEncoder(w).Encode([]any{})
			}
		case strings.HasPrefix(path, repoPath+"/commits/"):
			w.Header().Set("X-Total-Count", "1")
			_ = json.NewEncoder(w).Encode(map[string]any{"statuses": []map[string]any{{"context": "ci", "status": "success"}}})
		case strings.HasSuffix(path, "/reviews"):
			w.Header().Set("X-Total-Count", "0")
			_ = json.NewEncoder(w).Encode([]any{})
		case strings.HasSuffix(path, "/comments"):
			w.Header().Set("X-Total-Count", "0")
			_ = json.NewEncoder(w).Encode([]any{})
		case strings.HasPrefix(path, repoPath+"/pulls/"):
			num, _ := strconv.Atoi(strings.TrimPrefix(path, repoPath+"/pulls/"))
			_ = json.NewEncoder(w).Encode(prsByNum[num])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	b.Cleanup(srv.Close)

	remote := Remote{Kind: KindForgejo, Host: strings.TrimPrefix(srv.URL, "http://"), Repository: "team/web", WebURL: srv.URL}
	client := newForgejoClient(srv.Client(), remote, Credential{Secret: "fj-token"})
	batch := PullRequestBatch{HeadBranches: branches}

	b.ResetTimer()
	for range b.N {
		got, err := client.ReadPRs(context.Background(), "", batch)
		if err != nil || len(got) != prCount {
			b.Fatalf("ReadPRs = %d, %v", len(got), err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(httpReqs.Load())/float64(b.N), "http-reqs/op")
}

func TestForgeURLParsersRejectBadSchemesUserinfoAndMalformedHosts(t *testing.T) {
	t.Parallel()
	badPRURLs := []string{
		"ftp://github.com/owner/repo/pull/1",
		"file:///owner/repo/pull/1",
		"gopher://127.0.0.1:8080/owner/repo/pull/1",
		"javascript:alert(1)",
		"https://user:pass@github.com/owner/repo/pull/1",
		"https://user@github.com/owner/repo/pull/1",
		"https://:8080/owner/repo/pull/1",
		"https://github.com:/owner/repo/pull/1",
		"https://github.com:99999/owner/repo/pull/1",
		"https://github.com:abc/owner/repo/pull/1",
		"https://bad..host/owner/repo/pull/1",
		"https://-bad.example/owner/repo/pull/1",
		"https://[fe80::1%25eth0]/owner/repo/pull/1",
		"http:github.com/owner/repo/pull/1",
	}
	for _, raw := range badPRURLs {
		if _, err := ParsePullRequestURL(raw); err == nil {
			t.Errorf("ParsePullRequestURL(%q) succeeded, want error", raw)
		}
		if _, _, err := webOrigin(raw); err == nil {
			t.Errorf("webOrigin(%q) succeeded, want error", raw)
		}
	}

	badIssueURLs := []string{
		"ftp://github.com/owner/repo/issues/1",
		"file:///etc/passwd/issues/1",
		"gopher://127.0.0.1/owner/repo/issues/1",
		"https://user:pass@github.com/owner/repo/issues/1",
		"https://:8080/owner/repo/issues/1",
		"https://github.com:/owner/repo/issues/1",
		"https://github.com:70000/owner/repo/issues/1",
		"https://bad..host/owner/repo/issues/1",
		"https://[fe80::1%25lo0]/owner/repo/issues/1",
	}
	for _, raw := range badIssueURLs {
		if _, _, _, err := ParseIssueURL(raw); err == nil {
			t.Errorf("ParseIssueURL(%q) succeeded, want error", raw)
		}
	}
}

func TestRouterRejectsUntrustedOriginsBeforeOpeningConnections(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-Gitlab-Meta", `{"version":"1"}`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	var ghCalls atomic.Int32
	gh := &countingGitHub{calls: &ghCalls}
	repo := repoWithOrigin(t, "git@github.com:owner/repo.git")
	router := NewRouter(gh, srv.Client(), func(context.Context, string, Remote) (Credential, error) {
		return Credential{Secret: "tok"}, nil
	}, withLookupIP(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "internal.example":
			return []netip.Addr{netip.MustParseAddr("10.0.0.12")}, nil
		case "loopback.example":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "metadata.example":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "mapped.example":
			return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}, nil
		default:
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
	}))
	ctx := context.Background()

	untrustedPRURLs := []string{
		srv.URL + "/team/web/-/merge_requests/1",
		"http://gitlab.com/team/web/-/merge_requests/1",
		"https://127.0.0.1/team/web/-/merge_requests/1",
		"https://[::1]/team/web/-/merge_requests/1",
		"https://localhost/team/web/-/merge_requests/1",
		"https://sub.localhost/team/web/-/merge_requests/1",
		"https://169.254.169.254/team/web/-/merge_requests/1",
		"https://[fe80::1]/team/web/-/merge_requests/1",
		"https://10.0.0.1/team/web/-/merge_requests/1",
		"https://172.16.0.1/team/web/-/merge_requests/1",
		"https://192.168.1.1/team/web/-/merge_requests/1",
		"https://100.64.0.1/team/web/-/merge_requests/1",
		"https://0.0.0.0/team/web/-/merge_requests/1",
		"https://[::ffff:127.0.0.1]/team/web/-/merge_requests/1",
		"https://internal.example/team/web/-/merge_requests/1",
		"https://loopback.example/team/web/-/merge_requests/1",
		"https://metadata.example/team/web/-/merge_requests/1",
		"https://mapped.example/team/web/-/merge_requests/1",
		"ftp://github.com/owner/repo/pull/1",
	}
	for _, raw := range untrustedPRURLs {
		if _, err := router.ReadPR(ctx, repo, PullRequestIdentity{URL: raw}, nil); !errors.Is(err, ErrInvalidOrigin) {
			t.Errorf("ReadPR(%q) err = %v, want ErrInvalidOrigin", raw, err)
		}
	}

	untrustedIssueURLs := []string{
		srv.URL + "/team/web/-/issues/1",
		"http://gitlab.com/team/web/-/issues/1",
		"https://127.0.0.1/team/web/issues/1",
		"https://[::1]/team/web/issues/1",
		"https://localhost/team/web/issues/1",
		"https://169.254.169.254/team/web/issues/1",
		"https://10.0.0.1/team/web/issues/1",
		"https://192.168.1.5/team/web/issues/1",
		"https://internal.example/team/web/issues/1",
		"https://metadata.example/team/web/issues/1",
		"ftp://github.com/owner/repo/issues/1",
		"file:///etc/passwd/issues/1",
		"https://user:pass@github.com/owner/repo/issues/1",
	}
	for _, raw := range untrustedIssueURLs {
		if _, err := router.ReadIssue(ctx, repo, raw); !errors.Is(err, ErrInvalidOrigin) {
			t.Errorf("ReadIssue(%q) err = %v, want ErrInvalidOrigin", raw, err)
		}
	}

	untrustedHosts := []string{
		"127.0.0.1",
		"127.0.0.1:8080",
		"[::1]",
		"localhost",
		"169.254.169.254",
		"10.0.0.1",
		"192.168.1.1",
		"internal.example",
		"loopback.example",
		"metadata.example",
		"mapped.example",
		"user@gitlab.com",
		"gitlab.com/evil",
	}
	for _, host := range untrustedHosts {
		if _, err := router.ReadPR(ctx, repo, PullRequestIdentity{Host: host, Repository: "team/web", Number: 1}, nil); !errors.Is(err, ErrInvalidOrigin) {
			t.Errorf("ReadPR(host=%q) err = %v, want ErrInvalidOrigin", host, err)
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("untrusted origins opened %d HTTP connections, want 0", hits.Load())
	}
	if ghCalls.Load() != 0 {
		t.Fatalf("untrusted origins fell back to GitHub client %d times, want 0", ghCalls.Load())
	}
}

func TestRouterAllowsConfiguredOriginAndRejectsOtherPorts(t *testing.T) {
	t.Parallel()
	var otherHits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(otherSrv.Close)

	gitlab := newFakeGitLab(t)
	env := map[string]string{"GITLAB_HOST": gitlab.URL}
	router := NewRouter(nil, NewHTTPClient(ConfiguredForgeOrigins(func(k string) string { return env[k] })...), gitLabToken, WithGetenv(func(k string) string { return env[k] }))

	pr, err := router.ReadPR(context.Background(), "", PullRequestIdentity{URL: gitlab.URL + "/team/apps/web/-/merge_requests/7"}, nil)
	if err != nil || pr.Number != 7 {
		t.Fatalf("ReadPR on configured GITLAB_HOST failed: %+v, %v", pr, err)
	}

	if _, err := router.ReadPR(context.Background(), "", PullRequestIdentity{URL: otherSrv.URL + "/team/apps/web/-/merge_requests/7"}, nil); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("ReadPR on different loopback port err = %v, want ErrInvalidOrigin", err)
	}
	if otherHits.Load() != 0 {
		t.Fatalf("other loopback port received %d hits, want 0", otherHits.Load())
	}
}

func TestHardenedHTTPClientBlocksNonPublicDialAndUnsafeRedirects(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		addr   string
		public bool
	}{
		{"127.0.0.1:443", false},
		{"[::1]:443", false},
		{"169.254.169.254:80", false},
		{"[fe80::1]:443", false},
		{"10.0.0.1:443", false},
		{"172.16.0.1:443", false},
		{"192.168.1.1:443", false},
		{"100.64.0.1:443", false},
		{"0.0.0.0:443", false},
		{"[::]:443", false},
		{"224.0.0.1:443", false},
		{"[::ffff:127.0.0.1]:443", false},
		{"[::ffff:169.254.169.254]:80", false},
		{"93.184.216.34:443", true},
		{"[2606:2800:220:1:248:1893:25c8:1946]:443", true},
	} {
		err := validatePublicControl("tcp4", tc.addr, nil)
		if tc.public && err != nil {
			t.Errorf("validatePublicControl(%q) = %v, want nil", tc.addr, err)
		}
		if !tc.public && !errors.Is(err, ErrInvalidOrigin) {
			t.Errorf("validatePublicControl(%q) = %v, want ErrInvalidOrigin", tc.addr, err)
		}
	}

	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(targetSrv.Close)

	untrustedClient := NewHTTPClient()
	if _, err := untrustedClient.Get(targetSrv.URL + "/secret"); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("untrusted NewHTTPClient.Get(loopback) err = %v, want ErrInvalidOrigin", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("loopback server received %d hits from untrusted client, want 0", targetHits.Load())
	}

	var redirectAuth atomic.Value
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/version", "/cross-host":
			http.Redirect(w, r, targetSrv.URL+"/stolen", http.StatusFound)
		case "/same-host":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			redirectAuth.Store(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(redirectSrv.Close)

	trustedClient := NewHTTPClient(redirectSrv.URL)

	if _, err := trustedClient.Get(redirectSrv.URL + "/cross-host"); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("cross-host redirect err = %v, want ErrInvalidOrigin", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("cross-host redirect target received %d hits, want 0", targetHits.Load())
	}

	api := restAPI{
		http:          trustedClient,
		base:          redirectSrv.URL,
		authorize:     func(r *http.Request) { r.Header.Set("Authorization", "Bearer top-secret") },
		kind:          KindGitLab,
		trustedOrigin: redirectSrv.URL,
	}
	if _, err := api.do(context.Background(), http.MethodGet, "/cross-host", nil, nil); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("restAPI.send cross-host redirect err = %v, want ErrInvalidOrigin", err)
	}
	if _, err := api.do(context.Background(), http.MethodGet, "/same-host", nil, nil); err != nil {
		t.Fatalf("restAPI.send same-host redirect err = %v", err)
	}
	if got, _ := redirectAuth.Load().(string); got != "" {
		t.Fatalf("Authorization header leaked across redirect: %q", got)
	}

	router := NewRouter(nil, trustedClient, nil, WithTrustedOrigins(redirectSrv.URL))
	if _, definite := router.probe(withTrustedOrigin(context.Background(), redirectSrv.URL), redirectSrv.URL); definite {
		t.Fatalf("Router.probe followed cross-host redirect and returned definite=true")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("Router.probe cross-host redirect reached target %d times, want 0", targetHits.Load())
	}

	httpsPrev, _ := http.NewRequest(http.MethodGet, "https://gitlab.example/api/v4/version", nil)
	httpNext, _ := http.NewRequest(http.MethodGet, "http://gitlab.example/api/v4/version", nil)
	if err := trustedClient.CheckRedirect(httpNext, []*http.Request{httpsPrev}); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("HTTPS-to-HTTP downgrade redirect err = %v, want ErrInvalidOrigin", err)
	}

	httpsPublicPrev, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1/a", nil)
	httpsLoopbackNext, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1/b", nil)
	if err := untrustedClient.CheckRedirect(httpsLoopbackNext, []*http.Request{httpsPublicPrev}); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("redirect to untrusted non-public IP err = %v, want ErrInvalidOrigin", err)
	}

	crossHostNext, _ := http.NewRequest(http.MethodGet, "https://evil.example/api/v4/version", nil)
	if err := untrustedClient.CheckRedirect(crossHostNext, []*http.Request{httpsPrev}); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("HTTPS cross-host redirect err = %v, want ErrInvalidOrigin", err)
	}
}

type countingGitHub struct {
	Client
	calls *atomic.Int32
}

func (c *countingGitHub) ReadPR(context.Context, string, PullRequestIdentity, []string) (PullRequestReadResult, error) {
	c.calls.Add(1)
	return PullRequestReadResult{}, nil
}

func (c *countingGitHub) ReadIssue(context.Context, string, string) (IssueItem, error) {
	c.calls.Add(1)
	return IssueItem{}, nil
}

func TestGitHubClientUpdatePRStateOmitsEmptyRef(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	t.Parallel()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  echo '{"number":77}'
  exit 0
fi
if [ "$1" = "pr" ] && { [ "$2" = "close" ] || [ "$2" = "reopen" ]; }; then
  if [ "$#" -lt 3 ] || [ -z "$3" ]; then
    echo "accepts 1 arg(s), received 0" >&2
    exit 1
  fi
fi
line=""
for arg in "$@"; do
  if [ -z "$arg" ]; then
    echo "empty arg passed to gh" >&2
    exit 1
  fi
  line="${line}[${arg}] "
done
echo "${line% }" >> "` + logFile + `"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}

	if _, err := client.UpdatePR(t.Context(), UpdatePRInput{Cwd: dir, State: "closed"}); err != nil {
		t.Fatalf("UpdatePR close without ref: %v", err)
	}
	if _, err := client.UpdatePR(t.Context(), UpdatePRInput{Cwd: dir, State: "open"}); err != nil {
		t.Fatalf("UpdatePR reopen without ref: %v", err)
	}
	if _, err := client.UpdatePR(t.Context(), UpdatePRInput{Cwd: dir, Target: PullRequestIdentity{Number: 12}, State: "closed"}); err != nil {
		t.Fatalf("UpdatePR close with ref: %v", err)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{
		"[pr] [close] [77]",
		"[pr] [reopen] [77]",
		"[pr] [close] [12]",
	}
	if len(lines) != len(want) {
		t.Fatalf("gh invocations = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("invocation %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestGitHubClientUpdateIssue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = "issue" ] && [ "$2" = "view" ]; then
  printf '%s\n' '{"number":42,"title":"Old","body":"Old body","url":"https://github.com/o/r/issues/42","state":"OPEN","labels":[{"name":"bug"},{"name":"stale"}],"assignees":[{"login":"alice"},{"login":"olduser"}]}'
  exit 0
fi
line=""
for arg in "$@"; do
  line="${line}[${arg}] "
done
echo "${line% }" >> "` + logFile + `"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	title, body := "New title", "New body"
	labels, assignees := []string{"bug", "urgent"}, []string{"alice", "@bob"}
	if _, err := client.UpdateIssue(t.Context(), dir, "#42", UpdateIssueInput{
		Title: &title, Body: &body, Labels: &labels, Assignees: &assignees,
	}); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(raw))
	want := "[issue] [edit] [--title] [New title] [--body] [New body] [--add-label] [urgent] [--remove-label] [stale] [--add-assignee] [bob] [--remove-assignee] [olduser] [--] [#42]"
	if got != want {
		t.Fatalf("gh issue edit args =\n%s\nwant:\n%s", got, want)
	}
}

func TestGitHubClientClassifiesApprovalGatesSeparatelyAndSkipsThemInCIRerun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	t.Parallel()
	dir := t.TempDir()
	rerunLog := filepath.Join(dir, "rerun.log")
	graphql := `{"data":{"viewer":{"login":"bot"},"repository":{"n0":{
		"number":19,"url":"https://github.com/owner/repo/pull/19","state":"OPEN","headRefName":"feat","headRefOid":"sha19",
		"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[
			{"name":"lint","status":"COMPLETED","conclusion":"SUCCESS"},
			{"name":"fork-gate","status":"COMPLETED","conclusion":"ACTION_REQUIRED"},
			{"name":"deploy-prod","status":"WAITING","conclusion":"","checkSuite":{"workflowRun":{"pendingDeploymentRequests":{"nodes":[{"reviewers":{"totalCount":2}}]}}}},
			{"name":"wait-timer","status":"WAITING","conclusion":"","checkSuite":{"workflowRun":{"pendingDeploymentRequests":{"nodes":[{"reviewers":{"totalCount":0}}]}}}},
			{"name":"build","status":"IN_PROGRESS","conclusion":"","checkSuite":{"workflowRun":{"pendingDeploymentRequests":{"nodes":[{"reviewers":{"totalCount":1}}]}}}},
			{"name":"unit","status":"COMPLETED","conclusion":"FAILURE"}
		]}}}}]}
	}}}}`
	prView := `{"number":19,"url":"https://github.com/owner/repo/pull/19","state":"OPEN","headRefName":"feat","headRefOid":"sha19",
		"statusCheckRollup":[
			{"name":"fork-gate","status":"COMPLETED","conclusion":"ACTION_REQUIRED"},
			{"name":"deploy-prod","status":"WAITING","conclusion":""},
			{"name":"unit","status":"COMPLETED","conclusion":"FAILURE"}
		]}`
	prChecks := `[
		{"name":"fork-gate","state":"ACTION_REQUIRED","link":"https://github.com/owner/repo/actions/runs/100/job/1"},
		{"name":"unit","state":"FAILURE","link":"https://github.com/owner/repo/actions/runs/200/job/2"}
	]`
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  'api graphql')
    case "$*" in
      *pendingDeploymentRequests*) ;;
      *) echo "missing pendingDeploymentRequests in query" >&2; exit 1 ;;
    esac
    cat <<'JSON'
%s
JSON
    ;;
  'pr view')
    cat <<'JSON'
%s
JSON
    ;;
  'pr checks')
    cat <<'JSON'
%s
JSON
    ;;
  'run rerun')
    echo "$*" >> '%s'
    ;;
  *)
    echo "unexpected gh command: $*" >&2
    exit 1
    ;;
esac
`, graphql, prView, prChecks, rerunLog)
	bin := filepath.Join(dir, "gh")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	target := PullRequestIdentity{Host: "github.com", Repository: "owner/repo", Number: 19}

	prs, err := client.ReadPRs(t.Context(), dir, PullRequestBatch{
		PullRequestIdentity: PullRequestIdentity{Host: "github.com", Repository: "owner/repo"},
		Numbers:             []int{19},
	})
	if err != nil {
		t.Fatalf("ReadPRs: %v", err)
	}
	if len(prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(prs))
	}
	got := prs[0]
	if got.ChecksPassed != 1 || got.ChecksPending != 2 || !slices.Equal(got.ChecksFailed, []string{"unit"}) || !slices.Equal(got.ChecksAwaitingApproval, []string{"fork-gate", "deploy-prod"}) {
		t.Fatalf("ReadPRs checks = passed=%d pending=%d failed=%v awaitingApproval=%v", got.ChecksPassed, got.ChecksPending, got.ChecksFailed, got.ChecksAwaitingApproval)
	}

	viewed, err := client.ReadPR(t.Context(), dir, target, nil)
	if err != nil {
		t.Fatalf("ReadPR: %v", err)
	}
	if viewed.ChecksPassed != 0 || viewed.ChecksPending != 1 || !slices.Equal(viewed.ChecksFailed, []string{"unit"}) || !slices.Equal(viewed.ChecksAwaitingApproval, []string{"fork-gate"}) {
		t.Fatalf("ReadPR checks = passed=%d pending=%d failed=%v awaitingApproval=%v", viewed.ChecksPassed, viewed.ChecksPending, viewed.ChecksFailed, viewed.ChecksAwaitingApproval)
	}

	reruns, err := client.CIRerun(t.Context(), dir, target, "")
	if err != nil {
		t.Fatalf("CIRerun: %v", err)
	}
	if len(reruns) != 1 || reruns[0].Name != "unit" || !reruns[0].Rerun {
		t.Fatalf("CIRerun entries = %+v, want only unit rerun", reruns)
	}
	rawLog, err := os.ReadFile(rerunLog)
	if err != nil {
		t.Fatalf("read rerun log: %v", err)
	}
	if strings.Contains(string(rawLog), "100") || !strings.Contains(string(rawLog), "200") {
		t.Fatalf("CIRerun invoked unexpected runs: %q", string(rawLog))
	}
}

func BenchmarkGitHubClientAvailable(b *testing.B) {
	dir := b.TempDir()
	bin := filepath.Join(dir, "gh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	b.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	client := NewGitHubClient()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !client.Available(ctx, "") {
			b.Fatal("expected gh to be available")
		}
	}
}

func TestGitHubClientAvailableCachesLookPathWithTTLAndPathInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	currentTime := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var lookups atomic.Int64
	var available atomic.Bool
	client := &GitHubClient{
		Binary: "gh",
		now:    currentTime,
		lookPath: func(file string) (string, error) {
			lookups.Add(1)
			if available.Load() {
				return "/usr/bin/" + file, nil
			}
			return "", errors.New("not found")
		},
	}

	ctx := t.Context()
	t.Setenv("PATH", "/path/a")

	if client.Available(ctx, "") {
		t.Fatal("expected Available to be false before binary is installed")
	}
	if client.Available(ctx, "") {
		t.Fatal("expected cached false within TTL")
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("lookPath calls within TTL = %d, want 1", got)
	}

	available.Store(true)
	advance(ghLookPathTTL - time.Second)
	if client.Available(ctx, "") {
		t.Fatal("expected cached false just before TTL expiry")
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("lookPath calls before TTL expiry = %d, want 1", got)
	}

	advance(time.Second)
	if !client.Available(ctx, "") {
		t.Fatal("expected Available to become true after TTL expiry")
	}
	if got := lookups.Load(); got != 2 {
		t.Fatalf("lookPath calls after TTL expiry = %d, want 2", got)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !client.Available(ctx, "") {
				t.Errorf("concurrent Available returned false")
			}
		}()
	}
	wg.Wait()
	if got := lookups.Load(); got != 2 {
		t.Fatalf("lookPath calls after concurrent cached reads = %d, want 2", got)
	}

	t.Setenv("PATH", "/path/b")
	if !client.Available(ctx, "") {
		t.Fatal("expected Available to remain true after PATH change")
	}
	if got := lookups.Load(); got != 3 {
		t.Fatalf("lookPath calls after PATH change = %d, want 3", got)
	}
}

func TestGitHubClientAvailableDoesNotCacheRepoViewForNonEmptyCwd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "ok")
	countFile := filepath.Join(dir, "count")
	bin := filepath.Join(dir, "gh")
	script := `#!/bin/sh
echo x >> "` + countFile + `"
if [ -f "` + stateFile + `" ]; then
  echo '{"nameWithOwner":"o/r"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &GitHubClient{Binary: bin}
	ctx := t.Context()

	if client.Available(ctx, dir) {
		t.Fatal("expected Available(ctx, dir) to be false before repo state exists")
	}
	if err := os.WriteFile(stateFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !client.Available(ctx, dir) {
		t.Fatal("expected Available(ctx, dir) to be true after repo state changes")
	}
	raw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); got != 2 {
		t.Fatalf("gh repo view invocations = %d, want 2", got)
	}
}

func TestGitHubClientMergePRUsesMatchHeadCommitWithoutPreMergeRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	t.Parallel()

	target := PullRequestIdentity{
		Host:       "github.com",
		Repository: "team/app",
		Number:     12,
		URL:        "https://github.com/team/app/pull/12",
	}

	t.Run("runs only gh pr merge with --match-head-commit and zero pr view calls", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		logFile := filepath.Join(dir, "gh.log")
		bin := filepath.Join(dir, "gh")
		script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  echo "unexpected pr view before merge" >&2
  exit 1
fi
if [ "$1" = "pr" ] && [ "$2" = "merge" ]; then
  exit 0
fi
exit 1
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		client := &GitHubClient{Binary: bin}
		_, state, err := client.MergePR(t.Context(), MergePRInput{
			Cwd:             dir,
			Target:          target,
			ExpectedHeadSHA: "abc123",
			Method:          "squash",
		})
		if err != nil {
			t.Fatalf("MergePR failed: %v", err)
		}
		if state == nil || *state != "merged" {
			t.Fatalf("state = %v, want merged", state)
		}
		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected exactly 1 gh invocation, got %d:\n%s", len(lines), raw)
		}
		if !strings.Contains(lines[0], "pr merge https://github.com/team/app/pull/12 --match-head-commit abc123 --squash") {
			t.Fatalf("unexpected gh invocation: %q", lines[0])
		}
	})

	t.Run("maps GitHub head-commit mismatch to clear stale-head error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		logFile := filepath.Join(dir, "gh.log")
		bin := filepath.Join(dir, "gh")
		script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
echo "GraphQL: Head branch was modified. Review and try the merge again. (mergePullRequest)" >&2
exit 1
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		client := &GitHubClient{Binary: bin}
		_, _, err := client.MergePR(t.Context(), MergePRInput{
			Cwd:             dir,
			Target:          target,
			ExpectedHeadSHA: "abc123",
			Method:          "squash",
		})
		if err == nil || !strings.Contains(err.Error(), "PR head moved from abc123") {
			t.Fatalf("expected mapped stale-head error, got %v", err)
		}
		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "pr view") {
			t.Fatalf("expected zero pr view calls, got:\n%s", raw)
		}
	})

	t.Run("does not misclassify unrelated merge errors as stale head", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bin := filepath.Join(dir, "gh")
		script := `#!/bin/sh
echo "required status check ci/test failed" >&2
exit 1
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		client := &GitHubClient{Binary: bin}
		_, _, err := client.MergePR(t.Context(), MergePRInput{
			Cwd:             dir,
			Target:          target,
			ExpectedHeadSHA: "abc123",
			Method:          "squash",
		})
		if err == nil || !strings.Contains(err.Error(), "ci/test") {
			t.Fatalf("expected ci/test error, got %v", err)
		}
		if strings.Contains(err.Error(), "PR head moved") {
			t.Fatalf("unrelated merge error was misclassified as stale head: %v", err)
		}
	})
}
