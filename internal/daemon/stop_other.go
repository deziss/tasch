//go:build !windows

package daemon

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
)

// isTaschProcess reports whether pid looks like a tasch daemon.
//
// Reading /proc/<pid>/cmdline is what makes `tasch stop` refuse to signal an unrelated process that
// happens to have reused the PID from a crashed node. Where /proc is not mounted the check cannot be
// made, and it returns true so the stop path still works — the guarantee is best-effort by platform.
//
// Name matching itself lives in looksLikeTaschImage: the binary is not necessarily called "tasch".
func isTaschProcess(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		// Not Linux, or /proc is not mounted: fall back to permitting the stop.
		return true
	}
	// cmdline is NUL-separated; the executable is the first field.
	argv0 := string(bytes.SplitN(data, []byte{0}, 2)[0])
	return looksLikeTaschImage(argv0)
}

// processAlive reports whether pid still exists.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 checks for existence without delivering anything.
	return proc.Signal(syscall.Signal(0)) == nil
}

// requestGracefulStop asks the process to shut itself down.
func requestGracefulStop(proc *os.Process, pid int) error {
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("failed to stop process %d: %w", pid, err)
	}
	fmt.Printf("Sent SIGTERM to PID %d, waiting for graceful shutdown...\n", pid)
	return nil
}

// stopServiceIfRunning is the non-service path: there is no service control manager outside Windows,
// so the PID file is the only handle on the node and the caller continues with signals.
func stopServiceIfRunning(waitSeconds int) (bool, error) {
	_ = waitSeconds
	return false, nil
}
