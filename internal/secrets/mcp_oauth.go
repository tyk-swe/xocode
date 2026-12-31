package secrets

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	mcpOAuthHTTPTimeout   = 10 * time.Second
	mcpOAuthRefreshSkew   = 60 * time.Second
	maxOAuthResponseBytes = 1 << 20
)

type MCPOAuthTokenRecord struct {
	AccessToken           string    `json:"access_token"`
	TokenType             string    `json:"token_type,omitempty"`
	RefreshToken          string    `json:"refresh_token,omitempty"`
	ExpiresAt             time.Time `json:"expires_at,omitempty"`
	Scope                 string    `json:"scope,omitempty"`
	TokenEndpoint         string    `json:"token_endpoint,omitempty"`
	AuthorizationEndpoint string    `json:"authorization_endpoint,omitempty"`
	RevocationEndpoint    string    `json:"revocation_endpoint,omitempty"`
	ClientID              string    `json:"client_id,omitempty"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type MCPOAuthMetadata struct {
	Issuer                string `json:"issuer,omitempty"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RevocationEndpoint    string `json:"revocation_endpoint,omitempty"`
	RegistrationEndpoint  string `json:"registration_endpoint,omitempty"`
}

func MCPOAuthTokenRef(serverName, serverURL string) domain.SecretRef {
	cleanName := strings.TrimSpace(serverName)
	sum := sha256.Sum256([]byte(cleanName + "\x00" + strings.TrimSpace(serverURL)))
	return domain.SecretRef("mcp-oauth-" + cleanName + "-" + hex.EncodeToString(sum[:6]))
}

func (s *Store) SetHTTPClient(client *http.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpClient = client
}

func (s *Store) oauthHTTPClient() *http.Client {
	if s != nil {
		s.mu.Lock()
		c := s.httpClient
		s.mu.Unlock()
		if c != nil {
			return c
		}
	}
	return newDefaultOAuthHTTPClient()
}

func newDefaultOAuthHTTPClient() *http.Client {
	return &http.Client{
		Timeout: mcpOAuthHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			prev := via[len(via)-1]
			if _, err := ValidateMCPOAuthURL(req.URL.String()); err != nil {
				return fmt.Errorf("refusing redirect to invalid OAuth URL: %w", err)
			}
			if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing redirect downgrade from https to %s", req.URL.Scheme)
			}
			return nil
		},
	}
}

func (s *Store) oauthLock(ref domain.SecretRef) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oauthRefresh == nil {
		s.oauthRefresh = make(map[domain.SecretRef]*sync.Mutex)
	}
	lock, ok := s.oauthRefresh[ref]
	if !ok {
		lock = &sync.Mutex{}
		s.oauthRefresh[ref] = lock
	}
	return lock
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), config.MCPOAuthTempPattern)
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func ValidateMCPOAuthURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "", fmt.Errorf("OAuth URL must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return "", fmt.Errorf("invalid OAuth URL %q", raw)
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("OAuth URL %q must not contain a fragment", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return parsed.String(), nil
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("OAuth URL %q must use https for non-loopback hosts", raw)
		}
		return parsed.String(), nil
	default:
		return "", fmt.Errorf("OAuth URL %q has unsupported scheme %q", raw, parsed.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateMCPOAuthMetadata(meta *MCPOAuthMetadata) error {
	authEndpoint, err := ValidateMCPOAuthURL(meta.AuthorizationEndpoint)
	if err != nil {
		return fmt.Errorf("invalid authorization_endpoint: %w", err)
	}
	tokenEndpoint, err := ValidateMCPOAuthURL(meta.TokenEndpoint)
	if err != nil {
		return fmt.Errorf("invalid token_endpoint: %w", err)
	}
	meta.AuthorizationEndpoint = authEndpoint
	meta.TokenEndpoint = tokenEndpoint
	if strings.TrimSpace(meta.RegistrationEndpoint) != "" {
		regEndpoint, err := ValidateMCPOAuthURL(meta.RegistrationEndpoint)
		if err != nil {
			return fmt.Errorf("invalid registration_endpoint: %w", err)
		}
		meta.RegistrationEndpoint = regEndpoint
	}
	if strings.TrimSpace(meta.RevocationEndpoint) != "" {
		revEndpoint, err := ValidateMCPOAuthURL(meta.RevocationEndpoint)
		if err != nil {
			return fmt.Errorf("invalid revocation_endpoint: %w", err)
		}
		meta.RevocationEndpoint = revEndpoint
	}
	return nil
}

func (s *Store) SaveMCPOAuthToken(serverName, serverURL string, rec MCPOAuthTokenRecord) error {
	if s == nil {
		return fmt.Errorf("secret store is unavailable")
	}
	rec.UpdatedAt = time.Now().UTC()
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal MCP OAuth token: %w", err)
	}
	ref := MCPOAuthTokenRef(serverName, serverURL)
	path, err := refPath(s.secretsDir, ref)
	if err != nil {
		return err
	}
	s.oauthFileMu.Lock()
	defer s.oauthFileMu.Unlock()
	if err := writeFileAtomic(path, raw, 0o600); err != nil {
		return fmt.Errorf("write MCP OAuth token: %w", err)
	}
	return nil
}

func (s *Store) LoadMCPOAuthToken(serverName, serverURL string) (MCPOAuthTokenRecord, bool, error) {
	if s == nil {
		return MCPOAuthTokenRecord{}, false, fmt.Errorf("secret store is unavailable")
	}
	ref := MCPOAuthTokenRef(serverName, serverURL)
	s.oauthFileMu.Lock()
	raw, ok, err := get(s.secretsDir, ref)
	s.oauthFileMu.Unlock()
	if err != nil || !ok {
		return MCPOAuthTokenRecord{}, ok, err
	}
	var rec MCPOAuthTokenRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return MCPOAuthTokenRecord{}, false, fmt.Errorf("parse MCP OAuth token: %w", err)
	}
	return rec, true, nil
}

func (s *Store) DeleteMCPOAuthToken(serverName, serverURL string) error {
	if s == nil {
		return nil
	}
	s.oauthFileMu.Lock()
	defer s.oauthFileMu.Unlock()
	return remove(s.secretsDir, MCPOAuthTokenRef(serverName, serverURL))
}

func (s *Store) MCPOAuthStatus(serverName string, tr domain.MCPServerTransport) domain.MCPOAuthStatus {
	if tr.Type != "http" || tr.OAuth == nil {
		return domain.MCPOAuthStatus{}
	}
	status := domain.MCPOAuthStatus{
		Configured: true,
		ClientID:   tr.OAuth.ClientID,
	}
	if s == nil {
		status.Error = "secret store is unavailable"
		return status
	}
	rec, ok, err := s.LoadMCPOAuthToken(serverName, tr.URL)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	if !ok || strings.TrimSpace(rec.AccessToken) == "" {
		return status
	}
	status.Authenticated = true
	status.HasRefreshToken = strings.TrimSpace(rec.RefreshToken) != ""
	status.Scope = rec.Scope
	status.AuthorizationEndpoint = rec.AuthorizationEndpoint
	status.TokenEndpoint = rec.TokenEndpoint
	if rec.ClientID != "" {
		status.ClientID = rec.ClientID
	}
	if !rec.ExpiresAt.IsZero() {
		exp := rec.ExpiresAt.UTC()
		status.ExpiresAt = &exp
		if time.Now().UTC().After(exp) {
			status.Expired = true
		}
	}
	return status
}

func GeneratePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func DiscoverMCPOAuthMetadata(ctx context.Context, client *http.Client, serverURL string) (MCPOAuthMetadata, error) {
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return MCPOAuthMetadata{}, fmt.Errorf("invalid MCP server URL %q", serverURL)
	}
	if client == nil {
		client = newDefaultOAuthHTTPClient()
	}
	origin := parsed.Scheme + "://" + parsed.Host

	authOrigin := origin
	prmCandidates := []string{}
	if p := strings.TrimSuffix(parsed.Path, "/"); p != "" && p != "/" {
		prmCandidates = append(prmCandidates, origin+"/.well-known/oauth-protected-resource"+p)
	}
	prmCandidates = append(prmCandidates, origin+"/.well-known/oauth-protected-resource")
	for _, prmURL := range prmCandidates {
		var prm struct {
			AuthorizationServers []string `json:"authorization_servers"`
		}
		if fetchOAuthJSON(ctx, client, prmURL, &prm) == nil && len(prm.AuthorizationServers) > 0 {
			candidate := strings.TrimRight(strings.TrimSpace(prm.AuthorizationServers[0]), "/")
			if candidate == "" {
				return MCPOAuthMetadata{}, fmt.Errorf("OAuth protected resource metadata returned empty authorization_servers[0]")
			}
			validated, err := ValidateMCPOAuthURL(candidate)
			if err != nil {
				return MCPOAuthMetadata{}, fmt.Errorf("invalid OAuth authorization_servers[0]: %w", err)
			}
			authOrigin = strings.TrimRight(validated, "/")
			break
		}
	}

	if _, err := ValidateMCPOAuthURL(authOrigin); err != nil {
		return MCPOAuthMetadata{}, fmt.Errorf("invalid OAuth authorization server: %w", err)
	}

	asCandidates := []string{
		authOrigin + "/.well-known/oauth-authorization-server",
		authOrigin + "/.well-known/openid-configuration",
	}
	if authParsed, err := url.Parse(authOrigin); err == nil && authParsed.Path != "" && authParsed.Path != "/" {
		base := authParsed.Scheme + "://" + authParsed.Host
		asCandidates = append(asCandidates,
			base+"/.well-known/oauth-authorization-server"+strings.TrimSuffix(authParsed.Path, "/"),
			base+"/.well-known/oauth-authorization-server",
		)
	}

	var meta MCPOAuthMetadata
	for _, asURL := range asCandidates {
		var candidate MCPOAuthMetadata
		if fetchOAuthJSON(ctx, client, asURL, &candidate) == nil &&
			strings.TrimSpace(candidate.AuthorizationEndpoint) != "" &&
			strings.TrimSpace(candidate.TokenEndpoint) != "" {
			if err := validateMCPOAuthMetadata(&candidate); err != nil {
				return MCPOAuthMetadata{}, err
			}
			meta = candidate
			break
		}
	}
	if meta.AuthorizationEndpoint == "" {
		meta.AuthorizationEndpoint = authOrigin + "/authorize"
	}
	if meta.TokenEndpoint == "" {
		meta.TokenEndpoint = authOrigin + "/token"
	}
	if err := validateMCPOAuthMetadata(&meta); err != nil {
		return MCPOAuthMetadata{}, err
	}
	return meta, nil
}

func RegisterMCPOAuthClient(ctx context.Context, client *http.Client, registrationEndpoint, redirectURI string) (string, error) {
	if strings.TrimSpace(registrationEndpoint) == "" {
		return "", fmt.Errorf("OAuth client_id is required (server does not advertise dynamic client registration)")
	}
	validatedEndpoint, err := ValidateMCPOAuthURL(registrationEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid registration_endpoint: %w", err)
	}
	if client == nil {
		client = newDefaultOAuthHTTPClient()
	}
	body, err := json.Marshal(map[string]any{
		"client_name":                "xocode",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, mcpOAuthHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, validatedEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("OAuth dynamic client registration failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("OAuth dynamic client registration returned HTTP %d", resp.StatusCode)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil || strings.TrimSpace(reg.ClientID) == "" {
		return "", fmt.Errorf("OAuth dynamic client registration response missing client_id")
	}
	return strings.TrimSpace(reg.ClientID), nil
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	TokenType        string `json:"token_type"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func ExchangeMCPOAuthCode(
	ctx context.Context,
	client *http.Client,
	meta MCPOAuthMetadata,
	clientID, clientSecret, code, redirectURI, codeVerifier string,
) (MCPOAuthTokenRecord, error) {
	if err := validateMCPOAuthMetadata(&meta); err != nil {
		return MCPOAuthTokenRecord{}, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {strings.TrimSpace(code)},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {codeVerifier},
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	tok, err := postOAuthTokenForm(ctx, client, meta.TokenEndpoint, form)
	if err != nil {
		return MCPOAuthTokenRecord{}, err
	}
	rec := MCPOAuthTokenRecord{
		AccessToken:           tok.AccessToken,
		TokenType:             cmp.Or(strings.TrimSpace(tok.TokenType), "Bearer"),
		RefreshToken:          tok.RefreshToken,
		Scope:                 tok.Scope,
		TokenEndpoint:         meta.TokenEndpoint,
		AuthorizationEndpoint: meta.AuthorizationEndpoint,
		RevocationEndpoint:    meta.RevocationEndpoint,
		ClientID:              clientID,
	}
	if tok.ExpiresIn > 0 {
		rec.ExpiresAt = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	return rec, nil
}

func RefreshMCPOAuthToken(
	ctx context.Context,
	client *http.Client,
	rec MCPOAuthTokenRecord,
	clientID, clientSecret string,
) (MCPOAuthTokenRecord, error) {
	if strings.TrimSpace(rec.RefreshToken) == "" {
		return MCPOAuthTokenRecord{}, fmt.Errorf("no refresh token available")
	}
	if strings.TrimSpace(rec.TokenEndpoint) == "" {
		return MCPOAuthTokenRecord{}, fmt.Errorf("no OAuth token endpoint recorded")
	}
	tokenEndpoint, err := ValidateMCPOAuthURL(rec.TokenEndpoint)
	if err != nil {
		return MCPOAuthTokenRecord{}, fmt.Errorf("invalid token_endpoint: %w", err)
	}
	effectiveClientID := cmp.Or(strings.TrimSpace(clientID), strings.TrimSpace(rec.ClientID))
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rec.RefreshToken},
	}
	if effectiveClientID != "" {
		form.Set("client_id", effectiveClientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	tok, err := postOAuthTokenForm(ctx, client, tokenEndpoint, form)
	if err != nil {
		return MCPOAuthTokenRecord{}, err
	}
	updated := rec
	updated.TokenEndpoint = tokenEndpoint
	updated.AccessToken = tok.AccessToken
	updated.TokenType = cmp.Or(strings.TrimSpace(tok.TokenType), rec.TokenType, "Bearer")
	if strings.TrimSpace(tok.RefreshToken) != "" {
		updated.RefreshToken = tok.RefreshToken
	}
	if strings.TrimSpace(tok.Scope) != "" {
		updated.Scope = tok.Scope
	}
	if tok.ExpiresIn > 0 {
		updated.ExpiresAt = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	} else {
		updated.ExpiresAt = time.Time{}
	}
	return updated, nil
}

func RevokeMCPOAuthToken(ctx context.Context, client *http.Client, rec MCPOAuthTokenRecord, clientID, clientSecret string) error {
	if strings.TrimSpace(rec.RevocationEndpoint) == "" {
		return nil
	}
	revocationEndpoint, err := ValidateMCPOAuthURL(rec.RevocationEndpoint)
	if err != nil {
		return fmt.Errorf("invalid revocation_endpoint: %w", err)
	}
	token := cmp.Or(strings.TrimSpace(rec.RefreshToken), strings.TrimSpace(rec.AccessToken))
	if token == "" {
		return nil
	}
	if client == nil {
		client = newDefaultOAuthHTTPClient()
	}
	form := url.Values{"token": {token}}
	if effectiveClientID := cmp.Or(strings.TrimSpace(clientID), strings.TrimSpace(rec.ClientID)); effectiveClientID != "" {
		form.Set("client_id", effectiveClientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	reqCtx, cancel := context.WithTimeout(ctx, mcpOAuthHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, revocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.Body.Close()
}

func (s *Store) ResolveMCPOAuthClientSecret(ctx context.Context, oauth *domain.MCPOAuthConfig) (string, error) {
	if oauth == nil || oauth.ClientSecret == nil {
		return "", nil
	}
	vars, resErr := materializeVars(ctx, "oauth", []domain.MCPServerVariable{*oauth.ClientSecret}, s)
	if resErr != nil {
		return "", resErr.Err
	}
	return vars[oauth.ClientSecret.Name], nil
}

func resolveMCPOAuthHeader(
	ctx context.Context,
	serverName string,
	tr domain.MCPServerTransport,
	store *Store,
) (string, *MCPServerResolutionError) {
	if store == nil {
		return "", &MCPServerResolutionError{
			Server:   serverName,
			Variable: "OAuth",
			Err:      fmt.Errorf("secret store is unavailable for OAuth token"),
		}
	}
	rec, ok, err := store.LoadMCPOAuthToken(serverName, tr.URL)
	if err != nil {
		return "", &MCPServerResolutionError{
			Server:   serverName,
			Variable: "OAuth",
			Err:      err,
		}
	}
	if !ok || strings.TrimSpace(rec.AccessToken) == "" {
		return "", &MCPServerResolutionError{
			Server:   serverName,
			Variable: "OAuth",
			Err:      fmt.Errorf("OAuth login required (run 'xocode mcp auth login %s' or '/mcp')", serverName),
		}
	}
	now := time.Now().UTC()
	needsRefresh := !rec.ExpiresAt.IsZero() && now.Add(mcpOAuthRefreshSkew).After(rec.ExpiresAt)
	if needsRefresh {
		if strings.TrimSpace(rec.RefreshToken) == "" {
			if now.After(rec.ExpiresAt) {
				return "", &MCPServerResolutionError{
					Server:   serverName,
					Variable: "OAuth",
					Err:      fmt.Errorf("OAuth token expired (run 'xocode mcp auth login %s' or '/mcp')", serverName),
				}
			}
		} else {
			lock := store.oauthLock(MCPOAuthTokenRef(serverName, tr.URL))
			lock.Lock()
			defer lock.Unlock()

			latest, latestOK, latestErr := store.LoadMCPOAuthToken(serverName, tr.URL)
			if latestErr != nil {
				return "", &MCPServerResolutionError{
					Server:   serverName,
					Variable: "OAuth",
					Err:      latestErr,
				}
			}
			if !latestOK || strings.TrimSpace(latest.AccessToken) == "" {
				return "", &MCPServerResolutionError{
					Server:   serverName,
					Variable: "OAuth",
					Err:      fmt.Errorf("OAuth login required (run 'xocode mcp auth login %s' or '/mcp')", serverName),
				}
			}
			rec = latest
			now = time.Now().UTC()
			if !rec.ExpiresAt.IsZero() && now.Add(mcpOAuthRefreshSkew).After(rec.ExpiresAt) {
				if strings.TrimSpace(rec.RefreshToken) == "" {
					if now.After(rec.ExpiresAt) {
						return "", &MCPServerResolutionError{
							Server:   serverName,
							Variable: "OAuth",
							Err:      fmt.Errorf("OAuth token expired (run 'xocode mcp auth login %s' or '/mcp')", serverName),
						}
					}
				} else {
					clientSecret, secErr := store.ResolveMCPOAuthClientSecret(ctx, tr.OAuth)
					if secErr != nil {
						return "", &MCPServerResolutionError{
							Server:   serverName,
							Variable: "OAuth",
							Err:      fmt.Errorf("resolve OAuth client secret: %w", secErr),
						}
					}
					refreshed, refreshErr := RefreshMCPOAuthToken(ctx, store.oauthHTTPClient(), rec, tr.OAuth.ClientID, clientSecret)
					if refreshErr != nil {
						return "", &MCPServerResolutionError{
							Server:   serverName,
							Variable: "OAuth",
							Err:      fmt.Errorf("refresh OAuth token: %w", refreshErr),
						}
					}
					if saveErr := store.SaveMCPOAuthToken(serverName, tr.URL, refreshed); saveErr != nil {
						return "", &MCPServerResolutionError{
							Server:   serverName,
							Variable: "OAuth",
							Err:      fmt.Errorf("save refreshed OAuth token: %w", saveErr),
						}
					}
					rec = refreshed
				}
			}
		}
	}
	tokenType := cmp.Or(strings.TrimSpace(rec.TokenType), "Bearer")
	return tokenType + " " + rec.AccessToken, nil
}

func hasAuthorizationHeader(headers map[string]string) bool {
	for k := range headers {
		if strings.EqualFold(k, "Authorization") {
			return true
		}
	}
	return false
}

func fetchOAuthJSON(ctx context.Context, client *http.Client, endpoint string, out any) error {
	reqCtx, cancel := context.WithTimeout(ctx, mcpOAuthHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func postOAuthTokenForm(ctx context.Context, client *http.Client, endpoint string, form url.Values) (oauthTokenResponse, error) {
	if client == nil {
		client = newDefaultOAuthHTTPClient()
	}
	reqCtx, cancel := context.WithTimeout(ctx, mcpOAuthHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthTokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return oauthTokenResponse{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return oauthTokenResponse{}, err
	}
	var parsed oauthTokenResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return oauthTokenResponse{}, fmt.Errorf("OAuth token endpoint returned HTTP %d", resp.StatusCode)
		}
		return oauthTokenResponse{}, fmt.Errorf("parse OAuth token response: %w", err)
	}
	if parsed.Error != "" {
		if parsed.ErrorDescription != "" {
			return oauthTokenResponse{}, fmt.Errorf("OAuth error %s: %s", parsed.Error, parsed.ErrorDescription)
		}
		return oauthTokenResponse{}, errors.New("OAuth error: " + parsed.Error)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oauthTokenResponse{}, fmt.Errorf("OAuth token endpoint returned HTTP %d", resp.StatusCode)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return oauthTokenResponse{}, fmt.Errorf("OAuth token response missing access_token")
	}
	return parsed, nil
}
