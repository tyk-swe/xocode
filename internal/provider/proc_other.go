//go:build !unix

package provider

import "os/exec"

func IsolateProcessGroup(_ *exec.Cmd) {}
