package prompt_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/prompt"
)

func TestProjectSkillsShadowUserCopiesAndObeyExclusions(t *testing.T) {
	t.Parallel()
	project, home := t.TempDir(), t.TempDir()
	write := func(base, name, text string) string {
		dir := filepath.Join(base, ".agents", "skills", name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dir := write(project, "sample", "---\r\nname: review\r\n---\r\nUse project rules.")
	write(home, "review", "Use user rules.")
	write(home, "hidden", "Disabled instructions")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(dir, filepath.Join(project, ".agents", "skills", "alias")); err != nil {
			t.Fatal(err)
		}
	}
	skills := prompt.Skills(project, home, []string{"hidden"})
	if len(skills) != 1 || skills[0].Name != "review" || skills[0].Body != "Use project rules." {
		t.Fatalf("unexpected skills %+v", skills)
	}
	if got := prompt.Skills(project, home, []string{"hidden", skills[0].Path}); len(got) != 0 {
		t.Fatalf("a disabled skill was reintroduced %+v", got)
	}
}

func TestParseFileLineRange(t *testing.T) {
	t.Parallel()
	valid := []struct {
		raw      string
		wantBase string
		wantRng  *prompt.LineRange
	}{
		{raw: "main.go", wantBase: "main.go", wantRng: nil},
		{raw: "dir/sub/", wantBase: "dir/sub/", wantRng: nil},
		{raw: "notes#draft.txt", wantBase: "notes#draft.txt", wantRng: nil},
		{raw: "foo#bar#L10-L20", wantBase: "foo#bar", wantRng: &prompt.LineRange{Start: 10, End: 20}},
		{raw: "main.go#L10", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 10}},
		{raw: "main.go#10", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 10}},
		{raw: "main.go#L10-L25", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 25}},
		{raw: "main.go#10-25", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 25}},
		{raw: "main.go#L10-", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 0}},
		{raw: "main.go#10-", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 0}},
		{raw: "main.go#L10–L25", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 25}},
		{raw: "main.go#10–20", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 20}},
		{raw: "main.go#L10–", wantBase: "main.go", wantRng: &prompt.LineRange{Start: 10, End: 0}},
		{raw: "#L10", wantBase: "#L10", wantRng: nil},
	}
	for _, tc := range valid {
		base, rng, err := prompt.ParseFileLineRange(tc.raw)
		if err != nil {
			t.Errorf("ParseFileLineRange(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if base != tc.wantBase {
			t.Errorf("ParseFileLineRange(%q) base = %q, want %q", tc.raw, base, tc.wantBase)
		}
		if (rng == nil) != (tc.wantRng == nil) || (rng != nil && *rng != *tc.wantRng) {
			t.Errorf("ParseFileLineRange(%q) range = %+v, want %+v", tc.raw, rng, tc.wantRng)
		}
	}

	invalid := []string{
		"main.go#0",
		"main.go#L0",
		"main.go#-5",
		"main.go#L-5",
		"main.go#L10-L5",
		"main.go#10-5",
		"main.go#10-0",
		"main.go#L10-L0",
		"main.go#10--5",
		"main.go#L10–L5",
	}
	for _, raw := range invalid {
		if base, rng, err := prompt.ParseFileLineRange(raw); err == nil {
			t.Errorf("ParseFileLineRange(%q) expected error, got base=%q range=%+v", raw, base, rng)
		}
	}
}

func TestFormatFileLineRangeBoundsCappingAndErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sample := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sample, []byte("one\r\ntwo\r\nthree\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := prompt.FormatFileLineRange(sample, prompt.LineRange{Start: 2, End: 10})
	if err != nil {
		t.Fatalf("clamped range failed: %v", err)
	}
	want := fmt.Sprintf("File %s (lines 2-3)\n2: two\n3: three", sample)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	openEnded, err := prompt.FormatFileLineRange(sample, prompt.LineRange{Start: 2, End: 0})
	if err != nil || openEnded != want {
		t.Fatalf("open-ended range got (%q, %v), want %q", openEnded, err, want)
	}

	if _, err := prompt.FormatFileLineRange(sample, prompt.LineRange{Start: 4, End: 5}); err == nil {
		t.Fatal("expected error when Start exceeds file length")
	}

	large := filepath.Join(dir, "large.txt")
	var lines strings.Builder
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&lines, "row-%d\n", i)
	}
	if err := os.WriteFile(large, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	capped, err := prompt.FormatFileLineRange(large, prompt.LineRange{Start: 10, End: 600})
	if err != nil {
		t.Fatalf("capped range failed: %v", err)
	}
	if !strings.HasPrefix(capped, fmt.Sprintf("File %s (lines 10-509)\n10: row-10", large)) {
		t.Fatalf("unexpected capped header: %q", capped[:min(len(capped), 120)])
	}
	if !strings.HasSuffix(capped, "\n509: row-509") || strings.Contains(capped, "510: row-510") {
		t.Fatalf("expected 500-line cap at line 509")
	}

	binFile := filepath.Join(dir, "bin.dat")
	if err := os.WriteFile(binFile, []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prompt.FormatFileLineRange(binFile, prompt.LineRange{Start: 1, End: 1}); err == nil {
		t.Fatal("expected error for binary file")
	}
	if err := os.WriteFile(binFile, []byte(strings.Repeat("a", 16<<10)+"\ncontent\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prompt.FormatFileLineRange(binFile, prompt.LineRange{Start: 2}); err == nil {
		t.Fatal("included a line containing a NUL after a long text header")
	}
	if _, err := prompt.FormatFileLineRange(filepath.Join(dir, "missing.txt"), prompt.LineRange{Start: 1, End: 1}); err == nil {
		t.Fatal("expected error for unreadable/missing file")
	}
}

func TestFormatDirectoryRefSortingSkippingAndCapping(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, sub := range []string{"zeta", "alpha", ".git", "node_modules"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "beta.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := prompt.FormatDirectoryRef(dir)
	if err != nil {
		t.Fatalf("FormatDirectoryRef: %v", err)
	}
	want := fmt.Sprintf("Directory %s\nalpha/\nbeta.go\nzeta/", dir)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	big := t.TempDir()
	for i := 0; i < 105; i++ {
		name := fmt.Sprintf("file-%03d.txt", i)
		if err := os.WriteFile(filepath.Join(big, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	capped, err := prompt.FormatDirectoryRef(big)
	if err != nil {
		t.Fatalf("FormatDirectoryRef capped: %v", err)
	}
	if !strings.Contains(capped, "file-000.txt") || !strings.Contains(capped, "file-099.txt") || strings.Contains(capped, "file-100.txt") {
		t.Fatalf("expected 100 entries capped, got:\n%s", capped)
	}
	if !strings.HasSuffix(capped, "\n... (5 more entries)") {
		t.Fatalf("expected truncation summary, got:\n%s", capped)
	}
}
