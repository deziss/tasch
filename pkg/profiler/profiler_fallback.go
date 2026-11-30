//go:build !linux && !windows && !darwin

package profiler

import "runtime"

// detectOSDetails fills the cross-OS placement fields on an OS without a dedicated detector.
//
// The family is the runtime's own name, and the build is the runtime version: there is no
// better version source for an unsupported OS, and reporting the Go version is at least
// honest about what is actually running.
func detectOSDetails() osDetails {
	return osDetails{family: runtime.GOOS, product: runtime.GOOS, build: runtime.Version()}
}

// DetectGPUs is a stub for unsupported operating systems to ensure compilation succeeds.
// DetectGPUDetail reports the accelerators on this node, and which vendor supplied them.
//
// Live utilisation and free memory are Linux-only for now: they come from the NVIDIA driver's
// structured output, which is where the scheduler's GPU pressure information originates.
func DetectGPUDetail() (GPUInventory, string) {
	_, models, memoryMB, version, vendor := detectGPUsPlatform()
	return GPUInventory{Models: models, MemoryMB: memoryMB, Version: version}, vendor
}

func detectGPUsPlatform() (count int, models []string, memoryMB []int, version string, vendor string) {
	return 0, nil, nil, "", ""
}
