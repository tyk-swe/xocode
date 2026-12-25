package acpregistry_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/acpregistry"
)

func TestInferInstalledVersionAndComparison(t *testing.T) {
	t.Parallel()

	agentsDir := filepath.Join("/home", "user", ".xocode", "agents")

	if got := acpregistry.InferInstalledVersion("demo", "1.2.3", filepath.Join(agentsDir, "demo", "0.9.0", "bin", "demo"), nil, agentsDir); got != "1.2.3" {
		t.Fatalf("expected explicit version 1.2.3, got %q", got)
	}

	if got := acpregistry.InferInstalledVersion("demo", "", filepath.Join(agentsDir, "demo", "1.4.0", "demo"), nil, agentsDir); got != "1.4.0" {
		t.Fatalf("expected path version 1.4.0, got %q", got)
	}

	if got := acpregistry.InferInstalledVersion("npm-agent", "", "npx", []string{"-y", "@scope/agent@2.1.0", "--acp"}, agentsDir); got != "2.1.0" {
		t.Fatalf("expected npx version 2.1.0, got %q", got)
	}

	if got := acpregistry.InferInstalledVersion("py-agent", "", "uvx", []string{"my-agent==0.8.2", "acp"}, agentsDir); got != "0.8.2" {
		t.Fatalf("expected uvx version 0.8.2, got %q", got)
	}

	cases := []struct {
		latest, installed string
		want              bool
	}{
		{"1.0.1", "1.0.0", true},
		{"1.1.0", "1.0.0", true},
		{"2.0.0", "1.0.0", true},
		{"1.2.0", "v1.2.0", false},
		{"1.2.0", "1.2.1", false},
		{"1.2.0", "1.2.0-rc.1", true},
		{"1.2.0-rc.1", "1.2.0", false},
		{"1.0.0-alpha.10", "1.0.0-alpha.2", true},
		{"1.0.0-alpha.2", "1.0.0-alpha.10", false},
		{"1.0.0-alpha.1", "1.0.0-alpha", true},
		{"1.0.0-alpha.beta", "1.0.0-alpha.1", true},
		{"1.0.0-beta.11", "1.0.0-beta.2", true},
		{"1.0.0-alpha", "1.0.0-1", true},
		{"1.0.0-1", "1.0.0-alpha", false},
		{"1.0.0", "", true},
		{"", "1.0.0", false},
	}
	for _, tc := range cases {
		if got := acpregistry.IsNewerVersion(tc.latest, tc.installed); got != tc.want {
			t.Errorf("IsNewerVersion(%q, %q) = %v, want %v", tc.latest, tc.installed, got, tc.want)
		}
	}

	if !acpregistry.IsManagedInstall("demo", "1.0.0", "/opt/homebrew/bin/demo", agentsDir) {
		t.Fatalf("expected explicit RegistryVersion to count as managed install")
	}
	if !acpregistry.IsManagedInstall("demo", "", filepath.Join(agentsDir, "demo", "1.0.0", "demo"), agentsDir) {
		t.Fatalf("expected binary under agentsDir to count as managed install")
	}
	if acpregistry.IsManagedInstall("demo", "", "/opt/homebrew/bin/demo", agentsDir) {
		t.Fatalf("expected local homebrew binary without RegistryVersion not to count as managed install")
	}
	if acpregistry.IsManagedInstall("demo", "", "npx", agentsDir) {
		t.Fatalf("expected manual npx command without RegistryVersion not to count as managed install")
	}
}

func TestCheckUpdatesAndUpgradeBinaryNpxUvx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script binary test")
	}

	bin := t.TempDir()
	for _, runner := range []string{"npx", "uvx"} {
		if err := os.WriteFile(filepath.Join(bin, runner), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	v2Archive := tarGz(t, archiveFile{"bin/demo", "#!/bin/sh\necho v2\n", 0o755})
	v2SHA := sha(v2Archive)
	platform := acpregistry.HostPlatform()

	files := map[string][]byte{
		"/demo-v2.tar.gz": v2Archive,
	}
	client, base := serve(t, files)

	idx := acpregistry.Index{
		Version: "1",
		Agents: []acpregistry.Agent{
			{
				ID:      "demo-bin",
				Name:    "Demo Binary",
				Version: "2.0.0",
				Distribution: acpregistry.Distribution{
					Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
						platform: {
							Archive: base + "/demo-v2.tar.gz",
							Cmd:     "./bin/demo",
							SHA256:  v2SHA,
						},
					},
				},
			},
			{
				ID:      "demo-npx",
				Name:    "Demo NPX",
				Version: "3.1.0",
				Distribution: acpregistry.Distribution{
					NPX: &acpregistry.PackageTarget{Package: "@acme/demo-npx@3.1.0", Args: []string{"--acp"}},
				},
			},
			{
				ID:      "demo-uvx",
				Name:    "Demo UVX",
				Version: "0.5.0",
				Distribution: acpregistry.Distribution{
					UVX: &acpregistry.PackageTarget{Package: "demo-uvx==0.5.0", Args: []string{"acp"}},
				},
			},
		},
	}
	rawReg, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	files["/registry.json"] = rawReg

	agentsDir := filepath.Join(t.TempDir(), "agents")
	installed := []acpregistry.InstalledAgent{
		{ID: "demo-bin", Version: "1.0.0", Command: filepath.Join(agentsDir, "demo-bin", "1.0.0", "bin", "demo")},
		{ID: "demo-npx", Version: "3.0.0", Command: "npx", Args: []string{"-y", "@acme/demo-npx@3.0.0", "--acp"}},
		{ID: "demo-uvx", Version: "0.5.0", Command: "uvx", Args: []string{"demo-uvx==0.5.0", "acp"}},
	}

	statuses := acpregistry.CheckUpdates(idx, installed, platform, agentsDir)
	if len(statuses) != 3 {
		t.Fatalf("expected 3 statuses, got %d", len(statuses))
	}
	if !statuses[0].UpdateAvailable || !statuses[1].UpdateAvailable || statuses[2].UpdateAvailable {
		t.Fatalf("unexpected update availability: %+v", statuses)
	}

	// Upgrade binary with SHA-256 verification and atomic staging replacement.
	binAgent := idx.Agents[0]
	res, err := client.Upgrade(context.Background(), binAgent, platform, agentsDir)
	if err != nil {
		t.Fatalf("Upgrade binary: %v", err)
	}
	if !strings.Contains(res.Command, filepath.Join("demo-bin", "2.0.0")) {
		t.Fatalf("unexpected upgraded binary path: %q", res.Command)
	}
	if _, err := os.Stat(res.Command); err != nil {
		t.Fatalf("upgraded binary missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "demo-bin", ".2.0.0.staging")); !os.IsNotExist(err) {
		t.Fatalf("staging directory should not remain after atomic replace")
	}

	// Tampered SHA-256 must fail upgrade.
	badAgent := binAgent
	badTarget := binAgent.Distribution.Binary[platform]
	badTarget.SHA256 = strings.Repeat("0", 64)
	badAgent.Distribution.Binary = map[acpregistry.Platform]acpregistry.BinaryTarget{platform: badTarget}
	badAgent.Version = "2.0.1"
	if _, err := client.Upgrade(context.Background(), badAgent, platform, agentsDir); err == nil {
		t.Fatalf("expected SHA-256 mismatch to fail upgrade")
	}

	// Upgrade npx and uvx.
	npxRes, err := client.Upgrade(context.Background(), idx.Agents[1], platform, agentsDir)
	if err != nil {
		t.Fatalf("Upgrade npx: %v", err)
	}
	if npxRes.Command != "npx" || len(npxRes.Args) < 2 || npxRes.Args[1] != "@acme/demo-npx@3.1.0" {
		t.Fatalf("unexpected npx upgrade result: %+v", npxRes)
	}

	uvxRes, err := client.Upgrade(context.Background(), idx.Agents[2], platform, agentsDir)
	if err != nil {
		t.Fatalf("Upgrade uvx: %v", err)
	}
	if uvxRes.Command != "uvx" || len(uvxRes.Args) < 1 || uvxRes.Args[0] != "demo-uvx@0.5.0" {
		t.Fatalf("unexpected uvx upgrade result: %+v", uvxRes)
	}
}
