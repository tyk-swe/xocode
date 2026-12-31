package provider

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestParseAndCompareSemver(t *testing.T) {
	t.Parallel()

	v, ok := ExtractSemver("2.1.305 (Claude Code)")
	if !ok || v.String() != "2.1.305" {
		t.Fatalf("ExtractSemver(claude) = (%v, %v), want 2.1.305", v, ok)
	}
	v, ok = ExtractSemver("codex-cli v0.156.0-rc.1+build.42")
	if !ok || v.String() != "0.156.0-rc.1+build.42" {
		t.Fatalf("ExtractSemver(codex) = (%v, %v)", v, ok)
	}
	bigV, ok := ExtractSemver("codex-cli 18446744073709551616.0.0")
	if !ok || bigV.String() != "18446744073709551616.0.0" {
		t.Fatalf("ExtractSemver(big) = (%v, %v)", bigV, ok)
	}

	a, _ := ParseSemver("1.2.3-alpha.1")
	b, _ := ParseSemver("1.2.3-alpha.2")
	c, _ := ParseSemver("1.2.3-beta.1")
	d, _ := ParseSemver("1.2.3")
	if CompareSemver(a, b) >= 0 || CompareSemver(b, c) >= 0 || CompareSemver(c, d) >= 0 {
		t.Fatalf("unexpected prerelease ordering: %s < %s < %s < %s", a, b, c, d)
	}
	if CompareSemver(bigV, d) <= 0 {
		t.Fatalf("expected big semver %s > %s", bigV, d)
	}
}

func TestEvaluateCompatibilityRatingsAndHomebrewHint(t *testing.T) {
	t.Parallel()

	for _, driver := range []domain.ProviderDriverKind{domain.DriverClaude, domain.DriverCodex, domain.DriverPi} {
		policy, ok := CompatibilityPolicyFor(driver)
		if !ok {
			t.Fatalf("missing compatibility policy for %s", driver)
		}

		supportedVer := Semver{Major: policy.MinSupported.Major, Minor: policy.MinSupported.Minor + 1, Patch: 0}.String()
		gotSup := EvaluateCompatibilityWithPolicy(policy, supportedVer, "/usr/local/bin/"+string(policy.InstanceID))
		if gotSup.Status != CompatibilitySupported {
			t.Fatalf("%s %s: status = %s, want supported", driver, supportedVer, gotSup.Status)
		}
		if gotSup.PackageManagerHint != "" {
			t.Fatalf("%s non-homebrew path unexpectedly emitted hint: %q", driver, gotSup.PackageManagerHint)
		}

		gracefulVer := policy.MinGraceful.String()
		gotGrace := EvaluateCompatibilityWithPolicy(policy, gracefulVer, "/opt/homebrew/bin/"+string(policy.InstanceID))
		if gotGrace.Status != CompatibilityGraceful {
			t.Fatalf("%s %s: status = %s, want graceful", driver, gracefulVer, gotGrace.Status)
		}
		if !strings.Contains(gotGrace.PackageManagerHint, "brew update && brew upgrade "+policy.HomebrewFormula) {
			t.Fatalf("%s homebrew hint missing refresh command: %q", driver, gotGrace.PackageManagerHint)
		}

		if len(policy.BrokenRanges) > 0 {
			brokenVer := policy.BrokenRanges[0].Min.String()
			gotBroken := EvaluateCompatibilityWithPolicy(policy, brokenVer, "/opt/homebrew/bin/"+string(policy.InstanceID))
			if gotBroken.Status != CompatibilityBroken || !gotBroken.Status.BlocksExecution() {
				t.Fatalf("%s %s: status = %s, want broken", driver, brokenVer, gotBroken.Status)
			}
			if !strings.Contains(gotBroken.Remediation, "xocode provider upgrade "+string(policy.InstanceID)) {
				t.Fatalf("%s broken remediation missing upgrade command: %q", driver, gotBroken.Remediation)
			}
		}

		gotUnsup := EvaluateCompatibilityWithPolicy(policy, "0.0.1", "/usr/bin/"+string(policy.InstanceID))
		if gotUnsup.Status != CompatibilityUnsupported || !gotUnsup.Status.BlocksExecution() {
			t.Fatalf("%s 0.0.1: status = %s, want unsupported", driver, gotUnsup.Status)
		}
	}
}

func TestProbeCLIEvaluatesSemverCompatibility(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix sh")
	}
	t.Parallel()

	dir := t.TempDir()
	writeFakeCLI := func(name, versionOut string) string {
		path := filepath.Join(dir, name)
		script := "#!/bin/sh\necho '" + versionOut + "'\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake CLI: %v", err)
		}
		return path
	}

	unsupportedBin := writeFakeCLI("claude-old", "0.5.0 (Claude Code)")
	resOld := ProbeCLI(context.Background(), ProbeCLISpec{
		InstanceID:  "claude",
		Driver:      domain.DriverClaude,
		DisplayName: "Claude Code",
		CLIName:     "Claude",
		Binary:      unsupportedBin,
	})
	if !resOld.Installed || resOld.Available {
		t.Fatalf("expected unsupported CLI Installed=true Available=false, got %+v", resOld)
	}
	if resOld.Compatibility != CompatibilityUnsupported {
		t.Fatalf("expected compatibility=unsupported, got %q", resOld.Compatibility)
	}
	if !strings.Contains(resOld.Remediation, "xocode provider upgrade claude") {
		t.Fatalf("expected upgrade remediation, got %q", resOld.Remediation)
	}

	supportedBin := writeFakeCLI("claude-ok", "2.1.305 (Claude Code)")
	resOK := ProbeCLI(context.Background(), ProbeCLISpec{
		InstanceID:  "claude",
		Driver:      domain.DriverClaude,
		DisplayName: "Claude Code",
		CLIName:     "Claude",
		Binary:      supportedBin,
	})
	if !resOK.Installed || !resOK.Available || resOK.Compatibility != CompatibilitySupported {
		t.Fatalf("expected supported CLI available, got %+v", resOK)
	}
}
