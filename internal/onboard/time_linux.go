//go:build linux

package onboard

import (
	"strings"
	"time"
)

// queryTimeService asks systemd-timesyncd / chrony / ntpd what they are doing.
//
// `timedatectl show` is readable by any user and is present on every modern Linux, so the common case
// needs no elevation. Distributions running chrony or ntpd without systemd integration are handled by
// the fallbacks; a minimal container with none of them reports a skip rather than a false alarm,
// because in a container the host's clock is the one that matters and there is nothing to fix here.
func queryTimeService() (source string, lastSync time.Time, syncd bool, err error) {
	out, cmdErr := runCommand("timedatectl", "show",
		"--property=NTPSynchronized", "--property=NTP", "--property=Timesynced")
	if cmdErr == nil {
		fields := parseTimedatectlKeyValues(out)
		if fields["NTPSynchronized"] == "yes" || fields["Timesynced"] == "yes" {
			return timeSourceName(), time.Time{}, true, nil
		}
		if _, ok := fields["NTPSynchronized"]; ok {
			return "not synchronised", time.Time{}, false, nil
		}
	}

	// No systemd: ask chrony or ntp if either is installed.
	if out, err := runCommand("chronyc", "tracking"); err == nil {
		if strings.Contains(out, "Reference ID") && !strings.Contains(out, "Reference ID    : 00000000") {
			return "chrony", time.Time{}, true, nil
		}
		return "chrony (no reachable source)", time.Time{}, false, nil
	}
	if _, err := runCommand("ntpq", "-p"); err == nil {
		return "ntpd", time.Time{}, true, nil
	}

	if cmdErr != nil && strings.Contains(cmdErr.Error(), "not installed") {
		return "", time.Time{}, false, cmdErr
	}
	return "", time.Time{}, false, nil
}

func timeSourceName() string {
	if out, err := runCommand("timedatectl", "show", "--property=NTP", "--value"); err == nil {
		if s := strings.TrimSpace(out); s != "" && s != "n/a" {
			return s
		}
	}
	return "systemd-timesyncd"
}

func platformTimeHint() string {
	return `Raft elections and TLS validation are sensitive to clock skew, so an unsynchronised clock can look
exactly like a broken network. Fix it with:

  sudo timedatectl set-ntp true
  timedatectl status

With chrony: point /etc/chrony.conf at the same source the rest of the cluster uses (the domain
controller, if the Windows nodes are syncing to it), then ` + "`sudo systemctl restart chronyd`" + `.

In a container, synchronise the host instead - the container has no clock of its own.`
}
