//go:build windows

package onboard

import "os/exec"

// powershellExe prefers Windows PowerShell, which exists on every Windows Server and client build,
// over pwsh, which has to be installed separately.
func powershellExe() string {
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p
	}
	if p, err := exec.LookPath("powershell"); err == nil {
		return p
	}
	return ""
}
