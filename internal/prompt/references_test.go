package prompt_test

import (
	"os"
	"path/filepath"
	"runtime"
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
