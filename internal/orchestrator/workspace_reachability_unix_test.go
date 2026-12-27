//go:build unix

package orchestrator

import (
	"os"
	"syscall"
	"testing"
)

func TestIsUnreachableFolderErrorUnix(t *testing.T) {
	t.Parallel()

	unreachable := []error{
		os.ErrNotExist,
		&os.PathError{Op: "stat", Path: "/mnt/usb", Err: syscall.ENOENT},
		&os.PathError{Op: "stat", Path: "/mnt/usb", Err: syscall.ENXIO},
		&os.PathError{Op: "stat", Path: "/mnt/nfs", Err: syscall.ESTALE},
		&os.PathError{Op: "stat", Path: "/mnt/fuse", Err: syscall.ENOTCONN},
		&os.PathError{Op: "stat", Path: "/mnt/dev", Err: syscall.ENODEV},
	}
	for _, err := range unreachable {
		if !IsUnreachableFolderError(err) {
			t.Fatalf("IsUnreachableFolderError(%v) = false, want true", err)
		}
	}

	reachableOrOther := []error{
		nil,
		os.ErrPermission,
		&os.PathError{Op: "stat", Path: "/root/secret", Err: syscall.EACCES},
	}
	for _, err := range reachableOrOther {
		if IsUnreachableFolderError(err) {
			t.Fatalf("IsUnreachableFolderError(%v) = true, want false", err)
		}
	}
}
