//go:build unix && !linux

package terminal

import "syscall"

func signalSessionMembers(int, syscall.Signal) {}
