package service

import (
	"fmt"
	"runtime"
	"time"
)

const (
	DefaultMemoryWarnPercent = 85.0
	DefaultDiskWarnPercent   = 90.0
	DefaultCPULoadRatioWarn  = 2.0
)

type ResourceWarning struct {
	Resource string `json:"resource"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

type HostHealth struct {
	SampledAt            time.Time         `json:"sampledAt"`
	CPUCores             int               `json:"cpuCores"`
	CPULoad1m            float64           `json:"cpuLoad1m,omitempty"`
	MemoryTotalBytes     uint64            `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes uint64            `json:"memoryAvailableBytes,omitempty"`
	MemoryUsedPercent    float64           `json:"memoryUsedPercent,omitempty"`
	DiskTotalBytes       uint64            `json:"diskTotalBytes,omitempty"`
	DiskAvailableBytes   uint64            `json:"diskAvailableBytes,omitempty"`
	DiskUsedPercent      float64           `json:"diskUsedPercent,omitempty"`
	Warnings             []ResourceWarning `json:"warnings,omitempty"`
}

type PressureThresholds struct {
	MemoryWarnPercent float64
	DiskWarnPercent   float64
	CPULoadRatioWarn  float64
}

func DefaultPressureThresholds() PressureThresholds {
	return PressureThresholds{
		MemoryWarnPercent: DefaultMemoryWarnPercent,
		DiskWarnPercent:   DefaultDiskWarnPercent,
		CPULoadRatioWarn:  DefaultCPULoadRatioWarn,
	}
}

func setDiskUsage(out *HostHealth, total, avail uint64) {
	out.DiskTotalBytes = total
	out.DiskAvailableBytes = avail
	out.DiskUsedPercent = float64(total-min(total, avail)) / float64(total) * 100
}

func SampleHostHealth(path string) HostHealth {
	health := HostHealth{
		SampledAt: time.Now().UTC(),
		CPUCores:  runtime.NumCPU(),
	}
	samplePlatformHealth(path, &health)
	health.Warnings = EvaluatePressure(health, DefaultPressureThresholds())
	return health
}

func EvaluatePressure(health HostHealth, thresholds PressureThresholds) []ResourceWarning {
	var warnings []ResourceWarning
	if thresholds.MemoryWarnPercent > 0 && health.MemoryTotalBytes > 0 && health.MemoryUsedPercent >= thresholds.MemoryWarnPercent {
		warnings = append(warnings, ResourceWarning{
			Resource: "memory",
			Severity: "warning",
			Message:  fmt.Sprintf("Host memory pressure high: %.1f%% used", health.MemoryUsedPercent),
		})
	}
	if thresholds.DiskWarnPercent > 0 && health.DiskTotalBytes > 0 && health.DiskUsedPercent >= thresholds.DiskWarnPercent {
		warnings = append(warnings, ResourceWarning{
			Resource: "disk",
			Severity: "warning",
			Message:  fmt.Sprintf("Host disk pressure high: %.1f%% used", health.DiskUsedPercent),
		})
	}
	if thresholds.CPULoadRatioWarn > 0 && health.CPUCores > 0 && health.CPULoad1m > 0 {
		ratio := health.CPULoad1m / float64(health.CPUCores)
		if ratio >= thresholds.CPULoadRatioWarn {
			warnings = append(warnings, ResourceWarning{
				Resource: "cpu",
				Severity: "warning",
				Message:  fmt.Sprintf("Host CPU load high: %.2f across %d cores", health.CPULoad1m, health.CPUCores),
			})
		}
	}
	return warnings
}
