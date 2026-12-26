//go:build !unix

package cli

import (
	"fmt"
	"os"
)

func checkDirOwnedByCurrentUser(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat home directory %q: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("home path %q is not a directory", path)
	}
	return nil
}
