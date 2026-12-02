package attachment_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/attachment"
	"github.com/tyk-swe/xocode/internal/domain"
)

var pngHeader = []byte("\x89PNG\r\n\x1a\n")

func source(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func newStore(t *testing.T) (attachment.Store, string) {
	t.Helper()
	home := t.TempDir()
	store, err := attachment.New(home)
	if err != nil {
		t.Fatal(err)
	}
	return store, filepath.Join(home, "attachments")
}

func storedFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestImportKeepsAPrivateCopyAndTrustsContentOverTheName(t *testing.T) {
	t.Parallel()
	store, root := newStore(t)
	image := source(t, "screenshot.dat", append(bytes.Clone(pngHeader), "pixels"...))
	disguised := source(t, "notes\nreally.png", []byte("just text"))

	imported, err := store.Import([]string{image, disguised})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(imported) != 2 || imported[0].Kind != domain.AttachmentKindImage || imported[0].MimeType != "image/png" ||
		imported[1].Kind != domain.AttachmentKindFile || imported[1].Name != "notes_really.png" {
		t.Fatalf("unexpected attachments: %+v", imported)
	}
	if err := os.WriteFile(image, []byte("changed afterwards"), 0o644); err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(imported[0].Path)
	if err != nil || !bytes.Equal(copied, append(bytes.Clone(pngHeader), "pixels"...)) {
		t.Fatalf("the stored copy changed with its source: %q %v", copied, err)
	}
	if rel, err := filepath.Rel(root, imported[0].Path); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("copy %s is outside %s", imported[0].Path, root)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]fs.FileMode{imported[0].Path: 0o600, filepath.Dir(imported[0].Path): 0o700, root: 0o700} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("%s has mode %v, want %v (%v)", path, info.Mode().Perm(), want, err)
			}
		}
	}

	if err := store.Remove(imported[0].ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := storedFiles(t, root); len(got) != 1 || got[0] != imported[1].Path {
		t.Fatalf("expected only the second copy to remain, got %v", got)
	}
}

func TestImportRejectsTheWholeMessageWhenOneAttachmentIsUnusable(t *testing.T) {
	t.Parallel()
	usable := source(t, "usable.txt", []byte("keep me"))
	oversized := source(t, "huge.png", pngHeader)
	if err := os.Truncate(oversized, domain.MaxImageAttachmentBytes+1); err != nil {
		t.Fatal(err)
	}
	oversizedFile := source(t, "huge.bin", []byte("binary payload"))
	if err := os.Truncate(oversizedFile, domain.MaxFileAttachmentBytes+1); err != nil {
		t.Fatal(err)
	}
	large := source(t, "large.png", pngHeader)
	if err := os.Truncate(large, domain.MaxImageAttachmentBytes); err != nil {
		t.Fatal(err)
	}
	tooManyImages := make([]string, domain.MaxImageAttachmentTotalBytes/domain.MaxImageAttachmentBytes+1)
	for i := range tooManyImages {
		tooManyImages[i] = large
	}
	tooManyFiles := make([]string, domain.MaxAttachmentsPerMessage+1)
	for i := range tooManyFiles {
		tooManyFiles[i] = usable
	}
	largeFile := source(t, "large.bin", []byte("binary payload"))
	if err := os.Truncate(largeFile, domain.MaxFileAttachmentBytes); err != nil {
		t.Fatal(err)
	}
	tooManyFileBytes := make([]string, attachment.MaxFileAttachmentTotalBytes/domain.MaxFileAttachmentBytes+1)
	for i := range tooManyFileBytes {
		tooManyFileBytes[i] = largeFile
	}

	cases := map[string][]string{
		"missing":         {usable, filepath.Join(t.TempDir(), "absent")},
		"empty":           {usable, source(t, "empty.txt", nil)},
		"directory":       {usable, t.TempDir()},
		"image too large": {usable, oversized},
		"file too large":  {usable, oversizedFile},
		"images in total": tooManyImages,
		"files in total":  tooManyFileBytes,
		"too many":        tooManyFiles,
	}
	for name, paths := range cases {
		t.Run(name, func(t *testing.T) {
			store, root := newStore(t)
			imported, err := store.Import(paths)
			if !errors.Is(err, attachment.ErrRejected) || len(imported) != 0 {
				t.Fatalf("expected a rejection, got %s %v", fmt.Sprint(imported), err)
			}
			if left := storedFiles(t, root); len(left) != 0 {
				t.Fatalf("a rejected message left copies behind: %v", left)
			}
		})
	}
}

func TestImportRejectsNamedPipeWithoutBlocking(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("named pipes via mkfifo are Unix-only")
	}
	fifoPath := filepath.Join(t.TempDir(), "input.fifo")
	if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v (%s)", err, string(out))
	}

	store, _ := newStore(t)
	errCh := make(chan error, 1)
	go func() {
		_, err := store.Import([]string{fifoPath})
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, attachment.ErrRejected) {
			t.Fatalf("expected ErrRejected for FIFO, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Import blocked opening a named pipe with no writer")
	}
}
