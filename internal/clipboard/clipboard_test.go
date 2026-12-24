package clipboard

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestWriterSelectsPlatformClipboardCommand(t *testing.T) {
	cases := []struct {
		name     string
		goos     string
		env      map[string]string
		present  []string
		wantCmd  string
		wantArgs []string
	}{
		{
			name:    "darwin uses pbcopy",
			goos:    "darwin",
			present: []string{"pbcopy"},
			wantCmd: "/bin/pbcopy",
		},
		{
			name:    "linux wayland prefers wl-copy",
			goos:    "linux",
			env:     map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			present: []string{"wl-copy", "xclip"},
			wantCmd: "/bin/wl-copy",
		},
		{
			name:     "linux x11 uses xclip",
			goos:     "linux",
			present:  []string{"xclip", "xsel"},
			wantCmd:  "/bin/xclip",
			wantArgs: []string{"-selection", "clipboard"},
		},
		{
			name:     "linux falls back to xsel when xclip missing",
			goos:     "linux",
			present:  []string{"xsel"},
			wantCmd:  "/bin/xsel",
			wantArgs: []string{"--clipboard", "--input"},
		},
		{
			name:    "windows uses clip.exe",
			goos:    "windows",
			present: []string{"clip.exe"},
			wantCmd: "/bin/clip.exe",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotCmd string
			var gotArgs []string
			var gotInput string
			w := Writer{
				goos:   tc.goos,
				getenv: func(k string) string { return tc.env[k] },
				lookPath: func(name string) (string, error) {
					if slices.Contains(tc.present, name) {
						return "/bin/" + name, nil
					}
					return "", errors.New("not found")
				},
				run: func(_ context.Context, name string, args []string, input string) error {
					gotCmd, gotArgs, gotInput = name, args, input
					return nil
				},
				timeout: time.Second,
			}

			if err := w.Write(context.Background(), "hello world"); err != nil {
				t.Fatalf("Write returned error: %v", err)
			}
			if gotCmd != tc.wantCmd {
				t.Errorf("command = %q, want %q", gotCmd, tc.wantCmd)
			}
			if !slices.Equal(gotArgs, tc.wantArgs) {
				t.Errorf("args = %v, want %v", gotArgs, tc.wantArgs)
			}
			if gotInput != "hello world" {
				t.Errorf("input = %q, want %q", gotInput, "hello world")
			}
		})
	}
}

func TestWriterFallsBackWhenFirstHelperFails(t *testing.T) {
	var tried []string
	w := Writer{
		goos:   "linux",
		getenv: func(string) string { return "" },
		lookPath: func(name string) (string, error) {
			if name == "xclip" || name == "xsel" {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		run: func(_ context.Context, name string, _ []string, _ string) error {
			tried = append(tried, name)
			if name == "/usr/bin/xclip" {
				return errors.New("cannot open display")
			}
			return nil
		},
		timeout: time.Second,
	}

	if err := w.Write(context.Background(), "payload"); err != nil {
		t.Fatalf("expected fallback to succeed, got %v", err)
	}
	if !slices.Equal(tried, []string{"/usr/bin/xclip", "/usr/bin/xsel"}) {
		t.Errorf("tried = %v, want [xclip xsel]", tried)
	}
}

func TestWriterReturnsErrUnavailableWhenNoBinaryExists(t *testing.T) {
	w := Writer{
		goos:     "linux",
		getenv:   func(string) string { return "" },
		lookPath: func(string) (string, error) { return "", errors.New("not found") },
		run:      func(context.Context, string, []string, string) error { return nil },
		timeout:  time.Second,
	}

	err := w.Write(context.Background(), "payload")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestWriterEnforcesTimeout(t *testing.T) {
	w := Writer{
		goos:     "darwin",
		getenv:   func(string) string { return "" },
		lookPath: func(string) (string, error) { return "/usr/bin/pbcopy", nil },
		run: func(ctx context.Context, _ string, _ []string, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
		timeout: 30 * time.Millisecond,
	}

	err := w.Write(context.Background(), "payload")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
