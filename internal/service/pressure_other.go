//go:build !linux && !darwin

package service

func samplePlatformHealth(_ string, _ *HostHealth) {}
