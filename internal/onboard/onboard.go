// Package onboard checks whether this machine can actually reach the cluster it was configured for,
// and offers to fix the two things an administrator can fix from here.
//
// Cross-OS clusters fail in ways that look identical from the CLI and have completely different
// causes: the local Windows firewall profile blocking inbound UDP, the master's firewall blocking
// inbound TCP, DNS that resolves a short hostname in one domain but not another, and a machine whose
// clock drifted far enough that raft elections and certificate validation stop working. Before this,
// all four surfaced as "worker failed to join" in a log line, and the operator had to guess.
package onboard

import (
	"fmt"
	"strings"
	"time"
)

// Status is the outcome of one check.
type Status string

const (
	// StatusOK means the check passed.
	StatusOK Status = "ok"
	// StatusWarn means the node can probably work but something is wrong enough to report.
	StatusWarn Status = "warn"
	// StatusFail means this check alone prevents joining.
	StatusFail Status = "fail"
	// StatusSkip means the check does not apply, or could not be attempted.
	StatusSkip Status = "skip"
)

// Result is the outcome of a single probe.
//
// The rule for Hint: it must name the machine to act on and the command to run there. "Check your
// firewall" is not a hint; "open TCP 50051 inbound on the master (10.0.0.5)" is.
type Result struct {
	// Target is the master this result refers to, set when several masters are checked.
	Target string `json:"target,omitempty"`

	Name   string `json:"check"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`

	// Kind classifies a failure so ExitCode and tests do not have to match on message text.
	Kind FailureKind `json:"kind,omitempty"`

	// Duration records how long the probe took, which is how a slow DNS server and a firewall that
	// drops packets instead of refusing them get told apart.
	Duration time.Duration `json:"duration,omitempty"`
}

// Report is a full run of the checks.
type Report struct {
	Results []Result `json:"results"`
}

// Add appends a result.
func (r *Report) Add(res Result) { r.Results = append(r.Results, res) }

// Failed reports whether any check failed outright.
func (r *Report) Failed() bool { return len(r.byStatus(StatusFail)) > 0 }

// Warnings reports whether anything was merely warned about.
func (r *Report) Warnings() bool { return len(r.byStatus(StatusWarn)) > 0 }

func (r *Report) byStatus(s Status) []Result {
	var out []Result
	for _, res := range r.Results {
		if res.Status == s {
			out = append(out, res)
		}
	}
	return out
}

// HasKind reports whether any failed check was classified as kind.
func (r *Report) HasKind(kind FailureKind) bool {
	for _, res := range r.byStatus(StatusFail) {
		if res.Kind == kind {
			return true
		}
	}
	return false
}

// FailureKind classifies what went wrong, so a script can react without parsing prose.
type FailureKind string

const (
	FailureNone   FailureKind = ""
	FailureDNS    FailureKind = "dns"
	FailurePort   FailureKind = "port"
	FailureGossip FailureKind = "gossip"
	FailureTLS    FailureKind = "tls"
	FailureConfig FailureKind = "config"
)

// ExitCode maps a report onto a process exit code so `tasch doctor --check` can gate a deployment
// script, with a distinct code per cause.
func (r *Report) ExitCode() int {
	switch {
	case r.HasKind(FailureConfig):
		return 1
	case r.HasKind(FailureDNS):
		return 3
	case r.HasKind(FailurePort):
		return 2
	case r.HasKind(FailureGossip):
		return 4
	case r.HasKind(FailureTLS):
		return 5
	case r.Failed():
		return 1
	default:
		return 0
	}
}

// String renders the report for a terminal.
func (r *Report) String() string {
	var b strings.Builder
	for _, res := range r.Results {
		name := res.Name
		if res.Target != "" {
			name += " [" + res.Target + "]"
		}
		fmt.Fprintf(&b, "[%s] %-20s %s\n", res.Status.Format(), name, res.Detail)
		if res.Hint != "" {
			for _, line := range strings.Split(strings.TrimRight(res.Hint, "\n"), "\n") {
				fmt.Fprintf(&b, "         %s\n", line)
			}
		}
	}
	return b.String()
}

// Format renders a status as a fixed-width label so the check names line up.
func (s Status) Format() string {
	switch s {
	case StatusOK:
		return "OK  "
	case StatusWarn:
		return "WARN"
	case StatusFail:
		return "FAIL"
	default:
		return "SKIP"
	}
}
