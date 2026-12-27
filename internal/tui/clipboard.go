package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/proc"
)

var (
	ErrNoClipboardImage = errors.New("clipboard does not contain an image")
	ErrNoClipboardTool  = errors.New("no clipboard image tool found")
)

const (
	clipboardReadTimeout    = 5 * time.Second
	maxClipboardImageBytes  = domain.MaxImageAttachmentBytes
	maxClipboardOutputBytes = ((maxClipboardImageBytes + 1 + 2) / 3 * 4) + 1024
)

type ClipboardImageReader interface {
	ReadImage(ctx context.Context) ([]byte, error)
}

type clipboardStore struct {
	mu     sync.Mutex
	reader ClipboardImageReader
	dir    string
	seq    int
	closed bool
}

func newClipboardStore(reader ClipboardImageReader) *clipboardStore {
	if reader == nil {
		reader = defaultPlatformClipboardReader()
	}
	return &clipboardStore{reader: reader}
}

func (s *clipboardStore) stageImage(ctx context.Context) (string, error) {
	data, err := s.reader.ReadImage(ctx)
	if err != nil {
		return "", err
	}
	ext, err := validateClipboardImage(data)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", context.Canceled
	}
	if s.dir == "" {
		dir, err := os.MkdirTemp("", "xocode-clipboard-*")
		if err != nil {
			return "", fmt.Errorf("create clipboard temp directory: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("secure clipboard temp directory: %w", err)
		}
		s.dir = dir
	}

	s.seq++
	path := filepath.Join(s.dir, fmt.Sprintf("clipboard-%d%s", s.seq, ext))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create staged clipboard image: %w", err)
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("write staged clipboard image: %w", err)
	}
	return path, nil
}

func (s *clipboardStore) ownsPath(path string) bool {
	if s == nil || path == "" {
		return false
	}
	s.mu.Lock()
	dir := s.dir
	s.mu.Unlock()
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (s *clipboardStore) close() {
	s.mu.Lock()
	dir := s.dir
	s.dir = ""
	s.closed = true
	s.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func validateClipboardImage(data []byte) (string, error) {
	if len(data) == 0 {
		return "", ErrNoClipboardImage
	}
	if len(data) > maxClipboardImageBytes {
		return "", fmt.Errorf("clipboard image is larger than the %d MiB image limit", maxClipboardImageBytes>>20)
	}
	switch http.DetectContentType(data) {
	case "image/png":
		return ".png", nil
	case "image/jpeg":
		return ".jpg", nil
	case "image/gif":
		return ".gif", nil
	case "image/webp":
		return ".webp", nil
	default:
		return "", ErrNoClipboardImage
	}
}

type platformClipboardReader struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
	isWSL    func() bool
	timeout  time.Duration
}

func defaultPlatformClipboardReader() platformClipboardReader {
	r := platformClipboardReader{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		lookPath: exec.LookPath,
		timeout:  clipboardReadTimeout,
	}
	r.run = r.execCommand
	r.isWSL = r.detectWSL
	return r
}

func (r platformClipboardReader) ReadImage(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch r.goos {
	case "darwin":
		return r.readDarwin(ctx)
	case "windows":
		return r.readWindows(ctx)
	case "linux":
		return r.readLinux(ctx)
	default:
		return nil, fmt.Errorf("%w on %s", ErrNoClipboardTool, r.goos)
	}
}

func (r platformClipboardReader) readDarwin(ctx context.Context) ([]byte, error) {
	tried := false
	if path, err := r.lookPath("pngpaste"); err == nil {
		tried = true
		data, runErr := r.run(ctx, path, "-")
		if runErr == nil && len(data) > 0 {
			return data, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
	}
	if path, err := r.lookPath("osascript"); err == nil {
		tried = true
		data, runErr := r.readDarwinOSAScript(ctx, path)
		if runErr == nil && len(data) > 0 {
			return data, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
	}
	if !tried {
		return nil, fmt.Errorf("%w (install pngpaste or ensure osascript is available)", ErrNoClipboardTool)
	}
	return nil, ErrNoClipboardImage
}

const darwinOSAScript = `on run argv
	set imgData to the clipboard as «class PNGf»
	set f to open for access POSIX file (item 1 of argv) with write permission
	try
		set eof of f to 0
		write imgData to f
	on error errMsg number errNum
		close access f
		error errMsg number errNum
	end try
	close access f
end run`

func (r platformClipboardReader) readDarwinOSAScript(ctx context.Context, osascriptPath string) ([]byte, error) {
	tmp, err := os.CreateTemp("", "xocode-osascript-*.png")
	if err != nil {
		return nil, fmt.Errorf("create osascript temp file: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, err := r.run(ctx, osascriptPath, "-e", darwinOSAScript, "--", tmpPath); err != nil {
		return nil, err
	}
	file, err := os.Open(tmpPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, maxClipboardImageBytes+1))
}

func (r platformClipboardReader) readLinux(ctx context.Context) ([]byte, error) {
	type toolSpec struct {
		name string
		args []string
	}
	wlPaste := toolSpec{name: "wl-paste", args: []string{"--no-newline", "--type", "image/png"}}
	xclip := toolSpec{name: "xclip", args: []string{"-selection", "clipboard", "-t", "image/png", "-o"}}

	candidates := []toolSpec{xclip, wlPaste}
	if r.getenv("WAYLAND_DISPLAY") != "" {
		candidates = []toolSpec{wlPaste, xclip}
	}

	tried := false
	for _, candidate := range candidates {
		path, err := r.lookPath(candidate.name)
		if err != nil {
			continue
		}
		tried = true
		data, runErr := r.run(ctx, path, candidate.args...)
		if runErr == nil && len(data) > 0 {
			return data, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
	}

	if r.isWSL != nil && r.isWSL() {
		if path, err := r.lookPath("powershell.exe"); err == nil {
			tried = true
			data, runErr := r.readPowerShell(ctx, path)
			if runErr == nil && len(data) > 0 {
				return data, nil
			}
			if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
				return nil, runErr
			}
		}
	}

	if !tried {
		return nil, fmt.Errorf("%w (install wl-paste or xclip)", ErrNoClipboardTool)
	}
	return nil, ErrNoClipboardImage
}

func (r platformClipboardReader) readWindows(ctx context.Context) ([]byte, error) {
	for _, name := range []string{"powershell.exe", "pwsh.exe"} {
		path, err := r.lookPath(name)
		if err != nil {
			continue
		}
		data, runErr := r.readPowerShell(ctx, path)
		if runErr == nil && len(data) > 0 {
			return data, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
		return nil, ErrNoClipboardImage
	}
	return nil, fmt.Errorf("%w (powershell.exe not found)", ErrNoClipboardTool)
}

const windowsPowerShellScript = `Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$img = [System.Windows.Forms.Clipboard]::GetImage()
if ($null -eq $img) { exit 1 }
$ms = New-Object System.IO.MemoryStream
try {
	$img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png)
	[Convert]::ToBase64String($ms.ToArray())
} finally {
	$ms.Dispose()
	$img.Dispose()
}`

func (r platformClipboardReader) readPowerShell(ctx context.Context, psPath string) ([]byte, error) {
	out, err := r.run(ctx, psPath, "-NoProfile", "-NonInteractive", "-STA", "-Command", windowsPowerShellScript)
	if err != nil {
		return nil, err
	}
	encoded := strings.TrimSpace(string(out))
	if encoded == "" {
		return nil, ErrNoClipboardImage
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, ErrNoClipboardImage
	}
	return decoded, nil
}

func (r platformClipboardReader) execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	timeout := r.timeout
	if timeout <= 0 {
		timeout = clipboardReadTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, name, args...)
	proc.KillGroupOnCancel(cmd)
	stdout := &proc.CappedBuffer{Limit: maxClipboardOutputBytes}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cmdCtx.Err() != nil {
			return nil, fmt.Errorf("read clipboard with %s: %w", filepath.Base(name), cmdCtx.Err())
		}
		return nil, err
	}
	return []byte(stdout.String()), nil
}

func (r platformClipboardReader) detectWSL() bool {
	if r.getenv("WSL_DISTRO_NAME") != "" || r.getenv("WSL_INTEROP") != "" {
		return true
	}
	version, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(version)), "microsoft")
}
