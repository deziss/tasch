package onboard

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// CheckTimeSync reports whether this machine's clock is synchronised to an external source.
//
// Skew matters more than it looks. Raft's heartbeats and election timeouts are wall-clock based, so
// a node several seconds ahead or behind a peer triggers elections that should not happen and can
// partition a healthy cluster. TLS validation compares wall clock to certificate validity windows,
// and a machine stuck on its hardware clock since last reboot can reject a certificate that is
// perfectly good. A mixed-OS cluster is where this bites hardest: a domain-joined Windows host
// syncing to a domain controller and a Linux node syncing to an internet NTP pool can drift minutes
// apart, and every symptom (jobs never dispatch, "no leader", failed handshakes) points at the
// network rather than at the clock.
//
// The check reads the platform's own time service rather than guessing, and degrades to a skip when
// that service is not installed.
func CheckTimeSync() Result {
	res := Result{Name: "Time sync"}

	src, lastSync, ok, err := queryTimeService()
	switch {
	case err != nil:
		res.Status = StatusSkip
		res.Detail = err.Error()
		res.Hint = timeHint()
		return res
	case !ok:
		res.Status = StatusWarn
		res.Kind = FailureNone
		res.Detail = "the clock is not being synchronised (" + src + ")"
		res.Hint = timeHint()
		return res
	}

	res.Status = StatusOK
	res.Detail = "synchronised by " + src
	if !lastSync.IsZero() {
		age := time.Since(lastSync)
		res.Detail += ", last sync " + humanAge(age)
		if age > staleSyncAfter {
			res.Status = StatusWarn
			res.Detail += " (stale)"
			res.Hint = timeHint()
		}
	}
	return res
}

// staleSyncAfter is how long since the last successful sync is still acceptable. A machine whose
// source is merely momentarily unreachable is fine, while one that has not synced in hours after a
// reboot is the kind of thing that has already drifted.
const staleSyncAfter = 24 * time.Hour

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmtDuration(d)
	default:
		return fmtDuration(d)
	}
}

func fmtDuration(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1fh", d.Hours())
	default:
		return fmt.Sprintf("%.0fd", d.Hours()/24)
	}
}

func timeHint() string {
	return platformTimeHint()
}

// parseW32Status pulls the fields we care about out of `w32tm /query /status` output.
//
// Output is locale-dependent ("Stratum"/"Strate" etc.), so the parse is deliberately narrow: it looks
// for the source line and the last-sync line by their stable prefixes and treats anything unrecognised
// as "could not determine", which reports a skip rather than a false alarm.
var (
	w32SourceRe = regexp.MustCompile(`(?i)^Source:\s*(.+?)\s*$`)
	// The label varies by w32tm build and locale: "Last Successful Sync Time", "Last sync", and
	// localised spellings. Matching the stable prefix and ignoring the rest of the label keeps the
	// parse working across them, and an unrecognised line simply leaves the time unknown.
	w32LastRe = regexp.MustCompile(`(?i)^Last [^:]*\bSync[^:]*:\s*(.+?)\s*$`)
)

// evaluateW32 interprets w32tm status output. It is separated from the command execution so the
// locale-sensitive parsing is testable on any OS.
func evaluateW32(out string) (source string, lastSync time.Time, syncd bool, parsed bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if m := w32SourceRe.FindStringSubmatch(line); m != nil {
			source = m[1]
			parsed = true
		}
		if m := w32LastRe.FindStringSubmatch(line); m != nil {
			lastSync = parseW32Time(m[1])
		}
	}
	if !parsed {
		return "", time.Time{}, false, false
	}
	// A machine that has never had an external source reports itself as its own source, and one
	// synchronised to a domain controller reports the DC's name. "Local CMOS Clock" / "Free-running
	// System Clock" are the two that mean "nothing is discipline this clock".
	switch strings.ToLower(source) {
	case "local cmos clock", "free-running system clock", "":
		return source, lastSync, false, true
	}
	return source, lastSync, true, true
}

// parseW32Time parses the timestamp w32tm prints, tolerating the local formats by trying the common
// shapes. A zero time means "could not parse", which the caller treats as unknown rather than stale.
func parseW32Time(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") || strings.EqualFold(s, "never") {
		return time.Time{}
	}
	layouts := []string{
		"2006-01-02 15:04:05",
		"1/2/2006 3:04:05 PM",
		"1/2/2006 15:04:05",
		"2-1-2006 15:04:05",
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

// parseTimedatectlKeyValues reads `timedatectl show` style output (Key=value lines).
func parseTimedatectlKeyValues(out string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

// runCommand runs a helper and reports whether it was available at all.
func runCommand(name string, args ...string) (string, error) {
	if _, err := exec.LookPath(name); err != nil {
		return "", fmt.Errorf("%s is not installed", name)
	}
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// w32tm exits non-zero when the service is stopped, which is information rather than a
		// probe failure, so the output is returned alongside the error.
		return string(out), err
	}
	return string(out), nil
}
