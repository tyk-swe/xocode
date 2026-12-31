package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestCLIVendorProviderInstallUpdatesUpgradeAndDoctor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix sh")
	}
	t.Parallel()

	home := t.TempDir()
	binDir := filepath.Join(home, "opt", "homebrew", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	claudeBin := filepath.Join(binDir, "claude")
	writeClaude := func(ver string) {
		if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\necho '"+ver+" (Claude Code)'\n"), 0o755); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}
	}
	writeClaude("0.5.0")

	cfg := config.DefaultConfig(home)
	cfg.Providers["claude"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverClaude,
		DisplayName: "Claude Code",
		Enabled:     new(true),
		Command:     claudeBin,
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	var busy atomic.Bool
	var latestVer atomic.Value
	latestVer.Store("2.2.0")

	coord := provider.NewUpgradeCoordinator(home, nil)
	coord.Fetcher = func(context.Context, provider.VendorCLISpec) (provider.ReleaseInfo, error) {
		return provider.ReleaseInfo{
			Version:     latestVer.Load().(string),
			PublishedAt: time.Now().UTC().Add(-48 * time.Hour),
		}, nil
	}
	coord.ActiveTurns = func(context.Context, domain.ProviderInstanceID, domain.ProviderDriverKind) (bool, error) {
		return busy.Load(), nil
	}
	coord.Runner = func(_ context.Context, _ []string, _ []string) (string, error) {
		writeClaude(latestVer.Load().(string))
		return "ok", nil
	}

	opts := []cli.Option{cli.WithVendorUpgrader(coord)}

	out, stderr, err := runCLIWithOpts(t, home, opts, "provider", "updates", "--json")
	if err != nil {
		t.Fatalf("provider updates: %v\n%s%s", err, out, stderr)
	}
	var updates []map[string]any
	if err := json.Unmarshal([]byte(out), &updates); err != nil {
		t.Fatalf("unmarshal updates: %v\n%s", err, out)
	}
	if len(updates) != 1 || updates[0]["id"] != "claude" || updates[0]["updateAvailable"] != true || updates[0]["compatibility"] != "unsupported" {
		t.Fatalf("unexpected vendor updates payload: %+v", updates)
	}

	busy.Store(true)
	if _, _, err := runCLIWithOpts(t, home, opts, "provider", "upgrade", "claude"); err == nil || !strings.Contains(err.Error(), "active turns") {
		t.Fatalf("expected active-turn rejection on upgrade, got err=%v", err)
	}
	busy.Store(false)

	latestVer.Store("2.0.0")
	if _, _, err := runCLIWithOpts(t, home, opts, "provider", "upgrade", "claude"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("expected broken candidate rejection on upgrade, got err=%v", err)
	}

	latestVer.Store("2.2.0")
	out, stderr, err = runCLIWithOpts(t, home, opts, "provider", "upgrade", "claude", "--json")
	if err != nil {
		t.Fatalf("provider upgrade claude: %v\n%s%s", err, out, stderr)
	}
	var upgradeResp struct {
		Upgraded []struct {
			ID              string                       `json:"id"`
			PreviousVersion string                       `json:"previousVersion"`
			Version         string                       `json:"version"`
			Compatibility   provider.CompatibilityStatus `json:"compatibility"`
			Upgraded        bool                         `json:"upgraded"`
		} `json:"upgraded"`
	}
	if err := json.Unmarshal([]byte(out), &upgradeResp); err != nil {
		t.Fatalf("unmarshal upgrade: %v\n%s", err, out)
	}
	if len(upgradeResp.Upgraded) != 1 || !upgradeResp.Upgraded[0].Upgraded || upgradeResp.Upgraded[0].Version != "2.2.0" || upgradeResp.Upgraded[0].Compatibility != provider.CompatibilitySupported {
		t.Fatalf("unexpected upgrade response: %+v", upgradeResp)
	}

	installOut, stderr, err := runCLIWithOpts(t, home, opts, "provider", "install", "claude", "--json")
	if err != nil {
		t.Fatalf("provider install claude: %v\n%s%s", err, installOut, stderr)
	}
	if !strings.Contains(installOut, `"compatibility": "supported"`) {
		t.Fatalf("expected supported compatibility in install output, got:\n%s", installOut)
	}
}
