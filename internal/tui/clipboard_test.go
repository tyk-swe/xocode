package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
)

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

type fakeClipboardReader struct {
	data []byte
	err  error
}

func (f fakeClipboardReader) ReadImage(context.Context) ([]byte, error) {
	return f.data, f.err
}

func TestPlatformClipboardReaderToolSelection(t *testing.T) {
	t.Parallel()
	samplePNG := testPNGBytes(t)
	sampleB64 := []byte(base64.StdEncoding.EncodeToString(samplePNG))

	t.Run("darwin prefers pngpaste", func(t *testing.T) {
		t.Parallel()
		var called []string
		r := platformClipboardReader{
			goos:   "darwin",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "pngpaste" || name == "osascript" {
					return "/usr/bin/" + name, nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				called = append(called, filepath.Base(name)+" "+strings.Join(args, " "))
				return samplePNG, nil
			},
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("unexpected png bytes")
		}
		if len(called) != 1 || called[0] != "pngpaste -" {
			t.Fatalf("expected pngpaste -, got %v", called)
		}
	})

	t.Run("darwin falls back to osascript", func(t *testing.T) {
		t.Parallel()
		var called []string
		r := platformClipboardReader{
			goos:   "darwin",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "osascript" {
					return "/usr/bin/osascript", nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				called = append(called, filepath.Base(name))
				outPath := args[len(args)-1]
				if err := os.WriteFile(outPath, samplePNG, 0o600); err != nil {
					return nil, err
				}
				return nil, nil
			},
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("unexpected png bytes")
		}
		if len(called) != 1 || called[0] != "osascript" {
			t.Fatalf("expected osascript, got %v", called)
		}
	})

	t.Run("linux wayland prefers wl-paste and falls back to xclip", func(t *testing.T) {
		t.Parallel()
		var order []string
		r := platformClipboardReader{
			goos: "linux",
			getenv: func(key string) string {
				if key == "WAYLAND_DISPLAY" {
					return "wayland-0"
				}
				return ""
			},
			lookPath: func(name string) (string, error) {
				if name == "wl-paste" || name == "xclip" {
					return "/usr/bin/" + name, nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				tool := filepath.Base(name)
				order = append(order, tool)
				if tool == "wl-paste" {
					return nil, errors.New("no png on wayland clipboard")
				}
				return samplePNG, nil
			},
			isWSL: func() bool { return false },
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("unexpected png bytes")
		}
		if strings.Join(order, ",") != "wl-paste,xclip" {
			t.Fatalf("expected wl-paste then xclip, got %v", order)
		}
	})

	t.Run("linux x11 prefers xclip", func(t *testing.T) {
		t.Parallel()
		var order []string
		r := platformClipboardReader{
			goos:   "linux",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "xclip" || name == "wl-paste" {
					return "/usr/bin/" + name, nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				order = append(order, filepath.Base(name))
				return samplePNG, nil
			},
			isWSL: func() bool { return false },
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) || strings.Join(order, ",") != "xclip" {
			t.Fatalf("expected xclip only, got order=%v", order)
		}
	})

	t.Run("linux wsl falls back to powershell.exe", func(t *testing.T) {
		t.Parallel()
		r := platformClipboardReader{
			goos:   "linux",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "powershell.exe" {
					return "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe", nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				if filepath.Base(name) != "powershell.exe" {
					t.Fatalf("unexpected tool %s", name)
				}
				return sampleB64, nil
			},
			isWSL: func() bool { return true },
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("unexpected png bytes")
		}
	})

	t.Run("windows uses powershell.exe", func(t *testing.T) {
		t.Parallel()
		r := platformClipboardReader{
			goos:   "windows",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "powershell.exe" {
					return "powershell.exe", nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return append(sampleB64, '\r', '\n'), nil
			},
		}
		got, err := r.ReadImage(context.Background())
		if err != nil {
			t.Fatalf("ReadImage: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("unexpected png bytes")
		}
	})

	t.Run("missing tools return ErrNoClipboardTool", func(t *testing.T) {
		t.Parallel()
		for _, goos := range []string{"darwin", "linux", "windows"} {
			r := platformClipboardReader{
				goos:     goos,
				getenv:   func(string) string { return "" },
				lookPath: func(string) (string, error) { return "", errors.New("not found") },
				isWSL:    func() bool { return false },
			}
			_, err := r.ReadImage(context.Background())
			if !errors.Is(err, ErrNoClipboardTool) {
				t.Fatalf("goos=%s: expected ErrNoClipboardTool, got %v", goos, err)
			}
		}
	})

	t.Run("empty or failing tool returns ErrNoClipboardImage", func(t *testing.T) {
		t.Parallel()
		r := platformClipboardReader{
			goos:   "linux",
			getenv: func(string) string { return "" },
			lookPath: func(name string) (string, error) {
				if name == "xclip" {
					return "/usr/bin/xclip", nil
				}
				return "", errors.New("not found")
			},
			run: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return nil, errors.New("target image/png not available")
			},
			isWSL: func() bool { return false },
		}
		_, err := r.ReadImage(context.Background())
		if !errors.Is(err, ErrNoClipboardImage) {
			t.Fatalf("expected ErrNoClipboardImage, got %v", err)
		}
	})
}

func TestClipboardStoreValidationStagingAndCleanup(t *testing.T) {
	t.Parallel()
	samplePNG := testPNGBytes(t)

	t.Run("rejects non-image bytes", func(t *testing.T) {
		t.Parallel()
		store := newClipboardStore(fakeClipboardReader{data: []byte("just plain text")})
		defer store.close()
		if _, err := store.stageImage(context.Background()); !errors.Is(err, ErrNoClipboardImage) {
			t.Fatalf("expected ErrNoClipboardImage for text bytes, got %v", err)
		}
		if store.dir != "" {
			t.Fatalf("expected no temp dir created on invalid bytes, got %s", store.dir)
		}
	})

	t.Run("rejects oversized image before staging", func(t *testing.T) {
		t.Parallel()
		oversized := make([]byte, domain.MaxImageAttachmentBytes+1)
		copy(oversized, samplePNG)
		store := newClipboardStore(fakeClipboardReader{data: oversized})
		defer store.close()
		_, err := store.stageImage(context.Background())
		if err == nil || !strings.Contains(err.Error(), "10 MiB") {
			t.Fatalf("expected 10 MiB limit error, got %v", err)
		}
		if store.dir != "" {
			t.Fatalf("expected no temp dir created for oversized image, got %s", store.dir)
		}
	})

	t.Run("stages png privately and removes temp dir on close", func(t *testing.T) {
		t.Parallel()
		store := newClipboardStore(fakeClipboardReader{data: samplePNG})
		path, err := store.stageImage(context.Background())
		if err != nil {
			t.Fatalf("stageImage: %v", err)
		}
		if filepath.Ext(path) != ".png" {
			t.Fatalf("expected .png extension, got %s", path)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read staged file: %v", err)
		}
		if !bytes.Equal(got, samplePNG) {
			t.Fatalf("staged file bytes differ from input")
		}
		dir := filepath.Dir(path)
		store.close()
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected temp dir %s to be removed on close, stat err=%v", dir, err)
		}
	})
}
