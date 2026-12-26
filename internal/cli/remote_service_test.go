package cli_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
)

func TestCLIServiceLifecycleAndDoctorHostHealth(t *testing.T) {
	home := t.TempDir()
	svcDir := t.TempDir()

	out, stderr, err := runCLI(t, home, nil, "service", "install", "--no-activate", "--service-dir", svcDir, "--port", "7420")
	if err != nil {
		t.Fatalf("service install: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(out, "xocode.service") || !strings.Contains(out, "service.env") {
		t.Fatalf("unexpected service install output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "status", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service status: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(out, "installed=true") {
		t.Fatalf("unexpected service status output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "protect", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service protect: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(strings.ToLower(out), "protect") {
		t.Fatalf("unexpected service protect output:\n%s", out)
	}

	out, stderr, err = runCLI(t, home, nil, "service", "uninstall", "--no-activate", "--service-dir", svcDir)
	if err != nil {
		t.Fatalf("service uninstall: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(strings.ToLower(out), "uninstalled") {
		t.Fatalf("unexpected service uninstall output:\n%s", out)
	}

	// Start a server so doctor and trace summary work cleanly against it.
	srv, err := server.Start(context.Background(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer srv.Close()

	docOut, stderr, err := runCLI(t, home, nil, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(docOut, "Host Resources:") {
		t.Fatalf("expected Host Resources section in doctor output:\n%s", docOut)
	}

	traceOut, stderr, err := runCLI(t, home, nil, "trace", "summary")
	if err != nil {
		t.Fatalf("trace summary: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(traceOut, "Runs:") {
		t.Fatalf("unexpected trace summary output:\n%s", traceOut)
	}
}

func TestCLIPairAndEnvironmentLink(t *testing.T) {
	remoteHome := t.TempDir()
	localHome := t.TempDir()

	srv, err := server.StartWithConfig(context.Background(), remoteHome, server.ListenConfig{
		Host:       "0.0.0.0",
		RequireTLS: true,
	}, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("server.StartWithConfig: %v", err)
	}
	defer srv.Close()

	pairOut, stderr, err := runCLI(t, remoteHome, nil, "--json", "pair", "--scope", "operate", "--label", "laptop")
	if err != nil {
		t.Fatalf("pair: %v (stderr=%s)", err, stderr)
	}
	var paired struct {
		ID             string `json:"id"`
		Scope          string `json:"scope"`
		Token          string `json:"token"`
		TLSFingerprint string `json:"tlsFingerprint"`
	}
	if err := json.Unmarshal([]byte(pairOut), &paired); err != nil {
		t.Fatalf("parse pair json: %v\n%s", err, pairOut)
	}
	if paired.Token == "" || paired.TLSFingerprint == "" || paired.Scope != "operate" {
		t.Fatalf("unexpected pair payload: %+v", paired)
	}

	ep := srv.Endpoint()
	remoteURL := "https://127.0.0.1:" + strings.Split(ep.DialAddr(), ":")[1]

	linkOut, stderr, err := runCLI(t, localHome, nil, "environment", "link", "workstation",
		"--url", remoteURL, "--token", paired.Token, "--fingerprint", paired.TLSFingerprint, "--scope", "operate")
	if err != nil {
		t.Fatalf("environment link: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(linkOut, "Linked environment workstation") {
		t.Fatalf("unexpected link output:\n%s", linkOut)
	}

	// Execute a CLI command against the linked remote environment via --env.
	remoteDoc, stderr, err := runCLI(t, localHome, nil, "--env", "workstation", "doctor")
	if err != nil {
		t.Fatalf("--env workstation doctor: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(remoteDoc, "Host Resources:") {
		t.Fatalf("unexpected remote doctor output:\n%s", remoteDoc)
	}

	if _, _, err := runCLI(t, localHome, nil, "--env", "workstation", "doctor", "--fix"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("operate token ran remote maintenance or returned the wrong error: %v", err)
	}
	for _, args := range [][]string{{"server", "stop"}, {"config", "set", "runtime_mode", "full-access"}, {"environment", "unlink", "workstation"}} {
		if _, _, err := runCLI(t, localHome, nil, append([]string{"--env", "workstation"}, args...)...); err == nil || !strings.Contains(err.Error(), "--env") {
			t.Fatalf("remote invocation of %v did not reject local operation: %v", args, err)
		}
	}
	listOut, stderr, err := runCLI(t, localHome, nil, "environment", "list")
	if err != nil {
		t.Fatalf("environment list: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(listOut, "workstation") {
		t.Fatalf("expected workstation in list:\n%s", listOut)
	}

	if _, stderr, err := runCLI(t, localHome, nil, "environment", "unlink", "workstation"); err != nil {
		t.Fatalf("environment unlink: %v (stderr=%s)", err, stderr)
	}
}

func TestCLIProviderAddACPRemotePeerAndAgentEnv(t *testing.T) {
	remoteHome := t.TempDir()
	localHome := t.TempDir()

	srv, err := server.StartWithConfig(context.Background(), remoteHome, server.ListenConfig{
		Host:       "0.0.0.0",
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
	if _, stderr, err := runCLI(t, localHome, nil, "environment", "link", "remote-peer",
		"--url", remoteURL, "--token", paired.Token, "--fingerprint", paired.TLSFingerprint, "--scope", "full-access"); err != nil {
		t.Fatalf("environment link: %v (stderr=%s)", err, stderr)
	}

	addOut, stderr, err := runCLI(t, localHome, nil, "provider", "add-acp", "my-agent",
		"--command", "echo", "--agent-env", "FOO=bar", "--env", "remote-peer")
	if err != nil {
		t.Fatalf("provider add-acp --env remote-peer: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(addOut, `Saved ACP provider "my-agent"`) {
		t.Fatalf("unexpected add-acp output:\n%s", addOut)
	}

	remoteCfg, err := config.LoadFromDir(remoteHome)
	if err != nil {
		t.Fatalf("load remote config: %v", err)
	}
	prov, ok := remoteCfg.Providers["my-agent"]
	if !ok {
		t.Fatalf("expected my-agent saved on remote peer, got providers: %+v", remoteCfg.Providers)
	}
	if prov.Env["FOO"] != "bar" {
		t.Fatalf("expected FOO=bar in remote provider env, got %+v", prov.Env)
	}
}
