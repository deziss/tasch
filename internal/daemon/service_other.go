//go:build !windows && !linux

package daemon

import (
	"errors"
	"time"

	"github.com/deziss/tasch/internal/config"
)

// There is no service integration Tasch implements on this platform. These stubs exist so the CLI can
// offer a `service` command group whose shape is the same everywhere: on Windows it drives the service
// control manager, on Linux it installs the shipped systemd unit, and here it says plainly that the
// operator should use their own supervisor.

// ErrServiceUnsupported is returned where the OS has no service integration Tasch implements.
var ErrServiceUnsupported = errors.New("this platform has no service integration; run `tasch start` under " +
	"your own supervisor and send it SIGTERM to stop with a drain")

// RunService is unavailable here; a service manager on this platform stops the node with a signal,
// which `tasch start` already handles.
func RunService(name string, node ServiceNode, drainTimeout time.Duration) error {
	_, _, _ = name, node, drainTimeout
	return ErrServiceUnsupported
}

// ServiceStopTimeout is unavailable where there is no service manager.
func ServiceStopTimeout(name string) time.Duration { return 0 }

// InstallService is a no-op on platforms without a service manager we know how to drive.
func InstallService(opts ServiceOptions, drainSeconds int) error {
	_, _ = opts, drainSeconds
	return ErrServiceUnsupported
}

// UninstallService is a no-op off Windows and Linux.
func UninstallService(name string, removeEventSource bool) error {
	_, _ = name, removeEventSource
	return ErrServiceUnsupported
}

// ServiceState reports that no service is registered.
func ServiceState(name string) (string, int, error) {
	_, _ = name, 0
	return "", 0, ErrServiceUnsupported
}

// StartService is a no-op off Windows and Linux.
func StartService(name string, waitSeconds int) error {
	_, _ = name, waitSeconds
	return ErrServiceUnsupported
}

// StopService is a no-op off Windows and Linux. Use `tasch stop`, which signals the process.
func StopService(name string, waitSeconds int) error {
	_, _ = name, waitSeconds
	return ErrServiceUnsupported
}

// RunningAsService is always false here: no service manager we know of started this process.
func RunningAsService() bool { return false }

// ServiceSupported reports whether this platform has a service integration.
func ServiceSupported() bool { return false }

// ServiceLogFile returns where a supervised run would write its log.
func ServiceLogFile(cfg *config.Config) string {
	if p := cfg.LogPath(); p != "" {
		return p
	}
	return "the supervisor's stderr capture"
}
