//go:build !linux && !windows

package daemon

import "syscall"

// Resource limits are enforced by cgroup v2 on Linux and by job objects on Windows (see
// cgroup_windows.go). On the remaining platforms — macOS and anything else using this stub —
// jobs run unconfined: the reservations the master tracks remain bookkeeping only, and a job can
// use the whole machine.

type jobCgroup struct{}

func newJobCgroup(jobID string, cpus, memMB, maxPIDs int) (*jobCgroup, error) {
	return nil, nil
}

func (c *jobCgroup) apply(attr *syscall.SysProcAttr) {}

func (c *jobCgroup) PeakMemoryBytes() int64 { return 0 }

func (c *jobCgroup) WasOOMKilled() bool { return false }

func (c *jobCgroup) Close() error { return nil }

func cgroupsSupported() bool { return false }

func cgroupUnavailableReason() string { return "resource limits require Linux with cgroup v2" }

// limitMechanism names the enforcement layer, empty here because there is none.
func limitMechanism() string { return "" }

// limitsCaveat reports a limitation an operator comparing nodes across a mixed cluster needs to
// know about. There is nothing to caveat when nothing is enforced.
func limitsCaveat() string { return "" }

// limitsDescription reports what this job is confined to. Nothing is confined here, but the
// worker's job loop is shared across platforms and logs it unconditionally.
func (c *jobCgroup) limitsDescription() string { return "unconfined" }
