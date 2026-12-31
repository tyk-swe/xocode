package provider

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type NativeSessionStoreProvider interface {
	NativeSessionStoreKey() string
}

func SessionStoreKey(adapter ProviderAdapter) string {
	if adapter == nil {
		return ""
	}
	if store, ok := adapter.(NativeSessionStoreProvider); ok {
		return strings.TrimSpace(store.NativeSessionStoreKey())
	}
	return ""
}

func ExpandPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				trimmed = home
			} else {
				trimmed = filepath.Join(home, trimmed[2:])
			}
		}
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(trimmed)
}

func canonicalPath(raw string) string {
	expanded := ExpandPath(raw)
	if expanded == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(expanded); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(expanded)
	if parent != "" && parent != expanded {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil && resolvedParent != "" {
			return filepath.Join(filepath.Clean(resolvedParent), filepath.Base(expanded))
		}
	}
	return expanded
}

func DefaultClaudeConfigDir() string {
	if envDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); envDir != "" {
		return ExpandPath(envDir)
	}
	return ExpandPath("~/.claude")
}

func DefaultCodexHome() string {
	if envDir := strings.TrimSpace(os.Getenv("CODEX_HOME")); envDir != "" {
		return ExpandPath(envDir)
	}
	return ExpandPath("~/.codex")
}

func DefaultPiAgentDir() string {
	if envDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); envDir != "" {
		return ExpandPath(envDir)
	}
	return ExpandPath("~/.pi/agent")
}

func LookupEnvSlice(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			val = strings.TrimSpace(strings.TrimPrefix(entry, prefix))
		}
	}
	return val
}

func ResolveClaudeSessionStoreKey(configDir string, env map[string]string) string {
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		dir = strings.TrimSpace(env["CLAUDE_CONFIG_DIR"])
	}
	if dir == "" {
		dir = DefaultClaudeConfigDir()
	}
	return canonicalPath(dir)
}

func ResolvePiSessionStoreKey(configDir string, env map[string]string) string {
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		dir = strings.TrimSpace(env["PI_CODING_AGENT_DIR"])
	}
	if dir == "" {
		dir = DefaultPiAgentDir()
	}
	return canonicalPath(filepath.Join(dir, "sessions"))
}

func ResolveCodexBaseHome(configDir string, env map[string]string) string {
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		dir = strings.TrimSpace(env["CODEX_HOME"])
	}
	if dir == "" {
		dir = DefaultCodexHome()
	}
	return ExpandPath(dir)
}

func ResolveCodexSessionStoreKey(configDir, shadowHome string, env map[string]string) string {
	if sh := ExpandPath(shadowHome); sh != "" {
		sessionsPath := filepath.Join(sh, "sessions")
		if info, err := os.Stat(sessionsPath); err == nil && info.IsDir() {
			return canonicalPath(sessionsPath)
		}
		base := ResolveCodexBaseHome(configDir, env)
		return canonicalPath(filepath.Join(base, "sessions"))
	}
	base := ResolveCodexBaseHome(configDir, env)
	return canonicalPath(filepath.Join(base, "sessions"))
}

func PrepareCodexShadowHome(shadowHome, baseHome string) (string, error) {
	sh := ExpandPath(shadowHome)
	if sh == "" {
		return "", fmt.Errorf("codex shadow_home must not be empty")
	}
	base := cmp.Or(ExpandPath(baseHome), DefaultCodexHome())
	if err := os.MkdirAll(sh, 0o700); err != nil {
		return "", fmt.Errorf("create codex shadow home %s: %w", sh, err)
	}
	baseSessions := filepath.Join(base, "sessions")
	if err := os.MkdirAll(baseSessions, 0o700); err != nil {
		return "", fmt.Errorf("create codex sessions directory %s: %w", baseSessions, err)
	}
	shadowSessions := filepath.Join(sh, "sessions")
	linfo, lerr := os.Lstat(shadowSessions)
	if lerr != nil {
		if !os.IsNotExist(lerr) {
			return "", fmt.Errorf("inspect codex shadow sessions %s: %w", shadowSessions, lerr)
		}
		if err := os.Symlink(baseSessions, shadowSessions); err != nil {
			return "", fmt.Errorf("link codex shadow sessions %s -> %s: %w", shadowSessions, baseSessions, err)
		}
	} else {
		sinfo, serr := os.Stat(shadowSessions)
		if serr != nil {
			if linfo.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("codex shadow sessions symlink %s is broken: %w", shadowSessions, serr)
			}
			return "", fmt.Errorf("stat codex shadow sessions %s: %w", shadowSessions, serr)
		}
		if !sinfo.IsDir() {
			return "", fmt.Errorf("codex shadow sessions path %s is not a directory", shadowSessions)
		}
	}
	return canonicalPath(shadowSessions), nil
}
