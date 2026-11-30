package profiler

import (
	"runtime"
	"strings"
)

// osDetails is the cross-OS placement fact set advertised in every ClassAd.
//
// It exists so a scheduling requirement can place jobs by OS family, product, and build
// without embedding OS-specific knowledge: a job that only runs on a server OS writes
// `ad.os_is_server`, and one that needs a minimum Windows build can compare against
// ad.os_build. Every OS fills the same five fields with OS-appropriate values.
type osDetails struct {
	family   string // "linux" | "windows" | "darwin"
	product  string // lowercased, hyphenated: "windows-server-2022", "ubuntu", "macos"
	build    string // version-specific: Windows build number, Linux release, macOS product version
	isServer bool
}

// parseWindowsOSDetails is the pure core of the Windows OS detection, kept free of any
// registry access so it can be tested with recorded values rather than a live machine.
//
// ProductName carries the human product ("Windows Server 2022 Datacenter"); the Display
// Version ("24H2") is user-facing marketing text that does not survive a build comparison,
// so it is deliberately not used here. InstallType and productType cover the machines whose
// ProductName is too bare to identify: a Server Core install's ProductName is just
// "Windows Server", and a domain controller's is bare "Windows Server" too, so
// Win32_OperatingSystem.ProductType (1 workstation, 2 domain controller, 3 server) is the
// authoritative server flag when present.
func parseWindowsOSDetails(productName, currentBuild, displayVersion, installType, productType string) osDetails {
	_ = displayVersion // reserved: DisplayVersion is marketing text and would mislead build comparisons

	d := osDetails{family: "windows", build: strings.TrimSpace(currentBuild)}

	switch {
	case strings.Contains(productName, "Server"):
		// "Windows Server 2022 Datacenter" -> "windows-server-2022". The year is what makes
		// the product comparable in a requirement; editions (Datacenter/Standard) are not.
		d.product = strings.ToLower(strings.ReplaceAll(productName, " ", "-"))
		d.isServer = true
	case strings.EqualFold(strings.TrimSpace(installType), "Server"):
		d.product = "windows-server"
		d.isServer = true
	default:
		// Client editions keep their edition word: "Windows 11 Pro" -> "windows-11-pro"
		// distinguishes a Pro box from a Home one, which matters for license-sensitive jobs.
		d.product = strings.ToLower(strings.ReplaceAll(productName, " ", "-"))
	}

	// ProductType 3 means a full server and 2 a domain controller, both server-class.
	// Only override on a real value so a read failure leaves the name-based answer intact.
	switch strings.TrimSpace(productType) {
	case "2", "3":
		d.isServer = true
	case "1":
		d.isServer = false
	}
	return d
}

// parseLinuxOSRelease reads the subset of /etc/os-release that placement needs: the ID
// ("ubuntu", "rhel") for the product and the version or prety name for the build.
//
// ID is preferred over PRETTY_NAME for the product because it is stable across releases —
// "ubuntu" on Ubuntu 20.04 and 24.04 alike — whereas the pretty name carries a version that
// would change the product's identity between upgrades.
func parseLinuxOSRelease(content string, kernelRelease string) osDetails {
	fields := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, "="); i > 0 {
			key := strings.ToLower(line[:i])
			val := strings.Trim(strings.TrimSpace(line[i+1:]), `"`)
			if val != "" {
				fields[key] = val
			}
		}
	}

	d := osDetails{family: "linux"}
	if id := strings.ToLower(fields["id"]); id != "" {
		d.product = id
	} else if idLike := strings.ToLower(fields["id_like"]); idLike != "" {
		// id_like is the fallback for derivatives that do not set their own ID.
		d.product = strings.Split(idLike, " ")[0]
	} else {
		d.product = "unknown"
	}

	// VERSION_ID is the clean "22.04" form. When it is absent, the pretty name still carries
	// the release, but in two different positions: "Ubuntu 24.04.1 LTS" puts it after the
	// product name, while "Alpine Linux v3.19" puts it last. A field that looks like a
	// version (starts with a digit, possibly "v") works for both; when none does, give up and
	// let the kernel version carry the field.
	d.build = fields["version_id"]
	if d.build == "" && fields["pretty_name"] != "" {
		for _, f := range strings.Fields(fields["pretty_name"]) {
			if looksLikeVersion(f) {
				d.build = f
				break
			}
		}
	}
	if d.build == "" {
		d.build = kernelRelease
	}
	return d
}

// looksLikeVersion reports whether a pretty-name field is plausibly a version: "24.04",
// "9.3", "v3.19" all qualify; "Ubuntu", "LTS", "Plow" do not.
func looksLikeVersion(field string) bool {
	if field == "" {
		return false
	}
	c := field[0]
	return (c >= '0' && c <= '9') || c == 'v' || c == 'V'
}

// goOSPlatform is the shared platform string, kept in one place so no OS can drift.
func goOSPlatform() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}
