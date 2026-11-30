package daemon

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/deziss/tasch/internal/config"
)

// WritePID writes the current process PID to the pid file.
//
// The file is 0600: it is world-readable no more, because a writable PID file lets whoever can
// edit it choose which process a later privileged `tasch stop` signals.
func WritePID() error {
	path := config.PidPath()
	// filepath.Dir, not a manual LastIndex("/"): PidPath returns a bare "tasch.pid" when the
	// home directory cannot be resolved, and a backslash-separated path on Windows. Slicing on
	// a missing "/" panicked with "slice bounds out of range [:-1]" after the daemon had
	// already started.
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("cannot create pid file directory %s: %w", dir, err)
		}
	}
	return os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0600)
}

// IsRunning reports whether the PID file names a live process.
//
// A PID file alone means nothing: after an OOM kill, a SIGKILL, a panic, or power loss the file
// survives, and refusing to start on its mere existence left the service permanently unable to
// boot until someone deleted it by hand.
func IsRunning() (int, bool) {
	data, err := os.ReadFile(config.PidPath())
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	if !processAlive(pid) {
		return pid, false
	}
	return pid, true
}

// RemovePID removes the pid file.
func RemovePID() {
	_ = os.Remove(config.PidPath())
}

// StopDaemon reads the PID file, sends SIGTERM, waits up to waitSeconds, then SIGKILL.
//
// waitSeconds must cover the daemon's own drain: the wait was hardcoded to 15s while the
// shipped default drain_timeout is 60s, so the documented graceful shutdown was always cut
// short by a SIGKILL with buffered database writes still in flight.
func StopDaemon(waitSeconds int) error {
	path := config.PidPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("tasch is not running (no pid file at %s)", path)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("invalid pid file: %w", err)
	}

	// Confirm the PID really is a tasch process before signalling it.
	//
	// StopDaemon signals whatever PID the file names, and the file used to be world-readable
	// and written 0644. Combined with PID reuse — or with an attacker who reached code
	// execution as the service account and rewrote it — a later `sudo tasch stop` delivered
	// SIGTERM and then SIGKILL, as root, to a process of someone else's choosing.
	if !isTaschProcess(pid) {
		_ = os.Remove(path)
		return fmt.Errorf("PID %d is not a tasch process; removed the stale pid file", pid)
	}

	// A machine-wide install on Windows is a service, and a service must be stopped through the
	// service control manager: only then does the SCM run our drain and record the outcome. Trying to
	// signal it instead would leave the SCM thinking the service is still running and restarting it
	// under the recovery actions.
	if stopped, err := stopServiceIfRunning(waitSeconds); stopped {
		if err != nil {
			return err
		}
		_ = os.Remove(path)
		return nil
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("process %d not found: %w", pid, err)
	}

	if err := requestGracefulStop(proc, pid); err != nil {
		_ = os.Remove(path)
		return err
	}

	if waitSeconds < 1 {
		waitSeconds = 1
	}
	fmt.Printf("Waiting up to %ds for graceful shutdown...\n", waitSeconds)
	for i := 0; i < waitSeconds; i++ {
		time.Sleep(1 * time.Second)
		if !processAlive(pid) {
			// Process is gone
			_ = os.Remove(path)
			fmt.Printf("Tasch (PID %d) stopped.\n", pid)
			return nil
		}
	}

	// Force kill
	fmt.Printf("Process %d did not exit, stopping it forcefully...\n", pid)
	if err := proc.Kill(); err != nil {
		log.Printf("could not force-stop pid %d: %v", pid, err)
	}
	_ = os.Remove(path)
	fmt.Printf("Tasch (PID %d) force-killed.\n", pid)
	return nil
}

// isTaschProcess is defined per platform: stop_windows.go reads the process image name, and
// stop_other.go reads /proc/<pid>/cmdline. Both call looksLikeTaschImage to judge the name. The
// guarantee is best-effort by platform — where the check cannot be made the stop path still works
// rather than refusing to stop anything.

// looksLikeTaschImage reports whether a process image's base name belongs to this node.
//
// The exact name is not knowable: `make build` yields `tasch`, build.ps1 and build.sh yield
// `tasch-windows-amd64.exe`, `tasch-linux-arm64` and so on, packagers rename the binary, and the
// service install records whatever path it was given. Comparing against one literal therefore made
// `tasch stop` refuse to stop a healthy node, deleting its PID file and stranding the process.
//
// So the rule is: the name is `tasch`, or `tasch` followed by `-`/`_` and a suffix, with any
// extension ignored. That admits every build of this program while still rejecting an unrelated
// process that reused the PID — which is the point of the check. `taschmonster.exe` is rejected,
// because the separator is required.
//
// Both separators are trimmed by hand rather than with filepath.Base: argv0 comes from the platform
// the node runs on, and a check like this must judge the same string identically wherever it runs.
func looksLikeTaschImage(image string) bool {
	if i := strings.LastIndexAny(image, `/\`); i >= 0 {
		image = image[i+1:]
	}
	image = strings.ToLower(image)
	image = strings.TrimSuffix(image, filepath.Ext(image))
	return image == "tasch" || strings.HasPrefix(image, "tasch-") || strings.HasPrefix(image, "tasch_")
}
