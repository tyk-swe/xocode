//go:build linux

package service

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const linuxClockTicksPerSec = 100

func samplePlatformProcesses(_ time.Time) ([]rawProcess, bool, error) {
	btimeSec, err := readLinuxBootTime()
	if err != nil {
		return nil, true, err
	}
	uptimeSec, err := readLinuxUptime()
	if err != nil {
		return nil, true, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, true, fmt.Errorf("read /proc: %w", err)
	}

	pageSize := uint64(os.Getpagesize())
	out := make([]rawProcess, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		statBytes, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		proc, ok := parseLinuxProcStat(pid, string(statBytes), btimeSec, uptimeSec, pageSize)
		if !ok {
			continue
		}
		out = append(out, proc)
	}
	return out, true, nil
}

func enrichPlatformCommand(pid int, fallback string) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(raw) == 0 {
		return fallback
	}
	parts := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	joined := strings.TrimSpace(strings.Join(parts, " "))
	if joined == "" {
		return fallback
	}
	return joined
}

func readLinuxBootTime() (int64, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, fmt.Errorf("read /proc/stat: %w", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			v, parseErr := strconv.ParseInt(fields[1], 10, 64)
			if parseErr == nil {
				return v, nil
			}
		}
	}
	return 0, fmt.Errorf("btime not found in /proc/stat")
}

func readLinuxUptime() (float64, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, fmt.Errorf("read /proc/uptime: %w", err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty /proc/uptime")
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse /proc/uptime: %w", err)
	}
	return v, nil
}

func parseLinuxProcStat(pid int, stat string, btimeSec int64, uptimeSec float64, pageSize uint64) (rawProcess, bool) {
	openIdx := strings.IndexByte(stat, '(')
	closeIdx := strings.LastIndexByte(stat, ')')
	if openIdx < 0 || closeIdx <= openIdx || closeIdx+2 >= len(stat) {
		return rawProcess{}, false
	}
	comm := stat[openIdx+1 : closeIdx]
	fields := strings.Fields(stat[closeIdx+2:])
	if len(fields) < 22 {
		return rawProcess{}, false
	}
	state := fields[0]
	if state == "Z" || state == "X" {
		return rawProcess{}, false
	}

	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return rawProcess{}, false
	}
	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return rawProcess{}, false
	}
	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return rawProcess{}, false
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return rawProcess{}, false
	}
	rssPages, err := strconv.ParseInt(fields[21], 10, 64)
	if err != nil {
		return rawProcess{}, false
	}
	if rssPages < 0 {
		rssPages = 0
	}

	startTimeMs := btimeSec*1000 + int64(startTicks)*1000/linuxClockTicksPerSec
	elapsedSec := max(uptimeSec-float64(startTicks)/linuxClockTicksPerSec, 0)
	cpuPercent := 0.0
	if elapsedSec > 0 {
		cpuSec := float64(utime+stime) / linuxClockTicksPerSec
		cpuPercent = math.Round((cpuSec/elapsedSec)*1000) / 10
	}

	return rawProcess{
		PID:         pid,
		ParentPID:   ppid,
		StartTimeMs: startTimeMs,
		Command:     comm,
		CPUPercent:  cpuPercent,
		RSSBytes:    uint64(rssPages) * pageSize,
		ElapsedMs:   int64(elapsedSec * 1000),
	}, true
}
