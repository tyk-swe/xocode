package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestACPAuthHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_AUTH_HELPER") != "1" {
		return
	}
	scenario := os.Getenv("ACP_AUTH_SCENARIO")
	runFakeACPAuthServer(scenario)
	os.Exit(0)
}

func runFakeACPAuthServer(scenario string) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)

	sendResult := func(id any, result any) {
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  result,
		})
	}
	sendErr := func(id any, code int, msg string) {
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"error": map[string]any{
				"code":    code,
				"message": msg,
			},
		})
	}

	authenticated := scenario == "already_authed"

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		switch req.Method {
		case MethodInitialize:
			if scenario == "v2_auth_login" {
				sendResult(req.ID, map[string]any{
					"protocolVersion": 2,
					"info":            map[string]any{"name": "fake-v2-auth-acp", "version": "2.0.0"},
					"authMethods": []map[string]any{
						{"id": "oauth-browser", "name": "Browser OAuth", "type": "oauth"},
					},
					"capabilities": map[string]any{
						"session": map[string]any{},
					},
				})
				continue
			}
			sendResult(req.ID, map[string]any{
				"protocolVersion": 1,
				"agentInfo":       map[string]any{"name": "fake-auth-acp", "version": "1.0.0"},
				"authMethods": []map[string]any{
					{"id": "oauth-browser", "name": "Browser OAuth", "type": "oauth", "description": "Sign in via browser"},
					{"id": "api-token", "name": "API Token", "type": "env_var", "description": "Use API token"},
				},
				"agentCapabilities": map[string]any{
					"loadSession": true,
				},
			})
		case MethodAuthenticate:
			if scenario == "login_fallback" || scenario == "v2_auth_login" {
				sendErr(req.ID, ErrCodeMethodNotFound, "method not found")
				continue
			}
			var p AuthenticateRequest
			_ = json.Unmarshal(req.Params, &p)
			if p.MethodID == "bad-method" {
				sendErr(req.ID, -32000, "invalid auth method")
				continue
			}
			authenticated = true
			sendResult(req.ID, map[string]any{
				"methodId": p.MethodID,
				"message":  "authenticated via " + p.MethodID,
			})
		case MethodAuthLogin:
			var p AuthenticateRequest
			_ = json.Unmarshal(req.Params, &p)
			authenticated = true
			sendResult(req.ID, map[string]any{
				"url":      "https://auth.example.com/device",
				"userCode": "ABCD-1234",
				"message":  "device auth ready",
			})
		case MethodAuthLogout:
			if scenario == "logout_fallback" {
				sendErr(req.ID, ErrCodeMethodNotFound, "method not found")
				continue
			}
			authenticated = false
			sendResult(req.ID, map[string]any{})
		case MethodLogoutV1:
			authenticated = false
			sendResult(req.ID, map[string]any{})
		case MethodSessionNew:
			if !authenticated {
				sendErr(req.ID, -32000, "authentication required")
				continue
			}
			sendResult(req.ID, map[string]any{
				"sessionId": "sess-authed-1",
			})
		default:
			sendErr(req.ID, ErrCodeMethodNotFound, fmt.Sprintf("unknown method %s", req.Method))
		}
	}
}

func newAuthTestAdapter(t *testing.T, scenario string) *Adapter {
	t.Helper()
	return NewAdapter(Config{
		InstanceID:  "fake-auth",
		DisplayName: "Fake Auth ACP",
		Command:     os.Args[0],
		Args:        []string{"-test.run=^TestACPAuthHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_ACP_AUTH_HELPER": "1",
			"ACP_AUTH_SCENARIO":       scenario,
		},
	})
}

func TestACPAdapterProbeReportsAuthRequiredAndMethods(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newAuthTestAdapter(t, "needs_auth")
	probe := adapter.Probe(ctx)
	if !probe.Installed {
		t.Fatalf("expected Installed=true, got %+v", probe)
	}
	if probe.Available {
		t.Fatalf("expected Available=false when unauthenticated, got %+v", probe)
	}
	if !probe.AuthRequired {
		t.Fatalf("expected AuthRequired=true, got %+v", probe)
	}
	if len(probe.AuthMethods) != 2 || probe.AuthMethods[0].ID != "oauth-browser" {
		t.Fatalf("expected 2 advertised auth methods, got %+v", probe.AuthMethods)
	}
}

func TestACPAdapterDiscoverAuthenticateAndLogout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := newAuthTestAdapter(t, "needs_auth")
	methods, err := adapter.DiscoverAuthMethods(ctx)
	if err != nil {
		t.Fatalf("DiscoverAuthMethods: %v", err)
	}
	if len(methods) != 2 || methods[0].ID != "oauth-browser" || methods[1].ID != "api-token" {
		t.Fatalf("unexpected methods: %+v", methods)
	}

	res, err := adapter.Authenticate(ctx, "oauth-browser")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if res.MethodID != "oauth-browser" {
		t.Fatalf("unexpected AuthResult: %+v", res)
	}

	if err := adapter.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
}

func TestACPAdapterAuthenticateAndLogoutFallbacks(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// authenticate returns -32601 -> falls back to auth/login.
	loginFallback := newAuthTestAdapter(t, "login_fallback")
	res, err := loginFallback.Authenticate(ctx, "oauth-browser")
	if err != nil {
		t.Fatalf("Authenticate fallback to auth/login: %v", err)
	}
	if res.URL != "https://auth.example.com/device" || res.UserCode != "ABCD-1234" {
		t.Fatalf("expected device auth URL/code from auth/login fallback, got %+v", res)
	}

	// auth/logout returns -32601 -> falls back to logout.
	logoutFallback := newAuthTestAdapter(t, "logout_fallback")
	if err := logoutFallback.Logout(ctx); err != nil {
		t.Fatalf("Logout fallback to v1 logout: %v", err)
	}
}

func TestACPAdapterV2HandshakeUsesAuthLoginWithSavedAuthMethod(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter := NewAdapter(Config{
		InstanceID:  "fake-v2-auth",
		DisplayName: "Fake V2 Auth ACP",
		Command:     os.Args[0],
		Args:        []string{"-test.run=^TestACPAuthHelperProcess$"},
		AuthMethod:  "oauth-browser",
		Env: map[string]string{
			"GO_WANT_ACP_AUTH_HELPER": "1",
			"ACP_AUTH_SCENARIO":       "v2_auth_login",
		},
	})

	probe := adapter.Probe(ctx)
	if !probe.Available || probe.AuthRequired {
		t.Fatalf("expected v2 Probe with saved AuthMethod to succeed via auth/login, got %+v", probe)
	}
}
