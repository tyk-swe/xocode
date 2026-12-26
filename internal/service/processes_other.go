//go:build !linux && !darwin

package service

import "time"

func samplePlatformProcesses(_ time.Time) ([]rawProcess, bool, error) {
	return nil, false, nil
}

func enrichPlatformCommand(_ int, fallback string) string {
	return fallback
}
