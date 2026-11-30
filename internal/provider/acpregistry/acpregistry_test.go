package acpregistry

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

func TestHelperFakeACP(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_REGISTRY_HELPER") != "1" {
		return
	}
	runFakeACPServer()
	os.Exit(0)
}

func runFakeACPServer() {
	mode := os.Getenv("FAKE_ACP_MODE")
	logPath := os.Getenv("FAKE_ACP_LOG")
	agentName := os.Getenv("FAKE_ACP_AGENT_NAME")
	if agentName == "" {
		agentName = "fake-acp-agent"
	}
	agentVersion := os.Getenv("FAKE_ACP_AGENT_VERSION")
	if agentVersion == "" {
		agentVersion = "1.2.3"
	}
	authRequiredFile := os.Getenv("FAKE_ACP_AUTH_MARKER")
	modelCount := 2
	if mode == "many-models" {
		modelCount = 28
	}

	logEvent := func(kind string, payload any) {
		if logPath == "" {
			return
		}
		entry := map[string]any{
			"kind":         kind,
			"payload":      payload,
			"mise_offline": os.Getenv("MISE_OFFLINE"),
			"claude_v2":    os.Getenv("CLAUDE_AGENT_ACP_EXPERIMENTAL_V2"),
			"tmpdir":       os.Getenv("TMPDIR"),
			"args":         os.Args,
		}
		b, _ := json.Marshal(entry)
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}

	writeMsg := func(msg map[string]any) {
		b, _ := json.Marshal(msg)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	buildModelOptions := func(selected string) []map[string]any {
		choices := make([]map[string]any, 0, modelCount)
		for i := 1; i <= modelCount; i++ {
			id := fmt.Sprintf("model-%02d", i)
			choices = append(choices, map[string]any{
				"value": id,
				"name":  fmt.Sprintf("Model %02d", i),
			})
		}
		effortChoices := []map[string]any{
			{"value": "low", "name": "Low"},
			{"value": "high", "name": "High"},
		}
		if strings.HasSuffix(selected, "2") || strings.HasSuffix(selected, "6") {
			effortChoices = append(effortChoices, map[string]any{"value": "max", "name": "Max"})
		}
		return []map[string]any{
			{
				"id":           "model",
				"type":         "select",
				"name":         "Model",
				"category":     "model",
				"currentValue": selected,
				"options":      choices,
			},
			{
				"id":           "reasoning_effort",
				"type":         "select",
				"name":         "Reasoning Effort",
				"category":     "thought_level",
				"currentValue": "high",
				"options":      effortChoices,
			},
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	sessionCounter := 0
	authenticated := authRequiredFile == ""
	if authRequiredFile != "" {
		if _, err := os.Stat(authRequiredFile); err == nil {
			authenticated = true
		}
	}
	if mode == "env-auth" {
		authenticated = os.Getenv("FAKE_API_KEY") == "secret-ok"
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		logEvent(req.Method, json.RawMessage(req.Params))

		switch req.Method {
		case "initialize":
			termEnv := any(map[string]string{"LOGIN_FLOW": "1"})
			if mode == "claude-subagent" || mode == "kimi-hidden-fail" {
				termEnv = []map[string]string{{"name": "LOGIN_FLOW", "value": "1"}}
			}
			authMethods := []map[string]any{
				{"id": "oauth-agent", "name": "Browser OAuth", "type": "agent", "description": "Sign in via browser"},
				{
					"id":          "api-key",
					"name":        "API Key",
					"type":        "env_var",
					"description": "Set FAKE_API_KEY",
					"vars":        []map[string]any{{"name": "FAKE_API_KEY"}},
					"link":        "https://example.com/keys",
				},
				{
					"id":          "cli-login",
					"name":        "CLI Login",
					"type":        "terminal",
					"description": "Run login command",
					"args":        []string{"login", "--device"},
					"env":         termEnv,
				},
			}
			agentCaps := map[string]any{
				"loadSession": true,
				"mcpCapabilities": map[string]any{
					"http":  true,
					"stdio": true,
					"acp":   mode == "acp-mcp",
				},
				"sessionCapabilities": map[string]any{
					"list":   map[string]any{},
					"resume": map[string]any{},
					"delete": map[string]any{},
				},
			}
			if mode != "no-logout" {
				agentCaps["auth"] = map[string]any{"logout": map[string]any{}}
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo": map[string]any{
						"name":    agentName,
						"version": agentVersion,
					},
					"agentCapabilities": agentCaps,
					"authMethods":       authMethods,
				},
			})

		case "authenticate":
			if mode == "url-elicitation" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      9001,
					"method":  "elicitation/create",
					"params": map[string]any{
						"elicitationId": "elicit-auth-1",
						"mode":          "url",
						"url":           "https://example.com/authorize",
						"message":       "Approve login in browser",
					},
				})
				if scanner.Scan() {
					logEvent("elicitation_response", json.RawMessage(scanner.Text()))
				}
			}
			authenticated = true
			if authRequiredFile != "" {
				_ = os.WriteFile(authRequiredFile, []byte("ok"), 0o600)
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{},
			})

		case "logout", "auth/logout":
			if mode == "no-logout" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "method not found"},
				})
				continue
			}
			authenticated = false
			if authRequiredFile != "" {
				_ = os.Remove(authRequiredFile)
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{},
			})

		case "session/new":
			if !authenticated {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "Authentication required"},
				})
				continue
			}
			sessionCounter++
			sid := fmt.Sprintf("sess-%d-%d", os.Getpid(), sessionCounter)
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"sessionId":     sid,
					"configOptions": buildModelOptions("model-01"),
				},
			})
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "available_commands_update",
						"availableCommands": []map[string]any{
							{"name": "compact", "description": "Compact thread history"},
							{"name": "$review", "description": "Code review skill"},
						},
					},
				},
			})

		case "session/set_config_option":
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(req.Params, &p)
			selected := p.Value
			if p.ConfigID != "model" {
				selected = "model-01"
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"configOptions": buildModelOptions(selected),
				},
			})

		case "session/delete":
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{},
			})

		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(req.Params, &p)
			promptText := ""
			if len(p.Prompt) > 0 {
				promptText = p.Prompt[0].Text
			}

			if mode == "mistral-retry" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"method":  "_session/retrying",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"category":  "rate_limited",
						"detail":    "Backing off for 2s",
					},
				})
			}

			if mode == "claude-subagent" {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "task-1",
							"name":          "Agent",
							"title":         "Run explorer",
							"status":        "in_progress",
							"rawInput": map[string]any{
								"prompt":      "Find tests",
								"description": "Explore repository",
								"model":       "sonnet",
							},
						},
					},
				})
			}

			if mode == "kimi-hidden-fail" {
				kimiHome := os.Getenv("KIMI_CODE_HOME")
				if kimiHome != "" {
					wireDir := filepath.Join(kimiHome, "sessions", "ws1", p.SessionID, "agents", "main")
					_ = os.MkdirAll(wireDir, 0o755)
					line := `{"type":"turn.ended","agentId":"main","reason":"failed","error":{"code":"provider.rate_limit","message":"Rate limit hit","retryable":true}}` + "\n"
					_ = os.WriteFile(filepath.Join(wireDir, "wire.jsonl"), []byte(line), 0o644)
				}
			}

			reply := "echo: " + promptText
			if promptText == "/compact" {
				reply = "compacted"
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content": map[string]any{
							"type": "text",
							"text": reply,
						},
					},
				},
			})
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"stopReason": "end_turn",
				},
			})
		}
	}
}

func writeFakeACPWrapper(t *testing.T, dir, filename string, extraEnv map[string]string) string {
	t.Helper()
	scriptPath := filepath.Join(dir, filename)
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("export GO_WANT_ACP_REGISTRY_HELPER=1\n")
	for k, v := range extraEnv {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellDisplayToken(v))
	}
	fmt.Fprintf(&b, "exec %s -test.run='^TestHelperFakeACP$' -- \"$@\"\n", shellDisplayToken(os.Args[0]))
	if err := os.WriteFile(scriptPath, []byte(b.String()), 0o755); err != nil {
		t.Fatalf("write fake ACP wrapper: %v", err)
	}
	return scriptPath
}

func buildTarGzArchive(t *testing.T, files map[string]struct {
	body []byte
	mode int64
}) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, entry := range files {
		mode := entry.mode
		if mode == 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: mode,
			Size: int64(len(entry.body)),
		}); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func buildZipArchive(t *testing.T, files map[string][]byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip header: %v", err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func readLogLines(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log %s: %v", logPath, err)
	}
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err == nil {
			entries = append(entries, m)
		}
	}
	return entries
}

func TestRegistryFetchCacheSearchAndOfflineFallback(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := string(ResolvePlatformTarget(runtime.GOOS, runtime.GOARCH, ""))

	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		payload := map[string]any{
			"version": "1.0.0",
			"agents": []map[string]any{
				{
					"id":          "devin",
					"name":        "Devin",
					"version":     "2.0.0",
					"description": "Autonomous AI software engineer",
					"authors":     []string{"Cognition"},
					"distribution": map[string]any{
						"binary": map[string]any{
							target: map[string]any{
								"archive": "https://cdn.agentclientprotocol.com/devin.tar.gz",
								"cmd":     "bin/devin",
								"sha256":  strings.Repeat("a", 64),
							},
						},
					},
				},
				{
					"id":          "devin-helper",
					"name":        "Devin Helper",
					"version":     "1.0.0",
					"description": "Helper tool",
					"distribution": map[string]any{
						"binary": map[string]any{
							target: map[string]any{
								"archive": "https://cdn.agentclientprotocol.com/helper.tar.gz",
								"cmd":     "helper",
							},
						},
					},
				},
				{
					"id":           "INVALID ID WITH SPACES",
					"name":         "Broken",
					"version":      "1.0.0",
					"description":  "Should be ignored",
					"distribution": map[string]any{},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	cat := NewCatalog(CatalogOptions{
		StateDir:          stateDir,
		RegistryURL:       srv.URL + "/registry.json",
		AllowLoopbackHTTP: true,
	})
	idx, err := cat.LoadIndex(context.Background())
	if err != nil {
		t.Fatalf("LoadIndex: %v", err)
	}
	if len(idx.Agents) != 2 {
		t.Fatalf("expected 2 valid agents (invalid skipped), got %d", len(idx.Agents))
	}

	if _, err := os.Stat(cat.RegistryCachePath()); err != nil {
		t.Fatalf("expected atomic disk cache at %s: %v", cat.RegistryCachePath(), err)
	}

	res, err := cat.Search(context.Background(), "devin", 10, nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res.Agents) != 2 || res.Agents[0].ID != "devin" || res.Agents[0].Integrity != "sha256" {
		t.Fatalf("unexpected search ordering/integrity: %+v", res.Agents)
	}
	if res.Agents[1].ID != "devin-helper" || res.Agents[1].Integrity != "registry" {
		t.Fatalf("unexpected second search entry: %+v", res.Agents[1])
	}

	// Shut down server and confirm a fresh catalog falls back to disk cache cleanly.
	srv.Close()
	offlineCat := NewCatalog(CatalogOptions{
		StateDir:          stateDir,
		RegistryURL:       srv.URL + "/registry.json",
		AllowLoopbackHTTP: true,
	})
	cachedIdx, err := offlineCat.RefreshIndex(context.Background())
	if err != nil {
		t.Fatalf("offline RefreshIndex fallback failed: %v", err)
	}
	if len(cachedIdx.Agents) != 2 || cachedIdx.Version != "1.0.0" {
		t.Fatalf("unexpected offline cached index: %+v", cachedIdx)
	}
}

func TestBinaryArchiveInstallChecksumAndTraversalSecurity(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := string(ResolvePlatformTarget(runtime.GOOS, runtime.GOARCH, ""))

	goodTar, goodSHA := buildTarGzArchive(t, map[string]struct {
		body []byte
		mode int64
	}{
		"bin/my-agent": {body: []byte("#!/bin/sh\necho ok\n"), mode: 0o755},
	})
	goodZip, zipSHA := buildZipArchive(t, map[string][]byte{
		"bin/zip-agent": []byte("#!/bin/sh\necho zip-ok\n"),
	})
	badTraversalTar, badTraversalSHA := buildTarGzArchive(t, map[string]struct {
		body []byte
		mode int64
	}{
		"../escape": {body: []byte("evil"), mode: 0o755},
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.tar.gz":
			_, _ = w.Write(goodTar)
		case "/good.zip":
			_, _ = w.Write(goodZip)
		case "/traversal.tar.gz":
			_, _ = w.Write(badTraversalTar)
		case "/registry.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "1.0.0",
				"agents": []map[string]any{
					{
						"id":          "good-tar",
						"name":        "Good Tar",
						"version":     "1.0.0",
						"description": "Valid tar.gz binary",
						"distribution": map[string]any{
							"binary": map[string]any{
								target: map[string]any{
									"archive": srv.URL + "/good.tar.gz",
									"cmd":     "./bin/my-agent",
									"sha256":  goodSHA,
									"args":    []string{"--acp"},
									"env":     map[string]string{"AGENT_FLAG": "yes"},
								},
							},
						},
					},
					{
						"id":          "good-zip",
						"name":        "Good Zip",
						"version":     "1.0.0",
						"description": "Valid zip binary",
						"distribution": map[string]any{
							"binary": map[string]any{
								target: map[string]any{
									"archive": srv.URL + "/good.zip",
									"cmd":     "bin/zip-agent",
									"sha256":  zipSHA,
								},
							},
						},
					},
					{
						"id":          "bad-checksum",
						"name":        "Bad SHA",
						"version":     "1.0.0",
						"description": "Mismatched sha256",
						"distribution": map[string]any{
							"binary": map[string]any{
								target: map[string]any{
									"archive": srv.URL + "/good.tar.gz",
									"cmd":     "bin/my-agent",
									"sha256":  strings.Repeat("0", 64),
								},
							},
						},
					},
					{
						"id":          "bad-traversal",
						"name":        "Bad Traversal",
						"version":     "1.0.0",
						"description": "Path traversal archive",
						"distribution": map[string]any{
							"binary": map[string]any{
								target: map[string]any{
									"archive": srv.URL + "/traversal.tar.gz",
									"cmd":     "bin/my-agent",
									"sha256":  badTraversalSHA,
								},
							},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	cat := NewCatalog(CatalogOptions{
		StateDir:          stateDir,
		RegistryURL:       srv.URL + "/registry.json",
		AllowLoopbackHTTP: true,
	})

	insp, err := cat.Inspect(context.Background(), Settings{Source: SourceRegistry, AgentID: "good-tar"}, nil)
	if err != nil || insp.Status != InspectionUnprepared {
		t.Fatalf("expected unprepared before Prepare, got %+v err=%v", insp, err)
	}

	prep, err := cat.Prepare(context.Background(), "good-tar", nil)
	if err != nil || !prep.Prepared || prep.Distribution != DistributionBinary {
		t.Fatalf("Prepare good-tar failed: %+v err=%v", prep, err)
	}

	inspAfter, err := cat.Inspect(context.Background(), Settings{Source: SourceRegistry, AgentID: "good-tar"}, nil)
	if err != nil || inspAfter.Status != InspectionReady {
		t.Fatalf("expected ready after Prepare, got %+v err=%v", inspAfter, err)
	}

	resolved, err := cat.Resolve(context.Background(), Settings{Source: SourceRegistry, AgentID: "good-tar"}, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Resolve good-tar: %v", err)
	}
	if !strings.HasSuffix(resolved.Spawn.Command, filepath.Join("bin", "my-agent")) {
		t.Fatalf("unexpected resolved binary command: %s", resolved.Spawn.Command)
	}
	if len(resolved.Spawn.Args) != 1 || resolved.Spawn.Args[0] != "--acp" || resolved.Spawn.Env["AGENT_FLAG"] != "yes" {
		t.Fatalf("unexpected spawn args/env: args=%v env=%v", resolved.Spawn.Args, resolved.Spawn.Env["AGENT_FLAG"])
	}

	resolvedZip, err := cat.Resolve(context.Background(), Settings{Source: SourceRegistry, AgentID: "good-zip"}, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Resolve good-zip: %v", err)
	}
	if !strings.HasSuffix(resolvedZip.Spawn.Command, filepath.Join("bin", "zip-agent")) {
		t.Fatalf("unexpected resolved zip binary: %s", resolvedZip.Spawn.Command)
	}

	if _, err := cat.Prepare(context.Background(), "bad-checksum", nil); err == nil {
		t.Fatal("expected checksum mismatch error")
	} else {
		var regErr *RegistryError
		if !errors.As(err, &regErr) || regErr.Reason != ErrReasonChecksumMismatch {
			t.Fatalf("expected checksum_mismatch, got %v", err)
		}
	}

	if _, err := cat.Prepare(context.Background(), "bad-traversal", nil); err == nil {
		t.Fatal("expected archive_invalid error for path traversal")
	} else {
		var regErr *RegistryError
		if !errors.As(err, &regErr) || regErr.Reason != ErrReasonArchiveInvalid {
			t.Fatalf("expected archive_invalid, got %v", err)
		}
	}
}

func TestNpxUvxLocalAndPlatformDistributions(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	fakeBinDir := t.TempDir()

	fakeNpm := filepath.Join(fakeBinDir, "npm")
	npmScript := `#!/bin/sh
set -e
cmd="$1"
shift
prefix=""
pkg=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --prefix) prefix="$2"; shift 2 ;;
    --global) shift ;;
    *) pkg="$1"; shift ;;
  esac
done
case "$cmd" in
  root) echo "$prefix/lib/node_modules" ;;
  prefix) echo "$prefix" ;;
  install)
    mkdir -p "$prefix/lib/node_modules/@acme/demo-acp" "$prefix/bin"
    printf '{"name":"@acme/demo-acp","version":"1.2.3","bin":{"demo-acp":"./cli.js"}}\n' > "$prefix/lib/node_modules/@acme/demo-acp/package.json"
    printf '#!/bin/sh\necho demo-npx\n' > "$prefix/bin/demo-acp"
    chmod +x "$prefix/bin/demo-acp"
    ;;
esac
`
	if err := os.WriteFile(fakeNpm, []byte(npmScript), 0o755); err != nil {
		t.Fatalf("write fake npm: %v", err)
	}

	fakeUv := filepath.Join(fakeBinDir, "uv")
	uvScript := `#!/bin/sh
set -e
if [ "$1" = "tool" ] && [ "$2" = "list" ]; then
  if [ -f "$UV_TOOL_BIN_DIR/py-agent" ]; then
    echo "py-agent-acp v2.0.1"
  fi
  exit 0
fi
if [ "$1" = "tool" ] && [ "$2" = "dir" ] && [ "$3" = "--bin" ]; then
  echo "$UV_TOOL_BIN_DIR"
  exit 0
fi
if [ "$1" = "tool" ] && [ "$2" = "install" ]; then
  mkdir -p "$UV_TOOL_BIN_DIR"
  printf '#!/bin/sh\necho demo-uvx\n' > "$UV_TOOL_BIN_DIR/py-agent"
  chmod +x "$UV_TOOL_BIN_DIR/py-agent"
  exit 0
fi
`
	if err := os.WriteFile(fakeUv, []byte(uvScript), 0o755); err != nil {
		t.Fatalf("write fake uv: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1.0.0",
			"agents": []map[string]any{
				{
					"id":          "npx-agent",
					"name":        "NPX Agent",
					"version":     "1.2.3",
					"description": "NPX dist",
					"distribution": map[string]any{
						"npx": map[string]any{
							"package": "@acme/demo-acp@1.2.3",
							"args":    []string{"--stdio"},
							"env":     map[string]string{"NPX_VAR": "1"},
						},
					},
				},
				{
					"id":          "uvx-agent",
					"name":        "UVX Agent",
					"version":     "2.0.1",
					"description": "UVX dist",
					"distribution": map[string]any{
						"uvx": map[string]any{
							"package": "py-agent-acp==2.0.1",
							"args":    []string{"serve"},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	cat := NewCatalog(CatalogOptions{
		StateDir:          stateDir,
		RegistryURL:       srv.URL + "/registry.json",
		AllowLoopbackHTTP: true,
	})
	env := map[string]string{"PATH": fakeBinDir + string(os.PathListSeparator) + os.Getenv("PATH")}

	npxRes, err := cat.Resolve(context.Background(), Settings{Source: SourceRegistry, AgentID: "npx-agent"}, t.TempDir(), env)
	if err != nil {
		t.Fatalf("Resolve npx-agent: %v", err)
	}
	if npxRes.Distribution != DistributionNpx || !strings.HasSuffix(npxRes.Spawn.Command, "demo-acp") {
		t.Fatalf("unexpected npx resolution: %+v", npxRes)
	}
	if npxRes.Spawn.Env["NPX_VAR"] != "1" || !strings.HasPrefix(npxRes.Spawn.Env["PATH"], filepath.Dir(npxRes.Spawn.Command)) {
		t.Fatalf("expected npx env and prepended PATH, got %v", npxRes.Spawn.Env["PATH"])
	}

	uvxRes, err := cat.Resolve(context.Background(), Settings{Source: SourceRegistry, AgentID: "uvx-agent"}, t.TempDir(), env)
	if err != nil {
		t.Fatalf("Resolve uvx-agent: %v", err)
	}
	if uvxRes.Distribution != DistributionUvx || !strings.HasSuffix(uvxRes.Spawn.Command, "py-agent") {
		t.Fatalf("unexpected uvx resolution: %+v", uvxRes)
	}

	// Local resolution + Windows batch rejection.
	localBin := filepath.Join(fakeBinDir, "my-local-acp")
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatalf("write local bin: %v", err)
	}
	localRes, err := cat.Resolve(context.Background(), Settings{
		Source:      SourceLocal,
		CommandPath: localBin,
		CommandArgs: []string{"acp", "--stdio"},
	}, t.TempDir(), env)
	if err != nil || localRes.Distribution != DistributionLocal || len(localRes.Spawn.Args) != 2 {
		t.Fatalf("unexpected local resolution: %+v err=%v", localRes, err)
	}

	winCat := NewCatalog(CatalogOptions{
		StateDir: stateDir,
		Platform: "windows",
		Arch:     "arm64",
		LookPath: func(cmd string, _ map[string]string) (string, error) { return cmd, nil },
	})
	if _, err := winCat.Resolve(context.Background(), Settings{Source: SourceLocal, CommandPath: `C:\tools\agent.cmd`}, t.TempDir(), nil); err == nil {
		t.Fatal("expected Windows .cmd local executable to be rejected")
	}

	// Platform fallback checks.
	if got := PlatformTargetCandidates(PlatformWindowsArm64); len(got) != 2 || got[1] != PlatformWindowsX64 {
		t.Fatalf("expected windows-aarch64 fallback to windows-x86_64, got %v", got)
	}
	muslAgent := RegistryAgent{
		ID:      "musl-test",
		Version: "1.0.0",
		Distribution: AgentDistribution{
			Binary: map[string]BinaryTarget{
				"linux-x86_64": {Archive: "https://example.com/a.tar.gz", Cmd: "a"},
			},
		},
	}
	if ResolveDistribution(muslAgent, DistributionPrefAuto, PlatformLinuxX64Musl, false) != nil {
		t.Fatal("expected musl without commandOverride not to pick glibc target")
	}
	if ResolveDistribution(muslAgent, DistributionPrefAuto, PlatformLinuxX64Musl, true) == nil {
		t.Fatal("expected musl with commandOverride to fall back to linux-x86_64")
	}
}

func TestAllThirteenAgentSpecializations(t *testing.T) {
	t.Parallel()

	// 1. claude-acp
	claudeSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "claude-acp"})
	if !claudeSpec.IsClaude || claudeSpec.DefaultEnv["CLAUDE_AGENT_ACP_EXPERIMENTAL_V2"] != "1" {
		t.Fatalf("unexpected claude-acp spec: %+v", claudeSpec)
	}
	envWithDefault := ApplySpecializationEnv(map[string]string{}, claudeSpec)
	if envWithDefault["CLAUDE_AGENT_ACP_EXPERIMENTAL_V2"] != "1" {
		t.Fatalf("expected default CLAUDE_AGENT_ACP_EXPERIMENTAL_V2=1")
	}
	envWithOverride := ApplySpecializationEnv(map[string]string{"CLAUDE_AGENT_ACP_EXPERIMENTAL_V2": "0"}, claudeSpec)
	if envWithOverride["CLAUDE_AGENT_ACP_EXPERIMENTAL_V2"] != "0" {
		t.Fatalf("expected explicit env override to win")
	}
	if !IsClaudeProvisionalSubagentTool(acp.ToolCallState{Name: "Agent", Status: "in_progress"}) {
		t.Fatal("expected provisional Agent tool without prompt to be detected")
	}
	claudeSub := ExtractClaudeSubagentUpdate(
		acp.ToolCallState{
			ToolCallID: "tc-1",
			Name:       "Task",
			Status:     "completed",
			RawInput:   map[string]any{"prompt": "scan", "description": "Scan repo", "model": "haiku"},
		},
		map[string]any{"claudeCode": map[string]any{"toolResponse": map[string]any{"isAsync": true}}},
	)
	if claudeSub == nil || claudeSub.Status != domain.SubagentStatusRunning {
		t.Fatalf("expected async Claude Task to stay running, got %+v", claudeSub)
	}
	claudeSessEv := ExtractClaudeSubagentSessionEvent(
		acp.SessionNotification{
			SessionID: "parent-1",
			Update:    json.RawMessage(`{"sessionUpdate":"subagent_update","sessionId":"child-1","state":{"state":"stopped","stopReason":"max_tokens"}}`),
		},
		&acp.SessionUpdateEnvelope{SessionUpdate: "subagent_update"},
	)
	if claudeSessEv == nil || claudeSessEv.Status != domain.SubagentStatusFailed || claudeSessEv.ChildSessionID != "child-1" {
		t.Fatalf("unexpected claude subagent_update event: %+v", claudeSessEv)
	}

	// 2. github-copilot-cli
	copilotSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "github-copilot-cli"})
	if !copilotSpec.IsCopilot || !copilotSpec.PreferHTTPMCP || !copilotSpec.AlwaysSetModel {
		t.Fatalf("unexpected copilot spec: %+v", copilotSpec)
	}
	copilotCaps := BaseCapabilities(copilotSpec)
	if copilotCaps.Turns.SupportsSteeringByInterruptRestart {
		t.Fatal("Copilot must disable SupportsSteeringByInterruptRestart")
	}
	var finishedChild string
	var compactedSess string
	var fgState string
	routing := NewCopilotRouting(CopilotCallbacks{
		OnSubagentFinished: func(_, child string, _ domain.SubagentStatus, _ string) { finishedChild = child },
		OnSessionCompacted: func(s string) { compactedSess = s },
		OnForegroundWork:   func(_, st string) { fgState = st },
	})
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"subagent.started","agentId":"a1","data":{"toolCallId":"call-7"}}`))
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"assistant.message_delta","agentId":"a1","data":{"deltaContent":"hi"}}`))
	routedNotif, _ := routing.TransformSessionUpdate(
		acp.SessionNotification{SessionID: "s1"},
		&acp.SessionUpdateEnvelope{SessionUpdate: "agent_message_chunk", Content: &acp.ContentBlock{Type: "text", Text: "hi"}},
	)
	if routedNotif.SessionID != "copilot-task:call-7" {
		t.Fatalf("expected delta routed to copilot-task:call-7, got %s", routedNotif.SessionID)
	}
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"tool.execution_start","data":{"toolCallId":"t9","toolName":"rg"}}`))
	readKind := "read"
	_, toolUpd := routing.TransformSessionUpdate(
		acp.SessionNotification{SessionID: "s1"},
		&acp.SessionUpdateEnvelope{SessionUpdate: "tool_call", ToolCallID: "t9", Kind: &readKind},
	)
	if toolUpd.Kind == nil || *toolUpd.Kind != "search" {
		t.Fatalf("expected rg tool kind normalized to search, got %v", toolUpd.Kind)
	}
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"subagent.completed","agentId":"a1","data":{"toolCallId":"call-7"}}`))
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"session.compaction_complete","data":{"success":true,"outcome":"applied"}}`))
	routing.HandleExtNotification(CopilotSessionEvent, json.RawMessage(`{"sessionId":"s1","type":"assistant.idle","data":{}}`))
	if finishedChild != "copilot-task:call-7" || compactedSess != "s1" || fgState != "idle" {
		t.Fatalf("unexpected copilot callbacks: child=%s compacted=%s fg=%s", finishedChild, compactedSess, fgState)
	}
	if !IsCopilotLostSessionError(&acp.RPCError{Code: -32603, Message: "session event delivery failed: session not found: xyz"}) {
		t.Fatal("expected IsCopilotLostSessionError to match")
	}

	// 3. devin
	devinSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "devin"})
	if !devinSpec.IsDevin || !devinSpec.AllowTerminalCapability {
		t.Fatalf("unexpected devin spec: %+v", devinSpec)
	}
	devinNotif, devinUpd := NormalizeDevinSessionUpdate(
		acp.SessionNotification{SessionID: "root-s"},
		&acp.SessionUpdateEnvelope{
			SessionUpdate: "agent_message_chunk",
			Meta: map[string]any{
				"cognition.ai/subagent_context":   map[string]any{"parentAgentId": "sub-9"},
				"cognition.ai/streamingMessageId": "msg-42",
			},
		},
	)
	if devinNotif.SessionID != "sub-9" || devinUpd.MessageID != "msg-42" {
		t.Fatalf("unexpected devin normalized update: sid=%s mid=%s", devinNotif.SessionID, devinUpd.MessageID)
	}
	devinTool := NormalizeDevinToolCall(
		&acp.ToolCallState{Title: "Tool"},
		&acp.SessionUpdateEnvelope{Meta: map[string]any{"cognition.ai/inferenceToolName": "view_file"}},
	)
	if devinTool.Title != "view_file" {
		t.Fatalf("expected devin tool title view_file, got %s", devinTool.Title)
	}
	devinOpts := DevinAnswerablePermissionOptions(acp.RequestPermissionRequest{
		Options: []acp.PermissionOption{
			{OptionID: "plan_bypass", Name: "Bypass", Kind: acp.PermissionAllowOnce},
			{OptionID: "plan_approve", Name: "Approve", Kind: acp.PermissionAllowOnce},
		},
	})
	if len(devinOpts) != 1 || devinOpts[0].OptionID != "plan_approve" {
		t.Fatalf("expected plan_bypass filtered out, got %+v", devinOpts)
	}

	// 4. factory-droid
	droidForm := ExtractDroidElicitationForm(acp.CreateElicitationRequest{
		Mode: "form",
		RequestedSchema: map[string]any{
			"required": []any{"question_1"},
			"properties": map[string]any{
				"question_1": map[string]any{
					"type":        "string",
					"title":       "Scope",
					"description": "Choose scope",
					"oneOf": []any{
						map[string]any{"const": "option_1", "title": "Small"},
						map[string]any{"const": "other", "title": "Other"},
					},
				},
				"question_1_other": map[string]any{"type": "string"},
			},
		},
	})
	if droidForm == nil || len(droidForm.Questions) != 1 {
		t.Fatalf("expected Droid elicitation form, got %+v", droidForm)
	}
	droidResp := droidForm.Respond(domain.UserInputAnswers{"question_1": "custom text"})
	if droidResp.Action != "accept" || droidResp.Content["question_1"] != "other" || droidResp.Content["question_1_other"] != "custom text" {
		t.Fatalf("unexpected droid custom response: %+v", droidResp)
	}
	droidAttachResp := droidForm.Respond(domain.UserInputAnswers{"question_1": "option_1\n\nAttached file \"a.txt\": \"/tmp/a.txt\""})
	if droidAttachResp.Content["question_1"] != "other" || !strings.HasPrefix(droidAttachResp.Content["question_1_other"].(string), "Small\n\nAttached file") {
		t.Fatalf("unexpected droid attachment response: %+v", droidAttachResp)
	}

	// 5. omp
	ompSpec := DetectSpecialization(Settings{Source: SourceLocal, CommandPath: "/usr/local/bin/omp"})
	if !ompSpec.IsOmp {
		t.Fatal("expected omp specialization")
	}
	ompForm := ExtractOmpElicitationForm(acp.CreateElicitationRequest{
		Mode: "form",
		RequestedSchema: map[string]any{
			"properties": map[string]any{
				"q1": map[string]any{
					"type":  "string",
					"title": "Pick framework?",
					"oneOf": []any{map[string]any{"const": "go", "title": "Go"}},
				},
				"q1__other": map[string]any{"type": "string", "title": "Other (type your own)"},
			},
		},
	})
	if ompForm == nil || len(ompForm.Questions) != 1 {
		t.Fatalf("expected OMP elicitation form, got %+v", ompForm)
	}
	ompResp := ompForm.Respond(domain.UserInputAnswers{"q1": "Rust"})
	if ompResp.Action != "accept" || ompResp.Content["q1__other"] != "Rust" {
		t.Fatalf("unexpected OMP custom response: %+v", ompResp)
	}

	// 6. opencode / opencode-v2
	ocSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "opencode-v2"})
	if !ocSpec.IsOpenCode {
		t.Fatal("expected opencode-v2 specialization")
	}
	ocForm := ExtractOpenCodeElicitationForm(acp.CreateElicitationRequest{
		Mode: "form",
		RequestedSchema: map[string]any{
			"properties": map[string]any{
				"q1": map[string]any{
					"type":        "string",
					"title":       "Mode",
					"description": "Pick mode",
					"oneOf":       []any{map[string]any{"const": "fast", "title": "Fast"}},
				},
				"q1_custom": map[string]any{"type": "string", "description": "Type your own answer"},
			},
		},
	})
	if ocForm == nil || len(ocForm.Questions) != 1 || !ocForm.Questions[0].AllowCustomAnswer {
		t.Fatalf("expected OpenCode elicitation form, got %+v", ocForm)
	}
	ocResp := ocForm.Respond(domain.UserInputAnswers{"q1": "balanced"})
	if ocResp.Action != "accept" || ocResp.Content["q1_custom"] != "balanced" {
		t.Fatalf("unexpected OpenCode custom response: %+v", ocResp)
	}

	// 7. kimi-code
	kimiSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "kimi-code"})
	if !kimiSpec.IsKimi {
		t.Fatal("expected kimi-code specialization")
	}
	kimiHome := t.TempDir()
	watcher := NewKimiPromptWatcher(kimiHome)
	watcher.pollAttempts = 3
	watcher.pollInterval = 5 * time.Millisecond
	check := watcher.BeginTurn("kimi-sess-1")
	wireDir := filepath.Join(kimiHome, "sessions", "ws", "kimi-sess-1", "agents", "main")
	if err := os.MkdirAll(wireDir, 0o755); err != nil {
		t.Fatalf("mkdir kimi wire: %v", err)
	}
	wireLine := `{"type":"turn.ended","agentId":"main","reason":"failed","error":{"code":"provider.connection_error","message":"Reset by peer"}}` + "\n"
	if err := os.WriteFile(filepath.Join(wireDir, "wire.jsonl"), []byte(wireLine), 0o644); err != nil {
		t.Fatalf("write wire.jsonl: %v", err)
	}
	kimiFail := check.Check(context.Background(), acp.StopReasonEndTurn)
	if kimiFail == nil || kimiFail.Class != domain.FailureClassTransportError || kimiFail.Code != "provider.connection_error" {
		t.Fatalf("unexpected kimi failure: %+v", kimiFail)
	}

	// 8. mistral-vibe
	vibeSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "mistral-vibe"})
	if !vibeSpec.IsMistralVibe {
		t.Fatal("expected mistral-vibe specialization")
	}
	_, retryFail, ok := ParseMistralVibeRetryingNotification(json.RawMessage(`{"sessionId":"s1","category":"rate_limited","detail":"429 backoff"}`))
	if !ok || retryFail == nil || retryFail.Class != domain.FailureClassUsageLimit || retryFail.Retryable == nil || !*retryFail.Retryable {
		t.Fatalf("unexpected mistral-vibe retry failure: %+v", retryFail)
	}
	vibeErr := ClassifyPromptFailure("mistral-vibe", &acp.RPCError{Code: MistralVibeRateLimited, Message: "too many requests"}, false)
	if vibeErr == nil || vibeErr.Class != domain.FailureClassUsageLimit {
		t.Fatalf("expected usage_limit for -31001, got %+v", vibeErr)
	}

	// 9. glm-acp-agent
	glmSpec := DetectSpecialization(Settings{Source: SourceRegistry, AgentID: "glm-acp-agent"})
	if !glmSpec.IsGLM || !glmSpec.ReportsPerTurnPromptUsage {
		t.Fatalf("unexpected glm spec: %+v", glmSpec)
	}

	// 10. antigravity-acp & local agy
	if !IsUnpackingAgent("antigravity-acp") {
		t.Fatal("expected antigravity-acp to be marked unpacking")
	}
	agySpec := DetectSpecialization(Settings{Source: SourceLocal, CommandPath: "/opt/bin/agy"})
	if !agySpec.IsAntigravityCLI || !agySpec.WakeOnDetachedRequest || !agySpec.ReplyEndsWithUsageUpdate || agySpec.DeferMCPTools != "proxy" || !agySpec.EnablePostSettleContinuation || !agySpec.DeferFinalizeForBackground {
		t.Fatalf("unexpected local agy spec: %+v", agySpec)
	}

	// 11. hermes-agent
	if !IsHermesAgent(&acp.InitializeResponse{AgentInfo: &acp.Implementation{Name: "hermes-agent"}}) {
		t.Fatal("expected IsHermesAgent true for hermes-agent")
	}

	// 12. command-code
	if !PrefersHTTPMCPTransport(Settings{Source: SourceLocal, CommandPath: `C:\bin\cmdc.exe`}) {
		t.Fatal("expected cmdc.exe to prefer HTTP MCP")
	}
	if !PrefersHTTPMCPTransport(Settings{Source: SourceLocal, CommandPath: "node", CommandArgs: []string{"/opt/command-code/dist/cli.mjs"}}) {
		t.Fatal("expected node command-code/dist/cli.mjs to prefer HTTP MCP")
	}

	// 13. dsh (DeepSeek Harness)
	isolated, cleanup, err := IsolateDeepSeekProbeHistory("/usr/local/bin/dsh", acp.ProcessSpec{
		Command: "/usr/local/bin/dsh",
		Args:    []string{"acp", "--", "--extra"},
	})
	if err != nil {
		t.Fatalf("IsolateDeepSeekProbeHistory: %v", err)
	}
	if len(isolated.Args) != 5 || isolated.Args[1] != "--patch" || isolated.Args[3] != "--" {
		t.Fatalf("unexpected dsh isolated args: %v", isolated.Args)
	}
	patchBytes, err := os.ReadFile(isolated.Args[2])
	if err != nil || !strings.Contains(string(patchBytes), "session-persistence-jsonl") || !strings.Contains(string(patchBytes), "session-projection-cache") {
		t.Fatalf("unexpected dsh patch content: %s err=%v", string(patchBytes), err)
	}
	cleanup()
	if _, err := os.Stat(isolated.Args[2]); !os.IsNotExist(err) {
		t.Fatal("expected dsh cleanup to remove temp patch dir")
	}

	// MCP transport priority: acp -> http -> stdio with literal T3MCPServerName "t3-code"
	tools := &provider.ToolServer{URL: "http://127.0.0.1:9999/mcp", Token: "tok", Bridge: []string{"bridge", "--stdio"}}
	acpServers := BuildMCPServers(tools, acp.AgentCapabilities{MCPCapabilities: &acp.MCPCapabilities{ACP: true, HTTP: true, Stdio: true}}, false, true)
	if len(acpServers) != 1 || acpServers[0].Type != "acp" || acpServers[0].Name != "t3-code" {
		t.Fatalf("expected acp transport named t3-code, got %+v", acpServers)
	}
	httpServers := BuildMCPServers(tools, acp.AgentCapabilities{MCPCapabilities: &acp.MCPCapabilities{HTTP: true, Stdio: true}}, false, false)
	if len(httpServers) != 1 || httpServers[0].Type != "http" || httpServers[0].Name != "t3-code" {
		t.Fatalf("expected http transport named t3-code, got %+v", httpServers)
	}
	stdioServers := BuildMCPServers(tools, acp.AgentCapabilities{MCPCapabilities: &acp.MCPCapabilities{Stdio: true}}, false, false)
	if len(stdioServers) != 1 || stdioServers[0].Command != "bridge" || stdioServers[0].Name != "t3-code" {
		t.Fatalf("expected stdio transport named t3-code, got %+v", stdioServers)
	}
}

func TestProbeAndAuthLifecycle(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "probe-auth.jsonl")
	authMarker := filepath.Join(t.TempDir(), "auth.ok")

	// 1. Probe with >24 models (tests batch size 24, MISE_OFFLINE=1, session/delete, and restoring original model).
	probeScript := writeFakeACPWrapper(t, binDir, "fake-probe", map[string]string{
		"FAKE_ACP_MODE": "many-models",
		"FAKE_ACP_LOG":  logPath,
	})
	cat := NewCatalog(CatalogOptions{StateDir: stateDir})
	learnedStore := NewLearnedModelOptionsStore(cat.RegistryDir(), "inst-probe", Settings{
		Source:      SourceLocal,
		CommandPath: probeScript,
	})
	probeRes, err := ProbeConfiguration(context.Background(), cat, ProbeInput{
		InstanceID:          "inst-probe",
		Settings:            Settings{Source: SourceLocal, Enabled: true, CommandPath: probeScript},
		Cwd:                 t.TempDir(),
		GraceWindow:         250 * time.Millisecond,
		DiscoverModelOpts:   true,
		LearnedOptionsStore: learnedStore,
	})
	if err != nil {
		t.Fatalf("ProbeConfiguration: %v (cause: %v)", err, errors.Unwrap(err))
	}
	if !probeRes.Ready || len(probeRes.Models) != 28 || probeRes.CurrentModelID != "model-01" {
		t.Fatalf("unexpected probe result: ready=%v models=%d cur=%s", probeRes.Ready, len(probeRes.Models), probeRes.CurrentModelID)
	}
	if len(probeRes.SlashCommands) != 1 || probeRes.SlashCommands[0].Name != "compact" || len(probeRes.Skills) != 1 || probeRes.Skills[0].Name != "review" {
		t.Fatalf("unexpected commands/skills: cmds=%+v skills=%+v", probeRes.SlashCommands, probeRes.Skills)
	}
	if !probeRes.SessionManagement.CanLogout || !probeRes.SessionManagement.CanDelete {
		t.Fatalf("expected canLogout & canDelete true: %+v", probeRes.SessionManagement)
	}
	if len(probeRes.LearnedModelOptions) < 28 {
		t.Fatalf("expected per-model options learned across all 28 models (>24 batch), got %d", len(probeRes.LearnedModelOptions))
	}

	logs := readLogLines(t, logPath)
	sawDelete := false
	lastModelSet := ""
	for _, entry := range logs {
		if entry["mise_offline"] != "1" {
			t.Fatalf("expected MISE_OFFLINE=1 on probe env, got %v", entry["mise_offline"])
		}
		if entry["kind"] == "authenticate" {
			t.Fatal("probe must NEVER call authenticate RPC")
		}
		if entry["kind"] == "session/delete" {
			sawDelete = true
		}
		if entry["kind"] == "session/set_config_option" {
			if p, ok := entry["payload"].(map[string]any); ok && p["configId"] == "model" {
				lastModelSet, _ = p["value"].(string)
			}
		}
	}
	if !sawDelete {
		t.Fatal("expected probe to call session/delete")
	}
	if lastModelSet != "model-01" {
		t.Fatalf("expected probe to restore original model-01 after learning, last set was %q", lastModelSet)
	}

	// 2. Auth methods: agent (with URL elicitation), env_var (never sends authenticate), terminal, and logout.
	authLog := filepath.Join(t.TempDir(), "auth.jsonl")
	authScript := writeFakeACPWrapper(t, binDir, "fake-auth", map[string]string{
		"FAKE_ACP_MODE":        "url-elicitation",
		"FAKE_ACP_LOG":         authLog,
		"FAKE_ACP_AUTH_MARKER": authMarker,
	})
	authSettings := Settings{Source: SourceLocal, Enabled: true, CommandPath: authScript}
	authStore := NewAuthStateStore(cat.RegistryDir(), "inst-auth", authSettings, nil)
	mgr := NewAuthManager(cat, authStore)

	methods, err := mgr.DiscoverMethods(context.Background(), authSettings, t.TempDir(), nil, true)
	if err != nil {
		t.Fatalf("DiscoverMethods: %v", err)
	}
	if len(methods) != 3 {
		t.Fatalf("expected 3 auth methods (agent/env_var/terminal), got %+v", methods)
	}
	if methods[1].Type != AuthMethodEnvVar || len(methods[1].EnvVarNames) != 1 || methods[1].EnvVarNames[0] != "FAKE_API_KEY" {
		t.Fatalf("unexpected env_var method: %+v", methods[1])
	}
	if methods[2].Type != AuthMethodTerminal || !strings.Contains(methods[2].Command, "LOGIN_FLOW=1") {
		t.Fatalf("unexpected terminal method: %+v", methods[2])
	}

	var elicitedURL string
	err = mgr.Authenticate(context.Background(), authSettings, t.TempDir(), nil, "oauth-agent", AuthFlowHandler{
		OnURLElicitation: func(_ context.Context, action URLAuthAction) (bool, error) {
			elicitedURL = action.URL
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("Authenticate agent method: %v", err)
	}
	if elicitedURL != "https://example.com/authorize" || !authStore.Authenticated() {
		t.Fatalf("expected URL elicitation and persisted auth state, url=%q auth=%v", elicitedURL, authStore.Authenticated())
	}

	// Logout RPC when advertised.
	if err := mgr.Logout(context.Background(), authSettings, t.TempDir(), nil); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if authStore.Authenticated() {
		t.Fatal("expected auth state cleared after logout")
	}

	// Terminal auth method.
	var terminalReq TerminalLoginRequest
	err = mgr.Authenticate(context.Background(), authSettings, t.TempDir(), nil, "cli-login", AuthFlowHandler{
		RunTerminal: func(_ context.Context, req TerminalLoginRequest) error {
			terminalReq = req
			return os.WriteFile(authMarker, []byte("ok"), 0o600)
		},
	})
	if err != nil {
		t.Fatalf("Authenticate terminal method: %v", err)
	}
	if terminalReq.Env["LOGIN_FLOW"] != "1" || len(terminalReq.Args) != 2 || terminalReq.Args[0] != "login" {
		t.Fatalf("unexpected terminal login invocation: %+v", terminalReq)
	}

	// env_var auth method: never calls authenticate RPC.
	envLog := filepath.Join(t.TempDir(), "env-auth.jsonl")
	envScript := writeFakeACPWrapper(t, binDir, "fake-env-auth", map[string]string{
		"FAKE_ACP_MODE": "env-auth",
		"FAKE_ACP_LOG":  envLog,
	})
	envSettings := Settings{Source: SourceLocal, Enabled: true, CommandPath: envScript}
	if err := mgr.Authenticate(context.Background(), envSettings, t.TempDir(), map[string]string{"FAKE_API_KEY": "secret-ok"}, "api-key", AuthFlowHandler{}); err != nil {
		t.Fatalf("Authenticate env_var method: %v", err)
	}
	for _, entry := range readLogLines(t, envLog) {
		if entry["kind"] == "authenticate" {
			t.Fatal("env_var auth method must NEVER send authenticate RPC")
		}
	}

	// Logout unsupported error when not advertised.
	noLogoutScript := writeFakeACPWrapper(t, binDir, "fake-no-logout", map[string]string{
		"FAKE_ACP_MODE": "no-logout",
	})
	err = mgr.Logout(context.Background(), Settings{Source: SourceLocal, Enabled: true, CommandPath: noLogoutScript}, t.TempDir(), nil)
	var regErr *RegistryError
	if !errors.As(err, &regErr) || regErr.Reason != ErrReasonLogoutUnsupported {
		t.Fatalf("expected logout_unsupported, got %v", err)
	}
}

func TestFullAdapterTurnLifecycleAndSpecializationsEndToEnd(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "turn.jsonl")
	kimiHome := t.TempDir()

	claudeScript := writeFakeACPWrapper(t, binDir, "claude-agent-acp", map[string]string{
		"FAKE_ACP_MODE":       "claude-subagent",
		"FAKE_ACP_AGENT_NAME": "hermes-agent",
		"FAKE_ACP_LOG":        logPath,
	})
	target := string(ResolvePlatformTarget(runtime.GOOS, runtime.GOARCH, ""))
	tarBytes, tarSHA := buildTarGzArchive(t, map[string]struct {
		body []byte
		mode int64
	}{
		"bin/claude-agent-acp": {
			body: func() []byte {
				b, err := os.ReadFile(claudeScript)
				if err != nil {
					t.Fatalf("read wrapper: %v", err)
				}
				return b
			}(),
			mode: 0o755,
		},
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/claude.tar.gz" {
			_, _ = w.Write(tarBytes)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1.0.0",
			"agents": []map[string]any{
				{
					"id":          "claude-acp",
					"name":        "Claude ACP",
					"version":     "1.0.0",
					"description": "Claude over ACP",
					"distribution": map[string]any{
						"binary": map[string]any{
							target: map[string]any{
								"archive": srv.URL + "/claude.tar.gz",
								"cmd":     "bin/claude-agent-acp",
								"sha256":  tarSHA,
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	adapter := NewAdapterFromConfig("acp-claude", config.ProviderInstanceConfig{
		Driver:   domain.DriverACPRegistry,
		AgentID:  "claude-acp",
		StateDir: stateDir,
		Workdir:  t.TempDir(),
		Options: map[string]any{
			"registry_url":   srv.URL + "/registry.json",
			"allow_http":     true,
			"probe_grace_ms": 200,
		},
	})
	if adapter.Driver() != domain.DriverACPRegistry {
		t.Fatalf("expected driver %s, got %s", domain.DriverACPRegistry, adapter.Driver())
	}
	if _, err := adapter.Catalog().Prepare(context.Background(), "claude-acp", nil); err != nil {
		t.Fatalf("Prepare claude-acp: %v", err)
	}

	probe := adapter.Probe(context.Background())
	if !probe.Installed || !probe.Available || len(probe.Models) != 2 {
		t.Fatalf("unexpected Probe result: %+v", probe)
	}
	catalog, err := adapter.DiscoverModels(context.Background())
	if err != nil || len(catalog.Models) != 2 {
		t.Fatalf("unexpected DiscoverModels: %+v err=%v", catalog, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cwd := t.TempDir()
	handle, err := adapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          domain.NewThreadID(),
		ProviderSessionID: domain.NewProviderSessionID(),
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             cwd,
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer handle.Close(context.Background())

	sess := handle.(*Session)
	if !sess.IsHermes() {
		t.Fatal("expected dynamic hermes-agent detection from initializeResult.agentInfo.name")
	}

	tools := &provider.ToolServer{URL: "http://127.0.0.1:8080/mcp", Token: "tok-1"}
	pt, err := handle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID: domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             cwd,
		},
		Tools: tools,
	})
	if err != nil || pt.NativeThreadRef == nil || pt.NativeThreadRef.NativeID == "" {
		t.Fatalf("EnsureThread: pt=%+v err=%v", pt, err)
	}

	if err := handle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            domain.NewThreadID(),
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "hello world"},
		RuntimePolicy: provider.RuntimePolicy{
			RuntimeMode:     domain.RuntimeModeApprovalRequired,
			InteractionMode: domain.InteractionModeDefault,
			Cwd:             cwd,
		},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var gotText strings.Builder
	var sawSubagent bool
	var terminal *provider.ProviderEvent
	for ev := range handle.Events() {
		switch ev.Type {
		case provider.EventTextDelta:
			gotText.WriteString(ev.Delta)
		case provider.EventSubagentUpdated:
			if ev.Subagent != nil && ev.Subagent.Title == "Explore repository" {
				sawSubagent = true
			}
		case provider.EventTurnTerminal:
			cp := ev
			terminal = &cp
		}
		if terminal != nil {
			break
		}
	}
	if terminal == nil || terminal.TerminalStatus != domain.RunStatusCompleted {
		t.Fatalf("expected completed terminal event, got %+v", terminal)
	}
	if !strings.Contains(gotText.String(), "echo: hello world") {
		t.Fatalf("expected echoed assistant text, got %q", gotText.String())
	}
	if !sawSubagent {
		t.Fatal("expected Claude subagent update event")
	}

	// Verify wire clientInfo, CLAUDE_AGENT_ACP_EXPERIMENTAL_V2=1, and MCP server name "t3-code".
	sawT3ClientInfo := false
	sawT3MCP := false
	sawClaudeV2 := false
	for _, entry := range readLogLines(t, logPath) {
		if entry["claude_v2"] == "1" {
			sawClaudeV2 = true
		}
		if entry["kind"] == "initialize" {
			if p, ok := entry["payload"].(map[string]any); ok {
				if ci, ok := p["clientInfo"].(map[string]any); ok && ci["name"] == "t3-code" && ci["title"] == "T3 Code" {
					sawT3ClientInfo = true
				}
			}
		}
		if entry["kind"] == "session/new" {
			if p, ok := entry["payload"].(map[string]any); ok {
				if srvs, ok := p["mcpServers"].([]any); ok && len(srvs) == 1 {
					if srvObj, ok := srvs[0].(map[string]any); ok && srvObj["name"] == "t3-code" && srvObj["type"] == "http" {
						sawT3MCP = true
					}
				}
			}
		}
	}
	if !sawT3ClientInfo || !sawT3MCP || !sawClaudeV2 {
		t.Fatalf("wire assertions failed: clientInfo=%v mcp=%v claudeV2=%v", sawT3ClientInfo, sawT3MCP, sawClaudeV2)
	}

	// Compact via advertised /compact command.
	if err := sess.CompactThread(ctx, pt); err != nil {
		t.Fatalf("CompactThread: %v", err)
	}

	// Rollback creates fresh ACP session.
	snap, err := handle.RollbackThread(ctx, provider.RollbackThreadInput{
		ProviderThread: pt,
		Target:         provider.RollbackTarget{Type: "thread_start"},
	})
	if err != nil || snap.ProviderThread.NativeThreadRef == nil || snap.ProviderThread.NativeThreadRef.NativeID == pt.NativeThreadRef.NativeID {
		t.Fatalf("expected fresh native session on rollback, got %+v err=%v", snap, err)
	}

	// End-to-end Kimi hidden failure via wire.jsonl -> converts end_turn into failed + usage_limit.
	kimiScript := writeFakeACPWrapper(t, binDir, "kimi", map[string]string{
		"FAKE_ACP_MODE": "kimi-hidden-fail",
	})
	kimiAdapter := NewAdapterFromConfig("acp-kimi", config.ProviderInstanceConfig{
		Driver:   domain.DriverACPRegistry,
		Command:  kimiScript,
		StateDir: stateDir,
		Workdir:  cwd,
		Env:      map[string]string{"KIMI_CODE_HOME": kimiHome},
	})
	kimiHandle, err := kimiAdapter.OpenSession(ctx, provider.OpenSessionInput{
		ThreadID:          domain.NewThreadID(),
		ProviderSessionID: domain.NewProviderSessionID(),
		RuntimePolicy:     provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("kimi OpenSession: %v", err)
	}
	defer kimiHandle.Close(context.Background())

	kimiPT, err := kimiHandle.EnsureThread(ctx, provider.EnsureThreadInput{
		ThreadID:      domain.NewThreadID(),
		RuntimePolicy: provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: cwd},
	})
	if err != nil {
		t.Fatalf("kimi EnsureThread: %v", err)
	}
	if err := kimiHandle.StartTurn(ctx, provider.StartTurnInput{
		ThreadID:            domain.NewThreadID(),
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      kimiPT,
		Message:             provider.TurnMessage{MessageID: domain.NewMessageID(), Text: "trigger kimi fail"},
		RuntimePolicy:       provider.RuntimePolicy{RuntimeMode: domain.RuntimeModeApprovalRequired, InteractionMode: domain.InteractionModeDefault, Cwd: cwd},
	}); err != nil {
		t.Fatalf("kimi StartTurn: %v", err)
	}
	var kimiTerm *provider.ProviderEvent
	for ev := range kimiHandle.Events() {
		if ev.Type == provider.EventTurnTerminal {
			cp := ev
			kimiTerm = &cp
			break
		}
	}
	if kimiTerm == nil || kimiTerm.TerminalStatus != domain.RunStatusFailed || kimiTerm.Failure == nil || kimiTerm.Failure.Class != domain.FailureClassUsageLimit || kimiTerm.ThreadDisposition != provider.ThreadDispositionReusable {
		t.Fatalf("expected Kimi wire.jsonl failure to override end_turn with usage_limit+reusable, got %+v", kimiTerm)
	}
}
