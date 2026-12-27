package secrets

import (
	"strings"
	"testing"
)

func TestDetectKnownAPIKeysAndTokens(t *testing.T) {
	t.Parallel()

	openAIKey := "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"
	anthropicKey := "sk-ant-" + "api03-abcdefghijklmnopqrstuvwxyz123456"
	githubToken := "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	stripeKey := "sk_" + "live_" + "51AbCdEfGhIjKlMnOpQrStUvWx"
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	pemKey := "-----BEGIN PRIVATE " + "KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n-----END PRIVATE " + "KEY-----"

	cases := []struct {
		name      string
		input     string
		wantCount int
		wantValue string
	}{
		{
			name:      "openai project key",
			input:     "use " + openAIKey + " for testing",
			wantCount: 1,
			wantValue: openAIKey,
		},
		{
			name:      "anthropic key",
			input:     anthropicKey,
			wantCount: 1,
			wantValue: anthropicKey,
		},
		{
			name:      "github pat",
			input:     "token: " + githubToken,
			wantCount: 1,
			wantValue: githubToken,
		},
		{
			name:      "stripe live key",
			input:     stripeKey,
			wantCount: 1,
			wantValue: stripeKey,
		},
		{
			name:      "aws access key id",
			input:     awsKey,
			wantCount: 1,
			wantValue: awsKey,
		},
		{
			name:      "bearer token",
			input:     "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc123",
			wantCount: 1,
			wantValue: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc123",
		},
		{
			name:      "pem private key",
			input:     pemKey,
			wantCount: 1,
			wantValue: pemKey,
		},
		{
			name:      "plain text has no secrets",
			input:     "fix the login bug in internal/auth/handler.go",
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Detect(tc.input)
			if len(got) != tc.wantCount {
				t.Fatalf("Detect(%q) returned %d matches, want %d (%+v)", tc.input, len(got), tc.wantCount, got)
			}
			if tc.wantCount > 0 {
				if got[0].Value != tc.wantValue {
					t.Fatalf("value = %q, want %q", got[0].Value, tc.wantValue)
				}
				if got[0].Start < 0 || got[0].End > len(tc.input) || got[0].Start >= got[0].End {
					t.Fatalf("invalid span [%d:%d] for input len %d", got[0].Start, got[0].End, len(tc.input))
				}
			}
		})
	}
}

func TestDetectEnvAssignmentsAndPublicExclusions(t *testing.T) {
	t.Parallel()

	openAIKey := "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"
	stripeKey := "sk_" + "live_" + "51AbCdEfGhIjKlMnOpQrStUvWx"
	githubToken := "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"

	input := strings.Join([]string{
		"VITE_API_URL=https://api.example.com",
		"VITE_API_KEY=" + openAIKey,
		"NEXT_PUBLIC_PUBLISHABLE_KEY=pk_test_1234567890abcdef1234",
		"PUBLIC_TOKEN=some-public-token-value-1234",
		"REACT_APP_API_TOKEN=react-public-value-123456",
		"PORT=8080",
		"OPENAI_API_KEY=op://Dev/OpenAI/api_key",
		"EMPTY_SECRET=",
		"PLACEHOLDER_KEY=<your-key-here>",
		"REF_SECRET=${MY_SECRET}",
		`export STRIPE_SECRET_KEY="` + stripeKey + `" # prod`,
		"DATABASE_PASSWORD=super-secret-password-99",
		"CUSTOM_VAR=" + githubToken,
	}, "\n")

	got := Detect(input)
	if len(got) != 3 {
		t.Fatalf("expected 3 secret matches, got %d: %+v", len(got), got)
	}

	want := []struct {
		name  string
		value string
		span  string
	}{
		{
			name:  "STRIPE_SECRET_KEY",
			value: stripeKey,
			span:  `export STRIPE_SECRET_KEY="` + stripeKey + `"`,
		},
		{
			name:  "DATABASE_PASSWORD",
			value: "super-secret-password-99",
			span:  "DATABASE_PASSWORD=super-secret-password-99",
		},
		{
			name:  "CUSTOM_VAR",
			value: githubToken,
			span:  "CUSTOM_VAR=" + githubToken,
		},
	}

	for i, w := range want {
		m := got[i]
		if m.Name != w.name || m.Value != w.value || input[m.Start:m.End] != w.span {
			t.Errorf("match[%d] = {Name:%q Value:%q Span:%q}, want {Name:%q Value:%q Span:%q}",
				i, m.Name, m.Value, input[m.Start:m.End], w.name, w.value, w.span)
		}
	}
}

func TestPillLabel(t *testing.T) {
	t.Parallel()
	if got := PillLabel("OPENAI_API_KEY", "/tmp/secret-1"); got != "[Secret OPENAI_API_KEY: /tmp/secret-1]" {
		t.Fatalf("got %q", got)
	}
	if got := PillLabel("", "/tmp/secret-2"); got != "[Secret: /tmp/secret-2]" {
		t.Fatalf("got %q", got)
	}
	if got := PendingPillLabel("OPENAI_API_KEY"); got != "[Redacting OPENAI_API_KEY…]" {
		t.Fatalf("got %q", got)
	}
	if got := PendingPillLabel(""); got != "[Redacting secret…]" {
		t.Fatalf("got %q", got)
	}
	if got := FailedPillLabel("OPENAI_API_KEY"); got != "[Secret OPENAI_API_KEY: redaction failed]" {
		t.Fatalf("got %q", got)
	}
	if got := FailedPillLabel(""); got != "[Secret: redaction failed]" {
		t.Fatalf("got %q", got)
	}
}

func TestDetectIgnoresPWDIndentedCodeAndSpacedAssignmentsWhileKeepingTokens(t *testing.T) {
	t.Parallel()

	openAIKey := "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456"
	githubToken := "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	pemKey := "-----BEGIN PRIVATE " + "KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n-----END PRIVATE " + "KEY-----"

	noMatchCases := []struct {
		name  string
		input string
	}{
		{
			name:  "PWD env var",
			input: "PWD=/Users/dev/project",
		},
		{
			name:  "OLD_PWD env var",
			input: "OLD_PWD=/Users/dev/other-project",
		},
		{
			name:  "indented code assignment with spaces",
			input: `    key = "config_value"`,
		},
		{
			name:  "indented uppercase assignment",
			input: "    API_KEY=super-secret-value-1234",
		},
		{
			name:  "spaces around equals in uppercase assignment",
			input: `API_KEY = "super-secret-value-1234"`,
		},
		{
			name:  "lowercase generic env assignment",
			input: `api_key="super-secret-value-1234"`,
		},
		{
			name:  "mixed case generic env assignment",
			input: `AuthToken=super-secret-value-1234`,
		},
	}

	for _, tc := range noMatchCases {
		t.Run("no_match/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Detect(tc.input); len(got) != 0 {
				t.Fatalf("Detect(%q) = %+v, want no matches", tc.input, got)
			}
		})
	}

	tokenCases := []struct {
		name      string
		input     string
		wantName  string
		wantValue string
		wantSpan  string
	}{
		{
			name:      "indented code with openai key",
			input:     `    apiKey = "` + openAIKey + `"`,
			wantName:  "",
			wantValue: openAIKey,
			wantSpan:  openAIKey,
		},
		{
			name:      "indented code with github token",
			input:     "\ttoken = \"" + githubToken + "\"",
			wantName:  "",
			wantValue: githubToken,
			wantSpan:  githubToken,
		},
		{
			name:      "indented code with aws key",
			input:     `    awsKey = "` + awsKey + `"`,
			wantName:  "",
			wantValue: awsKey,
			wantSpan:  awsKey,
		},
		{
			name:      "indented bearer header",
			input:     "    Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc123",
			wantName:  "",
			wantValue: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc123",
			wantSpan:  "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc123",
		},
		{
			name:      "indented pem private key",
			input:     "  " + pemKey,
			wantName:  "",
			wantValue: pemKey,
			wantSpan:  pemKey,
		},
		{
			name:      "lowercase unindented env with known token",
			input:     "my_var=" + githubToken,
			wantName:  "my_var",
			wantValue: githubToken,
			wantSpan:  "my_var=" + githubToken,
		},
	}

	for _, tc := range tokenCases {
		t.Run("token/"+tc.name, func(t *testing.T) {
			t.Parallel()
			got := Detect(tc.input)
			if len(got) != 1 {
				t.Fatalf("Detect(%q) returned %d matches, want 1 (%+v)", tc.input, len(got), got)
			}
			if got[0].Name != tc.wantName || got[0].Value != tc.wantValue || tc.input[got[0].Start:got[0].End] != tc.wantSpan {
				t.Fatalf("got %+v (span=%q), want name=%q value=%q span=%q",
					got[0], tc.input[got[0].Start:got[0].End], tc.wantName, tc.wantValue, tc.wantSpan)
			}
		})
	}
}

func BenchmarkDetectTypicalClipboardPayload(b *testing.B) {
	payload := strings.Repeat("NORMAL_LINE=hello-world-value\nVITE_PUBLIC_URL=https://example.com\n", 100) +
		"OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz123456\n"

	for b.Loop() {
		got := Detect(payload)
		if len(got) != 1 {
			b.Fatalf("expected 1 match, got %d", len(got))
		}
	}
}
