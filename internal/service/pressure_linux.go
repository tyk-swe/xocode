//go:build linux

package service

import (
	"cmp"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func samplePlatformHealth(path string, out *HostHealth) {
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				out.CPULoad1m = v
			}
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		var totalKB, availKB uint64
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			val, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				totalKB = val
			case "MemAvailable:":
				availKB = val
			}
		}
		if totalKB > 0 {
			out.MemoryTotalBytes = totalKB * 1024
			out.MemoryAvailableBytes = availKB * 1024
			used := float64(totalKB-min(totalKB, availKB)) / float64(totalKB) * 100
			out.MemoryUsedPercent = used
		}
	}
	if path != "" {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err == nil && st.Blocks > 0 {
			bsize := uint64(cmp.Or(st.Frsize, st.Bsize))
			total := st.Blocks * bsize
			avail := st.Bavail * bsize
			out.DiskTotalBytes = total
			out.DiskAvailableBytes = avail
			out.DiskUsedPercent = float64(total-min(total, avail)) / float64(total) * 100
		}
	}
}
