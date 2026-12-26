//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

func checkDirOwnedByCurrentUser(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat home directory %q: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("home path %q is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("unable to inspect ownership of %q", path)
	}
	euid := uint32(os.Geteuid())
	if stat.Uid != euid {
		return fmt.Errorf("home directory %q is owned by uid %d, expected current uid %d", path, stat.Uid, euid)
	}
	return nil
}
