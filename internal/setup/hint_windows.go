//go:build windows

package setup

// serviceInstallHint is the Windows-specific next step.
//
// A console session dies on logoff, so a worker started from a terminal stops scheduling the moment
// an RDP session closes - which is the most common way a Windows worker "mysteriously" goes missing
// in a mixed fleet. A service starts at boot, before anyone logs in, and restarts on failure.
//
// It deliberately does not promise CPU-share enforcement: job objects have no CPU quota (see
// limitsCaveat in internal/daemon/exec_windows.go), so claiming otherwise here would be a lie that
// only shows up under load.
const serviceInstallHint = "  Run the node as a service so it survives logoff and starts at boot:\n" +
	"      tasch service install        (from an elevated prompt)\n" +
	"      tasch service start\n" +
	"    A node started with `tasch start` stops when this session ends."
