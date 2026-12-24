//go:build darwin

package service

import "golang.org/x/sys/unix"

func samplePlatformHealth(path string, out *HostHealth) {
	if total, err := unix.SysctlUint64("hw.memsize"); err == nil && total > 0 {
		out.MemoryTotalBytes = total
	}
	if path != "" {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err == nil && st.Blocks > 0 {
			bsize := uint64(st.Bsize)
			total := st.Blocks * bsize
			avail := st.Bavail * bsize
			out.DiskTotalBytes = total
			out.DiskAvailableBytes = avail
			out.DiskUsedPercent = float64(total-min(total, avail)) / float64(total) * 100
		}
	}
}
