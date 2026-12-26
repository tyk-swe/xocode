package app

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type CreatePairingTokenInput struct {
	Scope string        `json:"scope"`
	Label string        `json:"label,omitempty"`
	TTL   time.Duration `json:"ttl,omitempty"`
}

type CreatedPairingToken struct {
	Token    string               `json:"token"`
	Record   config.PairingToken  `json:"record"`
	EnvID    domain.EnvironmentID `json:"environmentId"`
	EnvLabel string               `json:"environmentLabel"`
}

type PeerInfo struct {
	EnvironmentID    domain.EnvironmentID `json:"environmentId"`
	EnvironmentLabel string               `json:"environmentLabel"`
	GrantedScope     string               `json:"grantedScope,omitempty"`
	TokenID          string               `json:"tokenId,omitempty"`
}

func (a *App) PeerInfo() PeerInfo {
	cfg := a.Config()
	return PeerInfo{
		EnvironmentID:    cfg.EnvironmentID,
		EnvironmentLabel: cfg.EnvironmentLabel,
	}
}

func (a *App) CreatePairingToken(_ context.Context, in CreatePairingTokenInput) (CreatedPairingToken, error) {
	if !a.Config().ManagedPolicy.AllowsPairing() {
		return CreatedPairingToken{}, fmt.Errorf("%w: remote pairing token issuance is disabled by managed policy (server.allow_pairing = false)", config.ErrPolicyViolation)
	}
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		scope = config.PairingScopeOperate
	}
	if !config.ValidPairingScope(scope) {
		return CreatedPairingToken{}, fmt.Errorf("invalid pairing scope %q (expected read-only, operate, or full-access)", scope)
	}
	rawToken := "xop_" + rand.Text()
	now := time.Now().UTC()
	var expiresAt *time.Time
	if in.TTL > 0 {
		exp := now.Add(in.TTL)
		expiresAt = &exp
	}
	record := config.PairingToken{
		ID:        "pair_" + uuid.NewString()[:8],
		Label:     strings.TrimSpace(in.Label),
		Scope:     scope,
		TokenHash: config.HashPairingToken(rawToken),
		CreatedAt: now,
		ExpiresAt: expiresAt,
	}
	cfg, err := a.UpdateConfig(func(c *config.Config) error {
		c.PairingTokens = append(c.PairingTokens, record)
		return nil
	})
	if err != nil {
		return CreatedPairingToken{}, err
	}
	return CreatedPairingToken{
		Token:    rawToken,
		Record:   record,
		EnvID:    cfg.EnvironmentID,
		EnvLabel: cfg.EnvironmentLabel,
	}, nil
}

func (a *App) ListPairingTokens(_ context.Context) []config.PairingToken {
	return slices.Clone(a.Config().PairingTokens)
}

func (a *App) RevokePairingToken(_ context.Context, id string) (bool, error) {
	target := strings.TrimSpace(id)
	if target == "" {
		return false, fmt.Errorf("pairing token id is required")
	}
	removed := false
	_, err := a.UpdateConfig(func(c *config.Config) error {
		before := len(c.PairingTokens)
		c.PairingTokens = slices.DeleteFunc(c.PairingTokens, func(tok config.PairingToken) bool {
			return tok.ID == target
		})
		removed = len(c.PairingTokens) != before
		return nil
	})
	return removed, err
}
