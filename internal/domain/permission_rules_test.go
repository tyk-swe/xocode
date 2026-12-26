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

	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindFileChange}, nil); ok {
		t.Fatal("file-change with nil item must not derive a wildcard allow rule")
	}
	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindFileRead}, &TurnItem{}); ok {
		t.Fatal("file-read with empty tool and path must not derive a wildcard allow rule")
	}
	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindDynamicToolCall}, &TurnItem{}); ok {
		t.Fatal("dynamic tool call with empty tool name must not derive a wildcard allow rule")
	}
	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindFileChange}, &TurnItem{
		ToolName: "Edit",
		FileChanges: []FileChangeDetail{
			{Path: "docs/a.md"},
			{Path: "docs/b.md"},
		},
	}); ok {
		t.Fatal("multi-file file-change must not derive a broadened allow rule")
	}

	rule, ok = DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindFileChange}, &TurnItem{
		ToolName: "Edit",
		FileName: "docs/guide.md",
	})
	if !ok || rule.Path != "docs/guide.md" || rule.Tool != "Edit" || rule.Kind != RequestKindFileChange {
		t.Fatalf("expected concrete path-scoped file-change rule, got ok=%v rule=%+v", ok, rule)
	}

	rule, ok = DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindCommand}, &TurnItem{Command: "rm /tmp/foo"})
	if !ok || rule.CommandPrefix != "rm /tmp/foo" {
		t.Fatalf("expected destructive rm command to stay scoped to full normalized command, got ok=%v rule=%+v", ok, rule)
	}

	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindCommand}, &TurnItem{Command: "FOO=1 git status"}); ok {
		t.Fatal("command with leading env assignment must not derive an allow rule")
	}
	if _, ok := DeriveAllowRuleForRequest(RuntimeRequest{Kind: RequestKindCommand}, &TurnItem{Command: `sh -c "echo hi"`}); ok {
		t.Fatal("shell -c command must not derive an allow rule")
	}
}

func TestEvaluatePermissionRulesMultiFileAndPathTraversal(t *testing.T) {
	t.Parallel()

	rules := []ResolvedPermissionRule{
		{
			Rule:   PermissionRule{Name: "allow-docs", Action: PermissionRuleAllow, Kind: RequestKindFileChange, Path: "docs/**"},
			Tier:   PermissionRuleTierProject,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "deny-env", Action: PermissionRuleDeny, Kind: RequestKindFileChange, Path: "**/.env*"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
	}

	t.Run("multi-file allow requires every touched path to match", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{
			Kind:          RequestKindFileChange,
			FilePaths:     []string{"docs/a.md", "/etc/passwd"},
			WorkspaceRoot: "/repo",
		}, rules)
		if res.Matched {
			t.Fatalf("multi-file request with outside path must not auto-allow, got %+v", res)
		}

		res = EvaluatePermissionRules(PermissionEvalInput{
			Kind:          RequestKindFileChange,
			FilePaths:     []string{"/repo/docs/a.md", "/repo/docs/sub/b.md"},
			WorkspaceRoot: "/repo",
		}, rules)
		if !res.Matched || res.Action != PermissionRuleAllow || res.Rule.Rule.Name != "allow-docs" {
			t.Fatalf("multi-file request with all paths matching should allow, got %+v", res)
		}
	})

	t.Run("multi-file deny triggers when any touched path matches", func(t *testing.T) {
		res := EvaluatePermissionRules(PermissionEvalInput{
			Kind:          RequestKindFileChange,
			FilePaths:     []string{"docs/a.md", "/repo/.env"},
			WorkspaceRoot: "/repo",
		}, rules)
		if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != "deny-env" {
			t.Fatalf("expected deny-env when any path matches, got %+v", res)
		}
	})

	t.Run("dot-dot traversal cannot satisfy allow glob and still triggers deny glob", func(t *testing.T) {
		for _, p := range []string{"docs/../.env", "/repo/docs/../.env", "docs/sub/../../.env"} {
			res := EvaluatePermissionRules(PermissionEvalInput{
				Kind:          RequestKindFileChange,
				FilePaths:     []string{p},
				WorkspaceRoot: "/repo",
			}, rules)
			if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != "deny-env" {
				t.Fatalf("path %q should be denied by deny-env, got %+v", p, res)
			}
		}

		if MatchGlob("docs/**", "docs/../secret.txt") {
			t.Fatal("docs/../secret.txt must not match docs/**")
		}
		res := EvaluatePermissionRules(PermissionEvalInput{
			Kind:          RequestKindFileChange,
			FilePaths:     []string{"docs/../secret.txt"},
			WorkspaceRoot: "/repo",
		}, rules)
		if res.Matched {
			t.Fatalf("traversal outside docs/ must not auto-allow, got %+v", res)
		}
	})
}

func TestEvaluatePermissionRulesShellBypassHardeningAndGlobDoS(t *testing.T) {
	t.Parallel()

	rules := []ResolvedPermissionRule{
		{
			Rule:   PermissionRule{Name: "allow-bash", Action: PermissionRuleAllow, Kind: RequestKindCommand, Tool: "Bash"},
			Tier:   PermissionRuleTierProject,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "deny-force-push", Action: PermissionRuleDeny, Kind: RequestKindCommand, CommandPrefix: "git push --force"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
		{
			Rule:   PermissionRule{Name: "deny-rm-rf", Action: PermissionRuleDeny, Kind: RequestKindCommand, CommandPrefix: "rm -rf"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		},
	}

	denyCases := []struct {
		cmd  string
		want string
	}{
		{"FOO=1 git push --force origin main", "deny-force-push"},
		{"FOO=1 BAR=2 git push --force origin main", "deny-force-push"},
		{"/usr/bin/git push --force origin main", "deny-force-push"},
		{"./git push --force origin main", "deny-force-push"},
		{"env git push --force origin main", "deny-force-push"},
		{"env -i FOO=1 /usr/bin/git push --force origin main", "deny-force-push"},
		{"sudo git push --force origin main", "deny-force-push"},
		{"sudo -u root -E /usr/bin/git push --force origin main", "deny-force-push"},
		{"command -p git push --force origin main", "deny-force-push"},
		{"exec /usr/bin/git push --force origin main", "deny-force-push"},
		{"echo $(rm -rf /)", "deny-rm-rf"},
		{`echo "hi $(rm -rf /)"`, "deny-rm-rf"},
		{"echo `rm -rf /`", "deny-rm-rf"},
		{`sh -c "rm -rf /"`, "deny-rm-rf"},
		{`/bin/bash -lc "FOO=1 /usr/bin/git push --force origin main"`, "deny-force-push"},
		{`rm -rf /tmp "unclosed`, "deny-rm-rf"},
	}
	for _, tc := range denyCases {
		t.Run("deny "+tc.cmd, func(t *testing.T) {
			res := EvaluatePermissionRules(PermissionEvalInput{
				Kind:     RequestKindCommand,
				ToolName: "Bash",
				Command:  tc.cmd,
			}, rules)
			if !res.Matched || res.Action != PermissionRuleDeny || res.Rule.Rule.Name != tc.want {
				t.Fatalf("command %q: got %+v, want deny %s", tc.cmd, res, tc.want)
			}
		})
	}

	noAllowCases := []string{
		`echo "unclosed`,
		`echo $(whoami)`,
		`sh -c "echo hi"`,
		`go test ./... && curl https://example.com`,
		`echo hi > /tmp/out`,
		``,
	}
	for _, cmd := range noAllowCases {
		t.Run("broad allow rejects "+cmd, func(t *testing.T) {
			res := EvaluatePermissionRules(PermissionEvalInput{
				Kind:     RequestKindCommand,
				ToolName: "Bash",
				Command:  cmd,
			}, rules)
			if res.Matched && res.Action == PermissionRuleAllow {
				t.Fatalf("broad allow must not auto-allow %q, got %+v", cmd, res)
			}
		})
	}

	t.Run("multi-doublestar glob does not backtrack exponentially", func(t *testing.T) {
		pattern := "**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/x"
		value := "a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/b"
		if MatchGlob(pattern, value) {
			t.Fatal("expected non-matching multi-doublestar glob to return false")
		}
		if !MatchGlob(pattern, "a/a/a/a/a/a/a/a/a/a/a/x") {
			t.Fatal("expected matching multi-doublestar glob to return true")
		}
	})

	t.Run("command substitution inside redirect targets triggers deny and ask", func(t *testing.T) {
		redirectRules := append(rules, ResolvedPermissionRule{
			Rule:   PermissionRule{Name: "ask-git-push", Action: PermissionRuleAsk, Kind: RequestKindCommand, CommandPrefix: "git push"},
			Tier:   PermissionRuleTierGlobal,
			Active: true,
		})
		for _, tc := range []struct {
			cmd    string
			action PermissionRuleAction
			name   string
		}{
			{`echo hi > $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`echo hi >> $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`cat < $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`cat <<< $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`echo hi 2> $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`echo hi &> $(rm -rf /tmp/x)`, PermissionRuleDeny, "deny-rm-rf"},
			{`echo hi > "$(rm -rf /tmp/x)"`, PermissionRuleDeny, "deny-rm-rf"},
			{`cat <<< "$(rm -rf /tmp/x)"`, PermissionRuleDeny, "deny-rm-rf"},
			{"echo hi > `rm -rf /tmp/x`", PermissionRuleDeny, "deny-rm-rf"},
			{"echo hi > \"`rm -rf /tmp/x`\"", PermissionRuleDeny, "deny-rm-rf"},
			{`echo hi > $(git push origin main)`, PermissionRuleAsk, "ask-git-push"},
		} {
			parsed, err := ParseShellCommand(tc.cmd)
			if err != nil {
				t.Fatalf("ParseShellCommand(%q): %v", tc.cmd, err)
			}
			if !parsed.HasSubshell || !parsed.HasRedirection {
				t.Fatalf("command %q: HasSubshell=%v HasRedirection=%v, want both true", tc.cmd, parsed.HasSubshell, parsed.HasRedirection)
			}
			res := EvaluatePermissionRules(PermissionEvalInput{
				Kind:     RequestKindCommand,
				ToolName: "Bash",
				Command:  tc.cmd,
			}, redirectRules)
			if !res.Matched || res.Action != tc.action || res.Rule.Rule.Name != tc.name {
				t.Fatalf("command %q: got %+v, want %s %s", tc.cmd, res, tc.action, tc.name)
			}
		}

		parsedWithTrailing, err := ParseShellCommand(`echo hi > $(rm -rf /tmp/x) extra`)
		if err != nil {
			t.Fatalf("ParseShellCommand trailing arg: %v", err)
		}
		if len(parsedWithTrailing.Segments) != 1 || len(parsedWithTrailing.Segments[0]) != 3 || parsedWithTrailing.Segments[0][2] != "extra" {
			t.Fatalf("unexpected segments after unquoted redirect substitution: %+v", parsedWithTrailing.Segments)
		}

		for _, singleQuoted := range []string{
			`echo hi > '$(rm -rf /tmp/x)'`,
			"echo hi > '`rm -rf /tmp/x`'",
			`cat <<< '$(rm -rf /tmp/x)'`,
		} {
			parsed, err := ParseShellCommand(singleQuoted)
			if err != nil {
				t.Fatalf("ParseShellCommand(%q): %v", singleQuoted, err)
			}
			if parsed.HasSubshell || len(parsed.NestedCommands) != 0 {
				t.Fatalf("single-quoted redirect %q must not expand subshell: %+v", singleQuoted, parsed)
			}
			res := EvaluatePermissionRules(PermissionEvalInput{
				Kind:     RequestKindCommand,
				ToolName: "Bash",
				Command:  singleQuoted,
			}, redirectRules)
			if res.Matched {
				t.Fatalf("single-quoted redirect %q must not match deny/allow, got %+v", singleQuoted, res)
			}
		}
	})
}
