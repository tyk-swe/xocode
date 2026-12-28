package app_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func TestDoctorAndAutoUpdaterVendorLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix sh")
	}
	t.Parallel()

	homeDir := t.TempDir()
	binDir := filepath.Join(homeDir, "opt", "homebrew", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	claudeBin := filepath.Join(binDir, "claude")
	writeClaude := func(ver string) {
		if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\necho '"+ver+" (Claude Code)'\n"), 0o755); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}
	}
	writeClaude("1.5.0")

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	var candidate provider.ReleaseInfo
	candidate = provider.ReleaseInfo{Version: "2.2.0", PublishedAt: now.Add(-12 * time.Hour)}

	coord := provider.NewUpgradeCoordinator(homeDir, nil)
	coord.Now = func() time.Time { return now }
	coord.Fetcher = func(context.Context, provider.VendorCLISpec) (provider.ReleaseInfo, error) {
		return candidate, nil
	}
	coord.Runner = func(_ context.Context, _ []string, _ []string) (string, error) {
		writeClaude(candidate.Version)
		return "ok", nil
	}

	cfg := config.DefaultConfig(homeDir)
	cfg.ProviderUpdates = config.ProviderUpdatesConfig{
		AutoUpdate:      true,
		SoakWindowHours: 24,
	}
	cfg.Providers["claude"] = config.ProviderInstanceConfig{
		Driver:      domain.DriverClaude,
		DisplayName: "Claude Code",
		Enabled:     new(true),
		Command:     claudeBin,
	}

	a, err := app.Open(context.Background(),
		app.WithHomeDir(homeDir),
		app.WithConfig(cfg),
		app.WithVendorUpgradeCoordinator(coord),
	)
	if err != nil {
		t.Fatalf("app.Open: %v", err)
	}
	defer func() { _ = a.Close(context.Background()) }()

	report, err := a.Doctor(context.Background(), false)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	var found bool
	for _, p := range report.Providers {
		if p.InstanceID == "claude" {
			found = true
			if p.Compatibility != provider.CompatibilityGraceful {
				t.Fatalf("expected claude compatibility=graceful, got %+v", p)
			}
			if !strings.Contains(p.PackageManagerHint, "brew update && brew upgrade claude-code") {
				t.Fatalf("expected Homebrew refresh hint in doctor summary, got %+v", p)
			}
		}
	}
	if !found {
		t.Fatalf("claude missing from doctor report: %+v", report.Providers)
	}

	tuiReport := app.DoctorReportForTUI(report)
	var tuiFound bool
	for _, p := range tuiReport.Providers {
		if p.InstanceID == "claude" {
			tuiFound = true
			if p.Compatibility != provider.CompatibilityGraceful || p.PackageManagerHint == "" {
				t.Fatalf("expected TUI doctor provider summary to preserve compatibility fields, got %+v", p)
			}
		}
	}
	if !tuiFound {
		t.Fatalf("claude missing from TUI doctor report")
	}

	sweepYoung := a.SweepProviderAutoUpdates(context.Background())
	if len(sweepYoung.Entries) == 0 || sweepYoung.Entries[0].Upgraded || !strings.Contains(sweepYoung.Entries[0].SkippedReason, "soak window") {
		t.Fatalf("expected release younger than 24h to be skipped, got %+v", sweepYoung)
	}

	candidate = provider.ReleaseInfo{Version: "2.2.0", PublishedAt: now.Add(-30 * time.Hour)}
	sweepReady := a.SweepProviderAutoUpdates(context.Background())
	if len(sweepReady.Entries) == 0 || !sweepReady.Entries[0].Upgraded || sweepReady.Entries[0].Version != "2.2.0" {
		t.Fatalf("expected soaked release to auto-upgrade, got %+v", sweepReady)
	}
}
