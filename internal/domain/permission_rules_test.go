package domain

import "testing"

func TestPermissionRuleValidation(t *testing.T) {
	t.Parallel()

	valid := []PermissionRule{
		{Action: PermissionRuleAllow, Kind: RequestKindCommand, CommandPrefix: "go test"},
		{Action: PermissionRuleDeny, CommandPrefix: "rm -rf"},
		{Action: PermissionRuleAsk, Kind: RequestKindFileChange, Path: "src/**/*.go"},
		{Action: PermissionRuleAllow, Kind: RequestKindDynamicToolCall, Tool: "mcp__*"},
		{Action: PermissionRuleAllow, Kind: RequestKindMCPElicitation},
	}
	for _, r := range valid {
		if err := r.Validate(); err != nil {
			t.Errorf("expected valid rule %+v, got error: %v", r, err)
		}
	}

	invalid := []struct {
		name string
		rule PermissionRule
	}{
		{"bad action", PermissionRule{Action: "permit", Kind: RequestKindCommand}},
		{"empty targets", PermissionRule{Action: PermissionRuleAllow}},
		{"unsupported kind", PermissionRule{Action: PermissionRuleAllow, Kind: RequestKindUserInput}},
		{"command prefix with file kind", PermissionRule{Action: PermissionRuleAllow, Kind: RequestKindFileRead, CommandPrefix: "cat"}},
		{"compound command prefix", PermissionRule{Action: PermissionRuleAllow, CommandPrefix: "go test && ls"}},
		{"redirected command prefix", PermissionRule{Action: PermissionRuleAllow, CommandPrefix: "echo hi > out.txt"}},
		{"subshell command prefix", PermissionRule{Action: PermissionRuleAllow, CommandPrefix: "$(whoami)"}},
		{"unclosed quote command prefix", PermissionRule{Action: PermissionRuleAllow, CommandPrefix: `echo "unclosed`}},
		{"bad tool glob", PermissionRule{Action: PermissionRuleAllow, Tool: "["}},
		{"bad path glob", PermissionRule{Action: PermissionRuleDeny, Path: "src/["}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.rule.Validate(); err == nil {
				t.Fatalf("expected error for %s (%+v), got nil", tc.name, tc.rule)
			}
		})
	}
}

func TestEvaluatePermissionRulesPrecedenceAndShellGuardrails(t *testing.T) {
	t.Parallel()

	rules := []ResolvedPermissionRule{
		{
			Rule:   PermissionRule{Name: "allow-go-test", Action: PermissionRuleAllow, Kind: RequestKindCommand, CommandPrefix: "go test"},
			Tier:   PermissionRuleTierProject,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "allow-git-status", Action: PermissionRuleAllow, Kind: RequestKindCommand, CommandPrefix: "git status"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "ask-git-push", Action: PermissionRuleAsk, Kind: RequestKindCommand, CommandPrefix: "git push"},
			Tier:   PermissionRuleTierRepo,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "allow-git", Action: PermissionRuleAllow, Kind: RequestKindCommand, CommandPrefix: "git"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "block-force-push", Action: PermissionRuleDeny, Kind: RequestKindCommand, CommandPrefix: "git push --force"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "block-rm-rf", Action: PermissionRuleDeny, CommandPrefix: "rm -rf"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:      PermissionRule{Name: "untrusted-repo-allow", Action: PermissionRuleAllow, Kind: RequestKindCommand, CommandPrefix: "make lint"},
			Tier:      PermissionRuleTierRepo,
			Active:    false,
			Untrusted: true,
		},
	}

	t.Run("simple allow matches", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "go test ./..."}, rules)
		if !res.Matched || res.Action != PermissionRuleAllow || res.Rule.Rule.Name != "allow-go-test" {
			t.Fatalf("got %+v, want allow-go-test", res)
		}
	})

	t.Run("token boundary prevents false prefix match", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "go testing"}, rules)
		if res.Matched {
			t.Fatalf("expected no match for token mismatch, got %+v", res)
		}
	})

	t.Run("deny overrides ask and allow", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "git push --force origin main"}, rules)
		if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != "block-force-push" {
			t.Fatalf("got %+v, want block-force-push deny", res)
		}
	})

	t.Run("ask overrides allow", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "git push origin main"}, rules)
		if !res.Matched || res.Action != PermissionRuleAsk || res.Rule.Rule.Name != "ask-git-push" {
			t.Fatalf("got %+v, want ask-git-push", res)
		}
	})

	t.Run("chained command with unmatched segment does not auto-allow", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "go test ./... && curl https://example.com"}, rules)
		if res.Matched {
			t.Fatalf("expected chained unmatched command not to match, got %+v", res)
		}
	})

	t.Run("chained command with denied segment is denied", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "go test ./... && rm -rf /tmp/foo"}, rules)
		if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != "block-rm-rf" {
			t.Fatalf("got %+v, want block-rm-rf deny", res)
		}
	})

	t.Run("chained command where every segment is allowed matches allow", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "go test ./... && git status"}, rules)
		if !res.Matched || res.Action != PermissionRuleAllow {
			t.Fatalf("got %+v, want allow when all segments allowed", res)
		}
	})

	t.Run("redirections and subshells never auto-allow", func(t *testing.T) {
		for _, cmd := range []string{
			"go test ./... > /tmp/out",
			"go test $(whoami)",
			"go test `whoami`",
			"(go test ./...)",
			"go test ./... &",
		} {
			res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: cmd}, rules)
			if res.Matched && res.Action == PermissionRuleAllow {
				t.Fatalf("command %q must not auto-allow, got %+v", cmd, res)
			}
		}
	})

	t.Run("inactive untrusted repo allow rule is ignored", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{Kind: RequestKindCommand, Command: "make lint"}, rules)
		if res.Matched {
			t.Fatalf("expected untrusted repo allow rule to be ignored, got %+v", res)
		}
	})
}

func TestEvaluatePermissionRulesPathsAndTools(t *testing.T) {
	t.Parallel()

	rules := []ResolvedPermissionRule{
		{
			Rule:   PermissionRule{Name: "deny-env", Action: PermissionRuleDeny, Kind: RequestKindFileRead, Path: "**/.env*"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "allow-go-edits", Action: PermissionRuleAllow, Kind: RequestKindFileChange, Path: "internal/**/*.go"},
			Tier:   PermissionRuleTierProject,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "allow-mcp-read", Action: PermissionRuleAllow, Kind: RequestKindDynamicToolCall, Tool: "mcp__docs__*"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
	}

	res := EvaluatePermissionRules(PermissionEvalInput{
		Kind:          RequestKindFileChange,
		FilePaths:     []string{"/repo/internal/app/main.go"},
		WorkspaceRoot: "/repo",
	}, rules)
	if !res.Matched || res.Action != PermissionRuleAllow || res.Rule.Rule.Name != "allow-go-edits" {
		t.Fatalf("expected workspace-relative glob match, got %+v", res)
	}

	res = EvaluatePermissionRules(PermissionEvalInput{
		Kind:          RequestKindFileRead,
		FilePaths:     []string{"/repo/config/.env.local"},
		WorkspaceRoot: "/repo",
	}, rules)
	if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != "deny-env" {
		t.Fatalf("expected deny-env match, got %+v", res)
	}

	res = EvaluatePermissionRules(PermissionEvalInput{
		Kind:     RequestKindDynamicToolCall,
		ToolName: "mcp__docs__search",
	}, rules)
	if !res.Matched || res.Action != PermissionRuleAllow || res.Rule.Rule.Name != "allow-mcp-read" {
		t.Fatalf("expected allow-mcp-read match, got %+v", res)
	}
}

func TestDeriveAllowRuleForRequest(t *testing.T) {
	t.Parallel()

	rule, ok := DeriveAllowRuleForRequest(
		RuntimeRequest{Kind: RequestKindCommand},
		&TurnItem{Command: "go test ./..."},
	)
	if !ok || rule.CommandPrefix != "go test" || rule.Action != PermissionRuleAllow || rule.Kind != RequestKindCommand {
		t.Fatalf("unexpected derived rule: ok=%v rule=%+v", ok, rule)
	}

	rule, ok = DeriveAllowRuleForRequest(
		RuntimeRequest{Kind: RequestKindCommand, Prompt: "Run command: git status --short\ncwd /repo"},
		nil,
	)
	if !ok || rule.CommandPrefix != "git status" {
		t.Fatalf("unexpected derived rule from prompt: ok=%v rule=%+v", ok, rule)
	}

	rule, ok = DeriveAllowRuleForRequest(
		RuntimeRequest{Kind: RequestKindCommand},
		&TurnItem{Command: "ls -la /tmp"},
	)
	if !ok || rule.CommandPrefix != "ls" {
		t.Fatalf("expected flag not to be included in prefix, got ok=%v rule=%+v", ok, rule)
	}

	if _, ok := DeriveAllowRuleForRequest(
		RuntimeRequest{Kind: RequestKindCommand},
		&TurnItem{Command: "go test ./... && rm -rf /tmp/foo"},
	); ok {
		t.Fatal("compound command must not derive an allow rule")
	}

	rule, ok = DeriveAllowRuleForRequest(
		RuntimeRequest{Kind: RequestKindDynamicToolCall},
		&TurnItem{ToolName: "mcp__linear__list_issues"},
	)
	if !ok || rule.Tool != "mcp__linear__list_issues" || rule.Kind != RequestKindDynamicToolCall {
		t.Fatalf("unexpected derived tool rule: ok=%v rule=%+v", ok, rule)
	}
}
