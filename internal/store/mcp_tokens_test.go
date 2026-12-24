package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestExternalMCPTokenStoreLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	secret := "xo_mcp_secret_value_123"
	tok := domain.ExternalMCPToken{
		ID:        domain.NewExternalMCPTokenID(),
		Label:     "ci-bot",
		Scope:     domain.ExternalMCPScopeWorkspaceWrite,
		CreatedAt: now,
		ExpiresAt: now.Add(domain.DefaultExternalMCPTokenTTL),
	}
	if err := st.MCPTokens().Create(ctx, tok, secret); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var storedHash string
	if err := st.DB().QueryRowContext(ctx, "SELECT token_hash FROM external_mcp_tokens WHERE token_id = ?", string(tok.ID)).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", err)
	}
	if storedHash == secret {
		t.Fatal("plaintext secret must not be stored in SQLite")
	}
	if storedHash != HashExternalMCPToken(secret) {
		t.Fatalf("stored hash = %q, want %q", storedHash, HashExternalMCPToken(secret))
	}

	found, ok, err := st.MCPTokens().LookupBySecret(ctx, secret, now.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("LookupBySecret valid: ok=%v err=%v", ok, err)
	}
	if found.ID != tok.ID || found.Scope != tok.Scope || found.Label != tok.Label {
		t.Fatalf("LookupBySecret = %+v, want %+v", found, tok)
	}
	if found.LastUsedAt == nil {
		t.Fatal("expected LastUsedAt to be updated on lookup")
	}

	if _, ok, err := st.MCPTokens().LookupBySecret(ctx, "wrong-secret", now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("LookupBySecret wrong secret: ok=%v err=%v", ok, err)
	}

	if _, ok, err := st.MCPTokens().LookupBySecret(ctx, secret, tok.ExpiresAt.Add(time.Second)); err != nil || ok {
		t.Fatalf("LookupBySecret expired: ok=%v err=%v", ok, err)
	}

	active, err := st.MCPTokens().List(ctx, false)
	if err != nil || len(active) != 1 {
		t.Fatalf("List active: len=%d err=%v", len(active), err)
	}

	revoked, err := st.MCPTokens().Revoke(ctx, tok.ID, now.Add(2*time.Minute))
	if err != nil || !revoked {
		t.Fatalf("Revoke: revoked=%v err=%v", revoked, err)
	}
	if _, ok, err := st.MCPTokens().LookupBySecret(ctx, secret, now.Add(3*time.Minute)); err != nil || ok {
		t.Fatalf("LookupBySecret after revoke: ok=%v err=%v", ok, err)
	}

	activeAfter, err := st.MCPTokens().List(ctx, false)
	if err != nil || len(activeAfter) != 0 {
		t.Fatalf("List active after revoke: len=%d err=%v", len(activeAfter), err)
	}
	allAfter, err := st.MCPTokens().List(ctx, true)
	if err != nil || len(allAfter) != 1 || allAfter[0].RevokedAt == nil {
		t.Fatalf("List all after revoke: %+v err=%v", allAfter, err)
	}
}
