package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	oauthRefreshSkew      = 60 * time.Second
	oauthCallbackTimeout  = 5 * time.Minute
	oauthDiscoveryTimeout = 15 * time.Second
	oauthCallbackPath     = "/oauth/callback"
)

type OAuthRecord struct {
	ServerURL    string        `json:"serverUrl"`
	AuthURL      string        `json:"authUrl,omitempty"`
	TokenURL     string        `json:"tokenUrl,omitempty"`
	ClientID     string        `json:"clientId,omitempty"`
	ClientSecret string        `json:"clientSecret,omitempty"`
	Scopes       []string      `json:"scopes,omitempty"`
	Token        *oauth2.Token `json:"token,omitempty"`
	UpdatedAt    time.Time     `json:"updatedAt"`
}

type OAuthLoginStart struct {
	AuthURL     string
	CallbackURL string
	State       string
	Done        <-chan OAuthLoginOutcome
}

type OAuthLoginOutcome struct {
	Status domain.MCPOAuthStatus
	Err    error
}

type OAuthBroker struct {
	store       *secrets.Store
	httpClient  *http.Client
	clock       func() time.Time
	openBrowser func(string) error

	mu          sync.Mutex
	serverLocks map[string]*sync.Mutex
	pending     map[string]context.CancelFunc
	lastErrors  map[string]string
}

func NewOAuthBroker(store *secrets.Store, httpClient *http.Client, clock func() time.Time) *OAuthBroker {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if clock == nil {
		clock = time.Now
	}
	return &OAuthBroker{
		store:       store,
		httpClient:  httpClient,
		clock:       clock,
		openBrowser: openSystemBrowser,
		serverLocks: map[string]*sync.Mutex{},
		pending:     map[string]context.CancelFunc{},
		lastErrors:  map[string]string{},
	}
}

func (b *OAuthBroker) now() time.Time {
	if b.clock != nil {
		return b.clock()
	}
	return time.Now()
}

func (b *OAuthBroker) lockFor(key string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.serverLocks[key]
	if !ok {
		m = &sync.Mutex{}
		b.serverLocks[key] = m
	}
	return m
}

func (b *OAuthBroker) setLastError(key, msg string) {
	b.mu.Lock()
	if msg == "" {
		delete(b.lastErrors, key)
	} else {
		b.lastErrors[key] = msg
	}
	b.mu.Unlock()
}

func (b *OAuthBroker) lastError(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastErrors[key]
}

func (b *OAuthBroker) Close() {
	b.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(b.pending))
	for _, cancel := range b.pending {
		cancels = append(cancels, cancel)
	}
	clear(b.pending)
	b.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (b *OAuthBroker) loadRecord(key string) (*OAuthRecord, bool, error) {
	if b.store == nil {
		return nil, false, fmt.Errorf("secret store is unavailable")
	}
	raw, ok, err := b.store.GetOAuthRecord(key)
	if err != nil || !ok {
		return nil, ok, err
	}
	var rec OAuthRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, fmt.Errorf("decode oauth record: %w", err)
	}
	return &rec, true, nil
}

func (b *OAuthBroker) saveRecord(key string, rec *OAuthRecord) error {
	if b.store == nil {
		return fmt.Errorf("secret store is unavailable")
	}
	rec.UpdatedAt = b.now().UTC()
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode oauth record: %w", err)
	}
	return b.store.PutOAuthRecord(key, raw)
}

func (b *OAuthBroker) Status(key string, cfg *domain.MCPOAuthConfig) domain.MCPOAuthStatus {
	configured := cfg != nil
	rec, ok, err := b.loadRecord(key)
	if err != nil {
		if !configured {
			return domain.MCPOAuthStatus{Configured: false, State: domain.MCPOAuthStateNone}
		}
		return domain.MCPOAuthStatus{Configured: true, State: domain.MCPOAuthStateError, Error: err.Error()}
	}
	if !ok || rec.Token == nil || rec.Token.AccessToken == "" {
		if !configured {
			return domain.MCPOAuthStatus{Configured: false, State: domain.MCPOAuthStateNone}
		}
		st := domain.MCPOAuthStatus{
			Configured: true,
			State:      domain.MCPOAuthStateRequired,
			ClientID:   cfg.ClientID,
			Error:      b.lastError(key),
		}
		if st.Error != "" {
			st.State = domain.MCPOAuthStateError
		}
		return st
	}
	clientID := rec.ClientID
	if clientID == "" && cfg != nil {
		clientID = cfg.ClientID
	}
	status := domain.MCPOAuthStatus{
		Configured:      true,
		State:           domain.MCPOAuthStateConnected,
		ClientID:        clientID,
		HasRefreshToken: rec.Token.RefreshToken != "",
		Error:           b.lastError(key),
	}
	if !rec.Token.Expiry.IsZero() {
		exp := rec.Token.Expiry.UTC()
		status.ExpiresAt = &exp
		if !rec.Token.Expiry.After(b.now()) {
			status.State = domain.MCPOAuthStateExpired
		}
	}
	if status.Error != "" && status.State != domain.MCPOAuthStateConnected {
		status.State = domain.MCPOAuthStateError
	}
	return status
}

func (b *OAuthBroker) Logout(key string) error {
	smu := b.lockFor(key)
	smu.Lock()
	defer smu.Unlock()
	b.setLastError(key, "")
	if b.store == nil {
		return nil
	}
	return b.store.DeleteOAuthRecord(key)
}

func (b *OAuthBroker) AccessToken(ctx context.Context, key string, srv domain.ResolvedMCPServer, forceRefresh bool) (string, error) {
	smu := b.lockFor(key)
	smu.Lock()
	defer smu.Unlock()

	rec, ok, err := b.loadRecord(key)
	if err != nil {
		b.setLastError(key, err.Error())
		return "", err
	}
	if !ok || rec.Token == nil || rec.Token.AccessToken == "" {
		msg := fmt.Sprintf("OAuth sign-in required for MCP server %q (run `xocode mcp servers login %s`)", srv.Name, srv.Name)
		b.setLastError(key, msg)
		return "", errors.New(msg)
	}

	now := b.now()
	expired := !rec.Token.Expiry.IsZero() && !rec.Token.Expiry.After(now.Add(oauthRefreshSkew))
	if !forceRefresh && !expired {
		b.setLastError(key, "")
		return rec.Token.AccessToken, nil
	}

	if rec.Token.RefreshToken == "" {
		msg := fmt.Sprintf("OAuth token for MCP server %q expired and no refresh token is available; sign in again", srv.Name)
		b.setLastError(key, msg)
		return "", errors.New(msg)
	}

	clientID := rec.ClientID
	clientSecret := rec.ClientSecret
	if srv.OAuth != nil {
		if strings.TrimSpace(srv.OAuth.ClientID) != "" {
			clientID = strings.TrimSpace(srv.OAuth.ClientID)
		}
		if srv.OAuthClientSecret != "" {
			clientSecret = srv.OAuthClientSecret
		}
	}
	tokenURL := rec.TokenURL
	if tokenURL == "" {
		meta, discErr := b.discoverMetadata(ctx, srv.URL)
		if discErr != nil {
			b.setLastError(key, discErr.Error())
			return "", fmt.Errorf("OAuth token refresh discovery for %q: %w", srv.Name, discErr)
		}
		tokenURL = meta.TokenEndpoint
		rec.TokenURL = tokenURL
		rec.AuthURL = meta.AuthorizationEndpoint
	}

	oauthCfg := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:  rec.AuthURL,
			TokenURL: tokenURL,
		},
		Scopes: rec.Scopes,
	}
	refreshCtx := context.WithValue(ctx, oauth2.HTTPClient, b.httpClient)
	seed := *rec.Token
	seed.AccessToken = ""
	seed.Expiry = time.Unix(1, 0)
	refreshed, err := oauthCfg.TokenSource(refreshCtx, &seed).Token()
	if err != nil {
		msg := fmt.Sprintf("OAuth token refresh failed for %q: %v", srv.Name, err)
		b.setLastError(key, msg)
		return "", errors.New(msg)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = rec.Token.RefreshToken
	}
	rec.Token = refreshed
	if err := b.saveRecord(key, rec); err != nil {
		b.setLastError(key, err.Error())
		return "", err
	}
	b.setLastError(key, "")
	return refreshed.AccessToken, nil
}

type oauthAuthServerMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	ScopesSupported       []string `json:"scopes_supported"`
}

type oauthProtectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

func (b *OAuthBroker) discoverMetadata(ctx context.Context, serverURL string) (oauthAuthServerMetadata, error) {
	discCtx, cancel := context.WithTimeout(ctx, oauthDiscoveryTimeout)
	defer cancel()

	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return oauthAuthServerMetadata{}, fmt.Errorf("invalid MCP server URL %q", serverURL)
	}
	origin := parsed.Scheme + "://" + parsed.Host

	authServerBase := origin
	var resourceScopes []string
	prCandidates := []string{
		origin + "/.well-known/oauth-protected-resource" + strings.TrimRight(parsed.Path, "/"),
		origin + "/.well-known/oauth-protected-resource",
	}
	for _, candidate := range prCandidates {
		var pr oauthProtectedResourceMetadata
		if b.fetchJSON(discCtx, candidate, &pr) == nil && len(pr.AuthorizationServers) > 0 {
			authServerBase = strings.TrimRight(pr.AuthorizationServers[0], "/")
			resourceScopes = pr.ScopesSupported
			break
		}
	}

	asCandidates := []string{
		authServerBase + "/.well-known/oauth-authorization-server",
		authServerBase + "/.well-known/openid-configuration",
	}
	if authServerBase != origin {
		asCandidates = append(asCandidates,
			origin+"/.well-known/oauth-authorization-server",
			origin+"/.well-known/openid-configuration",
		)
	}
	var lastErr error
	for _, candidate := range asCandidates {
		var meta oauthAuthServerMetadata
		if err := b.fetchJSON(discCtx, candidate, &meta); err == nil && meta.AuthorizationEndpoint != "" && meta.TokenEndpoint != "" {
			if len(meta.ScopesSupported) == 0 && len(resourceScopes) > 0 {
				meta.ScopesSupported = resourceScopes
			}
			return meta, nil
		} else if err != nil {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("authorization_endpoint and token_endpoint not found")
	}
	return oauthAuthServerMetadata{}, fmt.Errorf("discover OAuth metadata for %s: %w", serverURL, lastErr)
}

func (b *OAuthBroker) fetchJSON(ctx context.Context, endpoint string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(target)
}

func (b *OAuthBroker) registerDynamicClient(ctx context.Context, regEndpoint, redirectURI string) (string, string, error) {
	payload := map[string]any{
		"client_name":                "xocode",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regEndpoint, bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("dynamic client registration: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("dynamic client registration failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var regResp struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(raw, &regResp); err != nil || strings.TrimSpace(regResp.ClientID) == "" {
		return "", "", fmt.Errorf("dynamic client registration returned no client_id")
	}
	return strings.TrimSpace(regResp.ClientID), regResp.ClientSecret, nil
}

func (b *OAuthBroker) StartLogin(ctx context.Context, key string, srv domain.ResolvedMCPServer, noBrowser bool) (*OAuthLoginStart, error) {
	if srv.Type != "http" || strings.TrimSpace(srv.URL) == "" {
		return nil, fmt.Errorf("OAuth login requires an HTTP MCP server URL")
	}
	meta, err := b.discoverMetadata(ctx, srv.URL)
	if err != nil {
		return nil, err
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start OAuth loopback callback listener: %w", err)
	}
	callbackURL := "http://" + listener.Addr().String() + oauthCallbackPath

	clientID := ""
	clientSecret := ""
	if srv.OAuth != nil && strings.TrimSpace(srv.OAuth.ClientID) != "" {
		clientID = strings.TrimSpace(srv.OAuth.ClientID)
		clientSecret = srv.OAuthClientSecret
	} else {
		if existing, ok, _ := b.loadRecord(key); ok && existing.ClientID != "" && existing.TokenURL == meta.TokenEndpoint {
			clientID = existing.ClientID
			clientSecret = existing.ClientSecret
		}
		if clientID == "" {
			if meta.RegistrationEndpoint == "" {
				_ = listener.Close()
				return nil, fmt.Errorf("server does not advertise dynamic client registration; configure oauth.client_id")
			}
			clientID, clientSecret, err = b.registerDynamicClient(ctx, meta.RegistrationEndpoint, callbackURL)
			if err != nil {
				_ = listener.Close()
				return nil, err
			}
		}
	}

	oauthCfg := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  callbackURL,
		Endpoint: oauth2.Endpoint{
			AuthURL:  meta.AuthorizationEndpoint,
			TokenURL: meta.TokenEndpoint,
		},
		Scopes: meta.ScopesSupported,
	}

	verifier := oauth2.GenerateVerifier()
	state := rand.Text()
	authURL := oauthCfg.AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
	)

	flowCtx, flowCancel := context.WithTimeout(context.Background(), oauthCallbackTimeout)
	b.mu.Lock()
	if prev, exists := b.pending[key]; exists {
		prev()
	}
	b.pending[key] = flowCancel
	b.mu.Unlock()

	done := make(chan OAuthLoginOutcome, 1)
	codeCh := make(chan struct {
		code string
		err  error
	}, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(oauthCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errParam := q.Get("error"); errParam != "" {
			desc := q.Get("error_description")
			msg := errParam
			if desc != "" {
				msg += ": " + desc
			}
			http.Error(w, "OAuth authorization failed: "+msg, http.StatusBadRequest)
			select {
			case codeCh <- struct {
				code string
				err  error
			}{err: fmt.Errorf("authorization server returned error: %s", msg)}:
			default:
			}
			return
		}
		if q.Get("state") != state {
			http.Error(w, "invalid OAuth state", http.StatusBadRequest)
			select {
			case codeCh <- struct {
				code string
				err  error
			}{err: fmt.Errorf("OAuth callback state mismatch")}:
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "missing authorization code", http.StatusBadRequest)
			select {
			case codeCh <- struct {
				code string
				err  error
			}{err: fmt.Errorf("OAuth callback missing code")}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h2>xocode OAuth sign-in complete</h2><p>You can close this window and return to xocode.</p></body></html>")
		select {
		case codeCh <- struct {
			code string
			err  error
		}{code: code}:
		default:
		}
	})

	cbServer := &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}
	go func() { _ = cbServer.Serve(listener) }()

	if !noBrowser && b.openBrowser != nil {
		_ = b.openBrowser(authURL)
	}

	go func() {
		defer func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = cbServer.Shutdown(shutCtx)
			shutCancel()
			flowCancel()
			b.mu.Lock()
			delete(b.pending, key)
			b.mu.Unlock()
			close(done)
		}()

		select {
		case <-flowCtx.Done():
			err := fmt.Errorf("OAuth login timed out or was cancelled")
			b.setLastError(key, err.Error())
			done <- OAuthLoginOutcome{Status: b.Status(key, srv.OAuth), Err: err}
			return
		case res := <-codeCh:
			if res.err != nil {
				b.setLastError(key, res.err.Error())
				done <- OAuthLoginOutcome{Status: b.Status(key, srv.OAuth), Err: res.err}
				return
			}
			exchCtx := context.WithValue(flowCtx, oauth2.HTTPClient, b.httpClient)
			tok, err := oauthCfg.Exchange(exchCtx, res.code, oauth2.VerifierOption(verifier))
			if err != nil {
				b.setLastError(key, err.Error())
				done <- OAuthLoginOutcome{Status: b.Status(key, srv.OAuth), Err: fmt.Errorf("OAuth token exchange: %w", err)}
				return
			}
			rec := &OAuthRecord{
				ServerURL:    srv.URL,
				AuthURL:      meta.AuthorizationEndpoint,
				TokenURL:     meta.TokenEndpoint,
				ClientID:     clientID,
				ClientSecret: clientSecret,
				Scopes:       meta.ScopesSupported,
				Token:        tok,
			}
			smu := b.lockFor(key)
			smu.Lock()
			saveErr := b.saveRecord(key, rec)
			smu.Unlock()
			if saveErr != nil {
				b.setLastError(key, saveErr.Error())
				done <- OAuthLoginOutcome{Status: b.Status(key, srv.OAuth), Err: saveErr}
				return
			}
			b.setLastError(key, "")
			done <- OAuthLoginOutcome{Status: b.Status(key, srv.OAuth)}
		}
	}()

	return &OAuthLoginStart{
		AuthURL:     authURL,
		CallbackURL: callbackURL,
		State:       state,
		Done:        done,
	}, nil
}

func openSystemBrowser(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	return cmd.Start()
}
