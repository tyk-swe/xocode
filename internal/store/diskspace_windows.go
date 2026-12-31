//go:build windows

package store

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func probeVolumeSpace(path string) (VolumeSpace, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return VolumeSpace{}, fmt.Errorf("store: resolve %s: %w", path, err)
	}
	ptr, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return VolumeSpace{}, fmt.Errorf("store: encode %s: %w", abs, err)
	}
	var freeBytesAvailable uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeBytesAvailable, nil, nil); err != nil {
		return VolumeSpace{}, fmt.Errorf("store: disk free space %s: %w", abs, err)
	}
	return VolumeSpace{
		DeviceID:       strings.ToUpper(filepath.VolumeName(abs)),
		AvailableBytes: freeBytesAvailable,
	}, nil
}
