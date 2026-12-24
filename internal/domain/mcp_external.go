package domain

import (
	"fmt"
	"strings"
	"time"
)

type ExternalMCPScope string

const (
	ExternalMCPScopeReadOnly       ExternalMCPScope = "read-only"
	ExternalMCPScopeWorkspaceWrite ExternalMCPScope = "workspace-write"
	ExternalMCPScopeFullAccess     ExternalMCPScope = "full-access"

	DefaultExternalMCPTokenTTL = 30 * 24 * time.Hour
)

func ValidExternalMCPScope(scope ExternalMCPScope) bool {
	switch scope {
	case ExternalMCPScopeReadOnly, ExternalMCPScopeWorkspaceWrite, ExternalMCPScopeFullAccess:
		return true
	default:
		return false
	}
}

func ParseExternalMCPScope(raw string) (ExternalMCPScope, error) {
	scope := ExternalMCPScope(strings.ToLower(strings.TrimSpace(raw)))
	if !ValidExternalMCPScope(scope) {
		return "", fmt.Errorf("invalid MCP scope %q (expected read-only, workspace-write, or full-access)", raw)
	}
	return scope, nil
}

type ExternalMCPToken struct {
	ID         ExternalMCPTokenID `json:"id"`
	Label      string             `json:"label,omitempty"`
	Scope      ExternalMCPScope   `json:"scope"`
	CreatedAt  time.Time          `json:"createdAt"`
	ExpiresAt  time.Time          `json:"expiresAt"`
	RevokedAt  *time.Time         `json:"revokedAt,omitempty"`
	LastUsedAt *time.Time         `json:"lastUsedAt,omitempty"`
}

func (t ExternalMCPToken) Active(now time.Time) bool {
	return t.RevokedAt == nil && t.ExpiresAt.After(now)
}

type ExternalMCPTokenCreateResult struct {
	Token  ExternalMCPToken `json:"token"`
	Secret string           `json:"secret"`
}
