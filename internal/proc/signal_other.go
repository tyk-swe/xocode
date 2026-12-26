//go:build !unix

package proc

import (
	"fmt"
	"runtime"
)

func SignalProcessGroup(_ int, _ SignalKind) error {
	return fmt.Errorf("guarded process signaling is not supported on %s", runtime.GOOS)
}
