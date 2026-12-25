package secrets

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

const tempFileTTL = 24 * time.Hour

var envVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

type Store struct {
	secretsDir  string
	tempDir     string
	onePassword OnePassword
	mu          sync.Mutex
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func New(homeDir string, onePassword OnePassword) (*Store, error) {
	secretsDir := filepath.Join(homeDir, config.SecretsDirName)
	tempDir := filepath.Join(homeDir, config.RunDirName, config.SecretsDirName)
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		return nil, fmt.Errorf("secrets store: create %s: %w", secretsDir, err)
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return nil, fmt.Errorf("secrets store: create %s: %w", tempDir, err)
	}
	s := &Store{secretsDir: secretsDir, tempDir: tempDir, onePassword: onePassword}
	s.SweepExpired(tempFileTTL)
	return s, nil
}

func refPath(dir string, ref domain.SecretRef) (string, error) {
	clean := strings.TrimSpace(string(ref))
	if clean == "" || strings.ContainsAny(clean, `/\`) || strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid secret ref %q", ref)
	}
	return filepath.Join(dir, clean+".secret"), nil
}

func (s *Store) Put(ctx context.Context, value string) (domain.SecretRef, error) {
	if !isOnePasswordRef(value) {
		return put(s.secretsDir, value)
	}
	if _, err := s.readOnePassword(ctx, value); err != nil {
		return "", err
	}
	return domain.SecretRef(value), nil
}

func (s *Store) Get(ctx context.Context, ref domain.SecretRef) (string, bool, error) {
	if !isOnePasswordRef(string(ref)) {
		return get(s.secretsDir, ref)
	}
	value, err := s.readOnePassword(ctx, string(ref))
	return value, err == nil, err
}

func (s *Store) Reveal(ctx context.Context, value string) (string, error) {
	if !isOnePasswordRef(value) {
		return value, nil
	}
	return s.readOnePassword(ctx, value)
}

func (s *Store) readOnePassword(ctx context.Context, raw string) (string, error) {
	ref, err := parseOnePasswordRef(raw)
	if err != nil {
		return "", err
	}
	readCtx, cancel := context.WithTimeout(ctx, onePasswordReadTimeout)
	defer cancel()
	value, err := s.onePassword.read(readCtx, ref)
	if err != nil {
		return "", fmt.Errorf("read %s from 1Password: %w", raw, cmp.Or(readCtx.Err(), err))
	}
	return value, nil
}

func (s *Store) Delete(ref domain.SecretRef) error {
	if isOnePasswordRef(string(ref)) {
		return nil
	}
	return remove(s.secretsDir, ref)
}

func (s *Store) PutTemp(value string) (domain.SecretRef, error) {
	s.SweepExpired(tempFileTTL)
	return put(s.tempDir, value)
}

func (s *Store) TakeTemp(ref domain.SecretRef) (string, bool, error) {
	value, found, err := get(s.tempDir, ref)
	return value, found, errors.Join(err, remove(s.tempDir, ref))
}

func (s *Store) DeleteTemp(ref domain.SecretRef) error {
	return remove(s.tempDir, ref)
}

func oauthRecordPath(dir, key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "", fmt.Errorf("oauth record key must not be empty")
	}
	sum := sha256.Sum256([]byte(trimmed))
	return filepath.Join(dir, "oauth-"+hex.EncodeToString(sum[:16])+".json"), nil
}

func (s *Store) PutOAuthRecord(key string, payload []byte) error {
	path, err := oauthRecordPath(s.secretsDir, key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return fmt.Errorf("secrets store: write oauth record: %w", err)
	}
	return nil
}

func (s *Store) GetOAuthRecord(key string) ([]byte, bool, error) {
	path, err := oauthRecordPath(s.secretsDir, key)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("secrets store: read oauth record: %w", err)
	}
	return data, true, nil
}

func (s *Store) DeleteOAuthRecord(key string) error {
	path, err := oauthRecordPath(s.secretsDir, key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("secrets store: delete oauth record: %w", err)
	}
	return nil
}

func IsSensitiveKey(name string) bool {
	upper := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(name)), "-", "_")
	if upper == "" {
		return false
	}
	for _, marker := range []string{
		"SECRET", "TOKEN", "PASSWORD", "PASSWD", "API_KEY", "APIKEY",
		"AUTH", "CREDENTIAL", "PRIVATE_KEY", "ACCESS_KEY", "COOKIE", "BEARER",
	} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return strings.HasSuffix(upper, "_KEY")
}

func put(dir, value string) (domain.SecretRef, error) {
	ref := domain.NewSecretRef()
	path, err := refPath(dir, ref)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		return "", fmt.Errorf("secrets store: write secret: %w", err)
	}
	return ref, nil
}

func get(dir string, ref domain.SecretRef) (string, bool, error) {
	path, err := refPath(dir, ref)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("secrets store: read secret: %w", err)
	}
	return string(data), true, nil
}

func remove(dir string, ref domain.SecretRef) error {
	path, err := refPath(dir, ref)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("secrets store: delete secret: %w", err)
	}
	return nil
}

func (s *Store) WriteTempFile(ctx context.Context, value string) (string, error) {
	plain, err := s.Reveal(ctx, value)
	if err != nil {
		return "", err
	}
	s.SweepExpired(tempFileTTL)
	f, err := os.CreateTemp(s.tempDir, "secret-*")
	if err != nil {
		return "", fmt.Errorf("secrets store: create temp file: %w", err)
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("secrets store: chmod temp file: %w", err)
	}
	if _, err := f.WriteString(plain); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("secrets store: write temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("secrets store: close temp file: %w", err)
	}
	return path, nil
}

func (s *Store) WriteTempFiles(ctx context.Context, values map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for k, v := range values {
		path, err := s.WriteTempFile(ctx, v)
		if err != nil {
			for _, created := range out {
				_ = os.Remove(created)
			}
			return nil, err
		}
		out[k] = path
	}
	return out, nil
}

func (s *Store) StartSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	s.mu.Lock()
	if s.stopCh != nil {
		s.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.stopCh = stopCh
	s.doneCh = doneCh
	s.mu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-ticker.C:
				s.SweepExpired(tempFileTTL)
			}
		}
	}()
}

func (s *Store) Stop() {
	s.mu.Lock()
	stopCh := s.stopCh
	doneCh := s.doneCh
	s.stopCh = nil
	s.doneCh = nil
	s.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
}

func (s *Store) SweepExpired(maxAge time.Duration) {
	entries, err := os.ReadDir(s.tempDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(s.tempDir, entry.Name()))
		}
	}
}

type MCPServerResolutionError struct {
	Server    string
	Variable  string
	SecretRef domain.SecretRef
	Err       error
}

func (e MCPServerResolutionError) Error() string {
	if e.Variable != "" {
		return fmt.Sprintf("MCP server %q variable %q: %v", e.Server, e.Variable, e.Err)
	}
	return fmt.Sprintf("MCP server %q: %v", e.Server, e.Err)
}

func (e MCPServerResolutionError) Unwrap() error { return e.Err }

type ResolvedAgentTools struct {
	Servers        []domain.ResolvedMCPServer
	DisabledSkills []string
	Fingerprint    string
	Errors         []MCPServerResolutionError
}

func ResolveAgentTools(
	ctx context.Context,
	cfg config.Config,
	project *domain.Project,
	overrides *domain.ThreadToolOverrides,
	store *Store,
) ResolvedAgentTools {
	effectiveServers := make(map[string]domain.MCPServerConfig, len(cfg.MCPServers))
	for name, srv := range cfg.MCPServers {
		effectiveServers[name] = srv
	}
	if project != nil {
		for name, ov := range project.MCPServerOverrides {
			base, exists := effectiveServers[name]
			if ov.Transport != nil {
				startEager := base.StartEager
				if ov.StartEager != nil {
					startEager = *ov.StartEager
				}
				effectiveServers[name] = domain.MCPServerConfig{
					Enabled:    ov.Enabled,
					StartEager: startEager,
					Transport:  *ov.Transport,
				}
			} else if exists {
				base.Enabled = ov.Enabled
				if ov.StartEager != nil {
					base.StartEager = *ov.StartEager
				}
				effectiveServers[name] = base
			}
		}
	}
	if overrides != nil {
		for name, enabled := range overrides.MCPServers {
			if srv, ok := effectiveServers[name]; ok {
				srv.Enabled = enabled
				effectiveServers[name] = srv
			}
		}
	}

	names := make([]string, 0, len(effectiveServers))
	for name, srv := range effectiveServers {
		if srv.Enabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	resolved := make([]domain.ResolvedMCPServer, 0, len(names))
	var resolutionErrors []MCPServerResolutionError
	for _, name := range names {
		srv := effectiveServers[name]
		env, envErr := materializeVars(ctx, name, srv.Transport.Env, store)
		if envErr != nil {
			resolutionErrors = append(resolutionErrors, *envErr)
			continue
		}
		headers, headerErr := materializeVars(ctx, name, srv.Transport.Headers, store)
		if headerErr != nil {
			resolutionErrors = append(resolutionErrors, *headerErr)
			continue
		}
		var oauthClientSecret string
		if srv.Transport.OAuth != nil && srv.Transport.OAuth.ClientSecret != nil {
			csVar := *srv.Transport.OAuth.ClientSecret
			if csVar.Name == "" {
				csVar.Name = "client_secret"
			}
			csMap, csErr := materializeVars(ctx, name, []domain.MCPServerVariable{csVar}, store)
			if csErr != nil {
				resolutionErrors = append(resolutionErrors, *csErr)
				continue
			}
			oauthClientSecret = csMap[csVar.Name]
		}
		scopeKey := "global:" + name
		if project != nil {
			if ov, ok := project.MCPServerOverrides[name]; ok && ov.Transport != nil {
				scopeKey = "project:" + string(project.ID) + ":" + name
			}
		}
		resolved = append(resolved, domain.ResolvedMCPServer{
			Name:              name,
			Type:              srv.Transport.Type,
			Command:           srv.Transport.Command,
			Args:              slices.Clone(srv.Transport.Args),
			Env:               env,
			URL:               srv.Transport.URL,
			Headers:           headers,
			OAuth:             srv.Transport.OAuth,
			StartEager:        srv.StartEager,
			ScopeKey:          scopeKey,
			OAuthClientSecret: oauthClientSecret,
		})
	}

	disabledSkills := DisabledSkills(cfg, project, overrides)
	fingerprint := ""
	if len(resolved) > 0 || len(disabledSkills) > 0 || len(resolutionErrors) > 0 {
		errTexts := make([]string, len(resolutionErrors))
		for i, resErr := range resolutionErrors {
			errTexts[i] = resErr.Error()
		}
		raw, _ := json.Marshal(struct {
			Servers        []domain.ResolvedMCPServer `json:"servers"`
			DisabledSkills []string                   `json:"disabledSkills"`
			Errors         []string                   `json:"errors,omitempty"`
		}{Servers: resolved, DisabledSkills: disabledSkills, Errors: errTexts})
		sum := sha256.Sum256(raw)
		fingerprint = hex.EncodeToString(sum[:16])
	}

	return ResolvedAgentTools{
		Servers:        resolved,
		DisabledSkills: disabledSkills,
		Fingerprint:    fingerprint,
		Errors:         resolutionErrors,
	}
}

func materializeVars(ctx context.Context, serverName string, vars []domain.MCPServerVariable, store *Store) (map[string]string, *MCPServerResolutionError) {
	if len(vars) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		if v.SecretRef != "" {
			if store == nil {
				return nil, &MCPServerResolutionError{
					Server:    serverName,
					Variable:  v.Name,
					SecretRef: v.SecretRef,
					Err:       fmt.Errorf("secret store is unavailable for secret %q", v.SecretRef),
				}
			}
			val, ok, err := store.Get(ctx, v.SecretRef)
			if err != nil {
				return nil, &MCPServerResolutionError{
					Server:    serverName,
					Variable:  v.Name,
					SecretRef: v.SecretRef,
					Err:       err,
				}
			}
			if !ok {
				return nil, &MCPServerResolutionError{
					Server:    serverName,
					Variable:  v.Name,
					SecretRef: v.SecretRef,
					Err:       fmt.Errorf("secret %q not found", v.SecretRef),
				}
			}
			out[v.Name] = v.Prefix + val
			continue
		}
		if v.ValueRedacted && v.Value == "" {
			continue
		}
		expanded := envVarPattern.ReplaceAllStringFunc(v.Value, func(match string) string {
			sub := envVarPattern.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			if envVal, ok := os.LookupEnv(sub[1]); ok {
				return envVal
			}
			return match
		})
		out[v.Name] = expanded
	}
	return out, nil
}

func DisabledSkills(cfg config.Config, project *domain.Project, overrides *domain.ThreadToolOverrides) []string {
	disabledMap := make(map[string]bool, len(cfg.DisabledSkills))
	for _, skill := range cfg.DisabledSkills {
		if trimmed := strings.TrimSpace(skill); trimmed != "" {
			disabledMap[trimmed] = true
		}
	}
	if project != nil {
		for skill, disabled := range project.DisabledSkillsOverride {
			if disabled {
				disabledMap[skill] = true
			} else {
				delete(disabledMap, skill)
			}
		}
	}
	if overrides != nil {
		for skill, enabled := range overrides.Skills {
			if enabled {
				delete(disabledMap, skill)
			} else {
				disabledMap[skill] = true
			}
		}
	}
	disabledSkills := make([]string, 0, len(disabledMap))
	for skill := range disabledMap {
		disabledSkills = append(disabledSkills, skill)
	}
	slices.Sort(disabledSkills)

	return disabledSkills
}
