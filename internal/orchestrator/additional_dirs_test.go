package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestNormalizeAdditionalDirs(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	sibling := filepath.Join(base, "sibling")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	linkPath := filepath.Join(base, "sibling-link")
	if err := os.Symlink(sibling, linkPath); err != nil {
		t.Fatalf("symlink sibling: %v", err)
	}
	filePath := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	canonSibling, err := filepath.EvalSymlinks(sibling)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	got, err := NormalizeAdditionalDirs([]string{"sibling", linkPath, sibling}, base)
	if err != nil {
		t.Fatalf("NormalizeAdditionalDirs: %v", err)
	}
	if !slices.Equal(got, []string{canonSibling}) {
		t.Fatalf("expected deduplicated canonical path [%q], got %v", canonSibling, got)
	}

	if _, err := NormalizeAdditionalDirs([]string{filepath.Join(base, "does-not-exist")}, base); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected non-existent directory error, got %v", err)
	}
	if _, err := NormalizeAdditionalDirs([]string{filePath}, base); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected file-path rejection error, got %v", err)
	}
	if _, err := NormalizeAdditionalDirs([]string{"   "}, base); err == nil {
		t.Fatalf("expected empty path error, got nil")
	}
}

func TestThreadAdditionalDirsLifecycleAndSessionRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mockAdapter := mock.New(mock.WithInstanceID("mock"))
	reg := provider.NewRegistry()
	if err := reg.Register(mockAdapter); err != nil {
		t.Fatalf("register mock adapter: %v", err)
	}
	eng, err := NewEngine(EngineConfig{
		Store:              st,
		Registry:           reg,
		DisableCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	if _, err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	rootDir := t.TempDir()
	extraA := t.TempDir()
	extraB := t.TempDir()
	canonA, err := filepath.EvalSymlinks(extraA)
	if err != nil {
		t.Fatalf("eval extraA: %v", err)
	}
	canonB, err := filepath.EvalSymlinks(extraB)
	if err != nil {
		t.Fatalf("eval extraB: %v", err)
	}

	proj, err := eng.Projects.AddProject(ctx, AddProjectInput{WorkspaceRoot: rootDir, Title: "Test"})
	if err != nil {
		t.Fatalf("add project: %v", err)
	}

	created, err := eng.Threads.CreateThread(ctx, CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Multi-dir thread",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-model"},
		AdditionalDirs: []string{extraA, extraA},
	})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	if !slices.Equal(created.Thread.AdditionalDirs, []string{canonA}) {
		t.Fatalf("expected canonical deduplicated AdditionalDirs [%q], got %v", canonA, created.Thread.AdditionalDirs)
	}

	if _, err := eng.Dispatch(ctx, domain.ThreadAdditionalDirsSetCommand{
		BaseCommand:    domain.NewBaseCommand(created.Thread.ID, domain.CmdThreadAdditionalDirsSet),
		AdditionalDirs: []string{extraA, extraB},
	}); err != nil {
		t.Fatalf("update additional dirs: %v", err)
	}

	rebuilt, found, err := eng.Threads.RebuildThreadProjection(ctx, created.Thread.ID)
	if err != nil || !found {
		t.Fatalf("rebuild projection: found=%v err=%v", found, err)
	}
	if !slices.Equal(rebuilt.Thread.AdditionalDirs, []string{canonA, canonB}) {
		t.Fatalf("expected rebuilt AdditionalDirs [%q %q], got %v", canonA, canonB, rebuilt.Thread.AdditionalDirs)
	}

	ms := &managedSession{
		instanceID: mockAdapter.InstanceID(),
		policy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             rootDir,
			AdditionalDirs:  []string{canonA},
		},
	}
	if !ms.serves(mockAdapter, provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             rootDir,
		AdditionalDirs:  []string{canonA},
	}, "") {
		t.Fatalf("expected managedSession to serve matching AdditionalDirs")
	}
	if ms.serves(mockAdapter, provider.RuntimePolicy{
		RuntimeMode:     domain.RuntimeModeApprovalRequired,
		InteractionMode: domain.InteractionModeDefault,
		Cwd:             rootDir,
		AdditionalDirs:  []string{canonA, canonB},
	}, "") {
		t.Fatalf("expected managedSession to reject reuse when AdditionalDirs changes")
	}
}
