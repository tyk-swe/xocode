package config

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	MaxHooks                  = 50
	DefaultHookTimeoutSeconds = 30
	MaxHookTimeoutSeconds     = 300
)

type HookConfig struct {
	Name           string                    `toml:"name" json:"name"`
	Event          domain.LifecycleHookEvent `toml:"event" json:"event"`
	Command        string                    `toml:"command" json:"command"`
	Matcher        string                    `toml:"matcher,omitempty" json:"matcher,omitempty"`
	TimeoutSeconds int                       `toml:"timeout_seconds,omitempty" json:"timeoutSeconds,omitempty"`
	Blocking       bool                      `toml:"blocking,omitempty" json:"blocking,omitempty"`
}

type ResolvedHook struct {
	HookConfig
	Source SettingTier `json:"source"`
}

func NormalizeHook(h HookConfig) HookConfig {
	return HookConfig{
		Name:           strings.TrimSpace(h.Name),
		Event:          domain.LifecycleHookEvent(strings.TrimSpace(string(h.Event))),
		Command:        strings.TrimSpace(h.Command),
		Matcher:        strings.TrimSpace(h.Matcher),
		TimeoutSeconds: h.TimeoutSeconds,
		Blocking:       h.Blocking,
	}
}

func NormalizeHooks(hooks []HookConfig) []HookConfig {
	if len(hooks) == 0 {
		return nil
	}
	out := make([]HookConfig, len(hooks))
	for i, h := range hooks {
		out[i] = NormalizeHook(h)
	}
	return out
}

func ValidateHooks(source string, hooks []HookConfig) error {
	if len(hooks) > MaxHooks {
		return fmt.Errorf("%s defines %d hooks, exceeding the maximum of %d", source, len(hooks), MaxHooks)
	}
	seen := make(map[string]struct{}, len(hooks))
	for i, raw := range hooks {
		h := NormalizeHook(raw)
		if h.Name == "" || h.Command == "" {
			return fmt.Errorf("%s hook[%d] requires non-empty name and command", source, i)
		}
		if !domain.ValidLifecycleHookEvent(h.Event) {
			return fmt.Errorf("%s hook %q has invalid event %q (expected PreToolUse, PostToolUse, PermissionRequest, or Stop)", source, h.Name, h.Event)
		}
		if _, dup := seen[h.Name]; dup {
			return fmt.Errorf("%s defines duplicate hook name %q", source, h.Name)
		}
		seen[h.Name] = struct{}{}
		if h.TimeoutSeconds < 0 || h.TimeoutSeconds > MaxHookTimeoutSeconds {
			return fmt.Errorf("%s hook %q timeout_seconds must be between 0 and %d", source, h.Name, MaxHookTimeoutSeconds)
		}
		if h.Matcher != "" {
			if _, err := path.Match(h.Matcher, ""); err != nil {
				return fmt.Errorf("%s hook %q has invalid matcher %q: %w", source, h.Name, h.Matcher, err)
			}
		}
	}
	return nil
}

func (h HookConfig) EffectiveTimeout() time.Duration {
	secs := h.TimeoutSeconds
	if secs <= 0 {
		secs = DefaultHookTimeoutSeconds
	}
	if secs > MaxHookTimeoutSeconds {
		secs = MaxHookTimeoutSeconds
	}
	return time.Duration(secs) * time.Second
}

func MergeHooks(globalHooks, repoHooks []HookConfig) []ResolvedHook {
	if len(globalHooks) == 0 && len(repoHooks) == 0 {
		return nil
	}
	out := make([]ResolvedHook, 0, len(globalHooks)+len(repoHooks))
	for _, h := range globalHooks {
		out = append(out, ResolvedHook{HookConfig: NormalizeHook(h), Source: TierGlobal})
	}
	for _, h := range repoHooks {
		out = append(out, ResolvedHook{HookConfig: NormalizeHook(h), Source: TierRepo})
	}
	return out
}
