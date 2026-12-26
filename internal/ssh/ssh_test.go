package ssh

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResolveConfigParsesSSHConfigAndControlMaster(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh script test")
	}

	dir := t.TempDir()
	fakeSSH := filepath.Join(dir, "ssh")
	script := `#!/bin/sh
if [ "$1" = "-G" ]; then
	cat <<'EOF'
hostname 10.42.0.9
user dev
port 2222
identityfile ~/.ssh/id_ed25519
identityfile ~/.ssh/id_work
proxyjump bastion.internal
controlmaster auto
controlpath /tmp/cm-devbox.sock
EOF
	exit 0
fi
if [ "$1" = "-O" ] && [ "$2" = "check" ]; then
	if [ -f "` + filepath.Join(dir, "mux-alive") + `" ]; then
		exit 0
	fi
	exit 255
fi
exit 1
`
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := ResolveConfig(t.Context(), fakeSSH, "devbox")
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	if cfg.HostName != "10.42.0.9" || cfg.User != "dev" || cfg.Port != 2222 {
		t.Fatalf("unexpected resolved host/user/port: %+v", cfg)
	}
	if cfg.ProxyJump != "bastion.internal" {
		t.Fatalf("ProxyJump = %q, want bastion.internal", cfg.ProxyJump)
	}
	if len(cfg.IdentityFiles) != 2 {
		t.Fatalf("IdentityFiles = %v, want 2 entries", cfg.IdentityFiles)
	}
	if cfg.ControlMasterAlive {
		t.Fatal("expected ControlMasterAlive=false when mux-alive marker is absent")
	}

	deadArgs := BaseArgs(cfg)
	if !slices.Contains(deadArgs, "BatchMode=yes") || !slices.Contains(deadArgs, "RequestTTY=no") || !slices.Contains(deadArgs, "RemoteCommand=none") {
		t.Fatalf("BaseArgs missing non-interactive options: %v", deadArgs)
	}
	if !slices.Contains(deadArgs, "ControlPath=none") {
		t.Fatalf("expected ControlPath=none when ControlMaster is not alive: %v", deadArgs)
	}

	if err := os.WriteFile(filepath.Join(dir, "mux-alive"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	aliveCfg, err := ResolveConfig(t.Context(), fakeSSH, "devbox")
	if err != nil {
		t.Fatalf("ResolveConfig (alive mux): %v", err)
	}
	if !aliveCfg.ControlMasterAlive {
		t.Fatal("expected ControlMasterAlive=true when ssh -O check succeeds")
	}
	aliveArgs := BaseArgs(aliveCfg)
	if slices.Contains(aliveArgs, "ControlPath=none") {
		t.Fatalf("expected ControlPath to be preserved when ControlMaster is alive: %v", aliveArgs)
	}
}

func TestClassifyErrorActionableMessages(t *testing.T) {
	t.Parallel()

	cfg := ResolvedConfig{Target: "devbox", HostName: "10.0.0.5", Port: 2222, ProxyJump: "bastion"}
	for _, tc := range []struct {
		name     string
		stderr   string
		wantKind ErrorKind
		wantSub  string
	}{
		{
			name:     "unknown host key",
			stderr:   "Host key verification failed.",
			wantKind: ErrKindHostKey,
			wantSub:  "ssh devbox",
		},
		{
			name:     "changed host key",
			stderr:   "WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!",
			wantKind: ErrKindHostKey,
			wantSub:  "ssh-keygen -R",
		},
		{
			name:     "auth failure",
			stderr:   "dev@10.0.0.5: Permission denied (publickey).",
			wantKind: ErrKindAuth,
			wantSub:  "ssh-add",
		},
		{
			name:     "connection refused",
			stderr:   "ssh: connect to host 10.0.0.5 port 2222: Connection refused",
			wantKind: ErrKindConnectivity,
			wantSub:  "ProxyJump bastion",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ClassifyError("devbox", cfg, tc.stderr, errors.New("exit status 255"))
			var ce *ClassifiedError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *ClassifiedError, got %T", err)
			}
			if ce.Kind != tc.wantKind {
				t.Fatalf("Kind = %q, want %q (msg=%q)", ce.Kind, tc.wantKind, ce.Message)
			}
			if !strings.Contains(ce.Message, tc.wantSub) {
				t.Fatalf("Message %q missing %q", ce.Message, tc.wantSub)
			}
		})
	}
}

func TestBootstrapFreshInstallChecksumVerificationAndConcurrentReuse(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bootstrap script test")
	}

	tmp := t.TempDir()
	fakeBinPath := filepath.Join(tmp, "xocode-fake")
	fakeBinScript := `#!/bin/sh
set -eu
HOME_DIR="$HOME/.xocode"
if [ "${1:-}" = "--home" ]; then
	HOME_DIR="$2"
	shift 2
fi
CMD="${1:-}"
shift || true
case "$CMD" in
	__ssh-helper)
		SUB="${1:-}"
		shift || true
		case "$SUB" in
			version)
				printf '{"version":"0.1.0","protocol":6,"os":"%s","arch":"%s"}\n' "` + runtime.GOOS + `" "` + runtime.GOARCH + `"
				;;
			home-owned)
				mkdir -p "$HOME_DIR"
				printf '{"home":"%s","owned":true}\n' "$HOME_DIR"
				;;
			pick-port)
				echo 43210
				;;
			runtime-port)
				if [ -f "$HOME_DIR/run/server.json" ]; then
					PID="$(awk -F'"pid":' '{print $2}' "$HOME_DIR/run/server.json" | awk -F'[,}]' '{print $1}')"
					if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
						cat "$HOME_DIR/run/server.json"
						exit 0
					fi
				fi
				exit 1
				;;
			wait-ready)
				I=0
				while [ "$I" -lt 100 ]; do
					if [ -f "$HOME_DIR/run/server.json" ]; then
						cat "$HOME_DIR/run/server.json"
						exit 0
					fi
					I=$((I + 1))
					sleep 0.05
				done
				exit 1
				;;
		esac
		;;
	serve)
		PORT=43210
		while [ "$#" -gt 0 ]; do
			case "$1" in
				--port) PORT="$2"; shift 2 ;;
				*) shift ;;
			esac
		done
		mkdir -p "$HOME_DIR/run"
		printf '{"host":"127.0.0.1","port":%s,"token":"test-bearer-token","pid":%s,"version":6}\n' "$PORT" "$$" > "$HOME_DIR/run/server.json"
		sleep 30
		;;
esac
`
	if err := os.WriteFile(fakeBinPath, []byte(fakeBinScript), 0o755); err != nil {
		t.Fatal(err)
	}

	archiveBytes := buildTarGz(t, "xocode", []byte(fakeBinScript))
	sum := sha256.Sum256(archiveBytes)
	goodSHA := hex.EncodeToString(sum[:])
	badSHA := strings.Repeat("0", 64)
	assetName := fmt.Sprintf("xocode_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	var mu sync.Mutex
	serveSHA := badSHA
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curSHA := serveSHA
		mu.Unlock()
		switch r.URL.Path {
		case "/" + assetName:
			mu.Lock()
			downloads++
			mu.Unlock()
			_, _ = w.Write(archiveBytes)
		case "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", curSHA, assetName)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	fakeSSH := filepath.Join(tmp, "ssh")
	sshShim := `#!/bin/sh
if [ "$1" = "-G" ]; then
	echo "hostname 127.0.0.1"
	echo "user tester"
	echo "port 22"
	echo "controlpath none"
	exit 0
fi
while [ "$#" -gt 0 ]; do
	if [ "$1" = "--" ]; then
		shift 2
		break
	fi
	shift
done
exec sh -c "$1"
`
	if err := os.WriteFile(fakeSSH, []byte(sshShim), 0o755); err != nil {
		t.Fatal(err)
	}

	remoteHome := filepath.Join(tmp, "remote-home")
	t.Cleanup(func() {
		raw, err := os.ReadFile(filepath.Join(remoteHome, "run", "server.json"))
		if err == nil {
			if ep, parseErr := parseRemoteEndpoint(EndpointPrefix + string(raw)); parseErr == nil && ep.PID > 0 {
				if p, findErr := os.FindProcess(ep.PID); findErr == nil {
					_ = p.Kill()
				}
			}
		}
	})

	_, _, err := Bootstrap(t.Context(), BootstrapOptions{
		SSHBin:           fakeSSH,
		Target:           "devbox",
		RemoteHome:       remoteHome,
		BinaryURL:        srv.URL,
		ExpectedVersion:  "0.1.0",
		ExpectedProtocol: 6,
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected SHA-256 checksum mismatch error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(remoteHome, "bin", "xocode")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no binary installed after checksum mismatch, stat err=%v", statErr)
	}

	mu.Lock()
	serveSHA = goodSHA
	downloads = 0
	mu.Unlock()

	var wg sync.WaitGroup
	results := make([]RemoteEndpoint, 3)
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, ep, bootErr := Bootstrap(t.Context(), BootstrapOptions{
				SSHBin:           fakeSSH,
				Target:           "devbox",
				RemoteHome:       remoteHome,
				BinaryURL:        srv.URL,
				ExpectedVersion:  "0.1.0",
				ExpectedProtocol: 6,
			})
			results[idx] = ep
			errs[idx] = bootErr
		}(i)
	}
	wg.Wait()

	for i, bootErr := range errs {
		if bootErr != nil {
			t.Fatalf("concurrent bootstrap[%d] failed: %v", i, bootErr)
		}
	}
	for i := 1; i < len(results); i++ {
		if results[i].PID != results[0].PID || results[i].Port != results[0].Port || results[i].Token != results[0].Token {
			t.Fatalf("concurrent bootstraps did not reuse single server: [0]=%+v [%d]=%+v", results[0], i, results[i])
		}
	}
	mu.Lock()
	dlCount := downloads
	mu.Unlock()
	if dlCount != 1 {
		t.Fatalf("expected exactly 1 download under bootstrap lock, got %d", dlCount)
	}
}

func TestStartForwardOpensLocalPortAndClosesCleanly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake tunnel test")
	}

	backend, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	backendPort := backend.Addr().(*net.TCPAddr).Port

	tmp := t.TempDir()
	fakeSSH := filepath.Join(tmp, "ssh")
	pidFile := filepath.Join(tmp, "tunnel.pid")
	sshScript := `#!/bin/sh
echo "$$" > "` + pidFile + `"
SPEC=""
while [ "$#" -gt 0 ]; do
	if [ "$1" = "-L" ]; then
		SPEC="$2"
		shift 2
		continue
	fi
	shift
done
LOCAL_PORT="$(echo "$SPEC" | cut -d: -f2)"
exec python3 -c '
import socket, signal, sys
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", int(sys.argv[1])))
s.listen(5)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
while True:
    c, _ = s.accept()
    c.close()
' "$LOCAL_PORT"
`
	if err := os.WriteFile(fakeSSH, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}

	tun, err := StartForward(t.Context(), ResolvedConfig{Target: "devbox", HostName: "127.0.0.1", Port: 22}, RemoteEndpoint{
		Host:    "127.0.0.1",
		Port:    backendPort,
		Token:   "tok",
		PID:     999,
		Version: 6,
	}, TunnelOptions{
		SSHBin:       fakeSSH,
		Target:       "devbox",
		ReadyTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartForward: %v", err)
	}
	if !tun.Alive() || tun.LocalPort() <= 0 {
		t.Fatalf("expected live tunnel with local port, alive=%v port=%d", tun.Alive(), tun.LocalPort())
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-tun.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel process did not exit after Close")
	}
	if tun.Alive() {
		t.Fatal("expected Alive()=false after Close")
	}
	if err := exec.Command("kill", "-0", fmt.Sprintf("%d", tun.PID())).Run(); err == nil {
		t.Fatalf("orphan ssh tunnel pid %d still running after Close", tun.PID())
	}
}

func buildTarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
