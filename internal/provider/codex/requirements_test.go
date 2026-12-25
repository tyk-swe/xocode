package codex

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestCodexRequirementsModeCap(t *testing.T) {
	t.Parallel()

	t.Run("missing requirements file fails open", func(t *testing.T) {
		t.Parallel()
		adapter := NewAdapter(Config{
			RequirementsPaths: []string{filepath.Join(t.TempDir(), "missing.toml")},
		})
		modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
		if !slices.Equal(modes, defaultSupportedRuntimeModes) {
			t.Fatalf("modes = %v, want %v", modes, defaultSupportedRuntimeModes)
		}
	})

	t.Run("unreadable requirements path fails open", func(t *testing.T) {
		t.Parallel()
		dirPath := t.TempDir()
		adapter := NewAdapter(Config{
			RequirementsPaths: []string{dirPath},
		})
		modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
		if !slices.Equal(modes, defaultSupportedRuntimeModes) {
			t.Fatalf("modes = %v, want %v", modes, defaultSupportedRuntimeModes)
		}
	})

	t.Run("malformed requirements file fails closed to approval required", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "requirements.toml")
		if err := os.WriteFile(path, []byte("allowed_sandbox_modes = [unclosed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		adapter := NewAdapter(Config{RequirementsPaths: []string{path}})
		modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
		want := []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
		if !slices.Equal(modes, want) {
			t.Fatalf("modes = %v, want %v", modes, want)
		}
	})

	t.Run("disallowing danger-full-access excludes FullAccess", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "requirements.toml")
		content := "allowed_sandbox_modes = [\"read-only\", \"workspace-write\"]\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		adapter := NewAdapter(Config{RequirementsPaths: []string{path}})
		modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
		want := []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
		}
		if !slices.Equal(modes, want) {
			t.Fatalf("modes = %v, want %v", modes, want)
		}
	})

	t.Run("disallowing never approval policy excludes FullAccess", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "requirements.toml")
		content := "allowed_approval_policies = [\"untrusted\", \"on-request\"]\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		adapter := NewAdapter(Config{RequirementsPaths: []string{path}})
		modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
		want := []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
		}
		if !slices.Equal(modes, want) {
			t.Fatalf("modes = %v, want %v", modes, want)
		}
	})

	t.Run("Probe reflects capped capabilities", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "requirements.toml")
		content := "allowed_sandbox_modes = [\"workspace-write\"]\nallowed_approval_policies = [\"untrusted\"]\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		adapter := NewAdapter(Config{
			Binary:            filepath.Join(t.TempDir(), "nonexistent-codex-bin"),
			RequirementsPaths: []string{path},
		})
		res := adapter.Probe(t.Context())
		want := []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
		}
		if !slices.Equal(res.Capabilities.RuntimePolicy.SupportedRuntimeModes, want) {
			t.Fatalf("Probe modes = %v, want %v", res.Capabilities.RuntimePolicy.SupportedRuntimeModes, want)
		}
	})

	t.Run("cache invalidates on file change and removal under concurrent access", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "requirements.toml")
		adapter := NewAdapter(Config{RequirementsPaths: []string{path}})

		if modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes; !slices.Equal(modes, defaultSupportedRuntimeModes) {
			t.Fatalf("initial modes = %v, want %v", modes, defaultSupportedRuntimeModes)
		}

		if err := os.WriteFile(path, []byte("allowed_sandbox_modes = [\"read-only\", \"workspace-write\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		capped := []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
				if !slices.Equal(got, capped) {
					t.Errorf("concurrent modes = %v, want %v", got, capped)
				}
			}()
		}
		wg.Wait()

		nextTime := time.Now().Add(2 * time.Second)
		if err := os.WriteFile(path, []byte("allowed_approval_policies = [\"untrusted\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, nextTime, nextTime); err != nil {
			t.Fatal(err)
		}
		strict := []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
		if modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes; !slices.Equal(modes, strict) {
			t.Fatalf("updated modes = %v, want %v", modes, strict)
		}

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes; !slices.Equal(modes, defaultSupportedRuntimeModes) {
			t.Fatalf("post-delete modes = %v, want %v", modes, defaultSupportedRuntimeModes)
		}
	})
}

func TestCodexRequirementsPathHonorsAdapterHomeEnv(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reqPath := filepath.Join(codexDir, "requirements.toml")
	if err := os.WriteFile(reqPath, []byte("allowed_sandbox_modes = [\"workspace-write\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, envKey := range []string{"HOME", "USERPROFILE"} {
		t.Run(envKey, func(t *testing.T) {
			if got := userRequirementsPath([]string{envKey + "=" + home}); got != reqPath {
				t.Fatalf("userRequirementsPath(%s) = %q, want %q", envKey, got, reqPath)
			}
			adapter := NewAdapter(Config{Env: []string{envKey + "=" + home}})
			modes := adapter.Capabilities().RuntimePolicy.SupportedRuntimeModes
			if slices.Contains(modes, domain.RuntimeModeFullAccess) {
				t.Fatalf("expected FullAccess to be excluded via %s requirements.toml, got %v", envKey, modes)
			}
		})
	}
}
