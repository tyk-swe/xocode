package secrets

import (
	"os"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestSecretStorePermissionsAndSweep(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref, err := st.Put("top-secret-token")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ok, err := st.Get(ref)
	if err != nil || !ok || got != "top-secret-token" {
		t.Fatalf("Get: got=%q ok=%v err=%v", got, ok, err)
	}
	tmpPath, err := st.WriteTempFile("ephemeral-pass")
	if err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(tmpPath, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	st.SweepExpired(24 * time.Hour)
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected expired temp secret file to be removed")
	}
}

func TestResolveAgentToolsLayeringAndSecretMaterialization(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref, err := st.Put("s3cr3t")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	cfg := config.Config{
		MCPServers: map[string]domain.MCPServerConfig{
			"github": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://example.test/mcp",
					Headers: []domain.MCPServerVariable{
						{Name: "Authorization", Sensitive: true, SecretRef: ref, Prefix: "Bearer "},
					},
				},
			},
		},
		DisabledSkills: []string{"skill-a"},
	}
	proj := &domain.Project{
		DisabledSkillsOverride: map[string]bool{"skill-b": true},
	}
	overrides := &domain.ThreadToolOverrides{
		Skills: map[string]bool{"skill-a": true},
	}
	resolved := ResolveAgentTools(cfg, proj, overrides, st)
	if len(resolved.Servers) != 1 || resolved.Servers[0].Headers["Authorization"] != "Bearer s3cr3t" {
		t.Fatalf("unexpected resolved servers: %+v", resolved.Servers)
	}
	if len(resolved.DisabledSkills) != 1 || resolved.DisabledSkills[0] != "skill-b" {
		t.Fatalf("unexpected disabled skills: %+v", resolved.DisabledSkills)
	}
	if resolved.Fingerprint == "" {
		t.Fatalf("expected non-empty fingerprint")
	}
}
