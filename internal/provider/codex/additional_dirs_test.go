package codex

import (
	"slices"
	"testing"
)

func TestCodexSandboxPolicyObjectWritableRoots(t *testing.T) {
	t.Parallel()

	single := codexSandboxPolicyObject("workspace-write", "/repo/frontend", nil)
	if single["type"] != "workspaceWrite" {
		t.Fatalf("expected workspaceWrite, got %#v", single)
	}
	if _, hasRoots := single["writableRoots"]; hasRoots {
		t.Fatalf("expected no writableRoots when additionalDirs is empty, got %#v", single)
	}

	multi := codexSandboxPolicyObject("workspace-write", "/repo/frontend", []string{"/repo/backend", "/repo/frontend", "/repo/shared"})
	if multi["type"] != "workspaceWrite" {
		t.Fatalf("expected workspaceWrite, got %#v", multi)
	}
	roots, ok := multi["writableRoots"].([]string)
	if !ok {
		t.Fatalf("expected []string writableRoots, got %T (%#v)", multi["writableRoots"], multi["writableRoots"])
	}
	want := []string{"/repo/frontend", "/repo/backend", "/repo/shared"}
	if !slices.Equal(roots, want) {
		t.Fatalf("expected writableRoots %v, got %v", want, roots)
	}

	readOnly := codexSandboxPolicyObject("read-only", "/repo/frontend", []string{"/repo/backend"})
	if readOnly["type"] != "readOnly" {
		t.Fatalf("expected readOnly, got %#v", readOnly)
	}
	if _, hasRoots := readOnly["writableRoots"]; hasRoots {
		t.Fatalf("expected readOnly to omit writableRoots, got %#v", readOnly)
	}

	full := codexSandboxPolicyObject("danger-full-access", "/repo/frontend", []string{"/repo/backend"})
	if full["type"] != "dangerFullAccess" {
		t.Fatalf("expected dangerFullAccess, got %#v", full)
	}
	if _, hasRoots := full["writableRoots"]; hasRoots {
		t.Fatalf("expected dangerFullAccess to omit writableRoots, got %#v", full)
	}

	triageScratch := codexSandboxPolicyObject("workspace-write", "/home/user/.xocode/scratch/thread-1", []string{"/tmp/xocode-triage-123"})
	triageRoots, ok := triageScratch["writableRoots"].([]string)
	if !ok {
		t.Fatalf("expected []string writableRoots for triage scratch thread, got %T (%#v)", triageScratch["writableRoots"], triageScratch["writableRoots"])
	}
	wantTriage := []string{"/home/user/.xocode/scratch/thread-1", "/tmp/xocode-triage-123"}
	if !slices.Equal(triageRoots, wantTriage) {
		t.Fatalf("expected triage writableRoots %v, got %v", wantTriage, triageRoots)
	}
}
