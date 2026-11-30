//go:build windows

package daemon

import (
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// isTaschProcess reports whether pid is a tasch process, by reading its image name.
//
// Windows has no /proc, so QueryFullProcessImageName is the equivalent. The check matters just as
// much here as on Linux: the PID file names a process, and without this a stale file plus PID reuse
// would make `tasch stop` terminate something unrelated. QUERY_LIMITED_INFORMATION works across the
// elevation boundary, so an administrator can inspect a process running as LocalSystem.
//
// Name matching itself lives in looksLikeTaschImage, because the image is not necessarily called
// "tasch.exe" — see that function for why a fixed name was wrong.
func isTaschProcess(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Cannot open it: either it is gone or it belongs to someone we may not inspect. Treat an
		// unreadable process as not-tasch, since refusing to signal is the safe direction: the
		// caller reports a stale PID file rather than killing an unknown process.
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var buf [windows.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return false
	}
	return looksLikeTaschImage(windows.UTF16PtrToString(&buf[0]))
}

// stillActive is STILL_ACTIVE (259), what GetExitCodeProcess reports for a process that
// has not exited. x/sys/windows does not declare it.
const stillActive = 259

// processAlive reports whether pid still exists, by asking it for its exit code.
//
// STILL_ACTIVE is the documented "has not exited" result. Any other error means the handle could not
// be obtained, which after a stop means the process is gone.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// requestGracefulStop asks a non-service node to shut itself down.
//
// os/signal.GenerateConsoleCtrlEvent only reaches processes sharing our console, and Go's runtime
// does not translate the SCM's stop into a SIGTERM a blocked `<-sigChan` would notice. So a
// *non-service* tasch on Windows is stopped by killing it - which is why the service exists, and why
// the log says plainly that this path skips the drain.
func requestGracefulStop(proc *os.Process, pid int) error {
	fmt.Printf("PID %d is a console process: Windows cannot ask it to drain, so stopping it now.\n", pid)
	fmt.Println("Install it as a service (`tasch service install`) for graceful stop with job drain.")
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("failed to stop process %d: %w", pid, err)
	}
	return nil
}

// stopServiceIfRunning stops the node through the service control manager when it is installed and
// running there.
//
// The SCM must own the stop: it is what delivers the stop command that runs our drain, and it is what
// decides whether the recovery actions fire. Sending signals to a service process instead would make
// the SCM see an unexpected exit and restart it, so a stop would appear to fail repeatedly.
func stopServiceIfRunning(waitSeconds int) (bool, error) {
	state, _, exists, err := queryServiceStatus(serviceName)
	if err != nil || !exists {
		// Either it is not installed, or the SCM is unreachable. Fall through to the PID path rather
		// than failing the stop: a machine where we cannot read the SCM is not one where we started
		// a service.
		return false, nil
	}
	if state == svc.Stopped {
		// Installed but not started: whatever the PID file says, the service is not the running node.
		return false, nil
	}

	fmt.Printf("Stopping the %q service...\n", serviceName)

	// Only the stop itself needs elevation; deciding that it *should* be stopped did not.
	m, err := mgr.Connect()
	if err != nil {
		return true, fmt.Errorf("cannot reach the service control manager to stop %q: %w\n"+
			"Stopping a service requires an elevated prompt", serviceName, err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return true, fmt.Errorf("could not open the %s service: %w", serviceName, err)
	}
	defer func() { _ = s.Close() }()

	if _, err := s.Control(svc.Stop); err != nil {
		if state == svc.StopPending {
			// Already stopping; waiting below is the right response rather than an error.
			fmt.Println("Service is already stopping.")
		} else {
			return true, fmt.Errorf("could not stop the %s service: %w\nIs it running, and are you an administrator?", serviceName, err)
		}
	}

	deadline := time.Now().Add(time.Duration(max(waitSeconds, 1)) * time.Second)
	for time.Now().Before(deadline) {
		st, _, _, err := queryServiceStatus(serviceName)
		if err != nil {
			return true, nil
		}
		if st == svc.Stopped {
			fmt.Printf("Service %q stopped.\n", serviceName)
			return true, nil
		}
		time.Sleep(time.Second)
	}

	st, _, _, _ := queryServiceStatus(serviceName)
	return true, fmt.Errorf("service %q did not stop within %ds (state %s). Its drain may take longer: raise "+
		"drain_timeout or stop it with `sc.exe stop %s` and wait", serviceName, waitSeconds, stateName(st), serviceName)
}

// runningAsService reports whether this process was started by the service control manager.
func runningAsService() bool {
	installed, err := svc.IsWindowsService()
	return err == nil && installed
}

// stopServiceByName stops the named service, used by `tasch service stop`.
func stopServiceByName(name string, waitSeconds int) error {
	// Check existence query-only first: "not installed" and "you are not elevated" are different
	// problems, and mgr.Connect's access error cannot tell them apart.
	if state, _, exists, err := queryServiceStatus(name); err == nil {
		if !exists {
			return fmt.Errorf("service %q is not installed", name)
		}
		if state == svc.Stopped {
			fmt.Printf("Service %q is already stopped.\n", name)
			return nil
		}
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("cannot reach the service control manager to stop %q: %w\n"+
			"Stopping a service requires an elevated prompt", name, err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("could not open the %q service: %w", name, err)
	}
	defer func() { _ = s.Close() }()

	if _, err := s.Control(svc.Stop); err != nil {
		return fmt.Errorf("stop failed: %w", err)
	}
	return waitForServiceState(s, svc.Stopped, waitSeconds)
}

// startServiceByName starts the named service, used by `tasch service start`.
func startServiceByName(name string, waitSeconds int) error {
	// Query-only first, so "not installed" is not reported as an access problem.
	if state, pid, exists, err := queryServiceStatus(name); err == nil {
		if !exists {
			return fmt.Errorf("service %q is not installed. Register it with: tasch service install", name)
		}
		if state == svc.Running {
			fmt.Printf("Service %q is already running (PID %d).\n", name, pid)
			return nil
		}
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("cannot reach the service control manager to start %q: %w\n"+
			"Starting a service requires an elevated prompt", name, err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("could not open the %q service: %w", name, err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Start(); err != nil {
		if strings.Contains(err.Error(), "already") {
			return nil
		}
		return fmt.Errorf("start failed: %w\nIf the service runs as another account, check that it has "+
			"\"Log on as a service\" and that the config file is readable by it", err)
	}
	return waitForServiceState(s, svc.Running, waitSeconds)
}

// waitForServiceState blocks until the service reaches want or the timeout passes.
func waitForServiceState(s *mgr.Service, want svc.State, waitSeconds int) error {
	deadline := time.Now().Add(time.Duration(max(waitSeconds, 1)) * time.Second)
	var last svc.State
	for time.Now().Before(deadline) {
		st, err := s.Query()
		if err != nil {
			return err
		}
		last = st.State
		if st.State == want {
			if want == svc.Running {
				fmt.Printf("Service is running (PID %d).\n", st.ProcessId)
			} else {
				fmt.Println("Service is stopped.")
			}
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("service did not reach %s within %ds (currently %s)", stateName(want), waitSeconds, stateName(last))
}

func stateName(s svc.State) string {
	switch s {
	case svc.Running:
		return "RUNNING"
	case svc.Stopped:
		return "STOPPED"
	case svc.StartPending:
		return "START_PENDING"
	case svc.StopPending:
		return "STOP_PENDING"
	case svc.Paused:
		return "PAUSED"
	default:
		return fmt.Sprintf("STATE_%d", uint32(s))
	}
}
