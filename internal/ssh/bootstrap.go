package ssh

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	EndpointPrefix           = "XOCODE_SSH_ENDPOINT="
	DefaultReleaseBaseFormat = "https://github.com/tyk-swe/xocode/releases/download/v%s"
	defaultBootstrapTimeout  = 2 * time.Minute
)

type RemoteEndpoint struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
	Version int    `json:"version"`
}

type BootstrapOptions struct {
	SSHBin           string
	Target           string
	RemoteHome       string
	BinaryURL        string
	ExpectedVersion  string
	ExpectedProtocol int
	Timeout          time.Duration
}

func DefaultReleaseBaseURL(version string) string {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if v == "" {
		v = "0.1.0"
	}
	return fmt.Sprintf(DefaultReleaseBaseFormat, v)
}

func Bootstrap(ctx context.Context, opts BootstrapOptions) (ResolvedConfig, RemoteEndpoint, error) {
	resolved, err := ResolveConfig(ctx, opts.SSHBin, opts.Target)
	if err != nil {
		return ResolvedConfig{}, RemoteEndpoint{}, err
	}
	ep, err := BootstrapWithConfig(ctx, resolved, opts)
	if err != nil {
		return resolved, RemoteEndpoint{}, err
	}
	return resolved, ep, nil
}

func BootstrapWithConfig(ctx context.Context, resolved ResolvedConfig, opts BootstrapOptions) (RemoteEndpoint, error) {
	bin := cmp.Or(strings.TrimSpace(opts.SSHBin), DefaultSSHBin)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultBootstrapTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	remoteHome := strings.TrimSpace(opts.RemoteHome)
	if remoteHome == "" {
		remoteHome = "~/.xocode"
	}
	expectedVersion := strings.TrimPrefix(strings.TrimSpace(opts.ExpectedVersion), "v")
	binaryURL := strings.TrimSpace(opts.BinaryURL)
	if binaryURL == "" {
		binaryURL = DefaultReleaseBaseURL(expectedVersion)
	}
	expectedProto := ""
	if opts.ExpectedProtocol > 0 {
		expectedProto = strconv.Itoa(opts.ExpectedProtocol)
	}

	remoteCmd := fmt.Sprintf("sh -s -- %s %s %s %s",
		shellQuote(remoteHome),
		shellQuote(binaryURL),
		shellQuote(expectedVersion),
		shellQuote(expectedProto),
	)
	args := append(BaseArgs(resolved), "--", opts.Target, remoteCmd)

	cmd := exec.CommandContext(runCtx, bin, args...)
	proc.KillGroupOnCancel(cmd)
	cmd.Stdin = strings.NewReader(bootstrapPOSIXScript)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if strings.Contains(errText, "XOCODE_BOOTSTRAP_ERROR:") {
			return RemoteEndpoint{}, fmt.Errorf("remote bootstrap on %q failed: %s", opts.Target, extractBootstrapError(errText))
		}
		return RemoteEndpoint{}, ClassifyError(opts.Target, resolved, errText, err)
	}

	ep, err := parseRemoteEndpoint(stdout.String())
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("parse remote bootstrap output from %q: %w", opts.Target, err)
	}
	return ep, nil
}

func extractBootstrapError(stderr string) string {
	for line := range strings.SplitSeq(stderr, "\n") {
		if _, after, ok := strings.Cut(line, "XOCODE_BOOTSTRAP_ERROR:"); ok {
			return strings.TrimSpace(after)
		}
	}
	return firstLine(stderr)
}

func parseRemoteEndpoint(stdout string) (RemoteEndpoint, error) {
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		raw, ok := strings.CutPrefix(line, EndpointPrefix)
		if !ok {
			continue
		}
		var ep RemoteEndpoint
		if err := json.Unmarshal([]byte(raw), &ep); err != nil {
			return RemoteEndpoint{}, fmt.Errorf("decode endpoint json: %w", err)
		}
		if ep.Port <= 0 || ep.Port > 65535 {
			return RemoteEndpoint{}, fmt.Errorf("invalid remote port %d", ep.Port)
		}
		if strings.TrimSpace(ep.Token) == "" {
			return RemoteEndpoint{}, fmt.Errorf("remote endpoint missing bearer token")
		}
		return ep, nil
	}
	return RemoteEndpoint{}, fmt.Errorf("missing %s marker in remote stdout", EndpointPrefix)
}

const bootstrapPOSIXScript = `set -eu

HOME_ARG="${1:-~/.xocode}"
BINARY_URL="${2:-}"
EXPECTED_VERSION="${3:-}"
EXPECTED_PROTOCOL="${4:-}"

fail() {
	echo "XOCODE_BOOTSTRAP_ERROR: $*" >&2
	exit 1
}

case "$HOME_ARG" in
	"~") HOME_DIR="$HOME" ;;
	"~/"*) HOME_DIR="$HOME/${HOME_ARG#~/}" ;;
	*) HOME_DIR="$HOME_ARG" ;;
esac

mkdir -p "$HOME_DIR" "$HOME_DIR/bin" "$HOME_DIR/run"
chmod 700 "$HOME_DIR" "$HOME_DIR/run" 2>/dev/null || true

LOCK_FILE="$HOME_DIR/bootstrap.lock"
LOCK_DIR="$HOME_DIR/bootstrap.lock.d"
LOCK_MODE=""
TMP_DIR=""

cleanup() {
	if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR"
	fi
	if [ "$LOCK_MODE" = "mkdir" ]; then
		rm -rf "$LOCK_DIR"
	fi
}
trap cleanup EXIT INT TERM

if command -v flock >/dev/null 2>&1; then
	exec 9>"$LOCK_FILE"
	flock 9 || fail "failed to acquire bootstrap lock $LOCK_FILE"
	LOCK_MODE="flock"
else
	WAITED=0
	while ! mkdir "$LOCK_DIR" 2>/dev/null; do
		if [ -f "$LOCK_DIR/pid" ]; then
			OLD_PID="$(cat "$LOCK_DIR/pid" 2>/dev/null || true)"
			if [ -n "$OLD_PID" ] && ! kill -0 "$OLD_PID" 2>/dev/null; then
				rm -rf "$LOCK_DIR"
				continue
			fi
		fi
		WAITED=$((WAITED + 1))
		if [ "$WAITED" -ge 300 ]; then
			fail "timed out waiting for bootstrap lock $LOCK_DIR"
		fi
		sleep 0.2
	done
	echo "$$" > "$LOCK_DIR/pid"
	LOCK_MODE="mkdir"
fi

detect_platform() {
	RAW_OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
	case "$RAW_OS" in
		linux*) OS="linux" ;;
		darwin*) OS="darwin" ;;
		*) fail "unsupported remote OS: $RAW_OS" ;;
	esac
	RAW_ARCH="$(uname -m)"
	case "$RAW_ARCH" in
		x86_64|amd64) ARCH="amd64" ;;
		aarch64|arm64) ARCH="arm64" ;;
		*) fail "unsupported remote architecture: $RAW_ARCH" ;;
	esac
}

download_file() {
	URL="$1"
	DEST="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL "$URL" -o "$DEST"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "$DEST" "$URL"
	else
		fail "neither curl nor wget is available on the remote host"
	fi
}

compute_sha256() {
	FILE="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$FILE" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$FILE" | awk '{print $1}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$FILE" | awk '{print $NF}'
	else
		fail "no SHA-256 tool (sha256sum, shasum, or openssl) available on the remote host"
	fi
}

extract_expected_sha256() {
	SUM_FILE="$1"
	ASSET_NAME="$2"
	MATCH="$(awk -v asset="$ASSET_NAME" '
		NF >= 2 {
			name = $2
			sub(/^\*/, "", name)
			sub(/^.*\//, "", name)
			if (name == asset) { print tolower($1); exit }
		}
	' "$SUM_FILE")"
	if [ -n "$MATCH" ]; then
		printf '%s\n' "$MATCH"
		return 0
	fi
	BARE="$(awk 'NF == 1 && $1 ~ /^[0-9a-fA-F]{64}$/ { print tolower($1); exit }' "$SUM_FILE")"
	if [ -n "$BARE" ]; then
		printf '%s\n' "$BARE"
		return 0
	fi
	return 1
}

BIN="$HOME_DIR/bin/xocode"

binary_compatible() {
	if [ ! -x "$BIN" ]; then
		return 1
	fi
	VER_OUT="$("$BIN" __ssh-helper version --json 2>/dev/null || true)"
	if [ -z "$VER_OUT" ]; then
		return 1
	fi
	if [ -n "$EXPECTED_PROTOCOL" ]; then
		case "$VER_OUT" in
			*"\"protocol\": $EXPECTED_PROTOCOL"*|*"\"protocol\":$EXPECTED_PROTOCOL"*) ;;
			*) return 1 ;;
		esac
	fi
	if [ -n "$EXPECTED_VERSION" ]; then
		case "$VER_OUT" in
			*"\"version\": \"$EXPECTED_VERSION\""*|*"\"version\":\"$EXPECTED_VERSION\""*) ;;
			*) return 1 ;;
		esac
	fi
	return 0
}

if ! binary_compatible; then
	detect_platform
	TMP_DIR="$(mktemp -d "$HOME_DIR/bootstrap.XXXXXX")"
	ASSET="xocode_${OS}_${ARCH}.tar.gz"
	case "$BINARY_URL" in
		*.tar.gz)
			ARCHIVE_URL="$BINARY_URL"
			ASSET="$(basename "$ARCHIVE_URL")"
			BASE_DIR="${ARCHIVE_URL%/*}"
			PRIMARY_SUM_URL="${ARCHIVE_URL}.sha256"
			FALLBACK_SUM_URL="${BASE_DIR}/checksums.txt"
			;;
		*)
			CLEAN_BASE="${BINARY_URL%/}"
			ARCHIVE_URL="${CLEAN_BASE}/${ASSET}"
			PRIMARY_SUM_URL="${CLEAN_BASE}/checksums.txt"
			FALLBACK_SUM_URL="${ARCHIVE_URL}.sha256"
			;;
	esac

	ARCHIVE_PATH="$TMP_DIR/$ASSET"
	SUM_PATH="$TMP_DIR/checksum.txt"

	download_file "$ARCHIVE_URL" "$ARCHIVE_PATH" || fail "failed to download $ARCHIVE_URL"
	if ! download_file "$PRIMARY_SUM_URL" "$SUM_PATH" 2>/dev/null; then
		download_file "$FALLBACK_SUM_URL" "$SUM_PATH" || fail "failed to download SHA-256 checksum from $PRIMARY_SUM_URL or $FALLBACK_SUM_URL"
	fi

	EXPECTED_SHA="$(extract_expected_sha256 "$SUM_PATH" "$ASSET" || true)"
	if [ -z "$EXPECTED_SHA" ]; then
		fail "could not find SHA-256 entry for $ASSET in checksum file"
	fi
	ACTUAL_SHA="$(compute_sha256 "$ARCHIVE_PATH" | tr '[:upper:]' '[:lower:]')"
	if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
		fail "SHA-256 checksum mismatch for $ASSET (got $ACTUAL_SHA, want $EXPECTED_SHA)"
	fi

	EXTRACT_DIR="$TMP_DIR/extract"
	mkdir -p "$EXTRACT_DIR"
	tar -xzf "$ARCHIVE_PATH" -C "$EXTRACT_DIR" || fail "failed to extract $ASSET"

	NEW_BIN=""
	if [ -f "$EXTRACT_DIR/xocode" ]; then
		NEW_BIN="$EXTRACT_DIR/xocode"
	else
		NEW_BIN="$(find "$EXTRACT_DIR" -maxdepth 3 -type f -name xocode | head -n 1 || true)"
	fi
	if [ -z "$NEW_BIN" ] || [ ! -f "$NEW_BIN" ]; then
		fail "extracted archive $ASSET did not contain xocode binary"
	fi

	chmod 755 "$NEW_BIN"
	STAGE_BIN="$HOME_DIR/bin/.xocode.tmp.$$"
	cp "$NEW_BIN" "$STAGE_BIN"
	chmod 755 "$STAGE_BIN"
	mv -f "$STAGE_BIN" "$BIN"

	if ! binary_compatible; then
		fail "installed xocode binary at $BIN failed compatibility check"
	fi
fi

"$BIN" --home "$HOME_DIR" __ssh-helper home-owned || fail "remote home directory $HOME_DIR failed ownership check"

ENDPOINT_JSON="$("$BIN" --home "$HOME_DIR" __ssh-helper runtime-port --json 2>/dev/null || true)"
if [ -z "$ENDPOINT_JSON" ]; then
	PORT="$("$BIN" --home "$HOME_DIR" __ssh-helper pick-port)" || fail "failed to pick loopback port"
	if [ "$LOCK_MODE" = "flock" ]; then
		nohup "$BIN" --home "$HOME_DIR" serve --host 127.0.0.1 --port "$PORT" </dev/null >>"$HOME_DIR/run/server.log" 2>&1 9>&- &
	else
		nohup "$BIN" --home "$HOME_DIR" serve --host 127.0.0.1 --port "$PORT" </dev/null >>"$HOME_DIR/run/server.log" 2>&1 &
	fi
	ENDPOINT_JSON="$("$BIN" --home "$HOME_DIR" __ssh-helper wait-ready --timeout 15s --json)" || fail "remote xocode server failed to become ready (see $HOME_DIR/run/server.log)"
fi

printf 'XOCODE_SSH_ENDPOINT=%s\n' "$(printf '%s' "$ENDPOINT_JSON" | tr -d '\r\n')"
`
