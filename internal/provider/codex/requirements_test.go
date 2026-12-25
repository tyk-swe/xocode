package codex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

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
}
