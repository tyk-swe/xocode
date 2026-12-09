package secrets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	automationVaultID = "automation0000000000000000"
	providerTokenID   = "providertoken0000000000000"
	connectToken      = "connect-token-for-tests"
)

type connectFixture struct {
	credential atomic.Pointer[string]
}

func (f *connectFixture) vaults() map[string]connectFixtureVault {
	return map[string]connectFixtureVault{
		automationVaultID: {name: "Automation", items: map[string]map[string]any{
			providerTokenID: {
				"title": "provider-token",
				"fields": []map[string]any{
					{"id": "credential", "type": "CONCEALED", "label": "credential", "value": *f.credential.Load()},
				},
			},
			"staginglogin00000000000000": {
				"title":    "Staging Login",
				"sections": []map[string]any{{"id": "db", "label": "Database"}, {"id": "web", "label": "Website"}},
				"fields": []map[string]any{
					{"id": "username", "type": "STRING", "purpose": "USERNAME", "label": "username", "value": "deploy"},
					{"id": "dbpassword", "type": "CONCEALED", "label": "password", "value": "db-pass", "section": map[string]any{"id": "db"}},
					{"id": "webpassword", "type": "CONCEALED", "label": "password", "value": "web-pass", "section": map[string]any{"id": "web"}},
				},
			},
		}},
		"personal000000000000000000": {name: "Personal", items: map[string]map[string]any{
			"personaltoken0000000000000": {
				"title":  "provider-token",
				"fields": []map[string]any{{"id": "credential", "type": "CONCEALED", "label": "credential", "value": "personal-token"}},
			},
		}},
	}
}

type connectFixtureVault struct {
	name  string
	items map[string]map[string]any
}

func connectAt(host, token string) OnePassword {
	env := map[string]string{"OP_CONNECT_HOST": host, "OP_CONNECT_TOKEN": token}
	return NewOnePassword(func(key string) string { return env[key] })
}

func serveConnect(t *testing.T, credential string) (*connectFixture, string) {
	t.Helper()
	fixture := &connectFixture{}
	fixture.credential.Store(&credential)
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	authorized := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+connectToken {
				reply(w, http.StatusUnauthorized, map[string]any{"status": 401, "message": "Invalid token signature"})
				return
			}
			next(w, r)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/vaults", authorized(func(w http.ResponseWriter, _ *http.Request) {
		vaults := []map[string]any{}
		for id, vault := range fixture.vaults() {
			vaults = append(vaults, map[string]any{"id": id, "name": vault.name, "type": "USER_CREATED"})
		}
		reply(w, http.StatusOK, vaults)
	}))
	mux.HandleFunc("GET /v1/vaults/{vault}/items", authorized(func(w http.ResponseWriter, r *http.Request) {
		vault, ok := fixture.vaults()[r.PathValue("vault")]
		if !ok {
			reply(w, http.StatusNotFound, map[string]any{"status": 404, "message": "vault not found"})
			return
		}
		items := []map[string]any{}
		for id, item := range vault.items {
			items = append(items, map[string]any{"id": id, "title": item["title"], "vault": map[string]any{"id": r.PathValue("vault")}, "category": "API_CREDENTIAL"})
		}
		reply(w, http.StatusOK, items)
	}))
	mux.HandleFunc("GET /v1/vaults/{vault}/items/{item}", authorized(func(w http.ResponseWriter, r *http.Request) {
		item, ok := fixture.vaults()[r.PathValue("vault")].items[r.PathValue("item")]
		if !ok {
			reply(w, http.StatusNotFound, map[string]any{"status": 404, "message": "item not found"})
			return
		}
		reply(w, http.StatusOK, map[string]any{
			"id": r.PathValue("item"), "title": item["title"], "vault": map[string]any{"id": r.PathValue("vault")},
			"category": "API_CREDENTIAL", "sections": item["sections"], "fields": item["fields"],
		})
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return fixture, server.URL
}

func TestOnePasswordConnectReadsTheFieldAReferenceNames(t *testing.T) {
	t.Parallel()
	_, host := serveConnect(t, "automation-token")
	st, err := New(t.TempDir(), connectAt(host, connectToken))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for ref, want := range map[domain.SecretRef]string{
		"op://Automation/provider-token/credential":                         "automation-token",
		"op://automation/PROVIDER-TOKEN/Credential":                         "automation-token",
		"op://Personal/provider-token/credential":                           "personal-token",
		"op://" + automationVaultID + "/" + providerTokenID + "/credential": "automation-token",
		"op://Automation/Staging Login/username":                            "deploy",
		"op://Automation/Staging Login/Database/password":                   "db-pass",
		"op://Automation/Staging Login/web/password":                        "web-pass",
		"op://Automation/staginglogin00000000000000/Website/webpassword":    "web-pass",
	} {
		if got, found, err := st.Get(context.Background(), ref); err != nil || !found || got != want {
			t.Errorf("Get(%s) = %q found=%v err=%v, want %q", ref, got, found, err, want)
		}
	}
	for ref, reason := range map[domain.SecretRef]string{
		"op://Automation/Staging Login/password":    "2 fields are named",
		"op://Automation/missing/credential":        `no item named "missing"`,
		"op://Automation/provider-token/Database/x": `no section named "Database"`,
		"op://Automation/provider-token":            "must be a 1Password reference",
	} {
		if got, found, err := st.Get(context.Background(), ref); err == nil || found || got != "" || !strings.Contains(err.Error(), reason) {
			t.Errorf("Get(%s) = %q found=%v err=%v, want an error saying %q", ref, got, found, err, reason)
		}
	}
	if _, err := st.Put(context.Background(), "op://Automation/provider-token/credential hunter2:pasted-too"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a malformed reference must be refused without repeating the answer, got %v", err)
	}

	unauthorized, err := New(t.TempDir(), connectAt(host, "revoked"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, _, err := unauthorized.Get(context.Background(), "op://Automation/provider-token/credential"); err == nil || !strings.Contains(err.Error(), "Invalid token signature") {
		t.Fatalf("a rejected Connect token must surface Connect's reason, got %v", err)
	}
}

func TestOnePasswordReferencesAreReadWhenNeededAndNeverCopiedIntoTheHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, host := serveConnect(t, "first-token")
	home := t.TempDir()
	st, err := New(home, connectAt(host, connectToken))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const reference = "op://Automation/provider-token/credential"
	ref, err := st.Put(ctx, reference)
	if err != nil || ref != reference {
		t.Fatalf("Put(%s) = %q, %v, want the reference itself", reference, ref, err)
	}
	if _, err := st.Put(ctx, "op://Automation/missing/credential"); err == nil {
		t.Fatal("Put accepted a reference 1Password cannot read")
	}
	assertNoFileHolds(t, home, "first-token")

	rotated := "second-token"
	fixture.credential.Store(&rotated)
	if value, found, err := st.Get(ctx, ref); err != nil || !found || value != rotated {
		t.Fatalf("Get after the 1Password item changed = %q found=%v err=%v, want %q", value, found, err, rotated)
	}
	resolved := ResolveAgentTools(ctx, config.Config{MCPServers: map[string]domain.MCPServerConfig{
		"deploy": {Enabled: true, Transport: domain.MCPServerTransport{
			Type:    "http",
			URL:     "https://example.test/mcp",
			Headers: []domain.MCPServerVariable{{Name: "Authorization", Sensitive: true, SecretRef: ref, Prefix: "Bearer "}},
		}},
	}}, nil, nil, st)
	if len(resolved.Servers) != 1 || resolved.Servers[0].Headers["Authorization"] != "Bearer second-token" {
		t.Fatalf("an MCP server header naming a 1Password reference resolved to %+v", resolved.Servers)
	}
	assertNoFileHolds(t, home, rotated)

	path, err := st.WriteTempFile(ctx, reference)
	if err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != rotated {
		t.Fatalf("file delivery of a 1Password reference holds %q (err=%v), want %q", data, err, rotated)
	}
}

func assertNoFileHolds(t *testing.T, dir, value string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), value) {
			t.Errorf("%s holds a value read from 1Password", path)
		}
		return err
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

func TestOnePasswordCLIReadsThroughOp(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fake op is a shell script")
	}
	fakeOp := filepath.Join(t.TempDir(), "op")
	script := `#!/bin/sh
for ref; do :; done
if [ "$ref" = "op://Automation/provider-token/credential" ]; then
	printf '%s' ' token from op '
	exit 0
fi
echo "[ERROR] 2026/12/09 12:00:00 could not read secret '$ref': no item matched" >&2
exit 1
`
	if err := os.WriteFile(fakeOp, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake op: %v", err)
	}
	st, err := New(t.TempDir(), onePasswordCLI{binary: fakeOp})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if value, found, err := st.Get(ctx, "op://Automation/provider-token/credential"); err != nil || !found || value != " token from op " {
		t.Fatalf("Get through op = %q found=%v err=%v, want the value exactly as op printed it", value, found, err)
	}
	if _, _, err := st.Get(ctx, "op://Automation/other/credential"); err == nil || !strings.Contains(err.Error(), "no item matched") {
		t.Fatalf("a failed op read must surface op's reason, got %v", err)
	}

	missing, err := New(t.TempDir(), onePasswordCLI{binary: "xocode-test-op-that-is-not-installed"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, _, err := missing.Get(ctx, "op://Automation/provider-token/credential"); err == nil || !strings.Contains(err.Error(), "OP_CONNECT_HOST") {
		t.Fatalf("without op or Connect the error must say how to set 1Password up, got %v", err)
	}
}
