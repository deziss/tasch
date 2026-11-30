//go:build windows

package profiler

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestGpuCacheTTL exercises the TTL cache that keeps the slow PowerShell CIM probe (one to two
// seconds) off the worker's heartbeat path. The detector is swapped for a counter so each fresh
// probe is observable without spawning a real PowerShell process.
func TestGpuCacheTTL(t *testing.T) {
	c := &gpuCache{}
	calls := 0
	detector := func() (GPUInventory, string) {
		calls++
		return GPUInventory{Models: []string{"NVIDIA A100"}}, "nvidia"
	}

	t.Run("disabled", func(t *testing.T) {
		original := gpuCacheTTL
		gpuCacheTTL = 0
		defer func() { gpuCacheTTL = original }()

		for i := 0; i < 2; i++ {
			inv, vendor := cachedGPUs(c, detector)
			if inv.Count() != 1 || vendor != "nvidia" {
				t.Fatalf("call %d: got %+v/%q, want one A100 from nvidia", i+1, inv, vendor)
			}
		}
		if calls != 2 {
			t.Fatalf("detector ran %d times with caching disabled, want 2 (a fresh probe every time)", calls)
		}
	})

	t.Run("fresh", func(t *testing.T) {
		original := gpuCacheTTL
		gpuCacheTTL = time.Minute
		defer func() { gpuCacheTTL = original }()
		calls = 0
		c.storedAt = time.Time{}

		for i := 0; i < 3; i++ {
			inv, _ := cachedGPUs(c, detector)
			if inv.Count() != 1 {
				t.Fatalf("call %d: got %+v", i+1, inv)
			}
		}
		if calls != 1 {
			t.Fatalf("detector ran %d times, want 1 (the second and third reads come from the cache)", calls)
		}
	})

	t.Run("expired", func(t *testing.T) {
		original := gpuCacheTTL
		gpuCacheTTL = 10 * time.Millisecond
		defer func() { gpuCacheTTL = original }()
		calls = 0
		c.storedAt = time.Now().Add(-time.Minute) // pre-date the entry past the TTL

		cachedGPUs(c, detector)
		if calls != 1 {
			t.Fatalf("detector ran %d times, want 1 (an expired entry must not be served)", calls)
		}
	})
}

// TestGpuCacheConcurrent confirms the cache is safe for concurrent use: ClassAd generation can
// run at the same time from the heartbeat and a startup, and a data race in the cache would be
// a worker crash, not a test failure.
func TestGpuCacheConcurrent(t *testing.T) {
	original := gpuCacheTTL
	gpuCacheTTL = time.Millisecond // short enough that the run sees both cached and fresh
	defer func() { gpuCacheTTL = original }()

	c := &gpuCache{}
	detector := func() (GPUInventory, string) {
		return GPUInventory{Models: []string{"NVIDIA A100"}}, "nvidia"
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				inv, vendor := cachedGPUs(c, detector)
				if inv.Count() != 1 || vendor != "nvidia" {
					t.Errorf("got %+v/%q, want one A100 from nvidia", inv, vendor)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// recordedTwoGPUCSV is what nvidia-smi actually emits on a two-card box.
const recordedTwoGPUCSV = `NVIDIA A100-SXM4-40GB, 40960, 39936, 17
NVIDIA A100-SXM4-40GB, 40960, 10960, 91
`

// TestParseNVIDIACSVLiveState is the Windows counterpart of the XML test: the CSV fallback must
// fill the same live-state aggregates the XML path does, or a Windows node would advertise a GPU
// inventory with no free memory and no utilisation.
func TestParseNVIDIACSVLiveState(t *testing.T) {
	inv, ok := parseNVIDIACSV([]byte(recordedTwoGPUCSV))
	if !ok {
		t.Fatal("parseNVIDIACSV rejected a valid two-GPU record")
	}
	if inv.Count() != 2 {
		t.Fatalf("count = %d, want 2", inv.Count())
	}
	if inv.MemoryMB[0] != 40960 || inv.MemoryMB[1] != 40960 {
		t.Fatalf("memory = %v, want [40960 40960]", inv.MemoryMB)
	}
	// Free memory is the *least* across devices, utilisation the busiest — the same contract as
	// the XML parser, so a requirement written against ad.gpu_free_mb behaves the same on
	// Windows as on Linux.
	if inv.FreeMB != 10960 {
		t.Errorf("free = %d, want the fullest card's 10960", inv.FreeMB)
	}
	if inv.UtilPct != 91 {
		t.Errorf("utilisation = %d, want the busiest card's 91", inv.UtilPct)
	}
}

// TestParseNVIDIACSVRejectsGarbage keeps the fallback from inventing a GPU out of an error
// message or a partial line.
func TestParseNVIDIACSVRejectsGarbage(t *testing.T) {
	for _, raw := range []string{"", "\n", "NVIDIA A100", "not a csv line at all, oops"} {
		if _, ok := parseNVIDIACSV([]byte(raw)); ok {
			t.Errorf("input %q was accepted, want rejected", raw)
		}
	}
}

// TestFitClassAdKeepsOSPlacementFields asserts that when the shrink ladder reaches its very
// last step — the one that drops os_build and os_product — the fields it does NOT drop are the
// ones placement is written against: os_family, os_is_server, and platform survive, and only
// the version-specific prose goes.
//
// The limit is 400, chosen so that the ad fits only after that final step: a realistic
// Windows ad carries enough fixed field-name overhead (available_mem_mb, total_memory_mb,
// host_type, the gpu fields, and the five placement fields) that it cannot be shrunk below
// about 378 bytes, so the final step is reachable but not trivially so. A smaller limit would
// be unreachable, which would not exercise the step at all.
func TestFitClassAdKeepsOSPlacementFields(t *testing.T) {
	ad := ClassAd{
		Timestamp:      1757318400,
		OS:             "windows",
		Architecture:   "amd64",
		CPUCores:       64,
		CPUModel:       "AMD EPYC 9004",
		TotalMemoryMB:  256000,
		AvailableMemMB: 0,
		HostType:       "vm_or_baremetal",
		GPUCount:       8,
		GPUVendor:      "nvidia",
		GPUModels:      make([]string, 8),
		GPUMemoryMB:    make([]int, 8),
		OSFamily:       "windows",
		OSProduct:      "windows-server-2025",
		OSBuild:        "26100",
		OSIsServer:     true,
		Platform:       "windows/amd64",
	}
	for i := range ad.GPUModels {
		ad.GPUModels[i] = "NVIDIA A100"
		ad.GPUMemoryMB[i] = 40960
	}

	b, err := fitClassAd(ad, 400)
	if err != nil {
		t.Fatalf("fitClassAd: %v", err)
	}
	if len(b) > 400 {
		t.Fatalf("ad is %d bytes, over the 400 byte limit", len(b))
	}

	var got ClassAd
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The never-dropped placement fields survive even the last step.
	if got.OSFamily != "windows" {
		t.Errorf("os_family = %q, want windows — the family must survive the last step", got.OSFamily)
	}
	if !got.OSIsServer {
		t.Error("os_is_server was dropped — a server-only requirement now matches client nodes")
	}
	if got.Platform != "windows/amd64" {
		t.Errorf("platform = %q, want windows/amd64 — platform pins the binary's target", got.Platform)
	}
	// And the last step is in fact what was reached: the version-specific prose is gone.
	if got.OSBuild != "" || got.OSProduct != "" {
		t.Errorf("os_build/os_product = %q/%q, want both empty — the limit required the last step", got.OSBuild, got.OSProduct)
	}
	// Everything matchable still holds, so the shrink did not change the answer to "can this
	// node run this job".
	if got.GPUCount != 8 || got.GPUVendor != "nvidia" || got.CPUCores != 64 || got.TotalMemoryMB != 256000 {
		t.Errorf("core fields changed: count=%d vendor=%q cores=%d mem=%d", got.GPUCount, got.GPUVendor, got.CPUCores, got.TotalMemoryMB)
	}
}

// TestFitClassAdWithOSFieldsFitsAtLimit is the regression that a realistic 8-GPU ad with the new
// placement fields still fits at the real gossip limit — the same guarantee the Linux ad has had
// all along.
func TestFitClassAdWithOSFieldsFitsAtLimit(t *testing.T) {
	for _, gpus := range []int{0, 1, 2, 4, 8, 16} {
		t.Run(fmt.Sprintf("%dGPU", gpus), func(t *testing.T) {
			ad := nvidiaAd(gpus)
			ad.OSFamily = "linux"
			ad.OSProduct = "ubuntu"
			ad.OSBuild = "24.04"
			ad.Platform = "linux/amd64"

			b, err := fitClassAd(ad, MaxMetaBytes)
			if err != nil {
				t.Fatalf("fitClassAd: %v", err)
			}
			if len(b) > MaxMetaBytes {
				t.Fatalf("ad is %d bytes, over the %d byte limit", len(b), MaxMetaBytes)
			}
		})
	}
}
