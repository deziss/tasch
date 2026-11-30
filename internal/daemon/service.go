package daemon

import (
	"time"
)

// serviceName is how the node appears in services.msc, to `sc.exe`, and to `systemctl`. It is
// deliberately short and stable: the recovery actions, the firewall rules and the event-log source all
// reference it, and a rename would silently orphan all three on existing installs.
const serviceName = "tasch"

// ServiceName is the name the service is, or would be, registered under.
func ServiceName() string { return serviceName }

// ServiceNode is what a service manager drives: something that can be started and then asked to stop
// gracefully.
//
// cmd/tasch implements this with the same value `tasch start` uses, which is the point — a node
// started by a service manager must drain its jobs exactly like one started by hand. Two drain
// implementations is how a service ends up force-killed at the manager's timeout while the identical
// node on the terminal closes its jobs properly.
type ServiceNode interface {
	// Start brings the node up. Returning an error makes the service report a failed start.
	Start() error
	// Drain stops accepting work, waits for running jobs up to the timeout, then shuts down. It must
	// return, not block forever: the service manager is waiting on it.
	Drain(timeout time.Duration)
	// Logf records a service-lifecycle event where the operator will look for it.
	Logf(format string, args ...any)
}

// ServiceOptions describes how a service should be registered.
type ServiceOptions struct {
	Name        string
	DisplayName string
	Description string

	// Account is the log-on account. On Windows "" means LocalSystem; a dedicated account is more
	// correct but needs "Log on as a service" plus read access to the config and state directory, so
	// it is opt-in rather than assumed. On Linux the account comes from the shipped unit file.
	Account  string
	Password string

	// Arguments are passed to the binary on every start, e.g. --config.
	Arguments []string

	// Force replaces an existing unit where that is possible. Without it, install refuses rather than
	// quietly overwriting something an operator had customised.
	Force bool
}
