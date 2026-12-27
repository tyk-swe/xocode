package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
)

func runTriageCLI(
	t *testing.T,
	homeDir string,
	adapters []provider.ProviderAdapter,
	opts []cli.Option,
	args ...string,
) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	appOpts := []app.Option{}
	if len(adapters) > 0 {
		appOpts = append(appOpts, app.WithExtraAdapters(adapters...))
	}
	baseOpts := []cli.Option{
		withTestServer(appOpts...),
		cli.WithStreams(&stdout, &stderr),
		cli.WithStdin(strings.NewReader("")),
	}
	baseOpts = append(baseOpts, opts...)
	cmd := cli.NewRootCommand(baseOpts...)
	cmd.SetArgs(append([]string{"--home", homeDir}, args...))
	err := cmd.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestTriageBundleOnlyRedactsSecrets(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	cfg := config.DefaultConfig(homeDir)
	enabled := true
	cfg.Providers["claude"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverClaude,
		DisplayName: "Claude",
		Enabled:     &enabled,
		Env:         map[string]string{"ANTHROPIC_API_KEY": "sk-ant-cli-test-secret-12345678901234567890"},
		SecretEnv:   map[string]domain.SecretRef{"TOKEN": "sec_clisecretrefvalue123456"},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	var launched bool
	out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
		cli.WithTriageLookPath(func(file string) (string, error) { return "/usr/local/bin/" + file, nil }),
		cli.WithTriageLauncher(func(_ context.Context, _ cli.TriageLaunchRequest) error {
			launched = true
			return nil
		}),
	}, "triage", "--bundle-only", "--json")
	if err != nil {
		t.Fatalf("triage --bundle-only --json failed: %v\n%s%s", err, out, stderr)
	}
	if launched {
		t.Fatalf("expected --bundle-only not to launch an agent")
	}

	var res struct {
		Bundle        app.TriageBundle `json:"bundle"`
		DetectedAgent string           `json:"detectedAgent"`
		Launched      bool             `json:"launched"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	defer os.RemoveAll(res.Bundle.Dir)

	if res.Bundle.Dir == "" {
		t.Fatalf("expected bundle dir in output")
	}
	for _, p := range []string{res.Bundle.PlaybookPath, res.Bundle.ContextPath, res.Bundle.SummaryPath, res.Bundle.PromptPath} {
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			t.Fatalf("read %s: %v", p, readErr)
		}
		if strings.Contains(string(data), "sk-ant-cli-test-secret") || strings.Contains(string(data), "sec_clisecretrefvalue123456") {
			t.Fatalf("bundle file %s leaked configured secret", filepath.Base(p))
		}
	}
}

func TestTriageAgentDetectionExplicitFlagAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("auto-detects claude before codex", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		var captured cli.TriageLaunchRequest
		out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(file string) (string, error) {
				if file == "claude" || file == "codex" {
					return "/usr/bin/" + file, nil
				}
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, req cli.TriageLaunchRequest) error {
				captured = req
				return nil
			}),
		}, "triage")
		if err != nil {
			t.Fatalf("triage failed: %v\n%s%s", err, out, stderr)
		}
		defer os.RemoveAll(captured.Bundle.Dir)

		if captured.AgentName != "claude" || captured.Command != "/usr/bin/claude" {
			t.Fatalf("expected claude agent, got %+v", captured)
		}
		if len(captured.Args) == 0 || !strings.Contains(captured.Args[len(captured.Args)-1], captured.Bundle.Dir) {
			t.Fatalf("expected triage prompt containing bundle dir in launch args, got %v", captured.Args)
		}
	})

	t.Run("explicit --agent selects requested CLI", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		var captured cli.TriageLaunchRequest
		out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(file string) (string, error) {
				if file == "claude" || file == "codex" {
					return "/usr/bin/" + file, nil
				}
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, req cli.TriageLaunchRequest) error {
				captured = req
				return nil
			}),
		}, "triage", "--agent", "codex")
		if err != nil {
			t.Fatalf("triage --agent codex failed: %v\n%s%s", err, out, stderr)
		}
		defer os.RemoveAll(captured.Bundle.Dir)

		if captured.AgentName != "codex" || captured.Command != "/usr/bin/codex" {
			t.Fatalf("expected codex agent, got %+v", captured)
		}
	})

	t.Run("falls back to enabled local non-ACP provider with home-directory path from local config", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		cfg := config.DefaultConfig(homeDir)
		enabled := true
		localCmd := "/Users/alice/.local/bin/my-pi-cli"
		cfg.Providers["my-pi"] = config.ProviderInstanceConfig{
			Driver:  domain.DriverPi,
			Enabled: &enabled,
			Command: localCmd,
			Args:    []string{"--interactive"},
		}
		cfg.Providers["my-acp"] = config.ProviderInstanceConfig{
			Driver:  domain.DriverACP,
			Enabled: &enabled,
			Command: "custom-acp-cli",
		}
		if err := config.Save(cfg); err != nil {
			t.Fatalf("save config: %v", err)
		}

		var captured cli.TriageLaunchRequest
		out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(file string) (string, error) {
				if file == localCmd || file == "custom-acp-cli" {
					return file, nil
				}
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, req cli.TriageLaunchRequest) error {
				captured = req
				return nil
			}),
		}, "triage")
		if err != nil {
			t.Fatalf("triage local fallback failed: %v\n%s%s", err, out, stderr)
		}
		defer os.RemoveAll(captured.Bundle.Dir)

		if captured.AgentName != "my-pi" || captured.Command != localCmd {
			t.Fatalf("expected unredacted my-pi command %q, got %+v", localCmd, captured)
		}
		if len(captured.Args) < 2 || captured.Args[0] != "--interactive" {
			t.Fatalf("expected provider args preserved before prompt, got %v", captured.Args)
		}
	})

	t.Run("skips SpeaksACP drivers during auto-detection and rejects explicit --agent ACP driver", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		cfg := config.DefaultConfig(homeDir)
		enabled := true
		cfg.Providers["my-acp"] = config.ProviderInstanceConfig{
			Driver:  domain.DriverACP,
			Enabled: &enabled,
			Command: "custom-acp-cli",
		}
		cfg.Providers["cursor"] = config.ProviderInstanceConfig{
			Driver:  domain.DriverCursor,
			Enabled: &enabled,
			Command: "cursor-agent",
		}
		if err := config.Save(cfg); err != nil {
			t.Fatalf("save config: %v", err)
		}

		var launched bool
		out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(file string) (string, error) {
				if file == "custom-acp-cli" || file == "cursor-agent" {
					return "/opt/bin/" + file, nil
				}
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, _ cli.TriageLaunchRequest) error {
				launched = true
				return nil
			}),
		}, "triage")
		if err != nil {
			t.Fatalf("expected clean exit when only ACP providers exist, got err=%v\n%s%s", err, out, stderr)
		}
		if launched {
			t.Fatalf("launcher should not be called for ACP-only providers")
		}
		if !strings.Contains(out, "No supported agent CLI") {
			t.Fatalf("expected manual fallback message, got:\n%s", out)
		}

		_, _, err = runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(file string) (string, error) {
				if file == "custom-acp-cli" {
					return "/opt/bin/custom-acp-cli", nil
				}
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, _ cli.TriageLaunchRequest) error {
				launched = true
				return nil
			}),
		}, "triage", "--agent", "my-acp")
		if err == nil || !strings.Contains(err.Error(), "ACP") {
			t.Fatalf("expected clear ACP error for --agent my-acp, got %v", err)
		}
		if launched {
			t.Fatalf("launcher should not be called when --agent selects an ACP provider")
		}
	})

	t.Run("materializes remote --env bundle locally and rewrites paths", func(t *testing.T) {
		t.Parallel()
		remoteHome := t.TempDir()
		localHome := t.TempDir()

		srv, err := server.StartWithConfig(context.Background(), remoteHome, server.ListenConfig{
			Host:       "127.0.0.1",
			RequireTLS: true,
		}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
		if err != nil {
			t.Fatalf("server.StartWithConfig: %v", err)
		}
		defer srv.Close()

		pairOut, stderr, err := runCLI(t, remoteHome, nil, "--json", "pair", "--scope", "full-access", "--label", "laptop")
		if err != nil {
			t.Fatalf("pair: %v (stderr=%s)", err, stderr)
		}
		var paired struct {
			Token          string `json:"token"`
			TLSFingerprint string `json:"tlsFingerprint"`
		}
		if err := json.Unmarshal([]byte(pairOut), &paired); err != nil {
			t.Fatalf("parse pair json: %v\n%s", err, pairOut)
		}

		ep := srv.Endpoint()
		remoteURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]
		if _, stderr, err := runCLI(t, localHome, nil, "environment", "link", "remote-box",
			"--url", remoteURL, "--token", paired.Token, "--fingerprint", paired.TLSFingerprint, "--scope", "full-access"); err != nil {
			t.Fatalf("environment link: %v (stderr=%s)", err, stderr)
		}

		out, stderr, err := runCLI(t, localHome, nil, "--env", "remote-box", "triage", "--bundle-only", "--json")
		if err != nil {
			t.Fatalf("--env remote-box triage failed: %v\n%s%s", err, out, stderr)
		}

		var res struct {
			Bundle app.TriageBundle `json:"bundle"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal remote triage json: %v\n%s", err, out)
		}
		defer os.RemoveAll(res.Bundle.Dir)

		if !strings.Contains(res.Bundle.Prompt, res.Bundle.Dir) {
			t.Fatalf("expected materialized prompt to point to local dir %q, got:\n%s", res.Bundle.Dir, res.Bundle.Prompt)
		}
		for _, p := range []string{res.Bundle.PlaybookPath, res.Bundle.ContextPath, res.Bundle.SummaryPath, res.Bundle.PromptPath} {
			if !strings.HasPrefix(p, res.Bundle.Dir) {
				t.Fatalf("expected path %q under materialized dir %q", p, res.Bundle.Dir)
			}
			data, readErr := os.ReadFile(p)
			if readErr != nil || len(data) == 0 {
				t.Fatalf("expected materialized file %q to exist and be non-empty, err=%v", p, readErr)
			}
		}
	})

	t.Run("exits cleanly with bundle path when no agent CLI is found", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		var launched bool
		out, stderr, err := runTriageCLI(t, homeDir, []provider.ProviderAdapter{mock.New()}, []cli.Option{
			cli.WithTriageLookPath(func(string) (string, error) {
				return "", errors.New("not found")
			}),
			cli.WithTriageLauncher(func(_ context.Context, _ cli.TriageLaunchRequest) error {
				launched = true
				return nil
			}),
		}, "triage")
		if err != nil {
			t.Fatalf("expected clean exit when no agent found, got err=%v\n%s%s", err, out, stderr)
		}
		if launched {
			t.Fatalf("launcher should not be called when no agent is installed")
		}
		for _, want := range []string{"Triage Bundle:", "No supported agent CLI", "https://github.com/tyk-swe/xocode/issues/new"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("offline fallback succeeds when local server fails to connect", func(t *testing.T) {
		t.Parallel()
		homeDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCommand(
			cli.WithConnector(func(context.Context, string) (*client.Client, func(), error) {
				return nil, nil, errors.New("sqlite database disk image is malformed")
			}),
			cli.WithStreams(&stdout, &stderr),
			cli.WithStdin(strings.NewReader("")),
		)
		cmd.SetArgs([]string{"--home", homeDir, "triage", "--bundle-only", "--json"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("expected offline fallback to succeed, got %v\n%s%s", err, stdout.String(), stderr.String())
		}
		var res struct {
			Bundle app.TriageBundle `json:"bundle"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal offline json: %v\n%s", err, stdout.String())
		}
		defer os.RemoveAll(res.Bundle.Dir)

		if !res.Bundle.Summary.Offline {
			t.Fatalf("expected offline=true in bundle summary")
		}
		if !strings.Contains(res.Bundle.Summary.StartupError, "malformed") {
			t.Fatalf("expected startup error recorded in bundle, got %q", res.Bundle.Summary.StartupError)
		}
	})
}

func TestOfflineTraceSummaryAndTriageDiagnosticsWithPartialFailure(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	traceDir := filepath.Join(homeDir, config.RunDirName, config.TracesDirName)
	if err := os.MkdirAll(traceDir, 0o700); err != nil {
		t.Fatalf("mkdir traces: %v", err)
	}

	validContent := strings.Join([]string{
		`{"name":"POST /events","kind":"rpc","startTime":"2026-12-26T10:00:00Z","durationMs":99999,"status":"ok","level":"info","streaming":true}`,
		`{"name":"POST /ResolveProject","kind":"rpc","startTime":"2026-12-26T10:01:00Z","durationMs":120.5,"status":"error","level":"error","errorCode":"not_found","cause":"project not found for /Users/alice/repo"}`,
		`{"name":"POST /ResolveProject","kind":"rpc","startTime":"2026-12-26T10:02:00Z","durationMs":90.0,"status":"error","level":"error","errorCode":"not_found","cause":"project not found for /Users/alice/repo"}`,
		`{"name":"POST /Broken","durationMs":`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(traceDir, "trace.jsonl"), []byte(validContent), 0o600); err != nil {
		t.Fatalf("write trace.jsonl: %v", err)
	}

	// Run `xocode trace summary --json` while daemon is stopped (no server running).
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(
		cli.WithStreams(&stdout, &stderr),
		cli.WithStdin(strings.NewReader("")),
	)
	cmd.SetArgs([]string{"--home", homeDir, "trace", "summary", "--json"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("offline trace summary failed: %v\n%s%s", err, stdout.String(), stderr.String())
	}

	var traceRes app.TraceSummary
	if err := json.Unmarshal(stdout.Bytes(), &traceRes); err != nil {
		t.Fatalf("unmarshal trace summary: %v\n%s", err, stdout.String())
	}
	if !traceRes.Offline {
		t.Fatalf("expected offline=true when daemon is stopped")
	}
	if traceRes.LocalTraces == nil {
		t.Fatalf("expected LocalTraces populated")
	}
	for _, sp := range traceRes.LocalTraces.SlowSpans {
		if sp.Name == "POST /events" {
			t.Fatalf("expected POST /events excluded from SlowSpans")
		}
	}
	if len(traceRes.LocalTraces.GroupedFailures) != 1 || traceRes.LocalTraces.GroupedFailures[0].Count != 2 {
		t.Fatalf("expected grouped failure count=2, got %+v", traceRes.LocalTraces.GroupedFailures)
	}
	if strings.Contains(traceRes.LocalTraces.GroupedFailures[0].Cause, "alice") {
		t.Fatalf("expected username redacted in cause, got %q", traceRes.LocalTraces.GroupedFailures[0].Cause)
	}
	if traceRes.LocalTraces.PartialFailure == nil || traceRes.LocalTraces.PartialFailure.MalformedLines != 1 {
		t.Fatalf("expected partialFailure with malformedLines=1, got %+v", traceRes.LocalTraces.PartialFailure)
	}

	// Run offline `xocode triage --bundle-only --json` and confirm traceDiagnostics is included.
	stdout.Reset()
	stderr.Reset()
	triageCmd := cli.NewRootCommand(
		cli.WithConnector(func(context.Context, string) (*client.Client, func(), error) {
			return nil, nil, errors.New("daemon stopped")
		}),
		cli.WithStreams(&stdout, &stderr),
		cli.WithStdin(strings.NewReader("")),
	)
	triageCmd.SetArgs([]string{"--home", homeDir, "triage", "--bundle-only", "--json"})
	if err := triageCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("offline triage failed: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	var triageRes struct {
		Bundle app.TriageBundle `json:"bundle"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &triageRes); err != nil {
		t.Fatalf("unmarshal triage json: %v\n%s", err, stdout.String())
	}
	defer os.RemoveAll(triageRes.Bundle.Dir)

	td := triageRes.Bundle.Summary.TraceDiagnostics
	if td == nil {
		t.Fatalf("expected traceDiagnostics in triage summary")
	}
	if len(td.GroupedFailures) != 1 || td.GroupedFailures[0].Count != 2 {
		t.Fatalf("expected grouped failure count=2 in triage, got %+v", td.GroupedFailures)
	}
	if td.PartialFailure == nil || td.PartialFailure.MalformedLines != 1 {
		t.Fatalf("expected partialFailure in triage, got %+v", td.PartialFailure)
	}
	ctxMD, err := os.ReadFile(triageRes.Bundle.ContextPath)
	if err != nil {
		t.Fatalf("read diagnostic-context.md: %v", err)
	}
	if !strings.Contains(string(ctxMD), "## Local Trace Diagnostics") || strings.Contains(string(ctxMD), "alice") {
		t.Fatalf("unexpected diagnostic-context.md:\n%s", string(ctxMD))
	}
}
