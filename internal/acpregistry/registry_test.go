package acpregistry_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/tyk-swe/xocode/internal/acpregistry"
)

const agentScript = "#!/bin/sh\necho \"agent $@ $AGENT_MODE\"\n"

type archiveFile struct {
	name string
	body string
	mode int64
}

func tarGz(t *testing.T, files ...archiveFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipped(t *testing.T, files ...archiveFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		header := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		header.SetMode(os.FileMode(f.mode))
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func serve(t *testing.T, files map[string][]byte) (acpregistry.Client, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return acpregistry.Client{HTTP: srv.Client(), IndexURL: srv.URL + "/registry.json"}, srv.URL
}

func binaryAgent(base string, target acpregistry.BinaryTarget) acpregistry.Agent {
	target.Archive = base + target.Archive
	return acpregistry.Agent{
		ID:           "demo",
		Name:         "Demo Agent",
		Version:      "1.2.3",
		Distribution: acpregistry.Distribution{Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{"linux-x86_64": target}},
	}
}

func TestInstallUnpacksTheBinaryForThePlatformSoItRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	t.Parallel()
	for _, tc := range []struct {
		name    string
		archive []byte
		cmd     string
	}{
		{"tar.gz", tarGz(t, archiveFile{"pkg/bin/agent", agentScript, 0o755}, archiveFile{"pkg/README", "docs", 0o644}), "./pkg/bin/agent"},
		{"zip", zipped(t, archiveFile{"pkg/bin/agent", agentScript, 0o644}), "./pkg/bin/agent"},
		{"raw binary", []byte(agentScript), "./agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, base := serve(t, map[string][]byte{"/dl": tc.archive})
			agent := binaryAgent(base, acpregistry.BinaryTarget{
				Archive: "/dl",
				SHA256:  sha(tc.archive),
				Cmd:     tc.cmd,
				Args:    []string{"acp"},
				Env:     map[string]string{"AGENT_MODE": "on"},
			})
			agentsDir := t.TempDir()

			launch, err := client.Install(context.Background(), agent, "linux-x86_64", agentsDir)
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if launch.Kind != acpregistry.KindBinary || !strings.HasPrefix(launch.Command, filepath.Join(agentsDir, "demo", "1.2.3")+string(filepath.Separator)) {
				t.Fatalf("launch = %+v, want the binary inside the agent's version folder", launch)
			}
			cmd := exec.Command(launch.Command, launch.Args...)
			cmd.Env = append(os.Environ(), "AGENT_MODE="+launch.Env["AGENT_MODE"])
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run installed agent: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != "agent acp on" {
				t.Fatalf("installed agent printed %q", got)
			}

			again, err := client.Install(context.Background(), agent, "linux-x86_64", agentsDir)
			if err != nil || again.Command != launch.Command {
				t.Fatalf("second Install = %+v, %v; want the existing install", again, err)
			}
		})
	}
}

func TestInstallRejectsArchivesItCannotTrust(t *testing.T) {
	t.Parallel()
	good := tarGz(t, archiveFile{"agent", agentScript, 0o755})
	escaping := tarGz(t, archiveFile{"../../../escaped", "pwned", 0o644}, archiveFile{"agent", agentScript, 0o755})
	for _, tc := range []struct {
		name    string
		archive []byte
		target  acpregistry.BinaryTarget
	}{
		{"checksum mismatch", good, acpregistry.BinaryTarget{Archive: "/dl", SHA256: strings.Repeat("0", 64), Cmd: "./agent"}},
		{"entry outside the install folder", escaping, acpregistry.BinaryTarget{Archive: "/dl", Cmd: "./agent"}},
		{"command outside the archive", good, acpregistry.BinaryTarget{Archive: "/dl", Cmd: "../agent"}},
		{"command missing from the archive", good, acpregistry.BinaryTarget{Archive: "/dl", Cmd: "./other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, base := serve(t, map[string][]byte{"/dl": tc.archive})
			agentsDir := filepath.Join(t.TempDir(), "home", "agents")

			_, err := client.Install(context.Background(), binaryAgent(base, tc.target), "linux-x86_64", agentsDir)
			if err == nil {
				t.Fatal("Install succeeded, want an error")
			}
			leftovers, _ := filepath.Glob(filepath.Join(agentsDir, "demo", "*"))
			if len(leftovers) > 0 {
				t.Fatalf("a failed install left %v behind", leftovers)
			}
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(agentsDir), "escaped")); statErr == nil {
				t.Fatal("an archive entry was written outside the install folder")
			}
		})
	}
}

func TestTheRegistryIsOnlyReadOverHTTPS(t *testing.T) {
	t.Parallel()
	archive := tarGz(t, archiveFile{"agent", agentScript, 0o755})
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the client fetched %s over plain http", r.URL.Path)
		_, _ = w.Write(archive)
	}))
	t.Cleanup(plain.Close)
	redirecting := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	client := acpregistry.Client{HTTP: redirecting.Client(), IndexURL: redirecting.URL + "/registry.json"}

	for name, base := range map[string]string{"an http archive URL": plain.URL, "an https archive URL that redirects to http": redirecting.URL} {
		agentsDir := t.TempDir()
		if _, err := client.Install(context.Background(), binaryAgent(base, acpregistry.BinaryTarget{Archive: "/dl", Cmd: "./agent"}), "linux-x86_64", agentsDir); err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("Install from %s = %v, want an https error", name, err)
		}
		if _, err := os.Stat(filepath.Join(agentsDir, "demo", "1.2.3")); !os.IsNotExist(err) {
			t.Fatalf("Install from %s left an install behind: %v", name, err)
		}
	}
	if _, err := client.Index(context.Background()); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("Index redirected to http = %v, want an https error", err)
	}
}

func TestGlibcHostsUseGlibcBuildsEvenWithMuslInstalled(t *testing.T) {
	t.Parallel()
	glibcLdd := &fstest.MapFile{Data: []byte("#!/bin/bash\n# This file is part of the GNU C Library.\nRTLDLIST=/lib64/ld-linux-x86-64.so.2\n")}
	muslLdd := &fstest.MapFile{Data: []byte("#!/bin/sh\nexec /lib/ld-musl-x86_64.so.1 --list \"$@\"\n")}
	loader := &fstest.MapFile{Data: []byte("loader")}
	for _, tc := range []struct {
		name string
		root fstest.MapFS
		want bool
	}{
		{"glibc", fstest.MapFS{"usr/bin/ldd": glibcLdd, "lib64/ld-linux-x86-64.so.2": loader}, false},
		{"glibc with musl installed", fstest.MapFS{"usr/bin/ldd": glibcLdd, "lib64/ld-linux-x86-64.so.2": loader, "lib/ld-musl-x86_64.so.1": loader}, false},
		{"musl", fstest.MapFS{"usr/bin/ldd": muslLdd, "lib/ld-musl-x86_64.so.1": loader}, true},
		{"musl with the glibc compatibility loader", fstest.MapFS{"usr/bin/ldd": muslLdd, "lib/ld-musl-x86_64.so.1": loader, "lib/ld-linux-x86-64.so.2": loader}, true},
		{"musl without ldd", fstest.MapFS{"lib/ld-musl-x86_64.so.1": loader}, true},
	} {
		if got := acpregistry.UsesMusl(tc.root); got != tc.want {
			t.Errorf("%s host uses musl = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestInstallRunsPackageAgentsThroughTheirRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake runners are extensionless scripts")
	}
	bin := t.TempDir()
	for _, runner := range []string{"npx", "uvx"} {
		if err := os.WriteFile(filepath.Join(bin, runner), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	musl := acpregistry.Agent{
		ID: "pkg", Name: "Pkg", Version: "1.0.0",
		Distribution: acpregistry.Distribution{
			Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{"linux-x86_64": {Archive: "https://example.invalid/a.tgz", Cmd: "./a"}},
			NPX:    &acpregistry.PackageTarget{Package: "@scope/pkg@1.0.0", Args: []string{"--acp"}},
		},
	}
	python := acpregistry.Agent{
		ID: "py", Name: "Py", Version: "2.0.0",
		Distribution: acpregistry.Distribution{UVX: &acpregistry.PackageTarget{Package: "py-agent==2.0.0", Args: []string{"acp"}}},
	}
	for _, tc := range []struct {
		name     string
		agent    acpregistry.Agent
		platform acpregistry.Platform
		want     acpregistry.Launch
	}{
		{"npm package when no build matches the platform", musl, "linux-x86_64-musl", acpregistry.Launch{Kind: acpregistry.KindNPX, Command: "npx", Args: []string{"--yes", "@scope/pkg@1.0.0", "--acp"}}},
		{"PyPI package pinned for uvx", python, "linux-x86_64", acpregistry.Launch{Kind: acpregistry.KindUVX, Command: "uvx", Args: []string{"py-agent@2.0.0", "acp"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch, err := acpregistry.Client{}.Install(context.Background(), tc.agent, tc.platform, t.TempDir())
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if launch.Kind != tc.want.Kind || launch.Command != tc.want.Command || !slices.Equal(launch.Args, tc.want.Args) {
				t.Fatalf("launch = %+v, want %+v", launch, tc.want)
			}
		})
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := (acpregistry.Client{}).Install(context.Background(), python, "linux-x86_64", t.TempDir()); err == nil || !strings.Contains(err.Error(), "uvx") {
		t.Fatalf("Install without uvx on PATH = %v, want an error naming uvx", err)
	}
}
