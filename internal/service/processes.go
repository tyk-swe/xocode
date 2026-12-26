package service

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	maxCommandSummaryLen  = 200
	signalRefreshTimeout  = 150 * time.Millisecond
	signalRefreshInterval = 15 * time.Millisecond
)

type ProcessInfo struct {
	PID         int                  `json:"pid"`
	ParentPID   int                  `json:"parentPid"`
	StartTimeMs int64                `json:"startTimeMs"`
	Command     string               `json:"command"`
	CPUPercent  float64              `json:"cpuPercent"`
	RSSBytes    uint64               `json:"rssBytes"`
	ElapsedMs   int64                `json:"elapsedMs"`
	Depth       int                  `json:"depth"`
	Category    proc.ProcessCategory `json:"category"`
}

type ProcessDiagnostics struct {
	RootPID   int           `json:"rootPid"`
	SampledAt time.Time     `json:"sampledAt"`
	Supported bool          `json:"supported"`
	Error     string        `json:"error,omitempty"`
	Processes []ProcessInfo `json:"processes"`
}

type SignalProcessInput struct {
	PID         int             `json:"pid"`
	StartTimeMs int64           `json:"startTimeMs"`
	Signal      proc.SignalKind `json:"signal"`
}

type SignalProcessResult struct {
	PID      int                `json:"pid"`
	Signal   proc.SignalKind    `json:"signal"`
	Signaled bool               `json:"signaled"`
	Snapshot ProcessDiagnostics `json:"snapshot"`
}

type rawProcess struct {
	PID         int
	ParentPID   int
	StartTimeMs int64
	Command     string
	CPUPercent  float64
	RSSBytes    uint64
	ElapsedMs   int64
}

func SampleCurrentProcessDiagnostics() ProcessDiagnostics {
	return SampleProcessDiagnostics(os.Getpid())
}

func SampleProcessDiagnostics(rootPID int) ProcessDiagnostics {
	now := time.Now().UTC()
	raw, supported, err := samplePlatformProcesses(now)
	return buildProcessDiagnostics(rootPID, now, raw, supported, err, proc.SnapshotCategories(), enrichPlatformCommand)
}

func buildProcessDiagnostics(
	rootPID int,
	now time.Time,
	raw []rawProcess,
	supported bool,
	sampleErr error,
	categories map[int]proc.ProcessCategory,
	enrichCmd func(pid int, fallback string) string,
) ProcessDiagnostics {
	diag := ProcessDiagnostics{
		RootPID:   rootPID,
		SampledAt: now,
		Supported: supported,
		Processes: []ProcessInfo{},
	}
	if sampleErr != nil {
		diag.Error = sampleErr.Error()
		return diag
	}
	if !supported || rootPID <= 0 {
		return diag
	}

	children := make(map[int][]rawProcess, len(raw))
	for _, p := range raw {
		if p.PID <= 0 || p.PID == p.ParentPID {
			continue
		}
		children[p.ParentPID] = append(children[p.ParentPID], p)
	}

	type queueItem struct {
		proc  rawProcess
		depth int
	}
	visited := map[int]struct{}{rootPID: {}}
	var queue []queueItem
	for _, child := range children[rootPID] {
		if _, seen := visited[child.PID]; seen {
			continue
		}
		visited[child.PID] = struct{}{}
		queue = append(queue, queueItem{proc: child, depth: 1})
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		category := proc.CategoryServerChild
		if registered, ok := categories[cur.proc.PID]; ok {
			category = registered
		}
		command := cur.proc.Command
		if enrichCmd != nil {
			command = enrichCmd(cur.proc.PID, command)
		}
		diag.Processes = append(diag.Processes, ProcessInfo{
			PID:         cur.proc.PID,
			ParentPID:   cur.proc.ParentPID,
			StartTimeMs: cur.proc.StartTimeMs,
			Command:     summarizeCommand(command),
			CPUPercent:  cur.proc.CPUPercent,
			RSSBytes:    cur.proc.RSSBytes,
			ElapsedMs:   cur.proc.ElapsedMs,
			Depth:       cur.depth,
			Category:    category,
		})

		for _, child := range children[cur.proc.PID] {
			if _, seen := visited[child.PID]; seen {
				continue
			}
			visited[child.PID] = struct{}{}
			queue = append(queue, queueItem{proc: child, depth: cur.depth + 1})
		}
	}

	slices.SortFunc(diag.Processes, func(a, b ProcessInfo) int {
		if c := cmp.Compare(b.RSSBytes, a.RSSBytes); c != 0 {
			return c
		}
		if c := cmp.Compare(b.CPUPercent, a.CPUPercent); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Depth, b.Depth); c != 0 {
			return c
		}
		return cmp.Compare(a.PID, b.PID)
	})
	return diag
}

func SignalDescendantProcess(rootPID int, input SignalProcessInput) (SignalProcessResult, error) {
	return signalDescendantProcessWithDeps(
		rootPID,
		input,
		SampleProcessDiagnostics,
		proc.SignalProcessGroup,
		signalRefreshTimeout,
		signalRefreshInterval,
	)
}

func signalDescendantProcessWithDeps(
	rootPID int,
	input SignalProcessInput,
	sampleFn func(int) ProcessDiagnostics,
	signalFn func(int, proc.SignalKind) error,
	refreshTimeout time.Duration,
	refreshInterval time.Duration,
) (SignalProcessResult, error) {
	sigKind, err := proc.ParseSignalKind(string(input.Signal))
	if err != nil {
		return SignalProcessResult{}, err
	}
	if input.PID <= 0 {
		return SignalProcessResult{}, fmt.Errorf("invalid pid %d", input.PID)
	}
	if input.PID == rootPID {
		return SignalProcessResult{}, fmt.Errorf("refusing to signal xocode root process (pid %d)", rootPID)
	}
	if input.StartTimeMs <= 0 {
		return SignalProcessResult{}, fmt.Errorf("startTimeMs must be positive to verify process identity")
	}

	snap := sampleFn(rootPID)
	if !snap.Supported {
		return SignalProcessResult{}, fmt.Errorf("process diagnostics are not supported on this platform")
	}
	if snap.Error != "" {
		return SignalProcessResult{}, fmt.Errorf("refresh descendant processes: %s", snap.Error)
	}

	idx := slices.IndexFunc(snap.Processes, func(p ProcessInfo) bool {
		return p.PID == input.PID
	})
	if idx < 0 {
		return SignalProcessResult{}, fmt.Errorf("pid %d is not a verified descendant of xocode (pid %d)", input.PID, rootPID)
	}
	target := snap.Processes[idx]
	if target.StartTimeMs != input.StartTimeMs {
		return SignalProcessResult{}, fmt.Errorf(
			"target process pid %d changed (expected startTimeMs %d, observed %d); aborting signal",
			input.PID,
			input.StartTimeMs,
			target.StartTimeMs,
		)
	}
	if !target.Category.Signalable() {
		return SignalProcessResult{}, fmt.Errorf("process pid %d has non-signalable category %q", input.PID, target.Category)
	}

	if err := signalFn(target.PID, sigKind); err != nil {
		return SignalProcessResult{}, err
	}

	refreshed := sampleFn(rootPID)
	if refreshTimeout > 0 && refreshInterval > 0 {
		deadline := time.Now().Add(refreshTimeout)
		for processStillMatches(refreshed.Processes, target.PID, target.StartTimeMs) && time.Now().Before(deadline) {
			time.Sleep(refreshInterval)
			refreshed = sampleFn(rootPID)
		}
	}

	return SignalProcessResult{
		PID:      target.PID,
		Signal:   sigKind,
		Signaled: true,
		Snapshot: refreshed,
	}, nil
}

func processStillMatches(processes []ProcessInfo, pid int, startTimeMs int64) bool {
	return slices.ContainsFunc(processes, func(p ProcessInfo) bool {
		return p.PID == pid && p.StartTimeMs == startTimeMs
	})
}

func summarizeCommand(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxCommandSummaryLen {
		return collapsed
	}
	return string(runes[:maxCommandSummaryLen-1]) + "…"
}
