//go:build linux

package terminal

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func signalSessionMembers(sid int, sig syscall.Signal) {
	if sid <= 0 {
		return
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == sid {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		stat := string(data)
		rparen := strings.LastIndexByte(stat, ')')
		if rparen < 0 || rparen+2 >= len(stat) {
			continue
		}
		fields := strings.Fields(stat[rparen+2:])
		if len(fields) < 4 {
			continue
		}
		procSID, err := strconv.Atoi(fields[3])
		if err != nil || procSID != sid {
			continue
		}
		_ = syscall.Kill(pid, sig)
	}
}
