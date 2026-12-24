package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type MCPTokenStore struct {
	exec dbExecutor
}

func HashExternalMCPToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (s *MCPTokenStore) Create(ctx context.Context, token domain.ExternalMCPToken, secret string) error {
	if token.ID == "" {
		return fmt.Errorf("mcp token store create: token_id is required")
	}
	if !domain.ValidExternalMCPScope(token.Scope) {
		return fmt.Errorf("mcp token store create: invalid scope %q", token.Scope)
	}
	if secret == "" {
		return fmt.Errorf("mcp token store create: secret is required")
	}
	createdAt := nowOrUTC(token.CreatedAt)
	expiresAt := token.ExpiresAt.UTC()
	if expiresAt.IsZero() {
		expiresAt = createdAt.Add(domain.DefaultExternalMCPTokenTTL)
	}
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO external_mcp_tokens (
			token_id, label, scope, token_hash, created_at, expires_at, revoked_at, last_used_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		string(token.ID),
		token.Label,
		string(token.Scope),
		HashExternalMCPToken(secret),
		formatTime(createdAt),
		formatTime(expiresAt),
		formatNullTime(token.RevokedAt),
		formatNullTime(token.LastUsedAt),
	)
	if err != nil {
		return fmt.Errorf("mcp token store create: %w", err)
	}
	return nil
}

func (s *MCPTokenStore) Get(ctx context.Context, id domain.ExternalMCPTokenID) (domain.ExternalMCPToken, bool, error) {
	return queryOne(
		ctx, s.exec, "mcp token store get", scanExternalMCPToken,
		`SELECT token_id, label, scope, created_at, expires_at, revoked_at, last_used_at
			FROM external_mcp_tokens WHERE token_id = ?`,
		string(id),
	)
}

func (s *MCPTokenStore) LookupBySecret(ctx context.Context, secret string, now time.Time) (domain.ExternalMCPToken, bool, error) {
	if secret == "" {
		return domain.ExternalMCPToken{}, false, nil
	}
	now = nowOrUTC(now)
	digest := HashExternalMCPToken(secret)

	type rowWithHash struct {
		token domain.ExternalMCPToken
		hash  string
	}
	rec, found, err := queryOne(
		ctx, s.exec, "mcp token store lookup",
		func(r rowScanner) (rowWithHash, error) {
			var (
				id, label, scope, hash      string
				createdAtStr, expiresAtStr  string
				revokedAtStr, lastUsedAtStr sql.NullString
			)
			if err := r.Scan(&id, &label, &scope, &hash, &createdAtStr, &expiresAtStr, &revokedAtStr, &lastUsedAtStr); err != nil {
				return rowWithHash{}, err
			}
			tok, err := decodeExternalMCPToken(id, label, scope, createdAtStr, expiresAtStr, revokedAtStr, lastUsedAtStr)
			if err != nil {
				return rowWithHash{}, err
			}
			return rowWithHash{token: tok, hash: hash}, nil
		},
		`SELECT token_id, label, scope, token_hash, created_at, expires_at, revoked_at, last_used_at
			FROM external_mcp_tokens WHERE token_hash = ?`,
		digest,
	)
	if err != nil || !found {
		return domain.ExternalMCPToken{}, false, err
	}
	if subtle.ConstantTimeCompare([]byte(rec.hash), []byte(digest)) != 1 {
		return domain.ExternalMCPToken{}, false, nil
	}
	if !rec.token.Active(now) {
		return domain.ExternalMCPToken{}, false, nil
	}
	usedAt := now.UTC()
	_, _ = s.exec.ExecContext(
		ctx,
		"UPDATE external_mcp_tokens SET last_used_at = ? WHERE token_id = ?",
		formatTime(usedAt), string(rec.token.ID),
	)
	rec.token.LastUsedAt = &usedAt
	return rec.token, true, nil
}

func (s *MCPTokenStore) List(ctx context.Context, includeRevoked bool) ([]domain.ExternalMCPToken, error) {
	var where []string
	if !includeRevoked {
		where = append(where, "revoked_at IS NULL")
	}
	query, args := buildSelect(
		`SELECT token_id, label, scope, created_at, expires_at, revoked_at, last_used_at
			FROM external_mcp_tokens`,
		where, "created_at DESC, token_id ASC", 0, nil,
	)
	return queryRows(ctx, s.exec, "mcp token store list", scanExternalMCPToken, query, args...)
}

func (s *MCPTokenStore) Revoke(ctx context.Context, id domain.ExternalMCPTokenID, now time.Time) (bool, error) {
	return execAffectedOne(
		ctx, s.exec, "mcp token store revoke",
		"UPDATE external_mcp_tokens SET revoked_at = ? WHERE token_id = ? AND revoked_at IS NULL",
		formatTime(nowOrUTC(now)), string(id),
	)
}

func scanExternalMCPToken(r rowScanner) (domain.ExternalMCPToken, error) {
	var (
		id, label, scope            string
		createdAtStr, expiresAtStr  string
		revokedAtStr, lastUsedAtStr sql.NullString
	)
	if err := r.Scan(&id, &label, &scope, &createdAtStr, &expiresAtStr, &revokedAtStr, &lastUsedAtStr); err != nil {
		return domain.ExternalMCPToken{}, err
	}
	return decodeExternalMCPToken(id, label, scope, createdAtStr, expiresAtStr, revokedAtStr, lastUsedAtStr)
}

func decodeExternalMCPToken(
	id, label, scope, createdAtStr, expiresAtStr string,
	revokedAtStr, lastUsedAtStr sql.NullString,
) (domain.ExternalMCPToken, error) {
	createdAt, err := parseTime(createdAtStr)
	if err != nil {
		return domain.ExternalMCPToken{}, fmt.Errorf("parse created_at: %w", err)
	}
	expiresAt, err := parseTime(expiresAtStr)
	if err != nil {
		return domain.ExternalMCPToken{}, fmt.Errorf("parse expires_at: %w", err)
	}
	revokedAt, err := parseNullTime(revokedAtStr)
	if err != nil {
		return domain.ExternalMCPToken{}, fmt.Errorf("parse revoked_at: %w", err)
	}
	lastUsedAt, err := parseNullTime(lastUsedAtStr)
	if err != nil {
		return domain.ExternalMCPToken{}, fmt.Errorf("parse last_used_at: %w", err)
	}
	return domain.ExternalMCPToken{
		ID:         domain.ExternalMCPTokenID(id),
		Label:      label,
		Scope:      domain.ExternalMCPScope(scope),
		CreatedAt:  createdAt,
		ExpiresAt:  expiresAt,
		RevokedAt:  revokedAt,
		LastUsedAt: lastUsedAt,
	}, nil
}
