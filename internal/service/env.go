package service

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
)

func EnvPath(homeDir string) string {
	return filepath.Join(homeDir, config.ServiceEnvFileName)
}

func ParseEnv(data []byte) (map[string]string, error) {
	out := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimSpace(rest)
		}
		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("service.env line %d: expected KEY=VALUE", lineNum)
		}
		key = strings.TrimSpace(key)
		if !validEnvKey(key) {
			return nil, fmt.Errorf("service.env line %d: invalid variable name %q", lineNum, key)
		}
		val, err := parseEnvValue(strings.TrimSpace(rawVal))
		if err != nil {
			return nil, fmt.Errorf("service.env line %d (%s): %w", lineNum, key, err)
		}
		out[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func LoadEnv(homeDir string) (map[string]string, bool, error) {
	data, err := os.ReadFile(EnvPath(homeDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read service.env: %w", err)
	}
	parsed, err := ParseEnv(data)
	if err != nil {
		return nil, true, err
	}
	return parsed, true, nil
}

func ApplyEnv(homeDir string) (map[string]string, error) {
	values, exists, err := LoadEnv(homeDir)
	if err != nil || !exists {
		return nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if err := os.Setenv(k, values[k]); err != nil {
			return nil, fmt.Errorf("set env %s: %w", k, err)
		}
	}
	return values, nil
}

func EnsureEnvFile(homeDir string, defaults map[string]string) (string, bool, error) {
	path := EnvPath(homeDir)
	if _, err := os.Stat(path); err == nil {
		return path, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return "", false, err
	}
	var buf strings.Builder
	buf.WriteString("# Environment variables loaded by the xocode background service.\n")
	buf.WriteString("# Add provider API keys and PATH overrides here.\n")
	for _, k := range slices.Sorted(maps.Keys(defaults)) {
		v := defaults[k]
		if !validEnvKey(k) {
			continue
		}
		fmt.Fprintf(&buf, "%s=%s\n", k, formatEnvValue(v))
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		return "", false, err
	}
	return path, true, nil
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func parseEnvValue(raw string) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return strconv.Unquote(raw)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	return raw, nil
}

func formatEnvValue(v string) string {
	if v == "" || strings.ContainsAny(v, " \t\n\r\"'#") {
		return strconv.Quote(v)
	}
	return v
}
