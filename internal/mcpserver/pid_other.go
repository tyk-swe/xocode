//go:build !unix

package mcpserver

import "os"

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return pid == os.Getpid()
}
