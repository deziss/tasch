package main

import (
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/daemon"
	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/internal/version"
)

// node is a running Tasch node: the master and/or worker this process started, plus what is needed
// to stop them cleanly.
//
// Both entry points build one of these — `tasch start` on a terminal, and the SCM when Tasch runs as
// a Windows service — and they must drain identically. Having the drain written twice is how a
// service ends up force-killed at the SCM's stop timeout while the same node started by hand closes
// its jobs properly, which is precisely the inconsistency that makes a mixed-OS fleet unreliable.
type node struct {
	cfg *config.Config

	masterHandle *daemon.MasterHandle
	workerCancel func()
	stdout       func(format string, args ...any)
}

// newNode prepares a node without starting it, so the caller decides when startup happens: `tasch
// start` starts it immediately, and the service manager does it from its START_PENDING state.
func newNode(cfg *config.Config) *node {
	return &node{cfg: cfg, stdout: printf}
}

// printf writes a message where this node reports progress: stdout for an interactive start,
// the logger for a service.
func (n *node) printf(format string, args ...any) { n.stdout(format, args...) }

// boot starts the roles the config asks for and returns a node that can be stopped.
func boot(cfg *config.Config) (*node, error) {
	n := newNode(cfg)
	return n, n.start()
}

// newServiceNode prepares a node whose messages go to the logger rather than stdout.
//
// A service has no console, so anything written to stdout is discarded by the service manager. The
// node's progress messages are exactly what an operator needs when a start fails, so they are routed
// through slog, which the caller has already pointed at the log file and which the service handler
// mirrors into the platform's event log.
func newServiceNode(cfg *config.Config) *node {
	n := newNode(cfg)
	n.stdout = func(format string, args ...any) {
		slog.Info(fmt.Sprintf(format, args...))
	}
	return n
}

// Start implements daemon.ServiceNode.
func (n *node) Start() error { return n.start() }

// Drain implements daemon.ServiceNode.
func (n *node) Drain(timeout time.Duration) { n.drain(timeout) }

// Logf implements daemon.ServiceNode. A service's own stdout goes nowhere, so the node's writer
// already routes through the logger; the service handler additionally mirrors it into the Windows
// event log.
func (n *node) Logf(format string, args ...any) { n.stdout(format, args...) }

// start brings the roles up. It is separate from newNode so a service can report STARTED to the
// service manager before the slow part of startup begins.
func (n *node) start() error {
	cfg := n.cfg

	n.describeStartup()

	if cfg.Role == "master" || cfg.Role == "both" {
		handle, err := daemon.StartMaster(cfg)
		if err != nil {
			return fmt.Errorf("master failed to start: %w", err)
		}
		n.masterHandle = handle
	}

	if cfg.Role == "worker" || cfg.Role == "both" {
		cancel, err := daemon.StartWorker(cfg)
		if err != nil {
			// Half a node is worse than none: a master with no worker behind it will accept jobs
			// that never run.
			if n.masterHandle != nil {
				n.masterHandle.Cancel()
				n.masterHandle = nil
			}
			return fmt.Errorf("worker failed to start: %w", err)
		}
		n.workerCancel = cancel
	}

	if err := daemon.WritePID(); err != nil {
		// Without a PID file `tasch stop` cannot find this process. Worth a warning, not a failure:
		// a read-only filesystem should not prevent a node from serving.
		log.Printf("Warning: could not write PID file: %v", err)
	}
	return nil
}

// drain stops accepting new work, waits for running jobs, then shuts the roles down.
//
// timeout bounds the wait for running jobs. Callers must give the SCM more than this, otherwise the
// service is killed mid-drain and every running job is reported as lost when it was actually
// interrupted.
func (n *node) drain(timeout time.Duration) {
	if n.masterHandle != nil {
		// Mark draining first so the scheduler stops placing new jobs here while we wait.
		n.masterHandle.Draining.Store(true)
		n.stdout("Draining (waiting up to %ds for running jobs)...", int(timeout/time.Second))
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			running := n.masterHandle.Queue.RunningJobs()
			if len(running) == 0 {
				break
			}
			n.stdout("  %d jobs still running...", len(running))
			time.Sleep(2 * time.Second)
		}
		if running := n.masterHandle.Queue.RunningJobs(); len(running) > 0 {
			// Say so explicitly. Silently proceeding would look like the drain succeeded, and an
			// operator reading the log afterwards needs to know jobs were cut short.
			n.stdout("Drain timeout reached with %d jobs still running; stopping them.", len(running))
		}
	}

	if n.workerCancel != nil {
		n.workerCancel()
	}
	if n.masterHandle != nil {
		n.masterHandle.Cancel()
	}
	daemon.RemovePID()
	n.stdout("Tasch stopped.")
}

// setupLogging installs the process-wide logger, sending output to a file when configured.
//
// Returns the resolved destination so the caller can print where to look — a service that logs to a
// file nobody knows the location of is barely better than one that logs nowhere.
func setupLogging(cfg *config.Config) string {
	path := cfg.LogPath()
	if path == "" {
		logging.Setup(cfg.LogFormat, cfg.LogLevel)
		return "stderr"
	}
	logger, err := logging.SetupToFile(cfg.LogFormat, cfg.LogLevel, path, cfg.LogMaxSizeMB, cfg.LogMaxBackups)
	if err != nil {
		// Fall back to stderr rather than refusing to start: losing the log file is bad, but
		// refusing to run a node because its log path is unwritable is worse, and the failure is
		// printed where an operator can still see it.
		fmt.Fprintf(os.Stderr, "Warning: %v — logging to stderr instead\n", err)
		logging.Setup(cfg.LogFormat, cfg.LogLevel)
		return "stderr"
	}
	_ = logger
	return path
}

// describeStartup prints what is about to run, so a log file begins with the node's identity rather
// than with a gossip message.
func (n *node) describeStartup() {
	n.stdout("tasch %s starting (%s mode), node %q", version.String(), n.cfg.Role, n.cfg.NodeName)
	if dir, err := config.StateDir(); err == nil {
		n.stdout("  state: %s", dir)
	}
}

func printf(format string, args ...any) {
	if len(args) == 0 {
		fmt.Println(format)
		return
	}
	fmt.Printf(format+"\n", args...)
}
