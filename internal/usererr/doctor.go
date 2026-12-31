package usererr

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type TailscaleServeHealth struct {
	Enabled   bool
	Degraded  bool
	LastError string
}

func DoctorHealthIssues(integrityCheck string, gitAvailable bool, hasAvailableProvider bool, tailscaleServe TailscaleServeHealth) []string {
	var reasons []string
	if !strings.EqualFold(strings.TrimSpace(integrityCheck), "ok") {
		reasons = append(reasons, fmt.Sprintf("database integrity check %q", integrityCheck))
	}
	if !gitAvailable {
		reasons = append(reasons, "git is unavailable")
	}
	if !hasAvailableProvider {
		reasons = append(reasons, "no enabled providers are available")
	}
	if tailscaleServe.Enabled && tailscaleServe.Degraded {
		if msg := strings.TrimSpace(tailscaleServe.LastError); msg != "" {
			reasons = append(reasons, fmt.Sprintf("Tailscale Serve degraded: %s", msg))
		} else {
			reasons = append(reasons, "Tailscale Serve is degraded; run 'tailscale status' and 'tailscale serve status' to inspect")
		}
	}
	return reasons
}

func FormatDoctorQueueHealth(surface Surface, counts map[string]int64) string {
	if len(counts) == 0 {
		return "healthy (idle)"
	}
	parts := make([]string, 0, len(counts))
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	summary := strings.Join(parts, ", ")
	if counts["failed"] > 0 {
		if surface == TUI {
			return fmt.Sprintf("attention needed (%s; press f to clean up stale entries)", summary)
		}
		return fmt.Sprintf("attention needed (%s; run `xocode doctor --fix` to clean up stale entries)", summary)
	}
	if counts["pending"] > 0 || counts["running"] > 0 {
		return fmt.Sprintf("active (%s)", summary)
	}
	return fmt.Sprintf("healthy (%s)", summary)
}

func FormatDoctorLastPrune(ranAt time.Time, prunedQueueItems int64, prunedToolItems int, bytesSaved int64) string {
	return fmt.Sprintf("%s (%d queue items, %d tool outputs, %d bytes saved)",
		ranAt.UTC().Format("2006-01-02T15:04:05Z"),
		prunedQueueItems,
		prunedToolItems,
		bytesSaved,
	)
}

func FormatDoctorLastWorktreeCleanup(ranAt time.Time, evaluated, enqueued, orphansCleaned, orphansSkipped int) string {
	counts := fmt.Sprintf("%d evaluated, %d enqueued, %d orphan(s) cleaned, %d skipped",
		evaluated,
		enqueued,
		orphansCleaned,
		orphansSkipped,
	)
	if ranAt.IsZero() {
		return counts
	}
	return fmt.Sprintf("%s (%s)", ranAt.UTC().Format("2006-01-02T15:04:05Z"), counts)
}

func FormatDoctorProcessStart(startTimeMs int64) string {
	if startTimeMs <= 0 {
		return "unknown"
	}
	return time.UnixMilli(startTimeMs).UTC().Format("2006-01-02T15:04:05Z")
}

func FormatDoctorProcessElapsed(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	d := (time.Duration(ms) * time.Millisecond).Truncate(time.Second)
	if d < time.Second {
		return "<1s"
	}
	return d.String()
}
