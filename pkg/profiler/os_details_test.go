package profiler

import "testing"

// TestParseWindowsOSDetails is the pure-function test for the Windows OS detection: every case
// here is a recorded registry snapshot, so the same code path the worker runs is exercised
// without touching a registry.
func TestParseWindowsOSDetails(t *testing.T) {
	cases := []struct {
		name           string
		productName    string
		build          string
		displayVersion string
		installType    string
		productType    string
		want           osDetails
	}{
		{
			// A full Windows Server 2022 Datacenter install: the product keeps the year so a
			// requirement can pin the generation, and both the name and ProductType agree.
			name:        "server 2022 datacenter",
			productName: "Windows Server 2022 Datacenter",
			build:       "20348",
			installType: "Server",
			productType: "3",
			want:        osDetails{family: "windows", product: "windows-server-2022-datacenter", build: "20348", isServer: true},
		},
		{
			// A Server Core install's ProductName is bare "Windows Server" — the year is gone —
			// and InstallType is the only way to tell it is a server at all.
			name:        "server core bare name",
			productName: "Windows Server",
			build:       "26100",
			installType: "Server",
			productType: "3",
			want:        osDetails{family: "windows", product: "windows-server", build: "26100", isServer: true},
		},
		{
			// A domain controller's ProductName is "Windows Server 2022" with ProductType 2:
			// it is server-class for placement even though the number 2 does not say "server".
			name:        "domain controller",
			productName: "Windows Server 2022",
			build:       "20348",
			productType: "2",
			want:        osDetails{family: "windows", product: "windows-server-2022", build: "20348", isServer: true},
		},
		{
			// A Windows 11 client with a fully read registry: the name says client and
			// ProductType 1 confirms it.
			name:           "windows 11 client",
			productName:    "Windows 11 Pro",
			build:          "26100",
			displayVersion: "24H2",
			installType:    "Client",
			productType:    "1",
			want:           osDetails{family: "windows", product: "windows-11-pro", build: "26100", isServer: false},
		},
		{
			// A read failure leaves the flag to the name: ProductType empty, name says client.
			name:        "no product type",
			productName: "Windows 11 Home",
			build:       "22631",
			productType: "",
			want:        osDetails{family: "windows", product: "windows-11-home", build: "22631", isServer: false},
		},
		{
			// A read failure on a server where the name is all there is: the name decides.
			name:        "server name only",
			productName: "Windows Server 2025 Standard",
			build:       "26100",
			productType: "",
			want:        osDetails{family: "windows", product: "windows-server-2025-standard", build: "26100", isServer: true},
		},
		{
			// Everything unreadable: an empty but well-formed answer rather than an invented one.
			name: "all reads failed",
			want: osDetails{family: "windows", product: ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseWindowsOSDetails(tc.productName, tc.build, tc.displayVersion, tc.installType, tc.productType)
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// ubuntuRelease and rhelRelease are recorded /etc/os-release files, trimmed to the fields the
// parser reads.
const ubuntuRelease = `NAME="Ubuntu"
VERSION="24.04.1 LTS (Noble Numbat)"
ID=ubuntu
ID_LIKE=debian
PRETTY_NAME="Ubuntu 24.04.1 LTS"
VERSION_ID="24.04"
`

const rhelRelease = `NAME="Red Hat Enterprise Linux"
VERSION="9.3 (Plow)"
ID="rhel"
ID_LIKE="fedora"
VERSION_ID="9.3"
PRETTY_NAME="Red Hat Enterprise Linux 9.3 (Plow)"
`

// TestParseLinuxOSRelease covers the recorded Linux release files.
func TestParseLinuxOSRelease(t *testing.T) {
	cases := []struct {
		name          string
		content       string
		kernelRelease string
		want          osDetails
	}{
		{
			name: "ubuntu", content: ubuntuRelease,
			want: osDetails{family: "linux", product: "ubuntu", build: "24.04"},
		},
		{
			name: "rhel", content: rhelRelease,
			want: osDetails{family: "linux", product: "rhel", build: "9.3"},
		},
		{
			// No VERSION_ID: the pretty name's version field carries it.
			name: "no version id",
			content: `ID=alpine
PRETTY_NAME="Alpine Linux v3.19"
`,
			want: osDetails{family: "linux", product: "alpine", build: "v3.19"},
		},
		{
			// No ID either: id_like is the fallback, and the kernel release is the last resort
			// for the build.
			name: "minimal",
			content: `ID_LIKE=debian
`,
			kernelRelease: "6.6.8-arch1-1",
			want:          osDetails{family: "linux", product: "debian", build: "6.6.8-arch1-1"},
		},
		{
			// Nothing at all: "unknown" rather than an invented product.
			name: "empty",
			want: osDetails{family: "linux", product: "unknown"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseLinuxOSRelease(tc.content, tc.kernelRelease)
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
