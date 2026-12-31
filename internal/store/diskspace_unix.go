//go:build linux || darwin

package store

import (
	"fmt"
	"strconv"

	"golang.org/x/sys/unix"
)

func probeVolumeSpace(path string) (VolumeSpace, error) {
	var fsStat unix.Statfs_t
	if err := unix.Statfs(path, &fsStat); err != nil {
		return VolumeSpace{}, fmt.Errorf("store: statfs %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return VolumeSpace{}, fmt.Errorf("store: stat %s: %w", path, err)
	}
	return VolumeSpace{
		DeviceID:       strconv.FormatUint(uint64(st.Dev), 10),
		AvailableBytes: volumeBytes(fsStat.Bavail, statfsFragmentSize(&fsStat), int64(fsStat.Bsize)),
	}, nil
}
