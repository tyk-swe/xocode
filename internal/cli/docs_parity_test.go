package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/tyk-swe/xocode/internal/cli"
)

func checkCLICommandGroups(root *cobra.Command) []string {
	validGroups := make(map[string]struct{}, len(root.Groups()))
	for _, g := range root.Groups() {
		validGroups[g.ID] = struct{}{}
	}

	var errs []string
	for _, cmd := range root.Commands() {
		if cmd.Hidden {
			if cmd.GroupID != "" {
				errs = append(errs, fmt.Sprintf("hidden command %q must not belong to user-facing group %q", cmd.Name(), cmd.GroupID))
			}
			continue
		}
		if cmd.Name() == "help" || cmd.Name() == "completion" {
			continue
		}
		if cmd.GroupID == "" {
			errs = append(errs, fmt.Sprintf("public command %q is missing a Cobra GroupID", cmd.Name()))
			continue
		}
		if _, ok := validGroups[cmd.GroupID]; !ok {
			errs = append(errs, fmt.Sprintf("public command %q references unknown GroupID %q", cmd.Name(), cmd.GroupID))
		}
	}
	return errs
}

func docMentionsCommand(doc string, parts ...string) bool {
	if len(parts) == 0 {
		return false
	}
	prefix := "xocode"
	for _, p := range parts[:len(parts)-1] {
		prefix += `\s+` + regexp.QuoteMeta(p)
	}
	leaf := regexp.QuoteMeta(parts[len(parts)-1])
	pattern := `(?m)\b` + prefix + `\s+(?:[a-z0-9-]+\|)*` + leaf + `(?:\|[a-z0-9-]+)*\b`
	return regexp.MustCompile(pattern).MatchString(doc)
}

func checkCLIDocsParity(root *cobra.Command, doc string) []string {
	var errs []string

	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		flagToken := "--" + f.Name
		if !strings.Contains(doc, flagToken) {
			errs = append(errs, fmt.Sprintf("global flag %s is not documented in docs/user/cli.md", flagToken))
		}
	})

	for _, cmd := range root.Commands() {
		if cmd.Hidden || cmd.Name() == "help" || cmd.Name() == "completion" {
			continue
		}
		if !docMentionsCommand(doc, cmd.Name()) {
			errs = append(errs, fmt.Sprintf("top-level command %q is not documented in docs/user/cli.md", cmd.Name()))
		}
		if cmd.Name() == "project" || cmd.Name() == "thread" {
			for _, sub := range cmd.Commands() {
				if sub.Hidden {
					continue
				}
				if !docMentionsCommand(doc, cmd.Name(), sub.Name()) {
					errs = append(errs, fmt.Sprintf("subcommand %q is not documented in docs/user/cli.md", cmd.Name()+" "+sub.Name()))
				}
			}
		}
	}
	return errs
}

func TestCLICommandGroupsAndHelpOutput(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	root := cli.NewRootCommand(cli.WithStreams(&stdout, &stderr))

	if errs := checkCLICommandGroups(root); len(errs) > 0 {
		t.Fatalf("command group parity errors:\n%s", strings.Join(errs, "\n"))
	}

	hiddenCount := 0
	for _, cmd := range root.Commands() {
		if cmd.Hidden {
			hiddenCount++
		}
	}
	if hiddenCount < 2 {
		t.Fatalf("expected internal hidden commands to remain registered and hidden, found %d", hiddenCount)
	}

	root.SetArgs([]string{"--help"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("xocode --help: %v", err)
	}
	help := stdout.String()

	expectedTitles := []string{
		"Core workflows:",
		"Automation and tools:",
		"Providers and settings:",
		"Server and environments:",
	}
	lastIdx := -1
	for _, title := range expectedTitles {
		idx := strings.Index(help, title)
		if idx == -1 {
			t.Fatalf("expected group title %q in help output:\n%s", title, help)
		}
		if idx < lastIdx {
			t.Fatalf("expected group title %q after previous group in help output:\n%s", title, help)
		}
		lastIdx = idx
	}

	for _, cmd := range root.Commands() {
		if cmd.Hidden || cmd.Name() == "help" || cmd.Name() == "completion" {
			continue
		}
		if !strings.Contains(help, "\n  "+cmd.Name()+" ") {
			t.Errorf("expected command %q in help output:\n%s", cmd.Name(), help)
		}
	}
}

func TestCLIDocsParity(t *testing.T) {
	t.Parallel()

	docPath := filepath.Join("..", "..", "docs", "user", "cli.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(data)

	root := cli.NewRootCommand()
	if errs := checkCLIDocsParity(root, doc); len(errs) > 0 {
		t.Fatalf("CLI documentation parity errors:\n%s", strings.Join(errs, "\n"))
	}

	t.Run("fails cleanly on simulated ungrouped command", func(t *testing.T) {
		t.Parallel()
		sim := cli.NewRootCommand()
		sim.AddCommand(&cobra.Command{Use: "orphan-cmd", Short: "Ungrouped test command"})

		errs := checkCLICommandGroups(sim)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "orphan-cmd") {
			t.Fatalf("expected ungrouped command error for orphan-cmd, got: %v", errs)
		}
	})

	t.Run("fails cleanly on simulated undocumented command", func(t *testing.T) {
		t.Parallel()
		sim := cli.NewRootCommand()
		sim.AddCommand(&cobra.Command{Use: "undocumented-cmd", Short: "Undocumented test command", GroupID: "core"})

		errs := checkCLIDocsParity(sim, doc)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "undocumented-cmd") {
			t.Fatalf("expected undocumented command error for undocumented-cmd, got: %v", errs)
		}
	})
}
