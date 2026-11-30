//go:build windows

package onboard

import (
	"strings"
	"time"
)

// queryTimeService asks the Windows time service (W32Time) what it is doing.
//
// `w32tm /query /status` needs no elevation to read, which matters: this check runs for the
// engineer who is diagnosing a cluster from an ordinary prompt.
func queryTimeService() (source string, lastSync time.Time, syncd bool, err error) {
	out, cmdErr := runCommand("w32tm", "/query", "/status")

	source, lastSync, syncd, parsed := evaluateW32(out)
	if parsed {
		return source, lastSync, syncd, nil
	}
	// The service is stopped or w32tm is missing; either way nothing is disciplining the clock, and
	// the output usually says which.
	if cmdErr != nil {
		if strings.Contains(strings.ToLower(out), "service is not running") ||
			strings.Contains(out, "The Windows Time service") {
			return "W32Time service stopped", time.Time{}, false, nil
		}
		return "", time.Time{}, false, cmdErr
	}
	return "", time.Time{}, false, nil
}

// platformTimeHint gives the exact commands for a domain-joined and a workgroup machine, because the
// fix differs: a domain member should be syncing to its domain controller and should not normally be
// reconfigured by hand.
func platformTimeHint() string {
	return `Raft elections and TLS validation are sensitive to clock skew, so an unsynchronised clock
can look exactly like a broken network. Fix it with:

  w32tm /config /manualpeerlist:"pool.ntp.org,0x8" /syncfromflags:manual /reliable:NO /update
  net stop w32time & net start w32time
  w32tm /resync

On a domain-joined machine, do not set manual peers - point it back at the domain instead:

  w32tm /config /syncfromflags:domhier /update
  net stop w32time & net start w32time

Verify with:  w32tm /query /status
Compare with the master:  w32tm /stripchart /computer:<master> /samples:3`
}
