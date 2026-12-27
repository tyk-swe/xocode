//go:build windows

package orchestrator

import (
	"errors"
	"syscall"
)

const (
	winErrFileNotFound       syscall.Errno = 2
	winErrPathNotFound       syscall.Errno = 3
	winErrInvalidDrive       syscall.Errno = 15
	winErrNotReady           syscall.Errno = 21
	winErrBadNetpath         syscall.Errno = 53
	winErrDevNotExist        syscall.Errno = 55
	winErrBadNetName         syscall.Errno = 67
	winErrInvalidName        syscall.Errno = 123
	winErrBadPathname        syscall.Errno = 161
	winErrUnrecognizedVolume syscall.Errno = 1005
	winErrFileInvalid        syscall.Errno = 1006
	winErrConnectionUnavail  syscall.Errno = 1201
	winErrNoNetwork          syscall.Errno = 1222
)

func isOSUnreachableFolderError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case winErrFileNotFound,
		winErrPathNotFound,
		winErrInvalidDrive,
		winErrNotReady,
		winErrBadNetpath,
		winErrDevNotExist,
		winErrBadNetName,
		winErrInvalidName,
		winErrBadPathname,
		winErrUnrecognizedVolume,
		winErrFileInvalid,
		winErrConnectionUnavail,
		winErrNoNetwork:
		return true
	default:
		return false
	}
}
