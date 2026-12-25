package secrets

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestSecretStorePermissionsAndSweep(t *testing.T) {
	st, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref, err := st.Put(context.Background(), "top-secret-token")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ok, err := st.Get(context.Background(), ref)
	if err != nil || !ok || got != "top-secret-token" {
		t.Fatalf("Get: got=%q ok=%v err=%v", got, ok, err)
	}
	tmpPath, err := st.WriteTempFile(context.Background(), "ephemeral-pass")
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

func TestTemporarySecretsAreReadOnceAndExpireWhileSavedOnesStay(t *testing.T) {
	home := t.TempDir()
	st, err := New(home, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	taken, err := st.PutTemp("relayed answer")
	if err != nil {
		t.Fatalf("PutTemp: %v", err)
	}
	if value, found, err := st.TakeTemp(taken); err != nil || !found || value != "relayed answer" {
		t.Fatalf("TakeTemp: value=%q found=%v err=%v", value, found, err)
	}
	if _, found, err := st.TakeTemp(taken); err != nil || found {
		t.Fatalf("a temporary secret was readable twice: found=%v err=%v", found, err)
	}

	abandoned, err := st.PutTemp("answer a crashed terminal never cleaned up")
	if err != nil {
		t.Fatalf("PutTemp: %v", err)
	}
	saved, err := st.Put(context.Background(), "api key")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return os.Chtimes(path, old, old)
	}); err != nil {
		t.Fatalf("age the store: %v", err)
	}
	restarted, err := New(home, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, found, err := restarted.TakeTemp(abandoned); err != nil || found {
		t.Fatalf("an abandoned temporary secret outlived its lifetime: found=%v err=%v", found, err)
	}
	if value, found, err := restarted.Get(context.Background(), saved); err != nil || !found || value != "api key" {
		t.Fatalf("a saved secret expired: value=%q found=%v err=%v", value, found, err)
	}
}

func TestResolveAgentToolsLayeringAndSecretMaterialization(t *testing.T) {
	st, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref, err := st.Put(context.Background(), "s3cr3t")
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
	resolved := ResolveAgentTools(context.Background(), cfg, proj, overrides, st)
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

func TestResolveAgentToolsFailsClosedOnMissingOrBrokenSecret(t *testing.T) {
	st, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	goodRef, err := st.Put(context.Background(), "good-secret")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	cfg := config.Config{
		MCPServers: map[string]domain.MCPServerConfig{
			"broken": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://broken.test/mcp",
					Headers: []domain.MCPServerVariable{
						{Name: "Authorization", Sensitive: true, SecretRef: "missing-ref", Prefix: "Bearer ", Value: "fallback-must-not-be-used"},
					},
				},
			},
			"healthy": {
				Enabled: true,
				Transport: domain.MCPServerTransport{
					Type: "http",
					URL:  "https://healthy.test/mcp",
					Headers: []domain.MCPServerVariable{
						{Name: "Authorization", Sensitive: true, SecretRef: goodRef, Prefix: "Bearer "},
					},
				},
			},
		},
	}

	resolved := ResolveAgentTools(context.Background(), cfg, nil, nil, st)
	if len(resolved.Servers) != 1 || resolved.Servers[0].Name != "healthy" {
		t.Fatalf("broken server must be excluded while healthy server remains, got %+v", resolved.Servers)
	}
	if len(resolved.Errors) != 1 || resolved.Errors[0].Server != "broken" || resolved.Errors[0].Variable != "Authorization" {
		t.Fatalf("expected structured error for broken server Authorization, got %+v", resolved.Errors)
	}

	noStore := ResolveAgentTools(context.Background(), cfg, nil, nil, nil)
	if len(noStore.Servers) != 0 || len(noStore.Errors) != 2 {
		t.Fatalf("nil secret store must fail closed for all secret-backed servers, got servers=%+v errors=%+v", noStore.Servers, noStore.Errors)
	}
}

func TestDeleteTempFileOnlyRemovesFilesInsideTempDir(t *testing.T) {
	home := t.TempDir()
	st, err := New(home, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tmpPath, err := st.WriteTempFile(context.Background(), "ephemeral-secret")
	if err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	if err := st.DeleteTempFile(tmpPath); err != nil {
		t.Fatalf("DeleteTempFile: %v", err)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp file to be deleted, stat err = %v", err)
	}

	outside := filepath.Join(home, "outside.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := st.DeleteTempFile(outside); err == nil {
		t.Fatalf("expected error refusing to delete file outside tempDir")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("expected outside file to remain intact: %v", err)
	}
}
