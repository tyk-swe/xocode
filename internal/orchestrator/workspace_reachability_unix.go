//go:build unix

package orchestrator

import (
	"errors"
	"syscall"
)

func isOSUnreachableFolderError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.ENOENT,
		syscall.ENOTDIR,
		syscall.ENXIO,
		syscall.ESTALE,
		syscall.ENODEV,
		syscall.EIO,
		syscall.ENOTCONN,
		syscall.EHOSTDOWN,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH:
		return true
	default:
		return false
	}
}
