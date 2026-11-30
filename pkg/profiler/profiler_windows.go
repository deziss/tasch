//go:build windows

package profiler

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
)

// windowsGPUQuery lists video controllers with both memory figures.
//
// Win32_VideoController.AdapterRAM is 32-bit, so it cannot represent 4 GB or more and comes back
// wrapped for any modern card. The driver's own 64-bit size lives in the registry under the
// display class key, matched to the controller by its driver description, so both are collected
// and the reliable one is preferred.
const windowsGPUQuery = `
$ErrorActionPreference = 'SilentlyContinue'
$reg = Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}\*'
Get-CimInstance Win32_VideoController | ForEach-Object {
  $gpu = $_
  $entry = $reg | Where-Object { $_.DriverDesc -eq $gpu.Name } | Select-Object -First 1
  [PSCustomObject]@{
    Name         = $gpu.Name
    AdapterRAM   = $gpu.AdapterRAM
    QwMemorySize = $entry.'HardwareInformation.qwMemorySize'
  }
} | ConvertTo-Json`

// gpuCacheTTL is how long a detected inventory stays trusted before the next ClassAd regenerates
// it.
//
// The PowerShell CIM probe alone takes one to two seconds, and ClassAd generation is on the
// worker's heartbeat path, so re-probing the hardware on every beat would spend the majority of
// each cycle in a PowerShell process. The inventory of accelerators itself changes only when
// someone physically changes the machine, so five minutes is stale enough to be wrong only for
// someone actively plugging a card in and fresh enough that a failure is noticed within a
// minute or two of it happening. A variable, not a constant, so tests can shrink or disable it.
var gpuCacheTTL = 5 * time.Minute

// gpuCache is a single-entry TTL cache around the GPU detection entry point.
//
// Single entry rather than keyed: there is exactly one detector per process and nothing worth
// keying by. It is safe for concurrent use because ClassAd generation can run at the same time
// from the heartbeat and a startup, and the mutex is held only long enough to copy the value
// out, never across a probe.
type gpuCache struct {
	mu       sync.Mutex
	cached   GPUInventory
	vendor   string
	storedAt time.Time
}

var gpuCacheInstance = &gpuCache{}

// get returns the most recent detection if it is still within gpuCacheTTL.
//
// The TTL is read on every call rather than captured at construction so that shrinking or
// disabling gpuCacheTTL from a test takes effect immediately. A non-positive TTL disables
// caching entirely, which is what tests need to force a fresh probe.
func (c *gpuCache) get() (GPUInventory, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gpuCacheTTL <= 0 || time.Since(c.storedAt) > gpuCacheTTL {
		return GPUInventory{}, "", false
	}
	return c.cached, c.vendor, true
}

func (c *gpuCache) put(inv GPUInventory, vendor string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = inv
	c.vendor = vendor
	c.storedAt = time.Now()
}

// DetectGPUDetail reports the accelerators on this node, and which vendor supplied them.
//
// The result is cached for gpuCacheTTL because the underlying probes are expensive on Windows:
// the PowerShell CIM query takes one to two seconds and ran on every ClassAd generation, which
// is on the worker's heartbeat path. See gpuCacheTTL for why five minutes is the default.
func DetectGPUDetail() (GPUInventory, string) {
	return cachedGPUs(gpuCacheInstance, detectGPUsPlatform)
}

// cachedGPUs is the cache-and-detect pair, factored out so the cache behaviour can be tested
// with a counting stub detector rather than a real one.
func cachedGPUs(c *gpuCache, detect func() (GPUInventory, string)) (GPUInventory, string) {
	if inv, vendor, ok := c.get(); ok {
		return inv, vendor
	}
	inv, vendor := detect()
	c.put(inv, vendor)
	return inv, vendor
}

// detectGPUsPlatform assembles the full inventory with live state.
//
// The order is deliberately the detector ranking: the NVIDIA XML path first, because it is the
// only source that carries everything the Linux path advertises — per-device free memory,
// utilisation, MIG instances, and the CUDA version — and because it is an interface rather than
// a scraping target. The CSV query is next, for NVIDIA drivers too old for -q -x; it still
// carries live state and is the same command the Linux CSV fallback runs, so the behaviour is
// identical on both OSes for the same driver. The PowerShell CIM query comes after that
// because it is the only vendor-agnostic source — the one that reports an AMD or Intel card at
// all — but it has no live state.
func detectGPUsPlatform() (GPUInventory, string) {
	if inv, ok := detectWindowsNVIDIA(); ok {
		return inv, "nvidia"
	}
	if inv, ok := detectWindowsVideoControllers(); ok {
		return inv, vendorFromModel(inv.Models[0])
	}
	return GPUInventory{}, ""
}

// detectWindowsNVIDIA reports the accelerators through nvidia-smi, with live state.
//
// The XML form is asked for first because it is an interface: it carries the CUDA version,
// per-device free memory and utilisation, and MIG instances, and it either parses or reports an
// error. The CSV query is kept as a fallback for drivers too old to support -q -x.
func detectWindowsNVIDIA() (GPUInventory, bool) {
	smiPath, err := windowsNVIDIAPath()
	if err != nil {
		return GPUInventory{}, false
	}

	if out, err := probe(smiPath, "-q", "-x"); err == nil {
		if inv, err := parseNvidiaSMIXML(out); err == nil {
			return inv, true
		}
	}
	return detectWindowsNVIDIACSV(smiPath)
}

// detectWindowsNVIDIACSV is the fallback for drivers without XML output.
//
// It reads the least free memory and the busiest device's utilisation into the inventory's
// aggregates, so a Windows node advertises gpu_free_mb and gpu_util_pct exactly as its Linux
// counterpart does: a requirement written against them holds for at least one device and no
// more than it should.
func detectWindowsNVIDIACSV(smiPath string) (GPUInventory, bool) {
	out, err := probe(smiPath,
		"--query-gpu=name,memory.total,memory.free,utilization.gpu",
		"--format=csv,noheader,nounits")
	if err != nil {
		return GPUInventory{}, false
	}

	// The CUDA version has no --query-gpu field, so this path simply does not report it rather
	// than going back to scraping the banner for it.
	return parseNVIDIACSV(out)
}

// detectWindowsVideoControllers is the vendor-agnostic inventory: every adapter CIM reports,
// with the virtual display adapters filtered out as before.
func detectWindowsVideoControllers() (GPUInventory, bool) {
	out, err := probe("powershell", "-NoProfile", "-NonInteractive", "-Command", windowsGPUQuery)
	if err != nil {
		return GPUInventory{}, false
	}
	models, memoryMB := parseWindowsGPUs(out)
	if len(models) == 0 {
		return GPUInventory{}, false
	}
	inv := GPUInventory{Models: models, MemoryMB: memoryMB}
	// A CIM-only node may still run the NVIDIA driver. The version is worth one more probe
	// because ad.cuda_version is a documented requirement field, and this whole inventory is
	// cached for gpuCacheTTL, so the cost is paid at most once per five minutes.
	if vendorFromModel(models[0]) == "nvidia" {
		inv.Version = getWindowsCUDAVersion()
	}
	return inv, true
}

// windowsNVIDIAPath locates nvidia-smi, returning an error when it is not installed.
//
// The fixed path is checked when LookPath fails because nvidia-smi is sometimes installed
// without being added to PATH, which is the routine case on a fresh server install.
func windowsNVIDIAPath() (string, error) {
	if path, err := exec.LookPath("nvidia-smi"); err == nil {
		return path, nil
	}
	fixed := `C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe`
	if _, err := os.Stat(fixed); err == nil {
		return fixed, nil
	}
	return "", os.ErrNotExist
}

// getWindowsCUDAVersion scrapes the CUDA version out of nvidia-smi's banner.
//
// The banner is layout, not an interface, and has changed between releases. It is kept only
// here, as the last resort on a CIM-only node, because the XML path — the one that reads the
// version from a stable field — is always tried first.
func getWindowsCUDAVersion() string {
	smiPath, err := windowsNVIDIAPath()
	if err != nil {
		return ""
	}
	out, err := probe(smiPath)
	if err != nil {
		return ""
	}
	re := regexp.MustCompile(`CUDA Version:\s+([\d.]+)`)
	if matches := re.FindSubmatch(out); len(matches) > 1 {
		return string(matches[1])
	}
	return ""
}

// windowsNTCurrentVersion is the registry path every OS fact is read from.
//
// This is the authoritative location for the build number: GetVersionEx and the os.Version()
// it backs are compat-lied on Windows 8.1 and later, which report the version the application's
// manifest declares compatibility with rather than the real one. The registry is never lied to.
const windowsNTCurrentVersion = `SOFTWARE\Microsoft\Windows NT\CurrentVersion`

// osProductTypeSource is how the server flag is obtained, kept as a variable so the detection
// can be tested against a stub rather than a live PowerShell process.
var osProductTypeSource = productTypeFromCIM

// productTypeFromCIM reads Win32_OperatingSystem.ProductType ("1" workstation, "2" domain
// controller, "3" server) through the same PowerShell mechanism the GPU inventory uses, so it
// works in every environment that mechanism does.
func productTypeFromCIM() string {
	out, err := probe("powershell", "-NoProfile", "-NonInteractive",
		"-Command", `$ErrorActionPreference='SilentlyContinue'; (Get-CimInstance Win32_OperatingSystem).ProductType | Out-String`)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detectOSDetails fills the cross-OS placement fields from the registry.
//
// CurrentBuildNumber is the build (e.g. "26100"), ProductName the product (e.g. "Windows
// Server 2022 Datacenter"), and InstallType covers the editions whose ProductName is too bare
// to be readable on its own — a Server Core install's is just "Windows Server". The
// ProductType flag from Win32_OperatingSystem is authoritative for isServer: 1 is a
// workstation, 2 a domain controller, 3 a server, and only 2 and 3 count as server-class.
//
// Every read failure leaves the affected field blank rather than inventing a value: a wrong
// build is worse than a missing one, because a missing field fails a requirement loudly rather
// than matching it silently.
func detectOSDetails() osDetails {
	d := osDetails{family: "windows"}

	k, err := registry.OpenKey(registry.LOCAL_MACHINE, windowsNTCurrentVersion, registry.QUERY_VALUE)
	if err == nil {
		defer func() { _ = k.Close() }()
		var productName, build, displayVersion, installType string
		if v, _, err := k.GetStringValue("ProductName"); err == nil {
			productName = v
		}
		if v, _, err := k.GetStringValue("CurrentBuildNumber"); err == nil {
			build = v
		}
		if v, _, err := k.GetStringValue("DisplayVersion"); err == nil {
			displayVersion = v
		}
		if v, _, err := k.GetStringValue("InstallType"); err == nil {
			installType = v
		}
		d = parseWindowsOSDetails(productName, build, displayVersion, installType, osProductTypeSource())
	}
	return d
}
