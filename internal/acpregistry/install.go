package acpregistry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type Launch struct {
	Kind    Kind
	Dir     string
	Command string
	Args    []string
	Env     map[string]string
}

var folderName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func (c Client) Install(ctx context.Context, agent Agent, platform Platform, agentsDir string) (Launch, error) {
	kind, ok := agent.Kind(platform)
	if !ok {
		return Launch{}, fmt.Errorf("acp registry: %s has no distribution for %s", agent.ID, cmp.Or(string(platform), "this platform"))
	}
	switch kind {
	case KindNPX:
		return packageLaunch(agent, KindNPX, *agent.Distribution.NPX, "--yes", agent.Distribution.NPX.Package)
	case KindUVX:
		return packageLaunch(agent, KindUVX, *agent.Distribution.UVX, strings.Replace(agent.Distribution.UVX.Package, "==", "@", 1))
	default:
		return c.installBinary(ctx, agent, agent.Distribution.Binary[platform], agentsDir)
	}
}

func packageLaunch(agent Agent, kind Kind, target PackageTarget, runnerArgs ...string) (Launch, error) {
	runner := string(kind)
	if _, err := exec.LookPath(runner); err != nil {
		return Launch{}, fmt.Errorf("acp registry: %s runs through %s, which is not on PATH", agent.Name, runner)
	}
	return Launch{
		Kind:    kind,
		Command: runner,
		Args:    slices.Concat(runnerArgs, target.Args),
		Env:     maps.Clone(target.Env),
	}, nil
}

func (c Client) installBinary(ctx context.Context, agent Agent, target BinaryTarget, agentsDir string) (Launch, error) {
	if !folderName.MatchString(agent.ID) || !folderName.MatchString(agent.Version) {
		return Launch{}, fmt.Errorf("acp registry: agent %q version %q cannot name an install folder", agent.ID, agent.Version)
	}
	command := filepath.Clean(filepath.FromSlash(target.Cmd))
	if !filepath.IsLocal(command) {
		return Launch{}, fmt.Errorf("acp registry: %s starts %q, which is outside its archive", agent.ID, target.Cmd)
	}
	agentDir := filepath.Join(agentsDir, agent.ID)
	installDir := filepath.Join(agentDir, agent.Version)
	launch := Launch{
		Kind:    KindBinary,
		Dir:     installDir,
		Command: filepath.Join(installDir, command),
		Args:    slices.Clone(target.Args),
		Env:     maps.Clone(target.Env),
	}
	if _, err := os.Stat(installDir); err == nil {
		return launch, nil
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return Launch{}, fmt.Errorf("acp registry: %w", err)
	}
	staging, err := os.MkdirTemp(agentDir, ".install-")
	if err != nil {
		return Launch{}, fmt.Errorf("acp registry: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := c.unpack(ctx, target, command, staging); err != nil {
		return Launch{}, fmt.Errorf("acp registry: install %s %s: %w", agent.ID, agent.Version, err)
	}
	if err := os.Rename(staging, installDir); err != nil {
		if _, statErr := os.Stat(installDir); statErr == nil {
			return launch, nil
		}
		return Launch{}, fmt.Errorf("acp registry: %w", err)
	}
	return launch, nil
}

func (c Client) unpack(ctx context.Context, target BinaryTarget, command, dir string) error {
	archive, err := os.CreateTemp(filepath.Dir(dir), ".download-")
	if err != nil {
		return err
	}
	defer func() {
		_ = archive.Close()
		_ = os.Remove(archive.Name())
	}()
	if err := c.download(ctx, target, archive); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := extract(archive, root, command); err != nil {
		return err
	}
	info, err := root.Stat(command)
	if err != nil {
		return fmt.Errorf("the archive has no %s: %w", command, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s in the archive is not a file", command)
	}
	return root.Chmod(command, info.Mode().Perm()|0o111)
}

func (c Client) download(ctx context.Context, target BinaryTarget, dst *os.File) error {
	resp, err := c.get(ctx, target.Archive)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, sum), resp.Body); err != nil {
		return fmt.Errorf("download %s: %w", target.Archive, err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); target.SHA256 != "" && !strings.EqualFold(got, target.SHA256) {
		return fmt.Errorf("the archive's SHA-256 is %s, but the registry lists %s", got, target.SHA256)
	}
	_, err = dst.Seek(0, io.SeekStart)
	return err
}

func extract(archive *os.File, root *os.Root, command string) error {
	magic := make([]byte, 4)
	n, err := io.ReadFull(archive, magic)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	switch head := magic[:n]; {
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		info, err := archive.Stat()
		if err != nil {
			return err
		}
		zr, err := zip.NewReader(archive, info.Size())
		if err != nil {
			return err
		}
		return extractZip(zr, root)
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		gz, err := gzip.NewReader(archive)
		if err != nil {
			return err
		}
		return extractTar(tar.NewReader(gz), root)
	case bytes.HasPrefix(head, []byte("BZh")):
		return extractTar(tar.NewReader(bzip2.NewReader(archive)), root)
	default:
		return writeFile(root, command, archive, 0o755)
	}
}

func entryName(raw string) (string, error) {
	name := filepath.Clean(filepath.FromSlash(raw))
	if name != "." && !filepath.IsLocal(name) {
		return "", fmt.Errorf("archive entry %q points outside the install folder", raw)
	}
	return name, nil
}

func extractTar(tr *tar.Reader, root *os.Root) error {
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := extractTarEntry(tr, hdr, root); err != nil {
			return err
		}
	}
}

func extractTarEntry(tr *tar.Reader, hdr *tar.Header, root *os.Root) error {
	name, err := entryName(hdr.Name)
	if err != nil || name == "." {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(name, 0o755)
	case tar.TypeReg:
		return writeFile(root, name, tr, hdr.FileInfo().Mode().Perm())
	case tar.TypeSymlink:
		return symlink(root, hdr.Linkname, name)
	case tar.TypeXGlobalHeader:
		return nil
	default:
		return fmt.Errorf("archive entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
	}
}

func extractZip(zr *zip.Reader, root *os.Root) error {
	for _, f := range zr.File {
		if err := extractZipEntry(f, root); err != nil {
			return err
		}
	}
	return nil
}

func extractZipEntry(f *zip.File, root *os.Root) error {
	name, err := entryName(f.Name)
	if err != nil || name == "." {
		return err
	}
	mode := f.Mode()
	if mode.IsDir() {
		return root.MkdirAll(name, 0o755)
	}
	if !mode.IsRegular() && mode&fs.ModeSymlink == 0 {
		return fmt.Errorf("archive entry %q has unsupported mode %s", f.Name, mode)
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	if mode&fs.ModeSymlink == 0 {
		return writeFile(root, name, rc, mode.Perm())
	}
	target, err := io.ReadAll(io.LimitReader(rc, 4096))
	if err != nil {
		return err
	}
	return symlink(root, string(target), name)
}

func symlink(root *os.Root, target, name string) error {
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return root.Symlink(target, name)
}

func writeFile(root *os.Root, name string, r io.Reader, perm fs.FileMode) error {
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cmp.Or(perm, 0o644))
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
