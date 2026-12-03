package forge

import (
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
