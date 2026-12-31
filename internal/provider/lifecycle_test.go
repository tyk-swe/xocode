package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestFetchNPMReleaseAndOfflineDegradation(t *testing.T) {
	t.Parallel()

	published := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dist-tags": map[string]string{"latest": "2.2.0"},
			"time":      map[string]string{"2.2.0": published.Format(time.RFC3339)},
		})
	}))
	defer srv.Close()

	spec, _ := VendorCLISpecByID("claude")
	rel, err := FetchNPMRelease(context.Background(), srv.Client(), srv.URL, spec)
	if err != nil {
		t.Fatalf("FetchNPMRelease: %v", err)
	}
	if rel.Version != "2.2.0" || !rel.PublishedAt.Equal(published) {
		t.Fatalf("unexpected release info: %+v", rel)
	}

	srv.Close()
	if _, err := FetchNPMRelease(context.Background(), srv.Client(), srv.URL, spec); err == nil {
		t.Fatal("expected error when registry server is unreachable")
	}
}

func TestUpgradeCoordinatorTurnAwareLockSerializationAndCandidateGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix sh")
	}
	t.Parallel()

	homeDir := t.TempDir()
	binPath := filepath.Join(homeDir, "claude")
	writeVersion := func(ver string) {
		script := "#!/bin/sh\necho '" + ver + " (Claude Code)'\n"
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}
	}
	writeVersion("2.0.5")

	spec, _ := VendorCLISpecByID("claude")

	var busy atomic.Bool
	busy.Store(true)

	coord := NewUpgradeCoordinator(homeDir, nil)
	coord.Fetcher = func(context.Context, VendorCLISpec) (ReleaseInfo, error) {
		return ReleaseInfo{Version: "2.1.0", PublishedAt: time.Now().UTC().Add(-48 * time.Hour)}, nil
	}
	coord.ActiveTurns = func(context.Context, domain.ProviderInstanceID, domain.ProviderDriverKind) (bool, error) {
		return busy.Load(), nil
	}
	coord.Runner = func(_ context.Context, argv []string, _ []string) (string, error) {
		writeVersion("2.1.0")
		return "upgraded", nil
	}

	_, err := coord.Upgrade(context.Background(), VendorLifecycleRequest{
		InstanceID: "claude",
		Spec:       spec,
		Binary:     binPath,
	})
	if !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("expected ErrProviderBusy when active turn is running, got %v", err)
	}

	coord.WaitTimeout = 500 * time.Millisecond
	coord.PollInterval = 10 * time.Millisecond
	go func() {
		time.Sleep(40 * time.Millisecond)
		busy.Store(false)
	}()

	res, err := coord.Upgrade(context.Background(), VendorLifecycleRequest{
		InstanceID: "claude",
		Spec:       spec,
		Binary:     binPath,
	})
	if err != nil {
		t.Fatalf("expected upgrade to succeed once active turn finished, got %v", err)
	}
	if !res.Upgraded || res.PreviousVersion != "2.0.5" || res.Version != "2.1.0" || res.Compatibility != CompatibilitySupported {
		t.Fatalf("unexpected upgrade result: %+v", res)
	}

	coord.Fetcher = func(context.Context, VendorCLISpec) (ReleaseInfo, error) {
		return ReleaseInfo{Version: "2.0.0", PublishedAt: time.Now().UTC().Add(-48 * time.Hour)}, nil
	}
	_, err = coord.Upgrade(context.Background(), VendorLifecycleRequest{
		InstanceID: "claude",
		Spec:       spec,
		Binary:     binPath,
	})
	if !errors.Is(err, ErrIncompatibleCandidate) {
		t.Fatalf("expected ErrIncompatibleCandidate for broken 2.0.0 release, got %v", err)
	}

	writeVersion("2.0.5")
	coord.Fetcher = func(context.Context, VendorCLISpec) (ReleaseInfo, error) {
		return ReleaseInfo{Version: "2.2.0", PublishedAt: time.Now().UTC().Add(-48 * time.Hour)}, nil
	}
	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	coord.Runner = func(_ context.Context, argv []string, _ []string) (string, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		writeVersion("2.2.0")
		inFlight.Add(-1)
		return "ok", nil
	}

	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_, _ = coord.Upgrade(context.Background(), VendorLifecycleRequest{
				InstanceID: "claude",
				Spec:       spec,
				Binary:     binPath,
			})
		}()
	}
	wg.Wait()
	if maxConcurrent.Load() > 1 {
		t.Fatalf("expected serialized upgrades (max concurrent 1), observed %d", maxConcurrent.Load())
	}
}

func TestShouldAutoUpdateSoakWindowAndSafetyFilters(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		in        AutoUpdateDecisionInput
		wantAllow bool
		wantSub   string
	}{
		{
			name: "disabled",
			in: AutoUpdateDecisionInput{
				Enabled:          false,
				Driver:           domain.DriverClaude,
				InstalledVersion: "2.0.5",
				Candidate:        ReleaseInfo{Version: "2.1.0", PublishedAt: now.Add(-30 * time.Hour)},
				Now:              now,
			},
			wantAllow: false,
			wantSub:   "disabled",
		},
		{
			name: "active turns",
			in: AutoUpdateDecisionInput{
				Enabled:          true,
				Driver:           domain.DriverClaude,
				InstalledVersion: "2.0.5",
				Candidate:        ReleaseInfo{Version: "2.1.0", PublishedAt: now.Add(-30 * time.Hour)},
				HasActiveTurns:   true,
				Now:              now,
			},
			wantAllow: false,
			wantSub:   "active turns",
		},
		{
			name: "within 24h soak window",
			in: AutoUpdateDecisionInput{
				Enabled:          true,
				Driver:           domain.DriverClaude,
				InstalledVersion: "2.0.5",
				Candidate:        ReleaseInfo{Version: "2.1.0", PublishedAt: now.Add(-23 * time.Hour)},
				SoakWindow:       24 * time.Hour,
				Now:              now,
			},
			wantAllow: false,
			wantSub:   "soak window",
		},
		{
			name: "broken candidate rejected",
			in: AutoUpdateDecisionInput{
				Enabled:          true,
				Driver:           domain.DriverCodex,
				InstalledVersion: "0.97.0",
				Candidate:        ReleaseInfo{Version: "0.98.0", PublishedAt: now.Add(-48 * time.Hour)},
				SoakWindow:       24 * time.Hour,
				Now:              now,
			},
			wantAllow: false,
			wantSub:   "broken",
		},
		{
			name: "missing timestamp rejected",
			in: AutoUpdateDecisionInput{
				Enabled:          true,
				Driver:           domain.DriverPi,
				InstalledVersion: "0.50.0",
				Candidate:        ReleaseInfo{Version: "0.55.0"},
				SoakWindow:       24 * time.Hour,
				Now:              now,
			},
			wantAllow: false,
			wantSub:   "timestamp",
		},
		{
			name: "eligible after 24h soak",
			in: AutoUpdateDecisionInput{
				Enabled:          true,
				Driver:           domain.DriverPi,
				InstalledVersion: "0.50.0",
				Candidate:        ReleaseInfo{Version: "0.55.0", PublishedAt: now.Add(-25 * time.Hour)},
				SoakWindow:       24 * time.Hour,
				Now:              now,
			},
			wantAllow: true,
			wantSub:   "eligible",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ShouldAutoUpdate(tc.in)
			if got.Allow != tc.wantAllow {
				t.Fatalf("Allow = %v, want %v (reason=%q)", got.Allow, tc.wantAllow, got.Reason)
			}
			if !strings.Contains(got.Reason, tc.wantSub) {
				t.Fatalf("Reason = %q, want substring %q", got.Reason, tc.wantSub)
			}
		})
	}
}
