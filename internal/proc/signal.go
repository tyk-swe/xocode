package proc

import (
	"fmt"
	"strings"
)

type SignalKind string

const (
	SignalTerm SignalKind = "SIGTERM"
	SignalKill SignalKind = "SIGKILL"
)

func ParseSignalKind(raw string) (SignalKind, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "SIGTERM", "TERM":
		return SignalTerm, nil
	case "SIGKILL", "KILL":
		return SignalKill, nil
	default:
		return "", fmt.Errorf("unsupported signal %q (expected SIGTERM or SIGKILL)", raw)
	}
}
