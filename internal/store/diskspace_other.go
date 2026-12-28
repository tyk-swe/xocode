//go:build !linux && !darwin && !windows

package store

import "fmt"

func probeVolumeSpace(path string) (VolumeSpace, error) {
	return VolumeSpace{}, fmt.Errorf("store: disk space check unsupported on this platform for %s", path)
}
