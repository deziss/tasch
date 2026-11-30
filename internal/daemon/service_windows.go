//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"github.com/deziss/tasch/internal/config"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// stopTimeout is how long the SCM waits before it gives up on our drain and marks the service
// unresponsive.
//
// The SCM's own default is 30 seconds while the shipped drain_timeout is 60, so with the defaults a
// node with running jobs was always killed before it finished draining — jobs interrupted, database
// writes in flight, and a "failed to stop" dialog for the operator. We therefore ask for the drain
// plus a margin, and do it at install time so `sc.exe qc` shows the truth.
func stopTimeout(drainSeconds int) time.Duration {
	if drainSeconds < 0 {
		drainSeconds = 0
	}
	return time.Duration(drainSeconds+30) * time.Second
}

// eventSource is the name under which the service writes to the Windows Application event log.
const eventSource = serviceName

// RunService hands this process to the service control manager and returns when the SCM stops it.
//
// The SCM requires the process to report STARTED promptly and then keep running until it sends a
// stop. Everything slow — GPUs, gossip joins, the gRPC listener — therefore happens after the
// report, or the SCM decides the service is hung and kills it during boot.
func RunService(name string, node ServiceNode, drainTimeout time.Duration) error {
	// The event log is the only thing guaranteed to be readable when a start fails early: a node that
	// dies before its own log file is open would otherwise vanish with no trace at all.
	elog, err := eventlog.Open(eventSource)
	if err != nil {
		// Non-fatal. The source is registered by `service install`; if it is missing (a portable
		// binary run without installing) the node still runs and its file log still works.
		elog = nil
	}
	defer func() {
		if elog != nil {
			_ = elog.Close()
		}
	}()

	report := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		node.Logf("%s", msg)
		if elog != nil {
			_ = elog.Info(1, msg)
		}
	}
	reportErr := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		node.Logf("%s", msg)
		if elog != nil {
			_ = elog.Error(2, msg)
		}
	}

	h := &serviceHandler{node: node, drain: drainTimeout, report: report, reportErr: reportErr}
	return svc.Run(name, h)
}

// serviceHandler implements svc.Handler.
type serviceHandler struct {
	node      ServiceNode
	drain     time.Duration
	report    func(string, ...any)
	reportErr func(string, ...any)
}

// Execute is the SCM state machine. It must respond to commands promptly; anything slow belongs in a
// goroutine started from a change of state, not in the loop.
func (h *serviceHandler) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown

	changes <- svc.Status{State: svc.StartPending}
	if err := h.node.Start(); err != nil {
		h.reportErr("tasch failed to start: %v", err)
		// Telling the SCM the service does not accept commands and returning ends it with a recorded
		// failure, which the recovery actions can then act on.
		changes <- svc.Status{State: svc.StopPending}
		return false, 1
	}
	h.report("tasch started (args: %v)", args)
	changes <- svc.Status{State: svc.Running, Accepts: accepted}

	for c := range r {
		switch c.Cmd {
		case svc.Stop, svc.Shutdown, svc.PreShutdown:
			// Stop, Shutdown and PreShutdown differ only in why: a user asked, the machine is going
			// down, or the machine is going down and this service registered for the longer
			// preshutdown wait. Either way the drain is the same, and the SCM is already waiting with
			// the timeout set at install, so we do not report StopPending until the drain began.
			h.report("stop requested (%s), draining for up to %s", stopKind(c.Cmd), h.drain)
			changes <- svc.Status{State: svc.StopPending}
			h.node.Drain(h.drain)
			h.report("tasch stopped")
			return false, 0

		case svc.Interrogate:
			// Required: without it, `sc query` during a long operation shows a stale state and the
			// SCM can conclude the service is unresponsive.
			changes <- c.CurrentStatus

		default:
			h.report("ignoring unhandled service command %d", c.Cmd)
		}
	}
	return false, 0
}

func stopKind(c svc.Cmd) string {
	switch c {
	case svc.Shutdown:
		return "system shutdown"
	case svc.PreShutdown:
		return "system shutdown (preshutdown)"
	default:
		return "service stop"
	}
}

// InstallService registers Tasch with the service control manager.
//
// Doing this by hand with `sc.exe create` is what operators did before, and it leaves out the two
// things that matter on a server: a stop timeout longer than the drain, and recovery actions so the
// node comes back after a crash instead of staying down until someone notices.
func InstallService(opts ServiceOptions, drainSeconds int) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating this executable: %w", err)
	}
	// The SCM launches the binary by path, not through a shell, so a quoted path must be escaped the
	// way CreateService expects. Without the quotes an install under "C:\Program Files\..." breaks at
	// the first space and the service fails to start with error 1053.
	imagePath := `"` + exe + `"`
	for _, a := range opts.Arguments {
		imagePath += " " + quoteServiceArg(a)
	}

	if opts.Name == "" {
		opts.Name = serviceName
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("cannot reach the service control manager: %w\n"+
			"Installing a service requires an elevated prompt (\"Run as administrator\")", err)
	}
	defer func() { _ = m.Disconnect() }()

	if existing, err := m.OpenService(opts.Name); err == nil {
		_ = existing.Close()
		return fmt.Errorf("service %q already exists. Stop and remove it first:\n"+
			"  tasch service stop\n  tasch service uninstall", opts.Name)
	}

	// Create the state directory before starting: a service running as LocalSystem has no profile the
	// operator can inspect, and a first-run failure there is confusing to diagnose.
	if _, err := config.StateDir(); err != nil {
		return fmt.Errorf("preparing the state directory: %w", err)
	}

	c := mgr.Config{
		DisplayName: opts.DisplayName,
		Description: opts.Description,
		StartType:   mgr.StartAutomatic,
		// Delayed auto-start matters on a GPU node: the network, the data volume and the driver stack
		// all need to be up before a node starts advertising resources, and a service that starts
		// before them fails into a restart loop during boot.
		DelayedAutoStart: true,
	}
	if opts.DisplayName == "" {
		c.DisplayName = "Tasch distributed task scheduler"
	}
	if opts.Description == "" {
		c.Description = "Runs this machine as a Tasch master and/or worker node. Keeps jobs running across " +
			"reboots and restarts the node if it crashes."
	}
	if opts.Account != "" {
		c.ServiceStartName = opts.Account
		c.Password = opts.Password
	}

	s, err := m.CreateService(opts.Name, imagePath, c, opts.Arguments...)
	if err != nil {
		if errorsIsAccessDenied(err) {
			return fmt.Errorf("the service control manager refused the request: %w\n"+
				"Installing a service requires an elevated prompt", err)
		}
		return fmt.Errorf("creating service %q: %w", opts.Name, err)
	}
	defer func() { _ = s.Close() }()

	// A generous stop timeout, computed from the drain this install will actually perform.
	if err := setServiceStopTimeout(s, stopTimeout(drainSeconds)); err != nil {
		fmt.Printf("warning: could not raise the stop timeout: %v\n"+
			"Until it is raised, the SCM may kill the node mid-drain.\n", err)
	}

	// Recovery: come back after a crash, and stop hammering a machine that is failing for a real
	// reason. Two restarts then give up, with a growing gap.
	recovery := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
		{Type: mgr.NoAction, Delay: 0},
	}
	if err := s.SetRecoveryActions(recovery, 86400); err != nil {
		fmt.Printf("warning: could not set recovery actions: %v\n", err)
	} else if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		// Older builds reject this; the two crash restarts above are still in place.
		fmt.Printf("note: recovery actions apply to crashes only on this OS version\n")
	}

	// Register the event-log source so a failed start is visible in Event Viewer.
	if err := eventlog.InstallAsEventCreate(eventSource, eventlog.Info|eventlog.Warning|eventlog.Error); err != nil {
		if !errorsAlreadyExists(err) {
			fmt.Printf("warning: could not register the event log source: %v\n", err)
		}
	}

	fmt.Printf("Installed service %q\n", opts.Name)
	fmt.Printf("  binary:    %s\n", exe)
	fmt.Printf("  arguments: %v\n", opts.Arguments)
	fmt.Printf("  account:   %s\n", accountName(opts.Account))
	fmt.Printf("  state dir: %s\n", stateDirLabel())
	fmt.Printf("  stop after: %s to let jobs drain\n", stopTimeout(drainSeconds))
	fmt.Println("Start it with: tasch service start")
	return nil
}

// UninstallService removes the service registration. State on disk is deliberately kept: removing a
// service should not silently delete job history.
func UninstallService(name string, removeEventSource bool) error {
	if name == "" {
		name = serviceName
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("cannot reach the service control manager: %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("service %q is not installed", name)
	}
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_ = s.Close()
		return fmt.Errorf("service %q is still running (%s). Stop it first: tasch service stop",
			name, stateName(st.State))
	}
	if err := s.Delete(); err != nil {
		_ = s.Close()
		return fmt.Errorf("removing service %q: %w", name, err)
	}
	_ = s.Close()
	fmt.Printf("Removed service %q. Its state directory was left in place.\n", name)

	if removeEventSource {
		if err := eventlog.Remove(eventSource); err != nil {
			fmt.Printf("note: could not remove the event log source: %v\n", err)
		}
	}
	return nil
}

// ServiceState reports the service's state, for `tasch service status`.
//
// It deliberately goes through the query-only SCM path: a support engineer at a server console is
// usually not elevated, and "Access is denied" in answer to "is it running?" is worse than an answer.
func ServiceState(name string) (string, int, error) {
	if name == "" {
		name = serviceName
	}
	state, pid, exists, err := queryServiceStatus(name)
	if err != nil {
		return "", 0, err
	}
	if !exists {
		return "", 0, fmt.Errorf("service %q is not installed", name)
	}
	return stateName(state), int(pid), nil
}

// StartService starts the registered service.
func StartService(name string, waitSeconds int) error {
	if name == "" {
		name = serviceName
	}
	return startServiceByName(name, waitSeconds)
}

// StopService stops the registered service, running its drain.
func StopService(name string, waitSeconds int) error {
	if name == "" {
		name = serviceName
	}
	return stopServiceByName(name, waitSeconds)
}

// ServiceStopTimeout returns how long the service manager will wait for this service before killing
// it, or 0 if that cannot be determined. `tasch service status` uses it to warn when an installation
// would cut a drain short - which happens whenever the service was installed before drain_timeout was
// raised, since the timeout is baked in at install time.
func ServiceStopTimeout(name string) time.Duration { return serviceStopTimeout(name) }

// RunningAsService reports whether this process was started by the SCM. It is how `tasch start`
// decides between blocking on signals and handing control to the SCM.
func RunningAsService() bool { return runningAsService() }

// ServiceSupported reports whether this platform has a service integration.
func ServiceSupported() bool { return true }

// ServiceLogFile returns the file a service run writes its log to, so the CLI can print it.
func ServiceLogFile(cfg *config.Config) string { return cfg.LogPath() }

// quoteServiceArg quotes an argument for the service image path, following the same rules
// CreateProcess uses when parsing it.
func quoteServiceArg(s string) string {
	if s == "" {
		return `""`
	}
	needQuote := false
	for _, r := range s {
		if r == ' ' || r == '"' || r == '\t' {
			needQuote = true
			break
		}
	}
	if !needQuote {
		return s
	}
	out := `"`
	trailing := 0
	for _, r := range s {
		switch r {
		case '"':
			// Every backslash run before a quote must be doubled, and the quote itself escaped.
			out += repeatBackslash(trailing*2) + `\"`
			trailing = 0
		case '\\':
			trailing++
			out += `\`
		default:
			out += repeatBackslash(trailing)
			trailing = 0
			out += string(r)
		}
	}
	out += repeatBackslash(trailing*2) + `"`
	return out
}

func repeatBackslash(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = '\\'
	}
	return string(b)
}

func accountName(account string) string {
	if account == "" {
		return "LocalSystem"
	}
	return account
}

// setServiceStopTimeout raises the SCM's per-service stop timeout.
//
// This is SERVICE_CONFIG_PRESHUTDOWN_INFO, which is a different thing from the drain and is easy to
// misread: preshutdown is how long the SCM waits for the service during *machine* shutdown before it
// moves on. It is also the only configurable wait the SCM offers that is long enough for a drain, so
// setting it is what keeps a reboot from interrupting jobs at 30 seconds.
func setServiceStopTimeout(s *mgr.Service, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	type preshutdownInfo struct {
		preshutdownMs uint32
	}
	info := preshutdownInfo{preshutdownMs: uint32(d / time.Millisecond)}
	return windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO,
		(*byte)(unsafe.Pointer(&info)))
}

func errorsIsAccessDenied(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func errorsAlreadyExists(err error) bool {
	return errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}

func stateDirLabel() string {
	dir, err := config.StateDir()
	if err != nil {
		return "(could not be created: " + err.Error() + ")"
	}
	return dir
}

// stateDirForService is used by stop_windows.go's status output.
