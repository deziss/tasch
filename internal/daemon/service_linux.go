//go:build linux

package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/deziss/tasch/internal/config"
)

// On Linux the service manager is systemd, and Tasch already ships a hardened unit file
// (packaging/tasch.service) with the cgroup delegation and sandbox allowances a worker needs. That
// file is deliberately not regenerated here: a unit generated at runtime would drift from the one the
// package installs and reviewed, and `Delegate=cpu memory pids` in particular is the difference
// between jobs being confined and every job silently running unconfined.
//
// So `tasch service install` on Linux installs *the shipped unit* and reloads systemd, rather than
// inventing one.

const unitSourceName = "tasch.service"
const unitInstallPath = "/etc/systemd/system/tasch.service"

// InstallService installs the shipped systemd unit and reloads systemd.
func InstallService(opts ServiceOptions, drainSeconds int) error {
	_ = drainSeconds
	if err := requireRoot(); err != nil {
		return err
	}

	src, err := locateUnitFile()
	if err != nil {
		return err
	}

	if _, err := os.Stat(unitInstallPath); err == nil && !opts.Force {
		return fmt.Errorf("%s already exists. Re-run with --force to overwrite it, or edit it directly.\n"+
			"The unit shipped with Tasch is at %s", unitInstallPath, src)
	}

	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("reading %s: %w", src, err)
	}
	if err := os.WriteFile(unitInstallPath, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", unitInstallPath, err)
	}

	fmt.Printf("Installed %s from %s\n", unitInstallPath, src)
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	fmt.Println("Start it with: sudo systemctl start tasch && sudo systemctl enable tasch")
	fmt.Println("Or:          tasch service start")
	if account := unitUser(data); account != "" && account != "root" {
		fmt.Printf("Note: the unit runs as %q. That account needs read access to the config and to the\n"+
			"state directory; the package's postinstall script sets both up.\n", account)
	}
	return nil
}

// UninstallService removes the unit and reloads systemd. State on disk is kept.
func UninstallService(name string, removeEventSource bool) error {
	_ = name
	_ = removeEventSource
	if err := requireRoot(); err != nil {
		return err
	}
	if _, err := os.Stat(unitInstallPath); err != nil {
		return fmt.Errorf("%s is not installed", unitInstallPath)
	}
	if err := os.Remove(unitInstallPath); err != nil {
		return fmt.Errorf("removing %s: %w", unitInstallPath, err)
	}
	fmt.Printf("Removed %s. /var/lib/tasch was left in place.\n", unitInstallPath)
	return systemctl("daemon-reload")
}

// StartService starts the systemd unit.
func StartService(name string, waitSeconds int) error {
	if err := systemctlWait("start", waitSeconds); err != nil {
		return withJournalHint(err)
	}
	fmt.Println("Service is running.")
	return nil
}

// StopService stops the systemd unit, which runs its drain.
func StopService(name string, waitSeconds int) error {
	if err := systemctlWait("stop", waitSeconds); err != nil {
		return withJournalHint(err)
	}
	fmt.Println("Service is stopped.")
	return nil
}

// ServiceState reports the unit's state and main PID.
func ServiceState(name string) (string, int, error) {
	out, err := exec.Command("systemctl", "show", ServiceName(),
		"--property=ActiveState", "--property=MainPID", "--no-pager").Output()
	if err != nil {
		return "", 0, fmt.Errorf("cannot query systemd: %w\nIs systemd running on this machine?", err)
	}
	state := ""
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			state = v
		case "MainPID":
			// A parse failure leaves pid at 0, which callers read as "no main process"; systemctl
			// only omits the value for an inactive unit, so there is nothing to report on.
			_, _ = fmt.Sscanf(v, "%d", &pid)
		}
	}
	if state == "" {
		state = "unknown"
	}
	return strings.ToUpper(state), pid, nil
}

// RunningAsService is false on Linux: systemd sends signals, and `tasch start` already handles them,
// so there is nothing different to do when systemd started us.
// RunService is not used on Linux: systemd stops the node with SIGTERM, which `tasch start` already
// handles by draining. It exists so the CLI compiles the same way everywhere.
func RunService(name string, node ServiceNode, drainTimeout time.Duration) error {
	_, _, _ = name, node, drainTimeout
	return errors.New("systemd stops tasch with SIGTERM; run `tasch start` directly")
}

// ServiceStopTimeout returns how long systemd will wait for the service before SIGKILL, read from the
// installed unit's TimeoutStopSec. Returns 0 when it cannot be determined.
func ServiceStopTimeout(name string) time.Duration {
	if name == "" {
		name = serviceName
	}
	out, err := exec.Command("systemctl", "show", name, "--property=TimeoutStopUSec",
		"--value").Output()
	if err != nil {
		return 0
	}
	// The property prints as e.g. "2min 30s" or "infinity".
	s := strings.TrimSpace(string(out))
	if s == "" || s == "infinity" {
		return 0
	}
	var total time.Duration
	for _, part := range strings.Fields(s) {
		if !strings.HasSuffix(part, "s") && !strings.HasSuffix(part, "min") && !strings.HasSuffix(part, "h") {
			continue
		}
		d, err := time.ParseDuration(part)
		if err != nil {
			continue
		}
		total += d
	}
	return total
}

func RunningAsService() bool { return false }

// ServiceSupported reports that systemd is driven from this platform.
func ServiceSupported() bool { return true }

// unitSearchPaths are where the shipped unit might be: next to the binary for a source or tarball
// install, then the paths the package uses.
func unitSearchPaths() []string {
	var out []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		out = append(out,
			filepath.Join(dir, unitSourceName),
			filepath.Join(filepath.Dir(dir), unitSourceName),
			filepath.Join(filepath.Dir(dir), "packaging", unitSourceName),
		)
	}
	return append(out,
		"/usr/lib/tasch/"+unitSourceName,
		"/usr/share/tasch/"+unitSourceName,
		"/etc/tasch/"+unitSourceName,
	)
}

func locateUnitFile() (string, error) {
	for _, p := range unitSearchPaths() {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("could not find the tasch.service unit file. It ships with the .deb/.rpm package;\n" +
		"for a source install it is packaging/" + unitSourceName + ". Run this from a build tree or install\n" +
		"the package, or copy the unit to " + unitInstallPath + " yourself")
}

func unitUser(unit []byte) string {
	for _, line := range strings.Split(string(unit), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "User" {
			return v
		}
	}
	return ""
}

func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// systemctlWait runs a systemctl action with a timeout that outlasts the unit's own TimeoutStopSec,
// so `service stop` reports the unit's real outcome rather than giving up first.
func systemctlWait(action string, waitSeconds int) error {
	if waitSeconds < 1 {
		waitSeconds = 1
	}
	cmd := exec.Command("systemctl", "--no-block=false", action, ServiceName())
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Duration(waitSeconds) * time.Second):
		// The process may already have exited between the timer firing and this call; a failure here
		// means it finished on its own, which is the outcome we wanted anyway.
		_ = cmd.Process.Kill()
		return fmt.Errorf("systemctl %s did not finish within %ds; the unit's TimeoutStopSec may be longer\n"+
			"Check with: systemctl status %s", action, waitSeconds, ServiceName())
	}
}

func withJournalHint(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w\nLogs: journalctl -u %s -n 50 --no-pager", err, ServiceName())
}

func requireRoot() error {
	if os.Geteuid() == 0 {
		return nil
	}
	return errors.New("managing the system service requires root: run the command with sudo")
}

// ServiceLogFile returns where a supervised run's log goes. Under systemd stderr is captured by
// journald, so an empty LogPath is normal here.
func ServiceLogFile(cfg *config.Config) string {
	if p := cfg.LogPath(); p != "" {
		return p
	}
	return "journald (journalctl -u " + ServiceName() + ")"
}

// JournalTail prints the unit's recent log lines, the Linux equivalent of reading the service's log
// file.
func JournalTail(lines int) error {
	cmd := exec.Command("journalctl", "-u", ServiceName(), "-n", fmt.Sprint(lines), "--no-pager")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("journalctl: %w", err)
	}
	return nil
}
