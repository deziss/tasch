//go:build !windows && !linux

package onboard

import (
	"strings"
	"time"
)

// queryTimeService asks macOS's time daemon about its source.
//
// `systemsetup -getnetworktimeserver` requires root on macOS, so when it is refused the check skips
// rather than warning: a laptop node joining a cluster occasionally does not need to be told about
// time sync every run, and there is nothing wrong with the default "set automatically" configuration.
func queryTimeService() (source string, lastSync time.Time, syncd bool, err error) {
	out, cmdErr := runCommand("systemsetup", "-getnetworktimeserver")
	if cmdErr != nil {
		if strings.Contains(strings.ToLower(out), "privileged") ||
			strings.Contains(strings.ToLower(out), "permit") {
			return "", time.Time{}, false, cmdErr
		}
		return "", time.Time{}, false, cmdErr
	}
	line := strings.TrimSpace(out)
	if i := strings.LastIndex(line, ":"); i >= 0 {
		line = strings.TrimSpace(line[i+1:])
	}
	if line == "" || strings.EqualFold(line, "0.0.0.0") {
		return "no network time server configured", time.Time{}, false, nil
	}
	return line, time.Time{}, true, nil
}

func platformTimeHint() string {
	return `Raft elections and TLS validation are sensitive to clock skew. Enable automatic time in
System Settings > General > Date & Time, or from a terminal:

  sudo systemsetup -setnetworktimeserver time.apple.com
  sudo systemsetup -setusingnetworktime on`
}
