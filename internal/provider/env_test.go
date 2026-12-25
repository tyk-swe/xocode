package provider

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCodexShadowHomeSharesSessionsAndIsolatesAuth(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	baseHome := filepath.Join(tmp, "codex-base")
	shadowHome := filepath.Join(tmp, "codex-account-b")

	if err := os.MkdirAll(filepath.Join(baseHome, "sessions"), 0o700); err != nil {
		t.Fatalf("mkdir base sessions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseHome, "auth.json"), []byte(`{"account":"primary"}`), 0o600); err != nil {
		t.Fatalf("write base auth.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseHome, "sessions", "thread-1.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write session file: %v", err)
	}

	gotSessions, err := PrepareCodexShadowHome(shadowHome, baseHome)
	if err != nil {
		t.Fatalf("PrepareCodexShadowHome: %v", err)
	}
	wantSessions := filepath.Join(baseHome, "sessions")
	if gotSessions != wantSessions {
		t.Fatalf("expected %q, got %q", wantSessions, gotSessions)
	}

	sessionsLink := filepath.Join(shadowHome, "sessions")
	info, err := os.Lstat(sessionsLink)
	if err != nil {
		t.Fatalf("lstat shadow sessions: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected shadow sessions to be a symlink, mode=%v", info.Mode())
	}
	if _, err := os.Stat(filepath.Join(shadowHome, "sessions", "thread-1.jsonl")); err != nil {
		t.Fatalf("expected shared session history through symlink: %v", err)
	}

	// Auth credentials must stay isolated (not symlinked from baseHome).
	if _, err := os.Lstat(filepath.Join(shadowHome, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("expected auth.json not to be shared in shadow home, err=%v", err)
	}

	// SessionStoreKey for base and shadow home must match.
	baseKey := ResolveCodexSessionStoreKey(baseHome, "", nil)
	shadowKey := ResolveCodexSessionStoreKey(baseHome, shadowHome, nil)
	if baseKey == "" || shadowKey == "" {
		t.Fatalf("expected non-empty session store keys: base=%q shadow=%q", baseKey, shadowKey)
	}
	if baseKey != shadowKey {
		t.Fatalf("expected matching session store keys for base and shadow home: base=%q shadow=%q", baseKey, shadowKey)
	}
}

func TestPrepareCodexShadowHomeNeverOverwritesExistingUserSessions(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	baseHome := filepath.Join(tmp, "codex-base")
	existingHome := filepath.Join(tmp, "codex-existing")
	existingSessions := filepath.Join(existingHome, "sessions")

	if err := os.MkdirAll(existingSessions, 0o700); err != nil {
		t.Fatalf("mkdir existing sessions: %v", err)
	}
	userFile := filepath.Join(existingSessions, "my-local-session.jsonl")
	if err := os.WriteFile(userFile, []byte("precious-data"), 0o600); err != nil {
		t.Fatalf("write user session file: %v", err)
	}

	if _, err := PrepareCodexShadowHome(existingHome, baseHome); err != nil {
		t.Fatalf("PrepareCodexShadowHome: %v", err)
	}

	info, err := os.Lstat(existingSessions)
	if err != nil {
		t.Fatalf("lstat existing sessions: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("must not replace existing sessions directory with symlink")
	}
	data, err := os.ReadFile(userFile)
	if err != nil || string(data) != "precious-data" {
		t.Fatalf("existing user file was altered or lost: data=%q err=%v", string(data), err)
	}
}

func TestPrepareCodexShadowHomeRejectsBrokenSymlink(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	baseHome := filepath.Join(tmp, "codex-base")
	shadowHome := filepath.Join(tmp, "codex-shadow")
	if err := os.MkdirAll(shadowHome, 0o700); err != nil {
		t.Fatalf("mkdir shadow home: %v", err)
	}
	brokenTarget := filepath.Join(tmp, "missing-target", "sessions")
	if err := os.Symlink(brokenTarget, filepath.Join(shadowHome, "sessions")); err != nil {
		t.Fatalf("symlink broken sessions: %v", err)
	}

	if _, err := PrepareCodexShadowHome(shadowHome, baseHome); err == nil {
		t.Fatalf("expected error for broken shadow sessions symlink, got nil")
	}
}
