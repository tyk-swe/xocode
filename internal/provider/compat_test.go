package provider

import (
	"errors"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestSatisfiesSemverRange(t *testing.T) {
	cases := []struct {
		version string
		expr    string
		want    bool
	}{
		{"1.5.12", ">=1.5.0 <2", true},
		{"2.0.0", ">=1.5.0 <2", false},
		{"v1.5.0-beta.1+build.4", ">=1.5.0 <2", true},
		{"1.4.9", ">=1.5.0 <2", false},
		{"1.4.5", "=1.4.5 || =1.4.1", true},
		{"1.4.2", "=1.4.5 || =1.4.1", false},
		{"1.2.3", "^1.2.0", true},
		{"2.0.0", "^1.2.0", false},
		{"0.2.5", "^0.2.1", true},
		{"0.3.0", "^0.2.1", false},
		{"0.0.3", "^0.0.3", true},
		{"0.0.4", "^0.0.3", false},
		{"2.1.280", ">= 2.1.280", true},
		{"not-a-version", ">=1.0.0", false},
	}
	for _, tc := range cases {
		if got := SatisfiesSemverRange(tc.version, tc.expr); got != tc.want {
			t.Errorf("SatisfiesSemverRange(%q, %q) = %v, want %v", tc.version, tc.expr, got, tc.want)
		}
	}
}

func TestCompareSemverVersions(t *testing.T) {
	if CompareSemverVersions("1.5.12", "1.5.2") <= 0 {
		t.Fatal("expected 1.5.12 > 1.5.2")
	}
	if CompareSemverVersions("1.5.0-alpha.1", "1.5.0") >= 0 {
		t.Fatal("expected prerelease < release")
	}
	if CompareSemverVersions("1.5.0-alpha.2", "1.5.0-alpha.10") >= 0 {
		t.Fatal("expected numeric prerelease 2 < 10")
	}
	if CompareSemverVersions("v1.5", "1.5.0") != 0 {
		t.Fatal("expected v1.5 == 1.5.0")
	}
}

func TestResolveCompatibilityAllProviders(t *testing.T) {
	cases := []struct {
		driver  domain.ProviderDriverKind
		version string
		status  CompatibilityStatus
	}{
		{domain.DriverCodex, "0.159.0", CompatibilitySupported},
		{domain.DriverCodex, "0.150.0", CompatibilityUnsupported},
		{domain.DriverCodex, "0.148.9", CompatibilityBroken},
		{domain.DriverClaude, "2.1.301", CompatibilitySupported},
		{domain.ProviderDriverKind("claudeAgent"), "2.1.200", CompatibilityGraceful},
		{domain.DriverClaude, "2.1.100", CompatibilityUnsupported},
		{domain.DriverAntigravity, "agy_acp_server_1.5.12-beta.1", CompatibilitySupported},
		{domain.DriverAntigravity, "1.4.5", CompatibilityBroken},
		{domain.DriverGrok, "1.0.13", CompatibilitySupported},
		{domain.DriverGrok, "1.0.12", CompatibilityBroken},
		{domain.DriverOpenCode, "2.0.18-rc.1+abc", CompatibilitySupported},
		{domain.DriverOpenCode, "2.0.5", CompatibilityUnsupported},
		{domain.DriverOpenCode, "1.14.19", CompatibilityGraceful},
		{domain.DriverOpenCode, "1.14.18", CompatibilityBroken},
		{domain.DriverKiro, "2.27.0", CompatibilitySupported},
		{domain.DriverKiro, "2.26.0", CompatibilityUnknown},
		{domain.DriverPi, "0.84.3", CompatibilitySupported},
		{domain.DriverPi, "0.84.2", CompatibilityBroken},
		{domain.DriverMuse, "1.4.2-R12.3", CompatibilitySupported},
		{domain.DriverMuse, "1.4.1-R1", CompatibilityUnknown},
		{domain.DriverFx, "0.0.13", CompatibilitySupported},
		{domain.DriverFx, "0.0.12", CompatibilityUnsupported},
		{domain.ProviderDriverKind("cursor"), "2026.05.09-deadbeef", CompatibilitySupported},
		{domain.ProviderDriverKind("cursor"), "2026.05.01-deadbeef", CompatibilityUnknown},
	}

	for _, tc := range cases {
		adv := ResolveCompatibility(tc.driver, tc.version)
		if adv == nil {
			t.Fatalf("ResolveCompatibility(%q, %q) returned nil", tc.driver, tc.version)
		}
		if adv.Status != tc.status {
			t.Errorf("ResolveCompatibility(%q, %q).Status = %q, want %q", tc.driver, tc.version, adv.Status, tc.status)
		}
		if tc.status == CompatibilityBroken && !strings.Contains(adv.Message, "incompatible") {
			t.Errorf("expected broken message for %q %q, got %q", tc.driver, tc.version, adv.Message)
		}
	}

	brokenAdv := ResolveCompatibility(domain.DriverAntigravity, "1.4.0")
	err := BrokenRuntimeError(domain.DriverAntigravity, "Antigravity", "1.4.0", brokenAdv, "Run agy update")
	if err == nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected BrokenRuntimeError wrapping ErrUnsupported, got %v", err)
	}
	if !strings.Contains(err.Message, "Run agy update to >=1.5.12 <2") {
		t.Fatalf("unexpected broken detail: %q", err.Message)
	}

	okAdv := ResolveCompatibility(domain.DriverAntigravity, "1.5.12")
	if err := BrokenRuntimeError(domain.DriverAntigravity, "Antigravity", "1.5.12", okAdv, ""); err != nil {
		t.Fatalf("expected nil error for supported version, got %v", err)
	}
}
