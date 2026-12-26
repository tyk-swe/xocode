package prompt_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/prompt"
)

func writeCommandFile(t *testing.T, base string, rel string, content string) string {
	t.Helper()
	full := filepath.Join(base, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func TestDiscoverSlashCommandsPrecedenceAndNesting(t *testing.T) {
	t.Parallel()
	project, home := t.TempDir(), t.TempDir()

	writeCommandFile(t, project, ".xocode/commands/review.md", "---\ndescription: Xocode review\nargument-hint: <pr>\nmodel: sonnet\nprovider: claude\nmode: plan\nunknown-key: ignored\n---\nReview PR #$1 using xocode.")
	writeCommandFile(t, project, ".claude/commands/review.md", "---\ndescription: Claude review\n---\nReview using claude.")
	writeCommandFile(t, project, ".opencode/commands/review.md", "Review using opencode.")
	writeCommandFile(t, home, ".xocode/commands/review.md", "User xocode review.")
	writeCommandFile(t, home, ".claude/commands/review.md", "User claude review.")
	writeCommandFile(t, home, ".config/opencode/commands/review.md", "User opencode review.")

	writeCommandFile(t, project, ".claude/commands/git/commit.md", "---\ndescription: Commit changes\n---\nCreate a commit for $ARGUMENTS")
	writeCommandFile(t, project, ".opencode/commands/deploy.md", "Deploy $1 to $2")
	writeCommandFile(t, home, ".xocode/commands/user-only.md", "User xocode command")
	writeCommandFile(t, home, ".claude/commands/claude-user.md", "User claude command")
	writeCommandFile(t, home, ".config/opencode/commands/opencode-user.md", "User opencode command")

	catalog := prompt.DiscoverSlashCommands(project, home, func(name string) bool {
		return name == "help" || name == "clear"
	})
	if len(catalog.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", catalog.Diagnostics)
	}

	byName := map[string]prompt.SlashCommand{}
	for _, cmd := range catalog.Commands {
		byName[cmd.Name] = cmd
	}

	review, ok := byName["review"]
	if !ok {
		t.Fatalf("expected review command, got %+v", catalog.Commands)
	}
	if review.Description != "Xocode review" || review.ArgumentHint != "<pr>" || review.Model != "sonnet" || review.Provider != "claude" || review.Mode != "plan" || review.Scope != prompt.SlashCommandScopeProject || !review.ExpectsArgs {
		t.Fatalf("unexpected review metadata: %+v", review)
	}
	if review.Body != "Review PR #$1 using xocode." {
		t.Fatalf("unexpected review body: %q", review.Body)
	}

	commit, ok := byName["git:commit"]
	if !ok {
		t.Fatalf("expected nested git:commit command, got %+v", catalog.Commands)
	}
	if !domain.IsSlashCommand("/" + commit.Name) {
		t.Fatalf("expected /%s to pass domain.IsSlashCommand", commit.Name)
	}
	if !commit.ExpectsArgs {
		t.Fatalf("expected git:commit to expect args")
	}

	for _, expected := range []string{"deploy", "user-only", "claude-user", "opencode-user"} {
		if _, ok := byName[expected]; !ok {
			t.Fatalf("expected command %q to be discovered", expected)
		}
	}
	if byName["user-only"].Scope != prompt.SlashCommandScopeUser {
		t.Fatalf("expected user-only scope to be user, got %q", byName["user-only"].Scope)
	}
	if byName["user-only"].ExpectsArgs {
		t.Fatalf("expected user-only without placeholders or hint to not expect args")
	}
}

func TestDiscoverSlashCommandsDiagnosticsAndSafety(t *testing.T) {
	t.Parallel()
	project, home := t.TempDir(), t.TempDir()

	writeCommandFile(t, project, ".xocode/commands/help.md", "Shadowed built-in")
	writeCommandFile(t, project, ".xocode/commands/broken.md", "---\ndescription: [unclosed\n---\nBody")
	writeCommandFile(t, project, ".xocode/commands/unclosed.md", "---\ndescription: missing end\nBody")
	writeCommandFile(t, project, ".xocode/commands/good.md", "---\ndescription: Good command\n---\nRun checks.")
	writeCommandFile(t, project, ".xocode/commands/huge.md", strings.Repeat("a", 300*1024))

	if runtime.GOOS != "windows" {
		cmdDir := filepath.Join(project, ".xocode", "commands")
		if err := os.Symlink(cmdDir, filepath.Join(cmdDir, "loop")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(project, "does-not-exist.md"), filepath.Join(cmdDir, "dangling.md")); err != nil {
			t.Fatal(err)
		}
	}

	catalog := prompt.DiscoverSlashCommands(project, home, func(name string) bool {
		return name == "help" || name == "clear"
	})

	if len(catalog.Commands) != 1 || catalog.Commands[0].Name != "good" {
		t.Fatalf("expected only good command to load, got %+v", catalog.Commands)
	}
	if len(catalog.Diagnostics) < 4 {
		t.Fatalf("expected diagnostics for shadowed, broken, unclosed, and oversized files, got %+v", catalog.Diagnostics)
	}
}

func TestExpandSlashCommandPlaceholders(t *testing.T) {
	t.Parallel()

	t.Run("substitutes $ARGUMENTS and positional args without recursive expansion", func(t *testing.T) {
		cmd := prompt.SlashCommand{
			Name: "review",
			Body: "PR=$1 target=$2 tenth=$10 missing=$3 all=$ARGUMENTS literal=$HOME zero=$0",
		}
		got := prompt.ExpandSlashCommand(cmd, `42 "$ARGUMENTS"`)
		want := `PR=42 target=$ARGUMENTS tenth= missing= all=42 "$ARGUMENTS" literal=$HOME zero=$0`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("handles 10th positional arg distinct from $1", func(t *testing.T) {
		cmd := prompt.SlashCommand{
			Name: "many",
			Body: "first=$1 tenth=$10",
		}
		got := prompt.ExpandSlashCommand(cmd, "a b c d e f g h i ten")
		want := "first=a tenth=ten"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("appends trailing arguments after blank line when no placeholders exist", func(t *testing.T) {
		cmd := prompt.SlashCommand{
			Name: "summarize",
			Body: "Summarize the diff carefully.",
		}
		got := prompt.ExpandSlashCommand(cmd, "focus on security")
		want := "Summarize the diff carefully.\n\nfocus on security"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if gotEmpty := prompt.ExpandSlashCommand(cmd, "   "); gotEmpty != "Summarize the diff carefully." {
			t.Fatalf("unexpected expansion with empty args: %q", gotEmpty)
		}
	})
}
