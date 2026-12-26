package browser_test

import (
	"testing"

	"github.com/tyk-swe/xocode/internal/browser"
)

func TestValidateURL(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"https://auth.example.com/authorize?state=123",
		"http://127.0.0.1:43210/callback",
		"http://localhost:8080/login",
	} {
		got, err := browser.ValidateURL(valid)
		if err != nil || got != valid {
			t.Fatalf("ValidateURL(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
		}
	}

	for _, invalid := range []string{
		"",
		"   ",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"https://user:pass@example.com/auth",
		"https://example.com/auth\nmalicious",
		"https://example.com/auth\rmalicious",
		"/relative/path",
	} {
		if err := browser.OpenURL(invalid); err == nil {
			t.Fatalf("OpenURL(%q) succeeded, want error", invalid)
		}
	}
}
